package registry

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/doimus/backend/internal/crypto"
	_ "github.com/mattn/go-sqlite3"
)

// Store is the SQLite-backed persistence layer for devices, automations, and plugins.
type Store struct {
	db     *sql.DB
	secret string
}

// NewStore opens (or creates) the SQLite database at the given path and runs migrations.
// The secret is used to encrypt sensitive plugin configuration fields at rest.
func NewStore(path string, secret string) (*Store, error) {
	// _busy_timeout: with MaxOpenConns(4) several writers can share the file, so
	// a locked write waits for the lock instead of failing with SQLITE_BUSY.
	db, err := sql.Open("sqlite3", path+"?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	// SC-P1-12: Run integrity check on startup.
	var integrityResult string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&integrityResult); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("integrity check failed: %w", err)
	}
	if integrityResult != "ok" {
		// Attempt recovery from backup if available.
		backupPath := path + ".backup"
		if _, statErr := os.Stat(backupPath); statErr == nil {
			_ = db.Close()
			// Keep the recovery snapshot intact until the restored database has
			// migrated and a fresh snapshot has been written successfully.
			for _, sidecar := range []string{path + "-wal", path + "-shm"} {
				if err := os.Remove(sidecar); err != nil && !os.IsNotExist(err) {
					return nil, fmt.Errorf("remove stale sqlite sidecar %s: %w", sidecar, err)
				}
			}
			if copyErr := copyFileAtomic(backupPath, path); copyErr != nil {
				return nil, fmt.Errorf("database corrupt (integrity: %s) and backup recovery failed: %w", integrityResult, copyErr)
			}
			db2, err2 := sql.Open("sqlite3", path+"?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000")
			if err2 != nil {
				return nil, fmt.Errorf("reopen after backup restore: %w", err2)
			}
			if err2 := db2.Ping(); err2 != nil {
				_ = db2.Close()
				return nil, fmt.Errorf("ping after backup restore: %w", err2)
			}
			db = db2
		} else {
			_ = db.Close()
			return nil, fmt.Errorf("database corrupt (integrity: %s) and no backup found", integrityResult)
		}
	}

	if path == ":memory:" {
		// A SQLite :memory: database is per connection: a pool of several
		// connections would each see a separate, empty schema. Keep one.
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(4)
	}
	s := &Store{
		db:     db,
		secret: secret,
	}
	if err := s.applyMigrations(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}

	// SEC-09: Restrict database file to owner-only read/write.
	// Skip for in-memory databases used in tests.
	if path != ":memory:" {
		if err := os.Chmod(path, 0600); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("chmod database: %w", err)
		}
		// SQLite creates the WAL/SHM sidecars with the default umask (0644),
		// which would let a plugin process (different uid) read recent database
		// pages. Lock them down alongside the database file.
		for _, sidecar := range []string{path + "-wal", path + "-shm"} {
			if err := os.Chmod(sidecar, 0600); err != nil && !os.IsNotExist(err) {
				_ = db.Close()
				return nil, fmt.Errorf("chmod sqlite sidecar %s: %w", sidecar, err)
			}
		}
	}

	// Create initial backup after successful open/migrate. Skipped for in-memory
	// databases: VACUUM INTO would otherwise drop a literal ":memory:.backup"
	// file into whatever directory the process runs from.
	if path != ":memory:" {
		if err := s.Backup(path + ".backup"); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("create database recovery backup: %w", err)
		}
	}

	return s, nil
}

// Close closes the underlying SQLite database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// ----- Device CRUD -----

func (s *Store) GetAllDevices() ([]*Device, error) {
	rows, err := s.db.Query(`SELECT id, name, type, room, plugin_id, state, capabilities, metadata, extra, created_at, updated_at FROM devices`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var devices []*Device
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		devices = append(devices, d)
	}
	return devices, rows.Err()
}

func (s *Store) GetDeviceByID(id string) (*Device, error) {
	row := s.db.QueryRow(`SELECT id, name, type, room, plugin_id, state, capabilities, metadata, extra, created_at, updated_at FROM devices WHERE id = ?`, id)
	return scanDevice(row)
}

