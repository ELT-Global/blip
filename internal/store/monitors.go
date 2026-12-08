package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/ELT-Global/blip/internal/health"
)

// Monitor kinds: an HTTP endpoint blip checks, or a push monitor that its
// service calls instead.
const (
	KindHTTP = "http"
	KindPush = "push"
)

// Monitor is an HTTP endpoint checked every Interval seconds, or, of kind
// push, a service expected to call its push URL every Interval seconds.
// Health says how response or push bodies are read. An incident opens once
// FailAfter checks in a row have failed.
type Monitor struct {
	ID        int64         `json:"id"`
	Name      string        `json:"name"`
	Method    string        `json:"method"`
	URL       string        `json:"url"`
	Interval  int           `json:"interval"`
	Public    bool          `json:"public"`
	Health    health.Config `json:"health"`
	FailAfter int           `json:"fail_after"`
	Kind      string        `json:"kind"`
}

// Push reports whether the monitor is told about its service rather than
// checking it.
func (m Monitor) Push() bool { return m.Kind == KindPush }

// MaxFailAfter bounds Monitor.FailAfter.
const MaxFailAfter = 10

const monitorCols = "id, name, method, url, interval, public, health, fail_after, kind"

func scanMonitor(s interface{ Scan(...any) error }) (Monitor, error) {
	var m Monitor
	var cfg string
	err := s.Scan(&m.ID, &m.Name, &m.Method, &m.URL, &m.Interval, &m.Public, &cfg, &m.FailAfter, &m.Kind)
	if cfg != "" {
		json.Unmarshal([]byte(cfg), &m.Health)
	}
	if m.Health.Mode == "" {
		m.Health.Mode = "auto"
	}
	return m, err
}

// Source identifies what a monitor's health reports are read from: its
// method, URL and health settings. When any of them changes, earlier reports
// describe something else, so they are no longer shown and tracking starts
// over (a new version path would otherwise look like a deploy).
func (m Monitor) Source() string {
	if m.Push() {
		return "push " + configJSON(m.Health)
	}
	return m.Method + " " + m.URL + " " + configJSON(m.Health)
}

func configJSON(c health.Config) string {
	b, _ := json.Marshal(c)
	return string(b)
}

// CreateMonitor stores m and returns it with its new ID. pushHash is the
// hash of a push monitor's token, and nil for HTTP monitors.
func (db *DB) CreateMonitor(ctx context.Context, m Monitor, pushHash []byte) (Monitor, error) {
	if m.Kind == "" {
		m.Kind = KindHTTP
	}
	row := db.sql.QueryRowContext(ctx, `
		INSERT INTO monitors(name, method, url, interval, public, health, fail_after, kind, push_hash, created)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING `+monitorCols,
		m.Name, m.Method, m.URL, m.Interval, m.Public, configJSON(m.Health), failAfter(m.FailAfter), m.Kind, pushHash, time.Now().Unix())
	return scanMonitor(row)
}

// SetPushHash replaces a push monitor's token hash, retiring the old token.
func (db *DB) SetPushHash(ctx context.Context, id int64, hash []byte) error {
	return affected(db.sql.ExecContext(ctx, "UPDATE monitors SET push_hash=? WHERE id=? AND kind=?", hash, id, KindPush))
}

// MonitorByPushHash returns the push monitor whose token hashes to hash, or ErrNotFound.
func (db *DB) MonitorByPushHash(ctx context.Context, hash []byte) (Monitor, error) {
	m, err := scanMonitor(db.sql.QueryRowContext(ctx, "SELECT "+monitorCols+" FROM monitors WHERE push_hash=? AND kind=?", hash, KindPush))
	return m, one(err)
}

// UpdateMonitor replaces the settings of the monitor with m.ID.
func (db *DB) UpdateMonitor(ctx context.Context, m Monitor) error {
	return affected(db.sql.ExecContext(ctx,
		"UPDATE monitors SET name=?, method=?, url=?, interval=?, public=?, health=?, fail_after=? WHERE id=?",
		m.Name, m.Method, m.URL, m.Interval, m.Public, configJSON(m.Health), failAfter(m.FailAfter), m.ID))
}

// failAfter treats an unset FailAfter as the default of 1.
func failAfter(n int) int { return max(1, n) }

// DeleteMonitor removes a monitor and, via cascades, all of its history.
func (db *DB) DeleteMonitor(ctx context.Context, id int64) error {
	return affected(db.sql.ExecContext(ctx, "DELETE FROM monitors WHERE id=?", id))
}

// Monitor returns one monitor, or ErrNotFound.
func (db *DB) Monitor(ctx context.Context, id int64) (Monitor, error) {
	m, err := scanMonitor(db.sql.QueryRowContext(ctx, "SELECT "+monitorCols+" FROM monitors WHERE id=?", id))
	return m, one(err)
}

// Monitors returns all monitors, ordered by name.
func (db *DB) Monitors(ctx context.Context) ([]Monitor, error) {
	rows, err := db.sql.QueryContext(ctx, "SELECT "+monitorCols+" FROM monitors ORDER BY name, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ms []Monitor
	for rows.Next() {
		m, err := scanMonitor(rows)
		if err != nil {
			return nil, err
		}
		ms = append(ms, m)
	}
	return ms, rows.Err()
}
