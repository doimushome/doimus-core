package catalog

import (
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/doimus/backend/internal/permission"
)

// CatalogJSON is the embedded static catalog, the fallback when the GitHub
// registry (doimus-plugins/plugins.json) is unreachable.
//
//go:embed catalog.json
var CatalogJSON []byte

// Entry is a single plugin from the curated registry.
type Entry struct {
	DisplayName string                  `json:"display_name"`
	Description string                  `json:"description"`
	Repository  string                  `json:"repository"`
	PackageName string                  `json:"package_name"`
	Category    string                  `json:"category"`
	Icon        string                  `json:"icon"`
	Tags        []string                `json:"tags"`
	Permissions []permission.Permission `json:"permissions"`
}

// registryEntry mirrors the plugins.json format from doimus-plugins repo.
// Permissions are bare keys there; they are resolved to objects for the API.
type registryEntry struct {
	ID          string   `json:"id"`
	PackageName string   `json:"package_name"`
	Repository  string   `json:"repository"`
	DisplayName string   `json:"display_name"`
	Description string   `json:"description"`
	Category    string   `json:"category"`
	Icon        string   `json:"icon"`
	Tags        []string `json:"tags"`
	Permissions []string `json:"permissions"`
}

var githubRegistryURL = "https://raw.githubusercontent.com/doimushome/doimus-plugins/main/plugins.json"

// Fetcher caches the plugin catalog with a configurable TTL.
// Sources: GitHub registry (doimus-plugins/plugins.json) → embedded fallback.
type Fetcher struct {
	mu          sync.RWMutex
	entries     []Entry
	lastFetched time.Time
	httpClient  *http.Client
	fallback    []byte // embedded catalog.json bytes
}

// catalogTTL is how long a fetched catalog is served from cache.
const catalogTTL = time.Hour

// NewFetcher creates a Fetcher with static fallback bytes.
func NewFetcher(fallback []byte) *Fetcher {
	return &Fetcher{
		httpClient: &http.Client{Timeout: 10 * time.Second},
		fallback:   fallback,
	}
}

// Get returns cached entries if within TTL, otherwise fetches from sources.
// Priority: GitHub registry → embedded fallback.
func (f *Fetcher) Get(ctx context.Context) ([]Entry, error) {
	f.mu.RLock()
	if len(f.entries) > 0 && time.Since(f.lastFetched) < catalogTTL {
		entries := f.entries
		f.mu.RUnlock()
		return entries, nil
	}
	f.mu.RUnlock()

	// Try GitHub registry (curated, authoritative).
	entries := f.fetchGitHub(ctx)
	if len(entries) > 0 {
		f.mu.Lock()
		f.entries = entries
		f.lastFetched = time.Now()
		f.mu.Unlock()
		return entries, nil
	}

	// Final fallback: embedded static catalog.
	return f.parseFallback(), nil
}

// Search returns entries matching a query.
// If query is blank, it falls back to Get() behavior.
func (f *Fetcher) Search(ctx context.Context, query string) ([]Entry, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return f.Get(ctx)
	}

	// Get full catalog and filter locally.
	entries, err := f.Get(ctx)
	if err != nil {
		return nil, err
	}
	return filterEntries(entries, q), nil
}

// fetchGitHub fetches the curated plugins.json from the doimus-plugins repo.
func (f *Fetcher) fetchGitHub(ctx context.Context) []Entry {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubRegistryURL, nil)
	if err != nil {
		return nil
	}
	resp, err := f.httpClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var raw []registryEntry
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024)).Decode(&raw); err != nil {
		return nil
	}

	return f.entriesFromRaw(raw)
}

// parseFallback decodes the embedded static catalog.json into []Entry.
func (f *Fetcher) parseFallback() []Entry {
	if len(f.fallback) == 0 {
		return nil
	}
	var raw []registryEntry
	if err := json.Unmarshal(f.fallback, &raw); err != nil {
		return nil
	}
	return f.entriesFromRaw(raw)
}

// entriesFromRaw converts registry entries to catalog Entry types.
func (f *Fetcher) entriesFromRaw(raw []registryEntry) []Entry {
	entries := make([]Entry, 0, len(raw))
	for _, r := range raw {
		pkg := r.PackageName
		if pkg == "" {
			pkg = r.ID
		}
		entries = append(entries, Entry{
			DisplayName: r.DisplayName,
			Description: r.Description,
			Repository:  r.Repository,
			PackageName: pkg,
			Category:    r.Category,
			Icon:        r.Icon,
			Tags:        r.Tags,
			Permissions: permission.Resolve(r.Permissions),
		})
	}
	return entries
}

func filterEntries(entries []Entry, q string) []Entry {
	if strings.TrimSpace(q) == "" {
		return entries
	}
	query := strings.ToLower(strings.TrimSpace(q))
	filtered := make([]Entry, 0, len(entries))
	for _, e := range entries {
		if strings.Contains(strings.ToLower(e.PackageName), query) ||
			strings.Contains(strings.ToLower(e.DisplayName), query) ||
			strings.Contains(strings.ToLower(e.Description), query) ||
			strings.Contains(strings.ToLower(e.Category), query) ||
			slices.ContainsFunc(e.Tags, func(t string) bool {
				return strings.Contains(strings.ToLower(t), query)
			}) {
			filtered = append(filtered, e)
		}
	}
	return filtered
}
