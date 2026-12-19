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

// PruneDeviceSamples deletes samples older than 48 hours (overlap margin).
//
// Previously called on every insert, which made each sample write pay a
// cross-device scan: the predicate is on sampled_at alone while the only index
// is (device_id, sampled_at). Now driven by the hourly maintenance loop.
func (s *Store) PruneDeviceSamples() error {
	_, err := s.db.Exec(`DELETE FROM device_state_samples WHERE sampled_at < datetime('now', '-48 hours')`)
	return err
}
