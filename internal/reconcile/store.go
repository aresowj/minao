package reconcile

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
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

// RootFromEnv resolves the private local finding-state root from trusted
// operator environment and home directory.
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
			return "", fmt.Errorf("MINAO_FINDINGS_DIR contains NUL")
		}
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return "", fmt.Errorf("MINAO_FINDINGS_DIR: %w", err)
		}
		return filepath.Join(abs, "v2"), nil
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
			return "", fmt.Errorf("finding state directory cannot be resolved; set MINAO_FINDINGS_DIR")
		}
		base = filepath.Join(home, ".local", "state")
	}
	if strings.ContainsRune(base, '\x00') {
		return "", fmt.Errorf("finding state base contains NUL")
	}
	abs, err := filepath.Abs(base)
	if err != nil {
		return "", fmt.Errorf("finding state base: %w", err)
	}
	return filepath.Join(abs, "minao", "findings", "v2"), nil
}

// Store reads and atomically writes one private local state document.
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
		return nil, errors.New("finding state root is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("finding state root: %w", err)
	}
	if abs == string(filepath.Separator) || filepath.Dir(abs) == abs {
		return nil, errors.New("finding state root must not be the filesystem root")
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
		return os.Chmod(path, 0o700)
	}
	return nil
}

// Load reads and strictly validates state. A missing file returns an empty
// state and exists=false.
func (s *Store) Load() (State, bool, error) {
	if s == nil {
		return State{}, false, errors.New("finding store is nil")
	}
	return s.loadUnlocked()
}

func (s *Store) loadUnlocked() (State, bool, error) {
	path := s.Path()
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return NewState(s.Scope), false, nil
	}
	if err != nil {
		return State{}, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return State{}, false, errors.New("state path is not a regular file")
	}
	if info.Size() > MaxStateBytes {
		return State{}, false, fmt.Errorf("state file exceeds %d bytes", MaxStateBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return State{}, false, err
	}
	state, err := decodeState(data)
	if err != nil {
		return State{}, false, err
	}
	if err := verifyState(s.Scope, state); err != nil {
		return State{}, false, err
	}
	return state, true, nil
}

func decodeState(data []byte) (State, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var state State
	if err := decoder.Decode(&state); err != nil {
		return State{}, fmt.Errorf("decode state: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return State{}, errors.New("decode state: trailing JSON value")
		}
		return State{}, fmt.Errorf("decode state: %w", err)
	}
	return state, nil
}

func verifyState(scope Scope, state State) error {
	if state.Version != StateVersion {
		return fmt.Errorf("unsupported state version %q", state.Version)
	}
	if state.RepositoryDigest != scope.RepositoryDigest() || state.ScopeDigest != scope.ScopeDigest() || state.Name != scope.Name {
		return errors.New("state scope does not match requested repository and scope")
	}
	return validateRecords(state.Findings)
}

