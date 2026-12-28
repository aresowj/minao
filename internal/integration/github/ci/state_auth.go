package ci

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
