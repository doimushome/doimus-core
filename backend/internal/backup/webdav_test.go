package backup

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func webdavTestConfig(base string) ScheduleConfig {
	cfg := DefaultScheduleConfig()
	cfg.Destination = "webdav"
	cfg.WebDAV = WebDAVConfig{
		URL:      base + "/backups/",
		Username: "user",
		Password: "pass",
	}
	return cfg
}

func TestWebDAVUploadAndTest(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "archive.doimus")
	payload := []byte("webdav-archive-body")
	if err := os.WriteFile(filePath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	expectedAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass"))
	var mu sync.Mutex
	var methods []string
	var uploaded []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != expectedAuth {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		switch r.Method {
		case "MKCOL":
			w.WriteHeader(http.StatusMethodNotAllowed)
		case "PROPFIND":
			if r.Header.Get("Depth") != "0" {
				t.Errorf("Depth = %q", r.Header.Get("Depth"))
			}
			w.WriteHeader(http.StatusMultiStatus)
			io.WriteString(w, `<d:multistatus xmlns:d="DAV:"><d:response><d:href>/backups/</d:href></d:response></d:multistatus>`)
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploaded = body
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	cfg := webdavTestConfig(server.URL)
	if err := (WebDAVDestination{}).Test(context.Background(), cfg); err != nil {
		t.Fatalf("test: %v", err)
	}
	filename := "doimus-backup-20260615-033000.doimus"
	if err := (WebDAVDestination{}).Upload(context.Background(), cfg, filePath, filename, int64(len(payload))); err != nil {
		t.Fatalf("upload: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if string(uploaded) != string(payload) {
		t.Fatalf("uploaded body = %q", uploaded)
	}
	joined := strings.Join(methods, ",")
	if !strings.Contains(joined, "MKCOL,PROPFIND") || !strings.Contains(joined, "PUT") {
		t.Fatalf("unexpected calls: %s", joined)
	}
}

func TestWebDAVPruneDeletesOlderBackups(t *testing.T) {
	var mu sync.Mutex
	var deleted []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "MKCOL":
			w.WriteHeader(http.StatusCreated)
		case "PROPFIND":
			if r.Header.Get("Depth") != "1" {
				t.Errorf("Depth = %q", r.Header.Get("Depth"))
			}
			w.WriteHeader(http.StatusMultiStatus)
			io.WriteString(w, `<d:multistatus xmlns:d="DAV:">`+
				`<d:response><d:href>/backups/</d:href></d:response>`+
				`<d:response><d:href>/backups/doimus-backup-20260301-030000.doimus</d:href></d:response>`+
				`<d:response><d:href>/backups/doimus-backup-20260101-030000.doimus</d:href></d:response>`+
				`<d:response><d:href>/backups/doimus-backup-20260201-030000.doimus</d:href></d:response>`+
				`<d:response><d:href>/backups/readme.txt</d:href></d:response>`+
				`</d:multistatus>`)
		case http.MethodDelete:
			mu.Lock()
			deleted = append(deleted, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	removed, err := (WebDAVDestination{}).Prune(context.Background(), webdavTestConfig(server.URL), 2)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d; want 1", removed)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(deleted) != 1 || deleted[0] != "/backups/doimus-backup-20260101-030000.doimus" {
		t.Fatalf("deleted = %v", deleted)
	}
}

func TestWebDAVErrorsAreClear(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, "invalid credentials")
	}))
	defer server.Close()
	cfg := webdavTestConfig(server.URL)
	if err := (WebDAVDestination{}).Test(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("error = %v; want HTTP 401", err)
	}
}