func (s *Store) SaveDevice(d *Device) error {
	stateJSON, err := json.Marshal(d.State)
	if err != nil {
		return err
	}
	capsJSON, err := json.Marshal(d.Capabilities)
	if err != nil {
		return err
	}
	metaJSON, err := json.Marshal(d.Metadata)
	if err != nil {
		return err
	}
	extraJSON, err := json.Marshal(d.Extra)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`
		INSERT INTO devices (id, name, type, room, plugin_id, state, capabilities, metadata, extra, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name         = excluded.name,
			type         = excluded.type,
			room         = excluded.room,
			plugin_id    = excluded.plugin_id,
			state        = excluded.state,
			capabilities = excluded.capabilities,
			metadata     = excluded.metadata,
			extra        = excluded.extra,
			updated_at   = excluded.updated_at
	`, d.ID, d.Name, string(d.Type), d.Room, d.PluginID,
		string(stateJSON), string(capsJSON), string(metaJSON), string(extraJSON),
		d.CreatedAt.UTC(), d.UpdatedAt.UTC())
	if err != nil {
		return err
	}
	// The room memory trails every persisted assignment, so a row that is later
	// deleted and re-created still knows which room the user gave it. An empty
	// room is not recorded: registration saves the device before the recalled
	// room is applied, and unassigning clears the memory via ForgetDeviceRoom.
	if d.Room == "" {
		return nil
	}
	return s.RememberDeviceRoom(d.ID, d.PluginID, d.Room)
}

