package pigplanmode

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// PlanStep represents a single step in the active plan.
type PlanStep struct {
	Step   string `json:"step"`
	Status string `json:"status"` // pending | in_progress | completed
}

// WorkflowMutex tracks cooperative workflow mode ownership across extensions.
type WorkflowMutex struct {
	Owner     string    `json:"owner"`
	Mode      string    `json:"mode"`
	SessionID string    `json:"sessionId,omitempty"`
	Cwd       string    `json:"cwd,omitempty"`
	PID       int       `json:"pid"`
	UpdatedAt time.Time `json:"updatedAt"`
}

const (
	mutexOwnerName = "pig-plan-mode"
	mutexModeName  = "plan"
)

// mutatingTools lists built-in and common community tools that mutate workspace
// state and must be blocked while read-only plan mode is active.
var mutatingTools = map[string]bool{
	"write":         true,
	"edit":          true,
	"bash":          true,
	"apply_patch":   true,
	"exec_command":  true,
	"shell_command": true,
	"write_stdin":   true,
	"delete":        true,
	"remove":        true,
	"mv":            true,
	"cp":            true,
	"mkdir":         true,
	"patch":         true,
	"notebook_edit": true,
	"file_write":    true,
	"file_edit":     true,
	"run_command":   true,
	"execute":       true,
	"str_replace":   true,
	"create_file":   true,
	"modify_file":   true,
	"delete_file":   true,
	"terminal":      true,
}

// IsMutatingTool reports whether toolName is blocked during read-only plan mode.
func IsMutatingTool(toolName string) bool {
	n := strings.ToLower(strings.TrimSpace(toolName))
	if n == "" {
		return false
	}
	if mutatingTools[n] {
		return true
	}
	// Prefix/suffix heuristic for custom mutating tools (never blocks plan/memory tools or read-only tools).
	if n == "update_plan" || n == "sleep_remember" || n == "plan_mode_question" || n == "plan_mode_complete" {
		return false
	}
	for _, prefix := range []string{"write_", "edit_", "delete_", "remove_", "patch_", "exec_", "run_shell"} {
		if strings.HasPrefix(n, prefix) {
			return true
		}
	}
	return false
}

// ParsePlanSteps validates and parses the `plan` array passed to update_plan.
func ParsePlanSteps(raw any) ([]PlanStep, error) {
	items, ok := raw.([]any)
	if !ok {
		return nil, errors.New("plan must be an array")
	}
	steps := make([]PlanStep, 0, len(items))
	inProgress := 0
	for i, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("plan[%d] must be an object", i)
		}
		stepText := strings.TrimSpace(strVal(m, "step"))
		status := strings.ToLower(strings.TrimSpace(strVal(m, "status")))
		if stepText == "" {
			return nil, fmt.Errorf("plan[%d].step must not be empty", i)
		}
		if status == "" {
			status = "pending"
		}
		switch status {
		case "pending", "completed":
		case "in_progress":
			inProgress++
		default:
			return nil, fmt.Errorf("plan[%d].status %q must be pending, in_progress, or completed", i, status)
		}
		steps = append(steps, PlanStep{Step: stepText, Status: status})
	}
	if inProgress > 1 {
		return nil, errors.New("at most one plan step may be in_progress")
	}
	return steps, nil
}

// FormatPlan renders the current plan checklist.
func FormatPlan(active bool, explanation string, steps []PlanStep) string {
	var b strings.Builder
	state := "OFF"
	if active {
		state = "ON (read-only)"
	}
	b.WriteString("Plan Mode: " + state)
	if explanation != "" {
		b.WriteString("\nSummary: " + explanation)
	}
	if len(steps) == 0 {
		b.WriteString("\nNo plan steps recorded yet.")
		return b.String()
	}
	b.WriteString("\nSteps:")
	for i, st := range steps {
		icon := "[ ]"
		switch st.Status {
		case "completed":
			icon = "[x]"
		case "in_progress":
			icon = "[~]"
		}
		b.WriteString(fmt.Sprintf("\n  %d. %s %s (%s)", i+1, icon, st.Step, st.Status))
	}
	return b.String()
}

