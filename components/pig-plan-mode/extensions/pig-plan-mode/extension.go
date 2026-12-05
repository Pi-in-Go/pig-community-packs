package pigplanmode

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/MichaelKinsy/PiG/extensions/sdk"
)

const (
	statusKey  = "pig-plan-mode"
	outputType = "pig-plan-mode-output"
)

type planRuntime struct {
	mu          sync.RWMutex
	active      bool
	explanation string
	steps       []PlanStep
	mutexStore  *MutexStore
}

func newPlanRuntime() *planRuntime {
	return &planRuntime{}
}

func (r *planRuntime) resolveMutexStore(ctx sdk.Context) *MutexStore {
	r.mu.RLock()
	ms := r.mutexStore
	r.mu.RUnlock()
	if ms != nil {
		return ms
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
	ms = NewMutexStore(filepath.Join(home, "workflow-mutex.json"))
	r.mu.Lock()
	r.mutexStore = ms
	r.mu.Unlock()
	return ms
}

// Extension constructs the pig-plan-mode PiG extension (Go port of @narumitw/pi-plan-mode).
func Extension() *sdk.Extension {
	ext := sdk.New("pig-plan-mode")
	rt := newPlanRuntime()
	rt.registerLifecycle(ext)
	rt.registerTools(ext)
	rt.registerCommands(ext)
	return ext
}

func (r *planRuntime) registerLifecycle(ext *sdk.Extension) {
	ext.OnEvent(sdk.EventSessionStart, func(ctx sdk.Context, _ map[string]any) (any, error) {
		_ = r.resolveMutexStore(ctx)
		r.publishStatus(ctx)
		return nil, nil
	})

	ext.OnEvent(sdk.EventBeforeAgentStart, func(_ sdk.Context, data map[string]any) (any, error) {
		r.mu.RLock()
		active := r.active
		explanation := r.explanation
		steps := append([]PlanStep(nil), r.steps...)
		r.mu.RUnlock()

		if !active {
			return nil, nil
		}
		opts, ok := data["systemPromptOptions"].(map[string]any)
		if !ok || opts == nil {
			return nil, nil
		}
		sections, ok := opts["sections"].(*sdk.SystemPromptSections)
		if !ok || sections == nil {
			return nil, nil
		}
		sections.Set("pig-plan-mode", BuildPlanPromptSection(explanation, steps))
		return nil, nil
	})

	// Block mutating tool calls while read-only plan mode is active.
	ext.OnEvent(sdk.EventToolCall, func(_ sdk.Context, data map[string]any) (any, error) {
		r.mu.RLock()
		active := r.active
		r.mu.RUnlock()
		if !active {
			return nil, nil
		}
		toolName := strVal(data, "toolName")
		if toolName == "" {
			toolName = strVal(data, "name")
		}
		if IsMutatingTool(toolName) {
			return map[string]any{
				"block":  true,
				"reason": fmt.Sprintf("plan mode is active (read-only): mutating tool %q is blocked. Use read-only tools or run /plan off to allow edits.", toolName),
			}, nil
		}
		return nil, nil
	})

	// Exclude slash-command status messages from LLM context.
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

	ext.OnEvent(sdk.EventSessionShutdown, func(ctx sdk.Context, _ map[string]any) (any, error) {
		r.mu.Lock()
		wasActive := r.active
		r.active = false
		r.mu.Unlock()
		if wasActive {
			_ = r.resolveMutexStore(ctx).Release()
		}
		return nil, nil
	})
}

func (r *planRuntime) registerTools(ext *sdk.Extension) {
	ext.Tool(
		"update_plan",
		"Create or update the structured task plan steps (pending, in_progress, completed) while collaborating in plan mode or execution.",
		sdk.Schema{
			"type": "object",
			"properties": map[string]any{
				"explanation": map[string]any{
					"type":        "string",
					"description": "Optional brief summary of the plan or what changed.",
				},
				"plan": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"step": map[string]any{
								"type":        "string",
								"description": "Concise description of the step.",
							},
							"status": map[string]any{
								"type":        "string",
								"enum":        []string{"pending", "in_progress", "completed"},
								"description": "Current status of the step.",
							},
						},
						"required": []string{"step", "status"},
					},
					"description": "Ordered list of plan steps.",
				},
			},
			"required": []string{"plan"},
		},
		func(ctx sdk.Context, params map[string]any) (any, error) {
			steps, err := ParsePlanSteps(params["plan"])
			if err != nil {
				return sdk.ToolResult{Content: "error: " + err.Error(), IsError: true}, nil
			}
			explanation := strings.TrimSpace(strVal(params, "explanation"))

			r.mu.Lock()
			r.steps = steps
			if explanation != "" {
				r.explanation = explanation
			}
			active := r.active
			expl := r.explanation
			r.mu.Unlock()

			r.publishStatus(ctx)
			return sdk.ToolResult{
				Content: FormatPlan(active, expl, steps),
				Details: map[string]any{
					"active":      active,
					"explanation": expl,
					"steps":       steps,
				},
			}, nil
		},
	)
}

