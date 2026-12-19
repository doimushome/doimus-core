package registry

import (
	"database/sql"
	"fmt"
	"strconv"

	"github.com/doimus/backend/internal/crypto"
)

// randomID returns a short random identifier used for the persistent hub id.
func randomID() string {
	return crypto.RandomID()[:12]
}

// GetEncryptedConfig retrieves and decrypts a config value by key.
// Returns empty string if the key doesn't exist.
func (s *Store) GetEncryptedConfig(key string) (string, error) {
	var encrypted string
	err := s.db.QueryRow(`SELECT value FROM hub_config WHERE key = ?`, key).Scan(&encrypted)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", err
	}
	if encrypted == "" {
		return "", nil
	}
	return crypto.Decrypt(encrypted, s.secret)
}

// SetEncryptedConfig encrypts and stores a config value by key.
func (s *Store) SetEncryptedConfig(key, value string) error {
	encrypted, err := crypto.Encrypt(value, s.secret)
	if err != nil {
		return fmt.Errorf("encrypt config: %w", err)
	}
	_, err = s.db.Exec(`
		INSERT INTO hub_config (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, encrypted)
	return err
}

// DeleteEncryptedConfig removes a config entry by key.
func (s *Store) DeleteEncryptedConfig(key string) error {
	_, err := s.db.Exec(`DELETE FROM hub_config WHERE key = ?`, key)
	return err
}

// HubConfigKeyHubID is the hub_config key holding the persistent hub identifier.
const HubConfigKeyHubID = "hub_id"

// Hub coordinates — the hub's own position, shared by every consumer that
// needs it (weather forecasts, sun position, sunrise/sunset triggers,
// adaptive lighting). Stored as decimal degrees, e.g. "45.464204".
const HubConfigKeyLatitude = "hub_latitude"
const HubConfigKeyLongitude = "hub_longitude"

// Legacy weather-scoped aliases. Reads fall back to these so existing hubs
// keep working without re-onboarding; writes always go to the hub_* keys.
const legacyKeyLatitude = "weather_latitude"
const legacyKeyLongitude = "weather_longitude"

// GetHubCoordinates returns the hub's position, preferring the hub_* keys
// and falling back to the legacy weather_* keys on hubs that predate them.
// ok is false when neither key holds a parseable value.
func (s *Store) GetHubCoordinates() (lat, lon float64, ok bool) {
	latStr, _ := s.GetEncryptedConfig(HubConfigKeyLatitude)
	lonStr, _ := s.GetEncryptedConfig(HubConfigKeyLongitude)
	if latStr == "" {
		latStr, _ = s.GetEncryptedConfig(legacyKeyLatitude)
	}
	if lonStr == "" {
		lonStr, _ = s.GetEncryptedConfig(legacyKeyLongitude)
	}
	lat, errLat := parseCoordinate(latStr)
	lon, errLon := parseCoordinate(lonStr)
	if errLat != nil || errLon != nil {
		return 0, 0, false
	}
	return lat, lon, true
}

// SetHubCoordinates stores the hub's position under the canonical hub_* keys.
func (s *Store) SetHubCoordinates(lat, lon float64) error {
	if err := s.SetEncryptedConfig(HubConfigKeyLatitude, formatCoordinate(lat)); err != nil {
		return err
	}
	return s.SetEncryptedConfig(HubConfigKeyLongitude, formatCoordinate(lon))
}

func parseCoordinate(v string) (float64, error) {
	if v == "" {
		return 0, fmt.Errorf("empty coordinate")
	}
	return strconv.ParseFloat(v, 64)
}

func formatCoordinate(v float64) string {
	return strconv.FormatFloat(v, 'f', 6, 64)
}

// HubConfigKeyPaired records the first successful pairing. Once set, the
// first-run PIN claim window is permanently closed (see setupPinHandler).
const HubConfigKeyPaired = "paired_at"

// GetOrCreateHubID returns the persistent hub identifier, generating and
// storing one the first time it is called. The value is stable across restarts
// so plugins (e.g. ntfy) can build per-hub topics.
func (s *Store) GetOrCreateHubID() (string, error) {
	id, err := s.GetEncryptedConfig(HubConfigKeyHubID)
	if err != nil {
		return "", err
	}
	if id != "" {
		return id, nil
	}

	id = randomID()
	if err := s.SetEncryptedConfig(HubConfigKeyHubID, id); err != nil {
		return "", err
	}
	return id, nil
}
