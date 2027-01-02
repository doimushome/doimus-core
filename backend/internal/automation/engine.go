package automation

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/doimus/backend/internal/coerce"
	"github.com/doimus/backend/internal/crypto"
	"github.com/doimus/backend/internal/i18n"
	"github.com/doimus/backend/internal/registry"
	"github.com/robfig/cron/v3"
)

// EventBroadcaster is satisfied by the WebSocket hub.
type EventBroadcaster interface {
	Broadcast(event string, data any)
}

// CommandForwarder forwards a device state write into the owning plugin sandbox
// so the physical device is actually actuated, and notifies subscribed
// orchestrators that the hub originated the write. Implemented by *plugin.Manager.
type CommandForwarder interface {
	SetValueToDevice(deviceID, key string, value any)
	BroadcastHubDeviceState(deviceID string, state map[string]any)
}

// Engine evaluates automation rules and executes their actions.
type Engine struct {
	mu        sync.RWMutex
	rules     map[string]*AutomationRule
	store     *registry.Store
	registry  *registry.Registry
	hub       EventBroadcaster
	scheduler *cron.Cron
	log       *slog.Logger
	timezone  *time.Location
	// forwarder actuates the owning plugin (guarded by mu; nil = cache only).
	forwarder CommandForwarder
	// cronEntries maps rule ID → cron entry ID so we can remove on update/delete.
	cronEntries map[string]cron.EntryID
	// cancelFuncs maps rule ID → context.CancelFunc for in-flight rule executions.
	// Used to interrupt execution when a rule is deleted or disabled.
	cancelFuncs sync.Map
	// notifier delivers automation "notify" actions. Wired at startup to the
	// push relay; nil means notify actions are logged and skipped.
	notifier func(Notification)
	// runNotifyAllowed gates the automatic "automation ran" notification
	// (nil = allowed). Explicit notify actions are not affected by it.
	runNotifyAllowed func() bool
	// language returns the hub's notification language code for automatic run
	// notifications. nil means English.
	language func() string
	// pendingActions maps a notification button's one-shot token to the write
	// it performs. Guarded by actionMu.
	actionMu       sync.Mutex
	pendingActions map[string]pushAction
	// sunLocation returns the hub's coordinates for sunrise/sunset triggers.
	// nil or ok=false means sun rules cannot be scheduled (logged and skipped).
	sunLocation func() (lat, lon float64, ok bool)
	// sunTimers holds the self-rescheduling timer per sun-triggered rule.
	sunMu     sync.Mutex
	sunTimers map[string]*time.Timer

	// rulePrevSatisfied remembers whether a device_state-triggered rule was
	// satisfied on its last evaluation, so it fires only on a false->true
	// transition (edge) instead of re-firing on every update while it holds.
	rulePrevSatisfied map[string]bool

	// runtimeMu guards pendingDur and lastFired, which are mutated from timer
	// callbacks as well as from device-event evaluation.
	runtimeMu sync.Mutex
	// pendingDur holds the in-flight for_minutes timer per rule ID.
	pendingDur map[string]*durationPending
	// lastFired records when a rule last executed, for cooldown_minutes.
	lastFired map[string]time.Time
	// afterFunc schedules a delayed callback; overridable in tests.
	afterFunc func(time.Duration, func()) timerHandle
}

// timerHandle is the subset of *time.Timer the engine needs.
type timerHandle interface {
	Stop() bool
}

// durationPending is a rule waiting out a device_state trigger's for_minutes.
type durationPending struct {
	deviceID string
	state    map[string]any
	timer    timerHandle
}

// triggerInfo carries the event that fired a rule, for notify interpolation.
type triggerInfo struct {
	DeviceName string
	Key        string
	Value      string
	At         time.Time
	// Source names the trigger kind when there is no device behind it, e.g.
	// "schedule", "sunrise" or "sunset".
	Source string
}

// NewEngine creates and starts the automation engine, loading rules from the store.
// tz is the hub's default timezone, used for time rules that carry no timezone of
// their own; a nil location keeps the process-local zone.
func NewEngine(store *registry.Store, reg *registry.Registry, hub EventBroadcaster, log *slog.Logger, tz *time.Location) (*Engine, error) {
	e := &Engine{
		rules:             make(map[string]*AutomationRule),
		store:             store,
		registry:          reg,
		hub:               hub,
		scheduler:         cron.New(),
		log:               log,
		timezone:          time.Local,
		cronEntries:       make(map[string]cron.EntryID),
		sunTimers:         make(map[string]*time.Timer),
		rulePrevSatisfied: make(map[string]bool),
		pendingDur:        make(map[string]*durationPending),
		lastFired:         make(map[string]time.Time),
		pendingActions:    make(map[string]pushAction),
		afterFunc: func(d time.Duration, f func()) timerHandle {
			return time.AfterFunc(d, f)
		},
	}
	if tz != nil {
		e.timezone = tz
	}

	rows, err := store.GetAllAutomationRows()
	if err != nil {
		return nil, fmt.Errorf("load automations: %w", err)
	}
	for _, row := range rows {
		rule, err := rowToRule(row)
		if err != nil {
			log.Warn("skip corrupt automation", "id", row.ID, "error", err)
			continue
		}
		e.rules[rule.ID] = rule
		if rule.Enabled && ruleHasSchedule(&rule.When) {
			var tw *When
			registry.WalkWhen(&rule.When, func(leaf *When) bool {
				if leaf.Type == "time" {
					tw = leaf
					return true
				}
				return false
			})
			if tw != nil && strings.TrimSpace(tw.Timezone) == "" && e.defaultTimezoneName() == "" {
				log.Warn("time automation has no timezone and no hub default is configured; it will fire in the hub's local zone",
					"id", rule.ID, "name", rule.Name, "hub_timezone", e.TimezoneName())
			}
			e.scheduleRule(rule)
		}
	}

	e.scheduler.Start()
	return e, nil
}

// Stop gracefully stops the automation engine and its cron scheduler.
func (e *Engine) Stop() {
	e.scheduler.Stop()
	e.sunMu.Lock()
	for id, t := range e.sunTimers {
		t.Stop()
		delete(e.sunTimers, id)
	}
	e.sunMu.Unlock()
	e.cancelPendingDur("")
}

// SetCommandForwarder wires the plugin command path so automation actions reach
// the physical device. Set once at startup, after the plugin manager exists.
// Left unset, actions only update the hub's cached state and never command a
// device.
func (e *Engine) SetCommandForwarder(f CommandForwarder) {
	e.mu.Lock()
	e.forwarder = f
	e.mu.Unlock()
}

// SetNotifier wires automation "notify" actions to the push relay. Set once at
// startup, after the push service exists. Left unset, notify actions are logged
// and skipped rather than failing the rule.
func (e *Engine) SetNotifier(f func(Notification)) {
	e.mu.Lock()
	e.notifier = f
	e.mu.Unlock()
}

// SetRunNotificationGate sets the hub-wide check for automatic run
// notifications. It is evaluated per run so a preference change takes effect
// immediately, without restarting the engine.
func (e *Engine) SetRunNotificationGate(f func() bool) {
	e.mu.Lock()
	e.runNotifyAllowed = f
	e.mu.Unlock()
}

// SetLanguageProvider wires the hub's notification language, evaluated per run
// so a phone language change takes effect without restarting the engine.
func (e *Engine) SetLanguageProvider(f func() string) {
	e.mu.Lock()
	e.language = f
	e.mu.Unlock()
}

// currentLanguage returns the provider's language code, or "en" when unset.
func (e *Engine) currentLanguage() string {
	e.mu.RLock()
	f := e.language
	e.mu.RUnlock()
	if f == nil {
		return "en"
	}
	return f()
}

