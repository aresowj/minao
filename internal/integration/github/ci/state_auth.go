package ci

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"

	"github.com/aresowj/minao/internal/review"
)

// StateKeyEnv names the runner-supplied secret used to authenticate phase
// state across prepare, execute/resume, and finalize. The action step must not
// receive this value.
const StateKeyEnv = "MINAO_STATE_KEY"

var stateKeyRegistry = struct {
	sync.Mutex
	keys map[string][]byte
}{keys: make(map[string][]byte)}

func normalizedStateDirKey(stateDir string) string {
	abs, err := filepath.Abs(stateDir)
	if err != nil {
		return filepath.Clean(stateDir)
	}
	return filepath.Clean(abs)
}

func lookupRegisteredStateKey(stateDir string) []byte {
	key := normalizedStateDirKey(stateDir)
	stateKeyRegistry.Lock()
	defer stateKeyRegistry.Unlock()
	stored := stateKeyRegistry.keys[key]
	if len(stored) == 0 {
		return nil
	}
	return append([]byte(nil), stored...)
}

func registerStateKey(stateDir string, key []byte) {
	dirKey := normalizedStateDirKey(stateDir)
	stateKeyRegistry.Lock()
	defer stateKeyRegistry.Unlock()
	stateKeyRegistry.keys[dirKey] = append([]byte(nil), key...)
}

func (r *Runner) storedStateKey(stateDir string) []byte {
	if value := strings.TrimSpace(r.env(StateKeyEnv)); value != "" {
		return []byte(value)
	}
	return lookupRegisteredStateKey(stateDir)
}

func (r *Runner) ensureStateKey(stateDir string) ([]byte, error) {
	if key := r.storedStateKey(stateDir); len(key) > 0 {
		registerStateKey(stateDir, key)
		return key, nil
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, review.WrapError(review.ClassInternal, "ci.state", err)
	}
	registerStateKey(stateDir, key)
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
	return loadAuthenticatedState(StateFilePath(stateDir), r.storedStateKey(stateDir))
}

func (r *Runner) saveRunnerState(stateDir string, state *PhaseState) error {
	return saveAuthenticatedState(StateFilePath(stateDir), state, r.storedStateKey(stateDir))
}
