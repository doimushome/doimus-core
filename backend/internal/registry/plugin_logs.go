package registry

import "time"

// PluginLogRow is one persisted log line emitted by a plugin.
type PluginLogRow struct {
	ID        int64     `json:"id"`
	PluginID  string    `json:"plugin_id"`
	Level     string    `json:"level"`
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"created_at"`
}

// maxPluginLogMessage bounds one stored line: a runaway plugin can print a
// megabyte per line, and the log exists for diagnosis, not for payloads.
const maxPluginLogMessage = 4000

// AddPluginLog persists one log line. The caller (the plugin manager's log
// funnel) already throttles repeats, so this is the single write path.
func (s *Store) AddPluginLog(pluginID, level, message string) error {
	if len(message) > maxPluginLogMessage {
		message = message[:maxPluginLogMessage] + "…"
	}
	_, err := s.db.Exec(
		`INSERT INTO plugin_logs (plugin_id, level, message, created_at) VALUES (?, ?, ?, ?)`,
		pluginID, level, message, time.Now().UTC(),
	)
	return err
}

// GetPluginLogs returns the newest lines for one plugin, oldest first so the
// caller can append them straight to a log view.
func (s *Store) GetPluginLogs(pluginID string, limit int) ([]PluginLogRow, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.db.Query(`
		SELECT id, plugin_id, level, message, created_at
		FROM (
			SELECT id, plugin_id, level, message, created_at
			FROM plugin_logs
			WHERE plugin_id = ?
			ORDER BY id DESC
			LIMIT ?
		) ORDER BY id ASC
	`, pluginID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PluginLogRow, 0, limit)
	for rows.Next() {
		var row PluginLogRow
		if err := rows.Scan(&row.ID, &row.PluginID, &row.Level, &row.Message, &row.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// DeletePluginLogs drops every stored line for a plugin, called when the
// plugin itself is removed.
func (s *Store) DeletePluginLogs(pluginID string) error {
	_, err := s.db.Exec(`DELETE FROM plugin_logs WHERE plugin_id = ?`, pluginID)
	return err
}

// PrunePluginLogs drops lines older than the retention window.
func (s *Store) PrunePluginLogs() error {
	_, err := s.db.Exec(`DELETE FROM plugin_logs WHERE created_at < datetime('now', '-7 days')`)
	return err
}
