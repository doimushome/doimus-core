package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const maxImageSize = 512 * 1024 // 512 KB (matches FrameStore limit; doorbell snapshots often 200-500KB)
const maxImageHistory = 50      // max entries per plugin/device/key

// maxImageHistoryBytes bounds the retained history for one plugin/device/key by
// total size. Entries are capped at maxImageSize, so without a byte budget a
// single frequently-updated key (e.g. a camera's snapshot_latest) could pin
// maxImageHistory × 512KB of Go heap. Oldest entries are evicted first; the
// most recent is always kept.
const maxImageHistoryBytes = 8 * 1024 * 1024 // 8 MB per plugin/device/key

type imageEntry struct {
	Data []byte
	Mime string
}

// ImageHistoryEntry is metadata for a stored image in the history list.
// Full data is stored internally; this struct is returned by ListImages
// for lightweight browsing.
type ImageHistoryEntry struct {
	Key      string    `json:"key"`
	Size     int       `json:"size"`
	Mime     string    `json:"mime"`
	StoredAt time.Time `json:"stored_at"`
}

// imageHistoryEntry is the internal full-data entry stored in the history map.
type imageHistoryEntry struct {
	Data     []byte
	Mime     string
	StoredAt time.Time
}

// ImageStore holds the latest image per plugin/device/key plus a capped
// history list (max 50 entries per plugin/device/key) with timestamps.
// One store is shared across all sandboxes via Manager.
//
// When dataDir is non-empty, images are persisted to disk at
// {dataDir}/images/{pluginID}/{deviceID}/{key} with a {key}.meta sidecar
// for MIME type. On startup, existing images are loaded from disk and
// populate both the latest-image map and the history list.
type ImageStore struct {
	mu      sync.RWMutex
	images  map[string]imageEntry
	history map[string][]imageHistoryEntry
	dataDir string // if empty, disk persistence is disabled
}

// NewImageStore creates an ImageStore. If dataDir is non-empty, images are
// persisted to disk and existing images are loaded on startup. Pass an empty
// string to keep the store purely in-memory (useful in tests).
func NewImageStore(dataDir string) *ImageStore {
	s := &ImageStore{
		images:  make(map[string]imageEntry),
		history: make(map[string][]imageHistoryEntry),
		dataDir: dataDir,
	}
	if dataDir != "" {
		// Ensure the base images directory exists (silently ignore errors).
		_ = os.MkdirAll(filepath.Join(dataDir, "images"), 0700)
		s.loadFromDisk()
	}
	return s
}

func imageKey(pluginID, deviceID, key string) string {
	return pluginID + ":" + deviceID + ":" + key
}

// imageMeta is the JSON structure stored in {key}.meta sidecar files.
type imageMeta struct {
	Mime string `json:"mime"`
}

// loadFromDisk scans {dataDir}/images/{pluginID}/{deviceID}/ for stored images
// and populates s.images (latest per key) and s.history with the loaded entries.
func (s *ImageStore) loadFromDisk() {
	imagesDir := filepath.Join(s.dataDir, "images")
	pluginEntries, err := os.ReadDir(imagesDir)
	if err != nil {
		return // no images directory yet
	}

	for _, pluginEntry := range pluginEntries {
		if !pluginEntry.IsDir() {
			continue
		}
		pluginID := pluginEntry.Name()
		pluginDir := filepath.Join(imagesDir, pluginID)

		deviceEntries, err := os.ReadDir(pluginDir)
		if err != nil {
			continue
		}

		for _, deviceEntry := range deviceEntries {
			if !deviceEntry.IsDir() {
				continue
			}
			deviceID := deviceEntry.Name()
			deviceDir := filepath.Join(pluginDir, deviceID)

			// Group files by key: collect all files that share a base key
			// (excluding .meta files). For each group we keep the latest
			// (by mtime) as the current image and all as history.
			type fileInfo struct {
				path  string
				info  os.FileInfo
				mtime time.Time
			}
			byKey := make(map[string][]fileInfo)

			fileEntries, err := os.ReadDir(deviceDir)
			if err != nil {
				continue
			}

			for _, f := range fileEntries {
				if f.IsDir() {
					continue
				}
				name := f.Name()
				// Skip metadata sidecar files.
				if strings.HasSuffix(name, ".meta") {
					continue
				}
				info, err := f.Info()
				if err != nil {
					continue
				}

				// The key is the full filename (no extension stripping needed).
				byKey[name] = append(byKey[name], fileInfo{
					path:  filepath.Join(deviceDir, name),
					info:  info,
					mtime: info.ModTime(),
				})
			}

			for key, files := range byKey {
				// Sort by mtime ascending so the last entry is the latest.
				sort.Slice(files, func(i, j int) bool {
					return files[i].mtime.Before(files[j].mtime)
				})

				// Read MIME from the .meta sidecar (same for all versions of this key).
				mime := "image/jpeg"
				if metaData, err := os.ReadFile(filepath.Join(deviceDir, key+".meta")); err == nil {
					var meta imageMeta
					if json.Unmarshal(metaData, &meta) == nil && meta.Mime != "" {
						mime = meta.Mime
					}
				}

				// Populate history with all versions (up to maxImageHistory).
				start := 0
				if len(files) > maxImageHistory {
					start = len(files) - maxImageHistory
				}
				var hist []imageHistoryEntry
				for _, fi := range files[start:] {
					data, err := os.ReadFile(fi.path)
					if err != nil {
						continue
					}
					hist = append(hist, imageHistoryEntry{
						Data:     data,
						Mime:     mime,
						StoredAt: fi.mtime,
					})
				}
				if len(hist) == 0 {
					continue
				}

				k := imageKey(pluginID, deviceID, key)

				// Latest is the last (most recent) entry.
				latest := hist[len(hist)-1]
				s.images[k] = imageEntry{Data: latest.Data, Mime: latest.Mime}
				s.history[k] = hist
			}
		}
	}
}

