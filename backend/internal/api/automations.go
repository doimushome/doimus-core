package api

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/doimus/backend/internal/automation"
	"github.com/doimus/backend/internal/capability"
	"github.com/doimus/backend/internal/coerce"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// executionLogResponse is the API representation of an execution log entry.
type executionLogResponse struct {
	ID          string    `json:"id"`
	RuleID      string    `json:"rule_id"`
	TriggeredAt time.Time `json:"triggered_at"`
	Outcome     string    `json:"outcome"`
	Detail      string    `json:"detail,omitempty"`
}

func rowToLogResponse(r registry.ExecutionLogRow) executionLogResponse {
	return executionLogResponse{
		ID:          r.ID,
		RuleID:      r.RuleID,
		TriggeredAt: r.TriggeredAt,
		Outcome:     r.Outcome,
		Detail:      r.Detail,
	}
}

// getAutomationLogs returns the last 50 execution logs for a rule.
// GET /api/v1/automations/:id/logs
func getAutomationLogs(store *registry.Store, c *fiber.Ctx) error {
	id := c.Params("id")
	rows, err := store.GetExecutionLogs(id, 50)
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, err.Error())
	}
	result := make([]executionLogResponse, 0, len(rows))
	for _, r := range rows {
		result = append(result, rowToLogResponse(r))
	}
	return ok(c, result)
}

var validWhenTypes = map[string]bool{
	"time":         true,
	"device_state": true,
	"sunrise":      true,
	"sunset":       true,
}

var validChangeTypes = map[string]bool{
	"any":     true,
	"becomes": true,
	"above":   true,
	"below":   true,
}

var validDays = map[string]bool{
	"mon": true, "tue": true, "wed": true, "thu": true,
	"fri": true, "sat": true, "sun": true,
}

func validateAutomationRule(rule *automation.AutomationRule) string {
	if rule.Name == "" {
		return "name is required"
	}
	if err := validateWhen(&rule.When); err != "" {
		return err
	}
	if rule.CooldownMinutes < 0 {
		return "cooldown_minutes must not be negative"
	}
	for i := range rule.Conditions {
		if err := validateCondition(&rule.Conditions[i]); err != "" {
			return "condition: " + err
		}
	}
	if len(rule.Then) == 0 {
		return "at least one action is required"
	}
	for _, action := range rule.Then {
		switch action.Type {
		case "", "set_device":
			if len(action.DeviceIDs) == 0 && action.DeviceType == "" {
				return "each set_device action must specify device_ids or device_type"
			}
			if len(action.State) == 0 {
				return "each set_device action must specify a state to set"
			}
		case "notify":
			if action.Notify != nil {
				for _, button := range action.Notify.Actions {
					if strings.TrimSpace(button.Title) == "" {
						return "each notify action button must have a title"
					}
					if len(button.DeviceIDs) == 0 {
						return "each notify action button must specify device_ids"
					}
					if len(button.State) == 0 {
						return "each notify action button must specify a state to set"
					}
				}
			}
		case "report_state":
			if action.Report == nil || action.Report.Key == "" {
				return "each report_state action must specify report.key"
			}
			if action.Report.Value == nil {
				return "each report_state action must specify report.value"
			}
		case "wait":
			if action.Wait == nil || action.Wait.Seconds <= 0 {
				return "wait actions require a positive wait.seconds"
			}
		default:
			return "invalid action type: " + action.Type
		}
	}
	return ""
}

// validateWhen validates a When condition (leaf or group).
func validateWhen(w *automation.When) string {
	if w.IsGroup() {
		if w.Operator != "and" && w.Operator != "or" {
			return "group operator must be 'and' or 'or'"
		}
		if len(w.Conditions) < 2 {
			return "group must have at least 2 conditions"
		}
		for i := range w.Conditions {
			if err := validateWhen(&w.Conditions[i]); err != "" {
				return err
			}
		}
		return ""
	}

	// Leaf condition.
	if !validWhenTypes[w.Type] {
		return "invalid when type: " + w.Type
	}
	switch w.Type {
	case "time":
		if w.Time == "" {
			return "time is required for time-based rules"
		}
		if _, err := time.Parse("15:04", w.Time); err != nil {
			return "invalid time format, use HH:MM"
		}
		if w.Timezone != "" {
			if _, err := time.LoadLocation(w.Timezone); err != nil {
				return "invalid timezone: " + w.Timezone
			}
		}
		for _, d := range w.Days {
			if !validDays[d] {
				return "invalid day: " + d
			}
		}
	case "device_state":
		if w.DeviceID == "" && len(w.MatchMeta) == 0 && w.DeviceType == "" {
			return "device_id (or device_type/match_meta) is required for device_state rules"
		}
		if w.Key == "" {
			return "key is required for device_state rules"
		}
		if !validChangeTypes[w.Change] {
			return "invalid change type: " + w.Change
		}
		if w.Change != "any" && w.Value == nil {
			return "value is required for change type: " + w.Change
		}
	case "sunrise", "sunset":
		// No required fields; offset_minutes is optional.
	}
	if w.ForMinutes < 0 {
		return "for_minutes must not be negative"
	}
	if w.ForMinutes > 0 && w.Type != "device_state" {
		return "for_minutes only applies to device_state triggers"
	}
	return ""
}

