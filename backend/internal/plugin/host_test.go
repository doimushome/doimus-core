package plugin

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

// logCapture is the slog counterpart of zap's observer: it records every log
// record the handler accepts so a test can assert on how many were emitted.
type logCapture struct {
	mu    sync.Mutex
	level slog.Level
	recs  []slog.Record
}

func newLogCapture(level slog.Level) *logCapture {
	return &logCapture{level: level}
}

func (c *logCapture) Enabled(_ context.Context, l slog.Level) bool { return l >= c.level }

func (c *logCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recs = append(c.recs, r.Clone())
	return nil
}

func (c *logCapture) WithAttrs(_ []slog.Attr) slog.Handler { return c }
func (c *logCapture) WithGroup(_ string) slog.Handler      { return c }

// Len reports how many records were captured.
func (c *logCapture) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.recs)
}

func newTestHost(log *slog.Logger) *Host {
	return &Host{log: log}
}

// attachTestSandbox wires a member into a host without spawning a process, the
// way the sandbox tests build their fixtures.
func attachTestSandbox(h *Host, id string, onDeviceUpdate func(string, map[string]any)) *Sandbox {
	sb := &Sandbox{cfg: SandboxConfig{PluginID: id, Log: slog.New(slog.DiscardHandler), OnDeviceUpdate: onDeviceUpdate}}
	sb.setHost(h)
	h.sandbox = sb
	return sb
}

// A message must be delivered to the plugin it names, not to another host.
func TestHostRoutesMessagesByPluginID(t *testing.T) {
	h := newTestHost(slog.New(slog.DiscardHandler))

	got := make(chan string, 1)
	attachTestSandbox(h, "a", func(id string, _ map[string]any) { got <- id })

	h.route(incomingMessage{Type: "device_update", PluginID: "a", DeviceID: "d1", State: map[string]any{"on": true}})

	if id := <-got; id != "d1" {
		t.Fatalf("plugin a got device %q; want d1", id)
	}
}

// A message naming a plugin that is not attached must be dropped.
func TestHostRouteUnknownPluginDropped(t *testing.T) {
	logs := newLogCapture(slog.LevelWarn)
	h := newTestHost(slog.New(logs))
	attachTestSandbox(h, "a", func(string, map[string]any) {})

	h.route(incomingMessage{Type: "device_update", PluginID: "ghost", DeviceID: "d1"})

	if logs.Len() == 0 {
		t.Fatal("expected a warning for a message naming an unknown plugin")
	}
}

// Detaching the plugin stops the process, and a repeated detach must not panic.
func TestHostDetachStopsTheProcess(t *testing.T) {
	h := newTestHost(slog.New(slog.DiscardHandler))
	attachTestSandbox(h, "a", nil)

	h.Detach("a")
	if !h.IsStopped() {
		t.Fatal("host should stop when its plugin leaves")
	}
	if h.member("a") != nil {
		t.Fatal("plugin a should be detached")
	}

	h.Detach("a") // must not panic
}

// stderr is deduped: a plugin printing the same line forever must not flood the
// hub log.
func TestHostStderrIsDeduped(t *testing.T) {
	logs := newLogCapture(slog.LevelDebug)
	h := newTestHost(slog.New(logs))

	h.stderrLoop(strings.NewReader("boom\nboom\nboom\nother\n"))

	if logs.Len() != 2 {
		t.Fatalf("forwarded %d stderr lines; want 2", logs.Len())
	}
}

// A message beyond the size cap is discarded, not fatal: the loop must keep
// reading, otherwise one bad writer silently blinds the hub to every plugin
// sharing the process until a restart.
func TestHostReadLoopRecoversFromOversizedLine(t *testing.T) {
	logs := newLogCapture(slog.LevelWarn)
	h := newTestHost(slog.New(logs))

	got := make(chan string, 1)
	attachTestSandbox(h, "a", func(id string, _ map[string]any) { got <- id })

	oversized := strings.Repeat("x", maxHostLineBytes+1024)
	valid := `{"type":"device_update","plugin_id":"a","device_id":"d1","state":{"on":true}}`
	h.readLoop(strings.NewReader(oversized + "\n" + valid + "\n"))

	select {
	case id := <-got:
		if id != "d1" {
			t.Fatalf("routed device %q; want d1", id)
		}
	default:
		t.Fatal("read loop did not continue past the oversized message")
	}
	if logs.Len() == 0 {
		t.Fatal("expected a warning for the oversized message")
	}
}

// A shutdown closes the pipe, which surfaces as a read error. That close is
// expected, so a stopped host must not log it.
func TestHostReadLoopQuietOnShutdown(t *testing.T) {
	logs := newLogCapture(slog.LevelWarn)
	h := newTestHost(slog.New(logs))
	h.stopped = true

	h.readLoop(strings.NewReader(strings.Repeat("x", maxHostLineBytes+1024) + "\n"))

	if logs.Len() != 0 {
		t.Fatalf("stopped host logged %d message(s); want 0", logs.Len())
	}
}

// The memory heartbeat names no plugin, so it must be recorded on the host
// rather than routed (which would warn about an unknown plugin).
func TestHostRecordsMemSampleWithoutRouting(t *testing.T) {
	logs := newLogCapture(slog.LevelWarn)
	h := newTestHost(slog.New(logs))

	h.readLoop(strings.NewReader(`{"type":"mem","plugin_id":"","rss":123,"heap_used":45,"heap_total":67,"external":89,"array_buffers":90}` + "\n"))

	rss, heapUsed, heapTotal, external, arrayBuffers, at := h.MemSample()
	if rss != 123 || heapUsed != 45 || heapTotal != 67 || external != 89 || arrayBuffers != 90 || at.IsZero() {
		t.Fatalf("mem sample not recorded: rss=%d heapUsed=%d heapTotal=%d external=%d arrayBuffers=%d at=%v", rss, heapUsed, heapTotal, external, arrayBuffers, at)
	}
	if logs.Len() != 0 {
		t.Fatalf("mem heartbeat produced %d log message(s); want 0", logs.Len())
	}
}

func TestHostNodeArgsIncludeConfiguredMemoryFlags(t *testing.T) {
	h := newHost(SandboxConfig{
		NodePath:            "node",
		NodeHeapMB:          100,
		NodeSemiSpaceMB:     2,
		NodeOptimizeForSize: true,
		Log:                 slog.New(slog.DiscardHandler),
	})
	args := strings.Join(h.nodeArgs(), " ")
	for _, want := range []string{"--max-old-space-size=100", "--max-semi-space-size=2", "--optimize-for-size", "--preserve-symlinks"} {
		if !strings.Contains(args, want) {
			t.Fatalf("node args %q missing %q", args, want)
		}
	}

	// Zero/false disable the two optional flags but keep the base heap cap.
	plain := newHost(SandboxConfig{NodePath: "node", Log: slog.New(slog.DiscardHandler)})
	plainArgs := strings.Join(plain.nodeArgs(), " ")
	if !strings.Contains(plainArgs, "--max-old-space-size=100") {
		t.Fatalf("default node args %q missing heap cap", plainArgs)
	}
	if strings.Contains(plainArgs, "--max-semi-space-size") || strings.Contains(plainArgs, "--optimize-for-size") {
		t.Fatalf("disabled memory flags should be omitted: %q", plainArgs)
	}
}
