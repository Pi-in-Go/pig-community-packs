package frontend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	fe "github.com/Pi-in-Go/PiG/extensions/sdk/frontend"
	"github.com/stencil-hq/tern-sdk/go/tern"
	"github.com/stencil-hq/tern-sdk/go/tern/ui"
)

const (
	brandName    = "pig-community-packs"
	brandVersion = "0.1.0"
	surfaceID    = "pig"
	helloTimeout = 1500 * time.Millisecond
)

// Frontend is the factory symbol discovered by PiG's fused Piglet builder.
// Inside Tern (TERM_PROGRAM=tern, outside multiplexers, PIG_TUI_NATIVE!=0) it
// draws pig-community-packs natively over the Tern Surface Protocol (TSP);
// outside Tern it returns (nil, nil) so PiG's stock ANSI TUI runs unchanged.
func Frontend() fe.Frontend {
	return member{}
}

type member struct{}

func (member) Open(env fe.Env) (fe.Session, error) {
	if env.Getenv == nil {
		return nil, nil
	}
	if env.Getenv("PIG_TUI_NATIVE") == "0" || env.Getenv("TERN_TSP") == "0" || env.Getenv("TERM_PROGRAM") != "tern" {
		return nil, nil
	}
	for _, key := range []string{"TMUX", "STY", "ZELLIJ", "HERDR_ENV"} {
		if env.Getenv(key) != "" {
			return nil, nil
		}
	}
	s := newSession(env)
	s.start()
	return s, nil
}

type docEntry struct {
	id   string
	node fe.Node
}

type session struct {
	env fe.Env
	out *lockedWriter
	in  *inputPipe

	ctx         context.Context
	cancel      context.CancelFunc
	connectDone chan struct{}

	mu         sync.Mutex
	timer      *time.Timer
	tsp        *tern.Session
	sf         *tern.Surface
	cols       int
	owedDA1    bool
	inputReady bool
	live       bool
	suspended  bool
	fellBack   bool
	closed     bool

	mainEntries    []*docEntry
	dockEntries    []*docEntry
	overlayEntries []*docEntry
	dirty          bool
	editorFocused  bool
}

func newSession(env fe.Env) *session {
	ctx, cancel := context.WithCancel(context.Background())
	return &session{
		env:         env,
		out:         &lockedWriter{w: env.Out},
		in:          newInputPipe(),
		ctx:         ctx,
		cancel:      cancel,
		connectDone: make(chan struct{}),
		cols:        env.Columns,
		dirty:       true,
	}
}

func (s *session) start() {
	opts := tern.Options{
		App:        brandName,
		Version:    brandVersion,
		Features:   []string{tern.FeatureEdit, tern.FeatureUndo, tern.FeatureSend},
		Timeout:    24 * time.Hour,
		In:         s.in,
		Out:        s.out,
		MakeRaw:    func() (func() error, error) { return func() error { return nil }, nil },
		CancelRead: s.in.Close,
		NoPaste:    true,
		NoKitty:    true,
		RunTmux:    func(...string) (string, error) { return "", tern.ErrUnsupported },
	}
	go s.connect(opts)
}

func (s *session) connect(opts tern.Options) {
	defer close(s.connectDone)
	tsp, err := tern.Connect(s.ctx, opts)
	if err != nil {
		s.fallback("Tern did not answer the surface protocol hello.")
		return
	}
	s.mu.Lock()
	if s.closed || s.fellBack {
		s.mu.Unlock()
		_ = tsp.Close()
		return
	}
	s.tsp = tsp
	var openErr error
	if !s.suspended {
		openErr = s.openLocked()
	}
	s.mu.Unlock()
	if openErr != nil {
		s.fallback("Tern surface open failed: " + openErr.Error())
		return
	}
	go s.run(tsp)
}

func (s *session) openLocked() error {
	sf, err := s.tsp.Open(tern.SurfaceOptions{
		ID:    surfaceID,
		Mode:  tern.Inline,
		Title: brandName,
		Role:  "community-packs.session",
		Chat:  true,
	})
	if err != nil {
		return err
	}
	s.sf = sf
	s.dirty = true
	return s.flushLocked()
}

