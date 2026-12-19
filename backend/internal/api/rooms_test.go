package api

import (
	"net/http"
	"testing"
)

// ─── Rooms ────────────────────────────────────────────────────────────────────

func TestUpdateDeviceMeta_RoomRecordsRoom(t *testing.T) {
	reg := newTestRegistry(t)
	app := deviceApp(reg, newTestHub(t))
	seedDevice(t, reg, "dev-1", "Lamp", "")

	resp := doRequest(t, app, http.MethodPatch, "/devices/dev-1",
		map[string]any{"room": "Kitchen"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	body := decodeBody(t, doRequest(t, app, http.MethodGet, "/rooms", nil))
	if data := body["data"].([]any); len(data) != 1 || data[0] != "Kitchen" {
		t.Fatalf("rooms = %v; want [Kitchen] after assign", data)
	}

	// The room was assigned from the app, which makes it explicit: it stays
	// listed after the device is unassigned instead of vanishing with it.
	doRequest(t, app, http.MethodPatch, "/devices/dev-1", map[string]any{"room": ""})
	body = decodeBody(t, doRequest(t, app, http.MethodGet, "/rooms", nil))
	if data := body["data"].([]any); len(data) != 1 || data[0] != "Kitchen" {
		t.Fatalf("rooms = %v; want [Kitchen] kept after unassign", data)
	}
}

func TestGetRooms_ListsDeviceRooms(t *testing.T) {
	reg := newTestRegistry(t)
	app := deviceApp(reg, newTestHub(t))
	seedDevice(t, reg, "d1", "Lamp", "Living Room")
	seedDevice(t, reg, "d2", "Ceiling", "Living Room")
	seedDevice(t, reg, "d3", "Bed Lamp", "Bedroom")

	resp := doRequest(t, app, http.MethodGet, "/rooms", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data, ok := body["data"].([]any)
	if !ok {
		t.Fatalf("expected data array, got %T", body["data"])
	}
	if len(data) != 2 {
		t.Fatalf("rooms = %v; want 2 entries", data)
	}
	if data[0] != "Bedroom" || data[1] != "Living Room" {
		t.Fatalf("rooms = %v; want [Bedroom Living Room]", data)
	}
}

func TestCreateRoom_ExplicitRoomSurvivesEmpty(t *testing.T) {
	reg := newTestRegistry(t)
	app := deviceApp(reg, newTestHub(t))

	resp := doRequest(t, app, http.MethodPost, "/rooms", map[string]any{"name": "Studio"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	body := decodeBody(t, doRequest(t, app, http.MethodGet, "/rooms", nil))
	data := body["data"].([]any)
	if len(data) != 1 || data[0] != "Studio" {
		t.Fatalf("rooms = %v; want [Studio] with no devices", data)
	}
}

func TestCreateRoom_RejectsEmptyName(t *testing.T) {
	reg := newTestRegistry(t)
	app := deviceApp(reg, newTestHub(t))

	resp := doRequest(t, app, http.MethodPost, "/rooms", map[string]any{"name": "   "})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status: got %d want 400", resp.StatusCode)
	}
}

func TestRenameRoom_MovesDevicesAndRoom(t *testing.T) {
	reg := newTestRegistry(t)
	app := deviceApp(reg, newTestHub(t))
	seedDevice(t, reg, "d1", "Lamp", "Kitchen")
	seedDevice(t, reg, "d2", "Oven", "Kitchen")

	resp := doRequest(t, app, http.MethodPatch, "/rooms/Kitchen",
		map[string]any{"name": "Cucina"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	for _, id := range []string{"d1", "d2"} {
		d, err := reg.GetByID(id)
		if err != nil {
			t.Fatalf("GetByID(%s): %v", id, err)
		}
		if d.Room != "Cucina" {
			t.Fatalf("%s room = %q; want Cucina", id, d.Room)
		}
	}

	body := decodeBody(t, doRequest(t, app, http.MethodGet, "/rooms", nil))
	data := body["data"].([]any)
	if len(data) != 1 || data[0] != "Cucina" {
		t.Fatalf("rooms = %v; want [Cucina]", data)
	}
}

func TestDeleteRoom_UnassignsDevices(t *testing.T) {
	reg := newTestRegistry(t)
	app := deviceApp(reg, newTestHub(t))
	seedDevice(t, reg, "d1", "Lamp", "Kitchen")

	resp := doRequest(t, app, http.MethodDelete, "/rooms/Kitchen", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	d, err := reg.GetByID("d1")
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if d.Room != "" {
		t.Fatalf("room = %q; want empty after delete", d.Room)
	}

	body := decodeBody(t, doRequest(t, app, http.MethodGet, "/rooms", nil))
	data := body["data"].([]any)
	if len(data) != 0 {
		t.Fatalf("rooms = %v; want none", data)
	}
}

func TestAssignRoom_EmptyUnassigns(t *testing.T) {
	reg := newTestRegistry(t)
	app := deviceApp(reg, newTestHub(t))
	seedDevice(t, reg, "d1", "Lamp", "Kitchen")

	resp := doRequest(t, app, http.MethodPatch, "/devices/d1",
		map[string]any{"room": ""})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}

	d, err := reg.GetByID("d1")
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if d.Room != "" {
		t.Fatalf("room = %q; want empty", d.Room)
	}
}
