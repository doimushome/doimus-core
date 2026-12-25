package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/doimus/backend/internal/backup"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// multipartBody builds a multipart/form-data body. A nil file omits the upload;
// an empty confirm omits the confirmation field.
func multipartBody(t *testing.T, file []byte, confirm string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if file != nil {
		fw, err := w.CreateFormFile("file", "doimus-backup.tar.gz")
		if err != nil {
			t.Fatalf("create form file: %v", err)
		}
		if _, err := fw.Write(file); err != nil {
			t.Fatalf("write form file: %v", err)
		}
	}
	if confirm != "" {
		if err := w.WriteField("confirm", confirm); err != nil {
			t.Fatalf("write confirm: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	return &buf, w.FormDataContentType()
}

func postRestore(t *testing.T, h *systemBackupHandler, body *bytes.Buffer, contentType string) int {
	t.Helper()
	app := fiber.New()
	app.Post("/restore", h.restore)
	req := httptest.NewRequest(http.MethodPost, "/restore", body)
	req.Header.Set("Content-Type", contentType)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	return resp.StatusCode
}

func TestSystemRestore_RequiresConfirmation(t *testing.T) {
	h := &systemBackupHandler{dataDir: t.TempDir(), log: slog.New(slog.DiscardHandler)}
	body, ct := multipartBody(t, []byte("whatever"), "")
	if code := postRestore(t, h, body, ct); code != http.StatusBadRequest {
		t.Fatalf("status = %d; want 400", code)
	}
}

func TestSystemRestore_RequiresFile(t *testing.T) {
	h := &systemBackupHandler{dataDir: t.TempDir(), log: slog.New(slog.DiscardHandler)}
	body, ct := multipartBody(t, nil, "RESTORE")
	if code := postRestore(t, h, body, ct); code != http.StatusBadRequest {
		t.Fatalf("status = %d; want 400", code)
	}
}

func TestSystemRestore_AppliesArchive(t *testing.T) {
	dir := t.TempDir()

	var archive bytes.Buffer
	err := backup.Write(&archive, dir+"/doimus.db", dir+"/config.yaml", "1.0.0", func(dst string) error {
		return os.WriteFile(dst, []byte("RESTORED"), 0o600)
	}, "safe", "", "", "")
	if err != nil {
		t.Fatalf("build archive: %v", err)
	}

	h := &systemBackupHandler{dataDir: dir, log: slog.New(slog.DiscardHandler)}
	body, ct := multipartBody(t, archive.Bytes(), "RESTORE")
	if code := postRestore(t, h, body, ct); code != http.StatusOK {
		t.Fatalf("status = %d; want 200", code)
	}
}

// The app shows a wrong-passphrase message from the response body, so a
// decryption failure must be a 400 carrying the reason, not a generic 500.
func TestSystemRestore_WrongPassphraseIsClientError(t *testing.T) {
	dir := t.TempDir()

	var archive bytes.Buffer
	err := backup.Write(&archive, dir+"/doimus.db", dir+"/config.yaml", "1.0.0", func(dst string) error {
		return os.WriteFile(dst, []byte("RESTORED"), 0o600)
	}, "migration", "correct", "", "")
	if err != nil {
		t.Fatalf("build archive: %v", err)
	}

	h := &systemBackupHandler{dataDir: dir, log: slog.New(slog.DiscardHandler)}
	body, ct := multipartBodyWithPassphrase(t, archive.Bytes(), "RESTORE", "wrong")

	app := fiber.New()
	app.Post("/restore", h.restore)
	req := httptest.NewRequest(http.MethodPost, "/restore", body)
	req.Header.Set("Content-Type", ct)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d; want 400", resp.StatusCode)
	}
	var envelope apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if envelope.Error == nil || !strings.Contains(*envelope.Error, "wrong passphrase") {
		t.Fatalf("error = %v; want a wrong-passphrase message", envelope.Error)
	}
}

// A successful download must return the archive bytes themselves (the app
// saves the response body verbatim), not a JSON envelope.
func TestSystemBackupDownloadSendsArchive(t *testing.T) {
	dir := t.TempDir()
	store, err := registry.NewStore(filepath.Join(dir, "doimus.db"), "")
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	h := &systemBackupHandler{store: store, dataDir: dir, log: slog.New(slog.DiscardHandler)}
	app := fiber.New()
	app.Get("/backup", h.download)

	req := httptest.NewRequest(http.MethodGet, "/backup?mode=safe", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d; want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Disposition"); !strings.Contains(got, "doimus-backup.doimus") {
		t.Fatalf("Content-Disposition = %q; want the .doimus filename", got)
	}

	// The body must be a readable archive containing a database snapshot.
	archive, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatalf("body is not gzip: %v", err)
	}
	tr := tar.NewReader(gz)
	foundDB := false
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read tar: %v", err)
		}
		if hdr.Name == backup.ArchiveDataDB {
			foundDB = true
		}
	}
	if !foundDB {
		t.Fatal("archive body does not contain the database snapshot")
	}
}

