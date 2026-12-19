//go:build !linux

package main

import "fmt"

// readCPUStats returns an error on non-Linux systems.
func readCPUStats() (uint64, uint64, error) {
	return 0, 0, fmt.Errorf("cpu stats not available on this platform")
}
