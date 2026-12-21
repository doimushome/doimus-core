package backup

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/doimus/backend/internal/registry"
)

const (
	// ScheduleConfigKey is the encrypted hub_config key holding ScheduleConfig.
	ScheduleConfigKey = "backup_schedule_config"
	// RunStateKey is the encrypted hub_config key holding RunState.
	RunStateKey = "backup_schedule_state"
)

type S3Config struct {
	Endpoint        string `json:"endpoint"`
	Region          string `json:"region"`
	Bucket          string `json:"bucket"`
	Prefix          string `json:"prefix"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key,omitempty"`
}

type WebDAVConfig struct {
	URL      string `json:"url"`
	Username string `json:"username"`
	Password string `json:"password,omitempty"`
}

type ScheduleConfig struct {
	Enabled     bool         `json:"enabled"`
	Frequency   string       `json:"frequency"`
	Time        string       `json:"time"`
	Weekday     string       `json:"weekday,omitempty"`
	DayOfMonth  int          `json:"day_of_month,omitempty"`
	Timezone    string       `json:"timezone,omitempty"`
	Mode        string       `json:"mode"`
	Passphrase  string       `json:"passphrase,omitempty"`
	Destination string       `json:"destination"`
	Retention   int          `json:"retention"`
	S3          S3Config     `json:"s3"`
	WebDAV      WebDAVConfig `json:"webdav"`
}

type RunState struct {
	LastSlotKey     string `json:"last_slot_key,omitempty"`
	LastRunAt       string `json:"last_run_at,omitempty"`
	LastStatus      string `json:"last_status,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	LastFilename    string `json:"last_filename,omitempty"`
	LastSize        int64  `json:"last_size,omitempty"`
	LastDestination string `json:"last_destination,omitempty"`
	LastMode        string `json:"last_mode,omitempty"`
}

type ScheduleStatus struct {
	Running         bool   `json:"running"`
	NextRunAt       string `json:"next_run_at,omitempty"`
	LastRunAt       string `json:"last_run_at,omitempty"`
	LastStatus      string `json:"last_status,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	LastFilename    string `json:"last_filename,omitempty"`
	LastSize        int64  `json:"last_size,omitempty"`
	LastDestination string `json:"last_destination,omitempty"`
	LastMode        string `json:"last_mode,omitempty"`
}

type ScheduleResponse struct {
	Config ScheduleConfig `json:"config"`
	Status ScheduleStatus `json:"status"`
}

func DefaultScheduleConfig() ScheduleConfig {
	return ScheduleConfig{
		Frequency:   "daily",
		Time:        "03:30",
		Weekday:     "sun",
		DayOfMonth:  1,
		Mode:        "safe",
		Destination: "s3",
		Retention:   3,
		S3:          S3Config{Region: "auto", Prefix: "doimus-backups/"},
	}
}

func LoadScheduleConfig(store *registry.Store) (ScheduleConfig, error) {
	cfg := DefaultScheduleConfig()
	raw, err := store.GetEncryptedConfig(ScheduleConfigKey)
	if err != nil {
		return cfg, fmt.Errorf("read backup schedule config: %w", err)
	}
	if raw == "" {
		return cfg, nil
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return cfg, fmt.Errorf("parse backup schedule config: %w", err)
	}
	return cfg, nil
}

func SaveScheduleConfig(store *registry.Store, cfg ScheduleConfig) error {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("encode backup schedule config: %w", err)
	}
	return store.SetEncryptedConfig(ScheduleConfigKey, string(raw))
}

func LoadRunState(store *registry.Store) (RunState, error) {
	var state RunState
	raw, err := store.GetEncryptedConfig(RunStateKey)
	if err != nil {
		return state, fmt.Errorf("read backup schedule state: %w", err)
	}
	if raw == "" {
		return state, nil
	}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return state, fmt.Errorf("parse backup schedule state: %w", err)
	}
	return state, nil
}

