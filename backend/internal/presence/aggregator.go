// Package presence maintains the hub-wide "people at home" aggregate: a
// hub-owned virtual sensor whose people_home state counts every person
// presence feeder device. Automations can trigger on it like
// any other device_state ("when people_home becomes 0") without the
// engine knowing anything about presence.
package presence

import (
	"log/slog"
	"slices"
	"time"

	"github.com/doimus/backend/internal/coerce"
	"github.com/doimus/backend/internal/registry"
)

// DeviceID is the stable id of the virtual aggregate device.
const DeviceID = "people-at-home"

// StateKey is the state key carrying the current number of people home.
const StateKey = "people_home"

// FeederCapability marks a device as a person-presence source for the
// people-at-home count. Presence plugins declare it alongside "occupancy" so
// the aggregate can tell a person tracker apart from a generic PIR occupancy
// sensor, whose transient detections would inflate the count.
const FeederCapability = "presence_feeder"

// IsPresenceFeeder reports whether a device feeds the people-at-home count.
// It must publish occupancy and either declare the presence_feeder capability
// or match a pre-marker feeder (an rssi-bearing BLE tracker, or a device
// tagged with person_id, which every pre-marker feeder publishes). Generic
// PIR occupancy sensors carry none of those markers and are not counted.
func IsPresenceFeeder(d *registry.Device) bool {
	if d == nil || !slices.Contains(d.Capabilities, "occupancy") {
		return false
	}
	if slices.Contains(d.Capabilities, FeederCapability) {
		return true
	}
	if slices.Contains(d.Capabilities, "rssi") {
		return true
	}
	pid, ok := d.Metadata["person_id"].(string)
	return ok && pid != ""
}

// Aggregator counts occupied devices and mirrors the count onto the
// virtual device. It is safe for concurrent use.
type Aggregator struct {
	reg     *registry.Registry
	log     *slog.Logger
	broadcast func(event string, data any)

	// last is the count most recently written to the virtual device, so
	// Recompute only writes (and fires OnStateChange) on real changes.
	last int
}

// New returns an Aggregator bound to a registry. broadcast is the hub's
// WebSocket fan-out: registry writes alone reach no connected app, and the
// plugin manager broadcasts its own device updates for the same reason.
// It may be nil in tests.
func New(reg *registry.Registry, log *slog.Logger, broadcast func(event string, data any)) *Aggregator {
	return &Aggregator{reg: reg, log: log, broadcast: broadcast, last: -1}
}

// Start creates the virtual device, computes an initial count, and keeps
// the count current: on every device state change, on device removal, and
// on a slow ticker that covers the paths that do not fire hooks (device
// registration and deletion do not always flow through OnStateChange).
func (a *Aggregator) Start() {
	a.ensureDevice()
	a.Recompute()

	previousOnStateChange := a.reg.OnStateChangeHook()
	a.reg.SetOnStateChange(func(deviceID string, state map[string]any) {
		if previousOnStateChange != nil {
			previousOnStateChange(deviceID, state)
		}
		// Our own writes can only echo the count we just set.
		if deviceID != DeviceID {
			a.Recompute()
		}
	})

	previousOnDeviceRemoved := a.reg.OnDeviceRemovedHook()
	a.reg.SetOnDeviceRemoved(func(deviceID string) {
		if previousOnDeviceRemoved != nil {
			previousOnDeviceRemoved(deviceID)
		}
		a.Recompute()
	})

	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			a.Recompute()
		}
	}()
}

// Recompute counts occupied presence feeders and writes the count to the
// virtual device — but only when it changed, so rules keyed on change:"any" do
// not refire on every state update in the house.
//
// Only presence feeders count (see IsPresenceFeeder): a generic PIR occupancy
// sensor reporting motion as occupancy must not inflate the household count.
//
// Feeders can identify the persons they report with a stable person_id
// metadata key (the slug of the person's name, shared by the BLE and LAN
// presence plugins). Devices carrying one count as that person — once,
// no matter how many feeders publish them — and are home when any of the
// feeder devices says so. Devices without one keep the per-device count.
//
// The occupancy value itself is read in any of the shapes the ecosystem
// uses: the BLE presence plugin sends numeric 1/0, a bool is equally
// plausible, and an absent key is not occupied.
func (a *Aggregator) Recompute() {
	count := 0
	personsHome := map[string]bool{}
	for _, d := range a.reg.GetAll() {
		if d.ID == DeviceID || !IsPresenceFeeder(d) {
			continue
		}
		occupied, ok := coerce.Bool(d.State["occupancy"])
		isOccupied := ok && occupied
		if pid, hasPID := d.Metadata["person_id"].(string); hasPID && pid != "" {
			if isOccupied {
				personsHome[pid] = true
			} else if _, seen := personsHome[pid]; !seen {
				personsHome[pid] = false
			}
			continue
		}
		if isOccupied {
			count++
		}
	}
	for _, occupied := range personsHome {
		if occupied {
			count++
		}
	}
	if count == a.last {
		return
	}
	a.last = count
	updated, err := a.reg.UpdateState(DeviceID, map[string]any{StateKey: count})
	if err != nil {
		a.log.Warn("update people-at-home count", "error", err)
		return
	}
	if a.broadcast != nil {
		a.broadcast("device_updated", updated.SyncJSON())
	}
}

// ensureDevice creates the virtual aggregate sensor if it does not exist
// yet. It is hub-owned (no PluginID), so the plugin manager neither
// garbage-collects it as an orphan nor tries to forward writes to a
// sandbox. hidden=true keeps it off the dashboard grid — the mobile app
// surfaces the count through its own pinned card instead.
func (a *Aggregator) ensureDevice() {
	existing, err := a.reg.GetByID(DeviceID)
	if err == nil {
		// Restore the last-written count so a restart does not replay
		// the current count as a fresh change.
		if n, ok := coerce.Float(existing.State[StateKey]); ok {
			a.last = int(n)
		}
		if existing.Metadata["hidden"] != true {
			if existing.Metadata == nil {
				existing.Metadata = map[string]any{}
			}
			existing.Metadata["hidden"] = true
			if err := a.reg.Save(existing); err != nil {
				a.log.Warn("hide people-at-home device", "error", err)
			}
		}
		return
	}

	device := &registry.Device{
		ID:           DeviceID,
		Name:         "People at home",
		Type:         registry.TypeSensor,
		Capabilities: []string{StateKey},
		State:        map[string]any{StateKey: 0},
		Metadata: map[string]any{
			"hidden": true,
			"activity": map[string]any{
				StateKey: map[string]any{"label": "People home", "threshold": 1},
			},
		},
	}
	if err := a.reg.Save(device); err != nil {
		a.log.Warn("create people-at-home device", "error", err)
	}
}
