package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/doimus/backend/config"
	"github.com/gofiber/fiber/v2"
	"golang.org/x/mod/semver"
)

// releasesAPI is the GitHub endpoint used to discover the latest release tag.
const releasesAPI = "https://api.github.com/repos/doimushome/doimus-core/releases/latest"

// systemUpdateHandler reports whether a newer hub release exists, and asks the
// hub host to apply it.
//
// The hub runs in an unprivileged container and cannot pull the image it is
// running from: applying an update is a host operation. The apply handler
// writes the update-requested flag the host-side updater watches (the same
// flag-file pattern as board poweroff and the SSH toggle). The check answer is
// cached so the app can poll cheaply.
type systemUpdateHandler struct {
	log    *slog.Logger
	client *http.Client
	url    string

	// consumeWait bounds how long apply waits for the host watcher to consume
	// the request flag. A watcher removes it within moments; a deployment with
	// no watcher leaves it, and apply reports that the hub cannot self-update.
	consumeWait time.Duration

	mu       sync.Mutex
	cached   *updateStatus
	cachedAt time.Time
}

type updateStatus struct {
	Current   string `json:"current"`
	Latest    string `json:"latest,omitempty"`
	Available bool   `json:"available"`
	Error     string `json:"error,omitempty"`
	// State and Message mirror the host updater's status file while an update
	// runs; empty string means no host updater has reported anything.
	State   string `json:"state,omitempty"`
	Message string `json:"message,omitempty"`
}

// hostUpdateStatus is the file the host-side updater writes to
// UpdateStatusPath while it pulls and restarts the hub.
type hostUpdateStatus struct {
	State     string `json:"state"`
	Version   string `json:"version,omitempty"`
	Message   string `json:"message,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

// hostUpdateStatusTTL bounds how long a terminal host outcome stays visible
// after the host wrote it. The status file persists across restarts, so without
// this an old "done" would be reported forever and the app would claim an
// update just happened every time the Updates screen is opened.
const hostUpdateStatusTTL = 15 * time.Minute

// hostUpdateStatusIsFresh reports whether a host status is recent enough to
// show. In-progress states are always shown; terminal outcomes need a valid
// updated_at within hostUpdateStatusTTL.
func hostUpdateStatusIsFresh(hs hostUpdateStatus) bool {
	if hs.State != "done" && hs.State != "failed" {
		return true
	}
	t, err := time.Parse(time.RFC3339, hs.UpdatedAt)
	return err == nil && time.Since(t) <= hostUpdateStatusTTL
}

func newSystemUpdateHandler(log *slog.Logger, client *http.Client) *systemUpdateHandler {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &systemUpdateHandler{log: log, client: client, url: releasesAPI, consumeWait: 8 * time.Second}
}

// check reports the current version and whether a newer release is available,
// plus the host updater's live state when it has reported one.
// GET /api/v1/system/update/check
func (h *systemUpdateHandler) check(c *fiber.Ctx) error {
	force := c.Query("refresh") == "1" || c.Query("refresh") == "true"
	st := h.status(c.Context(), force)
	// Read the host status live, never from the cache: the app polls this
	// endpoint while an update is in progress. Stale outcomes are suppressed:
	// "done" only describes the version now running (and only while it is the
	// latest), "failed" matters only while an update is still available, and
	// both expire after hostUpdateStatusTTL.
	if hs, ok := readHostUpdateStatus(); ok && hostUpdateStatusIsFresh(hs) {
		show := true
		switch hs.State {
		case "done":
			show = hs.Version == Version && !st.Available
		case "failed":
			show = st.Available
		}
		if show {
			st.State, st.Message = hs.State, hs.Message
		}
	}
	return ok(c, st)
}

// apply asks the hub host to pull and install the latest release.
//
// POST /api/v1/system/update/apply
//
// The hub writes the update-requested flag (the target version, from the
// checked GitHub release) and waits briefly for the host watcher to consume
// it. The watcher then pulls the image and recreates the container, which
// restarts the hub — so this returns as soon as the request is taken, not
// when the update finishes.
func (h *systemUpdateHandler) apply(c *fiber.Ctx) error {
	st := h.status(c.Context(), true)
	if st.Error != "" {
		return serverError(c, h.log, fmt.Errorf("update check: %s", st.Error))
	}
	// Latest passed a semver comparison in status(); build the flag payload.
	target := strings.TrimSpace(st.Latest)
	if !st.Available || target == "" {
		return badRequest(c, "no update available")
	}

	flag := config.UpdateRequestPath()
	if err := os.WriteFile(flag, []byte(target+"\n"), 0o644); err != nil {
		return serverError(c, h.log, fmt.Errorf("write update request: %w", err))
	}

	// The host watcher removes the flag as soon as it starts, then spends
	// minutes pulling the image. If nobody consumes it, this deployment has no
	// host updater (dev, hand-rolled compose): remove it and say so.
	deadline := time.Now().Add(h.consumeWait)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(flag); os.IsNotExist(err) {
			if h.log != nil {
				h.log.Info("update requested; waiting for the host updater to apply it", "version", target)
			}
			return ok(c, fiber.Map{"requested": true, "version": target})
		}
		time.Sleep(150 * time.Millisecond)
	}

	if err := os.Remove(flag); err != nil && !os.IsNotExist(err) {
		h.log.Warn("could not remove unconsumed update flag", "error", err, "path", flag)
	}
	msg := "this hub has no host updater — update it from the hub host (re-run the installer, or run docker compose pull && docker compose up -d)"
	return c.Status(fiber.StatusNotImplemented).JSON(apiResponse{Error: &msg})
}

// readHostUpdateStatus reads the status file written by the host-side updater.
// A missing or unreadable file means no host updater is reporting.
func readHostUpdateStatus() (hostUpdateStatus, bool) {
	raw, err := os.ReadFile(config.UpdateStatusPath())
	if err != nil {
		return hostUpdateStatus{}, false
	}
	var st hostUpdateStatus
	if err := json.Unmarshal(raw, &st); err != nil {
		return hostUpdateStatus{}, false
	}
	if st.State == "" {
		return hostUpdateStatus{}, false
	}
	return st, true
}

// status reports the current version and the latest release. The GitHub lookup
// is cached for an hour; force bypasses the cache for an explicit "Check again".
func (h *systemUpdateHandler) status(ctx context.Context, force bool) updateStatus {
	h.mu.Lock()
	if !force && h.cached != nil && time.Since(h.cachedAt) < time.Hour {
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
