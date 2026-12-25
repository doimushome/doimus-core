package api

// DiskStats is filesystem usage for the mount holding the hub's data
// directory, in megabytes.
type DiskStats struct {
	TotalMB float64
	UsedMB  float64
	FreeMB  float64
}

// UsedPercent is the used fraction of the filesystem, 0-100.
func (d DiskStats) UsedPercent() float64 {
	if d.TotalMB <= 0 {
		return 0
	}
	return d.UsedMB / d.TotalMB * 100
}
