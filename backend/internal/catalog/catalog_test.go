package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestFetcherFallback verifies that a Fetcher returns the embedded static
// catalog when the GitHub registry is unreachable.
func TestFetcherFallback(t *testing.T) {
	f := NewFetcher(CatalogJSON)
	// Use a broken HTTP client to force GitHub to fail.
	f.httpClient = &http.Client{Timeout: 1 * time.Nanosecond}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	entries, err := f.Get(ctx)
	_ = err

	if len(entries) == 0 {
		t.Fatal("expected at least one entry from the fallback catalog, got 0")
	}

	first := entries[0]
	if first.Category == "" {
		t.Error("expected Category to be populated from fallback")
	}
	if first.Icon == "" {
		t.Error("expected Icon to be populated from fallback")
	}
	if first.PackageName == "" {
		t.Error("expected PackageName to be populated from fallback")
	}
	if first.Repository == "" {
		t.Error("expected Repository to be populated from fallback")
	}
}

// TestFetcherFallbackParsing verifies the fallback catalog parses correctly.
func TestFetcherFallbackParsing(t *testing.T) {
	f := NewFetcher(CatalogJSON)
	entries := f.parseFallback()

	if len(entries) == 0 {
		t.Fatal("expected entries from embedded catalog")
	}

	// Check a known entry.
	var found bool
	for _, e := range entries {
		if e.PackageName == "doimus-tuya" {
			found = true
			if e.DisplayName != "Tuya" {
				t.Errorf("DisplayName = %q, want %q", e.DisplayName, "Tuya")
			}
			if e.Category != "Switches" {
				t.Errorf("Category = %q, want %q", e.Category, "Switches")
			}
			if e.Icon != "🔌" {
				t.Errorf("Icon = %q, want %q", e.Icon, "🔌")
			}
			if e.Repository != "https://github.com/doimushome/doimus-tuya" {
				t.Errorf("Repository = %q, want %q", e.Repository, "https://github.com/doimushome/doimus-tuya")
			}
		}
	}
	if !found {
		t.Error("expected to find doimus-tuya in fallback catalog")
	}
}

func TestFilterEntries_ByNameDescriptionCategoryTags(t *testing.T) {
	in := []Entry{
		{PackageName: "doimus-kasa-hub", DisplayName: "Kasa Hub", Description: "TPLink Tapo / Kasa hub", Category: "Switches", Tags: []string{"tp-link", "kasa"}},
		{PackageName: "doimus-hue", DisplayName: "Hue", Description: "Hue bridge", Category: "Lighting", Tags: []string{"hue", "philips"}},
	}
	got := filterEntries(in, "kasa")
	if len(got) != 1 || got[0].PackageName != "doimus-kasa-hub" {
		t.Fatalf("expected only doimus-kasa-hub, got %+v", got)
	}

	// Search by category.
	got = filterEntries(in, "lighting")
	if len(got) != 1 || got[0].PackageName != "doimus-hue" {
		t.Fatalf("expected only doimus-hue when searching by category, got %+v", got)
	}

	// Search by tag.
	got = filterEntries(in, "philips")
	if len(got) != 1 || got[0].PackageName != "doimus-hue" {
		t.Fatalf("expected only doimus-hue when searching by tag, got %+v", got)
	}

	// Ensure trimming and case-insensitivity.
	got = filterEntries(in, "  HUE ")
	if len(got) != 1 || got[0].PackageName != "doimus-hue" {
		t.Fatalf("expected only doimus-hue, got %+v", got)
	}

	// Validate blank query passthrough.
	got = filterEntries(in, " ")
	if len(got) != 2 {
		t.Fatalf("expected passthrough for blank query, got %d entries", len(got))
	}
}

func TestFetcherGitHubFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{
				"id": "doimus-test",
				"package_name": "doimus-test",
				"repository": "https://github.com/doimushome/doimus-test",
				"display_name": "Test Plugin",
				"description": "A test plugin",
				"category": "Utility",
				"icon": "🧪",
				"tags": ["test"]
			}
		]`))
	}))
	defer srv.Close()

	f := NewFetcher(nil)
	f.httpClient = srv.Client()

	// Temporarily override the GitHub URL.
	orig := githubRegistryURL
	githubRegistryURL = srv.URL + "/plugins.json"
	defer func() { githubRegistryURL = orig }()

	entries := f.fetchGitHub(context.Background())
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	if entries[0].PackageName != "doimus-test" {
		t.Fatalf("unexpected name: %q", entries[0].PackageName)
	}
	if entries[0].Repository != "https://github.com/doimushome/doimus-test" {
		t.Fatalf("unexpected repository: %q", entries[0].Repository)
	}
	if entries[0].Category != "Utility" {
		t.Fatalf("unexpected category: %q", entries[0].Category)
	}
	if entries[0].Icon != "🧪" {
		t.Fatalf("unexpected icon: %q", entries[0].Icon)
	}
}

func TestSearchReturnsFilteredResults(t *testing.T) {
	f := NewFetcher(CatalogJSON)

	entries, err := f.Search(context.Background(), "tuya")
	if err != nil {
		t.Fatalf("Search returned error: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("expected at least one result for 'tuya'")
	}
	if entries[0].PackageName != "doimus-tuya" {
		t.Errorf("unexpected first result: %q", entries[0].PackageName)
	}
}

func TestSearchEmptyQueryFallsBackToGet(t *testing.T) {
	f := NewFetcher(CatalogJSON)
	f.httpClient = &http.Client{Timeout: 1 * time.Nanosecond} // force fallback

	entries, err := f.Search(context.Background(), "")
	if err != nil {
		t.Fatalf("Search returned error: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("expected entries from fallback for empty query")
	}
}

// registryEntry declares permissions as bare keys; the API must expose them as
// objects so the app's install-time consent dialog has a label to render.
func TestEntriesFromRaw_ResolvesPermissions(t *testing.T) {
	f := NewFetcher(nil)
	entries := f.entriesFromRaw([]registryEntry{{
		ID:          "doimus-test-plugin",
		PackageName: "doimus-test-plugin",
		Repository:  "https://github.com/doimushome/doimus-test-plugin",
		DisplayName: "Test Plugin",
		Category:    "Hub",
		Permissions: []string{"voice"},
	}})

	if len(entries) != 1 {
		t.Fatalf("got %d entries; want 1", len(entries))
	}
	got := entries[0].Permissions
	if len(got) != 1 || got[0].Key != "voice" {
		t.Fatalf("Permissions = %+v; want the voice permission", got)
	}
	if got[0].Label == "" {
		t.Error("Label is empty; the app renders it in the consent dialog")
	}
}

// package_name is the directory the hub clones into. A scoped npm name fails the
// hub's validation and 500s the install — this is how Ring and Zigbee broke.
func TestCatalog_PackageNamesAreUsableDirectoryNames(t *testing.T) {
	f := NewFetcher(CatalogJSON)
	entries := f.parseFallback()
	if len(entries) == 0 {
		t.Fatal("embedded fallback catalogue is empty")
	}

	for _, e := range entries {
		if strings.HasPrefix(e.PackageName, "@") || strings.Contains(e.PackageName, "/") {
			t.Errorf("%s: package name is not a usable directory name", e.PackageName)
		}
	}
}

// The embedded fallback silently drifted once (19 of the registry's 31 plugins),
// hiding a dozen plugins from the app whenever GitHub was unreachable. The
// registry is authoritative; this pins the two together at the points that matter.
func TestEmbeddedFallback_CoversEveryCataloguedPlugin(t *testing.T) {
	f := NewFetcher(CatalogJSON)
	entries := f.parseFallback()

	// Plugins the app must always be able to offer, including ones added after
	// the fallback last drifted.
	for _, want := range []string{
		"doimus-ring", "doimus-zigbee", "doimus-aprica",
		"doimus-hue", "doimus-sonos", "doimus-zwave",
	} {
		var found bool
		for _, e := range entries {
			if e.PackageName == want {
				found = true
				break
			}
		}

		if !found {
			t.Errorf("embedded fallback is missing %q — run `make sync-catalog`", want)
		}
	}
}

func TestEmbeddedFallback_DoesNotOfferReplacedAIAssistant(t *testing.T) {
	entries := NewFetcher(CatalogJSON).parseFallback()
	for _, entry := range entries {
		if entry.PackageName == "doimus-ai-assistant" {
			t.Fatal("deprecated AI assistant plugin must not be offered for installation")
		}
	}
}
