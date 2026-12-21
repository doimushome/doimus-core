package plugin

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func writeWebManifest(t *testing.T, dir, packageName, body string) {
	t.Helper()
	pkgDir := filepath.Join(dir, packageName)
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(body), 0o644); err != nil {
		t.Fatalf("write package.json: %v", err)
	}
}

func TestWebTarget(t *testing.T) {
	dir := t.TempDir()
	writeWebManifest(t, dir, "doimus-demo", `{"name":"doimus-demo","doimus":{"web":{"port":8790,"port_field":"port"}}}`)
	writeWebManifest(t, dir, "doimus-plain", `{"name":"doimus-plain"}`)

	m := &Manager{
		plugins: map[string]*Plugin{
			"p1": {
				ID:          "p1",
				PackageName: "doimus-demo",
				Status:      "running",
				Enabled:     true,
				Config:      map[string]any{},
			},
			"p2": {ID: "p2", PackageName: "doimus-plain", Status: "running", Enabled: true},
		},
		installDir: dir,
		log:        slog.New(slog.DiscardHandler),
	}

	port, err := m.WebTarget("doimus-demo")
	if err != nil || port != 8790 {
		t.Fatalf("default target = (%d, %v), want (8790, nil)", port, err)
	}

	m.plugins["p1"].Config["port"] = float64(9001)
	port, err = m.WebTarget("doimus-demo")
	if err != nil || port != 9001 {
		t.Fatalf("config override target = (%d, %v), want (9001, nil)", port, err)
	}

	m.plugins["p1"].Config["port"] = "9002"
	port, err = m.WebTarget("doimus-demo")
	if err != nil || port != 9002 {
		t.Fatalf("string override target = (%d, %v), want (9002, nil)", port, err)
	}

	m.plugins["p1"].Config["port"] = "not-a-port"
	port, err = m.WebTarget("doimus-demo")
	if err != nil || port != 8790 {
		t.Fatalf("invalid override should use manifest default: (%d, %v)", port, err)
	}

	m.plugins["p1"].Status = "stopped"
	if _, err := m.WebTarget("doimus-demo"); !errors.Is(err, ErrPluginWebUnavailable) {
		t.Fatalf("stopped plugin error = %v, want ErrPluginWebUnavailable", err)
	}
	m.plugins["p1"].Status = "running"
	m.plugins["p1"].Enabled = false
	if _, err := m.WebTarget("doimus-demo"); !errors.Is(err, ErrPluginWebUnavailable) {
		t.Fatalf("disabled plugin error = %v, want ErrPluginWebUnavailable", err)
	}

	if _, err := m.WebTarget("doimus-plain"); !errors.Is(err, ErrPluginWebNotConfigured) {
		t.Fatalf("no-web plugin error = %v, want ErrPluginWebNotConfigured", err)
	}
	if _, err := m.WebTarget("missing"); !errors.Is(err, ErrInvalidPackageName) {
		t.Fatalf("missing plugin error = %v, want ErrInvalidPackageName", err)
	}
}
