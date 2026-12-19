//go:build linux

package api

import (
	"bufio"
	"os"
	"strconv"
	"strings"
)

// RssMb reads /proc/self/status for VmRSS and returns resident set size in MB —
// the physical memory the OS charges to this process. Unlike Go's
// MemStats.Alloc which reports heap bytes only, RSS includes stack, shared libs,
// mmap'd pages, etc. Returns 0 when /proc/self/status is unreadable.
func RssMb() float64 {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return 0
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, err := strconv.ParseUint(fields[1], 10, 64)
				if err == nil {
					return float64(kb) / 1024
				}
			}
			break
		}
	}
	return 0
}

// rssMb is an alias used internally by router.go and websocket.go.
var rssMb = RssMb
