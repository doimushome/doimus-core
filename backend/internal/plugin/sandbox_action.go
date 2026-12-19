package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/doimus/backend/internal/crypto"
)

// actionTimeout bounds how long a plugin action result is awaited before giving
// up. It must comfortably exceed the slowest expected action (a Tuya account
// link is answered immediately — the plugin starts the link and returns the QR;
// polling happens in separate actions).
const actionTimeout = 20 * time.Second

// ErrActionTimeout is returned when a plugin does not answer an action in time.
var ErrActionTimeout = errors.New("plugin action timed out")

// ActionError is a failure the plugin itself reported (e.g. a bad user code).
// Callers surface Message to the user; it is not a hub fault.
type ActionError struct {
	Action  string
	Message string
}

func (e *ActionError) Error() string {
	return fmt.Sprintf("plugin action %q failed: %s", e.Action, e.Message)
}

type actionResult struct {
	ok     bool
	result json.RawMessage
	err    string
}

// SendAction asks the plugin to run a named action and waits for its result.
//
// Actions are the plugin-defined escape hatch behind the hub's action endpoint:
// a plugin registers handlers with api.onAction() in the Node runtime, and the
// hub (or a setup page) can call one by name. A plugin that registers no
// handler never answers, which surfaces as ErrActionTimeout — so callers should
// treat a timeout as "this plugin does not support that action".
func (s *Sandbox) SendAction(ctx context.Context, action string, params map[string]any) (json.RawMessage, error) {
	id := crypto.RandomID()
	ch := make(chan actionResult, 1)

	s.mu.Lock()
	if s.pendingActions == nil {
		s.pendingActions = make(map[string]chan actionResult)
	}
	s.pendingActions[id] = ch
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.pendingActions, id)
		s.mu.Unlock()
	}()

	if err := s.send(outgoingMessage{
		Type:     "action",
		Action:   action,
		ActionID: id,
		Params:   params,
	}); err != nil {
		return nil, err
	}

	select {
	case res := <-ch:
		if !res.ok {
			return nil, &ActionError{Action: action, Message: res.err}
		}
		return res.result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(actionTimeout):
		return nil, ErrActionTimeout
	}
}

// resolveAction delivers an action result to the waiting caller, if any. A
// result naming an unknown id (a late answer to a timed-out action) is dropped.
func (s *Sandbox) resolveAction(id string, ok bool, result json.RawMessage, errMsg string) {
	s.mu.Lock()
	ch := s.pendingActions[id]
	s.mu.Unlock()
	if ch == nil {
		return
	}
	// Buffered channel of size 1: this never blocks the read loop.
	ch <- actionResult{ok: ok, result: result, err: errMsg}
}
