package server

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ELT-Global/blip/internal/health"
	"github.com/ELT-Global/blip/internal/monitor"
	"github.com/ELT-Global/blip/internal/store"
)

// monitorView is a monitor as the UI and API see it. Target details are hidden
// from anonymous visitors so a public status page doesn't leak internal URLs.
type monitorView struct {
	ID        int64          `json:"id"`
	Name      string         `json:"name"`
	Method    string         `json:"method,omitempty"`
	URL       string         `json:"url,omitempty"`
	Interval  int            `json:"interval"`
	Public    bool           `json:"public"`
	FailAfter int            `json:"fail_after"`
	Kind      string         `json:"kind"`
	Health    *health.Config `json:"health,omitempty"`
	Last      *store.Check   `json:"last"`
	Report    *store.Report  `json:"report"`
	Days      []store.Bucket `json:"days"`
}

func (s *Server) view(r *http.Request, m store.Monitor, trusted bool, days int) (monitorView, error) {
	v := monitorView{ID: m.ID, Name: m.Name, Interval: m.Interval, Public: m.Public, FailAfter: m.FailAfter, Kind: m.Kind}
	if trusted {
		v.Method, v.URL, v.Health = m.Method, m.URL, &m.Health
	}
	if c, ok := s.runner.Latest(m.ID); ok {
		v.Last = &c
	}
	rep, source, _, err := s.db.LastReport(r.Context(), m.ID)
	if err == nil && source != m.Source() {
		// Read with other settings, or before health reading was turned off.
		err = store.ErrNotFound
	}
	switch {
	case err == nil && trusted:
		v.Report = &rep
	case err == nil:
		// Versions, instances and component names describe internals, so
		// public pages get the status alone.
		v.Report = &store.Report{T: rep.T, Status: rep.Status}
	case !errors.Is(err, store.ErrNotFound):
		return v, err
	}
	// Start at local midnight so the oldest day is whole.
	tz := tzOffset(r)
	today := (time.Now().Unix() + int64(tz)) / 86400
	from := (today-int64(days)+1)*86400 - int64(tz)
	v.Days, err = s.db.Days(r.Context(), m.ID, from, tz)
	return v, err
}

// tzOffset is the client's UTC offset in seconds, used to align day buckets
// with local midnight.
func tzOffset(r *http.Request) int {
	tz := queryInt(r, "tz", 0)
	return int(max(-14*3600, min(14*3600, tz)))
}

func (s *Server) listMonitors(w http.ResponseWriter, r *http.Request) {
	who, ok := s.viewer(w, r)
	if !ok {
		return
	}
	ms, err := s.db.Monitors(r.Context())
	if err != nil {
		failErr(w, err)
		return
	}
	days := int(max(1, min(90, queryInt(r, "days", 30))))
	out := []monitorView{}
	for _, m := range ms {
		if !who.sees(m) {
			continue
		}
		v, err := s.view(r, m, who.trusted(), days)
		if err != nil {
			failErr(w, err)
			return
		}
		out = append(out, v)
	}
	reply(r, w, http.StatusOK, out)
}

// visible loads a monitor if the requester may see it. Hidden monitors are
// reported as missing, so their IDs can't be probed.
func (s *Server) visible(w http.ResponseWriter, r *http.Request) (store.Monitor, viewer, bool) {
	who, ok := s.viewer(w, r)
	if !ok {
		return store.Monitor{}, who, false
	}
	id, ok := pathID(w, r)
	if !ok {
		return store.Monitor{}, who, false
	}
	m, err := s.db.Monitor(r.Context(), id)
	if err == nil && !who.sees(m) {
		err = store.ErrNotFound
	}
	if err != nil {
		failErr(w, err)
		return m, who, false
	}
	return m, who, true
}

func (s *Server) getMonitor(w http.ResponseWriter, r *http.Request) {
	m, who, ok := s.visible(w, r)
	if !ok {
		return
	}
	days := int(max(1, min(400, queryInt(r, "days", 90))))
	v, err := s.view(r, m, who.trusted(), days)
	if err != nil {
		failErr(w, err)
		return
	}
	reply(r, w, http.StatusOK, v)
}

// timeRange reads from/to (unix seconds), defaulting to the last day and
// capping the span at maxSpan.
func timeRange(r *http.Request, maxSpan time.Duration) (int64, int64) {
	now := time.Now().Unix()
	to := queryInt(r, "to", now+1)
	from := queryInt(r, "from", to-86400)
	return max(from, to-int64(maxSpan.Seconds())), to
}

func (s *Server) monitorHours(w http.ResponseWriter, r *http.Request) {
	m, _, ok := s.visible(w, r)
	if !ok {
		return
	}
	from, to := timeRange(r, 31*24*time.Hour)
	hs, err := s.db.Hours(r.Context(), m.ID, from, to)
	if err != nil {
		failErr(w, err)
		return
	}
	reply(r, w, http.StatusOK, hs)
}

const maxChecks = 20_000