func (s *session) run(tsp *tern.Session) {
	err := tsp.Run(context.Background(), func(in tern.Input) error {
		if gone, ok := in.(*tern.Gone); ok && slices.Contains(gone.IDs, surfaceID) {
			s.fallback("Tern closed the surface")
		}
		return nil
	})
	if err != nil && !errors.Is(err, tern.ErrClosed) && !errors.Is(err, io.EOF) {
		s.fallback("surface protocol session failed: " + err.Error())
	}
}

func (s *session) fallback(reason string) {
	s.mu.Lock()
	first := !s.fellBack && !s.closed
	s.fellBack = true
	s.mu.Unlock()
	if first && s.env.Fallback != nil {
		s.env.Fallback(reason)
	}
}

func (s *session) InputReady() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inputReady = true
	if s.tsp != nil || s.timer != nil {
		return
	}
	s.timer = time.AfterFunc(helloTimeout, s.cancel)
}

func (s *session) Columns() (main, dock int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cols <= 1 {
		return 0, 0
	}
	dockCols := max(1, s.cols-1)
	mainCols := max(1, min(dockCols, 96))
	return mainCols, dockCols
}

func (s *session) Apply(frame fe.Frame) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, op := range frame.Ops {
		switch op.Region {
		case fe.RegionMain:
			s.mainEntries = applyDocOp(s.mainEntries, op)
		case fe.RegionOverlay:
			s.overlayEntries = applyDocOp(s.overlayEntries, op)
		default:
			s.dockEntries = applyDocOp(s.dockEntries, op)
		}
		s.dirty = true
	}
	if s.inputReady {
		s.live = true
	}
	return s.flushLocked()
}

func (s *session) HandleInput(data string) bool {
	input := []byte(data)
	var parser tern.Parser
	items := append(parser.Feed(input), parser.Flush()...)
	if len(items) == 0 {
		return bytes.HasPrefix(input, []byte("\x1b_tsp;")) || bytes.HasPrefix(input, []byte("\x1b]877;tsp;"))
	}
	s.mu.Lock()
	flush := false
	for _, item := range items {
		switch {
		case item.Keys != nil:
			s.mu.Unlock()
			return false
		case item.DA1 && !s.owedDA1:
			s.mu.Unlock()
			return false
		case item.DA1:
			s.owedDA1 = false
		case item.Reply != nil && item.Reply.Hello != nil:
			s.owedDA1 = true
			if item.Reply.Hello.Cols > 0 {
				s.cols = item.Reply.Hello.Cols
			}
		case item.Event != nil:
			switch ev := item.Event.(type) {
			case *tern.Resize:
				if ev.Cols > 0 {
					s.cols = ev.Cols
				}
			case *tern.Ack:
				if ev.SF == surfaceID {
					flush = true
				}
			}
		}
	}
	s.in.Write(input)
	if flush {
		_ = s.flushLocked()
	}
	s.mu.Unlock()
	return true
}

func (s *session) Suspend() {
	s.mu.Lock()
	s.suspended = true
	sf := s.sf
	s.sf = nil
	s.mu.Unlock()
	if sf != nil {
		_ = sf.Close()
	}
}

func (s *session) Resume() {
	s.mu.Lock()
	s.suspended = false
	if s.tsp != nil && s.sf == nil && !s.closed && !s.fellBack {
		_ = s.openLocked()
	}
	s.mu.Unlock()
}

func (s *session) Close() error {
	s.mu.Lock()
	if s.timer != nil {
		s.timer.Stop()
	}
	s.closed = true
	s.mu.Unlock()

	s.cancel()
	<-s.connectDone

	s.mu.Lock()
	tsp, sf, fellBack := s.tsp, s.sf, s.fellBack
	s.mu.Unlock()

	var err error
	if sf != nil {
		if fellBack {
			err = sf.Remove()
		} else {
			err = sf.Close()
		}
	}
	if tsp != nil {
		go func() { _ = tsp.Close() }()
	}
	return err
}

