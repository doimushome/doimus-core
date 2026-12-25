//go:build linux || darwin

package api

import "testing"

func TestDiskUsageReadsFilesystem(t *testing.T) {
	got := DiskUsage(t.TempDir())
	if got.TotalMB <= 0 {
		t.Fatalf("TotalMB = %v; want a positive filesystem size", got.TotalMB)
	}
	if got.UsedMB < 0 || got.FreeMB < 0 {
		t.Fatalf("negative usage: %+v", got)
	}
	if got.UsedMB > got.TotalMB {
		t.Fatalf("UsedMB = %v exceeds TotalMB = %v", got.UsedMB, got.TotalMB)
	}
}
