package backup

import (
	"testing"
	"time"
)

func testSchedule(frequency, clock, weekday string, day int) ScheduleConfig {
	cfg := DefaultScheduleConfig()
	cfg.Frequency = frequency
	cfg.Time = clock
	if weekday != "" {
		cfg.Weekday = weekday
	}
	if day > 0 {
		cfg.DayOfMonth = day
	}
	return cfg
}

func TestParseClock(t *testing.T) {
	if h, m, ok := ParseClock("03:30"); !ok || h != 3 || m != 30 {
		t.Fatalf("ParseClock(03:30) = %d:%d %v", h, m, ok)
	}
	for _, bad := range []string{"24:00", "3:30", "03:60", "abc", ""} {
		if _, _, ok := ParseClock(bad); ok {
			t.Fatalf("ParseClock(%q) should be invalid", bad)
		}
	}
}

func TestLatestAndNextDailySlotUTC(t *testing.T) {
	loc := time.UTC
	cfg := testSchedule("daily", "03:30", "", 0)

	before := time.Date(2026, 6, 15, 1, 0, 0, 0, loc)
	latest, ok := LatestScheduleSlot(before, loc, cfg)
	if !ok || latest.Date != "2026-06-14" || latest.Clock != "03:30" || latest.Key != "daily:2026-06-14T03:30" {
		t.Fatalf("latest before = %+v ok=%v", latest, ok)
	}
	next, ok := NextScheduleSlot(before, loc, cfg)
	if !ok || next.Date != "2026-06-15" || next.RunAt.UTC() != time.Date(2026, 6, 15, 3, 30, 0, 0, loc) {
		t.Fatalf("next before = %+v ok=%v", next, ok)
	}

	after := time.Date(2026, 6, 15, 3, 31, 0, 0, loc)
	latest, _ = LatestScheduleSlot(after, loc, cfg)
	if latest.Date != "2026-06-15" {
		t.Fatalf("latest after = %+v", latest)
	}
	next, _ = NextScheduleSlot(after, loc, cfg)
	if next.Date != "2026-06-16" {
		t.Fatalf("next after = %+v", next)
	}
}

func TestWeeklyAndMonthlySlots(t *testing.T) {
	loc := time.UTC
	weekly := testSchedule("weekly", "03:30", "sun", 0)
	sunday := time.Date(2026, 6, 14, 12, 0, 0, 0, loc)
	latest, ok := LatestScheduleSlot(sunday, loc, weekly)
	if !ok || latest.Date != "2026-06-14" || latest.Weekday != "sun" {
		t.Fatalf("weekly latest = %+v ok=%v", latest, ok)
	}
	next, _ := NextScheduleSlot(sunday, loc, weekly)
	if next.Date != "2026-06-21" {
		t.Fatalf("weekly next = %+v", next)
	}
	monday := time.Date(2026, 6, 15, 1, 0, 0, 0, loc)
	latest, _ = LatestScheduleSlot(monday, loc, weekly)
	if latest.Date != "2026-06-14" {
		t.Fatalf("weekly latest on monday = %+v", latest)
	}
	next, _ = NextScheduleSlot(monday, loc, weekly)
	if next.Date != "2026-06-21" {
		t.Fatalf("weekly next on monday = %+v", next)
	}

	monthly := testSchedule("monthly", "10:00", "", 15)
	before := time.Date(2026, 6, 15, 9, 0, 0, 0, loc)
	latest, _ = LatestScheduleSlot(before, loc, monthly)
	if latest.Date != "2026-05-15" {
		t.Fatalf("monthly latest before = %+v", latest)
	}
	next, _ = NextScheduleSlot(before, loc, monthly)
	if next.Date != "2026-06-15" {
		t.Fatalf("monthly next before = %+v", next)
	}
	after := time.Date(2026, 6, 15, 11, 0, 0, 0, loc)
	latest, _ = LatestScheduleSlot(after, loc, monthly)
	if latest.Date != "2026-06-15" {
		t.Fatalf("monthly latest after = %+v", latest)
	}
	next, _ = NextScheduleSlot(after, loc, monthly)
	if next.Date != "2026-07-15" {
		t.Fatalf("monthly next after = %+v", next)
	}
	feb := testSchedule("monthly", "05:00", "", 28)
	next, _ = NextScheduleSlot(time.Date(2027, 1, 29, 0, 0, 0, 0, loc), loc, feb)
	if next.Date != "2027-02-28" {
		t.Fatalf("monthly feb next = %+v", next)
	}
}

func TestScheduleTimezoneAndDST(t *testing.T) {
	if _, err := time.LoadLocation("Europe/Rome"); err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	cfg := testSchedule("daily", "03:30", "", 0)
	cfg.Timezone = "Europe/Rome"
	resolved, err := ResolveScheduleLocation(cfg, time.UTC)
	if err != nil || resolved.String() != "Europe/Rome" {
		t.Fatalf("resolve location = %v, %v", resolved, err)
	}
	// Europe/Rome enters DST on 2026-03-29 at 01:00 UTC: 01:30 UTC is 03:30 CEST.
	now := time.Date(2026, 3, 29, 1, 30, 0, 0, time.UTC)
	latest, ok := LatestScheduleSlot(now, resolved, cfg)
	if !ok || latest.Date != "2026-03-29" || latest.Clock != "03:30" {
		t.Fatalf("DST latest = %+v ok=%v", latest, ok)
	}
	before := time.Date(2026, 3, 29, 0, 59, 0, 0, time.UTC)
	next, _ := NextScheduleSlot(before, resolved, cfg)
	if next.Date != "2026-03-29" {
		t.Fatalf("DST next = %+v", next)
	}
	if _, err := ResolveScheduleLocation(ScheduleConfig{Timezone: "Mars/Olympus"}, time.UTC); err == nil {
		t.Fatal("invalid timezone should fail")
	}
	fallback, err := ResolveScheduleLocation(ScheduleConfig{}, time.FixedZone("X", 3600))
	if err != nil || fallback == nil || fallback.String() != "X" {
		t.Fatalf("hub timezone fallback = %v, %v", fallback, err)
	}
}
