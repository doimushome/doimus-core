//go:build !linux && !darwin

package api

// DiskUsage returns the zero value on platforms without syscall.Statfs.
func DiskUsage(string) DiskStats {
	return DiskStats{}
}
