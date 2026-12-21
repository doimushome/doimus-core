package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func s3TestConfig(endpoint string) ScheduleConfig {
	cfg := DefaultScheduleConfig()
	cfg.Destination = "s3"
	cfg.S3 = S3Config{
		Endpoint:        endpoint,
		Region:          "auto",
		Bucket:          "mybucket",
		Prefix:          "doimus-backups/",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}
	return cfg
}

func TestSignS3RequestDeterministicHeaders(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := s3TestConfig("https://examplebucket.s3.amazonaws.com").S3
	signS3Request(req, cfg, emptySHA256, time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	if got := req.Header.Get("X-Amz-Date"); got != "20130524T000000Z" {
		t.Fatalf("x-amz-date = %q", got)
	}
	if got := req.Header.Get("X-Amz-Content-Sha256"); got != emptySHA256 {
		t.Fatalf("payload hash = %q", got)
	}
	auth := req.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/auto/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=") {
		t.Fatalf("authorization = %q", auth)
	}
	sig := strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/auto/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=")
	if len(sig) != 64 {
		t.Fatalf("signature length = %d (%q)", len(sig), sig)
	}
}

func TestS3UploadStreamsToPathStyleObject(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "archive.doimus")
	payload := []byte("archive-bytes-1234567890")
	if err := os.WriteFile(filePath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	expectedHash := hex.EncodeToString(sum[:])

	var mu sync.Mutex
	var gotMethod, gotPath, gotAuth, gotHash, gotType string
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotMethod, gotPath = r.Method, r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotHash = r.Header.Get("X-Amz-Content-Sha256")
		gotType = r.Header.Get("Content-Type")
		gotBody = body
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg := s3TestConfig(server.URL)
	filename := "doimus-backup-20260615-033000.doimus"
	if err := (S3Destination{}).Upload(context.Background(), cfg, filePath, filename, int64(len(payload))); err != nil {
		t.Fatalf("upload: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotMethod != http.MethodPut || gotPath != "/mybucket/doimus-backups/"+filename {
		t.Fatalf("request = %s %s", gotMethod, gotPath)
	}
	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/") {
		t.Fatalf("authorization = %q", gotAuth)
	}
	if gotHash != expectedHash {
		t.Fatalf("payload hash = %q; want %q", gotHash, expectedHash)
	}
	if gotType != "application/octet-stream" {
		t.Fatalf("content-type = %q", gotType)
	}
	if string(gotBody) != string(payload) {
		t.Fatalf("uploaded body = %q", gotBody)
	}
}

func TestS3PrunePaginatesAndDeletesOnlyBackups(t *testing.T) {
	var mu sync.Mutex
	deleted := map[string]bool{}
	listCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			q := r.URL.Query()
			if q.Get("list-type") != "2" || q.Get("prefix") != "doimus-backups/" {
				t.Errorf("unexpected list query: %s", r.URL.RawQuery)
			}
			mu.Lock()
			listCalls++
			mu.Unlock()
			if q.Get("continuation-token") == "" {
				io.WriteString(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken>`+
					`<Contents><Key>doimus-backups/doimus-backup-20260301-030000.doimus</Key></Contents>`+
					`<Contents><Key>doimus-backups/doimus-backup-20260101-030000.doimus</Key></Contents>`+
					`<Contents><Key>doimus-backups/doimus-backup-20260201-030000.doimus</Key></Contents></ListBucketResult>`)
				return
			}
			if q.Get("continuation-token") != "next" {
				t.Errorf("continuation token = %q", q.Get("continuation-token"))
			}
			io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>doimus-backups/notes.txt</Key></Contents></ListBucketResult>`)
			return
		}
		if r.Method == http.MethodDelete {
			mu.Lock()
			deleted[r.URL.Path] = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer server.Close()

	removed, err := (S3Destination{}).Prune(context.Background(), s3TestConfig(server.URL), 2)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d; want 1", removed)
	}
	if !deleted["/mybucket/doimus-backups/doimus-backup-20260101-030000.doimus"] {
		t.Fatalf("old backup was not deleted: %v", deleted)
	}
	if len(deleted) != 1 {
		t.Fatalf("unexpected deletes: %v", deleted)
	}
	mu.Lock()
	defer mu.Unlock()
	if listCalls != 2 {
		t.Fatalf("list calls = %d; want 2", listCalls)
	}
}

func TestS3TestAndErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if r.URL.Query().Get("max-keys") != "1" {
				t.Errorf("max-keys = %q", r.URL.Query().Get("max-keys"))
			}
			io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
	}))
	defer server.Close()
	cfg := s3TestConfig(server.URL)
	if err := (S3Destination{}).Test(context.Background(), cfg); err != nil {
		t.Fatalf("test: %v", err)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
	}))
	defer bad.Close()
	cfg.S3.Endpoint = bad.URL
	if err := (S3Destination{}).Test(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "Access Denied") {
		t.Fatalf("error = %v; want provider message", err)
	}
}

func TestS3PrefixAndEncodingHelpers(t *testing.T) {
	if got := normalizePrefix(""); got != "" {
		t.Fatalf("empty prefix = %q", got)
	}
	if got := normalizePrefix("/a/b"); got != "a/b/" {
		t.Fatalf("prefix = %q", got)
	}
	if got := uriEncode("a b!"); got != "a%20b%21" {
		t.Fatalf("uriEncode = %q", got)
	}
	cfg := s3TestConfig("https://example.com/base")
	target, err := s3ObjectURL(cfg, "dir/doimus-backup-x.doimus")
	if err != nil || target != "https://example.com/base/mybucket/dir/doimus-backup-x.doimus" {
		t.Fatalf("object url = %q, %v", target, err)
	}
	if parsed, err := url.Parse(target); err != nil || parsed.Path != "/base/mybucket/dir/doimus-backup-x.doimus" {
		t.Fatalf("parsed url = %v, %v", parsed, err)
	}
}