func (s *Server) monitorChecks(w http.ResponseWriter, r *http.Request) {
	m, _, ok := s.visible(w, r)
	if !ok {
		return
	}
	from, to := timeRange(r, 7*24*time.Hour)
	cs, err := s.db.Checks(r.Context(), m.ID, from, to, maxChecks)
	if err != nil {
		failErr(w, err)
		return
	}
	reply(r, w, http.StatusOK, cs)
}

func (s *Server) monitorEvents(w http.ResponseWriter, r *http.Request) {
	m, who, ok := s.visible(w, r)
	if !ok {
		return
	}
	now := time.Now().Unix()
	to := queryInt(r, "to", now+1)
	from := queryInt(r, "from", to-90*86400)
	es, err := s.db.Events(r.Context(), m.ID, from, to, int(max(1, min(500, queryInt(r, "limit", 100)))))
	if err != nil {
		failErr(w, err)
		return
	}
	if !who.trusted() { // versions and instance names stay with trusted callers
		for i := range es {
			es[i].Instance, es[i].From, es[i].To = "", "", ""
		}
	}
	reply(r, w, http.StatusOK, es)
}

// maxPoints caps each metric's raw values in one response, as maxChecks
// caps checks.
const maxPoints = 20_000

// monitorMetrics returns raw metric values. Metrics describe a service's
// internals, so, like report components, they go to trusted callers only.
func (s *Server) monitorMetrics(w http.ResponseWriter, r *http.Request) {
	m, who, ok := s.visible(w, r)
	if !ok {
		return
	}
	if !who.trusted() {
		reply(r, w, http.StatusOK, []store.Series{})
		return
	}
	from, to := timeRange(r, 7*24*time.Hour)
	ss, err := s.db.Metrics(r.Context(), m.ID, from, to, maxPoints, r.URL.Query().Get("name"))
	if err != nil {
		failErr(w, err)
		return
	}
	reply(r, w, http.StatusOK, ss)
}

func (s *Server) monitorMetricHours(w http.ResponseWriter, r *http.Request) {
	m, who, ok := s.visible(w, r)
	if !ok {
		return
	}
	if !who.trusted() {
		reply(r, w, http.StatusOK, []store.Series{})
		return
	}
	from, to := timeRange(r, 31*24*time.Hour)
	ss, err := s.db.MetricHours(r.Context(), m.ID, from, to, r.URL.Query().Get("name"))
	if err != nil {
		failErr(w, err)
		return
	}
	reply(r, w, http.StatusOK, ss)
}

func (s *Server) monitorIncidents(w http.ResponseWriter, r *http.Request) {
	m, who, ok := s.visible(w, r)
	if !ok {
		return
	}
	is, err := s.db.Incidents(r.Context(), m.ID, int(max(1, min(200, queryInt(r, "limit", 50)))))
	if err != nil {
		failErr(w, err)
		return
	}
	if who.user == nil { // authors are email addresses; keep them to signed-in users
		for i := range is {
			for j := range is[i].Notes {
				is[i].Notes[j].Author = ""
			}
		}
	}
	reply(r, w, http.StatusOK, is)
}

var methods = map[string]bool{"GET": true, "HEAD": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "OPTIONS": true}

func (s *Server) readMonitor(w http.ResponseWriter, r *http.Request) (store.Monitor, bool) {
	var m store.Monitor
	if !decode(w, r, &m) {
		return m, false
	}
	m.Name = strings.TrimSpace(m.Name)
	if m.Kind == "" {
		m.Kind = store.KindHTTP
	}
	push := m.Kind == store.KindPush
	m.Method = strings.ToUpper(m.Method)
	if m.Method == "" && !push {
		m.Method = "GET"
	}
	if m.FailAfter == 0 {
		m.FailAfter = 1 // left out: the first failure opens an incident, as before
	}
	u, err := url.Parse(m.URL)
	var msg string
	switch {
	case m.Name == "" || utf8.RuneCountInString(m.Name) > 100:
		msg = "name must be 1-100 characters"
	case m.Kind != store.KindHTTP && !push:
		msg = `kind must be "http" or "push"`
	case push && (m.Method != "" || m.URL != ""):
		msg = "push monitors have no method or url: their service calls blip"
	case !push && !methods[m.Method]:
		msg = "unsupported method"
	case !push && (err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(m.URL) > 2048):
		msg = "url must be an absolute http(s) URL"
	case m.Interval < s.minInterval || m.Interval > 86400:
		msg = "interval must be between " + strconv.Itoa(s.minInterval) + " and 86400 seconds"
	case m.FailAfter < 1 || m.FailAfter > store.MaxFailAfter:
		msg = "fail_after must be between 1 and " + strconv.Itoa(store.MaxFailAfter)
	default:
		if msg = m.Health.Validate(); msg == "" {
			return m, true
		}
	}
	fail(w, http.StatusBadRequest, msg)
	return m, false
}

// pushToken is a push monitor's token, returned only when it is issued.
type pushToken struct {
	PushToken string `json:"push_token,omitempty"`
}

