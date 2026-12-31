package pigplanmode

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Pi-in-Go/PiG/extensions/sdk"
)

const (
	statusKey                   = "pig-plan-mode"
	outputType                  = "pig-plan-mode-output"
	planModeQuestionToolName    = "plan_mode_question"
	planModeCompleteToolName    = "plan_mode_complete"
	planModeCompleteToolVersion = 1
)

type planRuntime struct {
	mu          sync.RWMutex
	active      bool
	explanation string
	latestPlan  string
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
		ms := r.resolveMutexStore(ctx)
		if startsInPlanMode() {
			sid, _ := ctx.GetSessionID()
			if err := ms.Acquire(sid, ctx.Cwd()); err != nil {
				ctx.Notify("Plan mode could not start: "+err.Error(), "warning")
			} else {
				r.mu.Lock()
				r.active = true
				r.mu.Unlock()
				ctx.Notify("Plan mode enabled. Project files remain read-only.", "info")
			}
		}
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

	// Block plan-only helper tools when inactive and mutating tools while read-only plan mode is active.
	ext.OnEvent(sdk.EventToolCall, func(_ sdk.Context, data map[string]any) (any, error) {
		toolName := strVal(data, "toolName")
		if toolName == "" {
			toolName = strVal(data, "name")
		}
		r.mu.RLock()
		active := r.active
		r.mu.RUnlock()
		if !active {
			if toolName == planModeQuestionToolName || toolName == planModeCompleteToolName {
				return map[string]any{
					"block":  true,
					"reason": fmt.Sprintf("%s is only available while Plan mode is active.", toolName),
				}, nil
			}
			return nil, nil
		}
		if toolName == "bash" {
			if IsSafeBashCommand(extractToolCommand(data)) {
				return nil, nil
			}
			return map[string]any{
				"block":  true,
				"reason": "plan mode is active (read-only): bash is limited to reviewed read-only commands. Use read-only tools or run /plan off to allow edits.",
			}, nil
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

	ext.Tool(
		planModeQuestionToolName,
		"Ask structured questions only when the latest effective Plan contract explicitly says /plan mode is active.",
		sdk.Schema{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"questions"},
			"properties": map[string]any{
				"questions": map[string]any{
					"type":        "array",
					"minItems":    1,
					"description": "Group independent questions in one call. Ask prerequisites before dependent questions.",
					"items": map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"required":             []string{"id", "header", "question", "options"},
						"properties": map[string]any{
							"id": map[string]any{
								"type":        "string",
								"description": "Stable identifier for mapping answers (snake_case).",
							},
							"header": map[string]any{
								"type":        "string",
								"description": "Short header label shown in the UI (12 or fewer chars).",
							},
							"question": map[string]any{
								"type":        "string",
								"description": "Single-sentence prompt shown to the user.",
							},
							"options": map[string]any{
								"type":        "array",
								"minItems":    2,
								"maxItems":    4,
								"description": "Provide 2-4 mutually exclusive choices.",
								"items": map[string]any{
									"type":                 "object",
									"additionalProperties": false,
									"required":             []string{"label", "description"},
									"properties": map[string]any{
										"label": map[string]any{
											"type":        "string",
											"description": "Plain-text label (1-5 words).",
										},
										"description": map[string]any{
											"type":        "string",
											"description": "One short sentence explaining impact/tradeoff if selected.",
										},
									},
								},
							},
						},
					},
				},
			},
		},
		func(ctx sdk.Context, params map[string]any) (any, error) {
			r.mu.RLock()
			active := r.active
			r.mu.RUnlock()
			if !active {
				return planModeQuestionCancelledResult(nil, "plan_mode_inactive", "Error: plan_mode_question is only available while Plan mode is active."), nil
			}
			questions, err := ParsePlanModeQuestions(params)
			if err != nil {
				return planModeQuestionCancelledResult(nil, "invalid_input", "Error: "+err.Error()), nil
			}
			if !ctx.HasUI() {
				return planModeQuestionCancelledResult(questions, "ui_unavailable", "Interactive UI is unavailable."), nil
			}
			answers := make([]PlanModeQuestionAnswer, 0, len(questions))
			for _, q := range questions {
				labels := make([]string, len(q.Options))
				for i, opt := range q.Options {
					labels[i] = opt.Label + " — " + opt.Description
				}
				answer, ok, err := ctx.Select(q.Header+": "+q.Question, labels)
				if err != nil {
					return planModeQuestionFailedResult(questions, "questionnaire_failed"), nil
				}
				choice, _ := answer.(string)
				if !ok || strings.TrimSpace(choice) == "" {
					return planModeQuestionCancelledResult(questions, "cancelled", "The Plan-mode questionnaire closed without answers."), nil
				}
				ansLabel := choice
				var optIdx *int
				for i, lbl := range labels {
					if lbl == choice {
						ansLabel = q.Options[i].Label
						idx := i + 1
						optIdx = &idx
						break
					}
				}
				answers = append(answers, PlanModeQuestionAnswer{
					ID:          q.ID,
					Header:      q.Header,
					Question:    q.Question,
					Answer:      ansLabel,
					WasCustom:   optIdx == nil,
					OptionIndex: optIdx,
				})
			}
			return planModeQuestionAnsweredResult(ctx, questions, answers), nil
		},
	)

	ext.Tool(
		planModeCompleteToolName,
		"Submit a decision-ready plan only when the latest effective Plan contract explicitly says /plan mode is active.",
		sdk.Schema{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"plan": map[string]any{
					"type":        "string",
					"description": "The complete decision-ready Markdown for read-only workflows.",
				},
			},
		},
		func(ctx sdk.Context, params map[string]any) (any, error) {
			r.mu.RLock()
			active := r.active
			r.mu.RUnlock()
			if !active {
				return sdk.ToolResult{
					Content: "plan_mode_complete is only available while Plan mode is active.",
					IsError: true,
				}, nil
			}
			plan, err := ValidatePlanCompletion(params)
			if err != nil {
				return sdk.ToolResult{Content: err.Error(), IsError: true}, nil
			}
			r.mu.Lock()
			r.latestPlan = plan
			r.mu.Unlock()
			r.publishStatus(ctx)
			return sdk.ToolResult{
				Content: "**Proposed Plan**\n\n" + plan,
				Details: map[string]any{
					"version": planModeCompleteToolVersion,
					"source":  planModeCompleteToolName,
					"plan":    plan,
				},
			}, nil
		},
	)
}

