package registry

import (
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/doimus/backend/internal/coerce"
)

// Registry is an in-memory cache backed by SQLite. It is safe for concurrent use.
type Registry struct {
	mu         sync.RWMutex
	devices    map[string]*Device
	store      *Store
	lastSample map[string]time.Time // deviceID -> last sample time (30s throttle)

	// hookMu guards the callback fields below. Subsystems chain onto each
	// other's hooks at startup while events may already be firing, so every
	// read and write goes through it (SetOnStateChange and friends, and the
	// snapshot in each call site).
	hookMu          sync.Mutex
	onStateChange   func(deviceID string, newState map[string]any)
	onDeviceRemoved func(deviceID string)
	onDeviceAdded   func(*Device)
}

// SetOnStateChange replaces the state-change callback. It is called after a
// state update succeeds, with the registry lock released. Must not block.
func (r *Registry) SetOnStateChange(fn func(deviceID string, newState map[string]any)) {
	r.hookMu.Lock()
	r.onStateChange = fn
	r.hookMu.Unlock()
}

// SetOnDeviceRemoved replaces the device-removed callback. It is called after a
// device is deleted from both the cache and the store, with the lock released.
func (r *Registry) SetOnDeviceRemoved(fn func(deviceID string)) {
	r.hookMu.Lock()
	r.onDeviceRemoved = fn
	r.hookMu.Unlock()
}

// SetOnDeviceAdded replaces the device-added callback. It is called after a new
// device is saved to both the cache and the store, with the lock released.
func (r *Registry) SetOnDeviceAdded(fn func(*Device)) {
	r.hookMu.Lock()
	r.onDeviceAdded = fn
	r.hookMu.Unlock()
}

// onStateChangeHook returns the current state-change callback, or nil.
func (r *Registry) OnStateChangeHook() func(deviceID string, newState map[string]any) {
	r.hookMu.Lock()
	defer r.hookMu.Unlock()
	return r.onStateChange
}

// onDeviceRemovedHook returns the current device-removed callback, or nil.
func (r *Registry) OnDeviceRemovedHook() func(deviceID string) {
	r.hookMu.Lock()
	defer r.hookMu.Unlock()
	return r.onDeviceRemoved
}

// onDeviceAddedHook returns the current device-added callback, or nil.
func (r *Registry) OnDeviceAddedHook() func(*Device) {
	r.hookMu.Lock()
	defer r.hookMu.Unlock()
	return r.onDeviceAdded
}

// NewRegistry loads all existing devices from the store into memory.
func NewRegistry(store *Store) (*Registry, error) {
	r := &Registry{
		devices:    make(map[string]*Device),
		store:      store,
		lastSample: make(map[string]time.Time),
	}
	devices, err := store.GetAllDevices()
	if err != nil {
		return nil, fmt.Errorf("load devices: %w", err)
	}
	for _, d := range devices {
		r.devices[d.ID] = d
	}
	return r, nil
}

// GetAll returns a copy of all devices.
func (r *Registry) GetAll() []*Device {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Device, 0, len(r.devices))
	for _, d := range r.devices {
		out = append(out, copyDevice(d))
	}
	return out
}

// GetAllSyncJSON returns all devices as sync-safe JSON maps under the read lock.
// Unlike GetAll, this avoids the intermediate deep copy by directly producing
// the sync format from the in-memory devices under the read lock.
func (r *Registry) GetAllSyncJSON() []map[string]any {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]map[string]any, 0, len(r.devices))
	for _, d := range r.devices {
		m := d.SyncJSON()
		result = append(result, m)
	}
	return result
}

// GetByID returns the device with the given id, or an error if not found.
func (r *Registry) GetByID(id string) (*Device, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.devices[id]
	if !ok {
		return nil, fmt.Errorf("device %q not found", id)
	}
	return copyDevice(d), nil
}

// Save upserts a device into both the cache and SQLite.
func (r *Registry) Save(d *Device) error {
	r.mu.Lock()
	now := time.Now()
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now
	}
	d.UpdatedAt = now
	if err := r.store.SaveDevice(d); err != nil {
		r.mu.Unlock()
		return err
	}
	_, existed := r.devices[d.ID]
	r.devices[d.ID] = copyDevice(d)
	r.recordSample(d.ID, d.State)
	r.mu.Unlock()

	// Notify outside the lock: the callback belongs to another subsystem and
	// must not run under the registry's mutex.
	if added := r.OnDeviceAddedHook(); added != nil && !existed {
		added(copyDevice(d))
	}
	return nil
}

