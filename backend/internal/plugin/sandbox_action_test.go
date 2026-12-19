package plugin

import (
	"context"
	"encoding/json"
"log/slog"
	"strings"
	"testing"
	"time"
)

// An action needs an attached host with a write channel; no process is spawned.
func newActionSandbox(t *testing.T) (*Sandbox, *Host) {
	t.Helper()
	h := newTestHost(slog.New(slog.DiscardHandler))
	h.writeCh = make(chan []byte, 4)
	sb := attachTestSandbox(h, "p1", nil)
	return sb, h
}

type actionOutcome struct {
	result json.RawMessage
	err    error
}

func TestSandboxActionRoundTrip(t *testing.T) {
	sb, h := newActionSandbox(t)

	done := make(chan actionOutcome, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		res, err := sb.SendAction(ctx, "tuya.link.start", map[string]any{"userCode": "123456"})
		done <- actionOutcome{res, err}
	}()

	var msg outgoingMessage
	select {
	case raw := <-h.writeCh:
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatalf("unmarshal outgoing action: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("no outgoing action message")
	}

	if msg.Type != "action" || msg.Action != "tuya.link.start" {
		t.Fatalf("unexpected outgoing message: %+v", msg)
	}
	if msg.ActionID == "" {
		t.Fatal("action_id must be set so the result can be correlated")
	}
	if msg.PluginID != "p1" {
		t.Fatalf("plugin_id not stamped: %+v", msg)
	}
	if got := msg.Params["userCode"]; got != "123456" {
		t.Fatalf("params not carried: %+v", msg.Params)
	}

	sb.resolveAction(msg.ActionID, true, json.RawMessage(`{"qr":"tuyaSmart--qrLogin?token=T"}`), "")

	select {
	case out := <-done:
		if out.err != nil {
			t.Fatalf("SendAction: %v", out.err)
		}
		if !strings.Contains(string(out.result), "tuyaSmart--qrLogin") {
			t.Fatalf("unexpected result: %s", out.result)
		}
	case <-time.After(time.Second):
		t.Fatal("SendAction did not return after its result arrived")
	}
}

func TestSandboxActionFailureIsSurfaced(t *testing.T) {
	sb, h := newActionSandbox(t)

	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err := sb.SendAction(ctx, "boom", nil)
		done <- err
	}()

	var msg outgoingMessage
	select {
	case raw := <-h.writeCh:
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatalf("unmarshal outgoing action: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("no outgoing action message")
	}

	sb.resolveAction(msg.ActionID, false, nil, "no handler registered")

	err := <-done
	actionErr, ok := err.(*ActionError)
	if !ok {
		t.Fatalf("want an *ActionError so callers can tell it apart from a hub fault, got %v", err)
	}
	if actionErr.Message != "no handler registered" {
		t.Fatalf("unexpected message: %q", actionErr.Message)
	}
}

// A plugin that declares no handler never replies, so the caller's context is
// what ends the wait (the hub gives up well before that via actionTimeout).
func TestSandboxActionHonoursContextCancellation(t *testing.T) {
	sb, _ := newActionSandbox(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	if _, err := sb.SendAction(ctx, "never-answered", nil); err != context.DeadlineExceeded {
		t.Fatalf("want context.DeadlineExceeded, got %v", err)
	}
}

// A late result for an action that already gave up must be dropped, not block
// the read loop.
func TestSandboxActionResultForUnknownIDIsDropped(t *testing.T) {
	sb, _ := newActionSandbox(t)
	sb.resolveAction("not-waiting", true, json.RawMessage(`{}`), "")
}
