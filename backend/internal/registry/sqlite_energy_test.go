package registry

import (
	"math"
	"testing"
	"time"
)

// RecordEnergyDelta must bucket a reading by the hub's local day (matching the
// monthly bucket), not by the UTC day — otherwise a reading just after local
// midnight lands on the previous day and the app's "today" reads low.
func TestStore_RecordEnergyDelta_BucketsByLocalDay(t *testing.T) {
	s := newTestStore(t)
	id := "dev-energy"

	cest := time.FixedZone("CEST", 2*60*60)

	// Seed the tracker: the first reading only records the baseline.
	if err := s.RecordEnergyDelta(id, 10.0, time.Date(2026, 8, 11, 23, 0, 0, 0, cest)); err != nil {
		t.Fatalf("seed RecordEnergyDelta: %v", err)
	}

	// 00:30 local on the 12th is still 22:30 on the 11th in UTC.
	at := time.Date(2026, 8, 12, 0, 30, 0, 0, cest)
	if err := s.RecordEnergyDelta(id, 11.5, at); err != nil {
		t.Fatalf("RecordEnergyDelta: %v", err)
	}

	monthly, err := s.GetMonthlyEnergy(id, 12)
	if err != nil {
		t.Fatalf("GetMonthlyEnergy: %v", err)
	}
	if len(monthly) != 1 {
		t.Fatalf("monthly entries: got %d want 1", len(monthly))
	}
	if monthly[0].Year != 2026 || monthly[0].Month != 8 {
		t.Errorf("monthly bucket: got %d-%02d want 2026-08", monthly[0].Year, monthly[0].Month)
	}
	if monthly[0].KWh != 1.5 {
		t.Errorf("monthly kWh: got %v want 1.5", monthly[0].KWh)
	}

	daily, err := s.GetDailyEnergy(id, 2026, 8)
	if err != nil {
		t.Fatalf("GetDailyEnergy: %v", err)
	}
	if len(daily) != 1 {
		t.Fatalf("daily entries: got %d want 1", len(daily))
	}
	if daily[0].Day != 12 {
		t.Errorf("daily bucket day: got %d want 12 (local, not the UTC 11)", daily[0].Day)
	}
	if daily[0].KWh != 1.5 {
		t.Errorf("daily kWh: got %v want 1.5", daily[0].KWh)
	}
}

func mustRecord(t *testing.T, s *Store, id string, v float64, at time.Time) {
	t.Helper()
	if err := s.RecordEnergyDelta(id, v, at); err != nil {
		t.Fatalf("RecordEnergyDelta(%v): %v", v, err)
	}
}

func assertDailyKWh(t *testing.T, s *Store, id string, year, month, day int, want float64) {
	t.Helper()
	daily, err := s.GetDailyEnergy(id, year, month)
	if err != nil {
		t.Fatalf("GetDailyEnergy: %v", err)
	}
	var got float64
	for _, d := range daily {
		if d.Day == day {
			got = d.KWh
		}
	}
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("daily kWh for %04d-%02d-%02d: got %v want %v", year, month, day, got, want)
	}
}

// A one-sample drop to zero is a bad reading, not a reset: when the register
// recovers, only the genuine climb is counted — never the whole register again.
func TestStore_RecordEnergyDelta_TransientDropDoesNotDoubleCount(t *testing.T) {
	s := newTestStore(t)
	id := "dev-dip"
	at := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)

	mustRecord(t, s, id, 10.0, at)                    // seed
	mustRecord(t, s, id, 0.0, at.Add(time.Minute))    // transient dip
	mustRecord(t, s, id, 10.5, at.Add(2*time.Minute)) // recovers

	assertDailyKWh(t, s, id, 2026, 8, 12, 0.5)
}

// A register that stays below its old baseline is a genuine reset: the pre-reset
// accumulation is kept and only post-reset consumption is added on top.
func TestStore_RecordEnergyDelta_ConfirmedResetRebaselinesWithoutDoubleCount(t *testing.T) {
	s := newTestStore(t)
	id := "dev-reset"
	at := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)

	mustRecord(t, s, id, 10.0, at)                   // seed
	mustRecord(t, s, id, 10.5, at.Add(time.Minute))  // +0.5
	mustRecord(t, s, id, 0.2, at.Add(2*time.Minute)) // dip → pending
	mustRecord(t, s, id, 0.4, at.Add(3*time.Minute)) // confirmed reset → rebaseline
	mustRecord(t, s, id, 0.6, at.Add(4*time.Minute)) // +0.2 after reset

	// 0.5 (pre-reset) + 0.2 (post-reset climb); the full 0.6 climb is not re-added.
	assertDailyKWh(t, s, id, 2026, 8, 12, 0.7)
}

// Negative, NaN/Inf and zero-delta readings must not disturb the totals.
func TestStore_RecordEnergyDelta_IgnoresInvalidAndZeroDelta(t *testing.T) {
	s := newTestStore(t)
	id := "dev-invalid"
	at := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)

	mustRecord(t, s, id, 5.0, at)                    // seed
	mustRecord(t, s, id, -1.0, at.Add(time.Minute))  // ignored
	mustRecord(t, s, id, 5.0, at.Add(2*time.Minute)) // no change
	mustRecord(t, s, id, 5.4, at.Add(3*time.Minute)) // +0.4

	assertDailyKWh(t, s, id, 2026, 8, 12, 0.4)
}