func (s *session) flushLocked() error {
	if s.sf == nil || !s.live || s.fellBack || s.closed || s.suspended || !s.dirty {
		return nil
	}
	v := s.buildViewLocked()
	if err := s.sf.Render(v); err != nil {
		if errors.Is(err, tern.ErrClosed) {
			return nil
		}
		return err
	}
	if !s.editorFocused {
		for _, e := range s.dockEntries {
			if _, ok := e.node.(fe.Editor); ok {
				_ = s.sf.Send(tern.OpFocus("dock." + e.id))
				s.editorFocused = true
				break
			}
		}
	}
	s.dirty = false
	return nil
}

func (s *session) buildViewLocked() tern.View {
	mainNodes := make(tern.Nodes, 0, len(s.mainEntries)+1)
	mainNodes = append(mainNodes, buildWelcomeCard())
	for _, e := range s.mainEntries {
		if el, ok := buildMainElement(e); ok {
			mainNodes = append(mainNodes, el)
		}
	}

	dockNodes := make(tern.Nodes, 0, len(s.dockEntries))
	for _, e := range s.dockEntries {
		if el, ok := s.buildDockElement(e); ok {
			dockNodes = append(dockNodes, el)
		}
	}

	layerNodes := make(tern.Nodes, 0, len(s.overlayEntries))
	for _, e := range s.overlayEntries {
		if el, ok := buildOverlayElement(e); ok {
			layerNodes = append(layerNodes, el)
		}
	}

	return tern.View{
		Main:  mainNodes,
		Dock:  dockNodes,
		Layer: layerNodes,
	}
}

func buildWelcomeCard() tern.Element {
	return ui.Card{
		Common: ui.Common{
			Key:  "welcome",
			Role: "community-packs.welcome",
		},
		Head: ui.T(brandName + " v" + brandVersion),
		Children: ui.Nodes(
			ui.Text{
				Common: ui.Common{Key: "subtitle"},
				Text:   "Community Packs: /plan (read-only mode) · /btw (isolated side thread) · /sleep (3-tier reviewable memory)",
			},
		),
	}
}

func buildMainElement(e *docEntry) (tern.Element, bool) {
	switch n := e.node.(type) {
	case fe.MarkdownText:
		if strings.TrimSpace(n.Text) == "" {
			return nil, false
		}
		return ui.Md{Common: ui.Common{Key: e.id}, Text: n.Text}, true
	case fe.Toast:
		if strings.TrimSpace(n.Text) == "" {
			return nil, false
		}
		return ui.Text{Common: ui.Common{Key: e.id, Role: "community-packs.toast"}, Text: n.Text}, true
	case fe.Thinking:
		if strings.TrimSpace(n.Text) == "" {
			return nil, false
		}
		return ui.Text{Common: ui.Common{Key: e.id, Role: "community-packs.thinking"}, Text: n.Text}, true
	case fe.ToolCard:
		title := toolDisplayTitle(n.Name)
		status := ui.Running
		switch n.Status {
		case fe.ToolDone:
			status = ui.Done
		case fe.ToolError:
			status = ui.Errored
		}
		var children tern.Nodes
		if strings.TrimSpace(n.Output) != "" {
			children = append(children, ui.Text{Common: ui.Common{Key: "out"}, Text: n.Output})
		}
		return ui.Card{
			Common:   ui.Common{Key: e.id, Role: "community-packs.tool"},
			Head:     ui.T(title),
			Status:   status,
			Children: children,
		}, true
	case fe.Lines:
		text := strings.TrimSpace(strings.Join(n.Lines, "\n"))
		if text == "" {
			return nil, false
		}
		return ui.Ansi{Common: ui.Common{Key: e.id}, Text: text}, true
	default:
		return nil, false
	}
}

