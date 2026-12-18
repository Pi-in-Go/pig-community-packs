package pigsleep

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Pi-in-Go/PiG/extensions/sdk"
)

const (
	statusKey  = "pig-sleep"
	outputType = "pig-sleep-output"
)

type sleepRuntime struct {
	mu    sync.RWMutex
	store *MemoryStore
}

func newSleepRuntime() *sleepRuntime {
	return &sleepRuntime{}
}

func (r *sleepRuntime) resolveStore(ctx sdk.Context) (*MemoryStore, error) {
	r.mu.RLock()
	st := r.store
	r.mu.RUnlock()
	if st != nil {
		return st, nil
	}

	home, err := ctx.ConfigHome()
	if err != nil || strings.TrimSpace(home) == "" {
		if env := strings.TrimSpace(os.Getenv("PIG_HOME")); env != "" {
			home = env
		} else if uhome, uerr := os.UserHomeDir(); uerr == nil && uhome != "" {
			home = filepath.Join(uhome, ".pig")
		} else {
			return nil, fmt.Errorf("cannot resolve pig config home: %w", err)
		}
	}
	st = NewMemoryStore(filepath.Join(home, "sleep"))
	r.mu.Lock()
	r.store = st
	r.mu.Unlock()
	return st, nil
}

// Extension constructs the pig-sleep PiG extension (Go port of pi-sleep-agent).
func Extension() *sdk.Extension {
	ext := sdk.New("pig-sleep")
	rt := newSleepRuntime()
	rt.registerLifecycle(ext)
	rt.registerTools(ext)
	rt.registerCommands(ext)
	return ext
}

