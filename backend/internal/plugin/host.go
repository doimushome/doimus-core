package plugin

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"
)

// Host owns the Node process that runs one plugin. Sandbox is the per-plugin
// view onto it: the process, the sandbox and the plugin have a 1:1 relation,
// so a crash takes down exactly one plugin and NodeHeapMB caps that plugin.
type Host struct {
	mu         sync.Mutex
	sandbox    *Sandbox
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	writeCh    chan []byte
	tmpDir     string
	runnerPath string
	stopped    bool
	// exited is closed when the Node process exits, so startup waits do not
	// hang until their timeout when the process dies early.
	exited chan struct{}

	nodePath            string
	nodeHeapMB          int
	nodeSemiSpaceMB     int
	nodeOptimizeForSize bool
	installDir          string
	dataDir             string // per-plugin writable dir; also the child's working dir
	credential          *syscall.Credential
	log                 *slog.Logger

	// memRSS/memHeapUsed hold the most recent sample the runner reported for
	// this process (the "mem" message). Zero until the first sample.
	memRSS          uint64
	memHeapUsed     uint64
	memHeapTotal    uint64
	memExternal     uint64
	memArrayBuffers uint64
	memAt           time.Time

	// cpu sampling (Linux): previous reading and the latest computed percent.
	cpuAt    time.Time
	cpuTicks uint64
	cpuPct   float64
	cpuHas   bool

	// isolationWarning is replayed to the plugin as it attaches, so a plugin
	// started after an earlier run still learns the sandbox is reduced.
	isolationWarning string

	// stderrDedup throttles repeated process stderr lines. stderr cannot be
	// attributed to the plugin, so it is deduped per host rather than per
	// message.
	stderrDedup logDedup
}

// newHost builds a Host from a plugin's sandbox config: the process settings
// (node path, heap cap, flags, install dir, logger) belong to that plugin.
func newHost(cfg SandboxConfig) *Host {
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Host{
		nodePath:            cfg.NodePath,
		nodeHeapMB:          cfg.NodeHeapMB,
		nodeSemiSpaceMB:     cfg.NodeSemiSpaceMB,
		nodeOptimizeForSize: cfg.NodeOptimizeForSize,
		installDir:          cfg.InstallDir,
		dataDir:             cfg.DataDir,
		credential:          currentPluginCredential(),
		exited:              make(chan struct{}),
		log:                 log,
	}
}

// Exited returns a channel closed when the child process exits.
func (h *Host) Exited() <-chan struct{} {
	return h.exited
}

// IsStopped reports whether the process has been shut down.
func (h *Host) IsStopped() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stopped
}

// setMemSample records the latest memory reading the runner reported for this
// process.
func (h *Host) setMemSample(rss, heapUsed, heapTotal, external, arrayBuffers uint64) {
	h.mu.Lock()
	h.memRSS, h.memHeapUsed = rss, heapUsed
	h.memHeapTotal, h.memExternal, h.memArrayBuffers = heapTotal, external, arrayBuffers
	h.memAt = time.Now()
	h.mu.Unlock()
}

// MemSample returns the latest memory reading for this process and when it was
// taken. at is the zero time until the first sample arrives.
func (h *Host) MemSample() (rss, heapUsed, heapTotal, external, arrayBuffers uint64, at time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.memRSS, h.memHeapUsed, h.memHeapTotal, h.memExternal, h.memArrayBuffers, h.memAt
}

// SampleCPU updates the per-process CPU percentage from /proc. It is called by
// the manager's periodic monitor (every 30s); a no-op where /proc is
// unavailable or until two samples exist.
func (h *Host) SampleCPU() {
	if h.cmd == nil || h.cmd.Process == nil {
		return
	}
	ticks, ok := readProcCPUTicks(h.cmd.Process.Pid)
	if !ok {
		return
	}
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.cpuAt.IsZero() {
		dt := now.Sub(h.cpuAt).Seconds()
		if dt > 0 && ticks >= h.cpuTicks {
			// Linux USER_HZ is 100 ticks per second.
			pct := (float64(ticks-h.cpuTicks) / 100.0) / dt * 100.0
			if pct < 0 {
				pct = 0
			}
			h.cpuPct = pct
			h.cpuHas = true
		}
	}
	h.cpuAt = now
	h.cpuTicks = ticks
}

// CPUPercent returns the last sampled CPU percentage for this process, and
// whether a sample exists yet.
func (h *Host) CPUPercent() (float64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cpuPct, h.cpuHas
}

