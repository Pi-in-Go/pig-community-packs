package pigsleep

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// MemoryKind classifies a distilled provisional or permanent memory.
type MemoryKind string

const (
	KindFact       MemoryKind = "fact"
	KindPreference MemoryKind = "preference"
	KindProcedure  MemoryKind = "procedure"
	KindWarning    MemoryKind = "warning"
)

// ValidKind reports whether k is a supported MemoryKind.
func ValidKind(k MemoryKind) bool {
	switch k {
	case KindFact, KindPreference, KindProcedure, KindWarning:
		return true
	default:
		return false
	}
}

// ParseKind normalizes a kind string, defaulting to KindFact if empty.
func ParseKind(raw string) (MemoryKind, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return KindFact, nil
	}
	k := MemoryKind(s)
	if !ValidKind(k) {
		return "", fmt.Errorf("invalid memory kind %q (must be fact, preference, procedure, or warning)", raw)
	}
	return k, nil
}

// T0Capture is a single raw turn observation stored in t0-capture.jsonl.
type T0Capture struct {
	ID        string    `json:"id"`
	Timestamp time.Time `json:"timestamp"`
	SessionID string    `json:"sessionId,omitempty"`
	Cwd       string    `json:"cwd,omitempty"`
	Summary   string    `json:"summary"`
	Tools     []string  `json:"tools,omitempty"`
	Distilled bool      `json:"distilled,omitempty"`
}

// MemoryEntry represents a distilled T1 provisional or T2 approved memory.
type MemoryEntry struct {
	ID             string     `json:"id"`
	Kind           MemoryKind `json:"kind"`
	Topic          string     `json:"topic,omitempty"`
	Content        string     `json:"content"`
	Confidence     float64    `json:"confidence"`
	SourceIDs      []string   `json:"sourceIds,omitempty"`
	Contradictions []string   `json:"contradictions,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
	ApprovedAt     *time.Time `json:"approvedAt,omitempty"`
}

// DreamReport summarizes a T0 -> T1 distillation pass.
type DreamReport struct {
	ProcessedT0    int
	AddedT1        int
	Deduplicated   int
	Contradictions int
}

// StoreStatus summarizes counts across all three memory tiers.
type StoreStatus struct {
	Dir            string
	T0Total        int
	T0Pending      int
	T1Count        int
	T1Contradicted int
	T2Count        int
}

var secretPatterns = []*regexp.Regexp{
	// PEM private key blocks (multiline)
	regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
	// Bearer / Basic authorization headers
	regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9\-._~+/]+=*`),
	// Well-known provider API key prefixes
	regexp.MustCompile(`\b(?:sk-ant-[A-Za-z0-9\-_]{12,}|sk-proj-[A-Za-z0-9\-_]{12,}|sk-[A-Za-z0-9\-_]{16,}|ghp_[A-Za-z0-9]{20,}|gho_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z\-_]{20,}|xox[baprs]-[A-Za-z0-9\-]{10,})\b`),
	// Generic key/token/secret/password assignments
	regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|auth[_-]?token|secret[_-]?key|client[_-]?secret|password|passwd|private[_-]?key)\s*([:=])\s*["']?[A-Za-z0-9\-._~+/=]{8,}["']?`),
}

var pipelinePayloadPattern = regexp.MustCompile(`^(?:<provisional-memory(?:[\s>]|$)|<sleep-internal-instructions(?:[\s>]|$)|<instructions>\s*(?:#\s*|You are the )?(?:Sleep consolidation|Replay task runner|Contradiction adjudicator)\b|## Approved Persistent Memories \(pig-sleep T2\))`)

// IsPipelinePayload reports whether text is internal Sleep/memory scaffolding
// rather than a real user or agent observation. Notes that merely quote a
// marker later in the text return false.
func IsPipelinePayload(text string) bool {
	return pipelinePayloadPattern.MatchString(strings.TrimSpace(text))
}