func (r *planRuntime) registerCommands(ext *sdk.Extension) {
	ext.RegisterCommand("plan", sdk.CommandOptions{
		Description: "Read-only planning collaboration mode: /plan [on|off|toggle|status|clear]",
		GetArgumentCompletions: func(prefix string) ([]sdk.AutocompleteItem, error) {
			items := []sdk.AutocompleteItem{
				{Value: "on", Description: "Enable read-only plan mode and acquire workflow mutex"},
				{Value: "off", Description: "Disable plan mode and release workflow mutex"},
				{Value: "toggle", Description: "Toggle plan mode on/off"},
				{Value: "status", Description: "Show plan mode status, mutex state, and steps"},
				{Value: "clear", Description: "Clear recorded plan steps"},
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
			return r.handlePlanCommand(ctx, args)
		},
	})
}

func (r *planRuntime) handlePlanCommand(ctx sdk.Context, args string) error {
	fields := strings.Fields(strings.TrimSpace(args))
	sub := "toggle"
	if len(fields) > 0 {
		sub = strings.ToLower(fields[0])
	}

	switch sub {
	case "on":
		return r.setPlanMode(ctx, true)
	case "off":
		return r.setPlanMode(ctx, false)
	case "toggle":
		r.mu.RLock()
		cur := r.active
		r.mu.RUnlock()
		return r.setPlanMode(ctx, !cur)
	case "clear":
		r.mu.Lock()
		r.steps = nil
		r.explanation = ""
		r.mu.Unlock()
		r.publishStatus(ctx)
		return sendOutput(ctx, "Plan steps cleared.")
	case "status":
		r.mu.RLock()
		active := r.active
		expl := r.explanation
		steps := append([]PlanStep(nil), r.steps...)
		r.mu.RUnlock()
		ms := r.resolveMutexStore(ctx)
		lock, _ := ms.Read()
		out := FormatPlan(active, expl, steps)
		if lock != nil {
			out += fmt.Sprintf("\nWorkflow Mutex: held by %s (mode=%s, pid=%d)", lock.Owner, lock.Mode, lock.PID)
		} else {
			out += "\nWorkflow Mutex: free"
		}
		return sendOutput(ctx, out)
	default:
		return sendOutput(ctx, "Usage: /plan [on|off|toggle|status|clear]")
	}
}

func (r *planRuntime) setPlanMode(ctx sdk.Context, enable bool) error {
	ms := r.resolveMutexStore(ctx)
	if enable {
		sid, _ := ctx.GetSessionID()
		if err := ms.Acquire(sid, ctx.Cwd()); err != nil {
			return sendOutput(ctx, "Cannot enable plan mode: "+err.Error())
		}
		r.mu.Lock()
		r.active = true
		r.mu.Unlock()
		r.publishStatus(ctx)
		return sendOutput(ctx, "Plan mode enabled (read-only). Mutating tools are blocked until /plan off.")
	}

	if err := ms.Release(); err != nil {
		return sendOutput(ctx, "Failed to release workflow mutex: "+err.Error())
	}
	r.mu.Lock()
	r.active = false
	r.mu.Unlock()
	r.publishStatus(ctx)
	return sendOutput(ctx, "Plan mode disabled. Mutating tools are allowed again.")
}

func (r *planRuntime) publishStatus(ctx sdk.Context) {
	r.mu.RLock()
	active := r.active
	stepCount := len(r.steps)
	done := 0
	for _, st := range r.steps {
		if st.Status == "completed" {
			done++
		}
	}
	r.mu.RUnlock()

	if active {
		if stepCount > 0 {
			ctx.SetStatus(statusKey, fmt.Sprintf("PLAN [read-only %d/%d]", done, stepCount))
		} else {
			ctx.SetStatus(statusKey, "PLAN [read-only]")
		}
	} else if stepCount > 0 {
		ctx.SetStatus(statusKey, fmt.Sprintf("plan %d/%d", done, stepCount))
	} else {
		ctx.SetStatus(statusKey, "")
	}
}

func sendOutput(ctx sdk.Context, text string) error {
	if ctx.HasUI() && !strings.Contains(text, "\n") {
		ctx.Notify(text, "info")
		return nil
	}
	_ = ctx.SendMessage(outputType, text, true, sdk.SendMessageOptions{TriggerTurn: sdk.Bool(false)})
	return nil
}
