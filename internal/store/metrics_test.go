package store

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/ELT-Global/blip/internal/health"
)

func withMetrics(c Check, ms ...health.Metric) Check {
	c.Report = &Report{T: c.T, Status: health.Pass, Metrics: ms}
	c.State = []byte("{}")
	return c
}

// Metrics from health bodies are kept raw and rolled up by the hour; a
// replayed batch adds nothing, retention trims both, and a deleted monitor
// takes its metrics with it.
func TestMetrics(t *testing.T) {
	ctx := context.Background()
	db := open(t)
	m, err := db.CreateMonitor(ctx, Monitor{Name: "x", Method: "GET", URL: "http://x", Interval: 60}, nil)
	if err != nil {
		t.Fatal(err)
	}
	queue := func(v float64) health.Metric { return health.Metric{Name: "reads:queued", Value: v} }
	mem := func(v float64) health.Metric { return health.Metric{Name: "memory", Value: v, Unit: "percent"} }
	batch := []Check{
		withMetrics(Check{MonitorID: m.ID, T: 3600, Code: 200}, queue(2), mem(40)),
		withMetrics(Check{MonitorID: m.ID, T: 3660, Code: 200}, queue(6)),
		withMetrics(Check{MonitorID: m.ID, T: 3720, Code: 503}, queue(-1), mem(50)), // a down check still reports
		withMetrics(Check{MonitorID: m.ID, T: 7200, Code: 200}, queue(0)),
	}
	for range 2 { // replaying a batch adds nothing
		if err := db.Record(ctx, batch); err != nil {
			t.Fatal(err)
		}
	}

	raw, err := db.Metrics(ctx, m.ID, 0, 7200, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []Series{
		{Name: "memory", Unit: "percent", Points: []Point{{3600, 40}, {3720, 50}}},
		{Name: "reads:queued", Points: []Point{{3600, 2}, {3660, 6}, {3720, -1}}},
	}
	if !reflect.DeepEqual(raw, want) {
		t.Fatalf("raw = %+v\nwant  %+v", raw, want)
	}
	if one, _ := db.Metrics(ctx, m.ID, 0, 9000, 2, "reads:queued"); len(one) != 1 || len(one[0].Points) != 2 {
		t.Fatalf("one metric, limited = %+v, want reads:queued with 2 points", one)
	}

	hours, err := db.MetricHours(ctx, m.ID, 0, 10800, "reads:queued")
	if err != nil {
		t.Fatal(err)
	}
	wantHours := []Series{{Name: "reads:queued", Hours: []MetricHour{
		{T: 3600, N: 3, Mean: 7.0 / 3, Min: -1, Max: 6},
		{T: 7200, N: 1, Mean: 0, Min: 0, Max: 0},
	}}}
	if !reflect.DeepEqual(hours, wantHours) {
		t.Fatalf("hours = %+v\nwant    %+v", hours, wantHours)
	}

	// Raw values go with the raw checks; rollups stay until their own cutoff.
	if err := db.SetRetention(ctx, Retention{RawDays: 1, HourDays: 400}); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(7200+2*86400, 0)
	res, err := db.Trim(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Metrics != 6 {
		t.Errorf("trimmed %d metric rows, want the 6 raw values", res.Metrics)
	}
	if raw, _ := db.Metrics(ctx, m.ID, 0, 9000, 100, ""); len(raw) != 0 {
		t.Errorf("raw after trim = %+v, want none", raw)
	}
	if hours, _ := db.MetricHours(ctx, m.ID, 0, 10800, ""); len(hours) != 2 {
		t.Errorf("hours after trim = %+v, want both metrics' rollups", hours)
	}
	if err := db.SetRetention(ctx, Retention{RawDays: 1, HourDays: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Trim(ctx, now); err != nil {
		t.Fatal(err)
	}
	st, err := db.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, ts := range st.Tables {
		if (ts.Name == "metric_hours" || ts.Name == "metric_names") && ts.Rows != 0 {
			t.Errorf("%s has %d rows after everything was trimmed, want 0", ts.Name, ts.Rows)
		}
	}

	if err := db.Record(ctx, []Check{withMetrics(Check{MonitorID: m.ID, T: now.Unix(), Code: 200}, queue(1))}); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteMonitor(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	st, _ = db.Stats(ctx)
	for _, ts := range st.Tables {
		if (ts.Name == "metrics" || ts.Name == "metric_hours" || ts.Name == "metric_names") && ts.Rows != 0 {
			t.Errorf("%s has %d rows after the monitor was deleted, want 0", ts.Name, ts.Rows)
		}
	}
}
