package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
)

type serviceFixture struct {
	dir        string
	store      *registry.Store
	svc        *Service
	webdav     *httptest.Server
	now        time.Time
	mu         sync.Mutex
	uploaded   map[string][]byte
	putCount   int
	putHandler func(w http.ResponseWriter, r *http.Request, body []byte) bool
}

func newServiceFixture(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte) bool) *serviceFixture {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "doimus.db")
	store, err := registry.NewStore(dbPath, "hub-secret")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("server:\n  port: 8765\n  secret: hub-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	installDir := filepath.Join(dir, "plugins")
	pluginData := filepath.Join(dir, "plugin-data")
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pluginData, 0o770); err != nil {
		t.Fatal(err)
	}
	f := &serviceFixture{
		dir:        dir,
		store:      store,
		now:        time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC),
		uploaded:   map[string][]byte{},
		putHandler: handler,
	}
	f.webdav = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.Method {
		case "MKCOL":
			w.WriteHeader(http.StatusCreated)
		case "PROPFIND":
			w.WriteHeader(http.StatusMultiStatus)
			io.WriteString(w, `<?xml version="1.0"?><d:multistatus xmlns:d="DAV:"><d:response><d:href>/backups/</d:href></d:response></d:multistatus>`)
		case http.MethodPut:
			f.mu.Lock()
			f.putCount++
			f.mu.Unlock()
			if f.putHandler != nil && f.putHandler(w, r, body) {
				return
			}
			f.mu.Lock()
			f.uploaded[r.URL.Path] = body
			f.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(f.webdav.Close)

	svc := NewService(ServiceConfig{
		Store:         store,
		DBPath:        dbPath,
		ConfigPath:    filepath.Join(dir, "config.yaml"),
		Version:       "1.0.0",
		InstallDir:    installDir,
		PluginDataDir: pluginData,
		DataDir:       dir,
		HubTimezone:   time.UTC,
		Log:           slog.New(slog.DiscardHandler),
		Now:           func() time.Time { return f.now },
		RetryDelay:    time.Millisecond,
	})
	f.svc = svc
	return f
}

func (f *serviceFixture) webdavConfig() ScheduleConfig {
	cfg := DefaultScheduleConfig()
	cfg.Enabled = true
	cfg.Frequency = "daily"
	cfg.Time = "03:30"
	cfg.Timezone = "UTC"
	cfg.Mode = "safe"
	cfg.Passphrase = "backup-secret"
	cfg.Destination = "webdav"
	cfg.Retention = 2
	cfg.WebDAV = WebDAVConfig{
		URL:      f.webdav.URL + "/backups/",
		Username: "user",
		Password: "webdav-pass",
	}
	return cfg
}

func waitForCondition(t *testing.T, timeout time.Duration, label string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", label)
}

func TestServiceSeedsSlotAndDoesNotRunOnFirstTick(t *testing.T) {
	f := newServiceFixture(t, nil)
	cfg := f.webdavConfig()
	if err := SaveScheduleConfig(f.store, cfg); err != nil {
		t.Fatal(err)
	}
	f.svc.tick(context.Background())
	state, err := LoadRunState(f.store)
	if err != nil {
		t.Fatal(err)
	}
	if state.LastSlotKey != "daily:2026-06-15T03:30" {
		t.Fatalf("seeded slot = %q", state.LastSlotKey)
	}
	f.mu.Lock()
	count := f.putCount
	f.mu.Unlock()
	if count != 0 {
		t.Fatalf("first tick uploaded %d backups; want 0", count)
	}
	f.svc.wg.Wait()
}

func TestServiceCatchesUpMissedSlotAndUploadsRestorableArchive(t *testing.T) {
	f := newServiceFixture(t, nil)
	cfg := f.webdavConfig()
	if err := SaveScheduleConfig(f.store, cfg); err != nil {
		t.Fatal(err)
	}
	if err := SaveRunState(f.store, RunState{LastSlotKey: "daily:2026-06-14T03:30"}); err != nil {
		t.Fatal(err)
	}
	f.svc.tick(context.Background())
	waitForCondition(t, 5*time.Second, "backup upload", func() bool {
		state, _ := LoadRunState(f.store)
		return state.LastStatus == "ok"
	})
	f.svc.wg.Wait()

	state, _ := LoadRunState(f.store)
	if state.LastSlotKey != "daily:2026-06-15T03:30" {
		t.Fatalf("last slot = %q", state.LastSlotKey)
	}
	if state.LastFilename == "" || !strings.HasPrefix(state.LastFilename, "doimus-backup-") || state.LastSize <= 0 {
		t.Fatalf("state = %+v", state)
	}
	if state.LastDestination != "WebDAV" || state.LastMode != "safe" || state.LastError != "" {
		t.Fatalf("state metadata = %+v", state)
	}
	f.mu.Lock()
	body := f.uploaded["/backups/"+state.LastFilename]
	f.mu.Unlock()
	if len(body) == 0 {
		t.Fatalf("uploaded archive missing; state=%+v", state)
	}
	if !bytes.HasPrefix(body, []byte(encMagicV2)) {
		t.Fatalf("uploaded archive is not encrypted: %x", body[:min(12, len(body))])
	}
	// The uploaded archive should decrypt/parse with the configured passphrase.
	reader := bytes.NewReader(body)
	header := make([]byte, len(encMagicV2))
	if _, err := io.ReadFull(reader, header); err != nil || !bytes.HasPrefix(header, []byte(encMagicV2)) {
		t.Fatalf("archive missing encrypted header: %x, %v", header, err)
	}
	dec, err := newChunkedDecryptReader(reader, cfg.Passphrase)
	if err != nil {
		t.Fatalf("decrypt reader: %v", err)
	}
	plain, err := io.ReadAll(dec)
	if err != nil || len(plain) == 0 {
		t.Fatalf("decrypt archive: %v (len=%d)", err, len(plain))
	}
	gz, err := gzip.NewReader(bytes.NewReader(plain))
	if err != nil {
		t.Fatalf("gzip archive: %v", err)
	}
	_, _ = io.Copy(io.Discard, gz)
	_ = gz.Close()
	tempFiles, _ := filepath.Glob(filepath.Join(f.dir, tempArchivePrefix+"*"))
	if len(tempFiles) != 0 {
		t.Fatalf("temp archives left behind: %v", tempFiles)
	}
}

