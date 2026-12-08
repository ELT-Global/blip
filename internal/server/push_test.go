package server_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type pushed struct {
	monitorView
	Kind      string
	PushToken string `json:"push_token"`
}

type check struct {
	T, Ms, Code int64
	Health      string
}

// push sends a push the way a cron job or another service would: no
// session, no API key, just the URL.
func (e *env) push(method, token, query, ctype, body string) (int, check) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.url+"/api/push/"+token+query, strings.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	var c check
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode == 200 {
		if err := json.Unmarshal(b, &c); err != nil {
			e.t.Fatalf("push reply %s: %v", b, err)
		}
	}
	return res.StatusCode, c
}

func TestPushMonitorValidation(t *testing.T) {
	e := setup(t)
	root := e.root("root@example.com")
	for _, body := range []map[string]any{
		{"name": "x", "kind": "carrier-pigeon", "interval": 60},
		{"name": "x", "kind": "push", "url": e.target, "interval": 60},
		{"name": "x", "kind": "push", "interval": 0},
	} {
		if got := root.do("POST", "/api/monitors", body, nil); got != 400 {
			t.Errorf("POST /api/monitors %v = %d, want 400", body, got)
		}
	}
	// A monitor keeps its kind: a push monitor has no URL to check, and an
	// HTTP monitor has no push URL to hand out.
	var m pushed
	root.mustDo("POST", "/api/monitors", map[string]any{"name": "x", "kind": "push", "interval": 60}, 201, &m)
	path := fmt.Sprintf("/api/monitors/%d", m.ID)
	root.mustDo("PUT", path, map[string]any{"name": "x", "url": e.target, "interval": 60}, 400, nil)
	var h pushed
	root.mustDo("POST", "/api/monitors", map[string]any{"name": "y", "url": e.target, "interval": 3600}, 201, &h)
	if h.Kind != "http" || h.PushToken != "" {
		t.Errorf("HTTP monitor = %+v, want kind http and no push token", h)
	}
	root.mustDo("POST", fmt.Sprintf("/api/monitors/%d/push-token", h.ID), nil, 400, nil)
}

func TestPushMonitor(t *testing.T) {
	e := setup(t)
	root := e.root("root@example.com")
	var m pushed
	root.mustDo("POST", "/api/monitors", map[string]any{"name": "Nightly backup", "kind": "push", "interval": 2, "public": true}, 201, &m)
	if m.Kind != "push" || !strings.HasPrefix(m.PushToken, "push_") || m.URL != "" || m.Method != "" {
		t.Fatalf("created = %+v, want a push monitor with a token and no target", m)
	}
	path := fmt.Sprintf("/api/monitors/%d", m.ID)
	anon := e.anon()
	checks := func() (cs []check) {
		anon.mustDo("GET", path+"/checks", nil, 200, &cs)
		return cs
	}
	incidents := func() (is []incident) {
		anon.mustDo("GET", path+"/incidents", nil, 200, &is)
		return is
	}

	// Until the first push, nothing is late: the job may not have run yet.
	time.Sleep(4 * time.Second)
	if cs := checks(); len(cs) != 0 {
		t.Fatalf("checks before the first push = %+v, want none", cs)
	}

	// A bare GET is a successful run; ms reports how long it took.
	code, c := e.push("GET", m.PushToken, "?ms=42", "", "")
	if code != 200 || c.Code != 200 || c.Ms != 42 {
		t.Fatalf("GET push = %d %+v, want 200 with code 200 and 42 ms", code, c)
	}
	time.Sleep(1100 * time.Millisecond) // checks are kept one per second
	// A health body is read as from a probe: fail is down, and opens an incident.
	code, c = e.push("POST", m.PushToken, "", "application/json", `{"status":"fail","checks":{"disk":{"status":"fail"}}}`)
	if code != 200 || c.Code != -5 || c.Health != "fail" {
		t.Fatalf("failing push = %d %+v, want code -5", code, c)
	}
	eventually(t, "an incident from the failing push", func() bool {
		is := incidents()
		return len(is) == 1 && is[0].Code == -5 && strings.Contains(is[0].Cause, "disk")
	})

	// Checks are kept per second, so a second push in the same second is
	// refused rather than acknowledged and silently dropped.
	time.Sleep(1100 * time.Millisecond)
	before := time.Now().Unix()
	code, _ = e.push("GET", m.PushToken, "?ms=7", "", "")
	code2, _ := e.push("POST", m.PushToken, "", "text/plain", "fail")
	if time.Now().Unix() == before && (code != 200 || code2 != 429) {
		t.Fatalf("two pushes in one second = %d then %d, want 200 then 429", code, code2)
	}

	time.Sleep(1100 * time.Millisecond)
	e.push("POST", m.PushToken, "", "text/plain", "ok")
	eventually(t, "the push to resolve it", func() bool { is := incidents(); return len(is) == 1 && is[0].Ended != nil })

	// No push for the interval plus grace: down, and down again each interval.
	eventually(t, "missed pushes", func() bool {
		n := 0
		for _, c := range checks() {
			if c.Code == -6 {
				n++
			}
		}
		return n >= 2
	})
	is := incidents()
	if len(is) != 2 || is[0].Ended != nil || is[0].Code != -6 || is[0].Cause != "No push received" {
		t.Fatalf("incidents = %+v, want an ongoing missed-push incident first", is)
	}
	// The push may land in the second a miss was recorded: then retry, as
	// Retry-After says.
	if code, _ := e.push("GET", m.PushToken, "", "", ""); code == 429 {
		time.Sleep(time.Second)
		e.push("GET", m.PushToken, "", "", "")
	}
	eventually(t, "a push to end the missed-push incident", func() bool { return incidents()[0].Ended != nil })

	// Tokens: unknown and malformed ones look the same; rotating retires the old one.
	if code, _ := e.push("GET", "push_"+strings.Repeat("0", 32), "", "", ""); code != 404 {
		t.Errorf("unknown token = %d, want 404", code)
	}
	if code, _ := e.push("GET", "nonsense", "", "", ""); code != 404 {
		t.Errorf("malformed token = %d, want 404", code)
	}
	var rot struct {
		PushToken string `json:"push_token"`
	}
	anon.mustDo("POST", path+"/push-token", nil, 401, nil)
	root.mustDo("POST", path+"/push-token", nil, 200, &rot)
	if rot.PushToken == "" || rot.PushToken == m.PushToken {
		t.Fatalf("rotated token = %q, want a new one", rot.PushToken)
	}
	if code, _ := e.push("GET", m.PushToken, "", "", ""); code != 404 {
		t.Errorf("old token after rotation = %d, want 404", code)
	}
	time.Sleep(1100 * time.Millisecond)
	if code, c := e.push("GET", rot.PushToken, "", "", ""); code != 200 || c.Code != 200 {
		t.Errorf("new token = %d %+v, want 200", code, c)
	}

	// The public view says what kind of monitor it is, and never the token.
	var v map[string]any
	anon.mustDo("GET", path, nil, 200, &v)
	if v["kind"] != "push" || v["push_token"] != nil {
		t.Errorf("public view = %v, want kind push and no token", v)
	}
}