// TimezoneName returns the IANA timezone name configured for the engine, falling
// back to the process-local zone when none is set.
func (e *Engine) TimezoneName() string {
	if name := e.defaultTimezoneName(); name != "" {
		return name
	}
	name, _ := time.Now().Zone()
	return name
}

// GetAll returns deep copies of all automation rules.
// Len returns the number of automation rules (no deep copy).
func (e *Engine) Len() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return len(e.rules)
}

func (e *Engine) GetAll() []*AutomationRule {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]*AutomationRule, 0, len(e.rules))
	for _, r := range e.rules {
		out = append(out, deepCopyRule(r))
	}
	return out
}

// GetByID returns a deep copy of one rule by ID.
func (e *Engine) GetByID(id string) (*AutomationRule, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	r, ok := e.rules[id]
	if !ok {
		return nil, fmt.Errorf("automation %q not found", id)
	}
	return deepCopyRule(r), nil
}

// Create saves a new rule and registers cron if needed.
func (e *Engine) Create(rule *AutomationRule) error {
	if rule.ID == "" {
		rule.ID = crypto.RandomID()
	}
	rule.CreatedAt = time.Now()

	row, err := ruleToRow(rule)
	if err != nil {
		return err
	}
	if err := e.store.SaveAutomationRow(row); err != nil {
		return err
	}

	e.mu.Lock()
	e.rules[rule.ID] = rule
	delete(e.rulePrevSatisfied, rule.ID)
	e.mu.Unlock()
	e.cancelPendingDur(rule.ID)

	if rule.Enabled && ruleHasSchedule(&rule.When) {
		e.scheduleRule(rule)
	}
	return nil
}

// Update replaces a rule. Cron is rescheduled as needed.
func (e *Engine) Update(rule *AutomationRule) error {
	row, err := ruleToRow(rule)
	if err != nil {
		return err
	}
	if err := e.store.SaveAutomationRow(row); err != nil {
		return err
	}

	e.mu.Lock()
	var oldEntryID cron.EntryID
	hasOld := false
	if entryID, ok := e.cronEntries[rule.ID]; ok {
		oldEntryID = entryID
		hasOld = true
		delete(e.cronEntries, rule.ID)
	}
	e.rules[rule.ID] = rule
	e.reseedEdgeState(rule)
	e.mu.Unlock()

	if hasOld {
		e.scheduler.Remove(oldEntryID)
	}
	// A rule may have had a sun trigger that is being changed or removed.
	e.cancelSun(rule.ID)
	e.cancelPendingDur(rule.ID)
	if rule.Enabled && ruleHasSchedule(&rule.When) {
		e.scheduleRule(rule)
	}
	return nil
}

// Delete removes a rule.
func (e *Engine) Delete(id string) error {
	e.mu.Lock()
	if _, ok := e.rules[id]; !ok {
		e.mu.Unlock()
		return fmt.Errorf("automation %s not found", id)
	}
	var cronEntryID cron.EntryID
	hasCron := false
	if entryID, ok := e.cronEntries[id]; ok {
		cronEntryID = entryID
		hasCron = true
		delete(e.cronEntries, id)
	}
	delete(e.rules, id)
	delete(e.rulePrevSatisfied, id)
	e.mu.Unlock()

	if hasCron {
		e.scheduler.Remove(cronEntryID)
	}
	// Cancel any in-flight execution and any pending sun timer.
	if cancelVal, ok := e.cancelFuncs.Load(id); ok {
		cancelVal.(context.CancelFunc)()
	}
	e.cancelSun(id)
	e.cancelPendingDur(id)
	e.runtimeMu.Lock()
	delete(e.lastFired, id)
	e.runtimeMu.Unlock()
	return e.store.DeleteAutomation(id)
}

// Toggle flips the enabled flag of a rule.
func (e *Engine) Toggle(id string) (*AutomationRule, error) {
	e.mu.Lock()
	rule, ok := e.rules[id]
	if !ok {
		e.mu.Unlock()
		return nil, fmt.Errorf("automation %q not found", id)
	}
	rule.Enabled = !rule.Enabled
	delete(e.rulePrevSatisfied, id)
	if err := e.store.SetAutomationEnabled(id, rule.Enabled); err != nil {
		e.mu.Unlock()
		return nil, err
	}

	var oldEntryID cron.EntryID
	hasOld := false
	if entryID, ok := e.cronEntries[id]; ok {
		oldEntryID = entryID
		hasOld = true
		delete(e.cronEntries, id)
	}

	// Snapshot the rule while still holding the lock.
	snapshot := deepCopyRule(rule)
	e.mu.Unlock()

	if hasOld {
		e.scheduler.Remove(oldEntryID)
	}
	if snapshot.Enabled && ruleHasSchedule(&snapshot.When) {
		e.scheduleRule(snapshot)
	} else {
		// Rule was disabled — cancel any in-flight execution and pending timers.
		if cancelVal, ok := e.cancelFuncs.Load(id); ok {
			cancelVal.(context.CancelFunc)()
		}
		e.cancelSun(id)
		e.cancelPendingDur(id)
	}
	return snapshot, nil
}

// ManualTriggerResult holds the outcome of a manual trigger request.
type ManualTriggerResult struct {
	RuleID   string `json:"rule_id"`
	DryRun   bool   `json:"dry_run"`
	Executed bool   `json:"executed"`
}

// ManualTrigger looks up a rule by ID and either evaluates it (dryRun=true)
// or evaluates and executes it (dryRun=false).
func (e *Engine) ManualTrigger(id string, dryRun bool) (*ManualTriggerResult, error) {
	e.mu.RLock()
	rule, ok := e.rules[id]
	e.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("automation %q not found", id)
	}

	if !rule.Enabled {
		return nil, fmt.Errorf("automation %q is disabled", id)
	}

	result := &ManualTriggerResult{
		RuleID:   id,
		DryRun:   dryRun,
		Executed: false,
	}

	if !dryRun {
		snapshot := deepCopyRule(rule)
		go e.executeRule(snapshot, nil)
		result.Executed = true
	}

	return result, nil
}

// PruneByDeviceID removes all in-memory rules that reference the given device ID.
func (e *Engine) PruneByDeviceID(deviceID string) {
	e.mu.Lock()
	var toPrune []string
	for id, rule := range e.rules {
		if registry.RuleReferencesDevice(rule, deviceID) {
			toPrune = append(toPrune, id)
		}
	}
	var cronEntriesToRemove []cron.EntryID
	for _, id := range toPrune {
		if entryID, ok := e.cronEntries[id]; ok {
			cronEntriesToRemove = append(cronEntriesToRemove, entryID)
			delete(e.cronEntries, id)
		}
		delete(e.rules, id)
		delete(e.rulePrevSatisfied, id)
	}
	e.mu.Unlock()

	for _, entryID := range cronEntriesToRemove {
		e.scheduler.Remove(entryID)
	}
	for _, id := range toPrune {
		e.cancelSun(id)
		e.cancelPendingDur(id)
	}
	e.runtimeMu.Lock()
	for _, id := range toPrune {
		delete(e.lastFired, id)
	}
	e.runtimeMu.Unlock()
}

// whenMatchesDevice checks if a When condition matches the given device for triggering.
// For leaf conditions, this is the direct/metadata match. For groups, any child must match.
func (e *Engine) whenMatchesDevice(w *When, deviceID string, changingDevice *registry.Device) bool {
	if w.IsGroup() {
		for i := range w.Conditions {
			if e.whenMatchesDevice(&w.Conditions[i], deviceID, changingDevice) {
				return true
			}
		}
		return false
	}

	// Leaf device_state condition.
	if w.Type != "device_state" {
		return false
	}

	// Direct device ID match.
	if w.DeviceID == deviceID {
		return true
	}

	// Metadata-based match (DOM-27): DeviceID is empty, but MatchMeta is set.
	if w.DeviceID == "" && len(w.MatchMeta) > 0 {
		if changingDevice == nil {
			return false
		}
		if w.DeviceType != "" && string(changingDevice.Type) != w.DeviceType {
			return false
		}
		return metadataMatches(changingDevice.Metadata, w.MatchMeta)
	}

	return false
}