// UpdateMetadata applies fn to a device's metadata under a single write lock,
// so a PATCH cannot lose another writer's changes between GetByID and Save.
func (r *Registry) UpdateMetadata(id string, fn func(map[string]any)) (*Device, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devices[id]
	if !ok {
		return nil, fmt.Errorf("device %q not found", id)
	}
	updated := copyDevice(d)
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}
	fn(updated.Metadata)
	updated.UpdatedAt = time.Now()
	if err := r.store.SaveDevice(updated); err != nil {
		return nil, err
	}
	r.devices[id] = copyDevice(updated)
	return copyDevice(updated), nil
}

// Delete removes a device from both cache and SQLite.
func (r *Registry) Delete(id string) error {
	r.mu.Lock()
	if _, ok := r.devices[id]; !ok {
		r.mu.Unlock()
		return fmt.Errorf("device %s not found", id)
	}
	if err := r.store.DeleteDevice(id); err != nil {
		r.mu.Unlock()
		return err
	}
	delete(r.devices, id)
	delete(r.lastSample, id)
	r.mu.Unlock()

	// Notify outside the lock: the callback belongs to another subsystem and
	// must not run under the registry's mutex.
	if removed := r.OnDeviceRemovedHook(); removed != nil {
		removed(id)
	}
	return nil
}

// UpdateState merges state keys into the device state and persists.
func (r *Registry) UpdateState(id string, newState map[string]any) (*Device, error) {
	return r.UpdateStateWithSource(id, newState, "")
}

