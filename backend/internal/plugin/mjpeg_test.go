package plugin

import (
	"bytes"
	"testing"
	"time"
)

func TestMJPEGStore_StoreFrameAndRetrieve(t *testing.T) {
	s := NewMJPEGStore()
	payload := []byte{0xff, 0xd8, 0xff, 0xdb}
	s.StoreFrame("plugin-1", "cam-1", payload)

	got := s.LatestFrame("plugin-1", "cam-1")
	if !bytes.Equal(got, payload) {
		t.Fatalf("LatestFrame = %v; want %v", got, payload)
	}
}

func TestMJPEGStore_EmptyFrameDropped(t *testing.T) {
	s := NewMJPEGStore()
	s.StoreFrame("plugin-1", "cam-1", []byte{})
	if got := s.LatestFrame("plugin-1", "cam-1"); got != nil {
		t.Fatalf("LatestFrame = %v; want nil for empty frame", got)
	}
}

func TestMJPEGStore_OversizedFrameDropped(t *testing.T) {
	s := NewMJPEGStore()
	big := make([]byte, maxFrameSize+1)
	s.StoreFrame("plugin-1", "cam-1", big)
	if got := s.LatestFrame("plugin-1", "cam-1"); got != nil {
		t.Fatalf("LatestFrame = %v; want nil for oversized frame", got)
	}
}

func TestMJPEGStore_EvictsStaleFrame(t *testing.T) {
	s := NewMJPEGStore()
	payload := []byte{0xff, 0xd8, 0xff, 0xdb}
	s.StoreFrame("plugin-1", "cam-1", payload)

	// Artificially age the timestamp past the TTL.
	s.mu.Lock()
	s.frameTimestamps[frameKey("plugin-1", "cam-1")] = time.Now().Add(-frameTTL - time.Second)
	s.mu.Unlock()

	// LatestFrame should evict the stale entry and return nil.
	if got := s.LatestFrame("plugin-1", "cam-1"); got != nil {
		t.Fatalf("LatestFrame = %v; want nil for stale frame", got)
	}
}

func TestMJPEGStore_FreshFrameNotEvicted(t *testing.T) {
	s := NewMJPEGStore()
	payload := []byte{0xff, 0xd8, 0xff, 0xdb}
	s.StoreFrame("plugin-1", "cam-1", payload)

	// LatestFrame should return the frame (just stored, within TTL).
	got := s.LatestFrame("plugin-1", "cam-1")
	if !bytes.Equal(got, payload) {
		t.Fatalf("LatestFrame = %v; want %v for fresh frame", got, payload)
	}
}

func TestMJPEGStore_NonExistentKeyReturnsNil(t *testing.T) {
	s := NewMJPEGStore()
	if got := s.LatestFrame("no-plugin", "no-cam"); got != nil {
		t.Fatalf("LatestFrame = %v; want nil for unknown key", got)
	}
}
