package registry

import (
	"database/sql"
	"fmt"
	"time"
)

// migration represents a single schema migration with a unique ID.
type migration struct {
	ID   string
	Name string
	SQL  string
	// Up, when set, runs instead of SQL for migrations that require conditional
	// logic (e.g. idempotent column reconciliation). It must be safe to run once.
	Up func(*Store) error
}

// schemaMigrations defines all migrations in order. Each migration is applied
// exactly once, tracked by the schema_migrations table.
var schemaMigrations = []migration{
	{
		ID:   "001_initial",
		Name: "initial schema",
		SQL: `
			CREATE TABLE IF NOT EXISTS devices (
				id           TEXT PRIMARY KEY,
				name         TEXT NOT NULL,
				type         TEXT NOT NULL,
				room         TEXT NOT NULL DEFAULT '',
				plugin_id    TEXT NOT NULL DEFAULT '',
				state        TEXT NOT NULL DEFAULT '{}',
				capabilities TEXT NOT NULL DEFAULT '[]',
				metadata     TEXT NOT NULL DEFAULT '{}',
				extra        TEXT NOT NULL DEFAULT '{}',
				created_at   DATETIME NOT NULL,
				updated_at   DATETIME NOT NULL
			);
			CREATE INDEX IF NOT EXISTS idx_devices_plugin_id ON devices(plugin_id);
			CREATE INDEX IF NOT EXISTS idx_devices_room ON devices(room);

			CREATE TABLE IF NOT EXISTS automations (
				id         TEXT PRIMARY KEY,
				name       TEXT NOT NULL,
				enabled    INTEGER NOT NULL DEFAULT 1,
				data       TEXT NOT NULL,
				created_at DATETIME NOT NULL
			);

			CREATE TABLE IF NOT EXISTS revoked_tokens (
				jti        TEXT PRIMARY KEY,
				revoked_at DATETIME NOT NULL
			);

			CREATE TABLE IF NOT EXISTS plugins (
				id              TEXT PRIMARY KEY,
				package_name    TEXT NOT NULL,
				display_name    TEXT NOT NULL,
				version         TEXT NOT NULL DEFAULT '',
				source          TEXT NOT NULL DEFAULT 'git',
				status          TEXT NOT NULL DEFAULT 'stopped',
				enabled         INTEGER NOT NULL DEFAULT 1,
				config          TEXT NOT NULL DEFAULT '{}',
				error_message   TEXT NOT NULL DEFAULT '',
				restart_count   INTEGER NOT NULL DEFAULT 0,
				integrity_hash  TEXT NOT NULL DEFAULT '',
				repository      TEXT NOT NULL DEFAULT '',
				warning_code    TEXT NOT NULL DEFAULT '',
				warning_message TEXT NOT NULL DEFAULT '',
				permissions     TEXT NOT NULL DEFAULT '[]',
				created_at      DATETIME NOT NULL
			);

			CREATE TABLE IF NOT EXISTS automation_execution_logs (
				id           TEXT PRIMARY KEY,
				rule_id      TEXT NOT NULL,
				triggered_at DATETIME NOT NULL,
				outcome      TEXT NOT NULL,
				detail       TEXT
			);
			CREATE INDEX IF NOT EXISTS idx_ael_rule_id ON automation_execution_logs(rule_id);

			CREATE TABLE IF NOT EXISTS device_state_timeline (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				device_id  TEXT NOT NULL,
				state_key  TEXT NOT NULL,
				event_type TEXT NOT NULL,
				old_value  TEXT NOT NULL,
				new_value  TEXT NOT NULL,
				delta      REAL,
				image_key  TEXT NOT NULL DEFAULT '',
				changed_at DATETIME NOT NULL
			);
			CREATE INDEX IF NOT EXISTS idx_dst_device_time ON device_state_timeline(device_id, changed_at);
			-- The retention prunes filter on changed_at alone, which the composite
			-- index above cannot serve (its leading column is device_id).
			CREATE INDEX IF NOT EXISTS idx_dst_changed_at ON device_state_timeline(changed_at);

			CREATE TABLE IF NOT EXISTS device_state_samples (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				device_id  TEXT NOT NULL,
				power      REAL,
				current    REAL,
				voltage    REAL,
				energy     REAL,
				temperature REAL,
				humidity   REAL,
				sampled_at DATETIME NOT NULL
			);
			CREATE INDEX IF NOT EXISTS idx_dss_device_time ON device_state_samples(device_id, sampled_at);
			-- Same reason as idx_dst_changed_at: the prune filters on sampled_at alone.
			CREATE INDEX IF NOT EXISTS idx_dss_sampled_at ON device_state_samples(sampled_at);

			CREATE TABLE IF NOT EXISTS device_energy_tracker (
				device_id     TEXT PRIMARY KEY,
				last_energy   REAL NOT NULL,
				last_energy_at DATETIME NOT NULL
			);

			CREATE TABLE IF NOT EXISTS device_monthly_energy (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				device_id  TEXT NOT NULL,
				year       INTEGER NOT NULL,
				month      INTEGER NOT NULL,
				energy_kwh REAL NOT NULL DEFAULT 0,
				updated_at DATETIME NOT NULL,
				UNIQUE(device_id, year, month)
			);
			CREATE INDEX IF NOT EXISTS idx_dme_device ON device_monthly_energy(device_id, year, month);

			CREATE TABLE IF NOT EXISTS device_daily_energy (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				device_id  TEXT NOT NULL,
				day        TEXT NOT NULL,
				energy_kwh REAL NOT NULL DEFAULT 0,
				updated_at DATETIME NOT NULL,
				UNIQUE(device_id, day)
			);

			CREATE TABLE IF NOT EXISTS plugin_oauth (
				plugin_id                TEXT PRIMARY KEY,
				encrypted_access_token   TEXT NOT NULL DEFAULT '',
				encrypted_refresh_token  TEXT NOT NULL DEFAULT '',
				encrypted_client_secret  TEXT NOT NULL DEFAULT '',
				token_type               TEXT NOT NULL DEFAULT 'Bearer',
				expires_at               DATETIME,
				created_at               DATETIME NOT NULL,
				updated_at               DATETIME NOT NULL
			);

			CREATE TABLE IF NOT EXISTS hub_config (
				key   TEXT PRIMARY KEY,
				value TEXT NOT NULL
			);
		`,
	},
	{
		ID:   "003_legacy_schema_reconcile",
		Name: "reconcile columns folded into 001_initial",
		Up: func(s *Store) error {
			columns := []struct{ table, column, spec string }{
				{"plugins", "source", "TEXT NOT NULL DEFAULT 'git'"},
				{"plugins", "integrity_hash", "TEXT NOT NULL DEFAULT ''"},
				{"plugins", "repository", "TEXT NOT NULL DEFAULT ''"},
				{"plugins", "warning_code", "TEXT NOT NULL DEFAULT ''"},
				{"plugins", "warning_message", "TEXT NOT NULL DEFAULT ''"},
				{"plugins", "permissions", "TEXT NOT NULL DEFAULT '[]'"},
				{"plugins", "restart_count", "INTEGER NOT NULL DEFAULT 0"},
				{"plugins", "enabled", "INTEGER NOT NULL DEFAULT 1"},
				{"devices", "metadata", "TEXT NOT NULL DEFAULT '{}'"},
				{"devices", "extra", "TEXT NOT NULL DEFAULT '{}'"},
				{"device_state_samples", "temperature", "REAL"},
				{"device_state_samples", "humidity", "REAL"},
				{"plugin_oauth", "encrypted_client_secret", "TEXT NOT NULL DEFAULT ''"},
				{"device_state_timeline", "image_key", "TEXT NOT NULL DEFAULT ''"},
			}
			for _, c := range columns {
				if err := s.ensureColumn(c.table, c.column, c.spec); err != nil {
					return err
				}
			}
			return nil
		},
	},
	{
		ID:   "004_refresh_tokens",
		Name: "long-lived refresh tokens",
		SQL: `
			CREATE TABLE IF NOT EXISTS refresh_tokens (
				token_hash TEXT PRIMARY KEY,
				created_at DATETIME NOT NULL,
				expires_at DATETIME NOT NULL
			);
			CREATE INDEX IF NOT EXISTS idx_refresh_tokens_expires ON refresh_tokens(expires_at);
		`,
	},
	{
		ID:   "005_energy_reset_pending",
		Name: "track a pending energy reset on the energy tracker",
		Up: func(s *Store) error {
			return s.ensureColumn("device_energy_tracker", "pending_energy", "REAL")
		},
	},
	{
		ID:   "006_rooms",
		Name: "persisted rooms table",
		Up: func(s *Store) error {
			if _, err := s.db.Exec(`
				CREATE TABLE IF NOT EXISTS rooms (
					name       TEXT PRIMARY KEY,
					explicit   INTEGER NOT NULL DEFAULT 0,
					created_at DATETIME NOT NULL,
					updated_at DATETIME NOT NULL
				);
				CREATE INDEX IF NOT EXISTS idx_devices_room ON devices(room);
			`); err != nil {
				return err
			}
			// Promote every distinct non-empty device room to an implicit room row.
			_, err := s.db.Exec(`
				INSERT OR IGNORE INTO rooms (name, explicit, created_at, updated_at)
				SELECT DISTINCT room, 0, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP
				FROM devices WHERE room <> ''
			`)
			return err
		},
	},
	{
		ID:   "007_timeline_source_plugin",
		Name: "attribute timeline entries to the plugin that forced them",
		Up: func(s *Store) error {
			if err := s.ensureColumn("device_state_timeline", "source_plugin_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
				return err
			}
			_, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_dst_source_time ON device_state_timeline(source_plugin_id, changed_at)`)
			return err
		},
	},
	{
		ID:   "008_device_room_memory",
		Name: "remember a device's room by id so a re-created row gets it back",
		Up: func(s *Store) error {
			if _, err := s.db.Exec(`
				CREATE TABLE IF NOT EXISTS device_room_memory (
					device_id  TEXT PRIMARY KEY,
					plugin_id  TEXT NOT NULL DEFAULT '',
					room       TEXT NOT NULL,
					updated_at DATETIME NOT NULL
				)
			`); err != nil {
				return err
			}
			// Seed from the current assignments so the memory starts in sync.
			// The devices table may be absent on a partial legacy schema.
			if has, err := s.hasTable("devices"); err != nil {
				return err
			} else if has {
				if _, err := s.db.Exec(`
					INSERT OR IGNORE INTO device_room_memory (device_id, plugin_id, room, updated_at)
					SELECT id, plugin_id, room, CURRENT_TIMESTAMP FROM devices WHERE room <> ''
				`); err != nil {
					return err
				}
			}
			return nil
		},
	},
	{
		// Plugin logs used to live only in the app's live WebSocket buffer, so a
		// crash or a warning was gone the moment the app restarted. Persisting
		// them (bounded by retention) makes a post-mortem possible.
		ID:   "009_plugin_logs",
		Name: "persisted plugin log lines",
		SQL: `
			CREATE TABLE IF NOT EXISTS plugin_logs (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				plugin_id  TEXT NOT NULL,
				level      TEXT NOT NULL DEFAULT 'info',
				message    TEXT NOT NULL,
				created_at DATETIME NOT NULL
			);
			CREATE INDEX IF NOT EXISTS idx_pl_plugin_time ON plugin_logs(plugin_id, created_at);
			CREATE INDEX IF NOT EXISTS idx_pl_created_at ON plugin_logs(created_at);
		`,
	},
	{
		// Raw samples are pruned after 48h; hourly rollups keep long-term
		// min/avg/max history for power, temperature, humidity and friends.
		ID:   "010_device_sample_rollups",
		Name: "hourly device sample rollups",
		SQL: `
			CREATE TABLE IF NOT EXISTS device_sample_rollups (
				device_id    TEXT NOT NULL,
				metric       TEXT NOT NULL,
				bucket_at    DATETIME NOT NULL,
				avg_val      REAL NOT NULL,
				min_val      REAL NOT NULL,
				max_val      REAL NOT NULL,
				sample_count INTEGER NOT NULL,
				PRIMARY KEY (device_id, metric, bucket_at)
			);
			CREATE INDEX IF NOT EXISTS idx_dsr_bucket ON device_sample_rollups(bucket_at);
		`,
	},
	{
		// Electricity keeps its original energy_* tables. Water and gas need
		// the same counter/delta model with commodity and metric in the key so
		// m³ and kWh are never aggregated together. Units are derived from the
		// commodity/metric contract rather than duplicated on every row.
		ID:   "011_commodity_usage",
		Name: "commodity-aware utility usage counters and billing periods",
		SQL: `
			CREATE TABLE IF NOT EXISTS device_usage_tracker (
				device_id     TEXT NOT NULL,
				commodity     TEXT NOT NULL,
				metric        TEXT NOT NULL,
				last_value    REAL NOT NULL,
				pending_value REAL,
				last_value_at DATETIME NOT NULL,
				PRIMARY KEY (device_id, commodity, metric)
			);

			CREATE TABLE IF NOT EXISTS device_daily_usage (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				device_id  TEXT NOT NULL,
				commodity  TEXT NOT NULL,
				metric     TEXT NOT NULL,
				day        TEXT NOT NULL,
				usage      REAL NOT NULL DEFAULT 0,
				updated_at DATETIME NOT NULL,
				UNIQUE(device_id, commodity, metric, day)
			);

			CREATE TABLE IF NOT EXISTS device_monthly_usage (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				device_id  TEXT NOT NULL,
				commodity  TEXT NOT NULL,
				metric     TEXT NOT NULL,
				year       INTEGER NOT NULL,
				month      INTEGER NOT NULL,
				usage      REAL NOT NULL DEFAULT 0,
				updated_at DATETIME NOT NULL,
				UNIQUE(device_id, commodity, metric, year, month)
			);

			-- Billing-period records cover non-continuous services: yearly
			-- shared water allocations, manual meter reads and supplier bills.
			-- They are deliberately separate from daily/monthly counter deltas.
			CREATE TABLE IF NOT EXISTS device_usage_periods (
				id          INTEGER PRIMARY KEY AUTOINCREMENT,
				device_id   TEXT NOT NULL,
				commodity   TEXT NOT NULL,
				metric      TEXT NOT NULL,
				start_date  TEXT NOT NULL,
				end_date    TEXT NOT NULL,
				usage       REAL NOT NULL,
				cost        REAL,
				currency    TEXT NOT NULL DEFAULT '',
				source      TEXT NOT NULL DEFAULT 'manual',
				label       TEXT NOT NULL DEFAULT '',
				created_at  DATETIME NOT NULL,
				updated_at  DATETIME NOT NULL,
				UNIQUE(device_id, commodity, metric, start_date, end_date, source)
			);
		`,
	},
}

// hasColumn reports whether the table currently has the named column.
func (s *Store) hasColumn(table, column string) (bool, error) {
	rows, err := s.db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// hasTable reports whether the named table exists.
func (s *Store) hasTable(table string) (bool, error) {
	var name string
	err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&name)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ensureColumn adds table.column with the given spec if it is missing (idempotent).
func (s *Store) ensureColumn(table, column, spec string) error {
	ok, err := s.hasColumn(table, column)
	if err != nil {
		return fmt.Errorf("inspect %s.%s: %w", table, column, err)
	}
	if ok {
		return nil
	}
	if _, err := s.db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, spec)); err != nil {
		return fmt.Errorf("add %s.%s: %w", table, column, err)
	}
	return nil
}

// applyMigrations runs any pending migrations in order, tracking each in the
// schema_migrations table so it is only applied once.
func (s *Store) applyMigrations() error {
	// Create the schema_migrations table if it doesn't exist.
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS schema_migrations (
			id         TEXT PRIMARY KEY,
			name       TEXT NOT NULL,
			applied_at DATETIME NOT NULL
		)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	// Load already-applied migration IDs.
	applied := make(map[string]struct{})
	rows, err := s.db.Query(`SELECT id FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("load applied migrations: %w", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("scan migration id: %w", err)
		}
		applied[id] = struct{}{}
	}
	rows.Close()

	// Apply any pending migrations in order. SQL migrations and their tracking
	// row commit atomically, so a crash mid-migration cannot leave the schema
	// half-applied with the migration still marked pending (or applied without
	// being recorded). Up-function migrations reconcile columns idempotently
	// and manage their own statements.
	for _, m := range schemaMigrations {
		if _, ok := applied[m.ID]; ok {
			continue
		}
		if m.Up != nil {
			if err := m.Up(s); err != nil {
				return fmt.Errorf("apply migration %s (%s): %w", m.ID, m.Name, err)
			}
			if _, err := s.db.Exec(`INSERT INTO schema_migrations (id, name, applied_at) VALUES (?, ?, ?)`, m.ID, m.Name, time.Now()); err != nil {
				return fmt.Errorf("record migration %s: %w", m.ID, err)
			}
			continue
		}
		tx, err := s.db.Begin()
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", m.ID, err)
		}
		if _, err := tx.Exec(m.SQL); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %s (%s): %w", m.ID, m.Name, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations (id, name, applied_at) VALUES (?, ?, ?)`, m.ID, m.Name, time.Now()); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %s: %w", m.ID, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %s: %w", m.ID, err)
		}
	}

	return nil
}