func (s *session) buildDockElement(e *docEntry) (tern.Element, bool) {
	switch n := e.node.(type) {
	case fe.Editor:
		ed := ui.Editor{
			Common: ui.Common{
				Key:  e.id,
				Role: "community-packs.composer",
				OnEdit: func(ev *tern.Edit) {
					if s.env.Edit != nil {
						s.env.Edit(fe.Edit{From: ev.From, To: ev.To, Text: ev.Text, Cursor: ev.Cursor, Len: ev.Len})
					}
				},
				OnUndo: func(_ *tern.Undo) {
					if s.env.Undo != nil {
						s.env.Undo()
					}
				},
				OnSend: func(ev *tern.Send) {
					if s.env.Send != nil {
						s.env.Send(ev.Text)
					}
				},
			},
			Field: ui.Field{
				Text:        n.Text,
				Placeholder: ui.T(n.Placeholder),
				Sendable:    n.Sendable,
			},
		}
		return ed, true
	case fe.Footer:
		parts := make([]string, 0, 4+len(n.ExtensionStatuses))
		if strings.TrimSpace(n.Model) != "" {
			parts = append(parts, n.Model)
		}
		if strings.TrimSpace(n.Cwd) != "" {
			parts = append(parts, n.Cwd)
		}
		for _, st := range n.ExtensionStatuses {
			if trimmed := strings.TrimSpace(st); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
		if len(parts) == 0 {
			parts = append(parts, brandName)
		}
		return ui.Text{
			Common: ui.Common{Key: e.id, Role: "community-packs.footer"},
			Text:   strings.Join(parts, " · "),
		}, true
	case fe.Working:
		label := strings.TrimSpace(n.Message)
		if label == "" {
			label = "Working..."
		}
		return ui.Text{Common: ui.Common{Key: e.id, Role: "community-packs.working"}, Text: label}, true
	case fe.Lines:
		text := strings.TrimSpace(strings.Join(n.Lines, "\n"))
		if text == "" {
			return nil, false
		}
		return ui.Ansi{Common: ui.Common{Key: e.id}, Text: text}, true
	default:
		return nil, false
	}
}

func buildOverlayElement(e *docEntry) (tern.Element, bool) {
	switch n := e.node.(type) {
	case fe.Overlay:
		text := strings.TrimSpace(strings.Join(n.Lines, "\n"))
		if text == "" {
			return nil, false
		}
		return ui.Card{
			Common:   ui.Common{Key: e.id, Role: "community-packs.overlay"},
			Children: ui.Nodes(ui.Ansi{Common: ui.Common{Key: "body"}, Text: text}),
		}, true
	default:
		return nil, false
	}
}

func toolDisplayTitle(name string) string {
	switch name {
	case "update_plan":
		return "Update Plan"
	case "plan_mode_question":
		return "Plan Question"
	case "plan_mode_complete":
		return "Complete Plan"
	case "sleep_remember":
		return "Sleep Remember"
	default:
		if strings.TrimSpace(name) == "" {
			return "Tool"
		}
		return fmt.Sprintf("Tool: %s", name)
	}
}

func applyDocOp(list []*docEntry, op fe.Op) []*docEntry {
	at := slices.IndexFunc(list, func(e *docEntry) bool { return e.id == op.ID })
	if op.Kind == fe.Remove {
		if at >= 0 {
			return slices.Delete(list, at, at+1)
		}
		return list
	}
	if at >= 0 {
		list[at].node = op.Node
		return list
	}
	idx := min(max(op.Index, 0), len(list))
	return slices.Insert(list, idx, &docEntry{id: op.ID, node: op.Node})
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (lw *lockedWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	if lw.w == nil {
		return len(p), nil
	}
	return lw.w.Write(p)
}

type inputPipe struct {
	mu     sync.Mutex
	cond   *sync.Cond
	buf    []byte
	closed bool
}

func newInputPipe() *inputPipe {
	p := &inputPipe{}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *inputPipe) Write(data []byte) {
	p.mu.Lock()
	if !p.closed {
		p.buf = append(p.buf, data...)
		p.cond.Signal()
	}
	p.mu.Unlock()
}

func (p *inputPipe) Read(out []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.buf) == 0 && !p.closed {
		p.cond.Wait()
	}
	if len(p.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(out, p.buf)
	p.buf = p.buf[n:]
	return n, nil
}

func (p *inputPipe) Close() error {
	p.mu.Lock()
	p.closed = true
	p.cond.Broadcast()
	p.mu.Unlock()
	return nil
}
