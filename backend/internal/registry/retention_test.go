package registry

import (
	"testing"
	"time"
)

func countRows(t *testing.T, s *Store, table string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func insertTimeline(t *testing.T, s *Store, deviceID, key, oldV, newV string, at time.Time) {
	t.Helper()
	if _, err := s.db.Exec(`
		INSERT INTO device_state_timeline
			(device_id, state_key, event_type, old_value, new_value, delta, changed_at, image_key)
		VALUES (?, ?, 'change', ?, ?, NULL, ?, '')`, deviceID, key, oldV, newV, at.UTC()); err != nil {
		t.Fatalf("insert timeline row: %v", err)
	}
}

// TestPruneDeviceTimeline pins the retention behaviour that used to run inline
// inside UpdateDeviceStateWithTimeline. The prune still has to remove rows
// older than the window — the defect was *where* it ran, not that it ran.
func TestPruneDeviceTimeline(t *testing.T) {
	s := newTestStore(t)
	dev := sampleDevice("dev-1")
	if err := s.SaveDevice(dev); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}

	old := time.Now().Add(-48 * time.Hour)
	fresh := time.Now().Add(-1 * time.Hour)
	insertTimeline(t, s, dev.ID, "on", "false", "true", old)
	insertTimeline(t, s, dev.ID, "on", "true", "false", fresh)

	if got := countRows(t, s, "device_state_timeline"); got != 2 {
		t.Fatalf("precondition: want 2 rows, got %d", got)
	}

	if err := s.PruneDeviceTimeline(); err != nil {
		t.Fatalf("PruneDeviceTimeline: %v", err)
	}

	if got := countRows(t, s, "device_state_timeline"); got != 1 {
		t.Errorf("after prune: want 1 row (only the fresh one), got %d", got)
	}
}

// TestUpdateStateDoesNotPrune guards the actual fix: writing device state must
// no longer perform a cross-device retention scan. A row older than the window
// surviving a state update is the observable consequence of moving the prune
// into the hourly maintenance loop.
func TestUpdateStateDoesNotPrune(t *testing.T) {
	s := newTestStore(t)
	dev := sampleDevice("dev-2")
	if err := s.SaveDevice(dev); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}

	old := time.Now().Add(-48 * time.Hour)
	insertTimeline(t, s, dev.ID, "on", "false", "true", old)

	// A real write: a transition entry for a key whose stored value differs.
	entries := []DeviceTimelineEntry{{
		DeviceID:  dev.ID,
		StateKey:  "brightness",
		EventType: "change",
		OldValue:  "80",
		NewValue:  "40",
		ChangedAt: time.Now(),
	}}
	if err := s.UpdateDeviceStateWithTimeline(
		dev.ID, map[string]any{"brightness": 40}, entries,
	); err != nil {
		t.Fatalf("UpdateDeviceStateWithTimeline: %v", err)
	}

	// The stale row must still be present — the maintenance loop owns removal.
	if got := countRows(t, s, "device_state_timeline"); got != 2 {
		t.Errorf("state update pruned the timeline inline: want 2 rows, got %d", got)
	}

	// And the maintenance prune does then clear exactly the stale one.
	if err := s.PruneDeviceTimeline(); err != nil {
		t.Fatalf("PruneDeviceTimeline: %v", err)
	}
	if got := countRows(t, s, "device_state_timeline"); got != 1 {
		t.Errorf("after prune: want 1 row, got %d", got)
	}
}

// TestRecordDeviceSampleDoesNotPrune is the same regression for the samples
// table, which previously pruned on every single insert.
func TestRecordDeviceSampleDoesNotPrune(t *testing.T) {
	s := newTestStore(t)
	dev := sampleDevice("dev-3")
	if err := s.SaveDevice(dev); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}

	// Inserted directly so the row predates the 48h retention window.
	old := time.Now().Add(-72 * time.Hour)
	if _, err := s.db.Exec(`
		INSERT INTO device_state_samples (device_id, power, sampled_at)
		VALUES (?, 1.5, ?)`, dev.ID, old.UTC()); err != nil {
		t.Fatalf("insert stale sample: %v", err)
	}

	power := 2.5
	if err := s.RecordDeviceSample(&DeviceSample{
		DeviceID: dev.ID, Power: &power, SampledAt: time.Now(),
	}); err != nil {
		t.Fatalf("RecordDeviceSample: %v", err)
	}

	if got := countRows(t, s, "device_state_samples"); got != 2 {
		t.Errorf("sample insert pruned inline: want 2 rows (stale + new), got %d", got)
	}

	if err := s.PruneDeviceSamples(); err != nil {
		t.Fatalf("PruneDeviceSamples: %v", err)
	}
	if got := countRows(t, s, "device_state_samples"); got != 1 {
		t.Errorf("after prune: want 1 row, got %d", got)
	}
}

// TestPruneRevokedTokens covers the table that previously had no DELETE at all.
func TestPruneRevokedTokens(t *testing.T) {
	s := newTestStore(t)

	ancient := time.Now().Add(-400 * 24 * time.Hour)
	recent := time.Now().Add(-30 * 24 * time.Hour)
	if err := s.RevokeToken("jti-ancient", ancient); err != nil {
		t.Fatalf("RevokeToken(ancient): %v", err)
	}
	if err := s.RevokeToken("jti-recent", recent); err != nil {
		t.Fatalf("RevokeToken(recent): %v", err)
	}

	if got := countRows(t, s, "revoked_tokens"); got != 2 {
		t.Fatalf("precondition: want 2 rows, got %d", got)
	}

	if err := s.PruneRevokedTokens(); err != nil {
		t.Fatalf("PruneRevokedTokens: %v", err)
	}

	if got := countRows(t, s, "revoked_tokens"); got != 1 {
		t.Errorf("after prune: want 1 row, got %d", got)
	}

	// The surviving token must still be honoured on read.
	jtis, err := s.GetRevokedJTIs()
	if err != nil {
		t.Fatalf("GetRevokedJTIs: %v", err)
	}
	if len(jtis) != 1 || jtis[0] != "jti-recent" {
		t.Errorf("GetRevokedJTIs = %v, want [jti-recent]", jtis)
	}
}

// TestCheckpointWAL asserts the pragma runs cleanly. The in-memory store has no
// meaningful WAL, so the value is that it is valid SQLite and does not error on
// the connection the maintenance loop will call hourly.
func TestCheckpointWAL(t *testing.T) {
	s := newTestStore(t)
	if err := s.CheckpointWAL(); err != nil {
		t.Fatalf("CheckpointWAL: %v", err)
	}
}
