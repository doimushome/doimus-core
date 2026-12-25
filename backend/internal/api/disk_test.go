package api

import "testing"

func TestDiskStatsUsedPercent(t *testing.T) {
	cases := []struct {
		stats DiskStats
		want  float64
	}{
		{DiskStats{TotalMB: 100, UsedMB: 25}, 25},
		{DiskStats{TotalMB: 0, UsedMB: 0}, 0},
		{DiskStats{TotalMB: 200, UsedMB: 180}, 90},
	}
	for _, tc := range cases {
		if got := tc.stats.UsedPercent(); got != tc.want {
			t.Errorf("UsedPercent(%+v) = %v; want %v", tc.stats, got, tc.want)
		}
	}
}