// Start writes the runner and launches the Node process.
func (h *Host) Start() error {
	tmpDir := filepath.Join(os.TempDir(), fmt.Sprintf("doimus-host-%d-%d", os.Getpid(), time.Now().UnixNano()))
	if err := os.MkdirAll(tmpDir, 0700); err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	h.tmpDir = tmpDir
	if h.credential != nil {
		// The plugin user reaches the transfer dir through the hub's group;
		// setgid makes files it writes inherit that group.
		_ = os.Chmod(tmpDir, 0o770|os.ModeSetgid)
	}

	f, err := os.CreateTemp(tmpDir, "runner-*.js")
	if err != nil {
		return fmt.Errorf("create runner.js: %w", err)
	}
	runnerPath := f.Name()
	if _, err := f.Write(runnerJSNative); err != nil {
		f.Close()
		return fmt.Errorf("write runner.js: %w", err)
	}
	f.Close()
	_ = os.Chmod(runnerPath, 0o644)
	h.runnerPath = runnerPath

	// Preferred isolation is uid separation (doimus-plugins), which works in
	// Docker without CAP_SYS_ADMIN and keeps the hub's 0600 files — config.yaml
	// with the hub secrets, doimus.db, pairing-pin.txt — unreadable to plugins.
	// When that is unavailable, fall back to Linux PID/mount namespaces, then
	// to running with the hub's own permissions. The outcome is surfaced to the
	// plugin rather than only logged.
	started := false
	if h.credential != nil {
		err = h.startNode(h.credential, false)
		if err == nil {
			started = true
		} else if isPermissionError(err) {
			h.log.Warn("plugin uid isolation unavailable, retrying without it", "error", err)
			h.isolationWarning = "Plugin filesystem isolation is unavailable; plugins run with the hub's user permissions."
		} else {
			return fmt.Errorf("start node: %w", err)
		}
	}
	if !started {
		if runtime.GOOS == "linux" {
			err = h.startNode(nil, true)
			if err != nil && isPermissionError(err) {
				h.log.Warn("plugin sandbox isolation not available (CAP_SYS_ADMIN missing), starting without namespaces")
				h.isolationWarning = "Plugin sandbox isolation is unavailable (CAP_SYS_ADMIN missing and no dedicated plugin user); the plugin runs with the hub's user permissions."
				err = h.startNode(nil, false)
			}
			if err != nil {
				return fmt.Errorf("start node: %w", err)
			}
		} else {
			h.isolationWarning = "Plugin process isolation is not available on this platform; the plugin runs unsandboxed."
			if err := h.startNode(nil, false); err != nil {
				return fmt.Errorf("start node: %w", err)
			}
		}
	}

	h.writeCh = make(chan []byte, hostWriteBuffer)
	go h.writePump()
	return nil
}

// isPermissionError reports whether a process start failed because the kernel
// refused a credential/namespace change (EPERM/EACCES), as opposed to a real
// spawn failure.
func isPermissionError(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES)
}

// nodeArgs builds the argument list for the Node runner process, including the
// configured V8 memory flags.
func (h *Host) nodeArgs() []string {
	heapMB := h.nodeHeapMB
	if heapMB <= 0 {
		heapMB = defaultNodeHeapMB
	}
	args := []string{fmt.Sprintf("--max-old-space-size=%d", heapMB)}
	if h.nodeSemiSpaceMB > 0 {
		args = append(args, fmt.Sprintf("--max-semi-space-size=%d", h.nodeSemiSpaceMB))
	}
	if h.nodeOptimizeForSize {
		args = append(args, "--optimize-for-size")
	}
	return append(args,
		// A local plugin's source is symlinked to the host's repo while its
		// dependency tree is installed in the container's own directory. Node
		// resolves a require from the REAL path of the file that asks, so
		// without this the plugin would resolve its dependencies against the
		// HOST's node_modules — and an npm install or a repo recreate over
		// there would take the running plugin down.
		"--preserve-symlinks",
		h.runnerPath,
		h.installDir,
		h.tmpDir,
	)
}

