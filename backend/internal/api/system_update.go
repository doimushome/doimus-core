package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
	"golang.org/x/mod/semver"
)

// releasesAPI is the GitHub endpoint used to discover the latest release tag.
const releasesAPI = "https://api.github.com/repos/doimushome/doimus-core/releases/latest"

// systemUpdateHandler reports whether a newer hub release exists.
//
// The hub runs in a container and cannot pull the image it is running from, so
// applying an update is done on the host (see the Makefile's deploy target).
// This handler only checks, and caches the answer so the app can poll cheaply.
type systemUpdateHandler struct {
	log    *slog.Logger
	client *http.Client
	url    string

	mu       sync.Mutex
	cached   *updateStatus
	cachedAt time.Time
}

type updateStatus struct {
	Current   string `json:"current"`
	Latest    string `json:"latest,omitempty"`
	Available bool   `json:"available"`
	Error     string `json:"error,omitempty"`
}

func newSystemUpdateHandler(log *slog.Logger, client *http.Client) *systemUpdateHandler {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &systemUpdateHandler{log: log, client: client, url: releasesAPI}
}

// check reports the current version and whether a newer release is available.
// GET /api/v1/system/update/check
func (h *systemUpdateHandler) check(c *fiber.Ctx) error {
	return ok(c, h.status(c.Context()))
}

func (h *systemUpdateHandler) status(ctx context.Context) updateStatus {
	h.mu.Lock()
	if h.cached != nil && time.Since(h.cachedAt) < time.Hour {
		cached := *h.cached
		h.mu.Unlock()
		return cached
	}
	h.mu.Unlock()

	status := updateStatus{Current: Version}
	tag, err := h.latestTag(ctx)
	if err != nil {
		status.Error = err.Error()
	} else {
		status.Latest = strings.TrimPrefix(strings.TrimSpace(tag), "v")
		// semver wants the "v" prefix; an unparseable tag leaves the release
		// unknown rather than claiming an update that is not there.
		current, latest := "v"+status.Current, "v"+status.Latest
		if semver.IsValid(current) && semver.IsValid(latest) {
			status.Available = semver.Compare(current, latest) < 0
		}
	}

	h.mu.Lock()
	h.cached = &status
	h.cachedAt = time.Now()
	h.mu.Unlock()
	return status
}

func (h *systemUpdateHandler) latestTag(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "doimus-hub")
	resp, err := h.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("release lookup returned %d", resp.StatusCode)
	}
	var body struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&body); err != nil {
		return "", err
	}
	return body.TagName, nil
}
