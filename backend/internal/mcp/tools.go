package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/doimus/backend/internal/registry"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// empty is the argument type of a tool that takes no input.
type empty struct{}

func (s *Service) registerTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_devices",
		Description: "List every accessory the hub knows about, optionally filtered by room or a free-text query over name, type and room.",
	}, s.listDevices)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_device",
		Description: "Get the full state and capabilities of one device by its id.",
	}, s.getDevice)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "set_device_state",
		Description: "Send a command to a device by setting state keys. Every key must be one of the device's declared capabilities - read them with get_device first.",
	}, s.setDeviceState)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_rooms",
		Description: "List the hub's rooms.",
	}, s.listRooms)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "set_room_state",
		Description: "Apply a state to every device in a room that supports those keys.",
	}, s.setRoomState)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_automations",
		Description: "List the hub's automations with their enabled state.",
	}, s.listAutomations)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "trigger_automation",
		Description: "Run an automation now, by id.",
	}, s.triggerAutomation)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_plugins",
		Description: "List the hub's installed plugins with their status and device count.",
	}, s.listPlugins)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_system_info",
		Description: "Hub system info: version, uptime, device and plugin counts, timezone.",
	}, s.getSystemInfo)
}

// text wraps a plain string result.
func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

// fail reports a tool-level error to the agent.
func fail(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
	}
}

func deviceLine(d *registry.Device) string {
	b, _ := json.Marshal(d.State)
	return fmt.Sprintf(
		"- %s [%s] id=%s\n  room: %s\n  capabilities: %v\n  state: %s",
		d.Name, d.Type, d.ID, d.Room, d.Capabilities, b,
	)
}

type listDevicesInput struct {
	Room string `json:"room,omitempty" jsonschema:"only devices in this room"`
	Q    string `json:"q,omitempty" jsonschema:"free-text search over name, type and room"`
}

func (s *Service) listDevices(_ context.Context, _ *mcp.CallToolRequest, in listDevicesInput) (*mcp.CallToolResult, any, error) {
	var lines []string
	q := strings.ToLower(in.Q)
	for _, d := range s.reg.GetAll() {
		if in.Room != "" && d.Room != in.Room {
			continue
		}
		if q != "" &&
			!strings.Contains(strings.ToLower(d.Name), q) &&
			!strings.Contains(strings.ToLower(string(d.Type)), q) &&
			!strings.Contains(strings.ToLower(d.Room), q) {
			continue
		}
		lines = append(lines, deviceLine(d))
	}
	if len(lines) == 0 {
		return text("No devices matched."), nil, nil
	}
	return text(fmt.Sprintf("%d device(s):\n\n%s", len(lines), strings.Join(lines, "\n\n"))), nil, nil
}

type getDeviceInput struct {
	ID string `json:"id" jsonschema:"device id, as returned by list_devices"`
}

func (s *Service) getDevice(_ context.Context, _ *mcp.CallToolRequest, in getDeviceInput) (*mcp.CallToolResult, any, error) {
	d, err := s.reg.GetByID(in.ID)
	if err != nil {
		return fail(err), nil, nil
	}
	return text(deviceLine(d)), nil, nil
}

type setDeviceStateInput struct {
	ID    string         `json:"id" jsonschema:"device id"`
	State map[string]any `json:"state" jsonschema:"state keys to set, e.g. {\"on\": true}"`
}

func (s *Service) setDeviceState(_ context.Context, _ *mcp.CallToolRequest, in setDeviceStateInput) (*mcp.CallToolResult, any, error) {
	d, err := s.reg.GetByID(in.ID)
	if err != nil {
		return fail(err), nil, nil
	}
	for key := range in.State {
		if !slices.Contains(d.Capabilities, key) {
			return fail(fmt.Errorf("unknown state key: %s", key)), nil, nil
		}
	}
	updated, err := s.reg.UpdateState(in.ID, in.State)
	if err != nil {
		return fail(err), nil, nil
	}
	if s.mgr != nil {
		for key, value := range in.State {
			s.mgr.SetValueToDevice(in.ID, key, value)
		}
		s.mgr.BroadcastHubDeviceState(in.ID, in.State)
	}
	if s.broadcast != nil {
		s.broadcast("device_updated", updated)
	}
	return text("Updated " + updated.Name + ":\n" + deviceLine(updated)), nil, nil
}