// UpdateStateWithSource records the plugin that forced the change on the
// timeline entries it creates. An empty source is an ordinary state write.
func (r *Registry) UpdateStateWithSource(id string, newState map[string]any, sourcePluginID string) (*Device, error) {
	r.mu.Lock()
	d, ok := r.devices[id]
	if !ok {
		r.mu.Unlock()
		return nil, fmt.Errorf("device %q not found", id)
	}
	if d.State == nil {
		d.State = make(map[string]any)
	}

	// Extract _capture_id (motion event image key) from state — it's metadata,
	// not device state. Pass it to the timeline entry if one is created.
	var captureID string
	if v, ok := newState["_capture_id"]; ok {
		captureID, _ = v.(string)
		// Also strip from old state if it was somehow persisted
		delete(d.State, "_capture_id")
	}
	delete(newState, "_capture_id")

	// Extract _remove_state: a list of state keys to drop. A plugin uses it to
	// clear a value it can no longer read (e.g. a camera whose battery is not
	// exposed by any API) instead of leaving a stale number on the device.
	var removeKeys []string
	switch v := newState["_remove_state"].(type) {
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				removeKeys = append(removeKeys, s)
			}
		}
	case []string:
		removeKeys = append(removeKeys, v...)
	}
	delete(newState, "_remove_state")

	// Suppress timeline entries during initial registration sync (10s window).
	// Plugin registration sends default state values and then immediately
	// overwrites them with real values. Without this grace period, every
	// restart logs spurious "turned on" / state-change events.
	isInitialSync := time.Since(d.CreatedAt) < 10*time.Second

	// Snapshot the device's shape once, before newState is applied. newState is
	// a map: inspecting the mutable d.State inside the loop would make this
	// decision depend on iteration order when a write also touches on/power.
	var hasHeatingCap, hasOnCap, hasPowerCap bool
	for _, capability := range d.Capabilities {
		switch capability {
		case "heating_state":
			hasHeatingCap = true
		case "on":
			hasOnCap = true
		case "power":
			hasPowerCap = true
		}
	}
	_, hasOnState := d.State["on"]
	_, hasPowerState := d.State["power"]
	_, onInWrite := newState["on"]
	_, powerInWrite := newState["power"]
	// min_target_temp is a generic stepper bound, not a TRV marker. The
	// synthetic power event applies only to heat-only thermostats that expose
	// heating_state and have no on/power state or capability at all.
	syntheticPowerFromHeating := d.Type == TypeThermostat && hasHeatingCap &&
		!hasOnCap && !hasPowerCap && !hasOnState && !hasPowerState &&
		!onInWrite && !powerInWrite

	spec := ParseActivitySpec(d.Metadata)

	var timeline []DeviceTimelineEntry
	now := time.Now()
	for k, v := range newState {
		old := d.State[k]
		entry, ok := DeviceTimelineEntry{}, false

		// A foreign plugin commanding a heat-only TRV from off (0) to heating
		// (1) or back is an explicit power action. It is deliberately allowed
		// through the initial-sync window: it would otherwise be the plugin's
		// only timeline entry and would silently disappear from the feed.
		if sourcePluginID != "" && syntheticPowerFromHeating && k == "heating_state" {
			oldHeating, hasOldHeating := heatingStateValue(old)
			newHeating, hasNewHeating := heatingStateValue(v)
			if hasOldHeating && hasNewHeating &&
				((oldHeating == 0 && newHeating == 1) || (oldHeating == 1 && newHeating == 0)) {
				turnedOff := newHeating == 0
				entry = DeviceTimelineEntry{
					DeviceID:  id,
					StateKey:  "on",
					EventType: TimelineEventBoolChanged,
					OldValue:  strconv.FormatBool(turnedOff),
					NewValue:  strconv.FormatBool(!turnedOff),
					ChangedAt: now,
				}
				ok = true
			}
		}

		// Every generic rule remains suppressed during initial sync; only the
		// scoped synthetic branch above bypasses that grace period.
		if !ok && !isInitialSync {
			entry, ok = buildTimelineEntry(id, k, old, v, now)
			if !ok {
				// Plugin-declared activity keys not covered by the built-in
				// key-specific handling (e.g. pm25, occupancy, rssi).
				entry, ok = buildSpecTimelineEntry(id, k, old, v, now, spec)
			}
			// A plugin commanding another device is an explicit action, so
			// record it even for keys the generic rules ignore (brightness,
			// color_temp, ...). Ordinary poll writes stay unrecorded as before.
			if sourcePluginID != "" && !ok && old != nil && fmt.Sprint(old) != fmt.Sprint(v) {
				entry = DeviceTimelineEntry{
					DeviceID:  id,
					StateKey:  k,
					EventType: TimelineEventValueChanged,
					OldValue:  fmt.Sprint(old),
					NewValue:  fmt.Sprint(v),
					ChangedAt: now,
				}
				ok = true
			}
		}
		if ok {
			entry.SourcePluginID = sourcePluginID
			// If a motion timeline entry was created and we have a capture ID,
			// set the image_key directly — no need for SetTimelineImageKey later.
			if k == "motion" && captureID != "" {
				entry.ImageKey = captureID
			}
			timeline = append(timeline, entry)
		}
		d.State[k] = v
	}
	for _, k := range removeKeys {
		delete(d.State, k)
	}
	d.UpdatedAt = now
	if err := r.store.UpdateDeviceStateWithTimeline(id, d.State, timeline); err != nil {
		r.mu.Unlock()
		return nil, err
	}
	r.recordSample(id, d.State)

	// Fallback: if _capture_id was provided but no motion timeline entry was
	// created (true→true no-op when coalesce extends), link the image key
	// to the most recent motion entry that still lacks an image_key.
	if captureID != "" {
		needsFallback := true
		for _, e := range timeline {
			if e.StateKey == "motion" && e.ImageKey == captureID {
				needsFallback = false
				break
			}
		}
		if needsFallback {
			// Best-effort: may return sql.ErrNoRows if no entry without image_key.
			_ = r.store.SetTimelineImageKey(id, captureID)
		}
	}

	// Copy the device and the delta before releasing the lock
	// OnStateChange can be called safely outside it. This prevents
	// a deadlock when the callback (EvaluateDeviceChange) calls
	// back into the registry with GetByID (which needs a read lock).
	result := copyDevice(d)
	deltaCopy := make(map[string]any, len(newState))
	for k, v := range newState {
		deltaCopy[k] = v
	}
	r.mu.Unlock()

	if changed := r.OnStateChangeHook(); changed != nil {
		changed(id, deltaCopy)
	}

	return result, nil
}

// StoreFor checks that a device exists and returns nil; it is the single guard
// used by handlers (which hold their own *Store) before touching store data.
// Returns an error if the device is not found.
func (r *Registry) StoreFor(id string) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, ok := r.devices[id]; !ok {
		return fmt.Errorf("device %q not found", id)
	}
	return nil
}

// GetTimeline returns timeline entries for the past 24 hours for one device.
func (r *Registry) GetTimeline(id string) ([]DeviceTimelineEntry, error) {
	if err := r.StoreFor(id); err != nil {
		return nil, err
	}
	since := time.Now().Add(-24 * time.Hour)
	return r.store.GetDeviceTimelineEntries(id, since)
}

