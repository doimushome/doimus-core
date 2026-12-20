package registry

import (
	"testing"
	"time"
)

func TestRollupDeviceSamples(t *testing.T) {
	store, err := NewStore(":memory:", "")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	base := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	p1, p2, p3 := 100.0, 200.0, 300.0

	record := func(at time.Time, power float64) {
		t.Helper()
		if err := store.RecordDeviceSample(&DeviceSample{
			DeviceID: "meter-1", Power: &power, SampledAt: at,
		}); err != nil {
			t.Fatalf("RecordDeviceSample: %v", err)
		}
	}
	record(base.Add(5*time.Minute), p1)
	record(base.Add(20*time.Minute), p2)
	record(base.Add(45*time.Minute), p3)
	// Sample in the current (incomplete) hour must not be rolled up yet.
	nowPower := 999.0
	if err := store.RecordDeviceSample(&DeviceSample{
		DeviceID: "meter-1", Power: &nowPower, SampledAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("record now sample: %v", err)
	}

	if err := store.RollupDeviceSamples(time.Now()); err != nil {
		t.Fatalf("RollupDeviceSamples: %v", err)
	}
	// Idempotent re-run must not duplicate or change the aggregate.
	if err := store.RollupDeviceSamples(time.Now()); err != nil {
		t.Fatalf("RollupDeviceSamples rerun: %v", err)
	}

	points, err := store.GetDeviceRollups("meter-1", "power", time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("GetDeviceRollups: %v", err)
	}
	if len(points) != 1 {
		t.Fatalf("rollup points = %d (%+v); want 1 completed hour", len(points), points)
	}
	got := points[0]
	if got.Count != 3 || got.Min != 100 || got.Max != 300 || got.Avg != 200 {
		t.Fatalf("rollup = %+v; want count=3 min=100 max=300 avg=200", got)
	}
	wantBucket := base.Format(time.RFC3339)
	if got.BucketAt != wantBucket {
		t.Errorf("bucket = %q; want %q", got.BucketAt, wantBucket)
	}

	if !ValidRollupMetric("temperature") || ValidRollupMetric("bogus") {
		t.Error("ValidRollupMetric returned the wrong verdict")
	}
}
