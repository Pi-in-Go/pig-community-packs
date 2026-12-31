package pigplanmode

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

func TestIsMutatingToolAndMutexStore(t *testing.T) {
	for _, blocked := range []string{"write", "edit", "bash", "apply_patch", "exec_command", "shell_command", "write_file", "delete_file"} {
		if !IsMutatingTool(blocked) {
			t.Fatalf("expected %q to be classified as mutating", blocked)
		}
	}
	for _, allowed := range []string{"read", "grep", "glob", "ls", "find", "update_plan", "sleep_remember"} {
		if IsMutatingTool(allowed) {
			t.Fatalf("expected %q to be allowed in read-only plan mode", allowed)
		}
	}

	mutexPath := filepath.Join(t.TempDir(), "workflow-mutex.json")
	ms := NewMutexStore(mutexPath)
	if err := ms.Acquire("s1", "/tmp/ws"); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	lock, err := ms.Read()
	if err != nil || lock == nil || lock.Owner != "pig-plan-mode" {
		t.Fatalf("unexpected lock: %+v err=%v", lock, err)
	}

	// Simulate another workflow holding the cooperative mutex.
	other := `{"owner":"other-workflow","mode":"review","pid":99999}`
	if err := os.WriteFile(mutexPath, []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ms.Acquire("s1", "/tmp/ws"); err == nil {
		t.Fatalf("expected Acquire to fail when another owner holds the mutex")
	}
	// Release must not delete another owner's mutex.
	if err := ms.Release(); err != nil {
		t.Fatalf("Release foreign mutex: %v", err)
	}
	if _, err := os.Stat(mutexPath); err != nil {
		t.Fatalf("Release deleted another owner's mutex file")
	}
}

type planWireEnv struct {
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

type planTestHost struct {
	t            *testing.T
	conn         net.Conn
	writeMu      sync.Mutex
	mu           sync.Mutex
	respCh       map[string]chan planWireEnv
	handlers     map[string]int
	outputs      []string
	statuses     map[string]string
	selectChoice string
	selectErr    bool
	selectClosed bool
	done         chan struct{}
}

func startPlanHarness(t *testing.T, cwd string) (*planTestHost, func()) {
	t.Helper()
	t.Setenv("PI_PLAN_MODE", "")
	hostConn, extConn := net.Pipe()
	ext := Extension()
	errCh := make(chan error, 1)
	go func() { errCh <- ext.RunWithConn(extConn) }()

	h := &planTestHost{
		t:        t,
		conn:     hostConn,
		respCh:   make(map[string]chan planWireEnv),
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
	h.writeFrame(planWireEnv{Type: "ready", Ready: readyPayload})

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
		h.writeFrame(planWireEnv{Type: "shutdown", Shutdown: sh})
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

func (h *planTestHost) handleCall(id, method string, args map[string]any) {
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
		res = map[string]any{"sessionId": "plan-test-session"}
	case "ui.select":
		h.mu.Lock()
		choice, closed, failed := h.selectChoice, h.selectClosed, h.selectErr
		h.mu.Unlock()
		if failed {
			cr, _ := json.Marshal(map[string]any{"error": map[string]any{"message": "host dialog failed"}})
			h.writeFrame(planWireEnv{Type: "call_result", ID: id, CallResult: cr})
			return
		}
		if closed {
			res = map[string]any{"ok": false}
		} else {
			res = map[string]any{"ok": true, "selected": choice}
		}
	}
	raw, _ := json.Marshal(res)
	cr, _ := json.Marshal(map[string]any{"result": json.RawMessage(raw)})
	h.writeFrame(planWireEnv{Type: "call_result", ID: id, CallResult: cr})
}

func (h *planTestHost) sendReq(id string, req map[string]any) map[string]any {
	h.t.Helper()
	ch := make(chan planWireEnv, 1)
	h.mu.Lock()
	h.respCh[id] = ch
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.respCh, id)
		h.mu.Unlock()
	}()
	raw, _ := json.Marshal(req)
	h.writeFrame(planWireEnv{Type: "request", ID: id, Request: raw})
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

func (h *planTestHost) writeFrame(env planWireEnv) {
	data, _ := json.Marshal(env)
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(data)))
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	_, _ = h.conn.Write(hdr[:])
	_, _ = h.conn.Write(data)
}

