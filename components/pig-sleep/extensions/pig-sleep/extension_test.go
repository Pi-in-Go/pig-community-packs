package pigsleep

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSecretRedaction(t *testing.T) {
	pemKey := "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA1234567890abcdef\n-----END RSA PRIVATE KEY-----"
	input := strings.Join([]string{
		"Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.supersecret.token",
		"OpenAI key sk-proj-abc1234567890XYZ987654321",
		"GitHub token ghp_1234567890abcdefghij1234567890",
		"api_key=supersecretvalue123",
		pemKey,
	}, "\n")

	redacted := RedactSecrets(input)
	for _, leaked := range []string{
		"eyJhbGciOiJIUzI1NiJ9",
		"sk-proj-abc1234567890XYZ987654321",
		"ghp_1234567890abcdefghij1234567890",
		"supersecretvalue123",
		"MIIEpAIBAAKCAQEA1234567890abcdef",
	} {
		if strings.Contains(redacted, leaked) {
			t.Fatalf("secret leaked after RedactSecrets: %q in %q", leaked, redacted)
		}
	}
	if !strings.Contains(redacted, "[REDACTED:PRIVATE_KEY]") || !strings.Contains(redacted, "[REDACTED:API_KEY]") {
		t.Fatalf("expected redaction markers, got: %q", redacted)
	}
}

func TestNearDuplicateRequiresVocabularyAndPhrasing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sleep")
	st := NewMemoryStore(dir)

	// A paraphrase that keeps the same phrasing is a restatement even though
	// its token overlap falls below the old 0.6 bar.
	first := "socket ci scans only the current working directory, so a scan started from the repo root misses the per-app lockfiles"
	second := "socket ci scans the current working directory only, so a scan started from the repo root misses the lockfiles in each app"
	if _, dedup, err := st.AddT1(KindFact, "", first, 0.7, nil); err != nil || dedup {
		t.Fatalf("first AddT1: dedup=%v err=%v", dedup, err)
	}
	if _, dedup, err := st.AddT1(KindFact, "", second, 0.7, []string{"sess-other"}); err != nil || !dedup {
		t.Fatalf("expected paraphrase to deduplicate: dedup=%v err=%v", dedup, err)
	}

	// Sharing subject vocabulary is not enough: the phrasing bar keeps two
	// different claims apart.
	st2 := NewMemoryStore(filepath.Join(t.TempDir(), "sleep2"))
	if _, dedup, err := st2.AddT1(KindWarning, "", "Against the okayr cluster the service uses, five indexes do not exist and every query that names one returns a 404", 0.7, nil); err != nil || dedup {
		t.Fatalf("warning AddT1: dedup=%v err=%v", dedup, err)
	}
	if _, dedup, err := st2.AddT1(KindFact, "", "The key-result ids that go dark when that same cluster is missing its indexes map as follows: 4.1.19 to the ebpf metric, 4.1.21 to the mr merge count", 0.7, nil); err != nil || dedup {
		t.Fatalf("expected different claim to stay distinct: dedup=%v err=%v", dedup, err)
	}
	t1, err := st2.LoadT1()
	if err != nil || len(t1) != 2 {
		t.Fatalf("expected 2 distinct T1 entries, got %d (err=%v)", len(t1), err)
	}

	// Dream deduplication uses the same double bar.
	st3 := NewMemoryStore(filepath.Join(t.TempDir(), "sleep3"))
	for _, summary := range []string{first, second} {
		if _, err := st3.AppendT0(T0Capture{SessionID: "s", Summary: summary}); err != nil {
			t.Fatalf("AppendT0: %v", err)
		}
	}
	rep, err := st3.Dream()
	if err != nil || rep.AddedT1 != 1 || rep.Deduplicated != 1 {
		t.Fatalf("unexpected Dream report: %+v err=%v", rep, err)
	}
}

