package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/doimus/backend/config"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// getSetupPin exercises GET /api/v1/setup/pin and returns the status plus either
// the PIN or the error message.
func getSetupPin(t *testing.T, store *registry.Store) (int, string) {
	t.Helper()

	app := fiber.New()
	app.Get("/api/v1/setup/pin", setupPinHandler(store, slog.New(slog.DiscardHandler)))

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/api/v1/setup/pin", nil))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	var body struct {
		Data  map[string]string `json:"data"`
		Error *string           `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body.Error != nil {
		return resp.StatusCode, *body.Error
	}
	return resp.StatusCode, body.Data["pin"]
}

// TestSetupPinClaimWindow covers the first-run PIN endpoint: before any pairing
// it hands the PIN to the app (so Wi-Fi setup can show it), and once a pairing
// has been recorded it stays closed for good.
func TestSetupPinClaimWindow(t *testing.T) {
	t.Run("hands out the pin before the first pairing", func(t *testing.T) {
		t.Setenv("DOIMUS_DATA", t.TempDir())
		store := newTestStoreWithConfig(t, map[string]string{})
		if err := config.WritePinFile("123456"); err != nil {
			t.Fatalf("write pin file: %v", err)
		}

		status, pin := getSetupPin(t, store)
		if status != http.StatusOK {
			t.Fatalf("status = %d; want 200", status)
		}
		if pin != "123456" {
			t.Fatalf("pin = %q; want %q", pin, "123456")
		}
	})

	t.Run("closed once a pairing has been recorded", func(t *testing.T) {
		t.Setenv("DOIMUS_DATA", t.TempDir())
		store := newTestStoreWithConfig(t, map[string]string{
			registry.HubConfigKeyPaired: "2026-10-26T00:00:00Z",
		})
		if err := config.WritePinFile("123456"); err != nil {
			t.Fatalf("write pin file: %v", err)
		}

		status, _ := getSetupPin(t, store)
		if status != http.StatusNotFound {
			t.Fatalf("status = %d; want 404", status)
		}
	})

	t.Run("no usable pin file reports 404", func(t *testing.T) {
		t.Setenv("DOIMUS_DATA", t.TempDir())
		store := newTestStoreWithConfig(t, map[string]string{})

		status, _ := getSetupPin(t, store)
		if status != http.StatusNotFound {
			t.Fatalf("status = %d; want 404", status)
		}
	})
}

// TestPairingClosesTheClaimWindow is the other half of the window: a successful
// pairing records it, so setupPinHandler stops handing the PIN out.
func TestPairingClosesTheClaimWindow(t *testing.T) {
	const pin = "424242"
	app, store := newRefreshTestApp(t, pin)

	resp := doRequest(t, app, http.MethodPost, "/api/v1/system/pair", map[string]string{"pin": pin})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pair status: got %d want 200", resp.StatusCode)
	}

	paired, err := store.GetEncryptedConfig(registry.HubConfigKeyPaired)
	if err != nil {
		t.Fatalf("GetEncryptedConfig: %v", err)
	}
	if paired == "" {
		t.Fatal("pairing did not record the paired state")
	}
}
