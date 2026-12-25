//go:build linux || darwin

package api

import "syscall"

// DiskUsage reads statfs for path (falling back to "/" when the path is
// unreadable). Returns the zero value when neither can be read. Bavail is
// reported as free because it is what a non-root process can actually write;
// used is total - Bfree, so reserved blocks count as used, matching df.
func DiskUsage(path string) DiskStats {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		if path == "" || syscall.Statfs("/", &st) != nil {
			return DiskStats{}
		}
	}
	const mb = 1024 * 1024
	bsize := uint64(st.Bsize)
	total := st.Blocks * bsize
	used := total - st.Bfree*bsize
	free := st.Bavail * bsize
	return DiskStats{
		TotalMB: float64(total) / mb,
		UsedMB:  float64(used) / mb,
		FreeMB:  float64(free) / mb,
	}
}
