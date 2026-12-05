package pigbtw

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

// SideMode identifies how a /btw side question was asked.
type SideMode string

const (
	ModeDefault SideMode = "btw"     // Side question with current context summary
	ModeAsk     SideMode = "ask"     // Read-only side question
	ModeTangent SideMode = "tangent" // Contextless tangent
)

// SideExchange is a single Q&A pair in the isolated side-thread history.
type SideExchange struct {
	ID        int       `json:"id"`
	Mode      SideMode  `json:"mode"`
	Question  string    `json:"question"`
	Answer    string    `json:"answer"`
	ReadOnly  bool      `json:"readOnly,omitempty"`
	Injected  bool      `json:"injected,omitempty"`
	Timestamp time.Time `json:"timestamp"`
}

// SideThread manages an isolated side-question thread separate from the main
// conversation history.
type SideThread struct {
	mu          sync.Mutex
	path        string
	exchanges   []SideExchange
	nextID      int
	pendingNote string
}

// NewSideThread creates a SideThread optionally persisted to path (if non-empty).
func NewSideThread(path string) *SideThread {
	st := &SideThread{path: path, nextID: 1}
	if path != "" {
		_ = st.loadLocked()
	}
	return st
}

func (t *SideThread) loadLocked() error {
	if t.path == "" {
		return nil
	}
	raw, err := os.ReadFile(t.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var list []SideExchange
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	t.exchanges = list
	maxID := 0
	for _, ex := range list {
		if ex.ID > maxID {
			maxID = ex.ID
		}
	}
	t.nextID = maxID + 1
	return nil
}

func (t *SideThread) saveLocked() error {
	if t.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(t.path), 0o700); err != nil {
		return err
	}
	list := t.exchanges
	if list == nil {
		list = []SideExchange{}
	}
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(t.path), ".tmp-btw-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, t.path); err != nil {
		_ = os.Remove(t.path)
		if err2 := os.Rename(tmpName, t.path); err2 != nil {
			_ = os.Remove(tmpName)
			return err2
		}
	}
	return nil
}

// Record appends a side-question exchange to the isolated thread.
func (t *SideThread) Record(mode SideMode, question, answer string, readOnly bool) (SideExchange, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	q := strings.TrimSpace(question)
	if q == "" {
		return SideExchange{}, errors.New("question must not be empty")
	}
	ex := SideExchange{
		ID:        t.nextID,
		Mode:      mode,
		Question:  q,
		Answer:    strings.TrimSpace(answer),
		ReadOnly:  readOnly,
		Timestamp: time.Now().UTC(),
	}
	t.nextID++
	t.exchanges = append(t.exchanges, ex)
	if err := t.saveLocked(); err != nil {
		return ex, err
	}
	return ex, nil
}

// List returns a copy of all isolated side-thread exchanges.
func (t *SideThread) List() []SideExchange {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]SideExchange, len(t.exchanges))
	copy(out, t.exchanges)
	return out
}

// Last returns the most recent side exchange, if any.
func (t *SideThread) Last() (SideExchange, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.exchanges) == 0 {
		return SideExchange{}, false
	}
	return t.exchanges[len(t.exchanges)-1], true
}

// MarkLastInjected marks the latest side exchange as injected and stores a
// concise formatted snippet for the main conversation.
func (t *SideThread) MarkLastInjected() (SideExchange, string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.exchanges) == 0 {
		return SideExchange{}, "", errors.New("no side-thread exchange to inject")
	}
	idx := len(t.exchanges) - 1
	t.exchanges[idx].Injected = true
	ex := t.exchanges[idx]
	snippet := FormatInjectedNote(ex)
	t.pendingNote = snippet
	_ = t.saveLocked()
	return ex, snippet, nil
}

// ConsumePendingNote returns and clears any pending injected side-answer note.
func (t *SideThread) ConsumePendingNote() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	note := t.pendingNote
	t.pendingNote = ""
	return note
}

// Clear wipes the isolated side-thread history and pending injection.
func (t *SideThread) Clear() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.exchanges = nil
	t.pendingNote = ""
	return t.saveLocked()
}

// FormatInjectedNote renders a clean, concise block suitable for injecting
// into the main conversation context.
func FormatInjectedNote(ex SideExchange) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("[BTW Side Answer #%d (%s)]\n", ex.ID, ex.Mode))
	b.WriteString("Q: " + ex.Question + "\n")
	b.WriteString("A: " + ex.Answer)
	return b.String()
}

// FormatHistory renders the isolated side-thread history.
func FormatHistory(exchanges []SideExchange) string {
	if len(exchanges) == 0 {
		return "BTW side-thread history is empty."
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("BTW Side-Thread History (%d exchanges, isolated from main context):\n", len(exchanges)))
	for _, ex := range exchanges {
		flags := string(ex.Mode)
		if ex.ReadOnly {
			flags += ",read-only"
		}
		if ex.Injected {
			flags += ",injected"
		}
		b.WriteString(fmt.Sprintf("  #%d [%s] Q: %s\n", ex.ID, flags, ex.Question))
		if ex.Answer != "" {
			ans := ex.Answer
			if len(ans) > 200 {
				ans = ans[:200] + "..."
			}
			b.WriteString("     A: " + ans + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
