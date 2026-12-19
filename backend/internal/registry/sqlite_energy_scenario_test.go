package registry

import (
	"math"
	"testing"
	"time"
)

// The reported case: the register read 0.9 kWh at registration and later read
// 6.6. The hub must report the 5.7 kWh consumed in between — not 0.9, and not
// double-counted when the register keeps climbing afterwards.
//
// The register is cumulative; the day/month buckets are consumption since the
// baseline. Confusing the two is what made a frozen register look plausible.
func TestStore_RecordEnergyDelta_ReportedContatoreCase(t *testing.T) {
	s := newTestStore(t)
	id := "contatore"
	at := time.Date(2026, 10, 3, 8, 0, 0, 0, time.UTC)

	mustRecord(t, s, id, 0.9, at)                  // first reading: baseline only
	mustRecord(t, s, id, 3.0, at.Add(time.Hour))   // climbing
	mustRecord(t, s, id, 6.6, at.Add(2*time.Hour)) // today's reading

	assertDailyKWh(t, s, id, 2026, 10, 3, 5.7)

	// The register keeps climbing; only the new delta is added, never the
	// register's full value again.
	mustRecord(t, s, id, 6.8, at.Add(3*time.Hour))
	assertDailyKWh(t, s, id, 2026, 10, 3, 5.9)

	monthly, err := s.GetMonthlyEnergy(id, 12)
	if err != nil {
		t.Fatalf("GetMonthlyEnergy: %v", err)
	}
	if len(monthly) != 1 {
		t.Fatalf("monthly entries: got %d want 1", len(monthly))
	}
	if math.Abs(monthly[0].KWh-5.9) > 1e-9 {
		t.Errorf("monthly kWh: got %v want 5.9", monthly[0].KWh)
	}
}

// The first reading after registration is a baseline, not a jump: a device that
// has already used 6.6 kWh must not report 6.6 kWh consumed on day one.
func TestStore_RecordEnergyDelta_FirstReadingIsBaselineNotConsumption(t *testing.T) {
	s := newTestStore(t)
	id := "fresh"
	at := time.Date(2026, 10, 3, 8, 0, 0, 0, time.UTC)

	mustRecord(t, s, id, 6.6, at)

	assertDailyKWh(t, s, id, 2026, 10, 3, 0.0)

	monthly, err := s.GetMonthlyEnergy(id, 12)
	if err != nil {
		t.Fatalf("GetMonthlyEnergy: %v", err)
	}
	if len(monthly) != 0 {
		t.Errorf("monthly entries: got %d want 0 before any delta", len(monthly))
	}
}