func SaveRunState(store *registry.Store, state RunState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode backup schedule state: %w", err)
	}
	return store.SetEncryptedConfig(RunStateKey, string(raw))
}

func (c ScheduleConfig) Redacted() ScheduleConfig {
	out := c
	if out.Passphrase != "" {
		out.Passphrase = registry.SecretSentinel
	}
	if out.S3.SecretAccessKey != "" {
		out.S3.SecretAccessKey = registry.SecretSentinel
	}
	if out.WebDAV.Password != "" {
		out.WebDAV.Password = registry.SecretSentinel
	}
	return out
}

func mergeConfigSecrets(incoming, existing ScheduleConfig) ScheduleConfig {
	out := incoming
	if registry.IsSecretSentinel(out.Passphrase) {
		out.Passphrase = existing.Passphrase
	}
	if registry.IsSecretSentinel(out.S3.SecretAccessKey) {
		out.S3.SecretAccessKey = existing.S3.SecretAccessKey
	}
	if registry.IsSecretSentinel(out.WebDAV.Password) {
		out.WebDAV.Password = existing.WebDAV.Password
	}
	return out
}

func (c ScheduleConfig) Validate() error {
	var errs []string
	add := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }

	if _, _, ok := ParseClock(c.Time); !ok {
		add("time must be in HH:MM format")
	}
	switch c.Frequency {
	case "daily":
	case "weekly":
		if _, ok := weekdayValue(c.Weekday); !ok {
			add("weekday must be mon..sun")
		}
	case "monthly":
		if c.DayOfMonth < 1 || c.DayOfMonth > 28 {
			add("day_of_month must be between 1 and 28")
		}
	default:
		add("frequency must be daily, weekly or monthly")
	}
	if strings.TrimSpace(c.Timezone) != "" {
		if _, err := time.LoadLocation(strings.TrimSpace(c.Timezone)); err != nil {
			add("timezone is not a valid IANA zone")
		}
	}
	switch c.Mode {
	case "safe":
	case "migration":
		if c.Passphrase == "" {
			add("migration backups require a passphrase")
		}
	default:
		add("mode must be safe or migration")
	}
	if c.Retention < 1 || c.Retention > 60 {
		add("retention must be between 1 and 60")
	}

	switch c.Destination {
	case "s3":
		if _, err := secureURL(c.S3.Endpoint, "S3 endpoint"); err != nil {
			add("%v", err)
		}
		if strings.TrimSpace(c.S3.Region) == "" {
			add("S3 region is required")
		}
		if strings.TrimSpace(c.S3.Bucket) == "" {
			add("S3 bucket is required")
		}
		if strings.TrimSpace(c.S3.AccessKeyID) == "" {
			add("S3 access key ID is required")
		}
		if c.S3.SecretAccessKey == "" {
			add("S3 secret access key is required")
		}
	case "webdav":
		if _, err := secureURL(c.WebDAV.URL, "WebDAV URL"); err != nil {
			add("%v", err)
		}
		if strings.TrimSpace(c.WebDAV.Username) == "" {
			add("WebDAV username is required")
		}
		if c.WebDAV.Password == "" {
			add("WebDAV password is required")
		}
	default:
		add("destination must be s3 or webdav")
	}

	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func secureURL(raw, label string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%s is required", label)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return nil, fmt.Errorf("%s is not a valid URL", label)
	}
	if parsed.Scheme == "https" {
		return parsed, nil
	}
	if parsed.Scheme == "http" && isLoopbackHost(parsed.Hostname()) {
		return parsed, nil
	}
	return nil, fmt.Errorf("%s must start with https://", label)
}

func isLoopbackHost(host string) bool {
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

func normalizePrefix(prefix string) string {
	value := strings.TrimSpace(prefix)
	value = strings.TrimLeft(value, "/")
	if value != "" && !strings.HasSuffix(value, "/") {
		value += "/"
	}
	return value
}
