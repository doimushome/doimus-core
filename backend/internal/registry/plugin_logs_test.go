package registry

import (
	"strings"
	"testing"
	"time"
)

func TestPluginLogs_RoundTripNewestLast(t *testing.T) {
	s := newTestStore(t)
	for _, line := range []struct{ level, msg string }{
		{"info", "started"},
		{"warn", "device unreachable"},
		{"error", "boom"},
	} {
		if err := s.AddPluginLog("plug-1", line.level, line.msg); err != nil {
			t.Fatalf("AddPluginLog: %v", err)
		}
	}
	if err := s.AddPluginLog("plug-2", "info", "other plugin"); err != nil {
		t.Fatalf("AddPluginLog: %v", err)
	}

	rows, err := s.GetPluginLogs("plug-1", 2)
	if err != nil {
		t.Fatalf("GetPluginLogs: %v", err)
	}
	// The newest two, but returned oldest first so a log view can append them.
	if len(rows) != 2 {
		t.Fatalf("want 2 rows, got %d", len(rows))
	}
	if rows[0].Message != "device unreachable" || rows[1].Message != "boom" {
		t.Errorf("rows = %q, %q; want the newest two in chronological order", rows[0].Message, rows[1].Message)
	}
	if rows[1].Level != "error" || rows[1].PluginID != "plug-1" {
		t.Errorf("row fields lost: %+v", rows[1])
	}
}

func TestPluginLogs_TruncatesHugeLines(t *testing.T) {
	s := newTestStore(t)
	if err := s.AddPluginLog("plug-1", "info", strings.Repeat("x", maxPluginLogMessage+500)); err != nil {
		t.Fatalf("AddPluginLog: %v", err)
	}
	rows, _ := s.GetPluginLogs("plug-1", 10)
	if len(rows) != 1 {
		t.Fatalf("want 1 row, got %d", len(rows))
	}
	if len(rows[0].Message) > maxPluginLogMessage+len("…") {
		t.Errorf("message not bounded: %d chars", len(rows[0].Message))
	}
}

func TestPluginLogs_DeleteAndPrune(t *testing.T) {
	s := newTestStore(t)
	if err := s.AddPluginLog("plug-1", "info", "keep"); err != nil {
		t.Fatalf("AddPluginLog: %v", err)
	}
	// A line older than the retention window, written directly.
	if _, err := s.db.Exec(
		`INSERT INTO plugin_logs (plugin_id, level, message, created_at) VALUES (?, ?, ?, ?)`,
		"plug-1", "info", "stale", time.Now().Add(-30*24*time.Hour).UTC(),
	); err != nil {
		t.Fatalf("insert stale row: %v", err)
	}

	if err := s.PrunePluginLogs(); err != nil {
		t.Fatalf("PrunePluginLogs: %v", err)
	}
	if got := countRows(t, s, "plugin_logs"); got != 1 {
		t.Errorf("after prune: want 1 row, got %d", got)
	}

	if err := s.DeletePluginLogs("plug-1"); err != nil {
		t.Fatalf("DeletePluginLogs: %v", err)
	}
	if got := countRows(t, s, "plugin_logs"); got != 0 {
		t.Errorf("after delete: want 0 rows, got %d", got)
	}
}