// RedactSecrets strips API keys, Bearer tokens, private key blocks, and
// credential assignments before anything is persisted to disk.
func RedactSecrets(input string) string {
	if input == "" {
		return ""
	}
	out := input
	out = secretPatterns[0].ReplaceAllString(out, "[REDACTED:PRIVATE_KEY]")
	out = secretPatterns[1].ReplaceAllString(out, "$1 [REDACTED]")
	out = secretPatterns[2].ReplaceAllString(out, "[REDACTED:API_KEY]")
	out = secretPatterns[3].ReplaceAllString(out, "$1$2[REDACTED]")
	return out
}

// Near-duplicate bars ported from pi-sleep-agent 0.8.31. A new record
// restates one already held only when it clears both bars: token Jaccard says
// the two share vocabulary, bigram Jaccard says they share phrasing.
const (
	nearDupTokenBar  = 0.36
	nearDupBigramBar = 0.6
)

// MemoryStore manages the 3-tier memory files under <pigHome>/sleep/.
type MemoryStore struct {
	mu  sync.Mutex
	dir string
}

// NewMemoryStore creates a store rooted at dir (typically filepath.Join(pigHome, "sleep")).
func NewMemoryStore(dir string) *MemoryStore {
	return &MemoryStore{dir: dir}
}

func (s *MemoryStore) t0Path() string { return filepath.Join(s.dir, "t0-capture.jsonl") }
func (s *MemoryStore) t1Path() string { return filepath.Join(s.dir, "t1-provisional.json") }
func (s *MemoryStore) t2Path() string { return filepath.Join(s.dir, "t2-approved.json") }

// AppendT0 redacts secrets and appends a raw observation to t0-capture.jsonl.
func (s *MemoryStore) AppendT0(cap T0Capture) (T0Capture, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return T0Capture{}, err
	}
	now := time.Now().UTC()
	if cap.Timestamp.IsZero() {
		cap.Timestamp = now
	}
	cap.Summary = strings.TrimSpace(RedactSecrets(cap.Summary))
	if cap.Summary == "" {
		return T0Capture{}, errors.New("empty capture summary")
	}
	if IsPipelinePayload(cap.Summary) {
		return T0Capture{}, errors.New("internal sleep payload, not memory")
	}
	if len(cap.Summary) > 1200 {
		cap.Summary = cap.Summary[:1200] + "..."
	}
	if cap.ID == "" {
		cap.ID = makeID("t0", cap.Timestamp.Format(time.RFC3339Nano)+"|"+cap.Summary)
	}

	line, err := json.Marshal(cap)
	if err != nil {
		return T0Capture{}, err
	}
	f, err := os.OpenFile(s.t0Path(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return T0Capture{}, err
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return T0Capture{}, err
	}
	return cap, nil
}

// LoadT0 reads all T0 captures from t0-capture.jsonl.
func (s *MemoryStore) LoadT0() ([]T0Capture, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadT0Locked()
}

func (s *MemoryStore) loadT0Locked() ([]T0Capture, error) {
	f, err := os.Open(s.t0Path())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var out []T0Capture
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var item T0Capture
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			continue
		}
		out = append(out, item)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *MemoryStore) saveT0Locked(items []T0Capture) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	var b strings.Builder
	for _, it := range items {
		raw, err := json.Marshal(it)
		if err != nil {
			return err
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	return atomicWriteFile(s.t0Path(), []byte(b.String()), 0o600)
}

// LoadT1 returns all provisional memories.
func (s *MemoryStore) LoadT1() ([]MemoryEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadEntriesLocked(s.t1Path())
}

// LoadT2 returns all approved permanent memories.
func (s *MemoryStore) LoadT2() ([]MemoryEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadEntriesLocked(s.t2Path())
}

func (s *MemoryStore) loadEntriesLocked(path string) ([]MemoryEntry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	var items []MemoryEntry
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *MemoryStore) saveEntriesLocked(path string, items []MemoryEntry) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	if items == nil {
		items = []MemoryEntry{}
	}
	raw, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return atomicWriteFile(path, raw, 0o600)
}

