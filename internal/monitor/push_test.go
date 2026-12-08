package monitor

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/ELT-Global/blip/internal/store"
)

// A push monitor that was already overdue when blip started is marked missed
// at once, with one miss for the whole gap rather than one per interval
// blip was away.
func TestPushOverdueAfterRestart(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "blip.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m, err := db.CreateMonitor(ctx, store.Monitor{Name: "job", Kind: store.KindPush, Interval: 2}, []byte("hash"))
	if err != nil {
		t.Fatal(err)
	}
	lastPush := time.Now().Add(-time.Hour).Unix()
	if err := db.Record(ctx, []store.Check{{MonitorID: m.ID, T: lastPush, Code: 200}}); err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	r := New(db)
	done := make(chan struct{})
	go func() { r.Run(runCtx); close(done) }()
	time.Sleep(1500 * time.Millisecond) // less than an interval: only the overdue miss
	cancel()
	<-done

	cs, err := db.Checks(ctx, m.ID, lastPush+1, time.Now().Unix()+1, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].Code != store.CodeMissed {
		t.Fatalf("checks after restart = %+v, want a single missed check", cs)
	}
}