const planModeToolMaxBytes = 50 * 1024

func startsInPlanMode() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("PI_PLAN_MODE"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func extractToolCommand(data map[string]any) string {
	if input, ok := data["input"].(map[string]any); ok {
		if cmd, ok := input["command"].(string); ok {
			return cmd
		}
	}
	if args, ok := data["args"].(map[string]any); ok {
		if cmd, ok := args["command"].(string); ok {
			return cmd
		}
	}
	return ""
}

func answerOverflowMessage(shown, total int) string {
	missing := fmt.Sprintf("questions %d–%d", shown+1, total)
	if shown+1 == total {
		missing = fmt.Sprintf("question %d", total)
	}
	return "The model did not receive answers to " + missing + ". Review the full tool result and send a short summary of those answers to continue."
}

type compactQuestionAnswer struct {
	Answer      string `json:"answer,omitempty"`
	OptionIndex *int   `json:"optionIndex,omitempty"`
	Note        string `json:"note,omitempty"`
}

type questionAnswerEnvelope struct {
	Cancelled    bool                    `json:"cancelled"`
	TotalAnswers int                     `json:"totalAnswers,omitempty"`
	Answers      []compactQuestionAnswer `json:"answers"`
	Truncated    bool                    `json:"truncated"`
	Message      string                  `json:"message,omitempty"`
}

func planModeQuestionAnsweredResult(ctx sdk.Context, questions []PlanModeQuestion, answers []PlanModeQuestionAnswer) sdk.ToolResult {
	if raw, err := json.Marshal(map[string]any{"cancelled": false, "answers": answers}); err == nil && len(raw) <= planModeToolMaxBytes {
		return sdk.ToolResult{
			Content: string(raw),
			Details: map[string]any{
				"cancelled": false,
				"questions": questions,
				"answers":   answers,
			},
		}
	}

	const message = "Answers in question order. optionIndex is one-based. Full answers are in the tool result details."
	const warning = " Do not finalize or guess omitted decisions. Wait for the user to summarize the remaining answers."
	envelope := questionAnswerEnvelope{
		Cancelled:    false,
		TotalAnswers: len(answers),
		Answers:      []compactQuestionAnswer{},
		Truncated:    false,
		Message:      message + warning,
	}
	base, _ := json.Marshal(envelope)
	remaining := planModeToolMaxBytes - len(base)
	for _, a := range answers {
		item := compactQuestionAnswer{Note: a.Note}
		if a.OptionIndex == nil {
			item.Answer = a.Answer
		} else {
			idx := *a.OptionIndex
			item.OptionIndex = &idx
		}
		raw, _ := json.Marshal(item)
		size := len(raw)
		if len(envelope.Answers) > 0 {
			size++
		}
		if size > remaining {
			break
		}
		envelope.Answers = append(envelope.Answers, item)
		remaining -= size
	}
	if len(envelope.Answers) == len(answers) {
		envelope.Message = message
		raw, _ := json.Marshal(envelope)
		return sdk.ToolResult{
			Content: string(raw),
			Details: map[string]any{
				"cancelled": false,
				"questions": questions,
				"answers":   answers,
			},
		}
	}
	shown := len(envelope.Answers)
	envelope.Truncated = true
	raw, _ := json.Marshal(envelope)
	if ctx.HasUI() {
		ctx.Notify(answerOverflowMessage(shown, len(answers)), "warning")
	}
	return sdk.ToolResult{
		Content:   string(raw),
		Terminate: true,
		Details: map[string]any{
			"cancelled":    false,
			"questions":    questions,
			"answers":      answers,
			"shownAnswers": shown,
		},
	}
}

func planModeQuestionFailedResult(questions []PlanModeQuestion, reason string) sdk.ToolResult {
	message := "The Plan-mode questionnaire failed. No user decision was recorded."
	if reason == "invalid_response" {
		message = "The Plan-mode questionnaire returned an empty or invalid answer."
	}
	payload, _ := json.MarshalIndent(map[string]any{
		"reason":  reason,
		"message": message,
	}, "", "  ")
	if questions == nil {
		questions = []PlanModeQuestion{}
	}
	return sdk.ToolResult{
		Content: string(payload),
		IsError: true,
		Details: map[string]any{
			"reason":    reason,
			"questions": questions,
		},
	}
}

func planModeQuestionCancelledResult(questions []PlanModeQuestion, reason, message string) sdk.ToolResult {
	if questions == nil {
		questions = []PlanModeQuestion{}
	}
	payload, _ := json.MarshalIndent(map[string]any{
		"cancelled": true,
		"reason":    reason,
		"message":   message,
	}, "", "  ")
	return sdk.ToolResult{
		Content: string(payload),
		Details: map[string]any{
			"cancelled": true,
			"reason":    reason,
			"questions": questions,
		},
	}
}

func (r *planRuntime) registerCommands(ext *sdk.Extension) {
	ext.RegisterCommand("plan", sdk.CommandOptions{
		Description: "Read-only planning collaboration mode: /plan [on|start|off|exit|toggle|status|show|clear]",
		GetArgumentCompletions: func(prefix string) ([]sdk.AutocompleteItem, error) {
			items := []sdk.AutocompleteItem{
				{Value: "on", Description: "Enable read-only plan mode and acquire workflow mutex"},
				{Value: "start", Description: "Alias for /plan on"},
				{Value: "off", Description: "Disable plan mode and release workflow mutex"},
				{Value: "exit", Description: "Alias for /plan off"},
				{Value: "toggle", Description: "Toggle plan mode on/off"},
				{Value: "status", Description: "Show plan mode status, mutex state, and steps"},
				{Value: "show", Description: "Show the latest completed plan or recorded steps"},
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
	case "on", "start":
		return r.setPlanMode(ctx, true)
	case "off", "exit":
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
		r.latestPlan = ""
		r.mu.Unlock()
		r.publishStatus(ctx)
		return sendOutput(ctx, "Plan steps cleared.")
	case "show":
		r.mu.RLock()
		latest := r.latestPlan
		active := r.active
		expl := r.explanation
		steps := append([]PlanStep(nil), r.steps...)
		r.mu.RUnlock()
		if latest != "" {
			return sendOutput(ctx, "**Proposed Plan**\n\n"+latest)
		}
		return sendOutput(ctx, FormatPlan(active, expl, steps))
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
		return sendOutput(ctx, "Usage: /plan [on|start|off|exit|toggle|status|show|clear]")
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
