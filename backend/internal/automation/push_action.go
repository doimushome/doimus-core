package automation

import (
	"context"
	"fmt"
	"time"

	"github.com/doimus/backend/internal/crypto"
	"github.com/doimus/backend/internal/registry"
)

// Notification is an automation push. Title and body are interpolated copies;
// Actions are the optional interactive buttons, each carrying a one-shot token
// the app echoes back to the hub when the user taps it.
type Notification struct {
	Title    string
	Body     string
	DeviceID string
	Actions  []NotificationAction
}

// NotificationAction is one button on an automation notification. Token is
// opaque to the client: POST /api/v1/push/action resolves and burns it.
type NotificationAction struct {
	Title string `json:"title"`
	Token string `json:"token"`
}

// pushActionTTL bounds how long a notification's action token stays usable.
// An old notification in the tray must not be able to act on the home hours
// later.
const pushActionTTL = time.Hour

// pushAction is the deferred write a notification button performs when tapped.
type pushAction struct {
	ruleID    string
	deviceIDs []string
	state     map[string]any
	expiresAt time.Time
}

// mintPushActions issues a token for every button of a notify action, replacing
// any still-pending tokens from the same rule so a stale notification cannot
// fire the old copy of the action. Returns the client-facing buttons.
func (e *Engine) mintPushActions(rule *AutomationRule, buttons []registry.NotifyActionButton, trig *triggerInfo) []NotificationAction {
	if len(buttons) == 0 {
		return nil
	}
	now := time.Now()
	out := make([]NotificationAction, 0, len(buttons))

	e.actionMu.Lock()
	defer e.actionMu.Unlock()
	// Drop this rule's earlier tokens and anything already expired.
	for token, act := range e.pendingActions {
		if act.ruleID == rule.ID || now.After(act.expiresAt) {
			delete(e.pendingActions, token)
		}
	}
	for _, button := range buttons {
		token := "act_" + crypto.RandomID()
		e.pendingActions[token] = pushAction{
			ruleID:    rule.ID,
			deviceIDs: button.DeviceIDs,
			state:     button.State,
			expiresAt: now.Add(pushActionTTL),
		}
		title := e.interpolateNotify(button.Title, rule, trig)
		out = append(out, NotificationAction{Title: title, Token: token})
	}
	return out
}

// ConsumePushAction resolves and burns a notification action token, then runs
// its set_device write. The token is deleted before execution so a double tap,
// app retry or concurrent request cannot run the action more than once.
func (e *Engine) ConsumePushAction(token string) error {
	e.actionMu.Lock()
	act, ok := e.pendingActions[token]
	if ok {
		delete(e.pendingActions, token)
	}
	e.actionMu.Unlock()
	if !ok {
		return fmt.Errorf("unknown or already used action")
	}
	if time.Now().After(act.expiresAt) {
		return fmt.Errorf("action expired")
	}
	// The button is a set_device action, so run it through the same execution
	// path: the hub cache plus the plugin command forwarder.
	return e.executeSetDevice(context.Background(), &AutomationRule{ID: "push-action", Name: "Notification action"}, 0, ThenAction{
		DeviceIDs: act.deviceIDs,
		State:     act.state,
	})
}
