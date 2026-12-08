package store

import (
	"context"
	"database/sql"

	"github.com/ELT-Global/blip/internal/health"
)

// Point is one reported value of a metric.
type Point struct {
	T int64   `json:"t"`
	V float64 `json:"v"`
}

// MetricHour aggregates a metric's values over an hour.
type MetricHour struct {
	T    int64   `json:"t"`
	N    int     `json:"n"`
	Mean float64 `json:"mean"`
	Min  float64 `json:"min"`
	Max  float64 `json:"max"`
}

// Series is one metric of a monitor over a time range: raw Points, or
// hourly Hours, oldest first.
type Series struct {
	Name   string       `json:"name"`
	Unit   string       `json:"unit"`
	Points []Point      `json:"points,omitempty"`
	Hours  []MetricHour `json:"hours,omitempty"`
}

// metricWriter stores the metrics of checks inside Record's transaction.
type metricWriter struct{ name, raw, hour *sql.Stmt }

func prepareMetrics(tx *sql.Tx) (metricWriter, error) {
	var w metricWriter
	var err error
	if w.name, err = tx.Prepare(`
		INSERT INTO metric_names(monitor_id, name, unit) VALUES(?, ?, ?)
		ON CONFLICT(monitor_id, name) DO UPDATE SET unit=excluded.unit RETURNING id`); err != nil {
		return w, err
	}
	if w.raw, err = tx.Prepare("INSERT OR IGNORE INTO metrics(metric_id, t, v) VALUES(?, ?, ?)"); err != nil {
		return w, err
	}
	w.hour, err = tx.Prepare(`
		INSERT INTO metric_hours(metric_id, h, n, total, lo, hi) VALUES(?, ?, 1, ?, ?, ?)
		ON CONFLICT(metric_id, h) DO UPDATE SET n=n+1, total=total+excluded.total,
			lo=min(lo, excluded.lo), hi=max(hi, excluded.hi)`)
	return w, err
}

// record stores one check's metrics and adds them to the hourly rollups.
// A value already stored for that second is left alone, so replays add nothing.
func (w metricWriter) record(monitorID, t int64, ms []health.Metric) error {
	for _, m := range ms {
		var id int64
		if err := w.name.QueryRow(monitorID, m.Name, m.Unit).Scan(&id); err != nil {
			return err
		}
		res, err := w.raw.Exec(id, t, m.Value)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		if _, err := w.hour.Exec(id, t/3600, m.Value, m.Value, m.Value); err != nil {
			return err
		}
	}
	return nil
}

// metricNames returns a monitor's metrics, by name, optionally only the one
// called only.
func (db *DB) metricNames(ctx context.Context, monitorID int64, only string) ([]Series, []int64, error) {
	rows, err := db.sql.QueryContext(ctx, `
		SELECT id, name, unit FROM metric_names WHERE monitor_id=?1 AND (?2 = '' OR name = ?2) ORDER BY name`, monitorID, only)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ss []Series
	var ids []int64
	for rows.Next() {
		var s Series
		var id int64
		if err := rows.Scan(&id, &s.Name, &s.Unit); err != nil {
			return nil, nil, err
		}
		ss, ids = append(ss, s), append(ids, id)
	}
	return ss, ids, rows.Err()
}

// Metrics returns a monitor's metrics with raw values from <= t < to, each
// capped at limit points, oldest first. Metrics with no values in the range
// are left out. only, when set, picks one metric by name.
func (db *DB) Metrics(ctx context.Context, monitorID, from, to int64, limit int, only string) ([]Series, error) {
	ss, ids, err := db.metricNames(ctx, monitorID, only)
	if err != nil {
		return nil, err
	}
	out := []Series{}
	for i, id := range ids {
		rows, err := db.sql.QueryContext(ctx, "SELECT t, v FROM metrics WHERE metric_id=? AND t>=? AND t<? ORDER BY t LIMIT ?", id, from, to, limit)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var p Point
			if err := rows.Scan(&p.T, &p.V); err != nil {
				rows.Close()
				return nil, err
			}
			ss[i].Points = append(ss[i].Points, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(ss[i].Points) > 0 {
			out = append(out, ss[i])
		}
	}
	return out, nil
}

// MetricHours returns a monitor's metrics as hourly rollups whose hour
// starts in from <= start < to. Metrics with no hours in the range are left
// out. only, when set, picks one metric by name.
func (db *DB) MetricHours(ctx context.Context, monitorID, from, to int64, only string) ([]Series, error) {
	ss, ids, err := db.metricNames(ctx, monitorID, only)
	if err != nil {
		return nil, err
	}
	out := []Series{}
	for i, id := range ids {
		rows, err := db.sql.QueryContext(ctx, `
			SELECT h*3600, n, total/n, lo, hi FROM metric_hours WHERE metric_id=? AND h>=? AND h<? ORDER BY h`,
			id, from/3600, (to+3599)/3600)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var b MetricHour
			if err := rows.Scan(&b.T, &b.N, &b.Mean, &b.Min, &b.Max); err != nil {
				rows.Close()
				return nil, err
			}
			ss[i].Hours = append(ss[i].Hours, b)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(ss[i].Hours) > 0 {
			out = append(out, ss[i])
		}
	}
	return out, nil
}

// trimMetrics applies the retention cutoffs to metrics, then forgets names
// left with no values. rawCut and hourCut are Unix seconds; 0 keeps all.
func trimMetrics(tx *sql.Tx, rawCut, hourCut int64) (int64, error) {
	rows, err := tx.Query("SELECT id FROM metric_names")
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var removed int64
	del := func(q string, cut int64) error {
		if cut <= 0 {
			return nil
		}
		for _, id := range ids {
			res, err := tx.Exec(q, id, cut)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			removed += n
		}
		return nil
	}
	if err := del("DELETE FROM metrics WHERE metric_id=? AND t<?", rawCut); err != nil {
		return 0, err
	}
	if err := del("DELETE FROM metric_hours WHERE metric_id=? AND h<?", hourCut/3600); err != nil {
		return 0, err
	}
	_, err = tx.Exec(`DELETE FROM metric_names WHERE
		NOT EXISTS (SELECT 1 FROM metrics WHERE metric_id=metric_names.id) AND
		NOT EXISTS (SELECT 1 FROM metric_hours WHERE metric_id=metric_names.id)`)
	return removed, err
}