func TestMemoryStoreT0T1T2LifecycleAndContradictions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sleep")
	st := NewMemoryStore(dir)

	// 1. Append T0 captures including a secret and a duplicate observation.
	c1, err := st.AppendT0(T0Capture{
		SessionID: "sess-1",
		Summary:   "Prefer gofmt on save; token Bearer secretToken123456789",
		Tools:     []string{"edit"},
	})
	if err != nil {
		t.Fatalf("AppendT0 c1: %v", err)
	}
	if strings.Contains(c1.Summary, "secretToken123456789") {
		t.Fatalf("T0 capture leaked Bearer token: %q", c1.Summary)
	}

	// Duplicate observation should be deduplicated during Dream.
	if _, err := st.AppendT0(T0Capture{
		SessionID: "sess-1",
		Summary:   "Prefer gofmt on save; token Bearer anotherSecret99999",
	}); err != nil {
		t.Fatalf("AppendT0 dup: %v", err)
	}

	// Contradictory observation on same topic.
	if _, err := st.AppendT0(T0Capture{
		SessionID: "sess-1",
		Summary:   "Never use gofmt on save in legacy generated files",
	}); err != nil {
		t.Fatalf("AppendT0 contra: %v", err)
	}

	// 2. Dream distills T0 -> T1 with deduplication & contradiction flagging.
	rep, err := st.Dream()
	if err != nil {
		t.Fatalf("Dream: %v", err)
	}
	if rep.ProcessedT0 != 3 || rep.AddedT1 != 2 || rep.Deduplicated != 1 || rep.Contradictions != 1 {
		t.Fatalf("unexpected Dream report: %+v", rep)
	}

	t1, err := st.LoadT1()
	if err != nil || len(t1) != 2 {
		t.Fatalf("expected 2 T1 entries, got %d (err=%v)", len(t1), err)
	}
	if t1[0].Kind != KindPreference {
		t.Fatalf("expected first T1 entry kind=preference, got %q", t1[0].Kind)
	}
	if t1[1].Kind != KindWarning || len(t1[1].Contradictions) == 0 {
		t.Fatalf("expected second T1 entry kind=warning with contradiction, got %+v", t1[1])
	}

	// 3. Approve first T1 -> T2 permanent memory.
	approved, err := st.Approve(t1[0].ID)
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if approved.ApprovedAt == nil {
		t.Fatalf("expected ApprovedAt to be set")
	}

	// 4. Reject second T1 entry.
	rejected, tier, err := st.Reject(t1[1].ID)
	if err != nil {
		t.Fatalf("Reject: %v", err)
	}
	if tier != "t1" || rejected.ID != t1[1].ID {
		t.Fatalf("unexpected reject result: tier=%s id=%s", tier, rejected.ID)
	}

	// 5. Verify status & T2 system context formatting.
	status, err := st.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.T0Total != 3 || status.T0Pending != 0 || status.T1Count != 0 || status.T2Count != 1 {
		t.Fatalf("unexpected status: %+v", status)
	}

	t2, err := st.LoadT2()
	if err != nil || len(t2) != 1 {
		t.Fatalf("expected 1 T2 entry, got %d (err=%v)", len(t2), err)
	}
	sysCtx := FormatT2SystemContext(t2)
	if !strings.Contains(sysCtx, "Approved Persistent Memories") || !strings.Contains(sysCtx, "[preference]") {
		t.Fatalf("unexpected FormatT2SystemContext: %q", sysCtx)
	}

	// Verify on-disk files exist in <dir> and never contain raw secret.
	for _, fn := range []string{"t0-capture.jsonl", "t1-provisional.json", "t2-approved.json"} {
		raw, err := os.ReadFile(filepath.Join(dir, fn))
		if err != nil {
			t.Fatalf("expected %s on disk: %v", fn, err)
		}
		if strings.Contains(string(raw), "secretToken123456789") {
			t.Fatalf("%s leaked raw secret", fn)
		}
	}
}

