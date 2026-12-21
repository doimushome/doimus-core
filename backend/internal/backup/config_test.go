package backup

import (
	"strings"
	"testing"

	"github.com/doimus/backend/internal/registry"
)

func validS3Config() ScheduleConfig {
	cfg := DefaultScheduleConfig()
	cfg.Enabled = true
	cfg.S3 = S3Config{
		Endpoint:        "https://r2.example.com",
		Region:          "auto",
		Bucket:          "backups",
		Prefix:          "doimus-backups/",
		AccessKeyID:     "access-key",
		SecretAccessKey: "secret-key",
	}
	cfg.Passphrase = "passphrase"
	return cfg
}

func validWebDAVConfig() ScheduleConfig {
	cfg := DefaultScheduleConfig()
	cfg.Enabled = true
	cfg.Destination = "webdav"
	cfg.Mode = "safe"
	cfg.WebDAV = WebDAVConfig{
		URL:      "https://cloud.example.com/dav/backups/",
		Username: "user",
		Password: "password",
	}
	return cfg
}

func TestScheduleConfigValidation(t *testing.T) {
	if err := validS3Config().Validate(); err != nil {
		t.Fatalf("valid S3 config rejected: %v", err)
	}
	if err := validWebDAVConfig().Validate(); err != nil {
		t.Fatalf("valid WebDAV config rejected: %v", err)
	}

	cases := []struct {
		name string
		cfg  func() ScheduleConfig
		want string
	}{
		{"bad time", func() ScheduleConfig { c := validS3Config(); c.Time = "25:00"; return c }, "HH:MM"},
		{"bad frequency", func() ScheduleConfig { c := validS3Config(); c.Frequency = "hourly"; return c }, "frequency"},
		{"bad weekday", func() ScheduleConfig { c := validS3Config(); c.Frequency = "weekly"; c.Weekday = "funday"; return c }, "weekday"},
		{"day out of range", func() ScheduleConfig { c := validS3Config(); c.Frequency = "monthly"; c.DayOfMonth = 31; return c }, "day_of_month"},
		{"bad timezone", func() ScheduleConfig { c := validS3Config(); c.Timezone = "Mars/Olympus"; return c }, "timezone"},
		{"migration needs passphrase", func() ScheduleConfig { c := validS3Config(); c.Mode = "migration"; c.Passphrase = ""; return c }, "passphrase"},
		{"insecure endpoint", func() ScheduleConfig { c := validS3Config(); c.S3.Endpoint = "http://example.com"; return c }, "https://"},
		{"missing bucket", func() ScheduleConfig { c := validS3Config(); c.S3.Bucket = ""; return c }, "bucket"},
		{"webdav insecure", func() ScheduleConfig { c := validWebDAVConfig(); c.WebDAV.URL = "http://example.com/dav/"; return c }, "https://"},
		{"retention", func() ScheduleConfig { c := validS3Config(); c.Retention = 0; return c }, "retention"},
	}
	for _, tc := range cases {
		err := tc.cfg().Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v; want error containing %q", tc.name, err, tc.want)
		}
	}
	if err := validWebDAVConfig().Validate(); err != nil {
		t.Fatalf("valid HTTPS WebDAV config rejected: %v", err)
	}
	local := validWebDAVConfig()
	local.WebDAV.URL = "http://127.0.0.1:8080/dav/"
	if err := local.Validate(); err != nil {
		t.Fatalf("loopback http should be accepted for tests: %v", err)
	}
}

func TestScheduleConfigRedactionAndSecretMerging(t *testing.T) {
	store, err := registry.NewStore(":memory:", "hub-secret")
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	cfg := validS3Config()
	cfg.Mode = "migration"
	cfg.WebDAV = WebDAVConfig{URL: "https://cloud.example.com/dav/", Username: "u", Password: "webdav-secret"}
	if err := SaveScheduleConfig(store, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	loaded, err := LoadScheduleConfig(store)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if loaded.S3.SecretAccessKey != "secret-key" || loaded.Passphrase != "passphrase" || loaded.WebDAV.Password != "webdav-secret" {
		t.Fatalf("secrets not round-tripped: %+v", loaded)
	}
	if err := SaveRunState(store, RunState{LastSlotKey: "daily:2026-06-15T03:30", LastStatus: "ok"}); err != nil {
		t.Fatalf("save state: %v", err)
	}
	state, err := LoadRunState(store)
	if err != nil || state.LastSlotKey != "daily:2026-06-15T03:30" || state.LastStatus != "ok" {
		t.Fatalf("state round trip = %+v, %v", state, err)
	}

	redacted := loaded.Redacted()
	if redacted.Passphrase != registry.SecretSentinel || redacted.S3.SecretAccessKey != registry.SecretSentinel || redacted.WebDAV.Password != registry.SecretSentinel {
		t.Fatalf("redacted config still carries secrets: %+v", redacted)
	}
	merged := mergeConfigSecrets(redacted, loaded)
	if merged.Passphrase != "passphrase" || merged.S3.SecretAccessKey != "secret-key" || merged.WebDAV.Password != "webdav-secret" {
		t.Fatalf("sentinel merge lost secrets: %+v", merged)
	}

	replacement := redacted
	replacement.Passphrase = "new-pass"
	replacement.S3.SecretAccessKey = "new-key"
	replacement.WebDAV.Password = ""
	merged = mergeConfigSecrets(replacement, loaded)
	if merged.Passphrase != "new-pass" || merged.S3.SecretAccessKey != "new-key" || merged.WebDAV.Password != "" {
		t.Fatalf("secret replacement/clear failed: %+v", merged)
	}
}
