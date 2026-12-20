package plugin

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/doimus/backend/internal/registry"
)

func TestSandboxHandlesMJPEGFilePayload(t *testing.T) {
	tmpDir := t.TempDir()
	payload := []byte{0xff, 0xd8, 0xff, 0xdb}
	payloadPath := filepath.Join(tmpDir, "frame.bin")
	if err := os.WriteFile(payloadPath, payload, 0600); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}

	store := NewMJPEGStore()
	s := &Sandbox{
		cfg: SandboxConfig{
			PluginID:       "plugin-1",
			Log:            slog.New(slog.DiscardHandler),
			FrameStore:     store,
			OnDevice:       func(*registry.Device) {},
			OnDeviceUpdate: func(string, map[string]any) {},
			OnLog:          func(string, string) {},
			OnCrash:        func(error) {},
		},
		tmpDir: tmpDir,
	}

	s.handleMessage(incomingMessage{Type: "mjpeg_frame", DeviceID: "device-1", CameraID: "main", JpegPath: payloadPath})

	got := store.LatestFrame("plugin-1", "device-1")
	if !bytes.Equal(got, payload) {
		t.Fatalf("LatestFrame = %v; want %v", got, payload)
	}
	if _, err := os.Stat(payloadPath); !os.IsNotExist(err) {
		t.Fatalf("payload file should be removed, stat err = %v", err)
	}
}

// newLogSandbox returns a struct-literal Sandbox (the construction path tests
// use) with every forwarded log line captured.
func newLogSandbox() (*Sandbox, *[]string) {
	var lines []string
	s := &Sandbox{
		cfg: SandboxConfig{
			PluginID: "plugin-1",
			Log:      slog.New(slog.DiscardHandler),
			OnLog: func(level, message string) {
				lines = append(lines, level+": "+message)
			},
		},
	}
	return s, &lines
}

// A plugin stuck in a retry loop used to write the same error several times a
// second. Identical lines are now forwarded once per window.
func TestSandboxThrottlesRepeatedPluginLogs(t *testing.T) {
	s, lines := newLogSandbox()

	for i := 0; i < 25; i++ {
		s.handleMessage(incomingMessage{Type: "log", Level: "error", Message: "Get MQTT config error"})
	}

	if len(*lines) != 1 {
		t.Fatalf("forwarded %d lines; want 1 (%v)", len(*lines), *lines)
	}
}

// Distinct messages must not be swallowed — throttling keys on the message.
func TestSandboxDoesNotThrottleDistinctLogs(t *testing.T) {
	s, lines := newLogSandbox()

	s.handleMessage(incomingMessage{Type: "log", Level: "error", Message: "error A"})
	s.handleMessage(incomingMessage{Type: "log", Level: "error", Message: "error B"})
	s.handleMessage(incomingMessage{Type: "log", Level: "warn", Message: "error A"})

	if len(*lines) != 3 {
		t.Fatalf("forwarded %d lines; want 3 (%v)", len(*lines), *lines)
	}
}

// Once the window elapses the line is emitted again, annotated with how many
// repeats were swallowed, so the operator can tell it is still happening.
func TestSandboxReemitsAfterWindowWithSuppressedCount(t *testing.T) {
	s, lines := newLogSandbox()

	s.handleMessage(incomingMessage{Type: "log", Level: "error", Message: "flapping"})
	for i := 0; i < 3; i++ {
		s.handleMessage(incomingMessage{Type: "log", Level: "error", Message: "flapping"})
	}

	// Pretend the window has passed without waiting for it.
	entry := s.logDedup.seen["error|flapping"]
	if entry.suppressed != 3 {
		t.Fatalf("suppressed = %d; want 3", entry.suppressed)
	}
	entry.lastEmit = entry.lastEmit.Add(-2 * logDedupWindow)

	s.handleMessage(incomingMessage{Type: "log", Level: "error", Message: "flapping"})

	if len(*lines) != 2 {
		t.Fatalf("forwarded %d lines; want 2 (%v)", len(*lines), *lines)
	}
	if !strings.Contains((*lines)[1], "suppressed 3") {
		t.Errorf("re-emitted line should report the suppressed count, got %q", (*lines)[1])
	}
}

