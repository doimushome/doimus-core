package api

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/doimus/backend/internal/pushrelay"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

func newPushTestHandler(t *testing.T, relayURL string) *pushHandler {
	t.Helper()
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	relay := pushrelay.New(store, slog.New(slog.DiscardHandler))
	t.Cleanup(relay.Stop)
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	if err := relay.Configure(pushrelay.Config{
		Enabled:    true,
		RelayURL:   relayURL,
		HubID:      "hub-1",
		PrivateKey: base64.RawURLEncoding.EncodeToString(priv),
	}); err != nil {
		t.Fatalf("configure relay: %v", err)
	}
	return &pushHandler{relay: relay, log: slog.New(slog.DiscardHandler)}
}

func TestUnregisterPushTokenCallsRelayUnregister(t *testing.T) {
	var gotPath string
	var gotBody map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	h := newPushTestHandler(t, server.URL)
	app := fiber.New()
	app.Post("/push/unregister", h.unregisterPushToken)

	resp := doRequest(t, app, http.MethodPost, "/push/unregister", map[string]string{
		"token":    "device-token",
		"platform": "ios",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d; want 200", resp.StatusCode)
	}
	if gotPath != "/v1/unregister" {
		t.Errorf("relay path = %q; want /v1/unregister", gotPath)
	}
	if gotBody["token"] != "device-token" || gotBody["platform"] != "ios" {
		t.Errorf("relay body = %+v; want token+platform", gotBody)
	}
}

func TestUnregisterPushTokenRequiresTokenAndPlatform(t *testing.T) {
	h := &pushHandler{log: slog.New(slog.DiscardHandler)}
	app := fiber.New()
	app.Post("/push/unregister", h.unregisterPushToken)

	resp := doRequest(t, app, http.MethodPost, "/push/unregister", map[string]string{"token": "device-token"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing platform status = %d; want 400", resp.StatusCode)
	}
	resp = doRequest(t, app, http.MethodPost, "/push/unregister", map[string]string{"platform": "ios"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing token status = %d; want 400", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestRunPushActionFallsBackToPluginToken(t *testing.T) {
	h := &pushHandler{
		log: slog.New(slog.DiscardHandler),
		pluginAction: func(token string) error {
			if token == "act_plugin" {
				return nil
			}
			return errors.New("unknown or already used action")
		},
	}
	app := fiber.New()
	app.Post("/push/action", h.runPushAction)

	resp := doRequest(t, app, http.MethodPost, "/push/action", map[string]string{"token": "act_plugin"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plugin token status = %d; want 200", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doRequest(t, app, http.MethodPost, "/push/action", map[string]string{"token": "act_unknown"})
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("unknown token status = %d; want 410", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doRequest(t, app, http.MethodPost, "/push/action", map[string]string{})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing token status = %d; want 400", resp.StatusCode)
	}
	resp.Body.Close()
}
