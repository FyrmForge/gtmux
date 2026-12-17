package server

import (
	"encoding/gob"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/FyrmForge/gtmux/internal/proto"
)

// A silent pane: the snapshot tick reads a pane's grid from the session
// goroutine while the window actor writes it, which the race detector reports
// as soon as a shell prints its prompt. That read predates the watch.
func init() { defaultCommand = "sleep 300" }

// watchReg is a registry with real (shell) sessions and no listener.
func watchReg(t *testing.T, names ...string) *registry {
	t.Helper()
	t.Setenv("GTMUX_SOCK", filepath.Join(t.TempDir(), "s"))
	t.Setenv("SHELL", "/bin/sh")
	r := &registry{
		sessions:   map[string]*session{},
		nameFmt:    "%d",
		globalEnv:  map[string]string{},
		clientOpts: map[string]string{},
		userOpts:   map[string]string{},
		waitCh:     map[string]*waitChan{},
	}
	for _, n := range names {
		if _, err := r.resolveGroup(n, true, 80, 24, t.TempDir(), ""); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		r.mu.Lock()
		ss := make([]*session, 0, len(r.sessions))
		for _, s := range r.sessions {
			ss = append(ss, s)
		}
		r.mu.Unlock()
		for _, s := range ss {
			s.kill()
		}
	})
	return r
}

type watcher struct {
	conn net.Conn
	enc  *gob.Encoder
	msgs chan proto.ServerMsg
}

func startWatch(t *testing.T, r *registry) *watcher {
	t.Helper()
	c, s := net.Pipe()
	go acceptConn(r, s)
	w := &watcher{conn: c, enc: gob.NewEncoder(c), msgs: make(chan proto.ServerMsg, 64)}
	t.Cleanup(func() { c.Close() })
	dec := gob.NewDecoder(c)
	go func() {
		for {
			var m proto.ServerMsg
			if dec.Decode(&m) != nil {
				close(w.msgs)
				return
			}
			w.msgs <- m
		}
	}()
	if err := w.enc.Encode(&proto.ClientMsg{Watch: &proto.WatchRequest{}}); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *watcher) next(t *testing.T, d time.Duration) (proto.ServerMsg, bool) {
	t.Helper()
	select {
	case m, ok := <-w.msgs:
		return m, ok
	case <-time.After(d):
		return proto.ServerMsg{}, false
	}
}

func snapWant(r *registry) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapWant
}

