package api

import (
"log/slog"
	"sync"
	"testing"
)

// A client that disconnects mid-write runs remove() twice (writePump on the
// write error, then the handler's defer). Closing an already-closed channel
// panicked, and the panic took the whole hub — every plugin and the app's
// connection — down with it.
func TestHubRemoveIsIdempotent(t *testing.T) {
	h := NewHub(slog.New(slog.DiscardHandler))
	c := &client{ch: make(chan []byte, perClientBuf)}
	h.add(c)

	h.remove(c)
	h.remove(c) // must not panic

	if _, ok := h.clients[c]; ok {
		t.Fatal("client still registered after remove")
	}
}

// A broadcast racing a disconnect must never send on a closed channel. Run with
// -race; without the lock held across the send this panics with "send on closed
// channel".
func TestHubBroadcastDoesNotRaceRemove(t *testing.T) {
	h := NewHub(slog.New(slog.DiscardHandler))
	for i := 0; i < 500; i++ {
		c := &client{ch: make(chan []byte, perClientBuf)}
		h.add(c)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			h.Broadcast("device_updated", map[string]any{"id": "dev-1"})
		}()
		go func() {
			defer wg.Done()
			h.remove(c)
		}()
		wg.Wait()
	}

	if n := len(h.clients); n != 0 {
		t.Fatalf("clients leaked: %d still registered", n)
	}
}

// A message queued for a client that is already gone is dropped, not delivered.
func TestHubSendToGoneClient(t *testing.T) {
	h := NewHub(slog.New(slog.DiscardHandler))
	c := &client{ch: make(chan []byte, perClientBuf)}
	h.add(c)
	h.remove(c)

	if h.sendTo(c, []byte("x")) {
		t.Fatal("sendTo reported success for a removed client")
	}
}
