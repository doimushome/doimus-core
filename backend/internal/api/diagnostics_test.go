package api

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/doimus/backend/internal/diagnostics"
	"github.com/gofiber/fiber/v2"
)

func TestDiagnosticsHandlerEmptyReport(t *testing.T) {
	app := fiber.New()
	app.Get("/diagnostics", diagnosticsHandler(nil, nil, nil))

	req := httptest.NewRequest("GET", "/diagnostics", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !strings.Contains(string(raw), `"issues":[]`) {
		t.Fatalf("issues should serialise as an empty array, got %s", raw)
	}
	var body struct {
		Data diagnostics.Report `json:"data"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Data.Status != "healthy" || len(body.Data.Issues) != 0 {
		t.Fatalf("report = %+v", body.Data)
	}
}

func TestDiagnosticsHealthIssuesSummarySkipsPluginErrors(t *testing.T) {
	report := diagnostics.Report{Issues: []diagnostics.Issue{
		{Severity: diagnostics.SeverityWarning, Code: "missing_device"},
		{Severity: diagnostics.SeverityError, Code: "plugin_error"},
	}}
	got := diagnosticsHealthIssues(report)
	if len(got) != 1 || got[0] != "1 configuration issue" {
		t.Fatalf("summary = %v, want [1 configuration issue]", got)
	}

	many := diagnostics.Report{Issues: []diagnostics.Issue{
		{Code: "missing_device"}, {Code: "unknown_key"}, {Code: "orphaned_device"},
	}}
	got = diagnosticsHealthIssues(many)
	if len(got) != 1 || got[0] != "3 configuration issues" {
		t.Fatalf("summary = %v, want [3 configuration issues]", got)
	}
	if got := diagnosticsHealthIssues(diagnostics.Report{}); got != nil {
		t.Fatalf("healthy summary = %v, want nil", got)
	}
}

func TestBuildHealthSummaryIncludesExtraIssues(t *testing.T) {
	status, issues := buildHealthSummary(nil, 128, 12, "2 configuration issues")
	if status != "warning" {
		t.Fatalf("status = %q, want warning", status)
	}
	found := false
	for _, issue := range issues {
		if issue == "2 configuration issues" {
			found = true
		}
	}
	if !found {
		t.Fatalf("issues = %v, want the diagnostics summary", issues)
	}
}
