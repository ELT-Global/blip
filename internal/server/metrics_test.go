package server_test

import (
	"fmt"
	"testing"
)

type series struct {
	Name   string
	Unit   string
	Points []struct {
		T int64
		V float64
	}
	Hours []struct {
		T, N           int64
		Mean, Min, Max float64
	}
}

// Numbers in health bodies become metrics with history. They describe a
// service's internals, so the public gets none, even for a public monitor.
func TestMetricsEndpoints(t *testing.T) {
	e := setup(t)
	root := e.root("root@example.com")
	e.respond(200, `{"status":"warn","checks":{"reads:queued":[{"status":"warn","observedValue":6}],`+
		`"memory:utilization":[{"status":"pass","observedValue":41.5,"observedUnit":"percent"}]}}`)
	var m monitorView
	root.mustDo("POST", "/api/monitors", map[string]any{"name": "OMR", "url": e.target, "interval": 1, "public": true}, 201, &m)
	path := fmt.Sprintf("/api/monitors/%d/metrics", m.ID)

	var ss []series
	eventually(t, "two values of each metric", func() bool {
		root.mustDo("GET", path, nil, 200, &ss)
		return len(ss) == 2 && len(ss[0].Points) >= 2 && len(ss[1].Points) >= 2
	})
	if ss[0].Name != "memory:utilization" || ss[0].Unit != "percent" || ss[0].Points[0].V != 41.5 ||
		ss[1].Name != "reads:queued" || ss[1].Points[0].V != 6 {
		t.Fatalf("metrics = %+v", ss)
	}

	root.mustDo("GET", path+"?name=reads:queued", nil, 200, &ss)
	if len(ss) != 1 || ss[0].Name != "reads:queued" {
		t.Errorf("filtered metrics = %+v, want reads:queued alone", ss)
	}
	root.mustDo("GET", path+"/hours", nil, 200, &ss)
	if len(ss) != 2 || len(ss[1].Hours) == 0 || ss[1].Hours[0].Max != 6 || ss[1].Hours[0].Min != 6 {
		t.Errorf("hourly metrics = %+v, want hours for both metrics", ss)
	}

	anon := e.anon()
	for _, p := range []string{path, path + "/hours"} {
		anon.mustDo("GET", p, nil, 200, &ss)
		if len(ss) != 0 {
			t.Errorf("anonymous %s = %+v, want nothing", p, ss)
		}
	}
	var mv struct{ Report map[string]any }
	anon.mustDo("GET", fmt.Sprintf("/api/monitors/%d", m.ID), nil, 200, &mv)
	if _, ok := mv.Report["metrics"]; ok {
		t.Errorf("anonymous report = %v, want no metrics", mv.Report)
	}
}