// AddT1 adds or deduplicates a structured T1 candidate memory, redacting secrets
// and flagging contradictions against existing T1 and T2 memories.
func (s *MemoryStore) AddT1(kind MemoryKind, topic, content string, confidence float64, sourceIDs []string) (MemoryEntry, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !ValidKind(kind) {
		return MemoryEntry{}, false, fmt.Errorf("invalid kind %q", kind)
	}
	cleanContent := strings.TrimSpace(RedactSecrets(content))
	if cleanContent == "" {
		return MemoryEntry{}, false, errors.New("memory content must not be empty")
	}
	if IsPipelinePayload(cleanContent) {
		return MemoryEntry{}, false, errors.New("internal sleep payload, not memory")
	}
	cleanTopic := strings.TrimSpace(RedactSecrets(topic))
	if cleanTopic == "" {
		cleanTopic = inferTopic(cleanContent)
	}
	if confidence <= 0 {
		confidence = 0.7
	}
	if confidence > 1.0 {
		confidence = 1.0
	}

	t1, err := s.loadEntriesLocked(s.t1Path())
	if err != nil {
		return MemoryEntry{}, false, err
	}
	t2, err := s.loadEntriesLocked(s.t2Path())
	if err != nil {
		return MemoryEntry{}, false, err
	}

	norm := normalizeText(cleanContent)
	now := time.Now().UTC()

	// Deduplicate against T2 first.
	for _, existing := range t2 {
		if normalizeText(existing.Content) == norm || isNearDuplicate(cleanContent, existing.Content) {
			return existing, true, nil
		}
	}
	// Deduplicate against T1 and reinforce confidence.
	for i := range t1 {
		if normalizeText(t1[i].Content) == norm || isNearDuplicate(cleanContent, t1[i].Content) {
			t1[i].UpdatedAt = now
			if confidence > t1[i].Confidence {
				t1[i].Confidence = confidence
			} else if t1[i].Confidence < 0.95 {
				t1[i].Confidence = minFloat(0.95, t1[i].Confidence+0.05)
			}
			t1[i].SourceIDs = mergeUnique(t1[i].SourceIDs, sourceIDs)
			if err := s.saveEntriesLocked(s.t1Path(), t1); err != nil {
				return MemoryEntry{}, false, err
			}
			return t1[i], true, nil
		}
	}

	entry := MemoryEntry{
		ID:         makeID("mem", string(kind)+"|"+cleanTopic+"|"+norm),
		Kind:       kind,
		Topic:      cleanTopic,
		Content:    cleanContent,
		Confidence: confidence,
		SourceIDs:  mergeUnique(nil, sourceIDs),
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	// Contradiction detection against T1 & T2.
	for _, other := range append(append([]MemoryEntry(nil), t1...), t2...) {
		if detectsContradiction(entry, other) {
			entry.Contradictions = mergeUnique(entry.Contradictions, []string{other.ID})
		}
	}

	t1 = append(t1, entry)
	if err := s.saveEntriesLocked(s.t1Path(), t1); err != nil {
		return MemoryEntry{}, false, err
	}
	return entry, false, nil
}

// Dream distills undistilled T0 captures into T1 provisional memories with
// deduplication and contradiction detection.
func (s *MemoryStore) Dream() (DreamReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	t0, err := s.loadT0Locked()
	if err != nil {
		return DreamReport{}, err
	}
	t1, err := s.loadEntriesLocked(s.t1Path())
	if err != nil {
		return DreamReport{}, err
	}
	t2, err := s.loadEntriesLocked(s.t2Path())
	if err != nil {
		return DreamReport{}, err
	}

	var report DreamReport
	now := time.Now().UTC()
	changedT0 := false

	for i := range t0 {
		if t0[i].Distilled {
			continue
		}
		report.ProcessedT0++
		t0[i].Distilled = true
		changedT0 = true

		summary := strings.TrimSpace(RedactSecrets(t0[i].Summary))
		if summary == "" || IsPipelinePayload(summary) {
			continue
		}
		kind := classifyKind(summary)
		topic := inferTopic(summary)
		norm := normalizeText(summary)

		// Check T2 duplicate.
		dup := false
		for _, ex := range t2 {
			if normalizeText(ex.Content) == norm || isNearDuplicate(summary, ex.Content) {
				report.Deduplicated++
				dup = true
				break
			}
		}
		if dup {
			continue
		}

		// Check T1 duplicate.
		for j := range t1 {
			if normalizeText(t1[j].Content) == norm || isNearDuplicate(summary, t1[j].Content) {
				t1[j].UpdatedAt = now
				t1[j].SourceIDs = mergeUnique(t1[j].SourceIDs, []string{t0[i].ID})
				if t1[j].Confidence < 0.95 {
					t1[j].Confidence = minFloat(0.95, t1[j].Confidence+0.05)
				}
				report.Deduplicated++
				dup = true
				break
			}
		}
		if dup {
			continue
		}

		entry := MemoryEntry{
			ID:         makeID("mem", string(kind)+"|"+topic+"|"+norm),
			Kind:       kind,
			Topic:      topic,
			Content:    summary,
			Confidence: 0.65,
			SourceIDs:  []string{t0[i].ID},
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		for _, other := range append(append([]MemoryEntry(nil), t1...), t2...) {
			if detectsContradiction(entry, other) {
				entry.Contradictions = mergeUnique(entry.Contradictions, []string{other.ID})
			}
		}
		if len(entry.Contradictions) > 0 {
			report.Contradictions++
		}
		t1 = append(t1, entry)
		report.AddedT1++
	}

	if err := s.saveEntriesLocked(s.t1Path(), t1); err != nil {
		return report, err
	}
	if changedT0 {
		if err := s.saveT0Locked(t0); err != nil {
			return report, err
		}
	}
	return report, nil
}

// Approve promotes a T1 memory by ID (or unique ID prefix) into T2 permanent memory.
func (s *MemoryStore) Approve(idOrPrefix string) (MemoryEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	needle := strings.TrimSpace(idOrPrefix)
	if needle == "" {
		return MemoryEntry{}, errors.New("memory id is required")
	}
	t1, err := s.loadEntriesLocked(s.t1Path())
	if err != nil {
		return MemoryEntry{}, err
	}
	t2, err := s.loadEntriesLocked(s.t2Path())
	if err != nil {
		return MemoryEntry{}, err
	}

	idx, err := findByIDOrPrefix(t1, needle)
	if err != nil {
		return MemoryEntry{}, err
	}
	now := time.Now().UTC()
	approved := t1[idx]
	approved.UpdatedAt = now
	approved.ApprovedAt = &now
	approved.Contradictions = nil

	// Remove from T1.
	t1 = append(t1[:idx], t1[idx+1:]...)

	// Replace existing T2 entry with same ID or append.
	replaced := false
	for i := range t2 {
		if t2[i].ID == approved.ID {
			t2[i] = approved
			replaced = true
			break
		}
	}
	if !replaced {
		t2 = append(t2, approved)
	}

	if err := s.saveEntriesLocked(s.t1Path(), t1); err != nil {
		return MemoryEntry{}, err
	}
	if err := s.saveEntriesLocked(s.t2Path(), t2); err != nil {
		return MemoryEntry{}, err
	}
	return approved, nil
}

// Reject removes a T1 (or T2) memory by ID or unique prefix.
func (s *MemoryStore) Reject(idOrPrefix string) (MemoryEntry, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	needle := strings.TrimSpace(idOrPrefix)
	if needle == "" {
		return MemoryEntry{}, "", errors.New("memory id is required")
	}

	t1, err := s.loadEntriesLocked(s.t1Path())
	if err != nil {
		return MemoryEntry{}, "", err
	}
	if idx, err := findByIDOrPrefix(t1, needle); err == nil {
		removed := t1[idx]
		t1 = append(t1[:idx], t1[idx+1:]...)
		if err := s.saveEntriesLocked(s.t1Path(), t1); err != nil {
			return MemoryEntry{}, "", err
		}
		return removed, "t1", nil
	}

	t2, err := s.loadEntriesLocked(s.t2Path())
	if err != nil {
		return MemoryEntry{}, "", err
	}
	idx, err := findByIDOrPrefix(t2, needle)
	if err != nil {
		return MemoryEntry{}, "", err
	}
	removed := t2[idx]
	t2 = append(t2[:idx], t2[idx+1:]...)
	if err := s.saveEntriesLocked(s.t2Path(), t2); err != nil {
		return MemoryEntry{}, "", err
	}
	return removed, "t2", nil
}

// Status returns counts across T0, T1, and T2.
func (s *MemoryStore) Status() (StoreStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	t0, err := s.loadT0Locked()
	if err != nil {
		return StoreStatus{}, err
	}
	t1, err := s.loadEntriesLocked(s.t1Path())
	if err != nil {
		return StoreStatus{}, err
	}
	t2, err := s.loadEntriesLocked(s.t2Path())
	if err != nil {
		return StoreStatus{}, err
	}
	st := StoreStatus{
		Dir:     s.dir,
		T0Total: len(t0),
		T1Count: len(t1),
		T2Count: len(t2),
	}
	for _, c := range t0 {
		if !c.Distilled {
			st.T0Pending++
		}
	}
	for _, m := range t1 {
		if len(m.Contradictions) > 0 {
			st.T1Contradicted++
		}
	}
	return st, nil
}

// FormatT2SystemContext builds a concise system-prompt section from T2 approved memories.
func FormatT2SystemContext(entries []MemoryEntry) string {
	if len(entries) == 0 {
		return ""
	}
	sorted := append([]MemoryEntry(nil), entries...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Kind != sorted[j].Kind {
			return sorted[i].Kind < sorted[j].Kind
		}
		return sorted[i].ID < sorted[j].ID
	})
	var b strings.Builder
	b.WriteString("## Approved Persistent Memories (pig-sleep T2)\n")
	count := 0
	for _, m := range sorted {
		content := strings.TrimSpace(m.Content)
		if content == "" || IsPipelinePayload(content) {
			continue
		}
		b.WriteString("- [")
		b.WriteString(string(m.Kind))
		b.WriteString("] ")
		b.WriteString(content)
		b.WriteByte('\n')
		count++
	}
	if count == 0 {
		return ""
	}
	return strings.TrimRight(b.String(), "\n")
}

func findByIDOrPrefix(items []MemoryEntry, needle string) (int, error) {
	for i, it := range items {
		if it.ID == needle {
			return i, nil
		}
	}
	matchIdx := -1
	for i, it := range items {
		if strings.HasPrefix(it.ID, needle) {
			if matchIdx >= 0 {
				return -1, fmt.Errorf("ambiguous memory id prefix %q", needle)
			}
			matchIdx = i
		}
	}
	if matchIdx < 0 {
		return -1, fmt.Errorf("memory %q not found", needle)
	}
	return matchIdx, nil
}

func makeID(prefix, seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return prefix + "_" + hex.EncodeToString(sum[:5])
}

func normalizeText(s string) string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(s)))
	return strings.Join(fields, " ")
}

