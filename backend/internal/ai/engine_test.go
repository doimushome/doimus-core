//go:build !needle_cgo

package ai

import (
	"testing"
)

func TestEngineExecuteTurnOnLight(t *testing.T) {
	devices := []*DeviceEntry{
		{ID: "lamp", Name: "Living room lamp", Type: "light", Capabilities: []string{"on", "brightness"}},
	}

	engine := New(Config{}, func(msg string, args ...any) {})
	engine.SetClient(NewClientMock())

	result := engine.Execute("turn on the living room light", devices)
	if result.Error != "" {
		t.Fatalf("unexpected error: %s", result.Error)
	}
	if !result.Applied {
		t.Fatal("expected command to be applied")
	}
	if len(result.Commands) == 0 {
		t.Fatal("expected at least one command")
	}
}

func TestEngineExecuteTurnOffLight(t *testing.T) {
	devices := []*DeviceEntry{
		{ID: "lamp", Name: "Bedside lamp", Type: "light", Capabilities: []string{"on", "brightness"}},
	}

	engine := New(Config{}, nil)
	engine.SetClient(NewClientMock())

	result := engine.Execute("turn off the bedside lamp", devices)
	if result.Error != "" {
		t.Fatalf("unexpected error: %s", result.Error)
	}
	if !result.Applied {
		t.Fatal("expected command to be applied")
	}
}

func TestEngineExecuteDimBrightness(t *testing.T) {
	devices := []*DeviceEntry{
		{ID: "desk", Name: "Desk light", Type: "light", Capabilities: []string{"on", "brightness"}},
	}

	engine := New(Config{}, nil)
	engine.SetClient(NewClientMock())

	result := engine.Execute("dim the desk light", devices)
	if result.Error != "" {
		t.Fatalf("unexpected error: %s", result.Error)
	}
	if !result.Applied {
		t.Fatal("expected brightness command to apply")
	}
}

func TestEngineRefusesUnknownDeviceFromPrompt(t *testing.T) {
	devices := []*DeviceEntry{
		{ID: "lamp", Name: "Lamp", Type: "light", Capabilities: []string{"on"}},
	}

	engine := New(Config{}, nil)
	engine.SetClient(NewClientMock())

	// Even if Needle proposes something, the guard catches unknown device IDs
	result := engine.Execute("activate garage door", devices)
	if result.Applied {
		t.Error("expected unknown device to be refused by guard")
	}
}

func TestEngineReadyFalseBeforeSetClient(t *testing.T) {
	engine := New(Config{}, nil)
	if engine.Ready() {
		t.Fatal("engine should not be ready before SetClient")
	}
}

func TestEngineReadyFalseBeforeMarkWarm(t *testing.T) {
	engine := New(Config{}, nil)
	engine.SetClient(NewClientMock())
	engine.MarkCold()
	if engine.Ready() {
		t.Fatal("engine should not be ready before the startup warmup completes")
	}
}

func TestEngineReadyTrueAfterMarkWarm(t *testing.T) {
	engine := New(Config{}, nil)
	engine.SetClient(NewClientMock())
	engine.MarkCold()
	engine.MarkWarm()
	if !engine.Ready() {
		t.Fatal("engine should be ready after MarkWarm")
	}
}

func TestEngineMarkWarmWithoutClientStaysNotReady(t *testing.T) {
	engine := New(Config{}, nil)
	engine.MarkWarm()
	if engine.Ready() {
		t.Fatal("engine should not be ready without a client")
	}
}

func TestEngineClassifyEmptyResult(t *testing.T) {
	devices := []*DeviceEntry{}

	engine := New(Config{}, nil)
	engine.SetClient(NewClientMock())

	intent, err := engine.Classify("hello world", BuildToolSet(devices), devices)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if intent.Confidence >= 0.7 {
		t.Fatalf("expected very low confidence for non-command text, got %.2f", intent.Confidence)
	}
}

func TestEngineHistoryRolling(t *testing.T) {
	engine := New(Config{}, nil)
	engine.SetClient(NewClientMock())

	// Simulate many messages to test history cap
	for i := 0; i < maxMessages+5; i++ {
		engine.addHistory(Message{Role: "user", Content: "msg"})
	}
	if len(engine.messages) != maxMessages {
		t.Fatalf("expected maxMessages=%d, got %d", maxMessages, len(engine.messages))
	}
}

func TestEngineNoClientReturnsError(t *testing.T) {
	engine := New(Config{}, nil)
	// Client not set — should return error on Classify/Execute
	_, err := engine.Classify("test", nil, nil)
	if err == nil {
		t.Fatal("expected error when client is nil")
	}
}
