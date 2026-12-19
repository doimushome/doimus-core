package main

import (
	"log/slog"
	"testing"
)

func TestResolveLogLevel(t *testing.T) {
	cases := []struct {
		env  string
		raw  string
		want slog.Level
		warn bool
	}{
		// Unset: development=debug, production=info.
		{env: "development", raw: "", want: slog.LevelDebug},
		{env: "production", raw: "", want: slog.LevelInfo},

		// A valid value always wins, in either environment, case-insensitively.
		{env: "development", raw: "warn", want: slog.LevelWarn},
		{env: "production", raw: "debug", want: slog.LevelDebug},
		{env: "production", raw: "ERROR", want: slog.LevelError},

		// An unrecognised value falls back to the default and is reported.
		{env: "development", raw: "verbose", want: slog.LevelDebug, warn: true},
		{env: "production", raw: "verbose", want: slog.LevelInfo, warn: true},
	}

	for _, c := range cases {
		got, warned := resolveLogLevel(c.env, c.raw)
		if got != c.want || warned != c.warn {
			t.Errorf("resolveLogLevel(%q, %q) = (%v, %v); want (%v, %v)",
				c.env, c.raw, got, warned, c.want, c.warn)
		}
	}
}
