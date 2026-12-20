package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
)

func discardLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

// Startup sweeping must only remove host dirs whose owning process is gone —
// deleting a live process's dir breaks plugins hosted there (and parallel test
// binaries share os.TempDir()).
func TestSweepStaleHostDirsKeepsLiveOwner(t *testing.T) {
	now := time.Now().UnixNano()
	live := filepath.Join(os.TempDir(), fmt.Sprintf("doimus-host-%d-%d", os.Getpid(), now))
	dead := filepath.Join(os.TempDir(), fmt.Sprintf("doimus-host-999999999-%d", now+1))
	if err := os.MkdirAll(live, 0o700); err != nil {
		t.Fatalf("mkdir live: %v", err)
	}
	if err := os.MkdirAll(dead, 0o700); err != nil {
		t.Fatalf("mkdir dead: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(live)
		_ = os.RemoveAll(dead)
	})

	sweepStaleHostDirs(discardLog())

	if _, err := os.Stat(live); err != nil {
		t.Fatalf("live host dir was removed: %v", err)
	}
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Fatalf("dead host dir was not removed (stat err = %v)", err)
	}
}

// A plugin start only completes when the runner replies "started"; a load
// failure, early process exit, or a stuck start() must fail the wait.
func TestWaitStarted(t *testing.T) {
	newFixture := func() (*Sandbox, *Host) {
		h := &Host{exited: make(chan struct{}), log: discardLog()}
		s := NewSandbox(SandboxConfig{PluginID: "p", Log: discardLog()})
		s.setHost(h)
		return s, h
	}

	s, _ := newFixture()
	ok := true
	go s.handleMessage(incomingMessage{Type: "started", OK: &ok})
	if err := s.WaitStarted(time.Second); err != nil {
		t.Fatalf("successful start: %v", err)
	}

	s, _ = newFixture()
	failed := false
	go s.handleMessage(incomingMessage{Type: "started", OK: &failed})
	if err := s.WaitStarted(time.Second); err == nil {
		t.Fatal("load failure should fail WaitStarted")
	}

	s, h := newFixture()
	close(h.exited)
	if err := s.WaitStarted(time.Second); err == nil || !strings.Contains(err.Error(), "exited") {
		t.Fatalf("process exit: got %v; want exited error", err)
	}

	s, _ = newFixture()
	if err := s.WaitStarted(20 * time.Millisecond); err == nil || !strings.Contains(err.Error(), "did not start") {
		t.Fatalf("timeout: got %v; want did not start error", err)
	}
}

// A forwarded command keeps its send order and resolves with the plugin's
// acknowledgement, rejection, or a timeout.
func TestSendCommand(t *testing.T) {
	newFixture := func() (*Sandbox, *Host) {
		h := &Host{writeCh: make(chan []byte, 8), log: discardLog()}
		s := NewSandbox(SandboxConfig{PluginID: "p", Log: discardLog()})
		s.setHost(h)
		return s, h
	}
	readCommandID := func(t *testing.T, h *Host) string {
		t.Helper()
		select {
		case data := <-h.writeCh:
			var msg outgoingMessage
			if err := json.Unmarshal(data, &msg); err != nil {
				t.Fatalf("unmarshal outgoing: %v", err)
			}
			if msg.Type != "command" || msg.CommandID == "" {
				t.Fatalf("outgoing = %+v; want command with command_id", msg)
			}
			return msg.CommandID
		case <-time.After(time.Second):
			t.Fatal("command was not sent")
			return ""
		}
	}

	s, h := newFixture()
	ch := s.SendCommand("dev-1", "on", true, time.Second)
	id := readCommandID(t, h)
	ok := true
	s.handleMessage(incomingMessage{Type: "command_result", CommandID: id, OK: &ok})
	if err := <-ch; err != nil {
		t.Fatalf("acknowledged command failed: %v", err)
	}

	s, h = newFixture()
	ch = s.SendCommand("dev-1", "on", true, time.Second)
	id = readCommandID(t, h)
	bad := false
	s.handleMessage(incomingMessage{Type: "command_result", CommandID: id, OK: &bad, Error: "unsupported"})
	if err := <-ch; err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("rejected command: got %v; want rejection error", err)
	}

	s, _ = newFixture()
	ch = s.SendCommand("dev-1", "on", true, 40*time.Millisecond)
	if err := <-ch; err == nil || !strings.Contains(err.Error(), "did not acknowledge") {
		t.Fatalf("unacknowledged command: got %v; want timeout error", err)
	}
}

func TestHostCPUPercent_NoProcess(t *testing.T) {
	h := &Host{log: discardLog()}
	h.SampleCPU()
	if _, ok := h.CPUPercent(); ok {
		t.Fatal("a host without a process must not report a CPU sample")
	}
}

