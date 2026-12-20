package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/doimus/backend/internal/backup"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// systemBackupHandler streams a hub backup and applies a restore. Restoring
// writes the archive's data over the hub's files and restarts the hub, so it
// requires an explicit confirmation to avoid an accidental wipe.
type systemBackupHandler struct {
	store      *registry.Store
	dataDir    string
	installDir string
	log        *slog.Logger
}

func (h *systemBackupHandler) dir() string {
	// DataDirectory() is normally ~/.doimus: a dot-directory whose name looks
	// like a file extension to filepath.Ext. Ask the filesystem instead.
	if info, err := os.Stat(h.dataDir); err == nil {
		if info.IsDir() {
			return h.dataDir
		}
		return filepath.Dir(h.dataDir)
	}
	if filepath.Ext(h.dataDir) != "" {
		return filepath.Dir(h.dataDir)
	}
	return h.dataDir
}
func (h *systemBackupHandler) dbPath() string     { return filepath.Join(h.dir(), "doimus.db") }
func (h *systemBackupHandler) configPath() string { return filepath.Join(h.dir(), "config.yaml") }

// download streams a (possibly encrypted) archive of the hub's database and
// configuration.
// GET /api/v1/system/backup?mode=safe|migration with the passphrase in the
// X-Backup-Passphrase header. The legacy passphrase query parameter is still
// accepted for app versions that predate the header.
func (h *systemBackupHandler) download(c *fiber.Ctx) error {
	mode := c.Query("mode", "safe")
	if mode != "safe" && mode != "migration" {
		return badRequest(c, "mode must be 'safe' or 'migration'")
	}
	// Header first: the request logger writes every URL, so a passphrase in the
	// query string would end up in the hub's logs.
	passphrase := c.Get("X-Backup-Passphrase")
	if passphrase == "" {
		passphrase = c.Query("passphrase", "")
	}
	if mode == "migration" && passphrase == "" {
		return badRequest(c, "migration mode requires a passphrase")
	}

	if passphrase != "" {
		c.Set(fiber.HeaderContentType, "application/octet-stream")
		c.Set(fiber.HeaderContentDisposition, `attachment; filename="doimus-backup.enc"`)
	} else {
		c.Set(fiber.HeaderContentType, "application/gzip")
		c.Set(fiber.HeaderContentDisposition, `attachment; filename="doimus-backup.doimus"`)
	}
	c.Set(fiber.HeaderCacheControl, "no-store")

	// Build the archive before sending anything. Streaming it straight to the
	// client commits the 200 status line up front, so a failure midway could
	// only be logged and the app would save a truncated archive as a success.
	// Holding it in memory (the endpoint is single-user and bounded by the
	// upload limit) lets a failed backup answer 500 with a readable error.
	var archive bytes.Buffer
	pluginDataDir := filepath.Join(h.dir(), "plugin-data")
	if err := backup.Write(&archive, h.dbPath(), h.configPath(), Version, h.store.Backup, mode, passphrase, h.installDir, pluginDataDir); err != nil {
		return serverError(c, h.log, fmt.Errorf("backup: %w", err))
	}
	return c.Send(archive.Bytes())
}

// restore applies an uploaded archive, then restarts the hub.
// POST /api/v1/system/restore (multipart: file=<archive>, confirm=RESTORE, passphrase=<optional>)
func (h *systemBackupHandler) restore(c *fiber.Ctx) error {
	if c.FormValue("confirm") != "RESTORE" {
		return badRequest(c, "confirmation required: send confirm=RESTORE")
	}
	file, err := c.FormFile("file")
	if err != nil {
		return badRequest(c, "a backup file is required (multipart field 'file')")
	}

	passphrase := c.FormValue("passphrase", "")

	// Stream the upload to a temporary file so we don't hold large archives in memory.
	fd, err := os.CreateTemp(h.dir(), ".upload-backup-")
	if err != nil {
		return serverError(c, h.log, fmt.Errorf("create temp file: %w", err))
	}
	tmpFilePath := fd.Name()
	cleanupUpload := func() { _ = os.Remove(tmpFilePath) }

	fileF, err := file.Open()
	if err != nil {
		cleanupUpload()
		return badRequest(c, "could not read the uploaded file")
	}
	written, err := io.Copy(fd, fileF)
	closeErr := fd.Close()
	if closeErr != nil {
		h.log.Error("failed to close upload temp file", "error", closeErr)
	}
	if err != nil {
		cleanupUpload()
		return serverError(c, h.log, fmt.Errorf("save upload: %w", err))
	}

	pluginDataDir := filepath.Join(h.dir(), "plugin-data")
	safety, err := backup.RestoreFromPath(tmpFilePath, h.dbPath(), h.configPath(), passphrase, h.installDir, pluginDataDir)
	if err != nil {
		cleanupUpload()
		// A decryption failure is the user's to fix (wrong or missing
		// passphrase), not an internal error: answer 400 with a message the
		// app can show, so it is not hidden behind a generic 500.
		if errors.Is(err, backup.ErrPassphrase) {
			return badRequest(c, err.Error())
		}
		return serverError(c, h.log, err)
	}
	defer cleanupUpload()

	// Prune old safety backups so stale copies don't accumulate on disk.
	// They live beside the database, i.e. in the same directory h.dir() uses.
	pruneOldSafety(h.dir())

	// Build the response before restarting — the hub will shut down and the
	// client needs to see the success response before the connection drops.
	resp := fiber.Map{
		"restored":       true,
		"restarting":     true,
		"safety_backup":  safety,
		"uploaded_bytes": written,
	}

	// Restart in the background so the response can be sent to the client
	// before the process shuts down. The select with default is non-blocking
	// — if the channel is full (another restart pending), we still return success.
	go func() {
		select {
		case RestartCh <- struct{}{}:
		default:
		}
	}()

	return ok(c, resp)
}

// pruneOldSafety removes .restore-safety-* directories older than 7 days from
// dir, the same directory that holds the hub database and its safety copies.
func pruneOldSafety(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return // Best-effort — don't block restart on cleanup failure.
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), ".restore-safety-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if time.Since(info.ModTime()) > 7*24*time.Hour {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}
