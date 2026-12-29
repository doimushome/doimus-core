package plugin

import (
	"encoding/json"
	"testing"
	"time"
)

func TestHandlePluginNotificationMintsActionTokens(t *testing.T) {
	m := &Manager{}
	var gotTitle, gotBody string
	var gotData map[string]string
	m.SetNotifier(func(_ string, title, body string, data map[string]string) {
		gotTitle, gotBody, gotData = title, body, data
	})

	m.handlePluginNotification("plugin-a", "Adaptive Thermostat", "Switch to Away?", map[string]string{
		"deviceId": "doimus-adaptive-thermostat",
		"actions":  `[{"title":"Spoofed","token":"stolen"}]`,
	}, []NotificationAction{
		{Title: "Switch to Away", Action: "adaptive.away.confirm", Params: map[string]any{"lang": "it"}, TTLSeconds: 43200},
		{Title: "Second", Action: "demo.second"},
		{Title: "Third dropped", Action: "demo.third"},
	})

	if gotTitle != "Adaptive Thermostat" || gotBody != "Switch to Away?" {
		t.Fatalf("unexpected notification text: %q / %q", gotTitle, gotBody)
	}
	if gotData["deviceId"] != "doimus-adaptive-thermostat" {
		t.Fatalf("deviceId lost: %v", gotData)
	}

	var buttons []notificationActionButton
	if err := json.Unmarshal([]byte(gotData["actions"]), &buttons); err != nil {
		t.Fatalf("data.actions is not a button list: %v (%q)", err, gotData["actions"])
	}
	if len(buttons) != maxPluginNotificationActions {
		t.Fatalf("buttons = %d; want %d (max two)", len(buttons), maxPluginNotificationActions)
	}
	if buttons[0].Title != "Switch to Away" || buttons[1].Title != "Second" {
		t.Fatalf("unexpected buttons: %+v", buttons)
	}
	for _, button := range buttons {
		if button.Token == "" || button.Token == "stolen" {
			t.Fatalf("token was not hub-minted: %+v", button)
		}
	}

	m.pushActionMu.Lock()
	pending := m.pendingPushActions[buttons[0].Token]
	m.pushActionMu.Unlock()
	if pending.pluginID != "plugin-a" || pending.action != "adaptive.away.confirm" {
		t.Fatalf("pending action = %+v; want the plugin action server-side", pending)
	}
	if pending.params["lang"] != "it" {
		t.Fatalf("pending params = %v; want lang=it", pending.params)
	}
	ttl := time.Until(pending.expiresAt)
	if ttl < 11*time.Hour || ttl > 12*time.Hour+time.Minute {
		t.Fatalf("requested TTL not honoured: %v", ttl)
	}
}

func TestHandlePluginNotificationStripsSpoofedActionsWithoutActions(t *testing.T) {
	m := &Manager{}
	var gotData map[string]string
	m.SetNotifier(func(_ string, _, _ string, data map[string]string) { gotData = data })

	m.handlePluginNotification("plugin-a", "T", "B", map[string]string{
		"deviceId": "dev",
		"actions":  `[{"title":"Spoofed","token":"stolen"}]`,
	}, nil)

	if _, ok := gotData["actions"]; ok {
		t.Fatalf("spoofed actions survived: %v", gotData)
	}
	if gotData["deviceId"] != "dev" {
		t.Fatalf("deviceId lost: %v", gotData)
	}
}

func TestHandlePluginNotificationClampsTTL(t *testing.T) {
	m := &Manager{}
	var token string
	m.SetNotifier(func(_ string, _, _ string, data map[string]string) {
		var buttons []notificationActionButton
		_ = json.Unmarshal([]byte(data["actions"]), &buttons)
		if len(buttons) == 1 {
			token = buttons[0].Token
		}
	})

	m.handlePluginNotification("plugin-a", "T", "B", nil, []NotificationAction{
		{Title: "Long", Action: "demo.long", TTLSeconds: 999999},
	})
	if token == "" {
		t.Fatal("no token minted")
	}
	m.pushActionMu.Lock()
	expiresAt := m.pendingPushActions[token].expiresAt
	m.pushActionMu.Unlock()
	ttl := time.Until(expiresAt)
	if ttl > maxPluginPushActionTTL+time.Second {
		t.Fatalf("TTL = %v; want capped at %v", ttl, maxPluginPushActionTTL)
	}
}

func TestConsumePushActionRunsPluginActionOnce(t *testing.T) {
	sb, h := newActionSandbox(t)
	m := &Manager{sandboxes: map[string]*Sandbox{"p1": sb}}

	m.pushActionMu.Lock()
	m.pendingPushActions = map[string]pendingPluginPushAction{
		"act_test": {
			pluginID:  "p1",
			action:    "adaptive.away.confirm",
			params:    map[string]any{"x": 1},
			expiresAt: time.Now().Add(time.Minute),
		},
	}
	m.pushActionMu.Unlock()

	outcome := make(chan error, 1)
	go func() { outcome <- m.ConsumePushAction("act_test") }()

	var msg outgoingMessage
	select {
	case raw := <-h.writeCh:
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatalf("unmarshal action message: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("no action message for the notification action")
	}
	if msg.Type != "action" || msg.Action != "adaptive.away.confirm" {
		t.Fatalf("outgoing message = %+v; want the plugin action", msg)
	}
	if msg.Params["x"] != float64(1) {
		t.Fatalf("params = %v; want x=1", msg.Params)
	}
	sb.resolveAction(msg.ActionID, true, json.RawMessage(`{"ok":true}`), "")

	if err := <-outcome; err != nil {
		t.Fatalf("ConsumePushAction: %v", err)
	}
	if err := m.ConsumePushAction("act_test"); err == nil {
		t.Fatal("second consume succeeded; token must be single-use")
	}
}

func TestConsumePushActionRejectsUnknownAndExpired(t *testing.T) {
	m := &Manager{}
	if err := m.ConsumePushAction("act_unknown"); err == nil {
		t.Fatal("unknown token consumed")
	}

	m.pendingPushActions = map[string]pendingPluginPushAction{
		"act_expired": {pluginID: "p1", action: "demo", expiresAt: time.Now().Add(-time.Second)},
	}
	if err := m.ConsumePushAction("act_expired"); err == nil {
		t.Fatal("expired token consumed")
	}
}