func TestServiceUpdateConfigResetsSlotAndRejectsInvalid(t *testing.T) {
	f := newServiceFixture(t, nil)
	cfg := f.webdavConfig()
	if err := SaveRunState(f.store, RunState{LastSlotKey: "daily:2000-01-01T00:00"}); err != nil {
		t.Fatal(err)
	}
	view, err := f.svc.UpdateConfig(cfg)
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if view.Config.Passphrase != registry.SecretSentinel || view.Config.WebDAV.Password != registry.SecretSentinel {
		t.Fatalf("view did not redact secrets: %+v", view.Config)
	}
	if view.Status.NextRunAt == "" {
		t.Fatalf("missing next_run_at: %+v", view.Status)
	}
	state, _ := LoadRunState(f.store)
	if state.LastSlotKey != "daily:2026-06-15T03:30" {
		t.Fatalf("saving config should seed next slot, got %q", state.LastSlotKey)
	}

	invalid := cfg
	invalid.Mode = "migration"
	invalid.Passphrase = ""
	if _, err := f.svc.UpdateConfig(invalid); err == nil || !strings.Contains(err.Error(), "passphrase") {
		t.Fatalf("invalid update err = %v", err)
	}
	stored, _ := LoadScheduleConfig(f.store)
	if stored.Mode != "safe" {
		t.Fatalf("invalid update replaced stored config: %+v", stored)
	}
}

func TestServiceRunNowSingleFlightAndRetryFailure(t *testing.T) {
	block := make(chan struct{})
	entered := make(chan struct{}, 1)
	f := newServiceFixture(t, func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-block
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "upload rejected")
		return true
	})
	cfg := f.webdavConfig()
	if err := SaveScheduleConfig(f.store, cfg); err != nil {
		t.Fatal(err)
	}
	started, message, err := f.svc.RunNow()
	if err != nil || !started || message == "" {
		t.Fatalf("RunNow = %v %q %v", started, message, err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("upload did not start")
	}
	started, message, err = f.svc.RunNow()
	if err != nil || started || !strings.Contains(message, "already running") {
		t.Fatalf("second RunNow = %v %q %v", started, message, err)
	}
	close(block)
	waitForCondition(t, 5*time.Second, "failed state", func() bool {
		state, _ := LoadRunState(f.store)
		return state.LastStatus == "error"
	})
	f.svc.wg.Wait()
	f.mu.Lock()
	attempts := f.putCount
	f.mu.Unlock()
	if attempts != maxUploadAttempts {
		t.Fatalf("upload attempts = %d; want %d", attempts, maxUploadAttempts)
	}
	state, _ := LoadRunState(f.store)
	if !strings.Contains(state.LastError, "500") {
		t.Fatalf("last error = %q", state.LastError)
	}
	tempFiles, _ := filepath.Glob(filepath.Join(f.dir, tempArchivePrefix+"*"))
	if len(tempFiles) != 0 {
		t.Fatalf("temp archives left behind after failure: %v", tempFiles)
	}
}

func TestServiceCleanupStaleArchivesAndTestDestination(t *testing.T) {
	f := newServiceFixture(t, nil)
	stale := filepath.Join(f.dir, tempArchivePrefix+"stale")
	if err := os.WriteFile(stale, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.svc.cleanupStaleArchives()
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale archive still present: %v", err)
	}
	cfg := f.webdavConfig()
	if err := SaveScheduleConfig(f.store, cfg); err != nil {
		t.Fatal(err)
	}
	msg, err := f.svc.TestDestination(context.Background())
	if err != nil || !strings.Contains(msg, "WebDAV") {
		t.Fatalf("TestDestination = %q, %v", msg, err)
	}
}
