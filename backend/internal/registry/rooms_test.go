package registry

import (
	"path/filepath"
	"testing"
)

// deviceForRoom builds a device in a specific room, reusing the shared sample.
func deviceForRoom(id, room string) *Device {
	d := sampleDevice(id)
	d.Room = room
	return d
}

// roomRowCount reads the rooms table directly: ListRooms unions in device rooms,
// so it cannot prove a row exists.
func roomRowCount(t *testing.T, s *Store, name string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM rooms WHERE name = ?`, name).Scan(&n); err != nil {
		t.Fatalf("count room row %q: %v", name, err)
	}
	return n
}

func contains(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}

// ─── Store: rooms ─────────────────────────────────────────────────────────────

func TestStore_ListRoomsIncludesDeviceRooms(t *testing.T) {
	s := newTestStore(t)
	if err := s.SaveDevice(deviceForRoom("dev-1", "Living Room")); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}

	names, err := s.ListRooms()
	if err != nil {
		t.Fatalf("ListRooms: %v", err)
	}
	if len(names) != 1 || names[0] != "Living Room" {
		t.Fatalf("rooms = %v; want [Living Room]", names)
	}
}

func TestStore_ExplicitRoomSurvivesEmpty_ImplicitHidden(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateRoom("Studio", true); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	if err := s.CreateRoom("Old Implicit", false); err != nil {
		t.Fatalf("CreateRoom implicit: %v", err)
	}

	names, err := s.ListRooms()
	if err != nil {
		t.Fatalf("ListRooms: %v", err)
	}
	if !contains(names, "Studio") {
		t.Fatalf("rooms = %v; want Studio present while empty", names)
	}
	if contains(names, "Old Implicit") {
		t.Fatalf("rooms = %v; want empty implicit room hidden", names)
	}
	if roomRowCount(t, s, "Old Implicit") != 1 {
		t.Fatalf("implicit row should still exist, just not be listed")
	}
}

func TestStore_RenameRoomMovesDevicesAndRow(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateRoom("Kitchen", true); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	if err := s.SaveDevice(deviceForRoom("dev-1", "Kitchen")); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}
	if err := s.SaveDevice(deviceForRoom("dev-2", "Kitchen")); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}

	if err := s.RenameRoom("Kitchen", "Cucina"); err != nil {
		t.Fatalf("RenameRoom: %v", err)
	}

	for _, id := range []string{"dev-1", "dev-2"} {
		d, err := s.GetDeviceByID(id)
		if err != nil {
			t.Fatalf("GetDeviceByID(%s): %v", id, err)
		}
		if d.Room != "Cucina" {
			t.Errorf("%s room = %q; want Cucina", id, d.Room)
		}
	}
	if roomRowCount(t, s, "Cucina") != 1 || roomRowCount(t, s, "Kitchen") != 0 {
		t.Fatalf("room row not moved: Cucina=%d Kitchen=%d",
			roomRowCount(t, s, "Cucina"), roomRowCount(t, s, "Kitchen"))
	}
}

func TestStore_DeleteRoomUnassignsDevices(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateRoom("Kitchen", true); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	if err := s.SaveDevice(deviceForRoom("dev-1", "Kitchen")); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}

	if err := s.DeleteRoom("Kitchen"); err != nil {
		t.Fatalf("DeleteRoom: %v", err)
	}

	d, err := s.GetDeviceByID("dev-1")
	if err != nil {
		t.Fatalf("GetDeviceByID: %v", err)
	}
	if d.Room != "" {
		t.Errorf("room = %q; want empty", d.Room)
	}
	if roomRowCount(t, s, "Kitchen") != 0 {
		t.Errorf("room row still present after delete")
	}
}

// ─── Migration 006 ────────────────────────────────────────────────────────────

func TestMigration006BackfillsRooms(t *testing.T) {
	s := newTestStore(t)

	// Simulate a database that predates 006: undo the table and the ledger row.
	if _, err := s.db.Exec(`DROP TABLE rooms`); err != nil {
		t.Fatalf("drop rooms: %v", err)
	}
	if _, err := s.db.Exec(`DELETE FROM schema_migrations WHERE id = '006_rooms'`); err != nil {
		t.Fatalf("forget migration: %v", err)
	}

	if err := s.SaveDevice(deviceForRoom("dev-1", "Garage")); err != nil {
		t.Fatalf("SaveDevice: %v", err)
	}

	if err := s.applyMigrations(); err != nil {
		t.Fatalf("re-apply migrations: %v", err)
	}

	// Assert the row itself: ListRooms would list "Garage" via the device union
	// even if the backfill never ran.
	if roomRowCount(t, s, "Garage") != 1 {
		t.Fatalf("backfill did not create a rooms row for Garage")
	}
}

// ─── Registry ─────────────────────────────────────────────────────────────────

func TestRegistry_AssignRoomPersistsAcrossReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")

	store, err := NewStore(path, "")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	reg, err := NewRegistry(store)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if err := reg.Save(deviceForRoom("dev-1", "")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if _, err := reg.AssignRoom("dev-1", "Kitchen"); err != nil {
		t.Fatalf("AssignRoom: %v", err)
	}
	if _, err := reg.CreateRoom("Studio"); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	store2, err := NewStore(path, "")
	if err != nil {
		t.Fatalf("reopen NewStore: %v", err)
	}
	defer store2.Close()
	reg2, err := NewRegistry(store2)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	d, err := reg2.GetByID("dev-1")
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if d.Room != "Kitchen" {
		t.Fatalf("room after reload = %q; want Kitchen", d.Room)
	}
	names, err := reg2.ListRooms()
	if err != nil {
		t.Fatalf("ListRooms: %v", err)
	}
	if !contains(names, "Kitchen") || !contains(names, "Studio") {
		t.Fatalf("rooms after reload = %v; want Kitchen and the empty Studio", names)
	}
}

// ─── Room memory ─────────────────────────────────────────────────────────────

// The room must outlive the device row: a plugin update deletes the rows and
// the plugin re-registers them seconds later with no room of their own.
func TestRoomMemorySurvivesDeviceDeletion(t *testing.T) {
	s := newTestStore(t)
	reg, err := NewRegistry(s)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if err := reg.Save(deviceForRoom("dev-1", "Kitchen")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := reg.Delete("dev-1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	room, plugin, err := s.RecalledDeviceRoom("dev-1")
	if err != nil {
		t.Fatalf("RecalledDeviceRoom: %v", err)
	}
	if room != "Kitchen" || plugin != "plugin-abc" {
		t.Fatalf("recalled room = %q from %q; want Kitchen from plugin-abc", room, plugin)
	}
}

// Unassigning from the app is deliberate: the memory must not undo it.
func TestRoomMemoryClearedOnUnassign(t *testing.T) {
	s := newTestStore(t)
	reg, err := NewRegistry(s)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if err := reg.Save(deviceForRoom("dev-1", "Kitchen")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if _, err := reg.AssignRoom("dev-1", ""); err != nil {
		t.Fatalf("AssignRoom: %v", err)
	}
	room, _, err := s.RecalledDeviceRoom("dev-1")
	if err != nil {
		t.Fatalf("RecalledDeviceRoom: %v", err)
	}
	if room != "" {
		t.Fatalf("recalled room = %q after unassign; want empty", room)
	}
}

// A room renamed through the API must not come back under its old name when a
// device is re-created.
func TestRoomMemoryFollowsRenameAndDelete(t *testing.T) {
	s := newTestStore(t)
	reg, err := NewRegistry(s)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	for _, id := range []string{"dev-1", "dev-2"} {
		if err := reg.Save(deviceForRoom(id, "Kitchen")); err != nil {
			t.Fatalf("Save %s: %v", id, err)
		}
	}
	if _, err := reg.RenameRoom("Kitchen", "Cucina"); err != nil {
		t.Fatalf("RenameRoom: %v", err)
	}
	for _, id := range []string{"dev-1", "dev-2"} {
		if room, _, _ := s.RecalledDeviceRoom(id); room != "Cucina" {
			t.Fatalf("%s remembered room = %q after rename; want Cucina", id, room)
		}
	}
	if _, err := reg.DeleteRoom("Cucina"); err != nil {
		t.Fatalf("DeleteRoom: %v", err)
	}
	for _, id := range []string{"dev-1", "dev-2"} {
		if room, _, _ := s.RecalledDeviceRoom(id); room != "" {
			t.Fatalf("%s remembered room = %q after room delete; want empty", id, room)
		}
	}
}

// Assigning a device from the app must keep the room listed even after every
// device leaves it.
func TestAssignRoomMakesRoomExplicit(t *testing.T) {
	s := newTestStore(t)
	reg, err := NewRegistry(s)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if err := reg.Save(deviceForRoom("dev-1", "")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if _, err := reg.AssignRoom("dev-1", "Kitchen"); err != nil {
		t.Fatalf("AssignRoom: %v", err)
	}
	if _, err := reg.AssignRoom("dev-1", ""); err != nil {
		t.Fatalf("AssignRoom back: %v", err)
	}
	names, err := reg.ListRooms()
	if err != nil {
		t.Fatalf("ListRooms: %v", err)
	}
	if !contains(names, "Kitchen") {
		t.Fatalf("rooms = %v; an app-assigned Kitchen must stay listed when empty", names)
	}
}

func TestRegistry_RenameAndDeleteUpdateCache(t *testing.T) {
	s := newTestStore(t)
	reg, err := NewRegistry(s)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if err := reg.Save(deviceForRoom("dev-1", "Kitchen")); err != nil {
		t.Fatalf("Save: %v", err)
	}

	affected, err := reg.RenameRoom("Kitchen", "Cucina")
	if err != nil {
		t.Fatalf("RenameRoom: %v", err)
	}
	if len(affected) != 1 || affected[0].Room != "Cucina" {
		t.Fatalf("affected = %+v; want one device in Cucina", affected)
	}
	if d, _ := reg.GetByID("dev-1"); d.Room != "Cucina" {
		t.Fatalf("cached room = %q; want Cucina", d.Room)
	}

	affected, err = reg.DeleteRoom("Cucina")
	if err != nil {
		t.Fatalf("DeleteRoom: %v", err)
	}
	if len(affected) != 1 || affected[0].Room != "" {
		t.Fatalf("affected = %+v; want one device unassigned", affected)
	}
	if d, _ := reg.GetByID("dev-1"); d.Room != "" {
		t.Fatalf("cached room = %q; want empty", d.Room)
	}
}
