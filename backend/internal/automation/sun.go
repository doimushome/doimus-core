package automation

import (
	"time"

	"github.com/doimus/backend/internal/weather"
)

// nextSunEvent returns the next occurrence of a sunrise/sunset trigger strictly
// after `now`, with the trigger's offset applied. The day boundary is the rule's
// timezone (or the hub's local zone). ok is false during polar day/night, when
// there is no crossing to schedule.
func nextSunEvent(now time.Time, lat, lon float64, w When, tz *time.Location) (time.Time, bool) {
	if tz == nil {
		tz = time.Local
	}
	sunrise := w.Type == "sunrise"

	loc := now.In(tz)
	for d := 0; d <= 2; d++ {
		day := time.Date(loc.Year(), loc.Month(), loc.Day()+d, 0, 0, 0, 0, tz)
		t, ok := sunEventOn(day, lat, lon, tz, sunrise)
		if !ok {
			continue
		}
		if w.OffsetMinutes != 0 {
			t = t.Add(time.Duration(w.OffsetMinutes) * time.Minute)
		}
		if t.After(now) {
			return t, true
		}
	}
	return time.Time{}, false
}

// sunEventOn finds the sunrise (altitude crosses up through 0) or sunset
// (crosses down) within the local calendar day `day`, refining a minute-
// resolution scan with a bisection.
func sunEventOn(day time.Time, lat, lon float64, tz *time.Location, sunrise bool) (time.Time, bool) {
	start := day.In(tz)
	end := start.Add(24 * time.Hour)

	prev := start
	prevAlt := weather.CalcSunPosition(prev, lat, lon).Altitude

	for t := start.Add(time.Minute); !t.After(end); t = t.Add(time.Minute) {
		alt := weather.CalcSunPosition(t, lat, lon).Altitude
		if sunrise && prevAlt <= 0 && alt > 0 {
			return refineSunCrossing(prev, t, lat, lon, true), true
		}
		if !sunrise && prevAlt >= 0 && alt < 0 {
			return refineSunCrossing(prev, t, lat, lon, false), true
		}
		prev, prevAlt = t, alt
	}
	return time.Time{}, false
}

// refineSunCrossing bisects [lo, hi] — whose endpoints straddle the horizon — to
// the crossing, to about a second.
func refineSunCrossing(lo, hi time.Time, lat, lon float64, sunrise bool) time.Time {
	for hi.Sub(lo) > time.Second {
		mid := lo.Add(hi.Sub(lo) / 2)
		alt := weather.CalcSunPosition(mid, lat, lon).Altitude
		if sunrise {
			if alt > 0 {
				hi = mid
			} else {
				lo = mid
			}
		} else {
			if alt > 0 {
				lo = mid
			} else {
				hi = mid
			}
		}
	}
	return lo
}
