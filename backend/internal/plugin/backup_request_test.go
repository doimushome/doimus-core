package plugin

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func readOutgoingBackup(t *testing.T, h *Host) outgoingMessage {
	t.Helper()
	select {
	case raw := <-h.writeCh:
		var msg outgoingMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatalf("unmarshal %s: %v", raw, err)
		}
		return msg
	case <-time.After(time.Second):
		t.Fatal("no outgoing backup_result message")
		return outgoingMessage{}
	}
}

func TestBackupRequestRequiresExplicitPermission(t *testing.T) {
	h := newTestHost(discardLog())
	h.writeCh = make(chan []byte, 4)
	sb := attachTestSandbox(h, "p1", nil)
	sb.cfg.Permissions = nil // legacy unrestricted plugins still must not get backup
	called := false
	sb.cfg.OnBackupRequest = func(_ BackupRequest) (BackupResult, error) {
		called = true
		return BackupResult{}, nil
	}

	sb.handleMessage(incomingMessage{
		Type:       "backup_request",
		RequestID:  "req-1",
		Mode:       "safe",
		Passphrase: "do-not-log",
	})

	msg := readOutgoingBackup(t, h)
	if msg.Type != "backup_result" || msg.RequestID != "req-1" {
		t.Fatalf("unexpected reply: %+v", msg)
	}
	if msg.OK == nil || *msg.OK {
		t.Fatalf("expected ok=false, got %+v", msg)
	}
	if !strings.Contains(msg.Error, "backup") {
		t.Fatalf("error = %q; want a permission message", msg.Error)
	}
	if called {
		t.Fatal("OnBackupRequest must not run without the explicit backup permission")
	}
}

func TestBackupRequestAllowedReturnsArchiveResult(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := &Host{log: logger}
	h.writeCh = make(chan []byte, 4)
	sb := attachTestSandbox(h, "p1", nil)
	sb.cfg.Log = logger
	sb.cfg.Permissions = []string{"backup"}
	var got BackupRequest
	sb.cfg.OnBackupRequest = func(req BackupRequest) (BackupResult, error) {
		got = req
		return BackupResult{
			Path:     "/data/plugin-data/p1/doimus-backup-20260101-030000.doimus",
			Filename: "doimus-backup-20260101-030000.doimus",
			Size:     1234,
			Mode:     req.Mode,
		}, nil
	}

	sb.handleMessage(incomingMessage{
		Type:       "backup_request",
		RequestID:  "req-2",
		Mode:       "migration",
		Passphrase: "secret-passphrase",
	})

	msg := readOutgoingBackup(t, h)
	if msg.OK == nil || !*msg.OK {
		t.Fatalf("expected ok=true, got %+v", msg)
	}
	if got.Mode != "migration" || got.Passphrase != "secret-passphrase" {
		t.Fatalf("callback got %+v", got)
	}
	var res BackupResult
	if err := json.Unmarshal(msg.Result, &res); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if res.Filename != "doimus-backup-20260101-030000.doimus" || res.Size != 1234 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if strings.Contains(logBuf.String(), "secret-passphrase") {
		t.Fatalf("passphrase leaked into logs: %s", logBuf.String())
	}
}

func TestBackupRequestRejectsConcurrentRequest(t *testing.T) {
	h := newTestHost(discardLog())
	h.writeCh = make(chan []byte, 4)
	sb := attachTestSandbox(h, "p1", nil)
	sb.cfg.Permissions = []string{"backup"}

	started := make(chan struct{})
	release := make(chan struct{})
	sb.cfg.OnBackupRequest = func(_ BackupRequest) (BackupResult, error) {
		close(started)
		<-release
		return BackupResult{Filename: "ok.doimus"}, nil
	}

	go sb.handleMessage(incomingMessage{Type: "backup_request", RequestID: "first", Mode: "safe"})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first backup request did not start")
	}

	sb.handleMessage(incomingMessage{Type: "backup_request", RequestID: "second", Mode: "safe"})
	msg := readOutgoingBackup(t, h)
	if msg.RequestID != "second" || msg.OK == nil || *msg.OK {
		t.Fatalf("second request should be rejected, got %+v", msg)
	}
	if !strings.Contains(msg.Error, "in progress") {
		t.Fatalf("error = %q; want in-progress message", msg.Error)
	}

	close(release)
	msg = readOutgoingBackup(t, h)
	if msg.RequestID != "first" || msg.OK == nil || !*msg.OK {
		t.Fatalf("first request should complete, got %+v", msg)
	}
}

func TestBackupRequestPropagatesBuilderError(t *testing.T) {
	h := newTestHost(discardLog())
	h.writeCh = make(chan []byte, 4)
	sb := attachTestSandbox(h, "p1", nil)
	sb.cfg.Permissions = []string{"backup"}
	sb.cfg.OnBackupRequest = func(_ BackupRequest) (BackupResult, error) {
		return BackupResult{}, errors.New("migration backup requires a passphrase")
	}

	sb.handleMessage(incomingMessage{Type: "backup_request", RequestID: "req-err", Mode: "migration"})
	msg := readOutgoingBackup(t, h)
	if msg.OK == nil || *msg.OK || !strings.Contains(msg.Error, "passphrase") {
		t.Fatalf("expected failure with passphrase message, got %+v", msg)
	}
}
