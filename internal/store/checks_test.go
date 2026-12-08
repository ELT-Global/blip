package store

import (
	"context"
	"path/filepath"
	"testing"
)

func open(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "blip.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// at builds checks for one monitor from (time, code) pairs.
func at(id int64, pairs ...int) []Check {
	var cs []Check
	for i := 0; i < len(pairs); i += 2 {
		cs = append(cs, Check{MonitorID: id, T: int64(pairs[i]), Ms: 10, Code: pairs[i+1], Err: "boom"})
	}
	return cs
}

// An incident opens only once FailAfter checks in a row have failed, and
// starts at the first of them. A shorter dip still counts against uptime.
func TestFailAfter(t *testing.T) {
	ctx := context.Background()
	db := open(t)
	m, err := db.CreateMonitor(ctx, Monitor{Name: "x", Method: "GET", URL: "http://x", Interval: 60, FailAfter: 3}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.FailAfter != 3 {
		t.Fatalf("FailAfter = %d, want 3", m.FailAfter)
	}
	record := func(cs []Check) {
		t.Helper()
		if err := db.Record(ctx, cs); err != nil {
			t.Fatal(err)
		}
	}
	incidents := func() []Incident {
		t.Helper()
		is, err := db.Incidents(ctx, m.ID, 10)
		if err != nil {
			t.Fatal(err)
		}
		return is
	}

	// Two failures, then recovery: no incident, but both count as down.
	record(at(m.ID, 100, 200, 160, 503, 220, 503, 280, 200))
	if is := incidents(); len(is) != 0 {
		t.Fatalf("incidents after a 2-check dip = %+v, want none", is)
	}
	hs, err := db.Hours(ctx, m.ID, 0, 3600)
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 1 || hs[0].N != 4 || hs[0].Up != 2 {
		t.Fatalf("hours = %+v, want 4 checks with 2 up", hs)
	}

	// The third failure in a row opens one incident, dated to the first.
	record(at(m.ID, 340, 500, 400, 500))
	if is := incidents(); len(is) != 0 {
		t.Fatalf("incidents after 2 of 3 failures = %+v, want none", is)
	}
	batch := at(m.ID, 460, 502, 520, 502)
	record(batch)
	record(batch) // replaying a batch changes nothing
	is := incidents()
	if len(is) != 1 || is[0].Start != 340 || is[0].Ended != nil || is[0].Code != 502 {
		t.Fatalf("incidents = %+v, want one ongoing incident from 340", is)
	}

	record(at(m.ID, 580, 200))
	if is := incidents(); len(is) != 1 || is[0].Ended == nil || *is[0].Ended != 580 {
		t.Fatalf("incidents = %+v, want the incident resolved at 580", is)
	}
}

// With the default of 1, the first failed check opens an incident, as before.
func TestFailAfterDefault(t *testing.T) {
	ctx := context.Background()
	db := open(t)
	m, err := db.CreateMonitor(ctx, Monitor{Name: "x", Method: "GET", URL: "http://x", Interval: 60}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.FailAfter != 1 {
		t.Fatalf("FailAfter = %d, want the default 1", m.FailAfter)
	}
	if err := db.Record(ctx, at(m.ID, 100, 200, 160, 503)); err != nil {
		t.Fatal(err)
	}
	is, err := db.Incidents(ctx, m.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(is) != 1 || is[0].Start != 160 {
		t.Fatalf("incidents = %+v, want one from 160", is)
	}
}
