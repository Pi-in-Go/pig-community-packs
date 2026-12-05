package pigbtw

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/MichaelKinsy/PiG/extensions/sdk"
)

const (
	statusKey       = "pig-btw"
	sideDisplayType = "pig-btw-side"     // Displayed to user, filtered OUT of main LLM context
	injectType      = "pig-btw-injected" // Explicitly injected into main context via /btw:inject
)

// CompletionFunc abstracts side-question completion so tests can inject a
// deterministic responder without a live provider.
type CompletionFunc func(ctx sdk.Context, mode SideMode, question string, mainSummary string) (string, error)

type btwRuntime struct {
	mu       sync.RWMutex
	thread   *SideThread
	complete CompletionFunc
}

func newBtwRuntime() *btwRuntime {
	return &btwRuntime{
		complete: defaultSideComplete,
	}
}

func (r *btwRuntime) resolveThread(ctx sdk.Context) *SideThread {
	r.mu.RLock()
	th := r.thread
	r.mu.RUnlock()
	if th != nil {
		return th
	}
	home, err := ctx.ConfigHome()
	if err != nil || strings.TrimSpace(home) == "" {
		if env := strings.TrimSpace(os.Getenv("PIG_HOME")); env != "" {
			home = env
		} else if uhome, uerr := os.UserHomeDir(); uerr == nil && uhome != "" {
			home = filepath.Join(uhome, ".pig")
		} else {
			home = os.TempDir()
		}
	}
	sid, _ := ctx.GetSessionID()
	sid = sanitizeFilename(sid)
	if sid == "" {
		sid = "default"
	}
	th = NewSideThread(filepath.Join(home, "btw", sid+".json"))
	r.mu.Lock()
	r.thread = th
	r.mu.Unlock()
	return th
}

// Extension constructs the pig-btw PiG extension (Go port of pi-btw).
func Extension() *sdk.Extension {
	ext := sdk.New("pig-btw")
	rt := newBtwRuntime()
	rt.registerLifecycle(ext)
	rt.registerCommands(ext)
	return ext
}

func (r *btwRuntime) registerLifecycle(ext *sdk.Extension) {
	ext.OnEvent(sdk.EventSessionStart, func(ctx sdk.Context, _ map[string]any) (any, error) {
		th := r.resolveThread(ctx)
		r.publishStatus(ctx, th)
		return nil, nil
	})

	// Keep side-thread display messages strictly isolated from main LLM context.
	// Messages explicitly injected with /btw:inject use injectType and pass through.
	ext.OnEvent(sdk.EventContext, func(_ sdk.Context, data map[string]any) (any, error) {
		rawMsgs, ok := data["messages"].([]any)
		if !ok || len(rawMsgs) == 0 {
			return nil, nil
		}
		filtered := make([]any, 0, len(rawMsgs))
		changed := false
		for _, item := range rawMsgs {
			if m, ok := item.(map[string]any); ok {
				if ct, _ := m["customType"].(string); ct == sideDisplayType {
					changed = true
					continue
				}
			}
			filtered = append(filtered, item)
		}
		if !changed {
			return nil, nil
		}
		return map[string]any{"messages": filtered}, nil
	})
}

func (r *btwRuntime) registerCommands(ext *sdk.Extension) {
	ext.Command("btw", "Ask a parallel side question without polluting main context: /btw <question>", func(ctx sdk.Context, args string) error {
		return r.handleSideQuestion(ctx, ModeDefault, args, false)
	})

	ext.Command("btw:ask", "Ask a read-only side question without modifying files or main context: /btw:ask <question>", func(ctx sdk.Context, args string) error {
		return r.handleSideQuestion(ctx, ModeAsk, args, true)
	})

	ext.Command("btw:tangent", "Ask a completely contextless tangent question: /btw:tangent <question>", func(ctx sdk.Context, args string) error {
		return r.handleSideQuestion(ctx, ModeTangent, args, true)
	})

	ext.Command("btw:history", "Show isolated BTW side-thread history", func(ctx sdk.Context, _ string) error {
		th := r.resolveThread(ctx)
		return sendSideOutput(ctx, FormatHistory(th.List()))
	})

	ext.Command("btw:inject", "Inject the most recent BTW side answer cleanly into the main conversation context", func(ctx sdk.Context, _ string) error {
		th := r.resolveThread(ctx)
		ex, snippet, err := th.MarkLastInjected()
		if err != nil {
			return sendSideOutput(ctx, "pig-btw inject: "+err.Error())
		}
		// Inject into main conversation history (NOT filtered by EventContext).
		_ = ctx.SendMessage(injectType, snippet, true, sdk.SendMessageOptions{TriggerTurn: sdk.Bool(false)})
		r.publishStatus(ctx, th)
		if ctx.HasUI() {
			ctx.Notify(fmt.Sprintf("Injected BTW #%d into main context.", ex.ID), "info")
		}
		return nil
	})

	ext.Command("btw:clear", "Clear the isolated BTW side-thread history", func(ctx sdk.Context, _ string) error {
		th := r.resolveThread(ctx)
		if err := th.Clear(); err != nil {
			return sendSideOutput(ctx, "pig-btw clear error: "+err.Error())
		}
		r.publishStatus(ctx, th)
		return sendSideOutput(ctx, "Cleared BTW side-thread history.")
	})
}

