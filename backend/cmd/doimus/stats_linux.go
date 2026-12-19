//go:build linux

package main

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// readCPUStats reads /proc/stat and returns (totalUsage, totalCycles).
func readCPUStats() (uint64, uint64, error) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	if !scanner.Scan() {
		return 0, 0, fmt.Errorf("empty /proc/stat")
	}
	line := scanner.Text()
	if !strings.HasPrefix(line, "cpu ") {
		return 0, 0, fmt.Errorf("unexpected /proc/stat format")
	}
	fields := strings.Fields(line)[1:] // skip "cpu" prefix
	if len(fields) < 4 {
		return 0, 0, fmt.Errorf("not enough fields in /proc/stat")
	}

	var total, idle uint64
	for i, f := range fields {
		v, err := strconv.ParseUint(f, 10, 64)
		if err != nil {
			continue
		}
		total += v
		if i == 3 { // idle is the 4th field (index 3)
			idle = v
		}
	}
	usage := total - idle
	return usage, total, nil
}
