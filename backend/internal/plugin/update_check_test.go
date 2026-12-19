package plugin

import (
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func commitFile(t *testing.T, dir, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", msg)
	return gitRun(t, dir, "rev-parse", "HEAD")
}

// TestCheckUpdate_GitPlugin verifies that update detection compares commits:
// the installed clone is behind the remote's HEAD after a new push.
func TestCheckUpdate_GitPlugin(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on this system")
	}

	remoteDir := t.TempDir()
	gitRun(t, remoteDir, "init")
	gitRun(t, remoteDir, "config", "user.name", "Test User")
	gitRun(t, remoteDir, "config", "user.email", "test@test.com")
	first := commitFile(t, remoteDir, "package.json", `{"name":"doimus-update-check","version":"1.0.0","main":"index.js"}`, "v1")

	installDir := t.TempDir()
	pluginDir := filepath.Join(installDir, "doimus-update-check")
	repoURL := "file://" + remoteDir
	if out, err := exec.Command("git", "clone", repoURL, pluginDir).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}

	m := &Manager{
		plugins:    make(map[string]*Plugin),
		sandboxes:  make(map[string]*Sandbox),
		hub:        mockHub{},
		installDir: installDir,
		log:        slog.New(slog.DiscardHandler),
	}
	m.plugins["p1"] = &Plugin{
		ID:          "p1",
		PackageName: "doimus-update-check",
		Repository:  repoURL,
		Source:      "git",
		Version:     "1.0.0",
	}

	// Up to date before any new push.
	info := m.CheckUpdate("p1")
	if info.UpdateAvailable {
		t.Fatalf("UpdateAvailable = true before remote moved; current=%s latest=%s", info.CurrentCommit, info.LatestCommit)
	}
	if info.CurrentCommit != first || info.LatestCommit != first {
		t.Fatalf("commits = %q/%q; want %q", info.CurrentCommit, info.LatestCommit, first)
	}

	// A new commit on the remote makes an update available.
	m.forgetUpdateCheck("p1")
	second := commitFile(t, remoteDir, "package.json", `{"name":"doimus-update-check","version":"1.1.0","main":"index.js"}`, "v1.1")

	info = m.CheckUpdate("p1")
	if !info.UpdateAvailable {
		t.Fatalf("UpdateAvailable = false after remote moved; current=%s latest=%s", info.CurrentCommit, info.LatestCommit)
	}
	if info.CurrentCommit != first || info.LatestCommit != second {
		t.Fatalf("commits = %q/%q; want %q/%q", info.CurrentCommit, info.LatestCommit, first, second)
	}
}

// TestCheckUpdate_LocalPlugin verifies local dev plugins are never reported as
// having an available update.
func TestCheckUpdate_LocalPlugin(t *testing.T) {
	m := &Manager{
		plugins:    make(map[string]*Plugin),
		sandboxes:  make(map[string]*Sandbox),
		hub:        mockHub{},
		installDir: t.TempDir(),
		log:        slog.New(slog.DiscardHandler),
	}
	m.plugins["local"] = &Plugin{
		ID:          "local",
		PackageName: "doimus-local",
		Repository:  "local",
		Source:      "local",
	}

	info := m.CheckUpdate("local")
	if info.UpdateAvailable {
		t.Errorf("UpdateAvailable = true for a local plugin")
	}
	if info.Error != "" {
		t.Errorf("Error = %q; want empty for a local plugin", info.Error)
	}
}

// TestCheckUpdates_Sorted verifies the batch check covers every plugin in a
// stable order and never errors out a non-git plugin.
func TestCheckUpdates_Sorted(t *testing.T) {
	m := &Manager{
		plugins:    make(map[string]*Plugin),
		sandboxes:  make(map[string]*Sandbox),
		hub:        mockHub{},
		installDir: t.TempDir(),
		log:        slog.New(slog.DiscardHandler),
	}
	m.plugins["b"] = &Plugin{ID: "b", PackageName: "b", Repository: "local", Source: "local"}
	m.plugins["a"] = &Plugin{ID: "a", PackageName: "a", Repository: "local", Source: "local"}

	updates := m.CheckUpdates()
	if len(updates) != 2 {
		t.Fatalf("len(updates) = %d; want 2", len(updates))
	}
	if updates[0].PluginID != "a" || updates[1].PluginID != "b" {
		t.Errorf("order = %q, %q; want a, b", updates[0].PluginID, updates[1].PluginID)
	}
}