func (r *btwRuntime) handleSideQuestion(ctx sdk.Context, mode SideMode, rawArgs string, readOnly bool) error {
	question := strings.TrimSpace(rawArgs)
	if question == "" {
		return sendSideOutput(ctx, fmt.Sprintf("Usage: /%s <question>", commandNameForMode(mode)))
	}

	th := r.resolveThread(ctx)
	var mainSummary string
	if mode != ModeTangent {
		mainSummary = buildContextSummary(ctx, th.List())
	}

	r.mu.RLock()
	fn := r.complete
	r.mu.RUnlock()

	answer, err := fn(ctx, mode, question, mainSummary)
	if err != nil {
		// Graceful fallback so side questions never break the session when offline.
		answer = fmt.Sprintf("(side-thread recorded; live completion unavailable: %v)", err)
	}

	ex, recErr := th.Record(mode, question, answer, readOnly)
	if recErr != nil {
		return sendSideOutput(ctx, "pig-btw error: "+recErr.Error())
	}
	r.publishStatus(ctx, th)

	header := fmt.Sprintf("BTW #%d [%s]", ex.ID, ex.Mode)
	if ex.ReadOnly {
		header += " (read-only)"
	}
	body := fmt.Sprintf("%s\nQ: %s\nA: %s\n(Isolated from main context. Use /btw:inject to promote into main thread.)", header, ex.Question, ex.Answer)
	return sendSideOutput(ctx, body)
}

func (r *btwRuntime) publishStatus(ctx sdk.Context, th *SideThread) {
	n := len(th.List())
	if n == 0 {
		ctx.SetStatus(statusKey, "")
		return
	}
	ctx.SetStatus(statusKey, fmt.Sprintf("btw:%d", n))
}

func sendSideOutput(ctx sdk.Context, text string) error {
	if ctx.HasUI() && !strings.Contains(text, "\n") {
		ctx.Notify(text, "info")
		return nil
	}
	_ = ctx.SendMessage(sideDisplayType, text, true, sdk.SendMessageOptions{TriggerTurn: sdk.Bool(false)})
	return nil
}

func defaultSideComplete(ctx sdk.Context, mode SideMode, question string, mainSummary string) (string, error) {
	sysPrompt := "You are answering a concise side question (/btw) in parallel with the user's main session. Be direct and brief."
	switch mode {
	case ModeAsk:
		sysPrompt = "You are answering a read-only side question (/btw:ask). Do not suggest mutating actions; answer concisely based on context."
	case ModeTangent:
		sysPrompt = "You are answering a standalone, contextless tangent question (/btw:tangent). Answer concisely without assuming any prior session context."
	}

	userContent := question
	if mainSummary != "" && mode != ModeTangent {
		userContent = "Context:\n" + mainSummary + "\n\nSide question:\n" + question
	}

	modelID := strings.TrimSpace(ctx.Model())
	provider := strings.TrimSpace(ctx.ModelProvider())
	if modelID == "" {
		return fmt.Sprintf("[offline/%s] Recorded side question: %s", mode, question), nil
	}
	modelSpec := map[string]any{"id": modelID}
	if provider != "" {
		modelSpec["provider"] = provider
	}
	req := map[string]any{
		"systemPrompt": sysPrompt,
		"messages": []map[string]any{
			{"role": "user", "content": userContent},
		},
	}
	raw, err := ctx.Complete(modelSpec, req, nil)
	if err != nil {
		return "", err
	}
	text := extractCompletionText(raw)
	if text == "" {
		return "(empty side-thread response)", nil
	}
	return text, nil
}

func extractCompletionText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return strings.TrimSpace(string(raw))
	}
	if s, ok := obj["text"].(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	if s, ok := obj["content"].(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	if blocks, ok := obj["content"].([]any); ok {
		var parts []string
		for _, b := range blocks {
			if m, ok := b.(map[string]any); ok {
				if txt, _ := m["text"].(string); strings.TrimSpace(txt) != "" {
					parts = append(parts, strings.TrimSpace(txt))
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	if msg, ok := obj["message"].(map[string]any); ok {
		if rawMsg, err := json.Marshal(msg); err == nil {
			return extractCompletionText(rawMsg)
		}
	}
	return ""
}

func buildContextSummary(ctx sdk.Context, prior []SideExchange) string {
	var b strings.Builder
	if cwd := strings.TrimSpace(ctx.Cwd()); cwd != "" {
		b.WriteString("Working directory: " + cwd + "\n")
	}
	if len(prior) > 0 {
		start := 0
		if len(prior) > 3 {
			start = len(prior) - 3
		}
		b.WriteString("Recent side-thread exchanges:\n")
		for _, ex := range prior[start:] {
			b.WriteString(fmt.Sprintf("- Q: %s | A: %s\n", ex.Question, ex.Answer))
		}
	}
	return strings.TrimSpace(b.String())
}

func commandNameForMode(mode SideMode) string {
	switch mode {
	case ModeAsk:
		return "btw:ask"
	case ModeTangent:
		return "btw:tangent"
	default:
		return "btw"
	}
}

func sanitizeFilename(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, s)
}
