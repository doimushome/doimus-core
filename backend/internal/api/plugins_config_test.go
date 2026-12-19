package api

import (
	"encoding/json"
	"testing"

	"github.com/doimus/backend/internal/registry"
)

func TestParseTestResult(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		wantOK    bool
		wantMsg   string
		hasResult bool
	}{
		{"explicit success", `{"ok":true,"message":"3 devices found"}`, true, "3 devices found", true},
		{"explicit failure", `{"ok":false,"message":"invalid credentials"}`, false, "invalid credentials", true},
		{"success without a message", `{"ok":true}`, true, "", true},
		{"bare string counts as a pass", `"connected"`, true, "connected", true},
		{"empty result counts as a pass", ``, true, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseTestResult(json.RawMessage(tc.raw))
			if got["ok"] != tc.wantOK {
				t.Fatalf("ok = %v, want %v", got["ok"], tc.wantOK)
			}
			if msg, _ := got["message"].(string); msg != tc.wantMsg {
				t.Fatalf("message = %q, want %q", msg, tc.wantMsg)
			}
		})
	}
}

// The app attaches these to form fields, so the shape is part of the contract.
func TestConfigValidationBodyShape(t *testing.T) {
	body := configValidationBody([]registry.FieldError{
		{Path: "options.local.subnet", Code: "pattern", Message: "does not match the expected format"},
	})

	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded struct {
		Data    any `json:"data"`
		Error   string
		Details []struct {
			Path    string `json:"path"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"details"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.Data != nil {
		t.Errorf("data should be null on a validation failure, got %v", decoded.Data)
	}
	if decoded.Error == "" {
		t.Error("error message must be present")
	}
	if len(decoded.Details) != 1 {
		t.Fatalf("expected one detail, got %d", len(decoded.Details))
	}
	if decoded.Details[0].Path != "options.local.subnet" || decoded.Details[0].Code != "pattern" {
		t.Errorf("unexpected detail: %+v", decoded.Details[0])
	}
}
