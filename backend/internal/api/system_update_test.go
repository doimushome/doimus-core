package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/doimus/backend/config"
	"github.com/gofiber/fiber/v2"
)

func updateTestApp(t *testing.T, releaseTag string, consumeWait time.Duration) (*fiber.App, *systemUpdateHandler) {
	t.Helper()
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"` + releaseTag + `"}`))
	}))
	t.Cleanup(gh.Close)

	h := newSystemUpdateHandler(slog.New(slog.DiscardHandler), gh.Client())
	h.url = gh.URL
	if consumeWait > 0 {
		h.consumeWait = consumeWait
	}
	app := fiber.New(fiber.Config{ErrorHandler: func(c *fiber.Ctx, err error) error {
		code := fiber.StatusInternalServerError
		if e, ok := err.(*fiber.Error); ok {
			code = e.Code
		}
		msg := err.Error()
		return c.Status(code).JSON(apiResponse{Error: &msg})
	}})
	app.Get("/update/check", h.check)
	app.Post("/update/apply", h.apply)
	return app, h
}

func TestUpdateCheckReportsHostState(t *testing.T) {
	t.Setenv("DOIMUS_DATA", t.TempDir())
	app, _ := updateTestApp(t, "v9.9.9", 0)

	resp := doRequest(t, app, http.MethodGet, "/update/check", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	data, _ := decodeBody(t, resp)["data"].(map[string]any)
	if data["current"] != Version {
		t.Errorf("current = %v; want %s", data["current"], Version)
	}
	if data["latest"] != "9.9.9" || data["available"] != true {
		t.Errorf("latest/available = %v/%v; want 9.9.9/true", data["latest"], data["available"])
	}
	if _, ok := data["state"]; ok {
		t.Errorf("state should be absent without a host status file: %v", data["state"])
	}

	// The host updater's status file is read live, not from the cached check.
	hs := `{"state":"pulling","version":"9.9.9","message":"Pulling ghcr.io/doimushome/doimus-core:9.9.9"}`
	if err := os.WriteFile(config.UpdateStatusPath(), []byte(hs), 0o644); err != nil {
		t.Fatal(err)
	}
	resp = doRequest(t, app, http.MethodGet, "/update/check", nil)
	data, _ = decodeBody(t, resp)["data"].(map[string]any)
	if data["state"] != "pulling" {
		t.Errorf("state = %v; want pulling", data["state"])
	}
	if !strings.Contains(data["message"].(string), "Pulling") {
		t.Errorf("message = %v; want pull progress", data["message"])
	}

	// A "done" record for a version other than the running one is stale
	// (e.g. left from an earlier update) and must not be shown.
	staleDone := `{"state":"done","version":"8.8.8","message":"Updated to version 8.8.8"}`
	if err := os.WriteFile(config.UpdateStatusPath(), []byte(staleDone), 0o644); err != nil {
		t.Fatal(err)
	}
	resp = doRequest(t, app, http.MethodGet, "/update/check", nil)
	data, _ = decodeBody(t, resp)["data"].(map[string]any)
	if _, ok := data["state"]; ok {
		t.Errorf("stale done state should be suppressed, got %v", data["state"])
	}
}

func TestUpdateApplyWaitsForHostToConsumeFlag(t *testing.T) {
	t.Setenv("DOIMUS_DATA", t.TempDir())
	app, _ := updateTestApp(t, "v9.9.9", 2*time.Second)

	// Simulate the host watcher consuming the request flag.
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(config.UpdateRequestPath()); err == nil {
				body, _ := os.ReadFile(config.UpdateRequestPath())
				if strings.TrimSpace(string(body)) == "9.9.9" {
					_ = os.Remove(config.UpdateRequestPath())
				}
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	resp := doRequest(t, app, http.MethodPost, "/update/apply", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data, _ := body["data"].(map[string]any)
	if data["requested"] != true || data["version"] != "9.9.9" {
		t.Errorf("apply response = %v; want requested 9.9.9", data)
	}
	if _, err := os.Stat(config.UpdateRequestPath()); !os.IsNotExist(err) {
		t.Errorf("request flag should have been consumed, stat err = %v", err)
	}
}

func TestUpdateApplyWithoutHostWatcherReportsIt(t *testing.T) {
	t.Setenv("DOIMUS_DATA", t.TempDir())
	app, _ := updateTestApp(t, "v9.9.9", 80*time.Millisecond)

	resp := doRequest(t, app, http.MethodPost, "/update/apply", nil)
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("status: got %d want 501", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	msg, _ := body["error"].(string)
	if !strings.Contains(msg, "host updater") {
		t.Errorf("error = %q; want it to name the missing host updater", msg)
	}
	if _, err := os.Stat(config.UpdateRequestPath()); !os.IsNotExist(err) {
		t.Errorf("unconsumed request flag should be removed, stat err = %v", err)
	}
}

func TestUpdateApplyWithoutUpdateAvailable(t *testing.T) {
	t.Setenv("DOIMUS_DATA", t.TempDir())
	// Same version as the running binary: nothing to apply.
	app, _ := updateTestApp(t, "v"+Version, 0)

	resp := doRequest(t, app, http.MethodPost, "/update/apply", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status: got %d want 400", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	msg, _ := body["error"].(string)
	if msg != "no update available" {
		t.Errorf("error = %q; want no update available", msg)
	}
	if _, err := os.Stat(config.UpdateRequestPath()); !os.IsNotExist(err) {
		t.Errorf("no request flag should be written, stat err = %v", err)
	}
}

// The host status file is a plain JSON document written by the update script;
// a malformed file must not break the check response.
func TestUpdateCheckIgnoresMalformedHostStatus(t *testing.T) {
	t.Setenv("DOIMUS_DATA", t.TempDir())
	app, _ := updateTestApp(t, "v9.9.9", 0)
	if err := os.WriteFile(config.UpdateStatusPath(), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp := doRequest(t, app, http.MethodGet, "/update/check", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	data, _ := decodeBody(t, resp)["data"].(map[string]any)
	if _, ok := data["state"]; ok {
		t.Errorf("malformed host status should be ignored, got state %v", data["state"])
	}
	// A valid write parse check: the response stays decodable.
	if _, err := json.Marshal(data); err != nil {
		t.Fatalf("re-marshal: %v", err)
	}
}