// StoreImage stores the latest image (base64-decoded bytes) and appends to
// the history list (capped at maxImageHistory).
// Returns false if the image was dropped (too large or empty).
func (s *ImageStore) StoreImage(pluginID, deviceID, key, mime string, data []byte) bool {
	if len(data) > maxImageSize || len(data) == 0 {
		return false
	}
	// Guard against path traversal — reject keys containing "..".
	if s.dataDir != "" && strings.Contains(key, "..") {
		return false
	}
	k := imageKey(pluginID, deviceID, key)
	now := time.Now()

	s.mu.Lock()
	s.images[k] = imageEntry{Data: data, Mime: mime}

	// Append to history, capped at maxImageHistory.
	entry := imageHistoryEntry{
		Data:     data,
		Mime:     mime,
		StoredAt: now,
	}
	hist := append(s.history[k], entry)

	// Evict oldest entries beyond the item cap or the byte budget (always
	// keeping the newest), then copy into a fresh slice so the evicted frames
	// are released instead of staying reachable through the backing array.
	total := 0
	for _, e := range hist {
		total += len(e.Data)
	}
	start := 0
	for start < len(hist)-1 && (len(hist)-start > maxImageHistory || total > maxImageHistoryBytes) {
		total -= len(hist[start].Data)
		start++
	}
	if start > 0 {
		trimmed := make([]imageHistoryEntry, len(hist)-start)
		copy(trimmed, hist[start:])
		hist = trimmed
	}
	s.history[k] = hist
	s.mu.Unlock()

	// Persist to disk.
	if s.dataDir != "" {
		dir := filepath.Join(s.dataDir, "images", pluginID, deviceID)
		if err := os.MkdirAll(dir, 0700); err == nil {
			// Write image file (overwrites previous latest).
			_ = os.WriteFile(filepath.Join(dir, key), data, 0600)
			// Write metadata sidecar.
			if metaData, err := json.Marshal(imageMeta{Mime: mime}); err == nil {
				_ = os.WriteFile(filepath.Join(dir, key+".meta"), metaData, 0600)
			}
		}
	}

	return true
}

// LatestImage returns the most recent image data and MIME type for a device key, or nil.
func (s *ImageStore) LatestImage(pluginID, deviceID, key string) ([]byte, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.images[imageKey(pluginID, deviceID, key)]
	if !ok {
		return nil, ""
	}
	frame := make([]byte, len(entry.Data))
	copy(frame, entry.Data)
	return frame, entry.Mime
}

// ListImages returns metadata (timestamps, sizes, keys) for all history entries
// belonging to a device. Full image data is not included.
func (s *ImageStore) ListImages(pluginID, deviceID string) []ImageHistoryEntry {
	prefix := pluginID + ":" + deviceID + ":"
	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []ImageHistoryEntry
	for k, entries := range s.history {
		if len(entries) == 0 {
			continue
		}
		// Check prefix to filter by pluginID:deviceID:*
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			imgKey := k[len(prefix):]
			for _, e := range entries {
				result = append(result, ImageHistoryEntry{
					Key:      imgKey,
					Size:     len(e.Data),
					Mime:     e.Mime,
					StoredAt: e.StoredAt,
				})
			}
		}
	}
	return result
}

// GetImage returns the full image data from the history list at the given
// index. Returns data, MIME type, timestamp, and whether it was found.
func (s *ImageStore) GetImage(pluginID, deviceID, key string, index int) ([]byte, string, time.Time, bool) {
	k := imageKey(pluginID, deviceID, key)
	s.mu.RLock()
	defer s.mu.RUnlock()

	entries, ok := s.history[k]
	if !ok || index < 0 || index >= len(entries) {
		return nil, "", time.Time{}, false
	}

	e := entries[index]
	frame := make([]byte, len(e.Data))
	copy(frame, e.Data)
	return frame, e.Mime, e.StoredAt, true
}

// DeleteImages removes all images (latest + history) for every key belonging
// to the given device from both memory and disk.
func (s *ImageStore) DeleteImages(pluginID, deviceID string) {
	prefix := pluginID + ":" + deviceID + ":"
	s.mu.Lock()

	for k := range s.images {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			delete(s.images, k)
		}
	}
	for k := range s.history {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			delete(s.history, k)
		}
	}
	s.mu.Unlock()

	// Remove the entire device directory from disk.
	if s.dataDir != "" {
		dir := filepath.Join(s.dataDir, "images", pluginID, deviceID)
		_ = os.RemoveAll(dir)
	}
}
