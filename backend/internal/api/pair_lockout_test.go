package api

import (
	"testing"
	"time"
)

// TestPairLockoutEscalates pins the brute-force ladder: a fixed lockout would
// bound an attacker to a constant guess rate forever, so each consecutive failed
// burst must cost more, up to a cap.
func TestPairLockoutEscalates(t *testing.T) {
	cases := []struct {
		strikes int
		want    time.Duration
	}{
		{1, 5 * time.Minute},
		{2, 15 * time.Minute},
		{3, time.Hour},
		{4, time.Hour},  // capped
		{99, time.Hour}, // capped
		{0, 5 * time.Minute},
	}
	for _, c := range cases {
		if got := pairLockout(c.strikes); got != c.want {
			t.Errorf("pairLockout(%d) = %s; want %s", c.strikes, got, c.want)
		}
	}
}