// GetPluginTimeline returns the changes a plugin forced on other devices in
// the past 24 hours, with the target device names attached.
func (r *Registry) GetPluginTimeline(pluginID string) ([]DeviceTimelineEntry, error) {
	since := time.Now().Add(-24 * time.Hour)
	return r.store.GetPluginTimelineEntries(pluginID, since)
}

// WipeDeviceActivity deletes all timeline entries for a specific device.
func (r *Registry) WipeDeviceActivity(id string) error {
	if err := r.StoreFor(id); err != nil {
		return err
	}
	return r.store.DeleteDeviceTimeline(id)
}

// WipeAllActivity deletes ALL timeline entries across all devices.
func (r *Registry) WipeAllActivity() error {
	return r.store.DeleteAllTimeline()
}

// GetMonthlyEnergy returns monthly accumulated kWh for one device (most recent first).
func (r *Registry) GetMonthlyEnergy(id string) ([]MonthlyEnergy, error) {
	if err := r.StoreFor(id); err != nil {
		return nil, err
	}
	return r.store.GetMonthlyEnergy(id, 12)
}

// GetDailyEnergy returns daily accumulated kWh for one device within a year/month.
func (r *Registry) GetDailyEnergy(id string, year, month int) ([]DailyEnergy, error) {
	if err := r.StoreFor(id); err != nil {
		return nil, err
	}
	return r.store.GetDailyEnergy(id, year, month)
}

// GetSamples returns consumption samples for the past 24 hours for one device.
func (r *Registry) GetSamples(id string) ([]ConsumptionSample, error) {
	if err := r.StoreFor(id); err != nil {
		return nil, err
	}
	since := time.Now().Add(-24 * time.Hour)
	return r.store.GetDeviceSamples(id, since, 5000)
}

// GetRollups returns hourly aggregates for a device metric since the given time.
func (r *Registry) GetRollups(id, metric string, since time.Time) ([]SampleRollup, error) {
	if err := r.StoreFor(id); err != nil {
		return nil, err
	}
	return r.store.GetDeviceRollups(id, metric, since)
}

// recordSample captures a point-in-time sample of consumption metrics (power, current,
// voltage, energy) from the device state. Throttled to at most one sample per 30s per device.
// Must be called with r.mu write lock held.
func (r *Registry) recordSample(deviceID string, state map[string]any) {
	if last, ok := r.lastSample[deviceID]; ok && time.Since(last) < 30*time.Second {
		return
	}

	sample := &DeviceSample{
		DeviceID:  deviceID,
		SampledAt: time.Now(),
	}

	if v, ok := coerce.Float(state["power"]); ok {
		sample.Power = &v
	}
	if v, ok := coerce.Float(state["current"]); ok {
		sample.Current = &v
	}
	if v, ok := coerce.Float(state["voltage"]); ok {
		sample.Voltage = &v
	}
	if v, ok := coerce.Float(state["energy"]); ok {
		sample.Energy = &v
	}
	if v, ok := coerce.Float(state["temperature"]); ok && v > 0 {
		sample.Temperature = &v
	}
	if v, ok := coerce.Float(state["humidity"]); ok && v > 0 {
		sample.Humidity = &v
	}

	usageCounters := ExtractUsageCounters(deviceID, state)
	hasSampleMetrics := sample.Power != nil || sample.Current != nil || sample.Voltage != nil ||
		sample.Energy != nil || sample.Temperature != nil || sample.Humidity != nil

	if !hasSampleMetrics && len(usageCounters) == 0 {
		return
	}

	r.lastSample[deviceID] = sample.SampledAt

	// Best-effort: don't fail the main operation on sample write error.
	if hasSampleMetrics {
		_ = r.store.RecordDeviceSample(sample)
	}

	// Track monthly accumulated energy if we have a reading.
	if sample.Energy != nil {
		_ = r.store.RecordEnergyDelta(deviceID, *sample.Energy, sample.SampledAt)
	}

	for _, counter := range usageCounters {
		_ = r.store.RecordUsageDelta(counter, sample.SampledAt)
	}
}