// ── Extension wire harness tests ─────────────────────────────────────────────
type sleepWireEnv struct {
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

type sleepTestHost struct {
	t        *testing.T
	conn     net.Conn
	writeMu  sync.Mutex
	mu       sync.Mutex
	respCh   map[string]chan sleepWireEnv
	handlers map[string]int
	outputs  []string
	statuses map[string]string
	done     chan struct{}
}

func startSleepHarness(t *testing.T, cwd string) (*sleepTestHost, func()) {
	t.Helper()
	hostConn, extConn := net.Pipe()
	ext := Extension()
	errCh := make(chan error, 1)
	go func() { errCh <- ext.RunWithConn(extConn) }()

	h := &sleepTestHost{
		t:        t,
		conn:     hostConn,
		respCh:   make(map[string]chan sleepWireEnv),
		handlers: make(map[string]int),
		statuses: make(map[string]string),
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
	h.writeFrame(sleepWireEnv{Type: "ready", Ready: readyPayload})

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
				if nm.Method == "ui.setStatus" {
					k, _ := nm.Args["key"].(string)
					v, _ := nm.Args["text"].(string)
					h.mu.Lock()
					h.statuses[k] = v
					h.mu.Unlock()
				} else if nm.Method == "ui.notify" {
					msg, _ := nm.Args["message"].(string)
					h.mu.Lock()
					h.outputs = append(h.outputs, msg)
					h.mu.Unlock()
				}
			}
		}
	}()

	cleanup := func() {
		sh, _ := json.Marshal(map[string]any{"reason": "done"})
		h.writeFrame(sleepWireEnv{Type: "shutdown", Shutdown: sh})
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

func (h *sleepTestHost) handleCall(id, method string, args map[string]any) {
	var res any = map[string]any{"ok": true}
	switch method {
	case "ui.notify":
		msg, _ := args["message"].(string)
		h.mu.Lock()
		h.outputs = append(h.outputs, msg)
		h.mu.Unlock()
	case "ui.setStatus":
		k, _ := args["key"].(string)
		v, _ := args["text"].(string)
		h.mu.Lock()
		h.statuses[k] = v
		h.mu.Unlock()
	case "sendMessage":
		var content string
		if msg, ok := args["message"].(map[string]any); ok {
			content, _ = msg["content"].(string)
		}
		h.mu.Lock()
		h.outputs = append(h.outputs, content)
		h.mu.Unlock()
	case "getSessionID":
		res = map[string]any{"sessionId": "sleep-test-session"}
	}
	raw, _ := json.Marshal(res)
	cr, _ := json.Marshal(map[string]any{"result": json.RawMessage(raw)})
	h.writeFrame(sleepWireEnv{Type: "call_result", ID: id, CallResult: cr})
}

func (h *sleepTestHost) sendReq(id string, req map[string]any) map[string]any {
	h.t.Helper()
	ch := make(chan sleepWireEnv, 1)
	h.mu.Lock()
	h.respCh[id] = ch
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.respCh, id)
		h.mu.Unlock()
	}()
	raw, _ := json.Marshal(req)
	h.writeFrame(sleepWireEnv{Type: "request", ID: id, Request: raw})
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

func (h *sleepTestHost) writeFrame(env sleepWireEnv) {
	data, _ := json.Marshal(env)
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(data)))
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	_, _ = h.conn.Write(hdr[:])
	_, _ = h.conn.Write(data)
}

func (h *sleepTestHost) tryReadFrame() (sleepWireEnv, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(h.conn, hdr[:]); err != nil {
		return sleepWireEnv{}, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	buf := make([]byte, n)
	if _, err := io.ReadFull(h.conn, buf); err != nil {
		return sleepWireEnv{}, err
	}
	var env sleepWireEnv
	_ = json.Unmarshal(buf, &env)
	return env, nil
}

func (h *sleepTestHost) lastOutput() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.outputs) == 0 {
		return ""
	}
	return h.outputs[len(h.outputs)-1]
}

func TestSleepExtensionEndToEndCommandsToolAndEvents(t *testing.T) {
	pigHome := t.TempDir()
	t.Setenv("PIG_HOME", pigHome)
	h, cleanup := startSleepHarness(t, t.TempDir())
	defer cleanup()

	// 1. session_start + turn_end auto capture with secret redaction.
	h.sendReq("ev-start", map[string]any{
		"method": "event", "event": "session_start", "handler_id": h.handlers["session_start"], "args": map[string]any{},
	})
	h.sendReq("ev-turn", map[string]any{
		"method": "event", "event": "turn_end", "handler_id": h.handlers["turn_end"],
		"args": map[string]any{
			"message": map[string]any{"content": "Always run go test -race; api_key=topsecret98765"},
		},
	})

	// 2. /sleep dream distills T0 -> T1.
	h.sendReq("cmd-dream", map[string]any{"method": "command", "tool": "sleep", "args": "dream"})
	if out := h.lastOutput(); !strings.Contains(out, "processed=1") || !strings.Contains(out, "added=1") {
		t.Fatalf("unexpected /sleep dream output: %q", out)
	}

	// 3. sleep_remember tool adds another T1 candidate.
	toolRes := h.sendReq("tool-rem", map[string]any{
		"method": "tool_call", "tool": "sleep_remember", "tool_call_id": "tc-1",
		"args": map[string]any{
			"kind":       "fact",
			"topic":      "repo-lang",
			"content":    "Repository uses pure Go with zero Python dependency",
			"confidence": 0.9,
		},
	})
	if isErr, _ := toolRes["is_error"].(bool); isErr {
		t.Fatalf("sleep_remember failed: %+v", toolRes)
	}
	details, _ := toolRes["details"].(map[string]any)
	memID, _ := details["id"].(string)
	if memID == "" {
		t.Fatalf("expected memory id in details: %+v", toolRes)
	}

	// 4. /sleep approve <id> promotes to T2.
	h.sendReq("cmd-approve", map[string]any{"method": "command", "tool": "sleep", "args": "approve " + memID})
	if out := h.lastOutput(); !strings.Contains(out, "Approved "+memID) {
		t.Fatalf("unexpected /sleep approve output: %q", out)
	}

	// 5. /sleep status & /sleep list t2 reflect T2 memory.
	h.sendReq("cmd-status", map[string]any{"method": "command", "tool": "sleep", "args": "status"})
	if out := h.lastOutput(); !strings.Contains(out, "T2 approved: 1") {
		t.Fatalf("unexpected /sleep status output: %q", out)
	}
	h.sendReq("cmd-list", map[string]any{"method": "command", "tool": "sleep", "args": "list t2"})
	if out := h.lastOutput(); !strings.Contains(out, "pure Go with zero Python dependency") {
		t.Fatalf("unexpected /sleep list t2 output: %q", out)
	}

	// 6. /sleep reject <id> removes T2 entry cleanly.
	h.sendReq("cmd-reject", map[string]any{"method": "command", "tool": "sleep", "args": "reject " + memID})
	if out := h.lastOutput(); !strings.Contains(out, "Rejected "+memID) {
		t.Fatalf("unexpected /sleep reject output: %q", out)
	}
}