// ruleHasAnyTrigger reports whether a rule's trigger contains an "any"-change
// device_state leaf. Such rules keep their original fire-on-every-update
// behaviour instead of the rule-level edge gating used for becomes/above/below.
func ruleHasAnyTrigger(w *When) bool {
	has := false
	registry.WalkWhen(w, func(leaf *When) bool {
		if leaf.Type == "device_state" && leaf.Change == "any" {
			has = true
			return true
		}
		return false
	})
	return has
}

// reseedEdgeState evaluates the rule's current trigger condition against live
// device state and seeds rulePrevSatisfied accordingly, so that an edit does not
// cause the next state change to re-fire a rule whose condition was already true.
// Must be called with e.mu held (write lock).
func (e *Engine) reseedEdgeState(rule *AutomationRule) {
	if e.rulePrevSatisfied == nil {
		e.rulePrevSatisfied = make(map[string]bool)
	}
	delete(e.rulePrevSatisfied, rule.ID)

	// Only device_state-triggered rules use edge-gating.
	if !ruleHasDeviceStateTrigger(&rule.When) {
		return
	}

	// Evaluate the condition against the current live state of the watched device.
	ctx := &evalContext{states: map[string]map[string]any{}}
	satisfied := e.evalCondition(&rule.When, ctx) && e.evalConditions(rule.Conditions, ctx)
	e.rulePrevSatisfied[rule.ID] = satisfied
}

// ruleHasDeviceStateTrigger reports whether the When tree contains any device_state leaf.
func ruleHasDeviceStateTrigger(w *When) bool {
	has := false
	registry.WalkWhen(w, func(leaf *When) bool {
		if leaf.Type == "device_state" {
			has = true
			return true
		}
		return false
	})
	return has
}

// EvaluateDeviceChange checks all device_state triggered rules when a device state changes.
func (e *Engine) EvaluateDeviceChange(deviceID string, newState map[string]any) {
	e.mu.RLock()
	var candidates []*AutomationRule

	// Look up the changing device for metadata/type matching (DOM-27).
	changingDevice, _ := e.registry.GetByID(deviceID)

	for _, r := range e.rules {
		if !r.Enabled {
			continue
		}
		hasDeviceState := false
		registry.WalkWhen(&r.When, func(leaf *When) bool {
			if leaf.Type == "device_state" {
				hasDeviceState = true
				return true
			}
			return false
		})
		if !hasDeviceState {
			continue
		}

		if e.whenMatchesDevice(&r.When, deviceID, changingDevice) {
			candidates = append(candidates, deepCopyRule(r))
		}
	}
	e.mu.RUnlock()

	for _, rule := range candidates {
		// Live path: no simulated clock (time leaves are not evaluable) and only
		// the freshly changed device state is available.
		ctx := &evalContext{
			deviceID: deviceID,
			states:   map[string]map[string]any{deviceID: newState},
		}
		satisfied := e.evalCondition(&rule.When, ctx) && e.evalConditions(rule.Conditions, ctx)
		wait := e.triggerWaitMinutes(&rule.When, ctx, deviceID, changingDevice)

		// Fire only on a false->true transition of the rule so a threshold
		// alert (e.g. EV charged to 80%) fires once instead of on every
		// update while the level still holds. "any"-triggered rules keep
		// firing on every update, matching their existing semantics.
		edgeGated := !ruleHasAnyTrigger(&rule.When)
		prev := false
		if edgeGated {
			e.mu.RLock()
			prev = e.rulePrevSatisfied[rule.ID]
			e.mu.RUnlock()
		}

		switch {
		case !satisfied:
			// The trigger let go: cancel any pending for_minutes timer.
			e.cancelPendingDur(rule.ID)
			e.logOutcome(rule.ID, "condition_skipped")
		case wait > 0:
			// The leaf must hold for `wait` minutes: arm once, re-check at fire.
			// Repeated updates while the same satisfaction spell holds must not
			// arm a second hold, or the rule would fire another push each time.
			if edgeGated && prev {
				e.logOutcome(rule.ID, "condition_skipped")
			} else {
				e.armPendingDur(rule.ID, deviceID, newState, wait)
			}
		default:
			e.cancelPendingDur(rule.ID)
			now := time.Now()
			if edgeGated && prev {
				e.logOutcome(rule.ID, "condition_skipped")
			} else if e.claimFire(rule, now) {
				go e.executeRule(deepCopyRule(rule), e.triggerInfoFor(rule, deviceID, newState, now))
			}
		}

		if edgeGated {
			e.mu.Lock()
			if e.rulePrevSatisfied == nil {
				e.rulePrevSatisfied = make(map[string]bool)
			}
			e.rulePrevSatisfied[rule.ID] = satisfied
			e.mu.Unlock()
		}
	}
}

// triggerWaitMinutes returns how long a satisfied trigger leaf for this device
// must hold before the rule fires. 0 means fire immediately (either no leaf
// declares for_minutes, or an immediately-firing leaf is satisfied).
func (e *Engine) triggerWaitMinutes(w *When, ctx *evalContext, deviceID string, changingDevice *registry.Device) int {
	immediate := false
	wait := 0
	registry.WalkWhen(w, func(leaf *When) bool {
		if leaf.Type != "device_state" || leaf.Key == "" {
			return false
		}
		if !e.whenMatchesDevice(leaf, deviceID, changingDevice) {
			return false
		}
		if !e.evalDeviceCondition(leaf, ctx) {
			return false
		}
		if leaf.ForMinutes <= 0 {
			immediate = true
			return false
		}
		if wait == 0 || leaf.ForMinutes < wait {
			wait = leaf.ForMinutes
		}
		return false
	})
	if immediate {
		return 0
	}
	return wait
}

// armPendingDur starts (or refreshes) the for_minutes timer for a rule. Already
// armed rules keep their original timer; the captured device state is refreshed
// so the fire-time re-check sees the latest value.
func (e *Engine) armPendingDur(ruleID, deviceID string, state map[string]any, minutes int) {
	e.runtimeMu.Lock()
	defer e.runtimeMu.Unlock()
	if p, ok := e.pendingDur[ruleID]; ok {
		if p.deviceID == deviceID {
			p.state = copyState(state)
		}
		return
	}
	p := &durationPending{deviceID: deviceID, state: copyState(state)}
	p.timer = e.afterFunc(time.Duration(minutes)*time.Minute, func() {
		e.firePendingDur(ruleID)
	})
	e.pendingDur[ruleID] = p
}

// cancelPendingDur stops the pending for_minutes timer for one rule, or every
// rule when ruleID is empty.
func (e *Engine) cancelPendingDur(ruleID string) {
	e.runtimeMu.Lock()
	defer e.runtimeMu.Unlock()
	if ruleID == "" {
		for id, p := range e.pendingDur {
			if p.timer != nil {
				p.timer.Stop()
			}
			delete(e.pendingDur, id)
		}
		return
	}
	if p, ok := e.pendingDur[ruleID]; ok {
		if p.timer != nil {
			p.timer.Stop()
		}
		delete(e.pendingDur, ruleID)
	}
}

