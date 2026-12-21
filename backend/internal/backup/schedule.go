package backup

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type ScheduleSlot struct {
	Key     string
	Date    string
	Clock   string
	Weekday string
	RunAt   time.Time
}

func ParseClock(value string) (hour, minute int, ok bool) {
	parts := strings.Split(strings.TrimSpace(value), ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return 0, 0, false
	}
	hour, errH := strconv.Atoi(parts[0])
	minute, errM := strconv.Atoi(parts[1])
	if errH != nil || errM != nil || hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, 0, false
	}
	return hour, minute, true
}

func weekdayValue(value string) (time.Weekday, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "sun":
		return time.Sunday, true
	case "mon":
		return time.Monday, true
	case "tue":
		return time.Tuesday, true
	case "wed":
		return time.Wednesday, true
	case "thu":
		return time.Thursday, true
	case "fri":
		return time.Friday, true
	case "sat":
		return time.Saturday, true
	default:
		return 0, false
	}
}

func weekdayName(day time.Weekday) string {
	return strings.ToLower(day.String()[0:3])
}

func ResolveScheduleLocation(cfg ScheduleConfig, hubTimezone *time.Location) (*time.Location, error) {
	if tz := strings.TrimSpace(cfg.Timezone); tz != "" {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			return nil, fmt.Errorf("invalid timezone %q: %w", tz, err)
		}
		return loc, nil
	}
	if hubTimezone != nil {
		return hubTimezone, nil
	}
	return time.Local, nil
}

func eligibleDay(day time.Weekday, dayOfMonth int, cfg ScheduleConfig) bool {
	switch cfg.Frequency {
	case "daily":
		return true
	case "weekly":
		want, ok := weekdayValue(cfg.Weekday)
		return ok && day == want
	case "monthly":
		return dayOfMonth == cfg.DayOfMonth
	default:
		return false
	}
}

func slotForKey(cfg ScheduleConfig, year int, month time.Month, day, hour, minute int, loc *time.Location) ScheduleSlot {
	clock := fmt.Sprintf("%02d:%02d", hour, minute)
	date := fmt.Sprintf("%04d-%02d-%02d", year, int(month), day)
	return ScheduleSlot{
		Key:     fmt.Sprintf("%s:%sT%s", cfg.Frequency, date, clock),
		Date:    date,
		Clock:   clock,
		Weekday: weekdayName(time.Date(year, month, day, 12, 0, 0, 0, loc).Weekday()),
		RunAt:   time.Date(year, month, day, hour, minute, 0, 0, loc),
	}
}

func LatestScheduleSlot(now time.Time, loc *time.Location, cfg ScheduleConfig) (ScheduleSlot, bool) {
	hour, minute, ok := ParseClock(cfg.Time)
	if !ok || loc == nil {
		return ScheduleSlot{}, false
	}
	nowLocal := now.In(loc)
	scheduledMinutes := hour*60 + minute
	nowMinutes := nowLocal.Hour()*60 + nowLocal.Minute()

	for offset := 0; offset <= 32; offset++ {
		ref := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day()-offset, 12, 0, 0, 0, loc)
		if !eligibleDay(ref.Weekday(), ref.Day(), cfg) {
			continue
		}
		if offset == 0 && scheduledMinutes > nowMinutes {
			continue
		}
		return slotForKey(cfg, ref.Year(), ref.Month(), ref.Day(), hour, minute, loc), true
	}
	return ScheduleSlot{}, false
}

func NextScheduleSlot(now time.Time, loc *time.Location, cfg ScheduleConfig) (ScheduleSlot, bool) {
	hour, minute, ok := ParseClock(cfg.Time)
	if !ok || loc == nil {
		return ScheduleSlot{}, false
	}
	nowLocal := now.In(loc)
	scheduledMinutes := hour*60 + minute
	nowMinutes := nowLocal.Hour()*60 + nowLocal.Minute()

	for offset := 0; offset <= 32; offset++ {
		ref := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day()+offset, 12, 0, 0, 0, loc)
		if !eligibleDay(ref.Weekday(), ref.Day(), cfg) {
			continue
		}
		if offset == 0 && scheduledMinutes <= nowMinutes {
			continue
		}
		return slotForKey(cfg, ref.Year(), ref.Month(), ref.Day(), hour, minute, loc), true
	}
	return ScheduleSlot{}, false
}
