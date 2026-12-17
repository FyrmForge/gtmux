package client

import (
	"encoding/gob"
	"errors"
	"io"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/gtmux/internal/config"
	"github.com/FyrmForge/gtmux/internal/emu"
	"github.com/FyrmForge/gtmux/internal/proto"
)

// fakeHost is one machine's server: it answers a Watch with its current
// snapshot, pushes new ones on request, and echoes pings and previews.
type fakeHost struct {
	dials atomic.Int32
	mu    sync.Mutex
	err   error // dial fails with this
	snap  *proto.StateSnapshot
	conns []*fakeConn
}

type fakeConn struct {
	c   net.Conn
	enc *gob.Encoder
	mu  sync.Mutex
}

func (fc *fakeConn) send(m *proto.ServerMsg) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.enc.Encode(m)
}

func (h *fakeHost) dial() (io.ReadWriteCloser, error) {
	h.dials.Add(1)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return nil, h.err
	}
	cl, sv := net.Pipe()
	fc := &fakeConn{c: sv, enc: gob.NewEncoder(sv)}
	h.conns = append(h.conns, fc)
	go func() {
		defer sv.Close()
		dec := gob.NewDecoder(sv)
		for {
			var m proto.ClientMsg
			if dec.Decode(&m) != nil {
				return
			}
			switch {
			case m.Watch != nil:
				h.mu.Lock()
				s := h.snap
				h.mu.Unlock()
				if s != nil {
					fc.send(&proto.ServerMsg{Feed: s})
				}
			case m.Ping != nil:
				fc.send(&proto.ServerMsg{Pong: &proto.Pong{Sent: m.Ping.Sent}})
			case m.Preview != nil:
				fc.send(&proto.ServerMsg{Preview: &proto.Preview{Target: m.Preview.Target, Lines: []emu.Line{{{Char: 'x'}}}}})
			}
		}
	}()
	return cl, nil
}

func (h *fakeHost) push(s *proto.StateSnapshot) {
	h.mu.Lock()
	h.snap = s
	conns := append([]*fakeConn(nil), h.conns...)
	h.mu.Unlock()
	for _, fc := range conns {
		fc.send(&proto.ServerMsg{Feed: s})
	}
}

// drop closes every connection from the server side.
func (h *fakeHost) drop() {
	h.mu.Lock()
	conns := h.conns
	h.conns = nil
	h.mu.Unlock()
	for _, fc := range conns {
		fc.c.Close()
	}
}

func (h *fakeHost) fail(err error) {
	h.mu.Lock()
	h.err = err
	h.mu.Unlock()
}

type fakeNet map[string]*fakeHost

func (n fakeNet) dial(m machine) (io.ReadWriteCloser, error) { return n[keyOf(m)].dial() }

// agentSnap is one session "api" holding one agent pane with the given id and title.
func agentSnap(session string, paneID int, title string) *proto.StateSnapshot {
	return &proto.StateSnapshot{
		Options: map[string]string{"@k": "v"},
		Sessions: []proto.SnapSession{{
			Name: session,
			Windows: []proto.SnapWindow{{
				Index: 1,
				Panes: []proto.PaneInfo{{ID: paneID, Number: 2, Command: "claude", Title: title}},
			}},
		}},
	}
}

func fastFeeds(t *testing.T) {
	t.Helper()
	b, o, r, l, lm, lx := backoffMin, feedOfflineMax, feedRepaint, feedLocalPoll, feedLoginMin, feedLoginMax
	backoffMin, feedOfflineMax, feedRepaint, feedLocalPoll = 5*time.Millisecond, 20*time.Millisecond, 5*time.Millisecond, 5*time.Millisecond
	feedLoginMin, feedLoginMax = 5*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() {
		backoffMin, feedOfflineMax, feedRepaint, feedLocalPoll, feedLoginMin, feedLoginMax = b, o, r, l, lm, lx
	})
}

func hostByName(fs *feeds, hosts []machine, cur machine, name string) (config.HostView, bool) {
	for _, h := range fs.view(hosts, cur) {
		if h.Name == name {
			return h, true
		}
	}
	return config.HostView{}, false
}

func TestFeedDelayPerStatus(t *testing.T) {
	secs := func(n int) time.Duration { return time.Duration(n) * time.Second }
	for _, tc := range []struct {
		status string
		n      int
		want   time.Duration
	}{
		{statusOffline, 1, secs(1)},
		{statusOffline, 2, secs(2)},
		{statusOffline, 5, secs(16)},
		{statusOffline, 6, secs(30)},
		{statusOffline, 50, secs(30)},
		{statusLogin, 1, secs(300)},
		{statusLogin, 2, secs(600)},
		{statusLogin, 3, secs(600)},
		{statusLogin, 40, secs(600)},
		{statusNotInstalled, 1, secs(60)},
		{statusNotInstalled, 9, secs(60)},
		{statusVersion, 1, secs(60)},
	} {
		if got := feedDelay(tc.status, tc.n); got != tc.want {
			t.Errorf("feedDelay(%s, %d) = %v, want %v", tc.status, tc.n, got, tc.want)
		}
	}
}