// validateCondition validates a rule condition. Conditions are predicates that
// must hold when the rule fires, so they accept device_state leaves and AND/OR
// groups of them — not time (time is a trigger).
func validateCondition(w *automation.When) string {
	if msg := validateWhen(w); msg != "" {
		return msg
	}
	hasTimeLeaf := false
	registry.WalkWhen(w, func(leaf *registry.When) bool {
		if leaf.Type == "time" {
			hasTimeLeaf = true
			return true
		}
		return false
	})
	if hasTimeLeaf {
		return "time is a trigger, not a condition"
	}
	return ""
}

// automationsHandler groups all automation-related route handlers.
type automationsHandler struct {
	engine *automation.Engine
	reg    *registry.Registry
	hub    *Hub
	log    *slog.Logger
}

// validateDeviceIDs checks that all device IDs referenced in the rule exist in the registry.
func (h *automationsHandler) validateDeviceIDs(rule *automation.AutomationRule) string {
	seen := make(map[string]struct{})
	var unknowns []string

	check := func(id string) {
		if id == "" {
			return
		}
		if _, already := seen[id]; already {
			return
		}
		seen[id] = struct{}{}
		if _, err := h.reg.GetByID(id); err != nil {
			unknowns = append(unknowns, id)
		}
	}

	// Collect device IDs from When and Conditions (including groups).
	registry.WalkWhen(&rule.When, func(leaf *registry.When) bool {
		if leaf.Type == "device_state" {
			check(leaf.DeviceID)
		}
		return false
	})
	for i := range rule.Conditions {
		registry.WalkWhen(&rule.Conditions[i], func(leaf *registry.When) bool {
			if leaf.Type == "device_state" {
				check(leaf.DeviceID)
			}
			return false
		})
	}

	for _, action := range rule.Then {
		for _, id := range action.DeviceIDs {
			check(id)
		}
		if action.Notify != nil {
			for _, button := range action.Notify.Actions {
				for _, id := range button.DeviceIDs {
					check(id)
				}
			}
		}
	}

	if len(unknowns) > 0 {
		return "unknown device IDs: " + strings.Join(unknowns, ", ")
	}
	return ""
}

// validateActionCapabilities checks that set_device actions only write keys
// the targeted devices declare, and that known capability values have the
// right type. Device-type/meta actions are checked against the devices that
// match right now; when none match the rule is allowed (it may target devices
// added later).
func (h *automationsHandler) validateActionCapabilities(rule *automation.AutomationRule) string {
	all := h.reg.GetAll()
	for _, action := range rule.Then {
		if action.Type == "notify" {
			if action.Notify == nil {
				continue
			}
			for _, button := range action.Notify.Actions {
				for key, value := range button.State {
					if err := capability.Validate(key, value); err != nil {
						return "action state: " + err.Error()
					}
					for _, id := range button.DeviceIDs {
						d, err := h.reg.GetByID(id)
						if err != nil || d == nil {
							continue
						}
						if !slices.Contains(d.Capabilities, key) {
							return fmt.Sprintf("device %q does not support capability %q", d.Name, key)
						}
					}
				}
			}
			continue
		}
		if action.Type != "" && action.Type != "set_device" {
			continue
		}
		var targets []*registry.Device
		if len(action.DeviceIDs) > 0 {
			for _, id := range action.DeviceIDs {
				if d, err := h.reg.GetByID(id); err == nil && d != nil {
					targets = append(targets, d)
				}
			}
		} else if action.DeviceType != "" {
			for _, d := range all {
				if string(d.Type) != action.DeviceType {
					continue
				}
				if !matchDeviceMeta(d.Metadata, action.MatchDeviceMeta) {
					continue
				}
				targets = append(targets, d)
			}
		}
		if len(targets) == 0 {
			continue
		}
		for key, value := range action.State {
			if err := capability.Validate(key, value); err != nil {
				return "action state: " + err.Error()
			}
			for _, d := range targets {
				if !slices.Contains(d.Capabilities, key) {
					return fmt.Sprintf("device %q does not support capability %q", d.Name, key)
				}
			}
		}
	}
	return ""
}

