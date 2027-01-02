package registry

import (
	"database/sql"
	"fmt"
	"math"
	"time"
)

// UsageCounter is one cumulative utility register reported by a device.
type UsageCounter struct {
	DeviceID  string
	Commodity string
	Metric    string
	Value     float64
}

// UsageDaily is one commodity/metric total for a local calendar day.
type UsageDaily struct {
	Date  string  `json:"date"`
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
}

// UsageMonthly is one commodity/metric total for a calendar month.
type UsageMonthly struct {
	Year  int     `json:"year"`
	Month int     `json:"month"`
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
}

// UsagePeriod is an explicitly bounded bill or allocation period. Unlike
// counter deltas, it can describe a yearly shared-water bill or a manual read
// without pretending the whole amount was consumed on the sync day.
type UsagePeriod struct {
	ID        int64     `json:"id"`
	DeviceID  string    `json:"device_id"`
	Commodity string    `json:"commodity"`
	Metric    string    `json:"metric"`
	Unit      string    `json:"unit"`
	StartDate string    `json:"start_date"`
	EndDate   string    `json:"end_date"`
	Usage     float64   `json:"usage"`
	Cost      *float64  `json:"cost,omitempty"`
	Currency  string    `json:"currency,omitempty"`
	Source    string    `json:"source"`
	Label     string    `json:"label,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// RecordUsageDelta applies the same baseline/reset rules as electricity
// energy deltas, but keeps each commodity and metric in its own series.
func (s *Store) RecordUsageDelta(counter UsageCounter, sampledAt time.Time) error {
	current := counter.Value
	if math.IsNaN(current) || math.IsInf(current, 0) || current < 0 {
		return nil
	}

	var lastValue float64
	var pending sql.NullFloat64
	err := s.db.QueryRow(`
		SELECT last_value, pending_value
		FROM device_usage_tracker
		WHERE device_id = ? AND commodity = ? AND metric = ?
	`, counter.DeviceID, counter.Commodity, counter.Metric).Scan(&lastValue, &pending)

	if err == sql.ErrNoRows {
		_, err = s.db.Exec(`
			INSERT INTO device_usage_tracker
				(device_id, commodity, metric, last_value, last_value_at)
			VALUES (?, ?, ?, ?, ?)
		`, counter.DeviceID, counter.Commodity, counter.Metric, current, sampledAt.UTC())
		return err
	}
	if err != nil {
		return fmt.Errorf("query usage tracker: %w", err)
	}

	if pending.Valid {
		if current >= lastValue {
			if _, err = s.db.Exec(`
				UPDATE device_usage_tracker SET pending_value = NULL
				WHERE device_id = ? AND commodity = ? AND metric = ?
			`, counter.DeviceID, counter.Commodity, counter.Metric); err != nil {
				return err
			}
		} else {
			_, err = s.db.Exec(`
				UPDATE device_usage_tracker
				SET last_value = ?, pending_value = NULL, last_value_at = ?
				WHERE device_id = ? AND commodity = ? AND metric = ?
			`, current, sampledAt.UTC(), counter.DeviceID, counter.Commodity, counter.Metric)
			return err
		}
	}

	delta := current - lastValue
	if delta == 0 {
		return nil
	}
	if delta < 0 {
		_, err = s.db.Exec(`
			UPDATE device_usage_tracker SET pending_value = ?
			WHERE device_id = ? AND commodity = ? AND metric = ?
		`, current, counter.DeviceID, counter.Commodity, counter.Metric)
		return err
	}

	year, month, _ := sampledAt.Date()
	day := sampledAt.Format("2006-01-02")
	ts := sampledAt.UTC()

	if _, err = s.db.Exec(`
		INSERT INTO device_monthly_usage
			(device_id, commodity, metric, year, month, usage, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(device_id, commodity, metric, year, month) DO UPDATE SET
			usage = usage + excluded.usage,
			updated_at = excluded.updated_at
	`, counter.DeviceID, counter.Commodity, counter.Metric, year, int(month), delta, ts); err != nil {
		return fmt.Errorf("upsert monthly usage: %w", err)
	}

	if _, err = s.db.Exec(`
		INSERT INTO device_daily_usage
			(device_id, commodity, metric, day, usage, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(device_id, commodity, metric, day) DO UPDATE SET
			usage = usage + excluded.usage,
			updated_at = excluded.updated_at
	`, counter.DeviceID, counter.Commodity, counter.Metric, day, delta, ts); err != nil {
		return fmt.Errorf("upsert daily usage: %w", err)
	}

	_, err = s.db.Exec(`
		UPDATE device_usage_tracker
		SET last_value = ?, pending_value = NULL, last_value_at = ?
		WHERE device_id = ? AND commodity = ? AND metric = ?
	`, current, ts, counter.DeviceID, counter.Commodity, counter.Metric)
	return err
}

// GetDailyUsage returns daily totals for one commodity/metric and month.
func (s *Store) GetDailyUsage(deviceID, commodity, metric string, year, month int) ([]UsageDaily, error) {
	rows, err := s.db.Query(`
		SELECT day, usage
		FROM device_daily_usage
		WHERE device_id = ? AND commodity = ? AND metric = ?
		  AND day LIKE ? || '-%'
		ORDER BY day ASC
	`, deviceID, commodity, metric, fmt.Sprintf("%04d-%02d", year, month))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	unit := UsageUnit(commodity, metric)
	out := make([]UsageDaily, 0)
	for rows.Next() {
		var row UsageDaily
		if err := rows.Scan(&row.Date, &row.Value); err != nil {
			return nil, err
		}
		row.Unit = unit
		out = append(out, row)
	}
	return out, rows.Err()
}

// GetMonthlyUsage returns monthly totals for one commodity/metric, newest first.
func (s *Store) GetMonthlyUsage(deviceID, commodity, metric string, limit int) ([]UsageMonthly, error) {
	if limit <= 0 {
		limit = 24
	}
	rows, err := s.db.Query(`
		SELECT year, month, usage
		FROM device_monthly_usage
		WHERE device_id = ? AND commodity = ? AND metric = ?
		ORDER BY year DESC, month DESC
		LIMIT ?
	`, deviceID, commodity, metric, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	unit := UsageUnit(commodity, metric)
	out := make([]UsageMonthly, 0)
	for rows.Next() {
		var row UsageMonthly
		if err := rows.Scan(&row.Year, &row.Month, &row.Value); err != nil {
			return nil, err
		}
		row.Unit = unit
		out = append(out, row)
	}
	return out, rows.Err()
}

// SaveUsagePeriod inserts or updates an explicitly bounded bill/allocation period.
func (s *Store) SaveUsagePeriod(period *UsagePeriod) error {
	if period == nil {
		return fmt.Errorf("usage period is required")
	}
	if period.Source == "" {
		period.Source = "manual"
	}
	period.Unit = UsageUnit(period.Commodity, period.Metric)
	now := time.Now().UTC()
	if period.CreatedAt.IsZero() {
		period.CreatedAt = now
	}
	period.UpdatedAt = now

	_, err := s.db.Exec(`
		INSERT INTO device_usage_periods
			(device_id, commodity, metric, start_date, end_date, usage, cost,
			 currency, source, label, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(device_id, commodity, metric, start_date, end_date, source)
		DO UPDATE SET
			usage = excluded.usage,
			cost = excluded.cost,
			currency = excluded.currency,
			label = excluded.label,
			updated_at = excluded.updated_at
	`, period.DeviceID, period.Commodity, period.Metric,
		period.StartDate, period.EndDate, period.Usage, period.Cost,
		period.Currency, period.Source, period.Label,
		period.CreatedAt, period.UpdatedAt)
	if err != nil {
		return fmt.Errorf("save usage period: %w", err)
	}

	return s.db.QueryRow(`
		SELECT id, created_at, updated_at
		FROM device_usage_periods
		WHERE device_id = ? AND commodity = ? AND metric = ?
		  AND start_date = ? AND end_date = ? AND source = ?
	`, period.DeviceID, period.Commodity, period.Metric,
		period.StartDate, period.EndDate, period.Source,
	).Scan(&period.ID, &period.CreatedAt, &period.UpdatedAt)
}

// ListUsagePeriods returns bill/allocation periods, newest period first.
func (s *Store) ListUsagePeriods(deviceID, commodity string, limit int) ([]UsagePeriod, error) {
	if limit <= 0 {
		limit = 100
	}
	query := `
		SELECT id, device_id, commodity, metric, start_date, end_date,
		       usage, cost, currency, source, label, created_at, updated_at
		FROM device_usage_periods
		WHERE device_id = ?`
	args := []any{deviceID}
	if commodity != "" {
		query += ` AND commodity = ?`
		args = append(args, commodity)
	}
	query += ` ORDER BY start_date DESC, end_date DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]UsagePeriod, 0)
	for rows.Next() {
		var p UsagePeriod
		if err := rows.Scan(
			&p.ID, &p.DeviceID, &p.Commodity, &p.Metric,
			&p.StartDate, &p.EndDate, &p.Usage, &p.Cost, &p.Currency,
			&p.Source, &p.Label, &p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, err
		}
		p.Unit = UsageUnit(p.Commodity, p.Metric)
		out = append(out, p)
	}
	return out, rows.Err()
}
