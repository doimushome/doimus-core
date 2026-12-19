//go:build !linux

package api

// RssMb returns 0 on non-Linux systems — /proc/self/status is Linux-only.
func RssMb() float64 {
	return 0
}

// rssMb is an alias used internally by router.go and websocket.go.
var rssMb = RssMb