// SetValueToDeviceResult waits for the plugin acknowledgement and counts both
// accepted and rejected commands.
func TestSetValueToDeviceResult(t *testing.T) {
	store := newTestStore(t)
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if err := reg.Save(&registry.Device{
		ID: "dev-1", Name: "Switch", Type: "switch", PluginID: "plug-1",
		Capabilities: []string{"on"}, State: map[string]any{"on": false},
	}); err != nil {
		t.Fatalf("save device: %v", err)
	}
	h := &Host{writeCh: make(chan []byte, 8), log: discardLog()}
	sb := NewSandbox(SandboxConfig{PluginID: "plug-1", Log: discardLog()})
	sb.setHost(h)
	m := &Manager{
		plugins:   map[string]*Plugin{"plug-1": {ID: "plug-1", Enabled: true}},
		sandboxes: map[string]*Sandbox{"plug-1": sb},
		store:     store,
		reg:       reg,
		log:       discardLog(),
		hub:       mockHub{},
	}

	sendAndAck := func(ok bool) error {
		errCh := make(chan error, 1)
		go func() {
			errCh <- m.SetValueToDeviceResult(context.Background(), "dev-1", "on", true)
		}()
		var data []byte
		select {
		case data = <-h.writeCh:
		case <-time.After(time.Second):
			t.Fatal("command was not sent")
		}
		var msg outgoingMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if msg.Type != "command" || msg.CommandID == "" {
			t.Fatalf("outgoing = %+v; want command with id", msg)
		}
		sb.handleMessage(incomingMessage{Type: "command_result", CommandID: msg.CommandID, OK: &ok, Error: "rejected"})
		select {
		case err := <-errCh:
			return err
		case <-time.After(time.Second):
			t.Fatal("SetValueToDeviceResult did not return")
			return nil
		}
	}

	if err := sendAndAck(true); err != nil {
		t.Fatalf("acknowledged command failed: %v", err)
	}
	if err := sendAndAck(false); err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("rejected command error = %v; want rejection", err)
	}
	sent, failed, lastErr := m.CommandStats("plug-1")
	if sent != 2 || failed != 1 || !strings.Contains(lastErr, "rejected") {
		t.Fatalf("stats sent=%d failed=%d lastErr=%q; want 2/1/rejected", sent, failed, lastErr)
	}
}

// A plugin that stops sending heartbeats is treated as unresponsive and its
// failure goes through the restart path (here capped to avoid scheduling).
func TestCheckPluginLiveness(t *testing.T) {
	store := newTestStore(t)
	h := &Host{exited: make(chan struct{}), log: discardLog()}
	sb := NewSandbox(SandboxConfig{PluginID: "p1", Log: discardLog()})
	sb.setHost(h)
	h.sandbox = sb
	stale := time.Now().Add(-pluginHeartbeatTimeout - time.Minute)
	h.mu.Lock()
	h.memAt = stale
	h.mu.Unlock()

	p := &Plugin{
		ID:           "p1",
		Enabled:      true,
		Status:       "running",
		RestartCount: maxPluginRestarts,
		LastStarted:  stale,
	}
	m := &Manager{
		plugins:   map[string]*Plugin{"p1": p},
		sandboxes: map[string]*Sandbox{"p1": sb},
		store:     store,
		log:       discardLog(),
		hub:       mockHub{},
	}

	m.checkPluginLiveness()

	if p.Status != "error" || !strings.Contains(p.ErrorMessage, "unresponsive") {
		t.Fatalf("status=%q error=%q; want error mentioning unresponsive", p.Status, p.ErrorMessage)
	}
	if p.WarningCode != "plugin_restart_limit" {
		t.Fatalf("warning code = %q; want plugin_restart_limit", p.WarningCode)
	}
	if _, ok := m.sandboxes["p1"]; ok {
		t.Fatal("unresponsive sandbox was not removed")
	}
}

// Consecutive failures are counted and the automatic restart is capped with a
// surfaced warning instead of looping forever.
func TestHandlePluginFailureCapsRestarts(t *testing.T) {
	store := newTestStore(t)
	p := &Plugin{ID: "p1", Enabled: true, Status: "running", RestartCount: maxPluginRestarts}
	m := &Manager{
		plugins:   map[string]*Plugin{"p1": p},
		sandboxes: map[string]*Sandbox{"p1": NewSandbox(SandboxConfig{PluginID: "p1", Log: discardLog()})},
		store:     store,
		log:       discardLog(),
		hub:       mockHub{},
	}

	m.handlePluginFailure("p1", "boom", "crashed")

	if p.Status != "error" || !strings.Contains(p.ErrorMessage, "restart limit") {
		t.Fatalf("status=%q error=%q; want capped error", p.Status, p.ErrorMessage)
	}
	if p.WarningCode != "plugin_restart_limit" || p.WarningMsg == "" {
		t.Fatalf("warning = %q/%q; want plugin_restart_limit", p.WarningCode, p.WarningMsg)
	}
}

func TestHandlePluginFailureIncrementsRestartCount(t *testing.T) {
	store := newTestStore(t)
	p := &Plugin{ID: "p1", Enabled: false, Status: "running"}
	m := &Manager{
		plugins:   map[string]*Plugin{"p1": p},
		sandboxes: map[string]*Sandbox{"p1": NewSandbox(SandboxConfig{PluginID: "p1", Log: discardLog()})},
		store:     store,
		log:       discardLog(),
		hub:       mockHub{},
	}

	m.handlePluginFailure("p1", "boom", "crashed")

	if p.RestartCount != 1 {
		t.Fatalf("RestartCount = %d; want 1", p.RestartCount)
	}
	if p.LastCrash.IsZero() {
		t.Fatal("LastCrash was not recorded")
	}
}