// isNearDuplicate reports whether two texts restate the same claim: both the
// token-Jaccard and character-bigram-Jaccard scores must clear their bars.
func isNearDuplicate(a, b string) bool {
	return tokenSimilarity(a, b) >= nearDupTokenBar && bigramSimilarity(a, b) >= nearDupBigramBar
}

func tokenSimilarity(a, b string) float64 {
	ta, tb := tokenSet(a), tokenSet(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	inter := 0
	for tok := range ta {
		if _, ok := tb[tok]; ok {
			inter++
		}
	}
	return float64(inter) / float64(len(ta)+len(tb)-inter)
}

func tokenSet(s string) map[string]struct{} {
	low := strings.ToLower(s)
	out := make(map[string]struct{})
	start := -1
	for i, r := range low {
		isToken := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_'
		if isToken {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			out[low[start:i]] = struct{}{}
			start = -1
		}
	}
	if start >= 0 {
		out[low[start:]] = struct{}{}
	}
	return out
}

func bigramSimilarity(a, b string) float64 {
	ga, gb := bigramSet(a), bigramSet(b)
	if len(ga) == 0 || len(gb) == 0 {
		return 0
	}
	inter := 0
	for g := range ga {
		if _, ok := gb[g]; ok {
			inter++
		}
	}
	return float64(inter) / float64(len(ga)+len(gb)-inter)
}

func bigramSet(s string) map[string]struct{} {
	runes := []rune(strings.ToLower(s))
	out := make(map[string]struct{})
	for i := 0; i+1 < len(runes); i++ {
		out[string(runes[i:i+2])] = struct{}{}
	}
	return out
}

func classifyKind(text string) MemoryKind {
	low := strings.ToLower(text)
	switch {
	case strings.Contains(low, "never ") || strings.Contains(low, "avoid ") || strings.Contains(low, "warning") || strings.Contains(low, "do not ") || strings.Contains(low, "don't "):
		return KindWarning
	case strings.Contains(low, "prefer ") || strings.Contains(low, "always use ") || strings.Contains(low, "style"):
		return KindPreference
	case strings.Contains(low, "step ") || strings.Contains(low, "run ") || strings.Contains(low, "build ") || strings.Contains(low, "deploy "):
		return KindProcedure
	default:
		return KindFact
	}
}

var stopWords = map[string]struct{}{
	"the": {}, "a": {}, "an": {}, "to": {}, "of": {}, "in": {}, "on": {}, "for": {},
	"and": {}, "or": {}, "is": {}, "are": {}, "be": {}, "with": {}, "by": {}, "at": {},
	"from": {}, "this": {}, "that": {}, "it": {}, "as": {}, "not": {}, "never": {},
	"always": {}, "do": {}, "dont": {}, "don't": {}, "avoid": {}, "use": {}, "prefer": {},
}

func contentTokens(s string) map[string]struct{} {
	cleaned := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return ' '
	}, strings.ToLower(s))
	out := make(map[string]struct{})
	for _, tok := range strings.Fields(cleaned) {
		if len(tok) < 3 {
			continue
		}
		if _, stop := stopWords[tok]; stop {
			continue
		}
		out[tok] = struct{}{}
	}
	return out
}

