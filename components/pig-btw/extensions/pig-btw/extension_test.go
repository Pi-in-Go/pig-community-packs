package pigbtw

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSideThreadPersistenceAndInject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "btw", "sess.json")
	th := NewSideThread(path)

	ex1, err := th.Record(ModeDefault, "What port does Postgres use?", "5432 by default.", false)
	if err != nil || ex1.ID != 1 {
		t.Fatalf("Record ex1: %+v err=%v", ex1, err)
	}
	ex2, err := th.Record(ModeTangent, "What is the capital of France?", "Paris.", true)
	if err != nil || ex2.ID != 2 || !ex2.ReadOnly {
		t.Fatalf("Record ex2: %+v err=%v", ex2, err)
	}

	// Reload from disk.
	reloaded := NewSideThread(path)
	if len(reloaded.List()) != 2 {
		t.Fatalf("expected 2 persisted exchanges, got %d", len(reloaded.List()))
	}

	inj, snippet, err := reloaded.MarkLastInjected()
	if err != nil || inj.ID != 2 || !inj.Injected {
		t.Fatalf("MarkLastInjected: %+v err=%v", inj, err)
	}
	if !strings.Contains(snippet, "Paris.") || !strings.Contains(snippet, "BTW Side Answer #2") {
		t.Fatalf("unexpected injected snippet: %q", snippet)
	}

	if err := reloaded.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if len(reloaded.List()) != 0 {
		t.Fatalf("expected empty history after Clear")
	}
}

type btwWireEnv struct {
	Type       string          `json:"type"`
	ID         string          `json:"id,omitempty"`
	Register   json.RawMessage `json:"register,omitempty"`
	Ready      json.RawMessage `json:"ready,omitempty"`
	Request    json.RawMessage `json:"request,omitempty"`
	Response   json.RawMessage `json:"response,omitempty"`
	Call       json.RawMessage `json:"call,omitempty"`
	CallResult json.RawMessage `json:"call_result,omitempty"`
	Notify     json.RawMessage `json:"notify,omitempty"`
	Shutdown   json.RawMessage `json:"shutdown,omitempty"`
}

type sentMessage struct {
	CustomType string
	Content    string
}

type btwTestHost struct {
	t        *testing.T
	conn     net.Conn
	writeMu  sync.Mutex
	mu       sync.Mutex
	respCh   map[string]chan btwWireEnv
	handlers map[string]int
	sent     []sentMessage
	notifies []string
	done     chan struct{}
}

func startBtwHarness(t *testing.T, cwd string) (*btwTestHost, func()) {
	t.Helper()
	hostConn, extConn := net.Pipe()
	ext := Extension()
	errCh := make(chan error, 1)
	go func() { errCh <- ext.RunWithConn(extConn) }()

	h := &btwTestHost{
		t:        t,
		conn:     hostConn,
		respCh:   make(map[string]chan btwWireEnv),
		handlers: make(map[string]int),
		done:     make(chan struct{}),
	}

	regEnv, err := h.tryReadFrame()
	if err != nil {
		t.Fatalf("reading register frame: %v", err)
	}
	if regEnv.Type != "register" {
		t.Fatalf("expected register frame, got %q", regEnv.Type)
	}
	var reg struct {
		Handlers []struct {
			Event     string `json:"event"`
			HandlerID int    `json:"handler_id"`
		} `json:"handlers"`
	}
	_ = json.Unmarshal(regEnv.Register, &reg)
	for _, hd := range reg.Handlers {
		h.handlers[hd.Event] = hd.HandlerID
	}

	readyPayload, _ := json.Marshal(map[string]any{
		"cwd": cwd, "mode": "tui", "width": 120, "height": 40,
		"state": map[string]any{"hasUI": true, "model": map[string]any{"id": "porter-1", "provider": "porter"}},
	})
	h.writeFrame(btwWireEnv{Type: "ready", Ready: readyPayload})

	go func() {
		defer close(h.done)
		for {
			env, err := h.tryReadFrame()
			if err != nil {
				return
			}
			switch env.Type {
			case "response":
				h.mu.Lock()
				ch := h.respCh[env.ID]
				h.mu.Unlock()
				if ch != nil {
					ch <- env
				}
			case "call":
				var cm struct {
					Method string         `json:"method"`
					Args   map[string]any `json:"args"`
				}
				_ = json.Unmarshal(env.Call, &cm)
				h.handleCall(env.ID, cm.Method, cm.Args)
			case "notify":
				var nm struct {
					Method string         `json:"method"`
					Args   map[string]any `json:"args"`
				}
				_ = json.Unmarshal(env.Notify, &nm)
				if nm.Method == "ui.notify" {
					msg, _ := nm.Args["message"].(string)
					h.mu.Lock()
					h.notifies = append(h.notifies, msg)
					h.mu.Unlock()
				}
			}
		}
	}()

	cleanup := func() {
		sh, _ := json.Marshal(map[string]any{"reason": "done"})
		h.writeFrame(btwWireEnv{Type: "shutdown", Shutdown: sh})
		_ = hostConn.Close()
		_ = extConn.Close()
		<-h.done
		select {
		case <-errCh:
		case <-time.After(2 * time.Second):
		}
	}
	return h, cleanup
}

