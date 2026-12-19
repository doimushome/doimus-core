package registry

import (
	"encoding/json"
	"math"
	"strconv"
	"time"
)

// debouncedTimelineKeys are state keys whose timeline entries are coalesced
// within debounceWindow: rapid writes for the same device+key update the
// existing entry instead of creating a new one.
var debouncedTimelineKeys = map[string]bool{
	"target_temp": true,
	"position":    true,
	"brightness":  true,
}

const debounceWindow = 1500 * time.Millisecond

// GetDeviceTimelineEntries returns timeline entries for one device in ascending chronological order.
func (s *Store) GetDeviceTimelineEntries(deviceID string, since time.Time) ([]DeviceTimelineEntry, error) {
	rows, err := s.db.Query(`
		SELECT id, device_id, state_key, event_type, old_value, new_value, delta, changed_at, image_key, source_plugin_id
		FROM device_state_timeline
		WHERE device_id = ? AND changed_at >= ?
		ORDER BY changed_at ASC
	`, deviceID, since.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []DeviceTimelineEntry
	for rows.Next() {
		var e DeviceTimelineEntry
		var eventType string
		if err := rows.Scan(
			&e.ID,
			&e.DeviceID,
			&e.StateKey,
			&eventType,
			&e.OldValue,
			&e.NewValue,
			&e.Delta,
			&e.ChangedAt,
			&e.ImageKey,
			&e.SourcePluginID,
		); err != nil {
			return nil, err
		}
		e.EventType = DeviceTimelineEventType(eventType)
		result = append(result, e)
	}
	return result, rows.Err()
}

// GetPluginTimelineEntries returns the state changes a plugin forced on other
// devices, with the target device's name attached for the intelligence service's Activity.
func (s *Store) GetPluginTimelineEntries(pluginID string, since time.Time) ([]DeviceTimelineEntry, error) {
	rows, err := s.db.Query(`
		SELECT t.id, t.device_id, COALESCE(d.name, ''), t.state_key, t.event_type,
		       t.old_value, t.new_value, t.delta, t.changed_at, t.image_key
		FROM device_state_timeline t
		LEFT JOIN devices d ON d.id = t.device_id
		WHERE t.source_plugin_id = ? AND t.changed_at >= ?
		ORDER BY t.changed_at ASC
	`, pluginID, since.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []DeviceTimelineEntry
	for rows.Next() {
		var e DeviceTimelineEntry
		var eventType string
		if err := rows.Scan(
			&e.ID,
			&e.DeviceID,
			&e.DeviceName,
			&e.StateKey,
			&eventType,
			&e.OldValue,
			&e.NewValue,
			&e.Delta,
			&e.ChangedAt,
			&e.ImageKey,
		); err != nil {
			return nil, err
		}
		e.EventType = DeviceTimelineEventType(eventType)
		e.SourcePluginID = pluginID
		result = append(result, e)
	}
	return result, rows.Err()
}

// UpdateDeviceStateWithTimeline updates state and timeline entries atomically.
func (s *Store) UpdateDeviceStateWithTimeline(id string, state map[string]any, entries []DeviceTimelineEntry) error {
	stateJSON, err := json.Marshal(state)
	if err != nil {
		return err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op after Commit

	if _, err := tx.Exec(`UPDATE devices SET state = ?, updated_at = ? WHERE id = ?`,
		string(stateJSON), time.Now().UTC(), id); err != nil {
		return err
	}

	for _, entry := range entries {
		if debouncedTimelineKeys[entry.StateKey] {
			var lastID int64
			var lastOldValue, lastSource string
			var lastChangedAt time.Time
			err := tx.QueryRow(`
				SELECT id, old_value, changed_at, source_plugin_id FROM device_state_timeline
				WHERE device_id = ? AND state_key = ?
				ORDER BY changed_at DESC LIMIT 1
			`, entry.DeviceID, entry.StateKey).Scan(&lastID, &lastOldValue, &lastChangedAt, &lastSource)
			// A different actor's write must stay a separate row so the
			// intelligence service's activity feed keeps its own changes attributed.
			if err == nil && lastSource == entry.SourcePluginID && time.Since(lastChangedAt) < debounceWindow {
				totalDelta := computeDelta(lastOldValue, entry.NewValue)
				if _, err := tx.Exec(`UPDATE device_state_timeline SET new_value = ?, delta = ?, changed_at = ? WHERE id = ?`,
					entry.NewValue, totalDelta, entry.ChangedAt.UTC(), lastID); err != nil {
					return err
				}
				continue
			}
		}

		if _, err := tx.Exec(`
			INSERT INTO device_state_timeline (device_id, state_key, event_type, old_value, new_value, delta, changed_at, image_key, source_plugin_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			entry.DeviceID,
			entry.StateKey,
			string(entry.EventType),
			entry.OldValue,
			entry.NewValue,
			entry.Delta,
			entry.ChangedAt.UTC(),
			entry.ImageKey,
			entry.SourcePluginID,
		); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// DeleteDeviceTimeline deletes all timeline entries for a specific device.
func (s *Store) DeleteDeviceTimeline(deviceID string) error {
	_, err := s.db.Exec(`DELETE FROM device_state_timeline WHERE device_id = ?`, deviceID)
	return err
}

// PruneDeviceTimeline drops entries older than the retention window.
//
// This used to run inside UpdateDeviceStateWithTimeline, i.e. on every state
// write from every plugin. The predicate is on changed_at alone while the only
// index is (device_id, changed_at), so each call was a cross-device table scan
// on the hottest write path in the system — and on a board whose SQLite lives
// on an SD card. Called from the hourly maintenance loop instead.
func (s *Store) PruneDeviceTimeline() error {
	_, err := s.db.Exec(`DELETE FROM device_state_timeline WHERE changed_at < datetime('now', '-24 hours')`)
	return err
}

// DeleteAllTimeline deletes ALL timeline entries across all devices.
func (s *Store) DeleteAllTimeline() error {
	_, err := s.db.Exec(`DELETE FROM device_state_timeline`)
	return err
}

// SetTimelineImageKey finds the most recent motion timeline entry for a device
// that lacks an image_key, and sets it. This links per-event motion_N images
// captured by camera/doorbell plugins to their corresponding timeline entries.
// Using DESC (most recent first) ensures that when images arrive out of order
// (e.g. inline decode for event 2 completes before S3 fetch for event 1),
// each image is still linked to the correct triggering event.
func (s *Store) SetTimelineImageKey(deviceID, imageKey string) error {
	// Find the most recent motion entry without an image_key.
	var entryID int64
	err := s.db.QueryRow(`
		SELECT id FROM device_state_timeline
		WHERE device_id = ? AND state_key = "motion" AND new_value = "true" AND image_key = ""
		ORDER BY changed_at DESC LIMIT 1
	`, deviceID).Scan(&entryID)
	if err != nil {
		return err // no matching entry found (sql.ErrNoRows) or DB error
	}

	_, err = s.db.Exec(`UPDATE device_state_timeline SET image_key = ? WHERE id = ?`, imageKey, entryID)
	return err
}

func computeDelta(oldValStr, newValStr string) *float64 {
	oldVal, err1 := strconv.ParseFloat(oldValStr, 64)
	newVal, err2 := strconv.ParseFloat(newValStr, 64)
	if err1 != nil || err2 != nil {
		return nil
	}
	d := math.Abs(newVal - oldVal)
	return &d
}
