package api

import (
"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/doimus/backend/config"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// newRefreshTestApp wires the public pair + refresh endpoints against a real
// in-memory store.
func newRefreshTestApp(t *testing.T, pin string) (*fiber.App, *registry.Store) {
	t.Helper()
	hash, err := config.HashPIN(pin)
	if err != nil {
		t.Fatalf("HashPIN: %v", err)
	}
	store, err := registry.NewStore(":memory:", "test-secret")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	app := fiber.New()
	app.Post("/api/v1/system/pair",
		pairHandler(&pinHolder{pinHash: hash}, "test-secret", newPairState(""), store, slog.New(slog.DiscardHandler)))
	app.Post("/api/v1/auth/refresh",
		refreshHandler("test-secret", newAuthState(), store, slog.New(slog.DiscardHandler)))
	return app, store
}

func refreshData(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	data, ok := decodeBody(t, resp)["data"].(map[string]any)
	if !ok {
		t.Fatalf("response had no data object")
	}
	return data
}

// TestRefresh_SurvivesAccessTokenExpiry is the regression test for the forced
// re-pair: refresh must work with no access token at all, since the case it
// exists for is precisely an access token that no longer validates.
func TestRefresh_SurvivesAccessTokenExpiry(t *testing.T) {
	const pin = "424242"
	app, _ := newRefreshTestApp(t, pin)

	pairResp := doRequest(t, app, http.MethodPost, "/api/v1/system/pair", map[string]string{"pin": pin})
	if pairResp.StatusCode != http.StatusOK {
		t.Fatalf("pair status: got %d want 200", pairResp.StatusCode)
	}
	pairData := refreshData(t, pairResp)
	if _, ok := pairData["token"].(string); !ok {
		t.Fatal("pair response missing token")
	}
	refresh, _ := pairData["refresh_token"].(string)
	if refresh == "" {
		t.Fatal("pair response missing refresh_token")
	}

	// No Authorization header anywhere in this request.
	resp := doRequest(t, app, http.MethodPost, "/api/v1/auth/refresh",
		map[string]string{"refresh_token": refresh})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("refresh status: got %d want 200", resp.StatusCode)
	}
	data := refreshData(t, resp)
	newToken, _ := data["token"].(string)
	newRefresh, _ := data["refresh_token"].(string)
	if newToken == "" || newRefresh == "" {
		t.Fatal("refresh did not return a new token and refresh_token")
	}
	if newRefresh == refresh {
		t.Error("refresh token was not rotated")
	}

	// The presented token is single-use.
	reuse := doRequest(t, app, http.MethodPost, "/api/v1/auth/refresh",
		map[string]string{"refresh_token": refresh})
	if reuse.StatusCode != http.StatusUnauthorized {
		t.Errorf("reused refresh token: got %d want 401", reuse.StatusCode)
	}

	// Unknown tokens are rejected.
	bogus := doRequest(t, app, http.MethodPost, "/api/v1/auth/refresh",
		map[string]string{"refresh_token": "0000000000000000"})
	if bogus.StatusCode != http.StatusUnauthorized {
		t.Errorf("bogus refresh token: got %d want 401", bogus.StatusCode)
	}
}

// TestRefresh_RejectsExpiredToken ensures a stored-but-expired refresh token
// cannot mint access tokens.
func TestRefresh_RejectsExpiredToken(t *testing.T) {
	app, store := newRefreshTestApp(t, "111111")

	const expired = "expired-token-value"
	if err := store.SaveRefreshToken(hashRefreshToken(expired), time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("SaveRefreshToken: %v", err)
	}

	resp := doRequest(t, app, http.MethodPost, "/api/v1/auth/refresh",
		map[string]string{"refresh_token": expired})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expired refresh token: got %d want 401", resp.StatusCode)
	}
}

// TestRefresh_LegacyBearerStillWorks keeps pre-refresh-token clients functioning
// while their access token is still valid.
func TestRefresh_LegacyBearerStillWorks(t *testing.T) {
	app, _ := newRefreshTestApp(t, "111111")

	legacy, err := issueJWT("test-secret")
	if err != nil {
		t.Fatalf("issueJWT: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	req.Header.Set("Authorization", "Bearer "+legacy)
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("legacy refresh status: got %d want 200", resp.StatusCode)
	}
	if token, _ := refreshData(t, resp)["token"].(string); token == "" {
		t.Error("legacy refresh returned no token")
	}
}

// TestRefresh_DirectCallRequiresACredential ensures an unauthenticated caller
// with neither a refresh token nor a Bearer token is rejected.
func TestRefresh_DirectCallRequiresACredential(t *testing.T) {
	app, _ := newRefreshTestApp(t, "111111")

	resp := doRequest(t, app, http.MethodPost, "/api/v1/auth/refresh", map[string]string{})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("credential-less refresh: got %d want 401", resp.StatusCode)
	}
}
