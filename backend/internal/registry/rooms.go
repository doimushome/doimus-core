package registry

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ----- Store: rooms -----

// ListRooms returns every known room name. Explicit rooms (created or renamed
// through the API) are listed even with no devices assigned; a room known only
// through a device disappears with its last device.
func (s *Store) ListRooms() ([]string, error) {
	rows, err := s.db.Query(`
		SELECT name FROM rooms WHERE explicit = 1
		UNION
		SELECT DISTINCT room FROM devices WHERE room <> ''
		ORDER BY name COLLATE NOCASE
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	names := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// CreateRoom records a room. Explicit rooms survive with no devices assigned;
// implicit ones (recorded when a device is assigned) only show while in use.
func (s *Store) CreateRoom(name string, explicit bool) error {
	flag := 0
	if explicit {
		flag = 1
	}
	now := time.Now().UTC()
	_, err := s.db.Exec(`
		INSERT INTO rooms (name, explicit, created_at, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			explicit   = MAX(rooms.explicit, excluded.explicit),
			updated_at = excluded.updated_at
	`, name, flag, now, now)
	return err
}

// RenameRoom renames a room and re-points every device that referenced it, in a
// single transaction so the room and its devices can never disagree.
func (s *Store) RenameRoom(oldName, newName string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op after Commit

	now := time.Now().UTC()
	// Persist the new name (merging into an existing room of that name), then
	// drop the old room row.
	if _, err := tx.Exec(`
		INSERT INTO rooms (name, explicit, created_at, updated_at)
		VALUES (?, 1, ?, ?)
		ON CONFLICT(name) DO UPDATE SET explicit = 1, updated_at = excluded.updated_at
	`, newName, now, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE devices SET room = ?, updated_at = ? WHERE room = ?`, newName, now, oldName); err != nil {
		return err
	}
	// The memory follows the rename, or a later re-registration would bring
	// the old room name back.
	if _, err := tx.Exec(`UPDATE device_room_memory SET room = ?, updated_at = ? WHERE room = ?`, newName, now, oldName); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM rooms WHERE name = ?`, oldName); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteRoom removes a room and clears the room on every device assigned to it,
// in a single transaction.
func (s *Store) DeleteRoom(name string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op after Commit

	now := time.Now().UTC()
	if _, err := tx.Exec(`UPDATE devices SET room = '', updated_at = ? WHERE room = ?`, now, name); err != nil {
		return err
	}
	// Deleting a room is an explicit unassign, so its memory goes with it.
	if _, err := tx.Exec(`DELETE FROM device_room_memory WHERE room = ?`, name); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM rooms WHERE name = ?`, name); err != nil {
		return err
	}
	return tx.Commit()
}

// ----- Store: room memory -----

// RememberDeviceRoom records a device's room by device id, so the assignment
// survives the device row being deleted and re-created (plugin update, stale
// sweep) instead of living only on the row.
func (s *Store) RememberDeviceRoom(deviceID, pluginID, room string) error {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return nil
	}
	_, err := s.db.Exec(`
		INSERT INTO device_room_memory (device_id, plugin_id, room, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(device_id) DO UPDATE SET
			plugin_id  = excluded.plugin_id,
			room       = excluded.room,
			updated_at = excluded.updated_at
	`, deviceID, pluginID, room, time.Now().UTC())
	return err
}

// ForgetDeviceRoom drops the remembered room for a device id. It is the app's
// explicit unassign: the memory must not put the old room back afterwards.
func (s *Store) ForgetDeviceRoom(deviceID string) error {
	_, err := s.db.Exec(`DELETE FROM device_room_memory WHERE device_id = ?`, deviceID)
	return err
}

// RecalledDeviceRoom returns the room remembered for a device id. The plugin id
// is returned too so the caller can decide whether the same owner re-registered
// the device; an unknown id yields an empty room.
func (s *Store) RecalledDeviceRoom(deviceID string) (room, pluginID string, err error) {
	row := s.db.QueryRow(`SELECT room, plugin_id FROM device_room_memory WHERE device_id = ?`, deviceID)
	if err := row.Scan(&room, &pluginID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", nil
		}
		return "", "", err
	}
	return room, pluginID, nil
}

// ----- Registry: room operations -----

// ListRooms returns the known room names.
func (r *Registry) ListRooms() ([]string, error) {
	return r.store.ListRooms()
}

// CreateRoom creates a persisted room and returns its (trimmed) name.
func (r *Registry) CreateRoom(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("room name is required")
	}
	if err := r.store.CreateRoom(name, true); err != nil {
		return "", err
	}
	return name, nil
}

// AssignRoom sets a device's room, recording the room. A room recorded only by
// devices disappears when its last device leaves; an explicit room persists.
// Unassigning clears the remembered room too, so it is not restored later.
func (r *Registry) AssignRoom(deviceID, room string) (*Device, error) {
	room = strings.TrimSpace(room)

	d, err := r.GetByID(deviceID)
	if err != nil {
		return nil, err
	}
	if room != "" {
		// An explicit assignment from the app makes the room persist: it stays
		// listed even if its devices are later unassigned or re-created.
		if err := r.store.CreateRoom(room, true); err != nil {
			return nil, err
		}
	} else if err := r.store.ForgetDeviceRoom(deviceID); err != nil {
		return nil, err
	}
	d.Room = room
	if err := r.Save(d); err != nil {
		return nil, err
	}
	return r.GetByID(deviceID)
}

// RenameRoom renames a room and returns the devices whose room changed so the
// caller can broadcast the update.
func (r *Registry) RenameRoom(oldName, newName string) ([]*Device, error) {
	oldName = strings.TrimSpace(oldName)
	newName = strings.TrimSpace(newName)
	if oldName == "" || newName == "" {
		return nil, fmt.Errorf("room name is required")
	}
	if err := r.store.RenameRoom(oldName, newName); err != nil {
		return nil, err
	}
	return r.applyRoomToCache(oldName, newName), nil
}

// DeleteRoom deletes a room and unassigns every device in it, returning the
// affected devices so the caller can broadcast the update.
func (r *Registry) DeleteRoom(name string) ([]*Device, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("room name is required")
	}
	if err := r.store.DeleteRoom(name); err != nil {
		return nil, err
	}
	return r.applyRoomToCache(name, ""), nil
}

// applyRoomToCache rewrites the in-memory devices that referenced oldName to
// newName and returns them for broadcasting.
func (r *Registry) applyRoomToCache(oldName, newName string) []*Device {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	affected := make([]*Device, 0)
	for _, d := range r.devices {
		if d.Room == oldName {
			d.Room = newName
			d.UpdatedAt = now
			affected = append(affected, copyDevice(d))
		}
	}
	return affected
}