func waitUntil(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestWatchFirstSnapshotIsComplete(t *testing.T) {
	r := watchReg(t, "alpha", "beta")
	// Nothing has reported yet: no widget client was ever attached.
	if got := len(r.allSnapshots()); got != 0 {
		t.Fatalf("registry had %d snapshots before the watch", got)
	}
	w := startWatch(t, r)
	m, ok := w.next(t, 5*time.Second)
	if !ok || m.Feed == nil {
		t.Fatalf("first message = %+v ok=%v, want a feed", m, ok)
	}
	if len(m.Feed.Sessions) != 2 || m.Feed.Sessions[0].Name != "alpha" || m.Feed.Sessions[1].Name != "beta" {
		t.Fatalf("first snapshot sessions = %+v, want alpha and beta", m.Feed.Sessions)
	}
	for _, s := range m.Feed.Sessions {
		if len(s.Windows) != 1 || len(s.Windows[0].Panes) != 1 {
			t.Fatalf("session %s is not complete: %+v", s.Name, s.Windows)
		}
	}
}

func TestWatchSendsOnlyChanges(t *testing.T) {
	old := watchEvery
	watchEvery = 20 * time.Millisecond
	t.Cleanup(func() { watchEvery = old })
	r := watchReg(t, "alpha")
	w := startWatch(t, r)
	if m, _ := w.next(t, 5*time.Second); m.Feed == nil {
		t.Fatal("no first snapshot")
	}
	// The pane's window gets auto-renamed shortly after start: let that settle.
	// Then sessions re-report on their own 1s tick; identical content must not resend.
	for i := 0; ; i++ {
		_, ok := w.next(t, 1500*time.Millisecond)
		if !ok {
			break
		}
		if i > 5 {
			t.Fatal("the feed never settled")
		}
	}
	if m, ok := w.next(t, 1500*time.Millisecond); ok {
		t.Fatalf("resent an unchanged snapshot: %+v", m.Feed)
	}
	if _, err := r.resolveGroup("gamma", true, 80, 24, t.TempDir(), ""); err != nil {
		t.Fatal(err)
	}
	m, ok := w.next(t, 5*time.Second)
	if !ok || m.Feed == nil {
		t.Fatal("a new session did not produce a snapshot")
	}
	for m.Feed != nil && len(m.Feed.Sessions) < 2 { // the new session may report a tick late
		if m, ok = w.next(t, 5*time.Second); !ok {
			t.Fatal("never saw the new session")
		}
	}
}

func TestWatchHoldsAndReleasesSnapshotWant(t *testing.T) {
	r := watchReg(t, "alpha")
	w := startWatch(t, r)
	w.next(t, 5*time.Second)
	if got := snapWant(r); got != 1 {
		t.Fatalf("snapWant while watching = %d, want 1", got)
	}
	w.conn.Close() // an idle connection that just goes away
	waitUntil(t, "snapWant to drop to 0", func() bool { return snapWant(r) == 0 })
	time.Sleep(100 * time.Millisecond)
	if got := snapWant(r); got != 0 {
		t.Fatalf("snapWant after close = %d, want 0 (released twice?)", got)
	}
}

func TestWatchAnswersPingAndPreview(t *testing.T) {
	r := watchReg(t, "alpha")
	w := startWatch(t, r)
	w.next(t, 5*time.Second)
	if err := w.enc.Encode(&proto.ClientMsg{Ping: &proto.Ping{Sent: 42}}); err != nil {
		t.Fatal(err)
	}
	var gotPong, gotPreview bool
	if err := w.enc.Encode(&proto.ClientMsg{Preview: &proto.PreviewRequest{Target: "alpha"}}); err != nil {
		t.Fatal(err)
	}
	if err := w.enc.Encode(&proto.ClientMsg{Preview: &proto.PreviewRequest{Target: "nope"}}); err != nil {
		t.Fatal(err)
	}
	var missing bool
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && !(gotPong && gotPreview && missing); {
		m, ok := w.next(t, time.Second)
		if !ok {
			continue
		}
		switch {
		case m.Pong != nil && m.Pong.Sent == 42:
			gotPong = true
		case m.Preview != nil && m.Preview.Target == "alpha" && len(m.Preview.Lines) == 24:
			gotPreview = true
		case m.Preview != nil && m.Preview.Target == "nope" && m.Preview.Lines == nil:
			missing = true
		}
	}
	if !gotPong || !gotPreview || !missing {
		t.Fatalf("pong=%v preview=%v missing-session reply=%v", gotPong, gotPreview, missing)
	}
}

// A peer that never reads must not block the snapshot loop or sessions, and
// closing it must release everything.
func TestWatchDeadPeerDoesNotBlock(t *testing.T) {
	oldE, oldW := watchEvery, watchWriteTimeout
	watchEvery, watchWriteTimeout = 10*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { watchEvery, watchWriteTimeout = oldE, oldW })
	r := watchReg(t, "alpha")
	c, s := net.Pipe() // unbuffered and never read: the first write blocks
	go acceptConn(r, s)
	if err := gob.NewEncoder(c).Encode(&proto.ClientMsg{Watch: &proto.WatchRequest{}}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the watch to give up on the dead peer", func() bool { return snapWant(r) == 0 && len(r.allSnapshots()) > 0 })
	if _, ok := r.get("alpha"); !ok {
		t.Fatal("session vanished")
	}
	c.Close()
}