func (h *planTestHost) tryReadFrame() (planWireEnv, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(h.conn, hdr[:]); err != nil {
		return planWireEnv{}, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	buf := make([]byte, n)
	if _, err := io.ReadFull(h.conn, buf); err != nil {
		return planWireEnv{}, err
	}
	var env planWireEnv
	_ = json.Unmarshal(buf, &env)
	return env, nil
}

func (h *planTestHost) lastOutput() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.outputs) == 0 {
		return ""
	}
	return h.outputs[len(h.outputs)-1]
}

func TestPlanModeBlocksMutatingToolsAndTracksSteps(t *testing.T) {
	pigHome := t.TempDir()
	t.Setenv("PIG_HOME", pigHome)
	h, cleanup := startPlanHarness(t, t.TempDir())
	defer cleanup()

	h.sendReq("ev-start", map[string]any{
		"method": "event", "event": "session_start", "handler_id": h.handlers["session_start"], "args": map[string]any{},
	})

	// Enable plan mode.
	h.sendReq("cmd-on", map[string]any{"method": "command", "tool": "plan", "args": "on"})
	if !strings.Contains(h.lastOutput(), "Plan mode enabled") {
		t.Fatalf("unexpected /plan on output: %q", h.lastOutput())
	}

	// Cooperative mutex file must exist.
	mutexFile := filepath.Join(pigHome, "workflow-mutex.json")
	if _, err := os.Stat(mutexFile); err != nil {
		t.Fatalf("expected workflow-mutex.json to exist: %v", err)
	}

	extractBlocked := func(res map[string]any) bool {
		if b, _ := res["block"].(bool); b {
			return true
		}
		if inner, ok := res["_pigToolCallResult"].(map[string]any); ok {
			b, _ := inner["block"].(bool)
			return b
		}
		return false
	}

	// Mutating tools must be blocked on EventToolCall.
	for _, toolName := range []string{"write", "edit", "bash", "apply_patch", "exec_command"} {
		res := h.sendReq("tc-block-"+toolName, map[string]any{
			"method": "event", "event": "tool_call", "handler_id": h.handlers["tool_call"],
			"args": map[string]any{"toolName": toolName, "input": map[string]any{}},
		})
		if !extractBlocked(res) {
			t.Fatalf("expected tool %q to be blocked in plan mode, got %+v", toolName, res)
		}
	}

	// Read-only tool must be allowed.
	readRes := h.sendReq("tc-allow-read", map[string]any{
		"method": "event", "event": "tool_call", "handler_id": h.handlers["tool_call"],
		"args": map[string]any{"toolName": "read", "input": map[string]any{"path": "README.md"}},
	})
	if extractBlocked(readRes) {
		t.Fatalf("expected read tool to be allowed, got %+v", readRes)
	}
	// update_plan tracks steps.
	planRes := h.sendReq("tool-plan", map[string]any{
		"method": "tool_call", "tool": "update_plan", "tool_call_id": "tc-plan-1",
		"args": map[string]any{
			"explanation": "Audit codebase",
			"plan": []map[string]any{
				{"step": "Read docs", "status": "completed"},
				{"step": "Draft architecture", "status": "in_progress"},
			},
		},
	})
	if isErr, _ := planRes["is_error"].(bool); isErr {
		t.Fatalf("update_plan failed: %+v", planRes)
	}

	// /plan status shows steps & mutex.
	h.sendReq("cmd-status", map[string]any{"method": "command", "tool": "plan", "args": "status"})
	if out := h.lastOutput(); !strings.Contains(out, "Plan Mode: ON") || !strings.Contains(out, "Draft architecture") || !strings.Contains(out, "Workflow Mutex: held by pig-plan-mode") {
		t.Fatalf("unexpected /plan status output: %q", out)
	}

	// /plan off disables blocking and releases mutex.
	h.sendReq("cmd-off", map[string]any{"method": "command", "tool": "plan", "args": "off"})
	if _, err := os.Stat(mutexFile); !os.IsNotExist(err) {
		t.Fatalf("expected workflow-mutex.json to be removed after /plan off")
	}
	allowAfterOff := h.sendReq("tc-after-off", map[string]any{
		"method": "event", "event": "tool_call", "handler_id": h.handlers["tool_call"],
		"args": map[string]any{"toolName": "write", "input": map[string]any{}},
	})
	if extractBlocked(allowAfterOff) {
		t.Fatalf("expected write to be allowed after /plan off, got %+v", allowAfterOff)
	}

	// /plan clear wipes steps.
	h.sendReq("cmd-clear", map[string]any{"method": "command", "tool": "plan", "args": "clear"})
	h.sendReq("cmd-status-2", map[string]any{"method": "command", "tool": "plan", "args": "status"})
	if out := h.lastOutput(); !strings.Contains(out, "No plan steps recorded yet") {
		t.Fatalf("expected cleared plan, got %q", out)
	}
}

