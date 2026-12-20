package api

import (
	"fmt"

	"github.com/doimus/backend/internal/diagnostics"
	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// GET /api/v1/system/diagnostics
func diagnosticsHandler(store *registry.Store, reg *registry.Registry, mgr *plugin.Manager) fiber.Handler {
	return func(c *fiber.Ctx) error {
		return ok(c, diagnostics.Run(store, reg, mgr))
	}
}

// diagnosticsHealthIssues turns a diagnostics report into the short summary
// lines the hub health card shows. Plugin errors are already reported by
// buildHealthSummary, so they are skipped here to avoid a duplicate line.
func diagnosticsHealthIssues(report diagnostics.Report) []string {
	count := 0
	for _, issue := range report.Issues {
		if issue.Code == "plugin_error" {
			continue
		}
		count++
	}
	switch count {
	case 0:
		return nil
	case 1:
		return []string{"1 configuration issue"}
	default:
		return []string{fmt.Sprintf("%d configuration issues", count)}
	}
}
