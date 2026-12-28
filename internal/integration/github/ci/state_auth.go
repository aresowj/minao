package ci

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

// StateKeyEnv names the runner-supplied secret used to authenticate phase
// state across prepare, execute/resume, and finalize. The action step must not
// receive this value.
const StateKeyEnv = "MINAO_STATE_KEY"

func (r *Runner) storedStateKey() []byte {
	if value := strings.TrimSpace(r.env(StateKeyEnv)); value != "" {
		return []byte(value)
	}
	return nil
}

func (r *Runner) requireActionStateKey() ([]byte, error) {
	key := r.storedStateKey()
	if len(key) < 32 {
		return nil, fmt.Errorf("%s must be set to at least 32 characters for Claude action runs", StateKeyEnv)
	}
	return key, nil
}

func computeStateMAC(state *PhaseState, key []byte) (string, error) {
	copied := *state
	copied.Integrity = ""
	copied.StateMAC = ""
	data, err := json.Marshal(&copied)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

func saveAuthenticatedState(path string, state *PhaseState, key []byte) error {
	if len(key) == 0 {
		return SaveState(path, state)
	}
	copied := *state
	mac, err := computeStateMAC(&copied, key)
	if err != nil {
		return review.WrapError(review.ClassInternal, "ci.state", err)
	}
	copied.StateMAC = mac
	if err := saveStateWithVersion(path, &copied, true); err != nil {
		return err
	}
	*state = copied
	return nil
}

func loadAuthenticatedState(path string, key []byte) (PhaseState, error) {
	state, err := LoadState(path)
	if err != nil {
		return PhaseState{}, err
	}
	if len(key) == 0 {
		if state.StateMAC != "" {
			return PhaseState{}, review.WrapError(review.ClassInvalidRequest, "ci.state",
				errors.New("state authentication key is unavailable"))
		}
		return state, nil
	}
	if strings.TrimSpace(state.StateMAC) == "" {
		return PhaseState{}, review.WrapError(review.ClassInvalidRequest, "ci.state", ErrStateTampered)
	}
	expected, err := computeStateMAC(&state, key)
	if err != nil {
		return PhaseState{}, review.WrapError(review.ClassInternal, "ci.state", err)
	}
	if !hmac.Equal([]byte(state.StateMAC), []byte(expected)) {
		return PhaseState{}, review.WrapError(review.ClassInvalidRequest, "ci.state", ErrStateTampered)
	}
	return state, nil
}

func (r *Runner) loadRunnerState(stateDir string) (PhaseState, error) {
	return loadAuthenticatedState(StateFilePath(stateDir), r.storedStateKey())
}

func (r *Runner) saveRunnerState(stateDir string, state *PhaseState) error {
	return saveAuthenticatedState(StateFilePath(stateDir), state, r.storedStateKey())
}

const (
	actionIsolationMarkerFile    = "action-isolation.marker"
	actionIsolationMarkerVersion = 1
	maxActionMarkerBytes         = 4096
)

// actionIsolationMarker proves that prepare activated action-mode workspace
// hook isolation for a specific workspace. It is authenticated with the
// per-run state key so a model-writable state directory cannot forge it.
type actionIsolationMarker struct {
	Version   int    `json:"version"`
	AuthMode  string `json:"auth_mode"`
	Workspace string `json:"workspace"`
	MAC       string `json:"mac"`
}

func actionIsolationMarkerPath(stateDir string) string {
	return filepath.Join(stateDir, actionIsolationMarkerFile)
}

func actionIsolationMarkerMAC(marker actionIsolationMarker, key []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "minao-action-isolation-v1\n%d\n%s\n%s",
		marker.Version, marker.AuthMode, marker.Workspace)
	return hex.EncodeToString(mac.Sum(nil))
}

func writeActionIsolationMarker(stateDir, authMode, workspaceDir string, key []byte) error {
	if len(key) == 0 {
		return errors.New("state authentication key is required for action isolation marker")
	}
	marker := actionIsolationMarker{
		Version:   actionIsolationMarkerVersion,
		AuthMode:  authMode,
		Workspace: filepath.Clean(workspaceDir),
	}
	marker.MAC = actionIsolationMarkerMAC(marker, key)
	data, err := json.Marshal(&marker)
	if err != nil {
		return err
	}
	path := actionIsolationMarkerPath(stateDir)
	if _, err := os.Lstat(path); err == nil {
		return errors.New("action isolation marker already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp-%d", path, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func verifyActionIsolationMarker(stateDir, workspaceDir string, key []byte) (string, bool) {
	if len(key) == 0 {
		return "", false
	}
	path := actionIsolationMarkerPath(stateDir)
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
		info.Size() <= 0 || info.Size() > maxActionMarkerBytes {
		return "", false
	}
	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer file.Close()
	after, err := file.Stat()
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(info, after) {
		return "", false
	}
	data, err := io.ReadAll(io.LimitReader(file, maxActionMarkerBytes+1))
	if err != nil || len(data) > maxActionMarkerBytes {
		return "", false
	}
	var marker actionIsolationMarker
	if err := json.Unmarshal(data, &marker); err != nil {
		return "", false
	}
	if marker.Version != actionIsolationMarkerVersion ||
		(marker.AuthMode != AuthModeOAuth && marker.AuthMode != AuthModeWIF) ||
		filepath.Clean(marker.Workspace) != filepath.Clean(workspaceDir) {
		return "", false
	}
	expected := actionIsolationMarkerMAC(marker, key)
	if !hmac.Equal([]byte(marker.MAC), []byte(expected)) {
		return "", false
	}
	return marker.AuthMode, true
}
