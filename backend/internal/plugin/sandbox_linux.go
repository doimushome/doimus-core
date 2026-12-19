//go:build linux

package plugin

import (
	"syscall"
)

// sandboxSysProcAttr returns Linux-specific process attributes for the plugin sandbox.
// SEC-12: creates a PID and mount namespace so a plugin cannot see or signal host
// processes, or observe the host's mounts.
//
// Deliberately NOT set:
//
//   - CLONE_NEWNET — a private network namespace contains only a down loopback
//     interface, which would cut plugins off from both the LAN and the internet
//     and break every integration (cloud and local alike). Network egress is not
//     restricted here.
//   - Rlimits — syscall.SysProcAttr has no Rlimits field on Linux (that field only
//     exists on the BSDs), so per-process resource caps cannot be set this way.
//     Only V8's old-space cap is set (--max-old-space-size=100, when spawning the
//     runner), and it does NOT bound native or code memory: a plugin can use far
//     more RSS than its heap cap (measured: a 27 MB heap in a 122 MB process).
//     Bound the fleet with the container's memory limit and watch per-process
//     usage via /api/v1/plugins/:id/health and /metrics.
//
// Both namespaces require CAP_SYS_ADMIN; when it is unavailable the sandbox falls
// back to running without isolation (see Sandbox.Start).
func sandboxSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWPID | syscall.CLONE_NEWNS,
	}
}