func TestPlanModeQuestionAndCompleteToolsAndAliases(t *testing.T) {
	pigHome := t.TempDir()
	t.Setenv("PIG_HOME", pigHome)
	h, cleanup := startPlanHarness(t, t.TempDir())
	defer cleanup()

	h.sendReq("ev-start", map[string]any{
		"method": "event", "event": "session_start", "handler_id": h.handlers["session_start"], "args": map[string]any{},
	})

	extractBlockReason := func(res map[string]any) (bool, string) {
		if b, _ := res["block"].(bool); b {
			r, _ := res["reason"].(string)
			return true, r
		}
		if inner, ok := res["_pigToolCallResult"].(map[string]any); ok {
			b, _ := inner["block"].(bool)
			r, _ := inner["reason"].(string)
			return b, r
		}
		return false, ""
	}

	// While Plan mode is inactive, plan_mode_question and plan_mode_complete must be blocked on EventToolCall.
	for _, tn := range []string{"plan_mode_question", "plan_mode_complete"} {
		res := h.sendReq("tc-inactive-"+tn, map[string]any{
			"method": "event", "event": "tool_call", "handler_id": h.handlers["tool_call"],
			"args": map[string]any{"toolName": tn, "input": map[string]any{}},
		})
		blocked, reason := extractBlockReason(res)
		wantReason := tn + " is only available while Plan mode is active."
		if !blocked || reason != wantReason {
			t.Fatalf("expected %s blocked with %q, got blocked=%v reason=%q", tn, wantReason, blocked, reason)
		}
	}

	// Enable via upstream alias /plan start.
	h.sendReq("cmd-start", map[string]any{"method": "command", "tool": "plan", "args": "start"})
	if !strings.Contains(h.lastOutput(), "Plan mode enabled") {
		t.Fatalf("unexpected /plan start output: %q", h.lastOutput())
	}

	// While active, plan_mode_question and plan_mode_complete are allowed on EventToolCall.
	for _, tn := range []string{"plan_mode_question", "plan_mode_complete"} {
		res := h.sendReq("tc-active-"+tn, map[string]any{
			"method": "event", "event": "tool_call", "handler_id": h.handlers["tool_call"],
			"args": map[string]any{"toolName": tn, "input": map[string]any{}},
		})
		if blocked, _ := extractBlockReason(res); blocked {
			t.Fatalf("expected %s to be allowed while active, got %+v", tn, res)
		}
	}

	// Invalid plan_mode_question returns invalid_input JSON payload.
	qBad := h.sendReq("tool-q-bad", map[string]any{
		"method": "tool_call", "tool": "plan_mode_question", "tool_call_id": "tc-q-bad",
		"args": map[string]any{"questions": []any{}},
	})
	if content, _ := qBad["content"].(string); !strings.Contains(content, `"invalid_input"`) {
		t.Fatalf("expected invalid_input for empty questions, got %+v", qBad)
	}

	// Empty plan_mode_complete fails.
	cBad := h.sendReq("tool-c-bad", map[string]any{
		"method": "tool_call", "tool": "plan_mode_complete", "tool_call_id": "tc-c-bad",
		"args": map[string]any{"plan": "   "},
	})
	if isErr, _ := cBad["is_error"].(bool); !isErr {
		t.Fatalf("expected empty plan_mode_complete to error, got %+v", cBad)
	}

	// Valid plan_mode_complete stores plan and formats Proposed Plan.
	cOk := h.sendReq("tool-c-ok", map[string]any{
		"method": "tool_call", "tool": "plan_mode_complete", "tool_call_id": "tc-c-ok",
		"args": map[string]any{"plan": "1. Inspect\n2. Verify"},
	})
	if isErr, _ := cOk["is_error"].(bool); isErr {
		t.Fatalf("plan_mode_complete failed: %+v", cOk)
	}
	if content, _ := cOk["content"].(string); !strings.Contains(content, "**Proposed Plan**") || !strings.Contains(content, "1. Inspect") {
		t.Fatalf("unexpected plan_mode_complete content: %+v", cOk)
	}

	// /plan show renders the stored completed plan.
	h.sendReq("cmd-show", map[string]any{"method": "command", "tool": "plan", "args": "show"})
	if !strings.Contains(h.lastOutput(), "**Proposed Plan**") || !strings.Contains(h.lastOutput(), "2. Verify") {
		t.Fatalf("unexpected /plan show output: %q", h.lastOutput())
	}

	// Disable via upstream alias /plan exit.
	h.sendReq("cmd-exit", map[string]any{"method": "command", "tool": "plan", "args": "exit"})
	if !strings.Contains(h.lastOutput(), "Plan mode disabled") {
		t.Fatalf("unexpected /plan exit output: %q", h.lastOutput())
	}
}