func (s *Store) DeleteDevice(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op after Commit

	if _, err := tx.Exec(`DELETE FROM devices WHERE id = ?`, id); err != nil {
		return err
	}

	if _, err := tx.Exec(`DELETE FROM device_state_samples WHERE device_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM device_state_timeline WHERE device_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM device_energy_tracker WHERE device_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM device_monthly_energy WHERE device_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM device_daily_energy WHERE device_id = ?`, id); err != nil {
		return err
	}

	// Remove automations that reference the deleted device ID in trigger, conditions, or actions.
	rows, err := tx.Query(`SELECT id, data FROM automations`)
	if err != nil {
		return err
	}
	var toDelete []string
	for rows.Next() {
		var rowID, data string
		if scanErr := rows.Scan(&rowID, &data); scanErr != nil {
			rows.Close()
			return scanErr
		}
		if automationReferencesDevice(data, id) {
			toDelete = append(toDelete, rowID)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, aid := range toDelete {
		if _, err := tx.Exec(`DELETE FROM automations WHERE id = ?`, aid); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// automationReferencesDevice reports whether the JSON-encoded automation data
// references the given deviceID. It decodes into the typed AutomationRule and
// reuses RuleReferencesDevice instead of re-implementing the traversal.
func automationReferencesDevice(data, deviceID string) bool {
	// Quick substring check first to avoid full JSON decode on every row.
	if !jsonContainsDeviceID(data, deviceID) {
		return false
	}

	var rule AutomationRule
	if err := json.Unmarshal([]byte(data), &rule); err != nil {
		return false
	}
	return RuleReferencesDevice(&rule, deviceID)
}

// jsonContainsDeviceID is a fast substring pre-filter before full JSON decode.
// SC-P3-07: wrap deviceID in quotes to avoid partial ID matches (e.g. "abc" matching "abcdef").
func jsonContainsDeviceID(data, deviceID string) bool {
	return len(data) > 0 && len(deviceID) > 0 &&
		(strings.Contains(data, `"`+deviceID+`"`) ||
			strings.Contains(data, `"device_id":"`+deviceID+`"`) ||
			strings.Contains(data, `"device_id": "`+deviceID+`"`))
}

// ----- Automation CRUD -----

func (s *Store) GetAllAutomationRows() ([]AutomationRow, error) {
	rows, err := s.db.Query(`SELECT id, name, enabled, data, created_at FROM automations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []AutomationRow
	for rows.Next() {
		var r AutomationRow
		var enabled int
		if err := rows.Scan(&r.ID, &r.Name, &enabled, &r.Data, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.Enabled = enabled == 1
		result = append(result, r)
	}
	return result, rows.Err()
}

func (s *Store) SaveAutomationRow(r AutomationRow) error {
	enabled := 0
	if r.Enabled {
		enabled = 1
	}
	_, err := s.db.Exec(`
		INSERT INTO automations (id, name, enabled, data, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name    = excluded.name,
			enabled = excluded.enabled,
			data    = excluded.data
	`, r.ID, r.Name, enabled, r.Data, r.CreatedAt.UTC())
	return err
}

func (s *Store) DeleteAutomation(id string) error {
	_, err := s.db.Exec(`DELETE FROM automations WHERE id = ?`, id)
	return err
}

func (s *Store) SetAutomationEnabled(id string, enabled bool) error {
	v := 0
	if enabled {
		v = 1
	}
	_, err := s.db.Exec(`UPDATE automations SET enabled = ? WHERE id = ?`, v, id)
	return err
}

// ----- Plugin CRUD -----

func (s *Store) decryptConfig(config string) (string, error) {
	if config == "" || config == "{}" {
		return config, nil
	}
	if s.secret == "" {
		return "", fmt.Errorf("decryptConfig: no secret configured, cannot decrypt plugin config")
	}
	decrypted, err := crypto.Decrypt(config, s.secret)
	if err != nil {
		return "", fmt.Errorf("decryptConfig: %w", err)
	}
	return decrypted, nil
}

func (s *Store) encryptConfig(config string) (string, error) {
	if config == "" || config == "{}" {
		return config, nil
	}
	if s.secret == "" {
		return "", fmt.Errorf("encryptConfig: no secret configured, cannot encrypt plugin config")
	}
	encrypted, err := crypto.Encrypt(config, s.secret)
	if err != nil {
		return "", fmt.Errorf("encryptConfig: %w", err)
	}
	return encrypted, nil
}

func (s *Store) GetAllPluginRows() ([]PluginRow, error) {
	rows, err := s.db.Query(`SELECT id, package_name, repository, display_name, version, source, status, enabled, config, error_message, restart_count, integrity_hash, warning_code, warning_message, permissions, created_at FROM plugins`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []PluginRow
	for rows.Next() {
		var r PluginRow
		var enabled int
		if err := rows.Scan(&r.ID, &r.PackageName, &r.Repository, &r.DisplayName, &r.Version, &r.Source, &r.Status, &enabled, &r.Config, &r.ErrorMessage, &r.RestartCount, &r.IntegrityHash, &r.WarningCode, &r.WarningMessage, &r.Permissions, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.Enabled = enabled != 0
		decrypted, decErr := s.decryptConfig(r.Config)
		if decErr != nil {
			return nil, decErr
		}
		r.Config = decrypted
		result = append(result, r)
	}
	return result, rows.Err()
}

func (s *Store) GetPluginRow(id string) (*PluginRow, error) {
	var r PluginRow
	var enabled int
	err := s.db.QueryRow(`SELECT id, package_name, repository, display_name, version, source, status, enabled, config, error_message, restart_count, integrity_hash, warning_code, warning_message, permissions, created_at FROM plugins WHERE id = ?`, id).
		Scan(&r.ID, &r.PackageName, &r.Repository, &r.DisplayName, &r.Version, &r.Source, &r.Status, &enabled, &r.Config, &r.ErrorMessage, &r.RestartCount, &r.IntegrityHash, &r.WarningCode, &r.WarningMessage, &r.Permissions, &r.CreatedAt)
	if err != nil {
		return nil, err
	}
	r.Enabled = enabled != 0
	dec, decErr2 := s.decryptConfig(r.Config)
	if decErr2 != nil {
		return nil, decErr2
	}
	r.Config = dec
	return &r, nil
}

func (s *Store) SavePluginRow(r PluginRow) error {
	encryptedConfig, encErr := s.encryptConfig(r.Config)
	if encErr != nil {
		return encErr
	}
	enabled := 0
	if r.Enabled {
		enabled = 1
	}
	_, err := s.db.Exec(`
		INSERT INTO plugins (id, package_name, repository, display_name, version, source, status, enabled, config, error_message, restart_count, integrity_hash, warning_code, warning_message, permissions, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(id) DO UPDATE SET
					package_name   = excluded.package_name,
					repository     = excluded.repository,
					display_name   = excluded.display_name,
					version        = excluded.version,
					source         = excluded.source,
					status         = excluded.status,
					enabled        = excluded.enabled,
					config         = excluded.config,
					error_message  = excluded.error_message,
					restart_count  = excluded.restart_count,
					integrity_hash = excluded.integrity_hash,
					warning_code   = excluded.warning_code,
					warning_message= excluded.warning_message,
					permissions    = excluded.permissions
		`, r.ID, r.PackageName, r.Repository, r.DisplayName, r.Version, r.Source, r.Status, enabled, encryptedConfig, r.ErrorMessage, r.RestartCount, r.IntegrityHash, r.WarningCode, r.WarningMessage, r.Permissions, r.CreatedAt.UTC())
	return err
}

func (s *Store) DeletePlugin(id string) error {
	_, err := s.db.Exec(`DELETE FROM plugins WHERE id = ?`, id)
	return err
}

func (s *Store) SetPluginStatus(id, status, errorMsg string) error {
	_, err := s.db.Exec(`UPDATE plugins SET status = ?, error_message = ? WHERE id = ?`, status, errorMsg, id)
	return err
}

// SetPluginRestartCount persists the crash-restart counter so it survives a
// hub restart instead of silently resetting to zero.
func (s *Store) SetPluginRestartCount(id string, count int) error {
	_, err := s.db.Exec(`UPDATE plugins SET restart_count = ? WHERE id = ?`, count, id)
	return err
}

// SetPluginEnabled persists the enabled/disabled flag for a plugin.
func (s *Store) SetPluginEnabled(id string, enabled bool) error {
	val := 0
	if enabled {
		val = 1
	}
	_, err := s.db.Exec(`UPDATE plugins SET enabled = ? WHERE id = ?`, val, id)
	return err
}

// SetPluginWarning stores the active structured warning for a plugin. Passing
// an empty code/message clears the warning.
func (s *Store) SetPluginWarning(id, code, message string) error {
	_, err := s.db.Exec(`UPDATE plugins SET warning_code = ?, warning_message = ? WHERE id = ?`, code, message, id)
	return err
}

func (s *Store) SetPluginVersion(id, version string) error {
	_, err := s.db.Exec(`UPDATE plugins SET version = ? WHERE id = ?`, version, id)
	return err
}

// SetPluginPermissions replaces the stored permission keys for a plugin. Used
// after an update so a manifest that added a capability takes effect without a
// reinstall.
func (s *Store) SetPluginPermissions(id, permissionsJSON string) error {
	_, err := s.db.Exec(`UPDATE plugins SET permissions = ? WHERE id = ?`, permissionsJSON, id)
	return err
}

func (s *Store) SetPluginIntegrityHash(id, hash string) error {
	_, err := s.db.Exec(`UPDATE plugins SET integrity_hash = ? WHERE id = ?`, hash, id)
	return err
}

// ----- Revoked tokens -----

// RevokeToken persists a revoked JWT jti to the database.
func (s *Store) RevokeToken(jti string, revokedAt time.Time) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO revoked_tokens (jti, revoked_at) VALUES (?, ?)`, jti, revokedAt.UTC())
	return err
}

// GetRevokedJTIs returns revoked JTIs from the past year (SC-P3-04: expiry filter).
func (s *Store) GetRevokedJTIs() ([]string, error) {
	rows, err := s.db.Query(`SELECT jti FROM revoked_tokens WHERE revoked_at > datetime('now', '-1 year')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jtis []string
	for rows.Next() {
		var jti string
		if err := rows.Scan(&jti); err != nil {
			return nil, err
		}
		jtis = append(jtis, jti)
	}
	return jtis, rows.Err()
}

// ----- Execution log CRUD -----

// SaveExecutionLog inserts or replaces an execution log row.
func (s *Store) SaveExecutionLog(log ExecutionLogRow) error {
	_, err := s.db.Exec(`
		INSERT OR REPLACE INTO automation_execution_logs (id, rule_id, triggered_at, outcome, detail)
		VALUES (?, ?, ?, ?, ?)
	`, log.ID, log.RuleID, log.TriggeredAt.UTC(), log.Outcome, log.Detail)
	return err
}

// GetExecutionLogs returns up to limit rows for ruleID ordered by triggered_at DESC.
func (s *Store) GetExecutionLogs(ruleID string, limit int) ([]ExecutionLogRow, error) {
	rows, err := s.db.Query(
		`SELECT id, rule_id, triggered_at, outcome, detail
		 FROM automation_execution_logs
		 WHERE rule_id = ?
		 ORDER BY triggered_at DESC
		 LIMIT ?`,
		ruleID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []ExecutionLogRow
	for rows.Next() {
		var r ExecutionLogRow
		if err := rows.Scan(&r.ID, &r.RuleID, &r.TriggeredAt, &r.Outcome, &r.Detail); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

// Backup atomically replaces the recovery snapshot with a consistent SQLite
// snapshot. VACUUM INTO requires a nonexistent destination, so build it beside
// the current backup and rename only after the snapshot is complete.
func (s *Store) Backup(path string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("create temporary backup: %w", err)
	}
	tmpPath := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temporary backup: %w", err)
	}
	if err := os.Remove(tmpPath); err != nil {
		return fmt.Errorf("prepare temporary backup: %w", err)
	}
	defer os.Remove(tmpPath)

	if _, err := s.db.Exec("VACUUM INTO ?", tmpPath); err != nil {
		return fmt.Errorf("snapshot database: %w", err)
	}
	if err := os.Chmod(tmpPath, 0600); err != nil {
		return fmt.Errorf("restrict backup permissions: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace backup: %w", err)
	}
	return nil
}

func copyFileAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+"-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, dst)
}

// PruneExecutionLogs deletes execution log entries older than 30 days (SC-P3-05).
func (s *Store) PruneExecutionLogs() error {
	_, err := s.db.Exec(`DELETE FROM automation_execution_logs WHERE triggered_at < datetime('now', '-30 days')`)
	return err
}

// PruneRevokedTokens deletes revocations older than the window GetRevokedJTIs
// reads back. Nothing removed these rows before, so the table grew by one per
// logout or forced sign-out, indefinitely. Keeping a margin over the read
// window means a token revoked near the boundary is still honoured.
func (s *Store) PruneRevokedTokens() error {
	_, err := s.db.Exec(`DELETE FROM revoked_tokens WHERE revoked_at < datetime('now', '-1 year', '-7 days')`)
	return err
}

// CheckpointWAL truncates the write-ahead log back into the main database.
//
// The database runs in WAL mode and is pruned continuously, but nothing ever
// checkpointed, so the -wal file only grew: measured on a dev hub it had
// reached 4.1 MB against a 4.0 MB database. On a board whose SQLite lives on
// an SD card that is sustained write amplification for no benefit. TRUNCATE
// resets the file to zero length once the checkpoint completes.
func (s *Store) CheckpointWAL() error {
	_, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

// ----- Row types -----

// AutomationRow is the raw database representation of an automation.
type AutomationRow struct {
	ID        string
	Name      string
	Enabled   bool
	Data      string // JSON
	CreatedAt time.Time
}

// ExecutionLogRow is the raw database representation of an automation execution log.
type ExecutionLogRow struct {
	ID          string
	RuleID      string
	TriggeredAt time.Time
	Outcome     string
	Detail      string
}

// PluginRow is the raw database representation of a plugin.
type PluginRow struct {
	ID             string
	PackageName    string
	Repository     string
	DisplayName    string
	Version        string
	Source         string // git | url
	Status         string
	Enabled        bool   // false = disabled (installed but not running)
	Config         string // JSON
	ErrorMessage   string
	RestartCount   int    // SC-P3-16: persisted restart count
	IntegrityHash  string // SEC-31: SHA-256 of plugin main entry
	WarningCode    string // structured warning identifier (e.g. "tuya_api_not_subscribed")
	WarningMessage string // user-facing warning text
	Permissions    string // JSON array of validated permission strings (e.g. ["voice","camera"])
	CreatedAt      time.Time
}

// ----- helpers -----

type scanner interface {
	Scan(dest ...any) error
}

func scanDevice(s scanner) (*Device, error) {
	var d Device
	var stateJSON, capsJSON, metaJSON, extraJSON string
	var devType string
	if err := s.Scan(&d.ID, &d.Name, &devType, &d.Room, &d.PluginID, &stateJSON, &capsJSON, &metaJSON, &extraJSON, &d.CreatedAt, &d.UpdatedAt); err != nil {
		return nil, err
	}
	d.Type = DeviceType(devType)
	if err := json.Unmarshal([]byte(stateJSON), &d.State); err != nil {
		d.State = map[string]any{}
	}
	if err := json.Unmarshal([]byte(capsJSON), &d.Capabilities); err != nil {
		d.Capabilities = []string{}
	}
	if metaJSON != "" {
		_ = json.Unmarshal([]byte(metaJSON), &d.Metadata)
	}
	if d.Metadata == nil {
		d.Metadata = map[string]any{}
	}
	if extraJSON != "" {
		_ = json.Unmarshal([]byte(extraJSON), &d.Extra)
	}
	if d.Extra == nil {
		d.Extra = map[string]any{}
	}
	return &d, nil
}
