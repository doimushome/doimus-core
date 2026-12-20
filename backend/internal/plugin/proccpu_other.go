//go:build !linux

package plugin

// readProcCPUTicks is Linux-only; per-plugin CPU sampling is unavailable on
// this platform (health simply omits cpu_percent).
func readProcCPUTicks(pid int) (uint64, bool) {
	return 0, false
}
