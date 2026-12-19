package api

import (
	"log/slog"
	"time"

	"github.com/doimus/backend/internal/entitlement"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// entitlementHandler exposes and records the hub's paid-plan state.
//
// The record is pushed by a paired client after a store purchase or restore.
// The hub does no server-side receipt validation in v1 — the store is the
// wallet and the hub is where the unlock lands — so the endpoint is JWT-gated
// like every other authenticated route, and the record is a cached,
// grace-windowed unlock rather than a claim about the store account.
type entitlementHandler struct {
	ent       *entitlement.Store
	reconcile func()
	devices   func() []*registry.Device
	log       *slog.Logger
}

func (h *entitlementHandler) status(now time.Time) entitlement.Status {
	var devices []*registry.Device
	if h.devices != nil {
		devices = h.devices()
	}
	return h.ent.StatusFor(devices, now)
}

// getEntitlement reports the unlock state and the free allowance.
// GET /api/v1/entitlement
func (h *entitlementHandler) getEntitlement(c *fiber.Ctx) error {
	return ok(c, h.status(time.Now()))
}

// setEntitlement records the store-derived plan a paired client pushed.
//
// PUT /api/v1/entitlement
// body: {"source":"apple|google","product_id":"…","status":"active|expired|canceled","lifetime":false,"expires_at":"RFC3339"}
func (h *entitlementHandler) setEntitlement(c *fiber.Ctx) error {
	var body struct {
		Source    string     `json:"source"`
		ProductID string     `json:"product_id"`
		Status    string     `json:"status"`
		Lifetime  bool       `json:"lifetime"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	if err := c.BodyParser(&body); err != nil {
		return badRequest(c, "invalid request body")
	}
	switch body.Status {
	case "":
		return badRequest(c, "status is required")
	case "active", "expired", "canceled":
	default:
		return badRequest(c, "status must be active, expired or canceled")
	}
	switch body.Source {
	case "", "apple", "google":
	default:
		return badRequest(c, "source must be apple or google")
	}

	rec := entitlement.Record{
		Source:    body.Source,
		ProductID: body.ProductID,
		Status:    body.Status,
		Lifetime:  body.Lifetime,
	}
	if body.ExpiresAt != nil {
		rec.ExpiresAt = body.ExpiresAt.UTC()
	}

	// The unlock is per hub, but each store is a separate wallet: an Android
	// client with nothing to restore must not cancel a plan paid in the App
	// Store. A downgrade is only taken from the store that granted the plan
	// (or when the current record is not actually unlocking the hub).
	now := time.Now()
	existing := h.ent.Record()
	if !rec.Unlimited(now) && existing.Unlimited(now) &&
		existing.Source != "" && existing.Source != rec.Source {
		return ok(c, h.status(now))
	}

	if err := h.ent.Set(rec); err != nil {
		return serverError(c, h.log, err)
	}

	// Apply the unlock (or the downgrade) to the device set immediately, so a
	// purchase clears the read-only flags before the response reaches the app.
	if h.reconcile != nil {
		h.reconcile()
	}
	return ok(c, h.status(time.Now()))
}