// startNode creates and starts the Node.js process, optionally with a different
// credential and/or namespace isolation.
func (h *Host) startNode(cred *syscall.Credential, namespaces bool) error {
	cmd := exec.Command(h.nodePath, h.nodeArgs()...)
	// Never inherit the hub's environment: it carries DOIMUS_* switches and
	// paths the plugin has no business seeing. The plugin gets its own writable
	// state directory as both HOME and DOIMUS_DATA, and starts there.
	cmd.Env = sandboxEnv(h.dataDir)
	if h.dataDir != "" {
		cmd.Dir = h.dataDir
	}

	if namespaces {
		cmd.SysProcAttr = sandboxSysProcAttr()
	}
	if cred != nil {
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.Credential = cred
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return fmt.Errorf("stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return err
	}
	h.cmd = cmd
	h.stdin = stdin

	go h.readLoop(stdout)
	go h.stderrLoop(stderr)
	go h.waitLoop()
	return nil
}

// Add attaches a plugin to this host and starts it in the process.
func (h *Host) Add(sb *Sandbox) error {
	sb.tmpDir = h.tmpDir
	sb.setHost(h)

	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		sb.setHost(nil)
		return fmt.Errorf("host is stopped")
	}
	h.sandbox = sb
	h.mu.Unlock()

	// Report the isolation outcome so a stale persisted warning from a previous
	// (unsandboxed) run is cleared once isolation succeeds.
	if h.isolationWarning != "" {
		sb.warn("sandbox_isolation_unavailable", h.isolationWarning)
	} else {
		sb.warn("", "")
	}

	return h.send(sb.cfg.PluginID, outgoingMessage{
		Type:        "start",
		Package:     sb.cfg.PackageName,
		Config:      sb.cfg.Config,
		Permissions: sb.cfg.Permissions,
	})
}

// Detach removes the plugin from this host and shuts the process down, which
// serves that plugin alone.
func (h *Host) Detach(pluginID string) {
	h.mu.Lock()
	sb := h.sandbox
	if sb == nil || sb.cfg.PluginID != pluginID {
		h.mu.Unlock()
		return
	}
	h.sandbox = nil
	h.mu.Unlock()

	sb.setHost(nil)
	_ = h.send(pluginID, outgoingMessage{Type: "stop"})
	h.Stop()
}

// Stop shuts the process down. Safe to call more than once.
func (h *Host) Stop() {
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()

	// Ask the plugins to stop while the channel is still open.
	_ = h.send("", outgoingMessage{Type: "stop"})

	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return
	}
	h.stopped = true
	sb := h.sandbox
	h.sandbox = nil
	writeCh := h.writeCh
	h.writeCh = nil
	h.mu.Unlock()

	if writeCh != nil {
		close(writeCh)
	}
	if h.cmd != nil && h.cmd.Process != nil {
		_ = h.cmd.Process.Kill()
	}
	if h.tmpDir != "" {
		_ = os.RemoveAll(h.tmpDir)
	}
	if sb != nil {
		sb.setHost(nil)
	}
}

// send marshals a message for one plugin (or the whole host when pluginID is
// empty) and hands it to the write pump.
func (h *Host) send(pluginID string, msg outgoingMessage) error {
	msg.PluginID = pluginID
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return h.enqueueBytes(data)
}

func (h *Host) enqueueBytes(data []byte) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped || h.writeCh == nil {
		return fmt.Errorf("host stopped")
	}
	select {
	case h.writeCh <- data:
		return nil
	default:
		return fmt.Errorf("host write channel full (%d)", hostWriteBuffer)
	}
}

func (h *Host) writePump() {
	for data := range h.writeCh {
		h.mu.Lock()
		stdin := h.stdin
		h.mu.Unlock()
		if stdin != nil {
			if _, err := fmt.Fprintf(stdin, "%s\n", data); err != nil {
				h.log.Debug("sandbox stdin write error", "error", err)
			}
		}
	}
}

// route delivers one message to the plugin it names. A message naming an
// unknown plugin (e.g. after the plugin was detached) is dropped with a log line.
func (h *Host) route(msg incomingMessage) {
	sb := h.member(msg.PluginID)
	if sb == nil {
		// An error with no plugin_id is how the runner reports an uncaught
		// exception, which also exits the process. It cannot know which plugin
		// it was running, but dropping it would hide the only evidence of why
		// the process died — so surface it on the host instead.
		if msg.Type == "error" && msg.Message != "" {
			h.log.Error("plugin host error",
				"plugin_id", msg.PluginID,
				"message", msg.Message,
			)
			return
		}
		h.log.Warn("sandbox message for unknown plugin dropped",
			"plugin_id", msg.PluginID,
			"type", msg.Type,
		)
		return
	}
	sb.handleMessage(msg)
}

// member returns the plugin attached to this host, if it is the one named.
func (h *Host) member(pluginID string) *Sandbox {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sandbox == nil || h.sandbox.cfg.PluginID != pluginID {
		return nil
	}
	return h.sandbox
}

