package mcp

import (
	"context"
	"log/slog"
	"testing"

	"github.com/doimus/backend/internal/registry"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// newTestService builds the service over a real in-memory registry.
func newTestService(t *testing.T) (*Service, *registry.Registry) {
	t.Helper()
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("registry.NewStore: %v", err)
	}
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("registry.NewRegistry: %v", err)
	}
	return New(Deps{
		Store:    store,
		Registry: reg,
		Log:      slog.New(slog.NewTextHandler(discard{}, nil)),
	}), reg
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// connect wires a client to the service's server over in-memory transports.
func connect(t *testing.T, s *Service) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	clientT, serverT := mcp.NewInMemoryTransports()
	serverSession, err := s.server.Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { serverSession.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func TestServer_ListsAllTools(t *testing.T) {
	svc, _ := newTestService(t)
	session := connect(t, svc)

	result, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	want := map[string]bool{
		"list_devices": false, "get_device": false, "set_device_state": false,
		"list_rooms": false, "set_room_state": false, "list_automations": false,
		"trigger_automation": false, "list_plugins": false, "get_system_info": false,
	}
	for _, tool := range result.Tools {
		if _, ok := want[tool.Name]; ok {
			want[tool.Name] = true
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("tool %q is not registered", name)
		}
	}
}

func TestServer_ListAndSetDevice(t *testing.T) {
	svc, reg := newTestService(t)
	if err := reg.Save(&registry.Device{
		ID: "dev-1", Name: "Lamp", Type: "light",
		Capabilities: []string{"on", "brightness"},
		State:        map[string]any{"on": false},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}
	session := connect(t, svc)
	ctx := context.Background()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_devices", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("list_devices: %v", err)
	}
	if text := firstText(res); !contains(text, "Lamp") {
		t.Errorf("list_devices output = %q; want it to mention Lamp", text)
	}

	res, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "set_device_state",
		Arguments: map[string]any{"id": "dev-1", "state": map[string]any{"on": true}},
	})
	if err != nil {
		t.Fatalf("set_device_state: %v", err)
	}
	if res.IsError {
		t.Fatalf("set_device_state returned an error: %s", firstText(res))
	}
	d, _ := reg.GetByID("dev-1")
	if d.State["on"] != true {
		t.Errorf("device state on = %v; want true", d.State["on"])
	}

	// A key the device does not declare must be refused.
	res, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "set_device_state",
		Arguments: map[string]any{"id": "dev-1", "state": map[string]any{"bogus": 1}},
	})
	if err != nil {
		t.Fatalf("set_device_state (bad key): %v", err)
	}
	if !res.IsError {
		t.Error("an unknown capability key was accepted; it must be refused")
	}
}

// Enabling MCP mints a dedicated bearer token that authenticates agents
// without exposing the admin JWT; the token survives a reload and rotation
// invalidates the previous one.
func TestService_MCPToken(t *testing.T) {
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	svc := New(Deps{Store: store, Log: slog.New(slog.NewTextHandler(discard{}, nil))})
	if svc.Token() != "" {
		t.Fatal("token should be empty before MCP is enabled")
	}
	if svc.TokenMatches("anything") {
		t.Fatal("TokenMatches must be false when no token exists")
	}
	if err := svc.Configure(true); err != nil {
		t.Fatalf("Configure(true): %v", err)
	}
	token := svc.Token()
	if token == "" {
		t.Fatal("enabling MCP did not mint a token")
	}
	if !svc.TokenMatches(token) {
		t.Fatal("TokenMatches rejected the minted token")
	}
	if svc.TokenMatches("wrong-"+token) || svc.TokenMatches("") {
		t.Fatal("TokenMatches accepted a wrong/empty token")
	}

	reloaded := New(Deps{Store: store, Log: slog.New(slog.NewTextHandler(discard{}, nil))})
	if reloaded.Token() != token {
		t.Fatalf("token did not survive reload: got %q want %q", reloaded.Token(), token)
	}

	rotated, err := svc.RotateToken()
	if err != nil {
		t.Fatalf("RotateToken: %v", err)
	}
	if rotated == token {
		t.Fatal("RotateToken returned the same token")
	}
	if svc.TokenMatches(token) {
		t.Fatal("old token still matches after rotation")
	}
	if !svc.TokenMatches(rotated) {
		t.Fatal("rotated token does not match")
	}
}

func firstText(res *mcp.CallToolResult) string {
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			return t.Text
		}
	}
	return ""
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