func matchDeviceMeta(meta, want map[string]any) bool {
	for k, v := range want {
		if !coerce.Equal(meta[k], v) {
			return false
		}
	}
	return true
}

// listAutomationTemplates returns the built-in automation templates.
// GET /api/v1/automations/templates
func listAutomationTemplates(c *fiber.Ctx) error {
	return ok(c, automation.BuiltInTemplates())
}

// listAutomations returns all rules with optional pagination.
// GET /api/v1/automations?limit=100&offset=0
func (h *automationsHandler) listAutomations(c *fiber.Ctx) error {
	rules := h.engine.GetAll()
	if rules == nil {
		rules = []*automation.AutomationRule{}
	}

	rules = paginate(c, rules)

	return ok(c, rules)
}

// createAutomation creates a new rule.
// POST /api/v1/automations
func (h *automationsHandler) createAutomation(c *fiber.Ctx) error {
	var rule automation.AutomationRule
	if err := c.BodyParser(&rule); err != nil {
		return badRequest(c, "invalid request body")
	}
	if msg := validateAutomationRule(&rule); msg != "" {
		return badRequest(c, msg)
	}
	if msg := h.validateDeviceIDs(&rule); msg != "" {
		return c.Status(fiber.StatusUnprocessableEntity).JSON(apiResponse{Error: &msg})
	}
	if msg := h.validateActionCapabilities(&rule); msg != "" {
		return c.Status(fiber.StatusUnprocessableEntity).JSON(apiResponse{Error: &msg})
	}
	if err := h.engine.Create(&rule); err != nil {
		return serverError(c, h.log, err)
	}
	h.hub.Broadcast("automation_created", &rule)
	return created(c, &rule)
}

// updateAutomation replaces an existing rule.
// PUT /api/v1/automations/:id
func (h *automationsHandler) updateAutomation(c *fiber.Ctx) error {
	// c.Params() points into the recycled request buffer, and the rule (including
	// this ID) is stored in the engine map after the handler returns.
	id := strings.Clone(c.Params("id"))
	var rule automation.AutomationRule
	if err := c.BodyParser(&rule); err != nil {
		return badRequest(c, "invalid request body")
	}
	rule.ID = id
	if msg := validateAutomationRule(&rule); msg != "" {
		return badRequest(c, msg)
	}
	if msg := h.validateDeviceIDs(&rule); msg != "" {
		return c.Status(fiber.StatusUnprocessableEntity).JSON(apiResponse{Error: &msg})
	}
	if msg := h.validateActionCapabilities(&rule); msg != "" {
		return c.Status(fiber.StatusUnprocessableEntity).JSON(apiResponse{Error: &msg})
	}

	existing, err := h.engine.GetByID(id)
	if err != nil {
		return notFound(c, "automation not found")
	}
	rule.CreatedAt = existing.CreatedAt

	if err := h.engine.Update(&rule); err != nil {
		return serverError(c, h.log, err)
	}
	h.hub.Broadcast("automation_updated", rule)
	return ok(c, rule)
}

// deleteAutomation removes a rule.
// DELETE /api/v1/automations/:id
func (h *automationsHandler) deleteAutomation(c *fiber.Ctx) error {
	id := c.Params("id")
	if err := h.engine.Delete(id); err != nil {
		return notFound(c, "automation not found")
	}
	h.hub.Broadcast("automation_deleted", fiber.Map{"id": id})
	return ok(c, fiber.Map{"deleted": true})
}

// toggleAutomation enables or disables a rule.
// PATCH /api/v1/automations/:id/toggle
func (h *automationsHandler) toggleAutomation(c *fiber.Ctx) error {
	id := c.Params("id")
	rule, err := h.engine.Toggle(id)
	if err != nil {
		return notFound(c, "automation not found")
	}
	h.hub.Broadcast("automation_updated", rule)
	return ok(c, rule)
}

// triggerAutomation manually fires an automation rule.
// POST /api/v1/automations/:id/trigger
// Query param: dry_run=true evaluates without executing actions.
func (h *automationsHandler) triggerAutomation(c *fiber.Ctx) error {
	id := c.Params("id")
	dryRun := c.QueryBool("dry_run", false)
	result, err := h.engine.ManualTrigger(id, dryRun)
	if err != nil {
		return fiber.NewError(fiber.StatusNotFound, err.Error())
	}
	return ok(c, result)
}