// firePendingDur runs when a for_minutes timer elapses: it re-checks that the
// rule is still enabled and its trigger still satisfied before executing.
func (e *Engine) firePendingDur(ruleID string) {
	e.runtimeMu.Lock()
	p := e.pendingDur[ruleID]
	delete(e.pendingDur, ruleID)
	e.runtimeMu.Unlock()
	if p == nil {
		return
	}

	e.mu.RLock()
	current, ok := e.rules[ruleID]
	if !ok || !current.Enabled {
		e.mu.RUnlock()
		return
	}
	snap := deepCopyRule(current)
	e.mu.RUnlock()

	ctx := &evalContext{deviceID: p.deviceID, states: map[string]map[string]any{p.deviceID: p.state}}
	satisfied := e.evalCondition(&snap.When, ctx) && e.evalConditions(snap.Conditions, ctx)
	now := time.Now()
	if !satisfied {
		e.logOutcome(snap.ID, "condition_skipped")
		return
	}
	if e.claimFire(snap, now) {
		go e.executeRule(snap, e.triggerInfoFor(snap, p.deviceID, p.state, now))
	}
}

// logOutcome persists and broadcasts an execution log entry for a non-firing
// outcome (condition skipped or cooldown suppressed).
func (e *Engine) logOutcome(ruleID, outcome string) {
	e.saveAndBroadcastLog(registry.ExecutionLogRow{
		ID:          crypto.RandomID(),
		RuleID:      ruleID,
		TriggeredAt: time.Now(),
		Outcome:     outcome,
	})
}

// claimFire enforces a rule's cooldown_minutes: when it may fire it records the
// fire time and returns true; when suppressed it logs cooldown_skipped.
func (e *Engine) claimFire(rule *AutomationRule, now time.Time) bool {
	if e.cooldownBlocked(rule, now) {
		e.logOutcome(rule.ID, "cooldown_skipped")
		return false
	}
	e.markFired(rule.ID, now)
	return true
}

// cooldownBlocked reports whether a rule fired too recently to fire again.
func (e *Engine) cooldownBlocked(rule *AutomationRule, now time.Time) bool {
	if rule == nil || rule.CooldownMinutes <= 0 {
		return false
	}
	e.runtimeMu.Lock()
	last, ok := e.lastFired[rule.ID]
	e.runtimeMu.Unlock()
	return ok && now.Sub(last) < time.Duration(rule.CooldownMinutes)*time.Minute
}

// markFired records the moment a rule last executed, for cooldown accounting.
func (e *Engine) markFired(ruleID string, now time.Time) {
	e.runtimeMu.Lock()
	if e.lastFired == nil {
		e.lastFired = make(map[string]time.Time)
	}
	e.lastFired[ruleID] = now
	e.runtimeMu.Unlock()
}

// triggerInfoFor builds the trigger context used by notify interpolation from
// the device state that fired the rule.
func (e *Engine) triggerInfoFor(rule *AutomationRule, deviceID string, state map[string]any, now time.Time) *triggerInfo {
	trig := &triggerInfo{DeviceName: deviceID, At: now}
	if deviceID != "" {
		if d, err := e.registry.GetByID(deviceID); err == nil && d != nil && d.Name != "" {
			trig.DeviceName = d.Name
		}
	}
	ctx := &evalContext{deviceID: deviceID, states: map[string]map[string]any{deviceID: state}}
	registry.WalkWhen(&rule.When, func(leaf *When) bool {
		if leaf.Type != "device_state" || leaf.Key == "" {
			return false
		}
		if leaf.DeviceID != "" && leaf.DeviceID != deviceID {
			return false
		}
		if !e.evalDeviceCondition(leaf, ctx) {
			return false
		}
		trig.Key = leaf.Key
		trig.Value = formatStateValue(state[leaf.Key])
		return true
	})
	return trig
}

func copyState(state map[string]any) map[string]any {
	out := make(map[string]any, len(state))
	for k, v := range state {
		out[k] = v
	}
	return out
}

