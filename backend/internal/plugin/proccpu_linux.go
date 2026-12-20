//go:build linux

package plugin

import (
	"os"
	"strconv"
	"strings"
)

// readProcCPUTicks returns the process's user+system CPU time in clock ticks
// (USER_HZ, 100 on Linux) from /proc/<pid>/stat.
func readProcCPUTicks(pid int) (uint64, bool) {
	if pid <= 0 {
		return 0, false
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	s := string(data)
	// comm is wrapped in parentheses and may contain spaces, so split after
	// the last ')'.
	end := strings.LastIndexByte(s, ')')
	if end < 0 || end+2 > len(s) {
		return 0, false
	}
	fields := strings.Fields(s[end+2:])
	// fields[0] is state (field 3); utime is field 14 (index 11), stime 15 (12).
	if len(fields) < 13 {
		return 0, false
	}
	utime, err1 := strconv.ParseUint(fields[11], 10, 64)
	stime, err2 := strconv.ParseUint(fields[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	return utime + stime, true
}