// The dedupe map is bounded so a plugin emitting unique messages cannot grow it
// without limit.
func TestSandboxLogSeenIsBounded(t *testing.T) {
	s, _ := newLogSandbox()

	for i := 0; i < logDedupMaxEntries*3; i++ {
		s.handleMessage(incomingMessage{
			Type:    "log",
			Level:   "info",
			Message: fmt.Sprintf("unique message %d", i),
		})
	}

	if len(s.logDedup.seen) > logDedupMaxEntries {
		t.Fatalf("logSeen grew to %d entries; want <= %d", len(s.logDedup.seen), logDedupMaxEntries)
	}
}

// A struct-literal Sandbox must not panic on the log path: the lazily derived
// logger and the dedupe map are both created on first use.
func TestSandboxLogPathSafeOnZeroValueFields(t *testing.T) {
	s := &Sandbox{cfg: SandboxConfig{PluginID: "p", OnLog: func(string, string) {}}}

	s.handleMessage(incomingMessage{Type: "log", Level: "error", Message: "boom"})
	s.handleMessage(incomingMessage{Type: "error", Message: "boom"})

	if s.logDedup.seen == nil {
		t.Fatal("logDedup was not initialised")
	}
	if s.pluginLog == nil {
		t.Fatal("pluginLog was not initialised")
	}
}

func TestSandboxHandlesImageFilePayload(t *testing.T) {
	tmpDir := t.TempDir()
	payload := []byte("png")
	payloadPath := filepath.Join(tmpDir, "image.bin")
	if err := os.WriteFile(payloadPath, payload, 0600); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}

	store := NewImageStore("")
	s := &Sandbox{
		cfg: SandboxConfig{
			PluginID:       "plugin-1",
			Log:            slog.New(slog.DiscardHandler),
			ImageStore:     store,
			OnDevice:       func(*registry.Device) {},
			OnDeviceUpdate: func(string, map[string]any) {},
			OnLog:          func(string, string) {},
			OnCrash:        func(error) {},
		},
		tmpDir: tmpDir,
	}

	s.handleMessage(incomingMessage{
		Type:      "image",
		DeviceID:  "device-1",
		ImageKey:  "icon",
		ImageMime: "image/png",
		ImagePath: payloadPath,
	})

	got, mime := store.LatestImage("plugin-1", "device-1", "icon")
	if !bytes.Equal(got, payload) {
		t.Fatalf("LatestImage data = %v; want %v", got, payload)
	}
	if mime != "image/png" {
		t.Fatalf("LatestImage mime = %q; want image/png", mime)
	}
	if _, err := os.Stat(payloadPath); !os.IsNotExist(err) {
		t.Fatalf("payload file should be removed, stat err = %v", err)
	}
}

func TestSandboxRejectsPayloadFileOutsideTempDir(t *testing.T) {
	tmpDir := t.TempDir()
	outsideDir := t.TempDir()
	payloadPath := filepath.Join(outsideDir, "frame.bin")
	if err := os.WriteFile(payloadPath, []byte{1, 2, 3}, 0600); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}

	store := NewMJPEGStore()
	s := &Sandbox{
		cfg: SandboxConfig{
			PluginID:       "plugin-1",
			Log:            slog.New(slog.DiscardHandler),
			FrameStore:     store,
			OnDevice:       func(*registry.Device) {},
			OnDeviceUpdate: func(string, map[string]any) {},
			OnLog:          func(string, string) {},
			OnCrash:        func(error) {},
		},
		tmpDir: tmpDir,
	}

	s.handleMessage(incomingMessage{Type: "mjpeg_frame", DeviceID: "device-1", CameraID: "main", JpegPath: payloadPath})

	if got := store.LatestFrame("plugin-1", "device-1"); got != nil {
		t.Fatalf("LatestFrame = %v; want nil", got)
	}
}

// A sandbox that is not attached to a host cannot send, and says so rather than
// panicking.
func TestSandboxSendWithoutHostReturnsError(t *testing.T) {
	s := &Sandbox{cfg: SandboxConfig{PluginID: "plugin-1", Log: slog.New(slog.DiscardHandler)}}

	if err := s.send(outgoingMessage{Type: "stop"}); err == nil {
		t.Fatalf("send without a host = nil; want error")
	}
}

// The relay paths (device events) must survive a plugin that has stopped, where
// there is no host to deliver to.
func TestSandboxRelayAfterStopDoNotPanic(t *testing.T) {
	s := &Sandbox{cfg: SandboxConfig{PluginID: "plugin-1", Log: slog.New(slog.DiscardHandler)}}
	s.Stop()

	s.SendDeviceEvent(&registry.Device{ID: "device-1"}, "other-plugin", map[string]any{"on": true})
}