func TestPipelinePayloadGuardAndQuotedNotePreservation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sleep")
	st := NewMemoryStore(dir)

	// Internal pipeline payloads must be rejected from T0 and T1, while notes quoting a marker pass.
	for _, internal := range []string{
		"<provisional-memory unverified=\"true\">\n- cached fact\n</provisional-memory>",
		"<sleep-internal-instructions>\nDistill\n</sleep-internal-instructions>",
		"<instructions>\n# Replay task runner (layer 3 measurement)\nInternal",
		"## Approved Persistent Memories (pig-sleep T2)\n- [fact] injected",
	} {
		if _, err := st.AppendT0(T0Capture{Summary: internal}); err == nil {
			t.Fatalf("expected AppendT0 to reject internal payload %q", internal)
		}
		if _, _, err := st.AddT1(KindFact, "internal", internal, 0.8, nil); err == nil {
			t.Fatalf("expected AddT1 to reject internal payload %q", internal)
		}
	}

	quoted := "The renderer emits a `<provisional-memory>` frame."
	if _, err := st.AppendT0(T0Capture{Summary: quoted}); err != nil {
		t.Fatalf("expected quoted marker note to be captured, got %v", err)
	}
	rep, err := st.Dream()
	if err != nil || rep.AddedT1 != 1 {
		t.Fatalf("expected Dream to distill quoted note, got rep=%+v err=%v", rep, err)
	}

	// FormatT2SystemContext must skip empty or pipeline-payload entries.
	ctx := FormatT2SystemContext([]MemoryEntry{
		{ID: "empty", Kind: KindFact, Content: "   "},
		{ID: "leak", Kind: KindFact, Content: "<instructions>\n# Sleep consolidation\nleak"},
		{ID: "real", Kind: KindFact, Content: quoted},
	})
	if !strings.Contains(ctx, quoted) || strings.Contains(ctx, "leak") {
		t.Fatalf("unexpected FormatT2SystemContext output: %q", ctx)
	}

	// SLEEP_LLM_INVOKED=1 must suppress turn_end auto-capture on the wire.
	pigHome := t.TempDir()
	t.Setenv("PIG_HOME", pigHome)
	t.Setenv("SLEEP_LLM_INVOKED", "1")
	h, cleanup := startSleepHarness(t, t.TempDir())
	defer cleanup()
	h.sendReq("ev-start", map[string]any{
		"method": "event", "event": "session_start", "handler_id": h.handlers["session_start"], "args": map[string]any{},
	})
	h.sendReq("ev-turn", map[string]any{
		"method": "event", "event": "turn_end", "handler_id": h.handlers["turn_end"],
		"args": map[string]any{"message": map[string]any{"content": "Internal nested sleep call"}},
	})
	h.sendReq("cmd-status", map[string]any{"method": "command", "tool": "sleep", "args": "status"})
	if out := h.lastOutput(); !strings.Contains(out, "T0 captures: 0 total") {
		t.Fatalf("expected SLEEP_LLM_INVOKED=1 to suppress T0 capture, got %q", out)
	}
}
