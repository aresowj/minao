package reconcile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/review"
	rt "github.com/aresowj/minao/internal/runtime"
)

// RootFromEnv resolves the private finding-state root from trusted operator
// environment and home directory. File paths are never derived from target
// content.
func RootFromEnv(environ []string, home string) (string, error) {
	lookup := func(name string) string {
		value := ""
		for _, entry := range environ {
			key, val, ok := strings.Cut(entry, "=")
			if ok && key == name {
				value = strings.TrimSpace(val)
			}
		}
		return value
	}
	if explicit := lookup("MINAO_FINDINGS_DIR"); explicit != "" {
		if strings.ContainsRune(explicit, '\x00') {
			return "", invalid("MINAO_FINDINGS_DIR contains NUL")
		}
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return "", invalid("MINAO_FINDINGS_DIR: %v", err)
		}
		return filepath.Join(abs, "v1"), nil
	}
	base := lookup("XDG_STATE_HOME")
	if base == "" {
		if strings.TrimSpace(home) == "" {
			home = lookup("HOME")
		}
		if strings.TrimSpace(home) == "" {
			if resolved, err := os.UserHomeDir(); err == nil {
				home = resolved
			}
		}
		if strings.TrimSpace(home) == "" {
			return "", invalid("finding state directory cannot be resolved; set MINAO_FINDINGS_DIR")
		}
		base = filepath.Join(home, ".local", "state")
	}
	if strings.ContainsRune(base, '\x00') {
		return "", invalid("finding state base contains NUL")
	}
	abs, err := filepath.Abs(base)
	if err != nil {
		return "", invalid("finding state base: %v", err)
	}
	return filepath.Join(abs, "minao", "findings", "v1"), nil
}

// Store reads and atomically writes one private state document.
type Store struct {
	Root  string
	Scope Scope
}

// NewStore validates the private root and scope and returns a store.
func NewStore(root string, scope Scope) (*Store, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	root = strings.TrimSpace(root)
	if root == "" || strings.ContainsRune(root, '\x00') {
		return nil, invalid("finding state root is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, invalid("finding state root: %v", err)
	}
	if abs == string(filepath.Separator) || filepath.Dir(abs) == abs {
		return nil, invalid("finding state root must not be the filesystem root")
	}
	return &Store{Root: abs, Scope: scope}, nil
}

// Path returns the isolated state file path for this repository and scope.
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return filepath.Join(s.Root, s.Scope.RepositoryDigest(), s.Scope.ScopeDigest()+".json")
}

func (s *Store) repositoryDir() string {
	return filepath.Join(s.Root, s.Scope.RepositoryDigest())
}

func ensurePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("finding state directory must not be a symlink")
	}
	if !info.IsDir() {
		return errors.New("finding state path is not a directory")
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(path, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// Exists reports whether a state file exists without loading it.
func (s *Store) Exists() bool {
	if s == nil {
		return false
	}
	_, err := os.Lstat(s.Path())
	return err == nil
}

// Load reads and strictly validates the state. A missing file returns an
// empty state and exists=false. Corrupt or mismatched state returns ErrCorrupt.
func (s *Store) Load() (State, bool, error) {
	if s == nil {
		return State{}, false, invalid("finding store is nil")
	}
	path := s.Path()
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return NewState(s.Scope), false, nil
	}
	if err != nil {
		return State{}, false, review.WrapError(review.ClassUnavailable, "reconcile.load", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return State{}, false, corrupt("state path is not a regular file")
	}
	if info.Size() > MaxStateBytes {
		return State{}, false, corrupt("state file exceeds %d bytes", MaxStateBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return State{}, false, review.WrapError(review.ClassUnavailable, "reconcile.load", err)
	}
	if len(data) > MaxStateBytes {
		return State{}, false, corrupt("state file exceeds %d bytes", MaxStateBytes)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var state State
	if err := decoder.Decode(&state); err != nil {
		return State{}, false, corrupt("decode state: %v", err)
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return State{}, false, corrupt("decode state: %v", err)
	}
	if err := state.Verify(s.Scope); err != nil {
		return State{}, false, err
	}
	if err := validateRecords(state.Records); err != nil {
		return State{}, false, corrupt("%v", err)
	}
	state.Records = sanitizeRecordsForMemory(state.Records)
	return state, true, nil
}

func ensureJSONEOF(decoder *json.Decoder) error {
	var extra any
	err := decoder.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("trailing JSON value")
	}
	return err
}

func validFindingID(id string) bool {
	if len(id) != len("f-")+16 || !strings.HasPrefix(id, "f-") {
		return false
	}
	for _, c := range id[2:] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validateRecords(records []Record) error {
	if len(records) > MaxRecords {
		return fmt.Errorf("state has %d findings, exceeding the %d-record bound", len(records), MaxRecords)
	}
	return validateRecordEntries(records)
}

func validateRecordEntries(records []Record) error {
	seen := make(map[string]bool, len(records))
	for i, record := range records {
		if !validFindingID(record.ID) {
			return fmt.Errorf("records[%d].id is invalid", i)
		}
		if seen[record.ID] {
			return fmt.Errorf("records[%d].id is duplicated", i)
		}
		seen[record.ID] = true
		if !record.Status.Valid() {
			return fmt.Errorf("records[%d].status is invalid", i)
		}
		if err := record.Finding.Validate(); err != nil {
			return fmt.Errorf("records[%d].finding: %w", i, err)
		}
		if len(record.Finding.Description) > MaxFindingDescription || len(record.Finding.Recommendation) > MaxFindingRecommendation {
			return fmt.Errorf("records[%d].finding exceeds bounded text limits", i)
		}
		if record.Feedback != nil {
			if !record.Feedback.Kind.Valid() {
				return fmt.Errorf("records[%d].feedback.kind is invalid", i)
			}
			if len(record.Feedback.Note) > MaxFeedbackNote {
				return fmt.Errorf("records[%d].feedback.note exceeds bound", i)
			}
		}
	}
	return nil
}

func sanitizeRecordsForMemory(records []Record) []Record {
	out := make([]Record, 0, len(records))
	for _, record := range records {
		record.Finding.ID = ""
		record.Finding.State = ""
		record.Finding.Feedback = ""
		out = append(out, record)
	}
	return out
}

// Save validates, seals, bounds, and atomically writes state with owner-only
// permissions. Verified records are pruned oldest-first only when needed to
// keep the document bounded; active blockers are never dropped.
func (s *Store) Save(state State) error {
	if s == nil {
		return invalid("finding store is nil")
	}
	state = cloneStateForScope(state, s.Scope)
	for i := range state.Records {
		sanitized, err := sanitizeRecord(state.Records[i])
		if err != nil {
			return err
		}
		state.Records[i] = sanitized
	}
	if err := validateRecordEntries(state.Records); err != nil {
		return invalid("%v", err)
	}
	sort.SliceStable(state.Records, func(i, j int) bool { return state.Records[i].ID < state.Records[j].ID })
	// Drop oldest verified records if the count/byte bounds require it.
	for len(state.Records) > MaxRecords {
		if !dropOldestVerified(&state) {
			return invalid("finding state exceeds the %d-record bound with active findings", MaxRecords)
		}
	}
	if err := validateRecords(state.Records); err != nil {
		return invalid("%v", err)
	}
	for {
		if err := state.Seal(); err != nil {
			return review.WrapError(review.ClassInternal, "reconcile.save", err)
		}
		data, err := json.MarshalIndent(&state, "", "  ")
		if err != nil {
			return review.WrapError(review.ClassInternal, "reconcile.save", err)
		}
		data = append(data, '\n')
		if len(data) <= MaxStateBytes {
			return s.writeAtomic(state, data)
		}
		if !dropOldestVerified(&state) {
			return invalid("finding state exceeds the %d-byte bound with active findings", MaxStateBytes)
		}
	}
}

func cloneStateForScope(state State, scope Scope) State {
	out := state
	out.Records = append([]Record(nil), state.Records...)
	for i := range out.Records {
		if out.Records[i].Feedback != nil {
			copyFeedback := *out.Records[i].Feedback
			out.Records[i].Feedback = &copyFeedback
		}
	}
	out.Version = StateVersion
	out.RepositoryDigest = scope.RepositoryDigest()
	out.ScopeDigest = scope.ScopeDigest()
	out.Kind = scope.Kind
	out.Name = scope.Name
	out.Integrity = ""
	return out
}

func dropOldestVerified(state *State) bool {
	idx := -1
	for i, record := range state.Records {
		if record.Status != StatusVerified {
			continue
		}
		if idx == -1 || record.UpdatedAt < state.Records[idx].UpdatedAt || (record.UpdatedAt == state.Records[idx].UpdatedAt && record.ID < state.Records[idx].ID) {
			idx = i
		}
	}
	if idx == -1 {
		return false
	}
	state.Records = append(state.Records[:idx], state.Records[idx+1:]...)
	return true
}

func (s *Store) writeAtomic(state State, data []byte) error {
	versionDir := s.Root
	if err := ensurePrivateDir(versionDir); err != nil {
		return review.WrapError(review.ClassInternal, "reconcile.save", err)
	}
	repoDir := s.repositoryDir()
	if err := ensurePrivateDir(repoDir); err != nil {
		return review.WrapError(review.ClassInternal, "reconcile.save", err)
	}
	path := s.Path()
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return corrupt("state path is not a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return review.WrapError(review.ClassInternal, "reconcile.save", err)
	}
	tmp, err := os.CreateTemp(repoDir, ".findings-*.tmp")
	if err != nil {
		return review.WrapError(review.ClassInternal, "reconcile.save", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return review.WrapError(review.ClassInternal, "reconcile.save", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return review.WrapError(review.ClassInternal, "reconcile.save", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return review.WrapError(review.ClassInternal, "reconcile.save", err)
	}
	if err := tmp.Close(); err != nil {
		return review.WrapError(review.ClassInternal, "reconcile.save", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return review.WrapError(review.ClassInternal, "reconcile.save", err)
	}
	cleanup = false
	return nil
}

// ListRepository loads every valid state document for repository under root.
func ListRepository(root, repository string) ([]State, error) {
	if strings.TrimSpace(repository) == "" {
		return nil, invalid("repository is required")
	}
	abs, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil {
		return nil, invalid("finding state root: %v", err)
	}
	repoDigest := (Scope{Repository: repository}).RepositoryDigest()
	dir := filepath.Join(abs, repoDigest)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, review.WrapError(review.ClassUnavailable, "reconcile.list", err)
	}
	var out []State
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > MaxStateBytes {
			return nil, corrupt("invalid state file %q", name)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, review.WrapError(review.ClassUnavailable, "reconcile.list", err)
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		var state State
		if err := decoder.Decode(&state); err != nil {
			return nil, corrupt("decode state file %q: %v", name, err)
		}
		if err := ensureJSONEOF(decoder); err != nil {
			return nil, corrupt("decode state file %q: %v", name, err)
		}
		if err := verifyListedState(state, repository); err != nil {
			return nil, err
		}
		state.Records = sanitizeRecordsForMemory(state.Records)
		out = append(out, state)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func verifyListedState(state State, repository string) error {
	if state.Version != StateVersion {
		return corrupt("unsupported state version %q", state.Version)
	}
	if state.RepositoryDigest != (Scope{Repository: repository}).RepositoryDigest() {
		return corrupt("state repository digest mismatch")
	}
	if state.Kind != ScopeKindLocal && state.Kind != ScopeKindPR {
		return corrupt("state kind is invalid")
	}
	if strings.TrimSpace(state.Name) == "" || len(state.Name) > 512 || strings.ContainsAny(state.Name, "\x00\r\n") {
		return corrupt("state scope name is invalid")
	}
	expectedScope := Scope{Repository: repository, Kind: state.Kind, Name: state.Name}
	if state.ScopeDigest != expectedScope.ScopeDigest() {
		return corrupt("state scope digest mismatch")
	}
	expected, err := state.checksum()
	if err != nil {
		return corrupt("compute integrity: %v", err)
	}
	if state.Integrity != expected {
		return corrupt("state integrity check failed")
	}
	return validateRecords(state.Records)
}

var stateRedactor = rt.NewRedactor()

func sanitizeText(value string, maxBytes int) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	value = strings.ReplaceAll(value, "\x00", "")
	value = strings.TrimSpace(value)
	value = stateRedactor.Redact(value)
	value = truncateUTF8(value, maxBytes)
	return value
}

func truncateUTF8(value string, maxBytes int) string {
	if maxBytes <= 0 || len(value) <= maxBytes {
		return value
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

func sanitizeFinding(f review.Finding) review.Finding {
	out := f
	out.ID = ""
	out.State = ""
	out.Feedback = ""
	out.Location.Path = sanitizeText(out.Location.Path, 512)
	out.Description = sanitizeText(out.Description, MaxFindingDescription)
	out.Recommendation = sanitizeText(out.Recommendation, MaxFindingRecommendation)
	if out.Location.EndLine > 0 && out.Location.EndLine < out.Location.StartLine {
		out.Location.EndLine = out.Location.StartLine
	}
	return out
}

func sanitizeRecord(record Record) (Record, error) {
	out := record
	out.Finding = sanitizeFinding(out.Finding)
	if !validFindingID(out.ID) {
		return Record{}, invalid("record id is invalid")
	}
	if !out.Status.Valid() {
		return Record{}, invalid("record status is invalid")
	}
	out.Origin = sanitizeText(out.Origin, 64)
	if out.Feedback != nil {
		feedback := *out.Feedback
		if !feedback.Kind.Valid() {
			return Record{}, invalid("feedback kind is invalid")
		}
		feedback.Note = sanitizeText(feedback.Note, MaxFeedbackNote)
		out.Feedback = &feedback
	}
	if err := out.Finding.Validate(); err != nil {
		return Record{}, review.WrapError(review.ClassInvalidRequest, "reconcile.record", err)
	}
	return out, nil
}

// TouchUpdatedAt sets a state timestamp using now.
func (s *State) TouchUpdatedAt(now time.Time) {
	s.UpdatedAt = nowString(now)
}
