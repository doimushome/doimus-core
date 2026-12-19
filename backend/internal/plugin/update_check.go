package plugin

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// UpdateInfo reports whether a plugin's repository has commits the installed
// copy does not. The comparison is between commit SHAs, not version strings:
// a plugin's package.json version is human-facing and may be stale, while the
// installed commit is what an update would actually move.
type UpdateInfo struct {
	PluginID        string `json:"plugin_id"`
	UpdateAvailable bool   `json:"update_available"`
	CurrentCommit   string `json:"current_commit,omitempty"`
	LatestCommit    string `json:"latest_commit,omitempty"`
	Error           string `json:"error,omitempty"`
}

const (
	// updateCheckTTL keeps a screen polling the plugin list from shelling out
	// to git for every plugin on every open.
	updateCheckTTL = 5 * time.Minute
	// updateCheckTimeout bounds one ls-remote so a dead remote cannot stall a
	// request for the whole fleet.
	updateCheckTimeout = 10 * time.Second
	// updateCheckConcurrency bounds parallel git probes so checking 30 plugins
	// does not fan out 30 connections at once.
	updateCheckConcurrency = 8
)

type updateCheckEntry struct {
	info      UpdateInfo
	checkedAt time.Time
}

// CheckUpdate reports whether the plugin's remote has a newer commit than the
// installed copy. The answer is cached briefly.
func (m *Manager) CheckUpdate(id string) UpdateInfo {
	return m.cachedUpdateCheck(id)
}

// CheckUpdates checks every installed plugin, in parallel (bounded) and
// returns the results sorted by plugin id.
func (m *Manager) CheckUpdates() []UpdateInfo {
	m.mu.RLock()
	ids := make([]string, 0, len(m.plugins))
	for id := range m.plugins {
		ids = append(ids, id)
	}
	m.mu.RUnlock()

	sort.Strings(ids)
	out := make([]UpdateInfo, len(ids))
	sem := make(chan struct{}, updateCheckConcurrency)
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			out[i] = m.cachedUpdateCheck(id)
		}(i, id)
	}
	wg.Wait()
	return out
}

func (m *Manager) cachedUpdateCheck(id string) UpdateInfo {
	m.updateCheckMu.Lock()
	if entry, ok := m.updateChecks[id]; ok && time.Since(entry.checkedAt) < updateCheckTTL {
		m.updateCheckMu.Unlock()
		return entry.info
	}
	m.updateCheckMu.Unlock()

	info := m.probeUpdate(id)

	m.updateCheckMu.Lock()
	if m.updateChecks == nil {
		m.updateChecks = make(map[string]updateCheckEntry)
	}
	m.updateChecks[id] = updateCheckEntry{info: info, checkedAt: time.Now()}
	m.updateCheckMu.Unlock()
	return info
}

// forgetUpdateCheck drops a cached answer so the next check probes the remote
// again after an update or rollback.
func (m *Manager) forgetUpdateCheck(id string) {
	m.updateCheckMu.Lock()
	delete(m.updateChecks, id)
	m.updateCheckMu.Unlock()
}

func (m *Manager) probeUpdate(id string) UpdateInfo {
	info := UpdateInfo{PluginID: id}

	m.mu.RLock()
	p := m.plugins[id]
	m.mu.RUnlock()
	if p == nil {
		info.Error = "plugin not found"
		return info
	}
	// Only git-installed plugins have a remote to compare against; local dev
	// checkouts and url-sourced plugins have no upstream branch.
	if p.Source != "git" || p.Repository == "" || p.Repository == "local" {
		return info
	}

	pluginDir := filepath.Join(m.installDir, p.PackageName)
	current, err := m.currentCommitHash(pluginDir)
	if err != nil {
		info.Error = err.Error()
		return info
	}

	latest, err := remoteHead(p.Repository)
	if err != nil {
		info.Error = err.Error()
		return info
	}

	info.CurrentCommit = current
	info.LatestCommit = latest
	info.UpdateAvailable = current != "" && latest != "" && current != latest
	return info
}

// remoteHead resolves the remote's default-branch HEAD commit without
// fetching any objects.
func remoteHead(repository string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), updateCheckTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "git", "ls-remote", repository, "HEAD")
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git ls-remote: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}

	// Output is "<sha>\tHEAD"; empty means the remote has no commit yet.
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return "", fmt.Errorf("remote returned no HEAD")
	}
	return fields[0], nil
}
