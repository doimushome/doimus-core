package registry

import (
	"fmt"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// DeviceSample is a point-in-time snapshot of consumption and environment metrics for a device.
type DeviceSample struct {
	ID          int64
	DeviceID    string
	Power       *float64
	Current     *float64
	Voltage     *float64
	Energy      *float64
	Temperature *float64
	Humidity    *float64
	SampledAt   time.Time
}

// ConsumptionSample is the JSON-serializable API representation.
type ConsumptionSample struct {
	SampledAt   string   `json:"sampled_at"`
	Power       *float64 `json:"power"`
	Current     *float64 `json:"current"`
	Voltage     *float64 `json:"voltage"`
	Energy      *float64 `json:"energy"`
	Temperature *float64 `json:"temperature"`
	Humidity    *float64 `json:"humidity"`
}

// RecordDeviceSample inserts a sample.
func (s *Store) RecordDeviceSample(sample *DeviceSample) error {
	_, err := s.db.Exec(`
		INSERT INTO device_state_samples (device_id, power, current, voltage, energy, temperature, humidity, sampled_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, sample.DeviceID, sample.Power, sample.Current, sample.Voltage, sample.Energy, sample.Temperature, sample.Humidity, sample.SampledAt.UTC())
	if err != nil {
		return fmt.Errorf("insert sample: %w", err)
	}
	return nil
}

// GetDeviceSamples returns samples for one device in ascending time order.
func (s *Store) GetDeviceSamples(deviceID string, since time.Time, limit int) ([]ConsumptionSample, error) {
	rows, err := s.db.Query(`
		SELECT sampled_at, power, current, voltage, energy, temperature, humidity
		FROM device_state_samples
		WHERE device_id = ? AND sampled_at >= ?
		ORDER BY sampled_at ASC
		LIMIT ?
	`, deviceID, since.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []ConsumptionSample
	for rows.Next() {
		var cs ConsumptionSample
		var sampledAt time.Time
		if err := rows.Scan(&sampledAt, &cs.Power, &cs.Current, &cs.Voltage, &cs.Energy, &cs.Temperature, &cs.Humidity); err != nil {
			return nil, err
		}
		cs.SampledAt = sampledAt.Format(time.RFC3339Nano)
		result = append(result, cs)
	}
	return result, rows.Err()
}

// RollupMetrics lists the sample columns aggregated into hourly rollups.
var RollupMetrics = []string{"power", "current", "voltage", "energy", "temperature", "humidity"}

// ValidRollupMetric reports whether metric is a known sample metric.
func ValidRollupMetric(metric string) bool {
	for _, m := range RollupMetrics {
		if m == metric {
			return true
		}
	}
	return false
}

// SampleRollup is one hourly aggregate for a device metric.
type SampleRollup struct {
	BucketAt string  `json:"bucket_at"`
	Avg      float64 `json:"avg"`
	Min      float64 `json:"min"`
	Max      float64 `json:"max"`
	Count    int     `json:"count"`
}

// RollupDeviceSamples aggregates completed hourly buckets from the raw samples
// table into device_sample_rollups. Idempotent: re-running a bucket updates it.
func (s *Store) RollupDeviceSamples(now time.Time) error {
	cutoff := now.UTC().Truncate(time.Hour) // only complete hours
	for _, metric := range RollupMetrics {
		// metric is from the fixed RollupMetrics list, never user input.
		q := fmt.Sprintf(`
			INSERT INTO device_sample_rollups (device_id, metric, bucket_at, avg_val, min_val, max_val, sample_count)
			SELECT device_id,
			       '%s',
			       strftime('%%Y-%%m-%%d %%H:00:00', sampled_at),
			       AVG(%s), MIN(%s), MAX(%s), COUNT(%s)
			FROM device_state_samples
			WHERE %s IS NOT NULL AND sampled_at < ?
			GROUP BY device_id, strftime('%%Y-%%m-%%d %%H:00:00', sampled_at)
			ON CONFLICT(device_id, metric, bucket_at) DO UPDATE SET
				avg_val = excluded.avg_val,
				min_val = excluded.min_val,
				max_val = excluded.max_val,
				sample_count = excluded.sample_count
		`, metric, metric, metric, metric, metric, metric)
		if _, err := s.db.Exec(q, cutoff); err != nil {
			return fmt.Errorf("rollup %s: %w", metric, err)
		}
	}
	return nil
}

// GetDeviceRollups returns hourly aggregates for a device metric since the given time.
func (s *Store) GetDeviceRollups(deviceID, metric string, since time.Time) ([]SampleRollup, error) {
	rows, err := s.db.Query(`
		SELECT bucket_at, avg_val, min_val, max_val, sample_count
		FROM device_sample_rollups
		WHERE device_id = ? AND metric = ? AND bucket_at >= ?
		ORDER BY bucket_at ASC
	`, deviceID, metric, since.UTC().Format("2006-01-02 15:04:05"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SampleRollup{}
	for rows.Next() {
		var r SampleRollup
		var bucket time.Time
		if err := rows.Scan(&bucket, &r.Avg, &r.Min, &r.Max, &r.Count); err != nil {
			return nil, err
		}
		// The driver parses the DATETIME column into a time.Time; expose a
		// stable UTC RFC3339 string.
		r.BucketAt = bucket.UTC().Format(time.RFC3339)
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneDeviceRollups deletes hourly rollups older than 90 days.
func (s *Store) PruneDeviceRollups() error {
	_, err := s.db.Exec(`DELETE FROM device_sample_rollups WHERE bucket_at < datetime('now', '-90 days')`)
	return err
}

// PruneDeviceSamples deletes samples older than 48 hours (overlap margin).
//
// Previously called on every insert, which made each sample write pay a
// cross-device scan: the predicate is on sampled_at alone while the only index
// is (device_id, sampled_at). Now driven by the hourly maintenance loop.
func (s *Store) PruneDeviceSamples() error {
	_, err := s.db.Exec(`DELETE FROM device_state_samples WHERE sampled_at < datetime('now', '-48 hours')`)
	return err
}
