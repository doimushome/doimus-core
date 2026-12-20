package registry

import (
	"database/sql"
	"fmt"
	"math"
	"time"
)

// MonthlyEnergyRow holds the accumulated kWh for a device in a given month.
type MonthlyEnergyRow struct {
	ID       int64
	DeviceID string
	Year     int
	Month    int
	KWh      float64
}

// MonthlyEnergy is the JSON-serializable API representation.
type MonthlyEnergy struct {
	Year  int     `json:"year"`
	Month int     `json:"month"`
	KWh   float64 `json:"kwh"`
	Cost  float64 `json:"cost,omitempty"`
}

// DailyEnergyRow holds the accumulated kWh for a device on a single day.
type DailyEnergyRow struct {
	DeviceID string
	Day      string // YYYY-MM-DD
	KWh      float64
}

// DailyEnergy is the JSON-serializable API representation.
type DailyEnergy struct {
	Year  int     `json:"year"`
	Month int     `json:"month"`
	Day   int     `json:"day"`
	KWh   float64 `json:"kwh"`
	Cost  float64 `json:"cost,omitempty"`
}

// RecordEnergyDelta reads the last known accumulated energy reading for deviceID,
// computes the positive delta from currentEnergy, adds it to the current month's
// and day's totals, and updates the tracker. This is safe to call concurrently
// because SQLite serializes writes.
//
// A decrease in the register is ambiguous: it is either a genuine counter reset
// (the device switched mains power) or a transient bad reading. A single drop is
// therefore held as pending instead of being acted on; the next reading decides.
// A recovery back to the old baseline is discarded as a glitch (so the climb is
// not counted twice), while a persistent lower level is treated as a reset and
// becomes the new baseline.
func (s *Store) RecordEnergyDelta(deviceID string, currentEnergy float64, sampledAt time.Time) error {
	if math.IsNaN(currentEnergy) || math.IsInf(currentEnergy, 0) || currentEnergy < 0 {
		return nil
	}

	var lastEnergy float64
	var pending sql.NullFloat64
	err := s.db.QueryRow(
		`SELECT last_energy, pending_energy FROM device_energy_tracker WHERE device_id = ?`,
		deviceID,
	).Scan(&lastEnergy, &pending)

	if err == sql.ErrNoRows {
		_, err = s.db.Exec(
			`INSERT INTO device_energy_tracker (device_id, last_energy, last_energy_at) VALUES (?, ?, ?)`,
			deviceID, currentEnergy, sampledAt.UTC(),
		)
		return err
	}
	if err != nil {
		return fmt.Errorf("query energy tracker: %w", err)
	}

	if pending.Valid {
		if currentEnergy >= lastEnergy {
			// The register came back up to its old level: the earlier drop was a
			// transient bad reading, not a reset. Discard it and carry on.
			if _, err = s.db.Exec(
				`UPDATE device_energy_tracker SET pending_energy = NULL WHERE device_id = ?`,
				deviceID,
			); err != nil {
				return err
			}
		} else {
			// Still below the old baseline: the counter genuinely reset. Start a
			// new generation here so the climb is not counted a second time.
			_, err = s.db.Exec(
				`UPDATE device_energy_tracker SET last_energy = ?, pending_energy = NULL, last_energy_at = ? WHERE device_id = ?`,
				currentEnergy, sampledAt.UTC(), deviceID,
			)
			return err
		}
	}

	delta := currentEnergy - lastEnergy
	if delta == 0 {
		return nil
	}
	if delta < 0 {
		// First drop below the baseline: wait for the next reading before acting.
		_, err = s.db.Exec(
			`UPDATE device_energy_tracker SET pending_energy = ? WHERE device_id = ?`,
			currentEnergy, deviceID,
		)
		return err
	}

	year, month, _ := sampledAt.Date()

	if _, err = s.db.Exec(`
		INSERT INTO device_monthly_energy (device_id, year, month, energy_kwh, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(device_id, year, month) DO UPDATE SET
			energy_kwh = energy_kwh + excluded.energy_kwh,
			updated_at = excluded.updated_at
	`, deviceID, year, int(month), delta, sampledAt.UTC()); err != nil {
		return fmt.Errorf("upsert monthly energy: %w", err)
	}

	// Bucket by the hub's local day, matching the monthly bucket above, so the
	// two never disagree on when the day rolls over.
	day := sampledAt.Format("2006-01-02")
	if _, err = s.db.Exec(`
		INSERT INTO device_daily_energy (device_id, day, energy_kwh, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(device_id, day) DO UPDATE SET
			energy_kwh = energy_kwh + excluded.energy_kwh,
			updated_at = excluded.updated_at
	`, deviceID, day, delta, sampledAt.UTC()); err != nil {
		return fmt.Errorf("upsert daily energy: %w", err)
	}

	_, err = s.db.Exec(
		`UPDATE device_energy_tracker SET last_energy = ?, pending_energy = NULL, last_energy_at = ? WHERE device_id = ?`,
		currentEnergy, sampledAt.UTC(), deviceID,
	)
	return err
}

