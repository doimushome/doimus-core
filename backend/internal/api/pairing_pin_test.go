package api

import (
	"encoding/json"
"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/doimus/backend/config"
	"github.com/gofiber/fiber/v2"
)

// getPin calls the pairing-pin endpoint and returns the status plus either the
// PIN or the error message.
func getPin(t *testing.T) (int, string) {
	t.Helper()

	app := fiber.New()
	app.Get("/api/v1/system/pin", getPairingPinHandler(slog.New(slog.DiscardHandler)))

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/api/v1/system/pin", nil))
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

// TestGetPairingPin covers the read-only pin endpoint: the plaintext comes back
// from pairing-pin.txt (with its trailing newline trimmed), and a hub that has
// no usable file reports 404 rather than an empty code.
func TestGetPairingPin(t *testing.T) {
	t.Run("returns the pin written to the data directory", func(t *testing.T) {
		t.Setenv("DOIMUS_DATA", t.TempDir())
		if err := config.WritePinFile("123456"); err != nil {
			t.Fatalf("write pin file: %v", err)
		}

		status, pin := getPin(t)
		if status != http.StatusOK {
			t.Fatalf("status = %d; want 200", status)
		}
		if pin != "123456" {
			t.Fatalf("pin = %q; want %q", pin, "123456")
		}
	})

	t.Run("missing file is not an empty code", func(t *testing.T) {
		t.Setenv("DOIMUS_DATA", t.TempDir())

		status, _ := getPin(t)
		if status != http.StatusNotFound {
			t.Fatalf("status = %d; want 404", status)
		}
	})

	t.Run("blank file is rejected", func(t *testing.T) {
		dataDir := t.TempDir()
		t.Setenv("DOIMUS_DATA", dataDir)

		if err := os.WriteFile(filepath.Join(dataDir, "pairing-pin.txt"), []byte("\n"), 0600); err != nil {
			t.Fatalf("write blank pin file: %v", err)
		}

		status, _ := getPin(t)
		if status != http.StatusNotFound {
			t.Fatalf("status = %d; want 404", status)
		}
	})
}
