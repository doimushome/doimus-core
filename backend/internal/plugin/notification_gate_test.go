package plugin

import (
	"log/slog"
	"testing"
)

func TestSandboxNotificationGate(t *testing.T) {
	var delivered int
	var gotTitle, gotBody string
	var gotData map[string]string
	var gotActions []NotificationAction

	newSandbox := func(perms []string) *Sandbox {
		return &Sandbox{
			cfg: SandboxConfig{
				PluginID:    "plugin-1",
				Permissions: perms,
				Log:         slog.New(slog.DiscardHandler),
				OnNotification: func(_ string, title, body string, data map[string]string, actions []NotificationAction) {
					delivered++
					gotTitle, gotBody, gotData, gotActions = title, body, data, actions
				},
			},
		}
	}

	denied := newSandbox([]string{"devices:read"})
	denied.handleMessage(incomingMessage{
		Type: "notification", Title: "T", Body: "B", Data: map[string]string{"deviceId": "cleaning-planner"},
		Actions: []NotificationAction{{Title: "Confirm", Action: "demo.confirm"}},
	})
	if delivered != 0 {
		t.Fatal("notification delivered without the notifications permission")
	}

	allowed := newSandbox([]string{"notifications"})
	allowed.handleMessage(incomingMessage{
		Type: "notification", Title: "Cleaning Planner", Body: "RoboVac started",
		Data:    map[string]string{"deviceId": "cleaning-planner"},
		Actions: []NotificationAction{{Title: "Continue", Action: "cleaning.continue", Params: map[string]any{"x": 1}}},
	})
	if delivered != 1 {
		t.Fatalf("delivered = %d; want 1", delivered)
	}
	if gotTitle != "Cleaning Planner" || gotBody != "RoboVac started" || gotData["deviceId"] != "cleaning-planner" {
		t.Fatalf("unexpected notification: %q / %q / %v", gotTitle, gotBody, gotData)
	}
	if len(gotActions) != 1 || gotActions[0].Title != "Continue" || gotActions[0].Action != "cleaning.continue" {
		t.Fatalf("actions = %+v; want the declared button", gotActions)
	}
}