func (s *Service) listRooms(_ context.Context, _ *mcp.CallToolRequest, _ empty) (*mcp.CallToolResult, any, error) {
	rooms, err := s.reg.ListRooms()
	if err != nil {
		return fail(err), nil, nil
	}
	if len(rooms) == 0 {
		return text("No rooms."), nil, nil
	}
	return text(strings.Join(rooms, "\n")), nil, nil
}

type setRoomStateInput struct {
	Room  string         `json:"room" jsonschema:"room name"`
	State map[string]any `json:"state" jsonschema:"state to apply, e.g. {\"on\": false}"`
}

func (s *Service) setRoomState(_ context.Context, _ *mcp.CallToolRequest, in setRoomStateInput) (*mcp.CallToolResult, any, error) {
	updated := 0
	for _, d := range s.reg.GetAll() {
		if d.Room != in.Room {
			continue
		}
		filtered := map[string]any{}
		for k, v := range in.State {
			if slices.Contains(d.Capabilities, k) {
				filtered[k] = v
			}
		}
		if len(filtered) == 0 {
			continue
		}
		result, err := s.reg.UpdateState(d.ID, filtered)
		if err != nil {
			continue
		}
		if s.mgr != nil {
			for k, v := range filtered {
				s.mgr.SetValueToDevice(d.ID, k, v)
			}
			s.mgr.BroadcastHubDeviceState(d.ID, filtered)
		}
		if s.broadcast != nil {
			s.broadcast("device_updated", result)
		}
		updated++
	}
	return text(fmt.Sprintf("Applied %v to %s: %d device(s) updated.", in.State, in.Room, updated)), nil, nil
}

func (s *Service) listAutomations(_ context.Context, _ *mcp.CallToolRequest, _ empty) (*mcp.CallToolResult, any, error) {
	rules := s.eng.GetAll()
	if len(rules) == 0 {
		return text("No automations."), nil, nil
	}
	var out strings.Builder
	for _, r := range rules {
		suffix := ""
		if !r.Enabled {
			suffix = " (disabled)"
		}
		fmt.Fprintf(&out, "- %s id=%s%s\n", r.Name, r.ID, suffix)
	}
	return text(out.String()), nil, nil
}

type triggerAutomationInput struct {
	ID string `json:"id" jsonschema:"automation id, as returned by list_automations"`
}

func (s *Service) triggerAutomation(_ context.Context, _ *mcp.CallToolRequest, in triggerAutomationInput) (*mcp.CallToolResult, any, error) {
	if _, err := s.eng.ManualTrigger(in.ID, false); err != nil {
		return fail(err), nil, nil
	}
	return text("Triggered automation " + in.ID + "."), nil, nil
}

func (s *Service) listPlugins(_ context.Context, _ *mcp.CallToolRequest, _ empty) (*mcp.CallToolResult, any, error) {
	plugins := s.mgr.GetAll()
	if len(plugins) == 0 {
		return text("No plugins installed."), nil, nil
	}
	var out strings.Builder
	for _, p := range plugins {
		fmt.Fprintf(&out, "- %s [%s] v%s · %d device(s)\n", p.DisplayName, p.Status, p.Version, p.DeviceCount)
	}
	return text(out.String()), nil, nil
}

func (s *Service) getSystemInfo(_ context.Context, _ *mcp.CallToolRequest, _ empty) (*mcp.CallToolResult, any, error) {
	info := map[string]any{
		"version":        s.version,
		"uptime_seconds": int(time.Since(s.startTime).Seconds()),
		"device_count":   len(s.reg.GetAll()),
		"plugin_count":   len(s.mgr.GetAll()),
		"timezone":       s.eng.TimezoneName(),
	}
	b, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return fail(err), nil, nil
	}
	return text(string(b)), nil, nil
}
