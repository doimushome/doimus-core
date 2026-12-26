package plugin

import (
	"log/slog"
	"testing"
)

func TestSandboxNotificationGate(t *testing.T) {
	var delivered int
	var gotTitle, gotBody string
	var gotData map[string]string

	newSandbox := func(perms []string) *Sandbox {
		return &Sandbox{
			cfg: SandboxConfig{
				PluginID:    "plugin-1",
				Permissions: perms,
				Log:         slog.New(slog.DiscardHandler),
				OnNotification: func(_ string, title, body string, data map[string]string) {
					delivered++
					gotTitle, gotBody, gotData = title, body, data
				},
			},
		}
	}

	denied := newSandbox([]string{"devices:read"})
	denied.handleMessage(incomingMessage{
		Type: "notification", Title: "T", Body: "B", Data: map[string]string{"deviceId": "cleaning-planner"},
	})
	if delivered != 0 {
		t.Fatal("notification delivered without the notifications permission")
	}

	allowed := newSandbox([]string{"notifications"})
	allowed.handleMessage(incomingMessage{
		Type: "notification", Title: "Cleaning Planner", Body: "RoboVac started",
		Data: map[string]string{"deviceId": "cleaning-planner"},
	})
	if delivered != 1 {
		t.Fatalf("delivered = %d; want 1", delivered)
	}
	if gotTitle != "Cleaning Planner" || gotBody != "RoboVac started" || gotData["deviceId"] != "cleaning-planner" {
		t.Fatalf("unexpected notification: %q / %q / %v", gotTitle, gotBody, gotData)
	}
}
