package automation

import (
	"testing"
	"time"
)

// On the March equinox at the equator (lon 0), sunrise is ~06:00 UTC and sunset
// ~18:00 UTC. The tolerance covers the equation of time.
func TestSunEventOnEquinoxEquator(t *testing.T) {
	day := time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC)

	sr, ok := sunEventOn(day, 0, 0, time.UTC, true)
	if !ok {
		t.Fatal("expected a sunrise")
	}
	if h := sr.UTC().Hour(); h < 5 || h >= 7 {
		t.Fatalf("sunrise at %v UTC; want ~06:00", sr.UTC())
	}

	ss, ok := sunEventOn(day, 0, 0, time.UTC, false)
	if !ok {
		t.Fatal("expected a sunset")
	}
	if h := ss.UTC().Hour(); h < 17 || h >= 19 {
		t.Fatalf("sunset at %v UTC; want ~18:00", ss.UTC())
	}
	if !ss.After(sr) {
		t.Fatalf("sunset (%v) should be after sunrise (%v)", ss, sr)
	}
}

// Inside the polar circles there is no crossing: midnight sun in June, polar
// night in December.
func TestSunEventOnPolarNoCrossing(t *testing.T) {
	midnightSun := time.Date(2026, 6, 21, 0, 0, 0, 0, time.UTC)
	if _, ok := sunEventOn(midnightSun, 89, 0, time.UTC, true); ok {
		t.Error("expected no sunrise during midnight sun")
	}

	polarNight := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	if _, ok := sunEventOn(polarNight, 89, 0, time.UTC, false); ok {
		t.Error("expected no sunset during polar night")
	}
}

// The trigger offset shifts the scheduled time.
func TestNextSunEventOffset(t *testing.T) {
	now := time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC)

	base, ok := sunEventOn(now, 0, 0, time.UTC, false)
	if !ok {
		t.Fatal("expected a sunset")
	}

	got, ok := nextSunEvent(now, 0, 0, When{Type: "sunset", OffsetMinutes: -30}, time.UTC)
	if !ok {
		t.Fatal("expected a scheduled sunset")
	}
	if diff := got.Sub(base); diff != -30*time.Minute {
		t.Fatalf("offset applied incorrectly: got %v vs base %v (diff %v)", got, base, diff)
	}
	if !got.After(now) {
		t.Fatalf("next event %v is not after now %v", got, now)
	}
}
