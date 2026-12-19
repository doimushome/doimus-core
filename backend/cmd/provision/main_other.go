//go:build !linux

// doimus-provision is only supported on Linux (OPi/RPi).
// On other platforms it exits immediately.

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Println("WiFi AP provisioning is only supported on Linux (Orange Pi / Raspberry Pi).")
	os.Exit(1)
}