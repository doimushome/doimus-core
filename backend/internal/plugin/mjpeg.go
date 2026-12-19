package plugin

import (
	"sync"
	"time"
)

const maxFrameSize = 512 * 1024   // 512 KB
const frameTTL = 90 * time.Second // evict frames not refreshed within 90s

// MJPEGStore holds the latest JPEG frame per camera and fans frames out to
// streaming subscribers. One store is shared across all sandboxes via Manager.
type MJPEGStore struct {
	mu              sync.RWMutex
	frames          map[string][]byte        // "pluginID:cameraID" → latest JPEG
	frameTimestamps map[string]time.Time     // "pluginID:cameraID" → last store time
	subs            map[string][]chan []byte // "pluginID:cameraID" → subscriber channels
}

func NewMJPEGStore() *MJPEGStore {
	return &MJPEGStore{
		frames:          make(map[string][]byte),
		frameTimestamps: make(map[string]time.Time),
		subs:            make(map[string][]chan []byte),
	}
}

func frameKey(pluginID, cameraID string) string {
	return pluginID + ":" + cameraID
}

// StoreFrame stores the latest JPEG frame and pushes it to all active subscribers.
// Frames larger than maxFrameSize or empty are silently dropped (caller should log).
func (s *MJPEGStore) StoreFrame(pluginID, cameraID string, jpeg []byte) {
	if len(jpeg) == 0 || len(jpeg) > maxFrameSize {
		return
	}

	key := frameKey(pluginID, cameraID)
	frame := make([]byte, len(jpeg))
	copy(frame, jpeg)

	s.mu.RLock()
	subs := s.subs[key]
	s.mu.RUnlock()

	// Fan out to subscribers (non-blocking send).
	for _, ch := range subs {
		select {
		case ch <- frame:
		default:
		}
	}

	s.mu.Lock()
	s.frames[key] = frame
	s.frameTimestamps[key] = time.Now()
	s.mu.Unlock()
}

// evictStale removes frame entries that haven't been refreshed within the TTL.
// Must be called with at least a read lock held (upgrades internally).
func (s *MJPEGStore) evictStale(now time.Time) {
	deadline := now.Add(-frameTTL)
	// Collect stale keys under read lock, then evict under write lock.
	var stale []string
	for key, ts := range s.frameTimestamps {
		if ts.Before(deadline) {
			stale = append(stale, key)
		}
	}
	if len(stale) == 0 {
		return
	}
	for _, key := range stale {
		delete(s.frames, key)
		delete(s.frameTimestamps, key)
	}
}

// SubscriberCount reports how many clients are consuming this camera's stream.
// Zero means nobody is watching, so a plugin can stop producing frames.
func (s *MJPEGStore) SubscriberCount(pluginID, cameraID string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.subs[frameKey(pluginID, cameraID)])
}

// LatestFrame returns the most recent JPEG frame for a camera, or nil.
// Frames older than frameTTL are evicted and return nil.
func (s *MJPEGStore) LatestFrame(pluginID, cameraID string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictStale(time.Now())
	return s.frames[frameKey(pluginID, cameraID)]
}

// Subscribe returns a channel that receives new JPEG frames as they arrive,
// the latest frame (may be nil), and an unsubscribe function.
func (s *MJPEGStore) Subscribe(pluginID, cameraID string) (<-chan []byte, []byte, func()) {
	key := frameKey(pluginID, cameraID)
	ch := make(chan []byte, 32)

	s.mu.Lock()
	s.subs[key] = append(s.subs[key], ch)
	s.evictStale(time.Now())
	latest := s.frames[key]
	s.mu.Unlock()

	unsub := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		subs := s.subs[key]
		for i, sub := range subs {
			if sub == ch {
				s.subs[key] = append(subs[:i], subs[i+1:]...)
				close(ch)
				return
			}
		}
	}

	return ch, latest, unsub
}