// copyDevice makes a deep copy of a Device, recursively copying maps and slices.
func copyDevice(src *Device) *Device {
	if src == nil {
		return nil
	}
	d := *src
	d.State = make(map[string]any, len(src.State))
	for k, v := range src.State {
		d.State[k] = copyValue(v)
	}
	if src.Capabilities != nil {
		d.Capabilities = make([]string, len(src.Capabilities))
		copy(d.Capabilities, src.Capabilities)
	}
	if src.Metadata != nil {
		d.Metadata = make(map[string]any, len(src.Metadata))
		for k, v := range src.Metadata {
			d.Metadata[k] = copyValue(v)
		}
	}
	if src.Extra != nil {
		d.Extra = make(map[string]any, len(src.Extra))
		for k, v := range src.Extra {
			d.Extra[k] = copyValue(v)
		}
	}
	return &d
}

// heatingStateValue reads the tri-state heating_state key: 0=off, 1=heating,
// 2=cooling. Plugins report it as a JSON number, a numeric string, or a bool;
// all three forms map to the same code. Unknown codes (including negatives and
// non-numeric junk) are rejected so they fall through to generic handling.
func heatingStateValue(v any) (int, bool) {
	var n float64
	switch x := v.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		f, err := strconv.ParseFloat(x, 64)
		if err != nil {
			if b, boolErr := strconv.ParseBool(x); boolErr == nil {
				if b {
					return 1, true
				}
				return 0, true
			}
			return 0, false
		}
		n = f
	default:
		f, ok := coerce.Float(v)
		if !ok {
			return 0, false
		}
		n = f
	}

	switch n {
	case 0:
		return 0, true
	case 1:
		return 1, true
	case 2:
		return 2, true
	default:
		return 0, false
	}
}

func buildTimelineEntry(deviceID, key string, oldVal, newVal any, changedAt time.Time) (DeviceTimelineEntry, bool) {
	oldBool, oldBoolOK := oldVal.(bool)
	newBool, newBoolOK := newVal.(bool)

	// online: never create timeline entries for connectivity state changes.
	// Devices go offline/online frequently; these entries are noise for users.
	if key == "online" {
		return DeviceTimelineEntry{}, false
	}

	// battery_low: track with a dedicated event type, but only when oldVal
	// is a real persisted boolean (not nil). On plugin restart the re-registration
	// preserves the old battery_low value via the OnDevice callback, but if
	// the old value is missing entirely (first-ever state set), skip it.
	if key == "battery_low" {
		if oldBoolOK && newBoolOK && oldBool != newBool && oldVal != nil {
			return DeviceTimelineEntry{
				DeviceID:  deviceID,
				StateKey:  key,
				EventType: TimelineEventBatteryLow,
				OldValue:  strconv.FormatBool(oldBool),
				NewValue:  strconv.FormatBool(newBool),
				ChangedAt: changedAt,
			}, true
		}
		return DeviceTimelineEntry{}, false
	}

	// Handle nil → bool transitions: when a key first appears in state with a boolean
	// value, treat the implicit old value as false. This captures first-ever motion
	// detection, doorbell press, contact open, etc.
	if oldVal == nil && !oldBoolOK && newBoolOK && newBool {
		return DeviceTimelineEntry{
			DeviceID:  deviceID,
			StateKey:  key,
			EventType: TimelineEventBoolChanged,
			OldValue:  strconv.FormatBool(false),
			NewValue:  strconv.FormatBool(true),
			ChangedAt: changedAt,
		}, true
	}

	if oldBoolOK && newBoolOK && oldBool != newBool {
		// motion: store only activation events (false→true / nil→true).
		// Motion-end (true→false) is transient noise and does not add user value.
		if key == "motion" && !newBool {
			return DeviceTimelineEntry{}, false
		}
		return DeviceTimelineEntry{
			DeviceID:  deviceID,
			StateKey:  key,
			EventType: TimelineEventBoolChanged,
			OldValue:  strconv.FormatBool(oldBool),
			NewValue:  strconv.FormatBool(newBool),
			ChangedAt: changedAt,
		}, true
	}

	oldNum, oldNumOK := coerce.Float(oldVal)
	newNum, newNumOK := coerce.Float(newVal)
	if !oldNumOK || !newNumOK {
		return DeviceTimelineEntry{}, false
	}

	// Skip 0→real transitions: when a plugin initialises a device it often sets
	// numeric keys to 0 before the real value arrives. This prevents spurious
	// entries on restart.
	if math.Abs(oldNum) < 0.01 {
		return DeviceTimelineEntry{}, false
	}

	delta := math.Abs(newNum - oldNum)

	switch key {
	case "temperature":
		if delta < 1.5 {
			return DeviceTimelineEntry{}, false
		}
		return DeviceTimelineEntry{
			DeviceID:  deviceID,
			StateKey:  key,
			EventType: TimelineEventMajorTempChange,
			OldValue:  strconv.FormatFloat(oldNum, 'f', -1, 64),
			NewValue:  strconv.FormatFloat(newNum, 'f', -1, 64),
			Delta:     &delta,
			ChangedAt: changedAt,
		}, true
	case "humidity":
		if delta < 3 {
			return DeviceTimelineEntry{}, false
		}
		return DeviceTimelineEntry{
			DeviceID:  deviceID,
			StateKey:  key,
			EventType: TimelineEventMajorHumidityChange,
			OldValue:  strconv.FormatFloat(oldNum, 'f', -1, 64),
			NewValue:  strconv.FormatFloat(newNum, 'f', -1, 64),
			Delta:     &delta,
			ChangedAt: changedAt,
		}, true
	case "target_temp":
		if delta < 0.5 {
			return DeviceTimelineEntry{}, false
		}
		return DeviceTimelineEntry{
			DeviceID:  deviceID,
			StateKey:  key,
			EventType: TimelineEventTargetTempChanged,
			OldValue:  strconv.FormatFloat(oldNum, 'f', -1, 64),
			NewValue:  strconv.FormatFloat(newNum, 'f', -1, 64),
			Delta:     &delta,
			ChangedAt: changedAt,
		}, true
	case "position":
		if delta < 1 {
			return DeviceTimelineEntry{}, false
		}
		return DeviceTimelineEntry{
			DeviceID:  deviceID,
			StateKey:  key,
			EventType: TimelineEventPositionChanged,
			OldValue:  strconv.FormatFloat(oldNum, 'f', -1, 64),
			NewValue:  strconv.FormatFloat(newNum, 'f', -1, 64),
			Delta:     &delta,
			ChangedAt: changedAt,
		}, true
	case "power":
		// Spikes: 50%+ increase AND >= 500W, or any jump >= 1000W.
		if delta < 500 || (oldNum > 0 && delta/oldNum < 0.5 && delta < 1000) {
			return DeviceTimelineEntry{}, false
		}
		return DeviceTimelineEntry{
			DeviceID:  deviceID,
			StateKey:  key,
			EventType: TimelineEventPowerSpike,
			OldValue:  strconv.FormatFloat(oldNum, 'f', -1, 64),
			NewValue:  strconv.FormatFloat(newNum, 'f', -1, 64),
			Delta:     &delta,
			ChangedAt: changedAt,
		}, true
	default:
		return DeviceTimelineEntry{}, false
	}
}