func formatStateValue(v any) string {
	if v == nil {
		return ""
	}
	if b, ok := v.(bool); ok {
		return strconv.FormatBool(b)
	}
	if f, ok := coerce.Float(v); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

// evalContext carries the inputs for evaluating a When tree on the live
// device-change path.
type evalContext struct {
	// deviceID is the device considered to be "changing" for metadata-only
	// conditions (device_state leaves with an empty DeviceID).
	deviceID string
	// states holds the freshly changed device state keyed by device ID.
	states map[string]map[string]any
}

// evalCondition reports whether a When node matches in the given context.
// Time leaves are not evaluable here, so they always report false.
func (e *Engine) evalCondition(w *When, ctx *evalContext) bool {
	if w.IsGroup() {
		return e.evalGroupCondition(w, ctx)
	}
	switch w.Type {
	case "device_state":
		return e.evalDeviceCondition(w, ctx)
	default:
		return false
	}
}

// evalConditions reports whether every condition holds (AND). An empty list is
// satisfied, so a rule with no conditions depends on its trigger alone.
func (e *Engine) evalConditions(conds []When, ctx *evalContext) bool {
	for i := range conds {
		if !e.evalCondition(&conds[i], ctx) {
			return false
		}
	}
	return true
}

// evalGroupCondition evaluates a group of conditions with AND/OR logic.
func (e *Engine) evalGroupCondition(w *When, ctx *evalContext) bool {
	isOr := w.Operator == "or"
	if len(w.Conditions) == 0 {
		return !isOr
	}
	matched := !isOr
	for i := range w.Conditions {
		child := e.evalCondition(&w.Conditions[i], ctx)
		if isOr && child {
			matched = true
		}
		if !isOr && !child {
			matched = false
		}
	}
	return matched
}

// evalDeviceCondition reports whether a device_state leaf matches the device's
// freshly changed state.
func (e *Engine) evalDeviceCondition(w *When, ctx *evalContext) bool {
	targetID := w.DeviceID
	if targetID == "" {
		targetID = ctx.deviceID
	}
	if targetID == "" {
		return false
	}
	// Prefer the state captured for this event; fall back to the device's current
	// state so a condition can reference a device (or key) other than the one that
	// triggered the rule.
	state := ctx.states[targetID]
	if state == nil {
		device, err := e.registry.GetByID(targetID)
		if err != nil || device == nil {
			return false
		}
		state = device.State
	}
	actualVal, ok := state[w.Key]
	if !ok {
		return false
	}

	switch w.Change {
	case "any":
		// any change matches as soon as the key is present
	case "becomes":
		if !coerce.Equal(actualVal, w.Value) {
			return false
		}
	case "above":
		af, aok := coerce.Float(actualVal)
		bf, bok := coerce.Float(w.Value)
		if !aok || !bok || af <= bf {
			return false
		}
	case "below":
		af, aok := coerce.Float(actualVal)
		bf, bok := coerce.Float(w.Value)
		if !aok || !bok || af >= bf {
			return false
		}
	default:
		return false
	}

	if len(w.MatchMeta) > 0 {
		device, err := e.registry.GetByID(targetID)
		if err != nil {
			e.log.Debug("match_meta lookup failed", "device_id", targetID, "error", err)
			return false
		}
		if !metadataMatches(device.Metadata, w.MatchMeta) {
			return false
		}
	}
	return true
}

// saveAndBroadcastLog persists an execution log entry and broadcasts it.
func (e *Engine) saveAndBroadcastLog(entry registry.ExecutionLogRow) {
	if err := e.store.SaveExecutionLog(entry); err != nil {
		e.log.Warn("failed to save execution log", "error", err)
	}
	e.hub.Broadcast("automation_log", map[string]any{
		"rule_id":      entry.RuleID,
		"triggered_at": entry.TriggeredAt,
		"outcome":      entry.Outcome,
		"detail":       entry.Detail,
	})
}

// executeRule executes all Then actions for a rule. trig carries the event that
// fired it for notify interpolation (nil for manual runs and scheduled rules
// with no device change).
func (e *Engine) executeRule(rule *AutomationRule, trig *triggerInfo) {
	// 5-minute overall timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	e.cancelFuncs.Store(rule.ID, cancel)
	defer func() {
		cancel()
		e.cancelFuncs.Delete(rule.ID)
	}()

	e.log.Info("automation triggered", "id", rule.ID, "name", rule.Name)
	e.hub.Broadcast("automation_triggered", map[string]any{
		"rule_id":   rule.ID,
		"rule_name": rule.Name,
	})

	lang := e.currentLanguage()
	msg := i18n.For(lang)

	longRunning := ruleHasAction(rule, "wait")
	if longRunning {
		e.notifyRuleRun(rule, joinNonEmpty(" · ", msg.Started, describeTrigger(lang, trig)))
	}

	for i, action := range rule.Then {
		if err := e.executeThenAction(ctx, rule, i, action, trig); err != nil {
			e.log.Info("automation action cancelled", "id", rule.ID, "action_index", i, "error", err)
			e.saveAndBroadcastLog(registry.ExecutionLogRow{
				ID:          crypto.RandomID(),
				RuleID:      rule.ID,
				TriggeredAt: time.Now(),
				Outcome:     "error",
				Detail:      err.Error(),
			})
			e.notifyRuleRun(rule, fmt.Sprintf(msg.Failed, err.Error()))
			return
		}
	}

	e.saveAndBroadcastLog(registry.ExecutionLogRow{
		ID:          crypto.RandomID(),
		RuleID:      rule.ID,
		TriggeredAt: time.Now(),
		Outcome:     "success",
	})
	if longRunning {
		e.notifyRuleRun(rule, joinNonEmpty(" · ", msg.Finished, e.describeActions(lang, rule)))
	} else {
		e.notifyRuleRun(rule, e.runNotificationBody(lang, rule, trig))
	}
}

// ruleHasAction reports whether the rule carries an action of any given type.
func ruleHasAction(rule *AutomationRule, types ...string) bool {
	for _, action := range rule.Then {
		if slices.Contains(types, action.Type) {
			return true
		}
	}
	return false
}

// notifyRuleRun sends the automatic run notification for a rule when enabled.
// A rule that already sends its own push (notify or report_state) speaks for
// itself and is skipped to avoid delivering two pushes.
func (e *Engine) notifyRuleRun(rule *AutomationRule, body string) {
	if !rule.NotifyOnRunEnabled() || ruleHasAction(rule, "notify", "report_state") {
		return
	}
	e.mu.RLock()
	notifier := e.notifier
	allowed := e.runNotifyAllowed
	e.mu.RUnlock()
	if notifier == nil {
		return
	}
	if allowed != nil && !allowed() {
		return
	}
	title := strings.TrimSpace(rule.Name)
	if title == "" {
		title = "Automation"
	}
	notifier(Notification{Title: title, Body: body, DeviceID: e.firstRuleDeviceTarget(rule)})
}

// runNotificationBody builds the automatic run-notification body in the hub's
// notification language. It leads with a plain-language summary of what the
// rule did, followed by what triggered it:
//
//	"Closed Kitchen blind, Hallway blind · Scheduled"
//	"Turned on Kitchen lamp · Hallway Sensor detected motion"
//
// The summary is derived from the rule's set_device actions and the devices
// they resolve to, so the push says what changed rather than only that an
// automation ran. Triggered runs name the trigger kind without the hub clock
// time, which may disagree with the phone's local time.
func (e *Engine) runNotificationBody(lang string, rule *AutomationRule, trig *triggerInfo) string {
	body := joinNonEmpty(" · ", e.describeActions(lang, rule), describeTrigger(lang, trig))
	if body == "" {
		return i18n.For(lang).Completed
	}
	return body
}

// actionRunGroup collects targets that receive the same state change so a
// multi-device rule reads as one clause rather than one per device.
type actionRunGroup struct {
	op      string
	param   string
	targets []string
}

// describeActions builds a plain-language summary of the rule's set_device
// actions with resolved device names. Up to three names are listed; a larger
// set keeps three and appends a localized "+N more".
func (e *Engine) describeActions(lang string, rule *AutomationRule) string {
	if rule == nil || e.registry == nil {
		return ""
	}
	var groups []*actionRunGroup
	byKey := map[string]*actionRunGroup{}
	seen := map[string]bool{}
	for i := range rule.Then {
		action := rule.Then[i]
		switch action.Type {
		case "", "set_device":
		default:
			continue
		}
		if len(action.State) == 0 {
			continue
		}
		ids := e.resolveActionTargets(action)
		if len(ids) == 0 {
			continue
		}
		op, param := describeStateChange(action.State)
		if op == "" {
			continue
		}
		key := op + "\x00" + param
		group := byKey[key]
		if group == nil {
			group = &actionRunGroup{op: op, param: param}
			byKey[key] = group
			groups = append(groups, group)
		}
		for _, id := range ids {
			dedupe := key + "\x00" + id
			if seen[dedupe] {
				continue
			}
			seen[dedupe] = true
			group.targets = append(group.targets, id)
		}
	}
	if len(groups) == 0 {
		return ""
	}
	parts := make([]string, 0, len(groups))
	for _, group := range groups {
		if text := e.formatActionGroup(lang, group); text != "" {
			parts = append(parts, text)
		}
	}
	return capitalizeFirst(strings.Join(parts, " · "))
}

// formatActionGroup resolves one group's device names and renders the
// localized action sentence.
func (e *Engine) formatActionGroup(lang string, group *actionRunGroup) string {
	if len(group.targets) == 0 {
		return ""
	}
	msg := i18n.For(lang)
	names := make([]string, 0, len(group.targets))
	for _, id := range group.targets {
		name := id
		if d, err := e.registry.GetByID(id); err == nil && d != nil {
			if trimmed := strings.TrimSpace(d.Name); trimmed != "" {
				name = trimmed
			}
		}
		names = append(names, name)
	}
	subject := strings.Join(names, msg.ListSeparator)
	if len(names) > 3 {
		subject = strings.Join(names[:3], msg.ListSeparator) + " " + fmt.Sprintf(msg.ActionMore, len(names)-3)
	}
	return renderAction(msg, group.op, group.param, subject)
}

// describeStateChange turns a set_device state map into an operation id and
// optional parameter consumed by renderAction:
//
//	{"position": 0}   → ("closed", "")
//	{"position": 50}  → ("set_position", "50")
//	{"on": true}      → ("turned_on", "")
//	{"on": true, "brightness": 20} → ("turned_on_at", "20")
func describeStateChange(state map[string]any) (op, param string) {
	if len(state) == 0 {
		return "", ""
	}
	if len(state) == 1 {
		for key, value := range state {
			return describeStateEntry(key, value)
		}
	}
	onValue, hasOn := state["on"]
	brightness, hasBrightness := state["brightness"]
	if hasOn && hasBrightness && len(state) == 2 {
		if boolStateValue(onValue) {
			return "turned_on_at", formatStateValue(brightness)
		}
		return "turned_off", ""
	}
	keys := make([]string, 0, len(state))
	for key := range state {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	clauses := make([]string, 0, len(keys))
	for _, key := range keys {
		clauses = append(clauses, humanizeKey(key)+" "+formatStateValue(state[key]))
	}
	return "set_multi", strings.Join(clauses, ", ")
}

// describeStateEntry maps a single state key/value to an operation id.
func describeStateEntry(key string, value any) (op, param string) {
	switch key {
	case "on":
		if boolStateValue(value) {
			return "turned_on", ""
		}
		return "turned_off", ""
	case "position":
		if n, ok := coerce.Float(value); ok {
			if n <= 0 {
				return "closed", ""
			}
			if n >= 100 {
				return "opened", ""
			}
			return "set_position", formatStateValue(value)
		}
		return "set_generic", key + "\x00" + formatStateValue(value)
	case "locked":
		if boolStateValue(value) {
			return "locked", ""
		}
		return "unlocked", ""
	case "brightness":
		return "set_brightness", formatStateValue(value)
	case "target_temp":
		return "set_temp", formatStateValue(value)
	case "color_temp":
		return "set_color_temp", formatStateValue(value)
	case "privacy_mode":
		if boolStateValue(value) {
			return "privacy_on", ""
		}
		return "privacy_off", ""
	}
	return "set_generic", key + "\x00" + formatStateValue(value)
}

// renderAction formats one action group using the localized catalog.
func renderAction(msg *i18n.Messages, op, param, subject string) string {
	switch op {
	case "closed":
		return fmt.Sprintf(msg.ActionClosed, subject)
	case "opened":
		return fmt.Sprintf(msg.ActionOpened, subject)
	case "turned_on":
		return fmt.Sprintf(msg.ActionTurnedOn, subject)
	case "turned_off":
		return fmt.Sprintf(msg.ActionTurnedOff, subject)
	case "locked":
		return fmt.Sprintf(msg.ActionLocked, subject)
	case "unlocked":
		return fmt.Sprintf(msg.ActionUnlocked, subject)
	case "turned_on_at":
		return fmt.Sprintf(msg.ActionTurnedOnAt, subject, param)
	case "set_position":
		return fmt.Sprintf(msg.ActionSetPosition, subject, param)
	case "set_brightness":
		return fmt.Sprintf(msg.ActionSetBrightness, subject, param)
	case "set_temp":
		return fmt.Sprintf(msg.ActionSetTemp, subject, param)
	case "set_color_temp":
		return fmt.Sprintf(msg.ActionSetColorTemp, subject, param)
	case "privacy_on":
		return fmt.Sprintf(msg.ActionPrivacyOn, subject)
	case "privacy_off":
		return fmt.Sprintf(msg.ActionPrivacyOff, subject)
	case "set_generic":
		key, value, _ := strings.Cut(param, "\x00")
		return fmt.Sprintf(msg.ActionSetGeneric, subject, humanizeKey(key), value)
	case "set_multi":
		return fmt.Sprintf(msg.ActionSetMulti, subject, param)
	}
	return ""
}

// boolStateValue interprets a state value as a boolean the way the editor
// writes it.
func boolStateValue(value any) bool {
	b, _ := coerce.Bool(value)
	return b
}

// describeTrigger names what caused a run in the app's vocabulary, without the
// hub clock time. A manual run (nil trigger) and a device trigger with no
// comparable condition still get a readable phrase.
func describeTrigger(lang string, trig *triggerInfo) string {
	msg := i18n.For(lang)
	if trig == nil {
		return msg.Manual
	}
	if trig.Source != "" {
		switch trig.Source {
		case "schedule":
			return msg.Scheduled
		case "sunrise":
			return msg.Sunrise
		case "sunset":
			return msg.Sunset
		default:
			return capitalizeFirst(trig.Source)
		}
	}
	if strings.TrimSpace(trig.DeviceName) == "" {
		return msg.Manual
	}
	// The presence aggregate's name is redundant with the event ("People at
	// home everyone left"), so speak the event alone.
	if trig.Key == "people_home" || trig.Key == "occupancy" {
		if trig.Value == "0" || trig.Value == "false" {
			return msg.EveryoneLeft
		}
		return msg.SomeoneArrived
	}
	return describeDeviceEvent(msg, trig.DeviceName, trig.Key, trig.Value)
}

// describeDeviceEvent renders the device-trigger sentence that fired the rule.
func describeDeviceEvent(msg *i18n.Messages, device, key, value string) string {
	on := value == "true" || value == "1"
	switch key {
	case "motion":
		if on {
			return fmt.Sprintf(msg.TriggerMotionOn, device)
		}
		return fmt.Sprintf(msg.TriggerMotionOff, device)
	case "contact":
		if on {
			return fmt.Sprintf(msg.TriggerContactOpen, device)
		}
		return fmt.Sprintf(msg.TriggerContactClose, device)
	case "on":
		if on {
			return fmt.Sprintf(msg.TriggerOn, device)
		}
		return fmt.Sprintf(msg.TriggerOff, device)
	case "locked":
		if on {
			return fmt.Sprintf(msg.TriggerLocked, device)
		}
		return fmt.Sprintf(msg.TriggerUnlocked, device)
	case "doorbell":
		if on {
			return fmt.Sprintf(msg.TriggerDoorbell, device)
		}
		return device
	case "":
		return device
	}
	return strings.TrimSpace(fmt.Sprintf(msg.TriggerGeneric, device, humanizeKey(key), value))
}

// humanizeKey renders a state key as words ("target_temp" → "target temp").
func humanizeKey(key string) string {
	return strings.ReplaceAll(key, "_", " ")
}

// capitalizeFirst uppercases the first rune so a clause reads as a sentence.
func capitalizeFirst(s string) string {
	if s == "" {
		return s
	}
	r, size := utf8.DecodeRuneInString(s)
	return string(unicode.ToUpper(r)) + s[size:]
}

// joinNonEmpty joins the non-empty parts with sep.
func joinNonEmpty(sep string, parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, sep)
}

// resolveActionTargets returns the device IDs a ThenAction applies to — either
// the explicit DeviceIDs, or every device of DeviceType (filtered by
// MatchDeviceMeta when set).
//
// Virtual devices are excluded from type-wide actions: an intelligence service
// publishes its status as a virtual sensor/switch/thermostat, and commanding it
// would fight the service's own control loop (its `on` is the feature switch,
// not a lamp). A user who really wants to command one can still pick it by id.
func (e *Engine) resolveActionTargets(action ThenAction) []string {
	if action.DeviceType == "" {
		return action.DeviceIDs
	}
	var deviceIDs []string
	for _, d := range e.registry.GetAll() {
		if d.Type != registry.DeviceType(action.DeviceType) {
			continue
		}
		if isVirtualDevice(d) {
			continue
		}
		if len(action.MatchDeviceMeta) > 0 && !metadataMatches(d.Metadata, action.MatchDeviceMeta) {
			continue
		}
		deviceIDs = append(deviceIDs, d.ID)
	}
	return deviceIDs
}

func (e *Engine) firstRuleDeviceTarget(rule *AutomationRule) string {
	if rule == nil {
		return ""
	}
	for i := range rule.Then {
		action := rule.Then[i]
		if action.Type != "" && action.Type != "set_device" {
			continue
		}
		if ids := e.resolveActionTargets(action); len(ids) > 0 {
			return ids[0]
		}
	}
	return ""
}

func notifyActionTarget(notify *NotifyAction) string {
	if notify == nil {
		return ""
	}
	for _, button := range notify.Actions {
		for _, deviceID := range button.DeviceIDs {
			if deviceID != "" {
				return deviceID
			}
		}
	}
	return ""
}

// isVirtualDevice reports whether a device was published by a plugin as a
// computed accessory (intelligence services and hub-owned aggregates do this).
func isVirtualDevice(d *registry.Device) bool {
	if d.Metadata == nil {
		return false
	}
	virtual, _ := d.Metadata["virtual"].(bool)
	return virtual
}

// executeThenAction applies a single ThenAction — either to specific device IDs
// or to all devices of a given type.
func (e *Engine) executeThenAction(ctx context.Context, rule *AutomationRule, actionIndex int, action ThenAction, trig *triggerInfo) error {
	// Check for cancellation.
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	switch action.Type {
	case "notify":
		return e.executeNotify(rule, action, trig)
	case "report_state":
		return e.executeReportState(rule, actionIndex, action)
	case "wait":
		return e.executeWait(ctx, action)
	default: // "" or "set_device"
		return e.executeSetDevice(ctx, rule, actionIndex, action)
	}
}

// executeSetDevice writes an action's state to its target devices.
func (e *Engine) executeSetDevice(ctx context.Context, rule *AutomationRule, actionIndex int, action ThenAction) error {
	deviceIDs := e.resolveActionTargets(action)

	e.mu.RLock()
	forwarder := e.forwarder
	e.mu.RUnlock()

	for _, deviceID := range deviceIDs {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		device, err := e.registry.UpdateState(deviceID, action.State)
		if err != nil {
			e.log.Error("automation set_device failed", "error", err)
			e.hub.Broadcast("automation_error", map[string]any{
				"rule_id":      rule.ID,
				"rule_name":    rule.Name,
				"action_index": actionIndex,
				"error":        err.Error(),
			})
			return err
		}
		// UpdateState only touches the hub's cache; push the write into the
		// owning plugin so the physical device actually moves. Commands stay
		// fire-and-forget: waiting for a cloud-backed plugin's acknowledgement
		// here would stall the rule and abort remaining actions on a slow
		// network. The manager logs/counts delivery failures asynchronously.
		if forwarder != nil {
			for key, value := range action.State {
				forwarder.SetValueToDevice(deviceID, key, value)
			}
			forwarder.BroadcastHubDeviceState(deviceID, action.State)
		}
		e.hub.Broadcast("device_updated", device)
	}

	return nil
}

// executeNotify delivers a rule's notify action through the configured notifier.
// Title and body may contain {{rule}}, {{device}}, {{key}}, {{value}} and
// {{time}} placeholders, filled from the trigger that fired the rule.
func (e *Engine) executeNotify(rule *AutomationRule, action ThenAction, trig *triggerInfo) error {
	e.mu.RLock()
	notifier := e.notifier
	e.mu.RUnlock()

	title, body := rule.Name, ""
	if action.Notify != nil {
		if action.Notify.Title != "" {
			title = action.Notify.Title
		}
		body = action.Notify.Body
	}
	title = e.interpolateNotify(title, rule, trig)
	body = e.interpolateNotify(body, rule, trig)

	var actions []NotificationAction
	if action.Notify != nil && len(action.Notify.Actions) > 0 {
		actions = e.mintPushActions(rule, action.Notify.Actions, trig)
	}
	deviceID := notifyActionTarget(action.Notify)

	if notifier == nil {
		e.log.Warn("automation notify skipped: no notifier configured",
			"id", rule.ID, "name", rule.Name)
		return nil
	}
	notifier(Notification{Title: title, Body: body, DeviceID: deviceID, Actions: actions})
	return nil
}

// interpolateNotify substitutes the supported {{...}} placeholders in a notify
// title or body. Unknown placeholders are left untouched.
func (e *Engine) interpolateNotify(text string, rule *AutomationRule, trig *triggerInfo) string {
	if text == "" || !strings.Contains(text, "{{") {
		return text
	}
	device, key, value, at := "", "", "", ""
	if trig != nil {
		device, key, value = trig.DeviceName, trig.Key, trig.Value
		if !trig.At.IsZero() {
			at = trig.At.In(e.timezone).Format("15:04")
		}
	}
	name := ""
	if rule != nil {
		name = rule.Name
	}
	return strings.NewReplacer(
		"{{rule}}", name,
		"{{device}}", device,
		"{{key}}", key,
		"{{value}}", value,
		"{{time}}", at,
	).Replace(text)
}

// executeWait pauses the rule, cancelled by the execution context so a deleted
// or disabled rule does not sit in a timer.
func (e *Engine) executeWait(ctx context.Context, action ThenAction) error {
	seconds := 0
	if action.Wait != nil {
		seconds = action.Wait.Seconds
	}
	if seconds <= 0 {
		return nil
	}
	timer := time.NewTimer(time.Duration(seconds) * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// defaultTimezoneName returns the hub's configured default zone, applied to time
// rules that carry no timezone of their own. It is "" when the process-local zone
// is used (the historical behaviour).
func (e *Engine) defaultTimezoneName() string {
	if e.timezone == nil || e.timezone == time.Local {
		return ""
	}
	return e.timezone.String()
}

// cronSpecFor resolves a rule's time condition into a cron spec, applying the hub
// default zone when the rule carries none. The bool is false when there is no
// schedulable time condition.
//
// NOTE: the zone resolved here (rule timezone, else the hub default) is the one
// any time comparison must use, not the process-local zone.
func (e *Engine) cronSpecFor(w *When) (string, bool) {
	var tw *When
	registry.WalkWhen(w, func(leaf *When) bool {
		if leaf.Type == "time" {
			tw = leaf
			return true
		}
		return false
	})
	if tw == nil || tw.Time == "" {
		return "", false
	}
	spec := *tw
	if strings.TrimSpace(spec.Timezone) == "" {
		spec.Timezone = e.defaultTimezoneName()
	}
	return whenToCron(spec), true
}

// scheduleRule registers whatever the trigger needs: a cron job for a time
// trigger, a self-rescheduling timer for a sunrise/sunset trigger, or both.
// Must NOT be called with e.mu held.
func (e *Engine) scheduleRule(rule *AutomationRule) {
	hasTime := false
	registry.WalkWhen(&rule.When, func(leaf *When) bool {
		if leaf.Type == "time" {
			hasTime = true
			return true
		}
		return false
	})
	if hasTime {
		e.scheduleCronRule(rule)
	}
	hasSun := false
	registry.WalkWhen(&rule.When, func(leaf *When) bool {
		if leaf.Type == "sunrise" || leaf.Type == "sunset" {
			hasSun = true
			return true
		}
		return false
	})
	if hasSun {
		e.scheduleSunRule(rule)
	}
}

// scheduleCronRule adds a cron job for a time-based rule. For groups with time
// children, schedules the first time child found.
func (e *Engine) scheduleCronRule(rule *AutomationRule) {
	cronExpr, ok := e.cronSpecFor(&rule.When)
	if !ok {
		return
	}
	ruleID := rule.ID

	entryID, err := e.scheduler.AddFunc(cronExpr, func() {
		// Look up the current rule at fire time instead of using a captured
		// pointer that could be stale after Update().
		e.mu.RLock()
		current, ok := e.rules[ruleID]
		if !ok || !current.Enabled {
			e.mu.RUnlock()
			return
		}
		snap := deepCopyRule(current)
		e.mu.RUnlock()

		// The trigger fired on schedule; the rule still runs only when every
		// condition holds at fire time.
		if e.evalConditions(snap.Conditions, &evalContext{}) {
			now := time.Now()
			if e.claimFire(snap, now) {
				e.executeRule(snap, &triggerInfo{At: now, Source: "schedule"})
			}
		} else {
			e.logOutcome(snap.ID, "condition_skipped")
		}
	})
	if err != nil {
		e.log.Error("failed to schedule cron rule", "id", ruleID, "error", err)
		return
	}
	e.mu.Lock()
	e.cronEntries[ruleID] = entryID
	e.mu.Unlock()
}

// SetSunLocationProvider wires how the engine learns the hub's coordinates for
// sunrise/sunset triggers. Set once at startup.
func (e *Engine) SetSunLocationProvider(f func() (lat, lon float64, ok bool)) {
	e.mu.Lock()
	e.sunLocation = f
	e.mu.Unlock()
}

// ruleHasSchedule reports whether a When needs scheduling (time or sun).
func ruleHasSchedule(w *When) bool {
	hasTime := false
	registry.WalkWhen(w, func(leaf *When) bool {
		if leaf.Type == "time" {
			hasTime = true
			return true
		}
		return false
	})
	if hasTime {
		return true
	}
	hasSun := false
	registry.WalkWhen(w, func(leaf *When) bool {
		if leaf.Type == "sunrise" || leaf.Type == "sunset" {
			hasSun = true
			return true
		}
		return false
	})
	return hasSun
}

// scheduleSunRule (re)arms a rule's sunrise/sunset timer.
func (e *Engine) scheduleSunRule(rule *AutomationRule) {
	var sunWhen *When
	registry.WalkWhen(&rule.When, func(leaf *When) bool {
		if leaf.Type == "sunrise" || leaf.Type == "sunset" {
			sunWhen = leaf
			return true
		}
		return false
	})
	if sunWhen == nil {
		return
	}
	e.cancelSun(rule.ID)
	e.scheduleNextSun(rule.ID, *sunWhen)
}

// scheduleNextSun arms a one-shot timer for the next occurrence and re-arms it
// after each fire. Sun times drift daily, so a fixed cron cannot express them.
func (e *Engine) scheduleNextSun(ruleID string, sunWhen When) {
	e.mu.RLock()
	provider := e.sunLocation
	tz := e.timezone
	e.mu.RUnlock()

	if provider == nil {
		e.log.Warn("sun automation skipped: no hub location configured", "id", ruleID)
		return
	}
	lat, lon, ok := provider()
	if !ok {
		e.log.Warn("sun automation skipped: hub coordinates unavailable", "id", ruleID)
		return
	}

	next, ok := nextSunEvent(time.Now(), lat, lon, sunWhen, tz)
	if !ok {
		// Polar day/night: nothing today. Retry later without executing.
		e.sunMu.Lock()
		if old, exists := e.sunTimers[ruleID]; exists {
			old.Stop()
		}
		e.sunTimers[ruleID] = time.AfterFunc(6*time.Hour, func() { e.scheduleNextSun(ruleID, sunWhen) })
		e.sunMu.Unlock()
		return
	}

	delay := time.Until(next)
	if delay < 0 {
		delay = 0
	}
	timer := time.AfterFunc(delay, func() {
		e.mu.RLock()
		current, exists := e.rules[ruleID]
		if !exists || !current.Enabled {
			e.mu.RUnlock()
			return
		}
		snap := deepCopyRule(current)
		e.mu.RUnlock()

		if e.evalConditions(snap.Conditions, &evalContext{}) {
			now := time.Now()
			if e.claimFire(snap, now) {
				e.executeRule(snap, &triggerInfo{At: now, Source: sunWhen.Type})
			}
		} else {
			e.logOutcome(snap.ID, "condition_skipped")
		}
		e.scheduleNextSun(ruleID, sunWhen)
	})

	e.sunMu.Lock()
	if e.sunTimers == nil {
		e.sunTimers = make(map[string]*time.Timer)
	}
	if old, exists := e.sunTimers[ruleID]; exists {
		old.Stop()
	}
	e.sunTimers[ruleID] = timer
	e.sunMu.Unlock()
}

// cancelSun stops any pending sun timer for a rule.
func (e *Engine) cancelSun(ruleID string) {
	e.sunMu.Lock()
	defer e.sunMu.Unlock()
	if t, ok := e.sunTimers[ruleID]; ok {
		t.Stop()
		delete(e.sunTimers, ruleID)
	}
}

func whenToCron(w When) string {
	parts := strings.SplitN(w.Time, ":", 2)
	hour := "0"
	minute := "0"
	if len(parts) == 2 {
		hour = parts[0]
		minute = parts[1]
	}

	// Strip leading zeros for cron (cron accepts both, but use plain numbers).
	h, _ := strconv.Atoi(hour)
	m, _ := strconv.Atoi(minute)

	dow := "*"
	if len(w.Days) > 0 && len(w.Days) < 7 {
		dayToCron := map[string]string{
			"sun": "0", "mon": "1", "tue": "2", "wed": "3",
			"thu": "4", "fri": "5", "sat": "6",
		}
		var cronDays []string
		for _, d := range w.Days {
			if c, ok := dayToCron[d]; ok {
				cronDays = append(cronDays, c)
			}
		}
		if len(cronDays) > 0 {
			dow = strings.Join(cronDays, ",")
		}
	}

	// Prefix the schedule with the rule's timezone when set so cron interprets the
	// wall-clock time in the phone's zone rather than the hub's (container) zone.
	// An empty timezone keeps the hub-local behaviour.
	expr := fmt.Sprintf("%d %d * * %s", m, h, dow)
	if tz := strings.TrimSpace(w.Timezone); tz != "" {
		expr = "CRON_TZ=" + tz + " " + expr
	}
	return expr
}

// ----- serialization helpers -----

func ruleToRow(rule *AutomationRule) (registry.AutomationRow, error) {
	data, err := json.Marshal(rule)
	if err != nil {
		return registry.AutomationRow{}, err
	}
	return registry.AutomationRow{
		ID:        rule.ID,
		Name:      rule.Name,
		Enabled:   rule.Enabled,
		Data:      string(data),
		CreatedAt: rule.CreatedAt,
	}, nil
}

func rowToRule(row registry.AutomationRow) (*AutomationRule, error) {
	var rule AutomationRule
	if err := json.Unmarshal([]byte(row.Data), &rule); err != nil {
		return nil, err
	}
	// The enabled column is authoritative: Toggle only writes the column, so the
	// JSON blob can be stale. Without this, a toggle is lost on the next restart.
	rule.Enabled = row.Enabled
	return &rule, nil
}

// ----- deep-copy helper -----

// deepCopyRule creates a deep copy of an AutomationRule so that callers
// cannot mutate the engine's internal state.
//
// The copy is a round-trip through the rule's own Marshal/Unmarshal, which is
// lossless for the shapes the engine holds: a rule is JSON from the database
// and from the API all the way, and When's custom marshaling preserves both
// leaf conditions and groups. It also copies the report payload, which the
// hand-written copy shared with the original.
//
// A field added to the rule without a JSON tag would not survive the
// round-trip; every field of AutomationRule, When and ThenAction carries one.
func deepCopyRule(r *AutomationRule) *AutomationRule {
	if r == nil {
		return nil
	}
	cp := &AutomationRule{}
	data, err := json.Marshal(r)
	if err == nil {
		err = json.Unmarshal(data, cp)
	}
	if err != nil {
		// Unreachable for the rules the engine holds; fall back to a shallow
		// copy rather than dropping the rule altogether.
		shallow := *r
		return &shallow
	}
	if cp.Then == nil {
		// "then" has no omitempty, so a nil slice would reach the client as
		// null instead of an empty list.
		cp.Then = []ThenAction{}
	}
	return cp
}

// ----- comparison helpers -----

// metadataMatches checks that all key-value pairs in want match the device metadata.
func metadataMatches(meta, want map[string]any) bool {
	if len(want) == 0 {
		return true
	}
	for k, v := range want {
		if !metadataValuesEqual(meta[k], v) {
			return false
		}
	}
	return true
}

// metadataValuesEqual compares metadata values without panicking on maps or
// slices. The app stores user tags as strings ("true"), while automation rules
// parse the same text as booleans or numbers, so scalars are compared by their
// printed form as a fallback.
func metadataValuesEqual(a, b any) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	aj, aErr := json.Marshal(a)
	bj, bErr := json.Marshal(b)
	if aErr == nil && bErr == nil && string(aj) == string(bj) {
		return true
	}
	switch a.(type) {
	case map[string]any, []any:
		return false
	}
	switch b.(type) {
	case map[string]any, []any:
		return false
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}
