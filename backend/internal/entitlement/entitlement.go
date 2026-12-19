// Package entitlement records the hub's paid-plan state and enforces the
// free-tier accessory allowance.
//
// The record is a cache of what a store purchase on a paired client last said.
// v1 deliberately does no server-side receipt validation: the store is the
// wallet, the hub is the local truth, and a grace window keeps a paid home
// working through an offline spell. The pricing page says the same thing in
// plain language.
package entitlement

import (
	"encoding/json"
	"sort"
	"sync"
	"time"

	"github.com/doimus/backend/internal/registry"
)

const (
	// FreeAccessoryLimit is how many real accessories a hub may register and
	// control without an active plan. Hub services (weather, presence) and
	// virtual/processor cards never count against it.
	FreeAccessoryLimit = 10

	// GracePeriod is how long an expired plan keeps unlocking the hub, so a
	// household offline at renewal is never locked out mid-week.
	GracePeriod = 7 * 24 * time.Hour

	// MetadataAccessoryLimit marks an accessory registered beyond the free
	// allowance. Over-limit accessories stay visible but read-only until the
	// hub is unlocked.
	MetadataAccessoryLimit = "accessory_limit"

	// configKey is the encrypted-config key the record lives under, next to
	// the push relay credential.
	configKey = "entitlement"
)

// Record is the last paid state a paired client pushed from a store purchase
// or restore.
type Record struct {
	Source    string    `json:"source,omitempty"`     // apple | google
	ProductID string    `json:"product_id,omitempty"` // store product identifier
	Status    string    `json:"status,omitempty"`     // active | expired | canceled
	Lifetime  bool      `json:"lifetime,omitempty"`   // founding promo, no expiry
	ExpiresAt time.Time `json:"expires_at,omitempty"` // paid-through instant
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// Unlimited reports whether the record unlocks the hub at the given instant.
//
// A subscription keeps working until its paid-through date, then through the
// grace window — so a canceled plan behaves like an expiring one and a
// household offline at renewal is not cut off. A lifetime promo never expires;
// without any record there is nothing to honor.
func (r Record) Unlimited(now time.Time) bool {
	if r.Lifetime {
		return r.Status == "active"
	}
	if r.ExpiresAt.IsZero() {
		return r.Status == "active"
	}
	return now.Before(r.ExpiresAt.Add(GracePeriod))
}

// Status is the API-facing snapshot of the unlock state.
type Status struct {
	Unlimited bool   `json:"unlimited"`
	FreeLimit int    `json:"free_limit"`
	Used      int    `json:"used"`
	OverLimit int    `json:"over_limit"`
	Record    Record `json:"record"`
}

// Store keeps the entitlement record in the hub's encrypted config and
// reconciles the accessory flags. Safe for concurrent use.
type Store struct {
	store *registry.Store

	mu  sync.RWMutex
	rec Record
}

// New loads the persisted record. A missing or malformed value simply means
// the hub is on the free allowance.
func New(store *registry.Store) *Store {
	s := &Store{store: store}
	if store == nil {
		return s
	}
	raw, err := store.GetEncryptedConfig(configKey)
	if err != nil || raw == "" {
		return s
	}
	var rec Record
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return s
	}
	s.rec = rec
	return s
}

// Record returns the current record.
func (s *Store) Record() Record {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rec
}

// Unlimited reports whether the hub is unlocked at the given instant.
func (s *Store) Unlimited(now time.Time) bool {
	return s.Record().Unlimited(now)
}

// Set persists a new record and caches it.
func (s *Store) Set(rec Record) error {
	rec.UpdatedAt = time.Now().UTC()
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if s.store != nil {
		if err := s.store.SetEncryptedConfig(configKey, string(raw)); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.rec = rec
	s.mu.Unlock()
	return nil
}

// Status reports the unlock state for the API.
func (s *Store) Status(now time.Time) Status {
	return s.StatusFor(nil, now)
}

// StatusFor reports the unlock state together with the live accessory usage
// and how many real accessories are currently flagged over the free limit.
func (s *Store) StatusFor(devices []*registry.Device, now time.Time) Status {
	used, over := Usage(devices)
	return Status{
		Unlimited: s.Unlimited(now),
		FreeLimit: FreeAccessoryLimit,
		Used:      used,
		OverLimit: over,
		Record:    s.Record(),
	}
}

// Usage counts real accessories and how many of them are over the free limit.
func Usage(devices []*registry.Device) (used, over int) {
	for _, d := range devices {
		if !IsRealAccessory(d) {
			continue
		}
		used++
		if OverLimit(d) {
			over++
		}
	}
	return used, over
}

// IsRealAccessory reports whether a device counts toward the allowance: it is
// plugin-owned and neither virtual nor an intelligence processor card.
//
// Weather, people-at-home and the hidden forecast sensors are hub-owned (blank
// plugin id) and never count; the local processors publish virtual cards
// (metadata.virtual) or declare metadata.kind = "intelligence". The user's own
// hidden accessories still count — hiding is a display choice, not an exit.
func IsRealAccessory(d *registry.Device) bool {
	if d == nil || d.PluginID == "" {
		return false
	}
	if truthy(d.Metadata["virtual"]) {
		return false
	}
	if kind, ok := d.Metadata["kind"].(string); ok && kind == "intelligence" {
		return false
	}
	return true
}

// OverLimit reports whether the hub marked this accessory read-only because it
// was registered beyond the free allowance.
func OverLimit(d *registry.Device) bool {
	return d != nil && truthy(d.Metadata[MetadataAccessoryLimit])
}

func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x == "true" || x == "1"
	case float64:
		return x == 1
	case int:
		return x == 1
	}
	return false
}

// Reconcile stamps or clears the over-limit flag on every real accessory so the
// allowed set is the earliest-registered FreeAccessoryLimit.
//
// It returns only the devices whose flag changed, so the caller can persist and
// broadcast exactly those. The order is deterministic (CreatedAt, then ID), so
// the same ten accessories stay allowed across restarts and concurrent
// registrations. A device that gains its flag becomes read-only; devices that
// lose it become controllable again — which is what a purchase or a lifetime
// promo does for a household that already exceeded the allowance.
func (s *Store) Reconcile(devices []*registry.Device) []*registry.Device {
	unlimited := s.Unlimited(time.Now())

	real := make([]*registry.Device, 0, len(devices))
	for _, d := range devices {
		if IsRealAccessory(d) {
			real = append(real, d)
		}
	}
	sort.SliceStable(real, func(i, j int) bool {
		if real[i].CreatedAt.Equal(real[j].CreatedAt) {
			return real[i].ID < real[j].ID
		}
		return real[i].CreatedAt.Before(real[j].CreatedAt)
	})

	changed := make([]*registry.Device, 0)
	for i, d := range real {
		want := !unlimited && i >= FreeAccessoryLimit
		have := OverLimit(d)
		if want == have {
			continue
		}
		if want {
			if d.Metadata == nil {
				d.Metadata = make(map[string]any)
			}
			d.Metadata[MetadataAccessoryLimit] = true
		} else if d.Metadata != nil {
			delete(d.Metadata, MetadataAccessoryLimit)
		}
		changed = append(changed, d)
	}
	return changed
}