func (h *btwTestHost) handleCall(id, method string, args map[string]any) {
	var res any = map[string]any{"ok": true}
	switch method {
	case "ui.notify":
		msg, _ := args["message"].(string)
		h.mu.Lock()
		h.notifies = append(h.notifies, msg)
		h.mu.Unlock()
	case "sendMessage":
		if msg, ok := args["message"].(map[string]any); ok {
			ct, _ := msg["customType"].(string)
			content, _ := msg["content"].(string)
			h.mu.Lock()
			h.sent = append(h.sent, sentMessage{CustomType: ct, Content: content})
			h.mu.Unlock()
		}
	case "complete":
		res = map[string]any{"text": "Mocked side answer from host complete."}
	case "getSessionID":
		res = map[string]any{"sessionId": "btw-test-session"}
	}
	raw, _ := json.Marshal(res)
	cr, _ := json.Marshal(map[string]any{"result": json.RawMessage(raw)})
	h.writeFrame(btwWireEnv{Type: "call_result", ID: id, CallResult: cr})
}

func (h *btwTestHost) sendReq(id string, req map[string]any) map[string]any {
	h.t.Helper()
	ch := make(chan btwWireEnv, 1)
	h.mu.Lock()
	h.respCh[id] = ch
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.respCh, id)
		h.mu.Unlock()
	}()
	raw, _ := json.Marshal(req)
	h.writeFrame(btwWireEnv{Type: "request", ID: id, Request: raw})
	select {
	case resp := <-ch:
		var rm struct {
			Result map[string]any `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(resp.Response, &rm)
		if rm.Error != nil {
			h.t.Fatalf("request %s error: %s", id, rm.Error.Message)
		}
		return rm.Result
	case <-time.After(5 * time.Second):
		h.t.Fatalf("timeout on request %s", id)
		return nil
	}
}

func (h *btwTestHost) writeFrame(env btwWireEnv) {
	data, _ := json.Marshal(env)
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(data)))
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	_, _ = h.conn.Write(hdr[:])
	_, _ = h.conn.Write(data)
}

func (h *btwTestHost) tryReadFrame() (btwWireEnv, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(h.conn, hdr[:]); err != nil {
		return btwWireEnv{}, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	buf := make([]byte, n)
	if _, err := io.ReadFull(h.conn, buf); err != nil {
		return btwWireEnv{}, err
	}
	var env btwWireEnv
	_ = json.Unmarshal(buf, &env)
	return env, nil
}

func TestBtwIsolatedContextFilteringAndInject(t *testing.T) {
	t.Setenv("PIG_HOME", t.TempDir())
	h, cleanup := startBtwHarness(t, t.TempDir())
	defer cleanup()

	h.sendReq("ev-start", map[string]any{
		"method": "event", "event": "session_start", "handler_id": h.handlers["session_start"], "args": map[string]any{},
	})

	// Ask /btw, /btw:ask, and /btw:tangent questions.
	h.sendReq("cmd-btw", map[string]any{"method": "command", "tool": "btw", "args": "How does Go embed work?"})
	h.sendReq("cmd-ask", map[string]any{"method": "command", "tool": "btw:ask", "args": "Is go.mod read-only?"})
	h.sendReq("cmd-tan", map[string]any{"method": "command", "tool": "btw:tangent", "args": "What is 6*7?"})

	// /btw:history lists all 3 isolated exchanges.
	h.sendReq("cmd-hist", map[string]any{"method": "command", "tool": "btw:history", "args": ""})
	h.mu.Lock()
	lastHist := h.sent[len(h.sent)-1]
	h.mu.Unlock()
	if lastHist.CustomType != sideDisplayType || !strings.Contains(lastHist.Content, "3 exchanges") {
		t.Fatalf("unexpected /btw:history message: %+v", lastHist)
	}

	// /btw:inject emits a message with injectType (NOT filtered out of main context).
	h.sendReq("cmd-inj", map[string]any{"method": "command", "tool": "btw:inject", "args": ""})
	h.mu.Lock()
	lastInj := h.sent[len(h.sent)-1]
	h.mu.Unlock()
	if lastInj.CustomType != injectType || !strings.Contains(lastInj.Content, "What is 6*7?") {
		t.Fatalf("unexpected /btw:inject message: %+v", lastInj)
	}

	// EventContext MUST filter out sideDisplayType while keeping injectType and normal messages.
	ctxRes := h.sendReq("ev-ctx", map[string]any{
		"method": "event", "event": "context", "handler_id": h.handlers["context"],
		"args": map[string]any{
			"messages": []any{
				map[string]any{"role": "user", "content": "main question"},
				map[string]any{"customType": sideDisplayType, "content": "isolated side answer"},
				map[string]any{"customType": injectType, "content": lastInj.Content},
			},
		},
	})
	msgs, _ := ctxRes["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("expected sideDisplayType filtered out leaving 2 messages, got %d: %+v", len(msgs), msgs)
	}

	// /btw:clear wipes history.
	h.sendReq("cmd-clr", map[string]any{"method": "command", "tool": "btw:clear", "args": ""})
	h.sendReq("cmd-hist2", map[string]any{"method": "command", "tool": "btw:history", "args": ""})
	h.mu.Lock()
	afterClear := h.notifies[len(h.notifies)-1]
	h.mu.Unlock()
	if !strings.Contains(afterClear, "empty") {
		t.Fatalf("expected empty history after /btw:clear, got %q", afterClear)
	}
}
