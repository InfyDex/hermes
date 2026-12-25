package database

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hermes-scheduler/hermes/internal/models"
)

func (db *DB) migrateMonitorSettings() error {
	_, err := db.conn.Exec(`
	CREATE TABLE IF NOT EXISTS monitor_settings (
		check_name TEXT PRIMARY KEY,
		settings TEXT NOT NULL
	);`)
	return err
}

// GetMonitorSettings returns the saved settings of a monitor check, or
// nil when none were saved.
func (db *DB) GetMonitorSettings(check string) (*models.MonitorSettings, error) {
	var data string
	err := db.conn.QueryRow(`SELECT settings FROM monitor_settings WHERE check_name = ?`, check).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s models.MonitorSettings
	if err := json.Unmarshal([]byte(data), &s); err != nil {
		return nil, fmt.Errorf("decode monitor settings %q: %w", check, err)
	}
	s.Check = check
	return &s, nil
}

// SaveMonitorSettings stores the settings of the check s.Check.
func (db *DB) SaveMonitorSettings(s models.MonitorSettings) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = db.conn.Exec(`INSERT OR REPLACE INTO monitor_settings (check_name, settings) VALUES (?, ?)`,
		s.Check, string(data))
	return err
}