// readLoop reads newline-delimited JSON from the process and routes each message
// to the plugin it names.
func (h *Host) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, oversized, err := readHostLine(br)
		if oversized && !h.IsStopped() {
			// Discarding one oversized message keeps the loop alive; the old
			// scanner cap ended it instead.
			h.log.Warn("sandbox message dropped: exceeds max size",
				"max_bytes", maxHostLineBytes,
			)
		}
		if len(line) > 0 {
			var msg incomingMessage
			if uerr := json.Unmarshal(line, &msg); uerr != nil {
				// SEC-08: parse errors at DEBUG only — raw payload may contain secrets.
				h.log.Debug("sandbox parse error", "error", uerr)
			} else if msg.Type == "mem" {
				h.setMemSample(msg.RSS, msg.HeapUsed, msg.HeapTotal, msg.External, msg.ArrayBuffers)
			} else {
				h.route(msg)
			}
		}
		if err != nil {
			// EOF is how a process exit surfaces and is handled by waitLoop; a
			// shutdown we initiated closes the pipe and lands here as "file
			// already closed". Only an unexpected read error is worth logging.
			if err != io.EOF && !h.IsStopped() {
				h.log.Error("sandbox stdout read loop ended", "error", err)
			}
			return
		}
	}
}

// maxHostLineBytes caps a single newline-delimited message from a plugin. The
// messages are small (device/state/log/mem); the bound stops a runaway or
// corrupt writer from consuming unbounded hub memory.
const maxHostLineBytes = 4 << 20

// hostWriteBuffer is how many outbound messages a host may queue before sends
// are rejected. A slow or wedged plugin must not block the manager.
const hostWriteBuffer = 256

// readHostLine reads one newline-delimited line, up to maxHostLineBytes. A line
// that exceeds the cap is discarded and reported with oversized=true so the
// caller can warn and keep reading — one bad message must not blind the hub to
// its plugin.
func readHostLine(br *bufio.Reader) (line []byte, oversized bool, err error) {
	for {
		chunk, rerr := br.ReadSlice('\n')
		if !oversized {
			if len(line)+len(chunk) > maxHostLineBytes {
				oversized = true
				line = nil
			} else {
				line = append(line, chunk...)
			}
		}
		switch {
		case rerr == bufio.ErrBufferFull:
			continue
		case rerr == nil:
			if oversized {
				return nil, true, nil
			}
			return bytes.TrimRight(line, "\r\n"), false, nil
		case rerr == io.EOF:
			if oversized {
				return nil, true, nil
			}
			if len(line) > 0 {
				return bytes.TrimRight(line, "\r\n"), false, nil
			}
			return nil, false, io.EOF
		default:
			return nil, oversized, rerr
		}
	}
}

// stderrLoop forwards process stderr, deduped. stderr cannot be attributed to
// one plugin, so it goes to the hub log rather than to a plugin's log stream.
func (h *Host) stderrLoop(r io.Reader) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		message, emit := h.stderrDedup.shouldEmit("stderr|"+line, line)
		if !emit {
			continue
		}
		h.log.Debug("sandbox stderr", "line", message)
	}
}

func (h *Host) waitLoop() {
	err := h.cmd.Wait()
	h.mu.Lock()
	wasStopped := h.stopped
	sb := h.sandbox
	exited := h.exited
	h.mu.Unlock()
	if exited != nil {
		close(exited)
	}

	if wasStopped {
		return // intentional stop; do not trigger OnCrash.
	}
	if isTerminationSignal(err) {
		// SIGINT/SIGTERM on the child means the host or process group is being
		// stopped (dev hot reload, container/service stop), not a plugin crash.
		h.log.Debug("plugin process terminated by signal", "error", err)
		return
	}

	if err == nil {
		err = fmt.Errorf("plugin process exited unexpectedly")
	}
	if sb != nil {
		h.crash(sb, err)
	}
}

// isTerminationSignal reports whether the process exited because it received
// SIGINT/SIGTERM/SIGHUP — the signals a supervisor sends to stop a process
// group — as opposed to crashing or exiting on its own.
func isTerminationSignal(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() {
		return false
	}
	switch ws.Signal() {
	case syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP:
		return true
	}
	return false
}

// crash reports a process exit to the plugin, recovering from a panic in the
// callback chain so one bad handler cannot take the host down.
func (h *Host) crash(sb *Sandbox, err error) {
	defer func() {
		if r := recover(); r != nil {
			h.log.Error("panic in sandbox OnCrash callback", "panic", r)
		}
	}()
	if sb.cfg.OnCrash != nil {
		sb.cfg.OnCrash(err)
	}
}