func TestPlanModeStartsFromEnvAndAllowsReadOnlyBash(t *testing.T) {
	pigHome := t.TempDir()
	t.Setenv("PIG_HOME", pigHome)
	h, cleanup := startPlanHarness(t, t.TempDir())
	defer cleanup()
	t.Setenv("PI_PLAN_MODE", "1")

	h.sendReq("ev-start", map[string]any{
		"method": "event", "event": "session_start", "handler_id": h.handlers["session_start"], "args": map[string]any{},
	})
	h.sendReq("cmd-status", map[string]any{"method": "command", "tool": "plan", "args": "status"})
	if out := h.lastOutput(); !strings.Contains(out, "Plan Mode: ON") {
		t.Fatalf("expected PI_PLAN_MODE to start plan mode, got %q", out)
	}

	blocked := func(res map[string]any) bool {
		if b, _ := res["block"].(bool); b {
			return true
		}
		if inner, ok := res["_pigToolCallResult"].(map[string]any); ok {
			b, _ := inner["block"].(bool)
			return b
		}
		return false
	}
	safeRes := h.sendReq("tc-bash-safe", map[string]any{
		"method": "event", "event": "tool_call", "handler_id": h.handlers["tool_call"],
		"args": map[string]any{"toolName": "bash", "input": map[string]any{"command": "git status --short && git diff --check"}},
	})
	if blocked(safeRes) {
		t.Fatalf("expected read-only bash command to be allowed, got %+v", safeRes)
	}
	dangerRes := h.sendReq("tc-bash-danger", map[string]any{
		"method": "event", "event": "tool_call", "handler_id": h.handlers["tool_call"],
		"args": map[string]any{"toolName": "bash", "input": map[string]any{"command": "rm -rf build"}},
	})
	if !blocked(dangerRes) {
		t.Fatalf("expected mutating bash command to be blocked, got %+v", dangerRes)
	}
}