func inferTopic(text string) string {
	toks := contentTokens(text)
	if len(toks) == 0 {
		return "general"
	}
	list := make([]string, 0, len(toks))
	for t := range toks {
		list = append(list, t)
	}
	sort.Strings(list)
	if len(list) > 3 {
		list = list[:3]
	}
	return strings.Join(list, "-")
}

func hasNegation(s string) bool {
	low := " " + strings.ToLower(s) + " "
	for _, neg := range []string{" not ", " never ", " don't ", " do not ", " avoid ", " disable ", " disabled ", " forbid ", " forbidden "} {
		if strings.Contains(low, neg) {
			return true
		}
	}
	return false
}

func detectsContradiction(a, b MemoryEntry) bool {
	if normalizeText(a.Content) == normalizeText(b.Content) {
		return false
	}
	negA := hasNegation(a.Content)
	negB := hasNegation(b.Content)
	if negA == negB {
		return false
	}
	// Compare topic or token overlap.
	if a.Topic != "" && b.Topic != "" && strings.EqualFold(a.Topic, b.Topic) {
		return true
	}
	tokA := contentTokens(a.Content)
	tokB := contentTokens(b.Content)
	if len(tokA) == 0 || len(tokB) == 0 {
		return false
	}
	overlap := 0
	for k := range tokA {
		if _, ok := tokB[k]; ok {
			overlap++
		}
	}
	minLen := len(tokA)
	if len(tokB) < minLen {
		minLen = len(tokB)
	}
	return overlap >= 2 || (minLen > 0 && float64(overlap)/float64(minLen) >= 0.5)
}

func mergeUnique(base, extra []string) []string {
	seen := make(map[string]struct{}, len(base)+len(extra))
	var out []string
	for _, s := range base {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	for _, s := range extra {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-sleep-*")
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
		// Windows fallback when destination exists.
		_ = os.Remove(path)
		if err2 := os.Rename(tmpName, path); err2 != nil {
			_ = os.Remove(tmpName)
			return err2
		}
	}
	return nil
}
