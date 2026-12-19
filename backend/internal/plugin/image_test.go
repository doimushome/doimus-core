package plugin

import "testing"

// A frequently-updated image key (e.g. a camera's snapshot_latest) must not pin
// the item cap's worth of heap. History is bounded by total bytes, dropping the
// oldest entries first, and the newest is always kept.
func TestImageStoreHistoryBoundedByBytes(t *testing.T) {
	s := NewImageStore("")
	chunk := make([]byte, maxImageSize)

	for i := 0; i < maxImageHistory; i++ {
		if !s.StoreImage("plugin-1", "device-1", "snapshot_latest", "image/jpeg", chunk) {
			t.Fatalf("StoreImage call %d was rejected", i)
		}
	}

	hist := s.history[imageKey("plugin-1", "device-1", "snapshot_latest")]
	if len(hist) == 0 {
		t.Fatal("history is empty; the newest entry must be kept")
	}

	total := 0
	for _, e := range hist {
		total += len(e.Data)
	}
	if total > maxImageHistoryBytes {
		t.Fatalf("retained %d bytes; want <= %d", total, maxImageHistoryBytes)
	}
	if want := maxImageHistoryBytes / maxImageSize; len(hist) != want {
		t.Fatalf("history len = %d; want %d", len(hist), want)
	}

	// The latest image is still served after eviction.
	if data, mime := s.LatestImage("plugin-1", "device-1", "snapshot_latest"); len(data) != maxImageSize || mime != "image/jpeg" {
		t.Fatalf("LatestImage = (%d bytes, %q); want (%d, image/jpeg)", len(data), mime, maxImageSize)
	}
}