// multipartBodyWithPassphrase is multipartBody plus the restore passphrase.
func multipartBodyWithPassphrase(t *testing.T, file []byte, confirm, passphrase string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fw, err := w.CreateFormFile("file", "doimus-backup.enc")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(file); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	if err := w.WriteField("confirm", confirm); err != nil {
		t.Fatalf("write confirm: %v", err)
	}
	if err := w.WriteField("passphrase", passphrase); err != nil {
		t.Fatalf("write passphrase: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	return &buf, w.FormDataContentType()
}

func TestSystemBackupHandlerResolvesDotDataDirectory(t *testing.T) {
	parent := t.TempDir()
	dataDir := filepath.Join(parent, ".doimus")
	if err := os.Mkdir(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	h := &systemBackupHandler{dataDir: dataDir}
	if got, want := h.dbPath(), filepath.Join(dataDir, "doimus.db"); got != want {
		t.Fatalf("dbPath = %q; want %q", got, want)
	}
	if got, want := h.configPath(), filepath.Join(dataDir, "config.yaml"); got != want {
		t.Fatalf("configPath = %q; want %q", got, want)
	}

	// A database file path still resolves to its parent directory.
	h.dataDir = filepath.Join(parent, "other", "doimus.db")
	if got, want := h.dir(), filepath.Join(parent, "other"); got != want {
		t.Fatalf("dir for file path = %q; want %q", got, want)
	}
}

func TestSystemRestorePrunesSafetyCopiesInDataDirectory(t *testing.T) {
	parent := t.TempDir()
	dataDir := filepath.Join(parent, ".doimus")
	if err := os.Mkdir(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldDir := filepath.Join(dataDir, ".restore-safety-old")
	newDir := filepath.Join(dataDir, ".restore-safety-new")
	outsideDir := filepath.Join(parent, ".restore-safety-outside")
	for _, dir := range []string{oldDir, newDir, outsideDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(oldDir, old, old); err != nil {
		t.Fatal(err)
	}

	h := &systemBackupHandler{dataDir: dataDir}
	pruneOldSafety(h.dir())

	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("old safety copy was not pruned: %v", err)
	}
	for _, dir := range []string{newDir, outsideDir} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("%s should still exist: %v", dir, err)
		}
	}
}

func TestSystemUpdate_StatusAndVersionHelpers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": "v9.9.9"})
	}))
	defer srv.Close()

	h := newSystemUpdateHandler(slog.New(slog.DiscardHandler), srv.Client())
	h.url = srv.URL
	status := h.status(httptest.NewRequest(http.MethodGet, "/", nil).Context(), false)
	if status.Latest != "9.9.9" || !status.Available {
		t.Fatalf("status = %+v; want latest 9.9.9 available", status)
	}
}