func (s *Server) createMonitor(w http.ResponseWriter, r *http.Request) {
	in, ok := s.readMonitor(w, r)
	if !ok {
		return
	}
	var tok pushToken
	var hash []byte
	if in.Push() {
		tok.PushToken, hash = newPushToken()
	}
	m, err := s.db.CreateMonitor(r.Context(), in, hash)
	if err != nil {
		failErr(w, err)
		return
	}
	s.runner.Set(m.ID)
	reply(r, w, http.StatusCreated, struct {
		store.Monitor
		pushToken
	}{m, tok})
}

// rotatePushToken issues a push monitor a new token; the old one stops
// working at once.
func (s *Server) rotatePushToken(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	m, err := s.db.Monitor(r.Context(), id)
	if err != nil {
		failErr(w, err)
		return
	}
	if !m.Push() {
		fail(w, http.StatusBadRequest, "only push monitors have a push URL")
		return
	}
	tok, hash := newPushToken()
	if err := s.db.SetPushHash(r.Context(), id, hash); err != nil {
		failErr(w, err)
		return
	}
	reply(r, w, http.StatusOK, pushToken{tok})
}

// maxPushBody is the most of a push body read as a health report, matching
// what probes read of a response.
const maxPushBody = 64 << 10

// push records a call to a push monitor's URL. Anyone holding the token may
// push; an unknown token gets the same 404 as a malformed one.
func (s *Server) push(w http.ResponseWriter, r *http.Request) {
	tok := strings.ToLower(r.PathValue("token"))
	if len(tok) != pushLen || !strings.HasPrefix(tok, pushPrefix) {
		fail(w, http.StatusNotFound, "not found")
		return
	}
	m, err := s.db.MonitorByPushHash(r.Context(), hashToken(tok))
	if err != nil {
		failErr(w, err)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPushBody+1))
	if err != nil {
		fail(w, http.StatusBadRequest, "could not read the body")
		return
	}
	ms := int(max(0, min(600_000, queryInt(r, "ms", 0))))
	c, err := s.runner.Push(r.Context(), m, r.Header.Get("Content-Type"), body, ms)
	if errors.Is(err, monitor.ErrTooSoon) {
		w.Header().Set("Retry-After", "1")
		fail(w, http.StatusTooManyRequests, "this monitor was already pushed this second; checks are kept one per second")
		return
	}
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "shutting down")
		return
	}
	reply(r, w, http.StatusOK, c)
}

func (s *Server) updateMonitor(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	m, ok := s.readMonitor(w, r)
	if !ok {
		return
	}
	m.ID = id
	old, err := s.db.Monitor(r.Context(), id)
	if err != nil {
		failErr(w, err)
		return
	}
	if old.Kind != m.Kind {
		fail(w, http.StatusBadRequest, "a monitor's kind can't change; create a new monitor instead")
		return
	}
	if err := s.db.UpdateMonitor(r.Context(), m); err != nil {
		failErr(w, err)
		return
	}
	s.runner.Set(m.ID)
	reply(r, w, http.StatusOK, m)
}

func (s *Server) deleteMonitor(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	// Delete first: the runner refuses to (re)start monitors missing from the
	// database, so a concurrent edit can't resurrect this one's probe.
	if err := s.db.DeleteMonitor(r.Context(), id); err != nil {
		failErr(w, err)
		return
	}
	s.runner.Remove(id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) addNote(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct{ Body string }
	if !decode(w, r, &in) {
		return
	}
	body := strings.TrimSpace(in.Body)
	if body == "" || utf8.RuneCountInString(body) > 4000 {
		fail(w, http.StatusBadRequest, "note must be 1-4000 characters")
		return
	}
	n, err := s.db.AddNote(r.Context(), id, current(r).Email, body)
	if err != nil {
		failErr(w, err)
		return
	}
	reply(r, w, http.StatusCreated, n)
}

func (s *Server) dbStats(w http.ResponseWriter, r *http.Request) {
	st, err := s.db.Stats(r.Context())
	if err != nil {
		failErr(w, err)
		return
	}
	reply(r, w, http.StatusOK, st)
}

func (s *Server) setRetention(w http.ResponseWriter, r *http.Request) {
	var in store.Retention
	if !decode(w, r, &in) {
		return
	}
	if in.RawDays < 0 || in.HourDays < 0 || in.RawDays > 36500 || in.HourDays > 36500 {
		fail(w, http.StatusBadRequest, "days must be between 0 (keep forever) and 36500")
		return
	}
	if err := s.db.SetRetention(r.Context(), in); err != nil {
		failErr(w, err)
		return
	}
	reply(r, w, http.StatusOK, in)
}

func (s *Server) trim(w http.ResponseWriter, r *http.Request) {
	res, err := s.db.Trim(r.Context(), time.Now())
	if err != nil {
		failErr(w, err)
		return
	}
	reply(r, w, http.StatusOK, res)
}

func (s *Server) vacuum(w http.ResponseWriter, r *http.Request) {
	if err := s.db.Vacuum(r.Context()); err != nil {
		failErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