func TestPlanModeQuestionRoutingFailureAndTruncation(t *testing.T) {
	pigHome := t.TempDir()
	t.Setenv("PIG_HOME", pigHome)
	h, cleanup := startPlanHarness(t, t.TempDir())
	defer cleanup()
	h.sendReq("ev-start", map[string]any{
		"method": "event", "event": "session_start", "handler_id": h.handlers["session_start"], "args": map[string]any{},
	})
	h.sendReq("cmd-start", map[string]any{"method": "command", "tool": "plan", "args": "start"})

	// Question counts are uncapped; empty lists still fail with the new message.
	if _, err := ParsePlanModeQuestions(map[string]any{"questions": []any{}}); err == nil || err.Error() != "questions must contain at least one item" {
		t.Fatalf("unexpected empty questions error: %v", err)
	}
	batch := make([]any, 12)
	for i := range batch {
		batch[i] = map[string]any{
			"id":       "q_" + string(rune('a'+i)),
			"header":   "Scope",
			"question": "Choose one?",
			"options": []any{
				map[string]any{"label": "A", "description": "first"},
				map[string]any{"label": "B", "description": "second"},
			},
		}
	}
	if qs, err := ParsePlanModeQuestions(map[string]any{"questions": batch}); err != nil || len(qs) != 12 {
		t.Fatalf("expected 12 questions accepted, got %d err=%v", len(qs), err)
	}

	h.mu.Lock()
	h.selectChoice = "A — first"
	h.mu.Unlock()
	okRes := h.sendReq("call-q-ok", map[string]any{
		"method": "tool_call", "tool": "plan_mode_question", "tool_call_id": "call-q-ok",
		"args": map[string]any{"questions": batch},
	})
	if isErr, _ := okRes["is_error"].(bool); isErr {
		t.Fatalf("unexpected question failure: %+v", okRes)
	}
	var okPayload map[string]any
	_ = json.Unmarshal([]byte(strValOf(okRes, "content")), &okPayload)
	if okPayload["cancelled"] != false || len(okPayload["answers"].([]any)) != 12 {
		t.Fatalf("unexpected answers payload: %+v", okPayload)
	}

	// Host dialog errors are tool errors, not user cancellations.
	h.mu.Lock()
	h.selectErr = true
	h.mu.Unlock()
	failRes := h.sendReq("call-q-fail", map[string]any{
		"method": "tool_call", "tool": "plan_mode_question", "tool_call_id": "call-q-fail",
		"args": map[string]any{"questions": batch[:1]},
	})
	if isErr, _ := failRes["is_error"].(bool); !isErr || !strings.Contains(strValOf(failRes, "content"), "questionnaire_failed") {
		t.Fatalf("expected questionnaire_failed tool error, got %+v", failRes)
	}

	// Closing without answers is still a cancellation.
	h.mu.Lock()
	h.selectErr = false
	h.selectClosed = true
	h.mu.Unlock()
	cancelRes := h.sendReq("call-q-cancel", map[string]any{
		"method": "tool_call", "tool": "plan_mode_question", "tool_call_id": "call-q-cancel",
		"args": map[string]any{"questions": batch[:1]},
	})
	if isErr, _ := cancelRes["is_error"].(bool); isErr || !strings.Contains(strValOf(cancelRes, "content"), `"cancelled": true`) {
		t.Fatalf("expected cancelled result, got %+v", cancelRes)
	}

	// Answers beyond Pi's tool byte budget are compacted, bounded, and flagged.
	h.mu.Lock()
	h.selectClosed = false
	h.selectChoice = strings.Repeat("x", 4000)
	h.mu.Unlock()
	longBatch := make([]any, 80)
	longQuestion := strings.Repeat("Format decision. ", 100)
	for i := range longBatch {
		longBatch[i] = map[string]any{
			"id":       "long_" + string(rune('a'+i%26)),
			"header":   "Format",
			"question": longQuestion,
			"options": []any{
				map[string]any{"label": "A", "description": "first"},
				map[string]any{"label": "B", "description": "second"},
			},
		}
	}
	truncRes := h.sendReq("call-q-long", map[string]any{
		"method": "tool_call", "tool": "plan_mode_question", "tool_call_id": "call-q-long",
		"args": map[string]any{"questions": longBatch},
	})
	content := strValOf(truncRes, "content")
	if len(content) > planModeToolMaxBytes {
		t.Fatalf("question content exceeded tool budget: %d bytes", len(content))
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(content), &payload); err != nil {
		t.Fatalf("parse compact payload: %v (%q)", err, content)
	}
	if payload["truncated"] != true || payload["totalAnswers"].(float64) != 80 {
		t.Fatalf("expected truncated envelope, got %+v", payload)
	}
	shown := payload["answers"].([]any)
	if len(shown) == 0 || len(shown) >= 80 {
		t.Fatalf("expected partial answers, got %d", len(shown))
	}
	if term, _ := truncRes["terminate"].(bool); !term {
		t.Fatalf("expected terminate on truncated question result, got %+v", truncRes)
	}
	h.mu.Lock()
	outputs := append([]string(nil), h.outputs...)
	h.mu.Unlock()
	foundNotice := false
	for _, out := range outputs {
		if strings.Contains(out, "The model did not receive answers to ") {
			foundNotice = true
			break
		}
	}
	if !foundNotice {
		t.Fatalf("expected overflow notification, got outputs %+v", outputs)
	}
}

func strValOf(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}