func validateRecords(records []Record) error {
	if len(records) > MaxRecords {
		return fmt.Errorf("state has %d findings, exceeding the %d-record bound", len(records), MaxRecords)
	}
	seen := make(map[string]bool, len(records))
	for i, record := range records {
		if !validFindingID(record.ID) {
			return fmt.Errorf("findings[%d].id is invalid", i)
		}
		if seen[record.ID] {
			return fmt.Errorf("findings[%d].id is duplicated", i)
		}
		seen[record.ID] = true
		if err := record.Finding.Validate(); err != nil {
			return fmt.Errorf("findings[%d].finding: %w", i, err)
		}
		if len(record.Finding.Description) > MaxFindingDescription || len(record.Finding.Recommendation) > MaxFindingRecommendation {
			return fmt.Errorf("findings[%d].finding exceeds bounded text limits", i)
		}
	}
	return nil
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

func sanitizeFinding(finding review.Finding) review.Finding {
	out := finding
	out.Location.Path = sanitizeText(out.Location.Path, 512)
	out.Description = sanitizeText(out.Description, MaxFindingDescription)
	out.Recommendation = sanitizeText(out.Recommendation, MaxFindingRecommendation)
	if out.Location.EndLine > 0 && out.Location.EndLine < out.Location.StartLine {
		out.Location.EndLine = out.Location.StartLine
	}
	return out
}

// Save validates, bounds, and atomically writes state with owner-only
// permissions under a per-scope lock. It never silently drops active
// findings: overflow is an explicit error and leaves any previous state
// unchanged.
func (s *Store) Save(state State) error {
	if s == nil {
		return errors.New("finding store is nil")
	}
	return s.withLock(func() error {
		return s.saveUnlocked(state)
	})
}

// Update serializes a read-modify-write update for this scope under a lock,
// re-reading the latest state before applying the caller's mutation.
func (s *Store) Update(mutate func(State) (State, error)) (State, error) {
	if s == nil {
		return State{}, errors.New("finding store is nil")
	}
	var updated State
	err := s.withLock(func() error {
		current, _, err := s.loadUnlocked()
		if err != nil {
			return err
		}
		next, err := mutate(current)
		if err != nil {
			return err
		}
		if err := s.saveUnlocked(next); err != nil {
			return err
		}
		updated = next
		return nil
	})
	if err != nil {
		return State{}, err
	}
	return updated, nil
}

func (s *Store) lockPath() string {
	return s.Path() + ".lock"
}

func (s *Store) stealLockPath() string {
	return s.lockPath() + ".steal"
}

var errFindingLockHeld = errors.New("finding state lock is held")

func newLockToken() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

func (s *Store) tryAcquireLock(token string) error {
	lock, err := os.OpenFile(s.lockPath(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return errFindingLockHeld
	}
	if err != nil {
		return err
	}
	_, writeErr := lock.WriteString(token)
	closeErr := lock.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(s.lockPath())
		if writeErr != nil {
			return writeErr
		}
		return closeErr
	}
	return nil
}

func (s *Store) acquireStealLock() (func(), error) {
	deadline := time.Now().Add(time.Second)
	for {
		steal, err := os.OpenFile(s.stealLockPath(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = steal.Close()
			return func() { _ = os.Remove(s.stealLockPath()) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if info, statErr := os.Lstat(s.stealLockPath()); statErr == nil && time.Since(info.ModTime()) > 5*time.Minute {
			_ = os.Remove(s.stealLockPath())
			continue
		}
		if time.Now().After(deadline) {
			return nil, errors.New("timed out waiting for finding state lock ownership")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *Store) tryBreakStaleLock() {
	release, err := s.acquireStealLock()
	if err != nil {
		return
	}
	defer release()
	info, err := os.Lstat(s.lockPath())
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return
	}
	if time.Since(info.ModTime()) < 5*time.Minute {
		return
	}
	_ = os.Remove(s.lockPath())
}

func (s *Store) releaseLock(token string) error {
	release, err := s.acquireStealLock()
	if err != nil {
		return err
	}
	defer release()
	data, err := os.ReadFile(s.lockPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(data)) != token {
		return nil
	}
	if err := os.Remove(s.lockPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *Store) withLock(fn func() error) error {
	if err := ensurePrivateDir(s.Root); err != nil {
		return err
	}
	if err := ensurePrivateDir(s.repositoryDir()); err != nil {
		return err
	}
	token, err := newLockToken()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := s.tryAcquireLock(token)
		if err == nil {
			break
		}
		if !errors.Is(err, errFindingLockHeld) {
			return err
		}
		s.tryBreakStaleLock()
		if time.Now().After(deadline) {
			return errors.New("timed out waiting for finding state lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer func() { _ = s.releaseLock(token) }()
	return fn()
}

func (s *Store) saveUnlocked(state State) error {
	if err := s.Scope.Validate(); err != nil {
		return err
	}
	out := State{
		Version:          StateVersion,
		RepositoryDigest: s.Scope.RepositoryDigest(),
		ScopeDigest:      s.Scope.ScopeDigest(),
		Name:             s.Scope.Name,
		Target:           state.Target,
		HasAttachments:   state.HasAttachments,
		UpdatedAt:        state.UpdatedAt,
		Findings:         make([]Record, 0, len(state.Findings)),
	}
	for _, record := range state.Findings {
		record.Finding = sanitizeFinding(record.Finding)
		out.Findings = append(out.Findings, record)
	}
	sort.SliceStable(out.Findings, func(i, j int) bool { return out.Findings[i].ID < out.Findings[j].ID })
	if err := validateRecords(out.Findings); err != nil {
		return err
	}
	data, err := json.MarshalIndent(&out, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > MaxStateBytes {
		return fmt.Errorf("finding state exceeds the %d-byte bound with active findings", MaxStateBytes)
	}
	return s.writeAtomic(data)
}

func (s *Store) writeAtomic(data []byte) error {
	if err := ensurePrivateDir(s.Root); err != nil {
		return err
	}
	repoDir := s.repositoryDir()
	if err := ensurePrivateDir(repoDir); err != nil {
		return err
	}
	path := s.Path()
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("state path is not a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(repoDir, ".findings-*.tmp")
	if err != nil {
		return err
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
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// ListRepository loads every valid local state document for repository.
func ListRepository(root, repository string) ([]State, error) {
	if strings.TrimSpace(repository) == "" {
		return nil, errors.New("repository is required")
	}
	abs, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil {
		return nil, fmt.Errorf("finding state root: %w", err)
	}
	repoDigest := (Scope{Repository: repository}).RepositoryDigest()
	dir := filepath.Join(abs, repoDigest)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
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
			return nil, fmt.Errorf("invalid state file %q", name)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		state, err := decodeState(data)
		if err != nil {
			return nil, fmt.Errorf("state file %q: %w", name, err)
		}
		if state.Version != StateVersion || state.RepositoryDigest != repoDigest {
			return nil, fmt.Errorf("state file %q has mismatched repository scope", name)
		}
		scope := Scope{Repository: repository, Name: state.Name}
		if err := scope.Validate(); err != nil {
			return nil, fmt.Errorf("state file %q: %w", name, err)
		}
		if err := verifyState(scope, state); err != nil {
			return nil, fmt.Errorf("state file %q: %w", name, err)
		}
		out = append(out, state)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ReportForState builds a report for a loaded state without mutating it.
func ReportForState(scope Scope, state State) Report {
	report := Report{
		Version:   StateVersion,
		Scope:     ReportScope{Name: scope.Name, RepositoryDigest: scope.RepositoryDigest()},
		Target:    state.Target,
		UpdatedAt: state.UpdatedAt,
		Findings:  make([]FindingReport, 0, len(state.Findings)),
	}
	for _, record := range state.Findings {
		report.Findings = append(report.Findings, FindingReport{
			ID:             record.ID,
			Severity:       record.Finding.Severity,
			Location:       record.Finding.Location,
			Description:    record.Finding.Description,
			Recommendation: record.Finding.Recommendation,
			UpdatedAt:      record.UpdatedAt,
		})
	}
	sort.SliceStable(report.Findings, func(i, j int) bool {
		a, b := report.Findings[i], report.Findings[j]
		if ra, rb := severityRank(a.Severity), severityRank(b.Severity); ra != rb {
			return ra > rb
		}
		if a.Location.Path != b.Location.Path {
			return a.Location.Path < b.Location.Path
		}
		if a.Location.StartLine != b.Location.StartLine {
			return a.Location.StartLine < b.Location.StartLine
		}
		return a.ID < b.ID
	})
	return report
}

// RenderReportMarkdown renders a compact human-readable local findings report.
func RenderReportMarkdown(report Report) string {
	var b strings.Builder
	b.WriteString("# Minao Findings\n\n")
	fmt.Fprintf(&b, "- **Scope:** `%s`\n", report.Scope.Name)
	if report.Target != "" {
		fmt.Fprintf(&b, "- **Target:** `%s`\n", report.Target)
	}
	if len(report.Findings) == 0 {
		b.WriteString("\nNo tracked findings.\n")
		return b.String()
	}
	b.WriteString("\n## Findings\n\n")
	for _, finding := range report.Findings {
		fmt.Fprintf(&b, "- **[%s]** `%s` id `%s` — %s\n",
			strings.ToUpper(string(finding.Severity)), finding.Location.String(), finding.ID, finding.Description)
		if finding.Recommendation != "" {
			fmt.Fprintf(&b, "  - **Recommendation:** %s\n", finding.Recommendation)
		}
	}
	return b.String()
}