func TestFeedStatusOf(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status string
	}{
		{&LoginNeededError{Host: "h"}, statusLogin},
		{&NotInstalledError{Host: "h"}, statusNotInstalled},
		{&VersionError{Host: "h", Remote: 2}, statusVersion},
		{&VersionError{Host: "h", RemoteOlder: true}, statusVersion},
		{&OfflineError{Host: "h", Msg: "no route"}, statusOffline},
		{errors.New("whatever"), statusOffline},
	} {
		if status, reason := feedStatusOf(tc.err); status != tc.status || reason == "" {
			t.Errorf("feedStatusOf(%v) = %q, %q", tc.err, status, reason)
		}
	}
}

func TestWatchList(t *testing.T) {
	a := machine{Name: "a", Host: "a"}
	b := machine{Name: "b", Host: "b"}
	self := machine{Name: "me", Host: "me", Self: true}
	names := func(ms []machine) (out []string) {
		for _, m := range ms {
			out = append(out, machineLabel(m)+"/"+keyOf(m))
		}
		return
	}
	if got := watchList(nil, a); got != nil {
		t.Fatalf("no hosts configured: %v, want no watches", names(got))
	}
	got := names(watchList([]machine{a, self, b}, machine{}))
	if want := []string{"local/", "a/a", "b/b"}; !equalStrings(got, want) {
		t.Fatalf("got %v, want %v (local first, self entry not twice)", got, want)
	}
	c := machine{Name: "c", Host: "c"}
	got = names(watchList([]machine{a}, c))
	if want := []string{"local/", "a/a", "c/c"}; !equalStrings(got, want) {
		t.Fatalf("unlisted attached machine: got %v, want %v", got, want)
	}
	got = names(watchList([]machine{a}, a))
	if want := []string{"local/", "a/a"}; !equalStrings(got, want) {
		t.Fatalf("listed attached machine: got %v, want %v", got, want)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestFeedsNoHostsNoWatches(t *testing.T) {
	before := runtime.NumGoroutine()
	fs := newFeeds(func(machine) (io.ReadWriteCloser, error) {
		t.Error("dialled with no hosts configured")
		return nil, errors.New("no")
	}, nil, nil)
	fs.reconcile(nil, machine{Name: "x", Host: "x"})
	if v := fs.view(nil, machine{}); len(v) != 0 {
		t.Fatalf("view = %+v, want empty", v)
	}
	if n := runtime.NumGoroutine(); n > before {
		t.Fatalf("goroutines %d -> %d with no hosts", before, n)
	}
	fs.close()
}

func TestFeedStateTransitions(t *testing.T) {
	fastFeeds(t)
	devbox := machine{Name: "devbox", Host: "devbox"}
	n := fakeNet{"": &fakeHost{}, "devbox": &fakeHost{}}
	n[""].fail(errors.New("connect: no such file"))
	fs := newFeeds(n.dial, nil, nil)
	defer fs.close()
	hosts := []machine{devbox}
	fs.reconcile(hosts, machine{})

	// Local without a daemon: connected, no sessions, and nothing started.
	waitFor(t, "local to show", func() bool {
		h, ok := hostByName(fs, hosts, machine{}, "local")
		return ok && h.Status == statusOnline && h.Reason == "no server running"
	})
	if h, _ := hostByName(fs, hosts, machine{}, "local"); !h.Local || !h.Attached || h.Hostname == "" || len(h.Sessions) != 0 {
		t.Fatalf("local = %+v", h)
	}

	n["devbox"].push(agentSnap("api", 7, "work"))
	h := func() config.HostView { h, _ := hostByName(fs, hosts, machine{}, "devbox"); return h }
	waitFor(t, "devbox online", func() bool { return h().Status == statusOnline && len(h().Sessions) == 1 })
	if got := h(); got.Sessions[0].Target != "devbox:api" || got.Options["@k"] != "v" || got.Attached || got.Local {
		t.Fatalf("devbox = %+v", got)
	}

	// The link drops: name stays, sessions go.
	n["devbox"].fail(&OfflineError{Host: "devbox", Msg: "no route to host"})
	n["devbox"].drop()
	waitFor(t, "devbox offline", func() bool { return h().Status == statusOffline && h().Reason == "no route to host" })
	if got := h(); got.Name != "devbox" || len(got.Sessions) != 0 || len(got.Options) != 0 {
		t.Fatalf("offline devbox = %+v, want its name and no sessions", got)
	}

	// The needs-a-human kinds show up as their own statuses.
	n["devbox"].fail(&LoginNeededError{Host: "devbox"})
	waitFor(t, "login needed", func() bool { return h().Status == statusLogin })

	// And it comes back by itself.
	n["devbox"].fail(nil)
	waitFor(t, "devbox back online", func() bool { return h().Status == statusOnline && len(h().Sessions) == 1 })
}

func TestFeedRetryPacing(t *testing.T) {
	fastFeeds(t)
	feedRare = 300 * time.Millisecond // before any feed starts
	t.Cleanup(func() { feedRare = time.Minute })
	n := fakeNet{
		"":   &fakeHost{},
		"o":  &fakeHost{},
		"ni": &fakeHost{},
		"v":  &fakeHost{},
	}
	n[""].fail(errors.New("down"))
	n["o"].fail(&OfflineError{Msg: "x"})
	n["ni"].fail(&NotInstalledError{Host: "ni"})
	n["v"].fail(&VersionError{Host: "v", Remote: 9})
	hosts := []machine{{Name: "o", Host: "o"}, {Name: "ni", Host: "ni"}, {Name: "v", Host: "v"}}
	fs := newFeeds(n.dial, nil, nil)
	fs.reconcile(hosts, machine{})
	time.Sleep(200 * time.Millisecond)
	fs.close()
	if got := n["o"].dials.Load(); got < 4 {
		t.Errorf("offline machine dialled %d times in 200ms, want it retried with backoff", got)
	}
	for _, k := range []string{"ni", "v"} {
		if got := n[k].dials.Load(); got != 1 {
			t.Errorf("%s dialled %d times, want 1 (rare retries)", k, got)
		}
	}
}

// Pane ids repeat across machines: the same id on two machines must not share
// agent state.
func TestFeedSamePaneIDKeepsSeparateAgentState(t *testing.T) {
	fastFeeds(t)
	defs := []config.AgentDef{{Match: "claude", Busy: []string{"*"}}}
	a := machine{Name: "a", Host: "a"}
	n := fakeNet{"": &fakeHost{}, "a": &fakeHost{}, "b": &fakeHost{}}
	n[""].fail(errors.New("down"))
	fs := newFeeds(n.dial, nil, nil)
	defer fs.close()
	fs.setAgents(defs)
	hosts := []machine{a}
	fs.reconcile(hosts, a)
	n["a"].push(agentSnap("api", 7, "* working"))
	state := func() string {
		h, _ := hostByName(fs, hosts, a, "a")
		if len(h.Sessions) == 0 || len(h.Sessions[0].Agents) == 0 {
			return ""
		}
		return h.Sessions[0].Agents[0].State
	}
	waitFor(t, "busy on a", func() bool { return state() == "busy" })

	// A second machine reports pane 7 as an idle agent, and an ordinary pane 7
	// on a third has no state at all.
	b := machine{Name: "b", Host: "b"}
	hosts = []machine{a, b}
	fs.reconcile(hosts, a)
	n["b"].push(agentSnap("api", 7, "resting"))
	waitFor(t, "b online", func() bool { h, _ := hostByName(fs, hosts, a, "b"); return len(h.Sessions) == 1 })
	hb, _ := hostByName(fs, hosts, a, "b")
	ha, _ := hostByName(fs, hosts, a, "a")
	if got := hb.Sessions[0].Agents[0]; got.State != "idle" || got.ID != 7 || got.Window != 1 || got.Number != 2 || got.Command != "claude" || got.Title != "resting" {
		t.Fatalf("b agent = %+v", got)
	}
	if got := ha.Sessions[0].Agents[0].State; got != "busy" {
		t.Fatalf("a's pane 7 became %q after b reported its own pane 7", got)
	}
}

func TestFeedReconcileStartsStopsRestarts(t *testing.T) {
	fastFeeds(t)
	a := machine{Name: "a", Host: "a"}
	b := machine{Name: "b", Host: "b"}
	self := machine{Name: "me", Host: "me", Self: true}
	n := fakeNet{"": &fakeHost{}, "a": &fakeHost{}, "b": &fakeHost{}}
	n[""].fail(errors.New("down"))
	fs := newFeeds(n.dial, nil, nil)
	defer fs.close()
	names := func() (out []string) {
		for _, h := range fs.view([]machine{a, b, self}, machine{}) {
			out = append(out, h.Name)
		}
		return
	}
	fs.reconcile([]machine{a, self}, machine{})
	waitFor(t, "a and local dialled", func() bool { return n["a"].dials.Load() > 0 && n[""].dials.Load() > 0 })
	if len(fs.byKey) != 2 {
		t.Fatalf("watches = %d, want local and a (the self entry is local, not a third)", len(fs.byKey))
	}
	fs.reconcile([]machine{a, b, self}, machine{})
	waitFor(t, "b dialled", func() bool { return n["b"].dials.Load() > 0 })
	if got := names(); !equalStrings(got, []string{"local", "a", "b"}) {
		t.Fatalf("view order = %v", got)
	}
	fs.reconcile([]machine{b}, machine{})
	if _, ok := fs.byKey["a"]; ok {
		t.Fatal("a still watched after it left the config")
	}
	// A changed entry restarts the watch with the new settings.
	old := fs.byKey["b"]
	b2 := b
	b2.Port = 2222
	fs.reconcile([]machine{b2}, machine{})
	if fs.byKey["b"] == old || fs.byKey["b"].m != b2 {
		t.Fatal("b was not restarted for its new port")
	}
	select {
	case <-old.done:
	default:
		t.Fatal("old b watch still running")
	}
	fs.reconcile(nil, machine{}) // hosts removed altogether
	if len(fs.byKey) != 0 {
		t.Fatalf("%d watches left with no hosts", len(fs.byKey))
	}
}

func TestFeedPreviewPaintsOnlyForItsOwnMachine(t *testing.T) {
	fastFeeds(t)
	a := machine{Name: "a", Host: "a"}
	b := machine{Name: "b", Host: "b"}
	n := fakeNet{"": &fakeHost{}, "a": &fakeHost{}, "b": &fakeHost{}}
	n[""].fail(errors.New("down"))
	var mu sync.Mutex
	var painted []string
	fs := newFeeds(n.dial, nil, func(full string, lines []emu.Line) {
		mu.Lock()
		painted = append(painted, full)
		mu.Unlock()
	})
	defer fs.close()
	hosts := []machine{a, b}
	fs.reconcile(hosts, machine{})
	if fs.preview(a, "api", "a:api") {
		t.Fatal("preview accepted before the machine was online")
	}
	n["a"].push(agentSnap("api", 1, ""))
	n["b"].push(agentSnap("api", 1, ""))
	waitFor(t, "both online", func() bool {
		ha, _ := hostByName(fs, hosts, machine{}, "a")
		hb, _ := hostByName(fs, hosts, machine{}, "b")
		return ha.Status == statusOnline && hb.Status == statusOnline
	})
	if !fs.preview(a, "api", "a:api") {
		t.Fatal("preview refused on an online machine")
	}
	waitFor(t, "a's preview", func() bool { mu.Lock(); defer mu.Unlock(); return len(painted) == 1 })
	// b's server answers "api" too, but nobody asked b: that must not paint.
	n["b"].mu.Lock()
	bconns := append([]*fakeConn(nil), n["b"].conns...)
	n["b"].mu.Unlock()
	for _, fc := range bconns {
		fc.send(&proto.ServerMsg{Preview: &proto.Preview{Target: "api", Lines: []emu.Line{{{Char: 'z'}}}}})
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(painted) != 1 || painted[0] != "a:api" {
		t.Fatalf("painted %v, want only a:api", painted)
	}
}

func TestFeedsCloseLeavesNoGoroutines(t *testing.T) {
	fastFeeds(t)
	before := runtime.NumGoroutine()
	a := machine{Name: "a", Host: "a"}
	n := fakeNet{"": &fakeHost{}, "a": &fakeHost{}}
	n[""].fail(errors.New("down"))
	fs := newFeeds(n.dial, func() {}, nil)
	fs.reconcile([]machine{a}, a)
	n["a"].push(agentSnap("api", 1, ""))
	waitFor(t, "a online", func() bool { h, _ := hostByName(fs, []machine{a}, a, "a"); return h.Status == statusOnline })
	fs.close()
	n["a"].drop()
	waitFor(t, "goroutines to end", func() bool { return runtime.NumGoroutine() <= before })
}

func TestPreviewTargetRouting(t *testing.T) {
	a := machine{Name: "a", Host: "a"}
	hosts := []machine{a}
	for _, tc := range []struct {
		target string
		cur    machine
		want   string
		cross  bool
		onA    bool
	}{
		{"api", machine{}, "api", false, false},
		{"api:%7", machine{}, "api:%7", false, false},
		{"", machine{}, "", false, false},
		{"a:api", machine{}, "api", true, true},
		{"a:api:%7", machine{}, "api:%7", true, true},
		{"local:api", a, "api", true, false},
		{"a:api", a, "api", false, true},
		{"local:api", machine{}, "api", false, false},
		{"odd:name", machine{}, "odd:name", false, false},
	} {
		m, local, cross := previewTarget(tc.target, hosts, tc.cur)
		if local != tc.want || cross != tc.cross {
			t.Errorf("previewTarget(%q, cur=%q) = %q cross=%v, want %q cross=%v", tc.target, machineLabel(tc.cur), local, cross, tc.want, tc.cross)
		}
		if cross && (m == a) != tc.onA {
			t.Errorf("previewTarget(%q): machine %q", tc.target, machineLabel(m))
		}
	}
}