// buildSpecTimelineEntry creates timeline entries for state keys the plugin
// declared as activity-worthy via metadata["activity"] but that the built-in
// key handling (buildTimelineEntry) does not cover — typically continuous
// sensor values like air quality, occupancy, or RSSI. Numeric values are
// recorded when the absolute delta meets the declared threshold (0 = any
// change). Bool keys never reach this path: they are already handled by
// buildTimelineEntry's generic bool handling.
//
// Unlike the built-in numeric keys, the 0→real initialization suppression is
// NOT applied here: the plugin explicitly opted the key into the timeline and
// knows its semantics. Binary keys where 0 is a legitimate value (e.g.
// occupancy, presence) would otherwise never log their 0→1 transition.
func buildSpecTimelineEntry(deviceID, key string, oldVal, newVal any, changedAt time.Time, spec *ActivitySpec) (DeviceTimelineEntry, bool) {
	if !spec.Declares(key) {
		return DeviceTimelineEntry{}, false
	}
	oldNum, oldNumOK := coerce.Float(oldVal)
	newNum, newNumOK := coerce.Float(newVal)
	if !oldNumOK || !newNumOK {
		return DeviceTimelineEntry{}, false
	}
	delta := math.Abs(newNum - oldNum)
	if delta < spec.Threshold(key) {
		return DeviceTimelineEntry{}, false
	}
	return DeviceTimelineEntry{
		DeviceID:  deviceID,
		StateKey:  key,
		EventType: TimelineEventValueChanged,
		OldValue:  strconv.FormatFloat(oldNum, 'f', -1, 64),
		NewValue:  strconv.FormatFloat(newNum, 'f', -1, 64),
		Delta:     &delta,
		ChangedAt: changedAt,
	}, true
}