// BuildPlanPromptSection builds the structured planning instructions injected
// on EventBeforeAgentStart when plan mode is active.
func BuildPlanPromptSection(explanation string, steps []PlanStep) string {
	var b strings.Builder
	b.WriteString("## Plan Mode Active (Read-Only Collaboration)\n")
	b.WriteString("You are in read-only planning mode. Mutating tools (write, edit, apply_patch, exec_command, etc.) and mutating shell commands are blocked.\n")
	b.WriteString("Inspect the codebase using read-only tools (including reviewed read-only Bash commands), clarify open questions, and maintain a step-by-step plan via the `update_plan` tool.\n")
	b.WriteString("If the interactive UI is unavailable, ask questions in plain text instead of calling `plan_mode_question`.\n")
	b.WriteString("Do not attempt to edit files or run mutating shell commands until the user disables plan mode with `/plan off`.")
	if len(steps) > 0 {
		b.WriteString("\n\n### Current Plan\n")
		if explanation != "" {
			b.WriteString(explanation + "\n")
		}
		for i, st := range steps {
			b.WriteString(fmt.Sprintf("%d. [%s] %s\n", i+1, st.Status, st.Step))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// MutexStore manages the cooperative workflow mutex file under <pigHome>/workflow-mutex.json.
type MutexStore struct {
	mu   sync.Mutex
	path string
}

// NewMutexStore creates a cooperative workflow mutex store at path.
func NewMutexStore(path string) *MutexStore {
	return &MutexStore{path: path}
}

// Path returns the mutex file path.
func (m *MutexStore) Path() string {
	return m.path
}

// Read loads the current mutex holder, or nil if no mutex is held.
func (m *MutexStore) Read() (*WorkflowMutex, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.readLocked()
}

func (m *MutexStore) readLocked() (*WorkflowMutex, error) {
	raw, err := os.ReadFile(m.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	var lock WorkflowMutex
	if err := json.Unmarshal(raw, &lock); err != nil {
		return nil, err
	}
	return &lock, nil
}

// Acquire claims the cooperative workflow mutex for pig-plan-mode unless another
// owner holds it.
func (m *MutexStore) Acquire(sessionID, cwd string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	existing, err := m.readLocked()
	if err == nil && existing != nil && existing.Owner != "" && existing.Owner != mutexOwnerName {
		return fmt.Errorf("workflow mutex is held by %q (mode=%s, pid=%d)", existing.Owner, existing.Mode, existing.PID)
	}
	if err := os.MkdirAll(filepath.Dir(m.path), 0o700); err != nil {
		return err
	}
	lock := WorkflowMutex{
		Owner:     mutexOwnerName,
		Mode:      mutexModeName,
		SessionID: sessionID,
		Cwd:       cwd,
		PID:       os.Getpid(),
		UpdatedAt: time.Now().UTC(),
	}
	raw, err := json.MarshalIndent(lock, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return atomicWriteMutex(m.path, raw, 0o600)
}

// Release frees the cooperative workflow mutex if owned by pig-plan-mode.
func (m *MutexStore) Release() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	existing, err := m.readLocked()
	if err != nil || existing == nil {
		return nil
	}
	if existing.Owner != "" && existing.Owner != mutexOwnerName {
		return nil
	}
	if err := os.Remove(m.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func atomicWriteMutex(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-plan-mutex-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(path)
		if err2 := os.Rename(tmpName, path); err2 != nil {
			_ = os.Remove(tmpName)
			return err2
		}
	}
	return nil
}

// PlanModeMaxChars matches @narumitw/pi-plan-mode PLAN_MODE_MAX_CHARS.
const PlanModeMaxChars = 50000

// PlanModeQuestionOption is one selectable option in plan_mode_question.
type PlanModeQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

// PlanModeQuestion is one structured question in plan_mode_question.
type PlanModeQuestion struct {
	ID       string                   `json:"id"`
	Header   string                   `json:"header"`
	Question string                   `json:"question"`
	Options  []PlanModeQuestionOption `json:"options"`
}

// PlanModeQuestionAnswer is one answered question returned by plan_mode_question.
type PlanModeQuestionAnswer struct {
	ID          string `json:"id"`
	Header      string `json:"header"`
	Question    string `json:"question"`
	Answer      string `json:"answer"`
	WasCustom   bool   `json:"wasCustom"`
	OptionIndex *int   `json:"optionIndex,omitempty"`
	Note        string `json:"note,omitempty"`
}

// ParsePlanModeQuestions validates and normalizes plan_mode_question parameters
// matching upstream @narumitw/pi-plan-mode's normalizePlanModeQuestionParams.
func ParsePlanModeQuestions(params map[string]any) ([]PlanModeQuestion, error) {
	if params == nil {
		return nil, errors.New("questions must be an array")
	}
	rawList, ok := params["questions"].([]any)
	if !ok {
		return nil, errors.New("questions must be an array")
	}
	if len(rawList) == 0 {
		return nil, errors.New("questions must contain at least one item")
	}
	out := make([]PlanModeQuestion, 0, len(rawList))
	for qi, rawQ := range rawList {
		qm, ok := rawQ.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("question %d must be an object", qi+1)
		}
		id := strings.TrimSpace(strVal(qm, "id"))
		header := strings.TrimSpace(strVal(qm, "header"))
		question := strings.TrimSpace(strVal(qm, "question"))
		if id == "" || header == "" || question == "" {
			return nil, fmt.Errorf("question %d requires non-empty id, header, and question", qi+1)
		}
		rawOpts, ok := qm["options"].([]any)
		if !ok {
			return nil, fmt.Errorf("question %d options must be an array", qi+1)
		}
		if len(rawOpts) < 2 || len(rawOpts) > 4 {
			return nil, fmt.Errorf("question %d options must contain 2-4 items", qi+1)
		}
		opts := make([]PlanModeQuestionOption, 0, len(rawOpts))
		for oi, rawO := range rawOpts {
			om, ok := rawO.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("question %d option %d must be an object", qi+1, oi+1)
			}
			label := strings.TrimSpace(strVal(om, "label"))
			if label == "" {
				return nil, fmt.Errorf("question %d option %d requires a label", qi+1, oi+1)
			}
			desc := strings.TrimSpace(strVal(om, "description"))
			if desc == "" {
				return nil, fmt.Errorf("question %d option %d requires a description", qi+1, oi+1)
			}
			opts = append(opts, PlanModeQuestionOption{Label: label, Description: desc})
		}
		out = append(out, PlanModeQuestion{
			ID:       id,
			Header:   header,
			Question: question,
			Options:  opts,
		})
	}
	return out, nil
}

// ValidatePlanCompletion validates plan_mode_complete input text matching upstream
// @narumitw/pi-plan-mode's normalizePlanModeCompletion.
func ValidatePlanCompletion(params map[string]any) (string, error) {
	if params == nil {
		return "", errors.New("plan must be a string")
	}
	raw, ok := params["plan"].(string)
	if !ok {
		return "", errors.New("plan must be a string")
	}
	plan := strings.TrimSpace(raw)
	if plan == "" {
		return "", errors.New("plan must not be empty")
	}
	if len(plan) > PlanModeMaxChars {
		return "", fmt.Errorf("plan must not exceed %d characters", PlanModeMaxChars)
	}
	return plan, nil
}

func strVal(m map[string]any, key string) string {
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