func (r *sleepRuntime) registerLifecycle(ext *sdk.Extension) {
	ext.OnEvent(sdk.EventSessionStart, func(ctx sdk.Context, _ map[string]any) (any, error) {
		st, err := r.resolveStore(ctx)
		if err != nil {
			return nil, nil
		}
		r.publishStatus(ctx, st)
		return nil, nil
	})

	// Inject T2 approved memories as concise system context.
	ext.OnEvent(sdk.EventBeforeAgentStart, func(ctx sdk.Context, data map[string]any) (any, error) {
		opts, ok := data["systemPromptOptions"].(map[string]any)
		if !ok || opts == nil {
			return nil, nil
		}
		sections, ok := opts["sections"].(*sdk.SystemPromptSections)
		if !ok || sections == nil {
			return nil, nil
		}
		st, err := r.resolveStore(ctx)
		if err != nil {
			return nil, nil
		}
		t2, err := st.LoadT2()
		if err != nil || len(t2) == 0 {
			return nil, nil
		}
		if block := FormatT2SystemContext(t2); block != "" {
			sections.Set("pig-sleep-memories", block)
		}
		return nil, nil
	})

	// Automatic T0 observation capture on turn_end with secret redaction.
	ext.OnEvent(sdk.EventTurnEnd, func(ctx sdk.Context, data map[string]any) (any, error) {
		if os.Getenv("SLEEP_LLM_INVOKED") == "1" {
			return nil, nil
		}
		st, err := r.resolveStore(ctx)
		if err != nil {
			return nil, nil
		}
		summary, tools := extractTurnObservation(data)
		if summary == "" || IsPipelinePayload(summary) {
			return nil, nil
		}
		sessionID, _ := ctx.GetSessionID()
		_, _ = st.AppendT0(T0Capture{
			SessionID: sessionID,
			Cwd:       ctx.Cwd(),
			Summary:   summary,
			Tools:     tools,
		})
		r.publishStatus(ctx, st)
		return nil, nil
	})

	// Keep slash-command status output out of LLM context.
	ext.OnEvent(sdk.EventContext, func(_ sdk.Context, data map[string]any) (any, error) {
		rawMsgs, ok := data["messages"].([]any)
		if !ok || len(rawMsgs) == 0 {
			return nil, nil
		}
		filtered := make([]any, 0, len(rawMsgs))
		changed := false
		for _, item := range rawMsgs {
			if m, ok := item.(map[string]any); ok {
				if ct, _ := m["customType"].(string); ct == outputType {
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

func (r *sleepRuntime) registerTools(ext *sdk.Extension) {
	ext.Tool(
		"sleep_remember",
		"Record a structured T1 provisional memory candidate (redacted for secrets) for later review and promotion to T2 permanent memory.",
		sdk.Schema{
			"type": "object",
			"properties": map[string]any{
				"kind": map[string]any{
					"type":        "string",
					"enum":        []string{"fact", "preference", "procedure", "warning"},
					"description": "Category of the memory: fact, preference, procedure, or warning.",
				},
				"topic": map[string]any{
					"type":        "string",
					"description": "Short topic label used for grouping and contradiction detection.",
				},
				"content": map[string]any{
					"type":        "string",
					"description": "Concise, durable memory text (secrets are automatically redacted).",
				},
				"confidence": map[string]any{
					"type":        "number",
					"description": "Confidence score between 0.0 and 1.0 (default 0.75).",
				},
			},
			"required": []string{"content"},
		},
		func(ctx sdk.Context, params map[string]any) (any, error) {
			st, err := r.resolveStore(ctx)
			if err != nil {
				return sdk.ToolResult{Content: "error: " + err.Error(), IsError: true}, nil
			}
			kind, err := ParseKind(strParam(params, "kind"))
			if err != nil {
				return sdk.ToolResult{Content: "error: " + err.Error(), IsError: true}, nil
			}
			content := strings.TrimSpace(strParam(params, "content"))
			if content == "" {
				return sdk.ToolResult{Content: "error: content is required", IsError: true}, nil
			}
			topic := strParam(params, "topic")
			conf := floatParam(params, "confidence", 0.75)

			entry, dedup, err := st.AddT1(kind, topic, content, conf, nil)
			if err != nil {
				return sdk.ToolResult{Content: "error: " + err.Error(), IsError: true}, nil
			}
			r.publishStatus(ctx, st)

			verb := "Recorded T1 memory"
			if dedup {
				verb = "Reinforced existing memory"
			}
			msg := fmt.Sprintf("%s %s [%s] (confidence=%.2f): %s", verb, entry.ID, entry.Kind, entry.Confidence, entry.Content)
			if len(entry.Contradictions) > 0 {
				msg += fmt.Sprintf(" [CONTRADICTS: %s]", strings.Join(entry.Contradictions, ", "))
			}
			return sdk.ToolResult{
				Content: msg,
				Details: map[string]any{
					"id":             entry.ID,
					"kind":           entry.Kind,
					"topic":          entry.Topic,
					"deduplicated":   dedup,
					"contradictions": entry.Contradictions,
				},
			}, nil
		},
	)
}

func (r *sleepRuntime) registerCommands(ext *sdk.Extension) {
	ext.RegisterCommand("sleep", sdk.CommandOptions{
		Description: "Manage 3-tier reviewable memories: /sleep [status|dream|approve <id>|reject <id>|list [t0|t1|t2]]",
		GetArgumentCompletions: func(prefix string) ([]sdk.AutocompleteItem, error) {
			items := []sdk.AutocompleteItem{
				{Value: "status", Description: "Show T0/T1/T2 memory counts"},
				{Value: "dream", Description: "Distill pending T0 captures into T1 provisional memories"},
				{Value: "approve ", Description: "Promote a T1 memory ID to T2 permanent memory"},
				{Value: "reject ", Description: "Discard a T1 or T2 memory ID"},
				{Value: "list", Description: "List memories across tiers (list [t0|t1|t2])"},
			}
			p := strings.ToLower(strings.TrimSpace(prefix))
			if p == "" {
				return items, nil
			}
			var out []sdk.AutocompleteItem
			for _, it := range items {
				if strings.HasPrefix(strings.ToLower(it.Value), p) {
					out = append(out, it)
				}
			}
			return out, nil
		},
		Handler: func(ctx sdk.Context, args string) error {
			return r.handleSleepCommand(ctx, args)
		},
	})
}

func (r *sleepRuntime) handleSleepCommand(ctx sdk.Context, args string) error {
	st, err := r.resolveStore(ctx)
	if err != nil {
		return sendOutput(ctx, "pig-sleep error: "+err.Error())
	}
	fields := strings.Fields(strings.TrimSpace(args))
	sub := "status"
	if len(fields) > 0 {
		sub = strings.ToLower(fields[0])
	}

	switch sub {
	case "status":
		info, err := st.Status()
		if err != nil {
			return sendOutput(ctx, "pig-sleep status error: "+err.Error())
		}
		text := fmt.Sprintf(
			"pig-sleep memory status (%s)\n  T0 captures: %d total (%d pending dream)\n  T1 provisional: %d (%d with contradictions)\n  T2 approved: %d (injected into system prompt)",
			info.Dir, info.T0Total, info.T0Pending, info.T1Count, info.T1Contradicted, info.T2Count,
		)
		r.publishStatus(ctx, st)
		return sendOutput(ctx, text)

	case "dream":
		rep, err := st.Dream()
		if err != nil {
			return sendOutput(ctx, "pig-sleep dream error: "+err.Error())
		}
		r.publishStatus(ctx, st)
		text := fmt.Sprintf(
			"pig-sleep dream complete: processed=%d T0 captures, added=%d T1 provisional, deduplicated=%d, contradictions=%d",
			rep.ProcessedT0, rep.AddedT1, rep.Deduplicated, rep.Contradictions,
		)
		return sendOutput(ctx, text)

	case "approve":
		if len(fields) < 2 {
			return sendOutput(ctx, "Usage: /sleep approve <memory-id>")
		}
		entry, err := st.Approve(fields[1])
		if err != nil {
			return sendOutput(ctx, "pig-sleep approve error: "+err.Error())
		}
		r.publishStatus(ctx, st)
		return sendOutput(ctx, fmt.Sprintf("Approved %s -> T2 [%s]: %s", entry.ID, entry.Kind, entry.Content))

	case "reject":
		if len(fields) < 2 {
			return sendOutput(ctx, "Usage: /sleep reject <memory-id>")
		}
		entry, tier, err := st.Reject(fields[1])
		if err != nil {
			return sendOutput(ctx, "pig-sleep reject error: "+err.Error())
		}
		r.publishStatus(ctx, st)
		return sendOutput(ctx, fmt.Sprintf("Rejected %s from %s: %s", entry.ID, strings.ToUpper(tier), entry.Content))

	case "list":
		tier := "all"
		if len(fields) >= 2 {
			tier = strings.ToLower(fields[1])
		}
		return r.cmdList(ctx, st, tier)

	default:
		return sendOutput(ctx, "Usage: /sleep [status|dream|approve <id>|reject <id>|list [t0|t1|t2]]")
	}
}

func (r *sleepRuntime) cmdList(ctx sdk.Context, st *MemoryStore, tier string) error {
	var b strings.Builder
	showT0 := tier == "all" || tier == "t0"
	showT1 := tier == "all" || tier == "t1"
	showT2 := tier == "all" || tier == "t2"
	if !showT0 && !showT1 && !showT2 {
		return sendOutput(ctx, fmt.Sprintf("Unknown tier %q. Use t0, t1, t2, or omit for all.", tier))
	}
	if showT0 {
		t0, err := st.LoadT0()
		if err != nil {
			return sendOutput(ctx, "pig-sleep list error: "+err.Error())
		}
		b.WriteString(fmt.Sprintf("T0 Captures (%d):\n", len(t0)))
		for _, c := range t0 {
			mark := "pending"
			if c.Distilled {
				mark = "distilled"
			}
			b.WriteString(fmt.Sprintf("  %s [%s] %s\n", c.ID, mark, c.Summary))
		}
	}
	if showT1 {
		t1, err := st.LoadT1()
		if err != nil {
			return sendOutput(ctx, "pig-sleep list error: "+err.Error())
		}
		b.WriteString(fmt.Sprintf("T1 Provisional (%d):\n", len(t1)))
		for _, m := range t1 {
			extra := ""
			if len(m.Contradictions) > 0 {
				extra = fmt.Sprintf(" [CONTRADICTS:%s]", strings.Join(m.Contradictions, ","))
			}
			b.WriteString(fmt.Sprintf("  %s [%s %.2f] %s%s\n", m.ID, m.Kind, m.Confidence, m.Content, extra))
		}
	}
	if showT2 {
		t2, err := st.LoadT2()
		if err != nil {
			return sendOutput(ctx, "pig-sleep list error: "+err.Error())
		}
		b.WriteString(fmt.Sprintf("T2 Approved (%d):\n", len(t2)))
		for _, m := range t2 {
			b.WriteString(fmt.Sprintf("  %s [%s] %s\n", m.ID, m.Kind, m.Content))
		}
	}
	return sendOutput(ctx, strings.TrimRight(b.String(), "\n"))
}

func (r *sleepRuntime) publishStatus(ctx sdk.Context, st *MemoryStore) {
	info, err := st.Status()
	if err != nil {
		return
	}
	ctx.SetStatus(statusKey, fmt.Sprintf("sleep T0:%d T1:%d T2:%d", info.T0Pending, info.T1Count, info.T2Count))
}

func sendOutput(ctx sdk.Context, text string) error {
	if ctx.HasUI() && !strings.Contains(text, "\n") {
		ctx.Notify(text, "info")
		return nil
	}
	_ = ctx.SendMessage(outputType, text, true, sdk.SendMessageOptions{TriggerTurn: sdk.Bool(false)})
	return nil
}

func extractTurnObservation(data map[string]any) (string, []string) {
	if data == nil {
		return "", nil
	}
	var parts []string
	var tools []string

	if s := strings.TrimSpace(strParam(data, "summary")); s != "" {
		parts = append(parts, s)
	}
	if msg, ok := data["message"].(map[string]any); ok {
		if txt := extractMessageText(msg); txt != "" {
			parts = append(parts, txt)
		}
	}
	if trs, ok := data["toolResults"].([]any); ok {
		for _, item := range trs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if name := strings.TrimSpace(strParam(m, "toolName")); name != "" {
				tools = mergeUnique(tools, []string{name})
			} else if name := strings.TrimSpace(strParam(m, "name")); name != "" {
				tools = mergeUnique(tools, []string{name})
			}
		}
	}
	summary := strings.TrimSpace(strings.Join(parts, " | "))
	if summary == "" && len(tools) > 0 {
		summary = "Turn executed tools: " + strings.Join(tools, ", ")
	}
	return summary, tools
}

func extractMessageText(msg map[string]any) string {
	if s, ok := msg["content"].(string); ok {
		return strings.TrimSpace(s)
	}
	blocks, ok := msg["content"].([]any)
	if !ok {
		return ""
	}
	var out []string
	for _, b := range blocks {
		m, ok := b.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := m["type"].(string); t == "text" {
			if txt, _ := m["text"].(string); strings.TrimSpace(txt) != "" {
				out = append(out, strings.TrimSpace(txt))
			}
		}
	}
	return strings.Join(out, " ")
}

func strParam(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func floatParam(m map[string]any, key string, fallback float64) float64 {
	if m == nil {
		return fallback
	}
	v, ok := m[key]
	if !ok || v == nil {
		return fallback
	}
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return fallback
	}
}