// GetMonthlyEnergy returns monthly energy totals for a device, most recent first.
func (s *Store) GetMonthlyEnergy(deviceID string, limit int) ([]MonthlyEnergy, error) {
	rows, err := s.db.Query(`
		SELECT year, month, energy_kwh
		FROM device_monthly_energy
		WHERE device_id = ?
		ORDER BY year DESC, month DESC
		LIMIT ?
	`, deviceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []MonthlyEnergy
	for rows.Next() {
		var me MonthlyEnergy
		if err := rows.Scan(&me.Year, &me.Month, &me.KWh); err != nil {
			return nil, err
		}
		result = append(result, me)
	}
	if result == nil {
		result = []MonthlyEnergy{}
	}
	return result, rows.Err()
}

// GetMonthlyTotals returns the month's kWh for every device that has a total.
func (s *Store) GetMonthlyTotals(year, month int) (map[string]float64, error) {
	rows, err := s.db.Query(`
		SELECT device_id, energy_kwh
		FROM device_monthly_energy
		WHERE year = ? AND month = ?
	`, year, month)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]float64)
	for rows.Next() {
		var id string
		var kwh float64
		if err := rows.Scan(&id, &kwh); err != nil {
			return nil, err
		}
		out[id] = kwh
	}
	return out, rows.Err()
}

// DeviceDailyTotal is one device's kWh on one day of a month.
type DeviceDailyTotal struct {
	DeviceID string
	Day      int
	KWh      float64
}

// GetDailyTotals returns every device's daily kWh totals for a month.
func (s *Store) GetDailyTotals(year, month int) ([]DeviceDailyTotal, error) {
	rows, err := s.db.Query(`
		SELECT device_id, day, energy_kwh
		FROM device_daily_energy
		WHERE day LIKE ? || '-%'
		ORDER BY day ASC
	`, fmt.Sprintf("%04d-%02d", year, month))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeviceDailyTotal
	for rows.Next() {
		var id, day string
		var kwh float64
		if err := rows.Scan(&id, &day, &kwh); err != nil {
			return nil, err
		}
		if len(day) < 10 {
			continue
		}
		d, err := time.Parse("2006-01-02", day)
		if err != nil {
			continue
		}
		out = append(out, DeviceDailyTotal{DeviceID: id, Day: d.Day(), KWh: kwh})
	}
	return out, rows.Err()
}

// GetDailyEnergy returns daily energy totals for a device within a given
// year/month, ordered by day ascending.
func (s *Store) GetDailyEnergy(deviceID string, year, month int) ([]DailyEnergy, error) {
	rows, err := s.db.Query(`
		SELECT day, energy_kwh
		FROM device_daily_energy
		WHERE device_id = ? AND day LIKE ? || '-%'
		ORDER BY day ASC
	`, deviceID, fmt.Sprintf("%04d-%02d", year, month))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []DailyEnergy
	for rows.Next() {
		var de DailyEnergy
		var day string
		if err := rows.Scan(&day, &de.KWh); err != nil {
			return nil, err
		}
		parsed, err := time.Parse("2006-01-02", day)
		if err != nil {
			continue
		}
		de.Year = parsed.Year()
		de.Month = int(parsed.Month())
		de.Day = parsed.Day()
		result = append(result, de)
	}
	if result == nil {
		result = []DailyEnergy{}
	}
	return result, rows.Err()
}
