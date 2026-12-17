package client

import (
	"encoding/gob"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/gtmux/internal/bgcache"
	"github.com/FyrmForge/gtmux/internal/config"
	"github.com/FyrmForge/gtmux/internal/proto"
)

var gpu = machine{Name: "gpu", Host: "gpu"}

func TestRouteSwitch(t *testing.T) {
	hosts := []machine{devbox, gpu, {Name: "me", Host: "me", Self: true}}
	adhoc := machine{Name: "foo", Host: "foo"}
	tests := []struct {
		name      string
		action    []string
		cur       machine
		wantCross bool
		wantRoute route
		wantAct   []string
	}{
		{"bare name stays", []string{"switch-client", "-t", "api"}, machine{}, false, route{}, []string{"switch-client", "-t", "api"}},
		{"local to remote", []string{"switch-client", "-t", "devbox:api"}, machine{}, true, route{to: devbox, session: "api"}, nil},
		{"remote pane", []string{"switch-client", "-t", "devbox:api:%7"}, machine{}, true, route{to: devbox, session: "api", pane: "%7"}, nil},
		{"remote back to local", []string{"switch-client", "-t", "local:api"}, devbox, true, route{session: "api"}, nil},
		{"remote to remote", []string{"switch-client", "-t", "gpu:x"}, devbox, true, route{to: gpu, session: "x"}, nil},
		{"same remote strips prefix", []string{"switch-client", "-t", "devbox:api:%7"}, devbox, false, route{}, []string{"switch-client", "-t", "api:%7"}},
		{"local prefix on local strips", []string{"switch-client", "-t", "local:api"}, machine{}, false, route{}, []string{"switch-client", "-t", "api"}},
		{"self host is local", []string{"switch-client", "-t", "me:api"}, machine{}, false, route{}, []string{"switch-client", "-t", "api"}},
		{"ad hoc attached host is current", []string{"switch-client", "-t", "foo:api"}, adhoc, false, route{}, []string{"switch-client", "-t", "api"}},
		{"switch-session window", []string{"switch-session", "devbox:api", "2"}, machine{}, true, route{to: devbox, session: "api", window: "2"}, nil},
		{"switch-session same", []string{"switch-session", "api", "2"}, machine{}, false, route{}, []string{"switch-session", "api", "2"}},
		{"next is the server's", []string{"switch-client", "-n"}, devbox, false, route{}, []string{"switch-client", "-n"}},
		{"last is not routed here", []string{"switch-client", "-l"}, devbox, false, route{}, []string{"switch-client", "-l"}},
		{"colon name that is no machine", []string{"switch-client", "-t", "a:b"}, devbox, false, route{}, []string{"switch-client", "-t", "a:b"}},
		{"other command", []string{"select-pane", "-t", "devbox:x"}, machine{}, false, route{}, []string{"select-pane", "-t", "devbox:x"}},
	}
	for _, tc := range tests {
		r, cross, act := routeSwitch(tc.action, hosts, tc.cur)
		if cross != tc.wantCross {
			t.Errorf("%s: cross=%v", tc.name, cross)
			continue
		}
		if cross {
			if r != tc.wantRoute {
				t.Errorf("%s: route %+v, want %+v", tc.name, r, tc.wantRoute)
			}
		} else if !reflect.DeepEqual(act, tc.wantAct) {
			t.Errorf("%s: act %v, want %v", tc.name, act, tc.wantAct)
		}
	}
	if !isLast([]string{"switch-client", "-l"}) || isLast([]string{"switch-client", "-l", "-t", "x"}) || isLast([]string{"switch-session", "-l"}) {
		t.Error("isLast")
	}
}

func TestRouteNewSession(t *testing.T) {
	cfg := config.ClientConfig{Hosts: []machine{devbox, gpu}, NewSessionHost: "local"}
	tests := []struct {
		name      string
		action    []string
		setting   string
		cur       machine
		wantTo    machine
		wantName  string
		wantCross bool
		wantAct   []string
	}{
		{"local setting, attached local", []string{"new-session", "-s", "x"}, "local", machine{}, machine{}, "x", false, []string{"new-session", "-s", "x"}},
		{"remote setting", []string{"new-session", "-s", "x"}, "devbox", machine{}, devbox, "x", true, nil},
		{"current stays", []string{"new-session", "-s", "x"}, "current", devbox, devbox, "x", false, []string{"new-session", "-s", "x"}},
		{"local setting while on remote", []string{"new-session"}, "local", devbox, machine{}, "", true, nil},
		{"explicit machine wins", []string{"new-session", "-s", "gpu:x"}, "local", machine{}, gpu, "x", true, nil},
		{"explicit local wins over remote setting", []string{"new-session", "-s", "local:x"}, "devbox", devbox, machine{}, "x", true, nil},
		{"explicit current machine strips", []string{"new-session", "-s", "devbox:x"}, "local", devbox, devbox, "x", false, []string{"new-session", "-s", "x"}},
		{"group stays", []string{"new-session", "-t", "g"}, "devbox", machine{}, machine{}, "", false, []string{"new-session", "-t", "g"}},
		{"unnamed colon", []string{"new-session", "-s", "a:b"}, "local", machine{}, machine{}, "a:b", false, []string{"new-session", "-s", "a:b"}},
	}
	for _, tc := range tests {
		c := cfg
		c.NewSessionHost = tc.setting
		to, name, _, cross, act := routeNewSession(tc.action, c, tc.cur)
		if cross != tc.wantCross || name != tc.wantName || (cross && !sameMachine(to, tc.wantTo)) {
			t.Errorf("%s: to=%v name=%q cross=%v", tc.name, to, name, cross)
		}
		if !cross && !reflect.DeepEqual(act, tc.wantAct) {
			t.Errorf("%s: act %v, want %v", tc.name, act, tc.wantAct)
		}
	}
}

func TestNewHost(t *testing.T) {
	hosts := []machine{devbox, {Name: "me", Self: true}}
	for _, tc := range []struct {
		setting string
		cur     machine
		want    machine
	}{
		{"", devbox, machine{}},
		{"local", devbox, machine{}},
		{"current", devbox, devbox},
		{"current", machine{}, machine{}},
		{"devbox", machine{}, devbox},
		{"nope", devbox, machine{}},
		{"me", devbox, machine{}},
	} {
		if got := newHost(hosts, tc.setting, tc.cur); got != tc.want {
			t.Errorf("newHost(%q, cur=%v) = %v, want %v", tc.setting, tc.cur, got, tc.want)
		}
	}
}

func TestQualify(t *testing.T) {
	if qualify(machine{}, "a") != "local:a" || qualify(devbox, "a") != "devbox:a" {
		t.Error("qualify")
	}
	// A qualified name must resolve to the machine it came from.
	hosts := []machine{devbox}
	for _, m := range []machine{{}, devbox} {
		got, err := parseTarget(qualify(m, "a:b"), hosts, func(string) bool { return false }, false)
		if err != nil || !sameMachine(got.Machine, m) || got.Session != "a:b" {
			t.Errorf("round trip of %v: %+v, %v", m, got, err)
		}
	}
}

func TestBackoffFor(t *testing.T) {
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 10 * time.Second, 10 * time.Second}
	for i, w := range want {
		if got := backoffFor(i + 1); got != w {
			t.Errorf("backoffFor(%d) = %v, want %v", i+1, got, w)
		}
	}
}

// closeCounter is a connection that records being closed.
type closeCounter struct {
	io.ReadWriteCloser
	closed atomic.Int32
}

func (c *closeCounter) Close() error { c.closed.Add(1); return nil }

func newTestSwitcher(dial func(machine) (io.ReadWriteCloser, error)) (*switcher, *atomic.Value) {
	said := &atomic.Value{}
	said.Store("")
	return &switcher{
		dial:   dial,
		ensure: func() error { return nil },
		say:    func(s string, _ time.Duration) { said.Store(s) },
		leave:  func(machine, string) error { return nil },
	}, said
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out: %s", what)
}

func TestSwitcherHandoff(t *testing.T) {
	conn := &closeCounter{}
	sw, _ := newTestSwitcher(func(machine) (io.ReadWriteCloser, error) { return conn, nil })
	live := &closeCounter{}
	sw.setLive(live)
	sw.start(devbox, "connecting devbox", "", func() (string, error) { return "api", nil })
	waitFor(t, "live connection closed", func() bool { return live.closed.Load() == 1 })
	p := sw.take()
	if p == nil || p.m != devbox || p.session != "api" || p.conn != conn {
		t.Fatalf("handoff = %+v", p)
	}
	if conn.closed.Load() != 0 {
		t.Error("the new connection was closed")
	}
	if sw.take() != nil {
		t.Error("take twice")
	}
}

// A second request replaces the first, and the first's connection is closed
// when its dial finishes, not leaked.
func TestSwitcherReplace(t *testing.T) {
	first, second := &closeCounter{}, &closeCounter{}
	release := make(chan struct{})
	sw, _ := newTestSwitcher(func(m machine) (io.ReadWriteCloser, error) {
		if m == devbox {
			<-release
			return first, nil
		}
		return second, nil
	})
	sw.start(devbox, "", "", func() (string, error) { return "a", nil })
	sw.start(gpu, "", "", func() (string, error) { return "b", nil })
	waitFor(t, "second ready", func() bool {
		sw.mu.Lock()
		defer sw.mu.Unlock()
		return sw.pending != nil
	})
	close(release)
	waitFor(t, "first closed", func() bool { return first.closed.Load() == 1 })
	if p := sw.take(); p == nil || p.m != gpu || p.conn != second {
		t.Fatalf("handoff = %+v", p)
	}
	if second.closed.Load() != 0 {
		t.Error("the winner was closed")
	}
}

func TestSwitcherDetachMidDial(t *testing.T) {
	c := &closeCounter{}
	release := make(chan struct{})
	sw, _ := newTestSwitcher(func(machine) (io.ReadWriteCloser, error) { <-release; return c, nil })
	sw.start(devbox, "", "", func() (string, error) { return "a", nil })
	sw.detach()
	close(release)
	waitFor(t, "connection closed", func() bool { return c.closed.Load() == 1 })
	sw.start(devbox, "", "", func() (string, error) { return "a", nil }) // after detach: ignored
	time.Sleep(20 * time.Millisecond)
	if sw.take() != nil {
		t.Error("started after detach")
	}
}

func TestSwitcherDetachClosesWaitingHandoff(t *testing.T) {
	c := &closeCounter{}
	sw, _ := newTestSwitcher(func(machine) (io.ReadWriteCloser, error) { return c, nil })
	sw.start(devbox, "", "", func() (string, error) { return "a", nil })
	waitFor(t, "ready", func() bool {
		sw.mu.Lock()
		defer sw.mu.Unlock()
		return sw.pending != nil
	})
	sw.detach()
	if c.closed.Load() != 1 {
		t.Error("a handoff nobody took was leaked")
	}
}

// A handoff that lands before the connect loop registers its new connection
// still closes it, so the loop cannot sit on a connection nobody will end.
func TestSwitcherHandoffBeforeSetLive(t *testing.T) {
	sw, _ := newTestSwitcher(func(machine) (io.ReadWriteCloser, error) { return &closeCounter{}, nil })
	sw.start(devbox, "", "", func() (string, error) { return "a", nil })
	waitFor(t, "ready", func() bool {
		sw.mu.Lock()
		defer sw.mu.Unlock()
		return sw.pending != nil
	})
	late := &closeCounter{}
	sw.setLive(late)
	if late.closed.Load() != 1 {
		t.Error("late live connection not closed")
	}
}

func TestSwitcherFailureStaysAndSays(t *testing.T) {
	sw, said := newTestSwitcher(func(machine) (io.ReadWriteCloser, error) { return nil, &OfflineError{Host: "devbox", Msg: "refused"} })
	live := &closeCounter{}
	sw.setLive(live)
	sw.start(devbox, "connecting devbox", "api", func() (string, error) { return "api", nil })
	waitFor(t, "reason shown", func() bool { return strings.Contains(said.Load().(string), "refused") })
	if live.closed.Load() != 0 || sw.take() != nil {
		t.Error("left the current session on a failed switch")
	}
	// The next request is accepted.
	sw.start(devbox, "again", "", func() (string, error) { return "api", nil })
	waitFor(t, "retry runs", func() bool { return said.Load().(string) != "" })
}

func TestSwitcherNeedsHumanLeaves(t *testing.T) {
	var gotM machine
	var gotS string
	done := make(chan struct{})
	sw, _ := newTestSwitcher(func(machine) (io.ReadWriteCloser, error) { return nil, &LoginNeededError{Host: "devbox"} })
	sw.leave = func(m machine, s string) error { gotM, gotS = m, s; close(done); return nil }
	sw.start(devbox, "", "api", func() (string, error) { return "api", nil })
	<-done
	if gotM != devbox || gotS != "api" {
		t.Errorf("leave(%v, %q)", gotM, gotS)
	}
	// A creating request has no session to hand over, so it only reports.
	sw2, said := newTestSwitcher(func(machine) (io.ReadWriteCloser, error) { return nil, &LoginNeededError{Host: "devbox"} })
	sw2.leave = func(machine, string) error { t.Error("left for a creating request"); return nil }
	sw2.start(devbox, "", "", func() (string, error) { return "", nil })
	waitFor(t, "reported", func() bool { return strings.Contains(said.Load().(string), "devbox") })
}

func TestSwitcherLocalStartsDaemon(t *testing.T) {
	var ensured atomic.Int32
	sw, _ := newTestSwitcher(func(machine) (io.ReadWriteCloser, error) { return &closeCounter{}, nil })
	sw.ensure = func() error { ensured.Add(1); return nil }
	sw.start(devbox, "", "", func() (string, error) { return "a", nil })
	waitFor(t, "remote ready", func() bool { sw.mu.Lock(); defer sw.mu.Unlock(); return sw.pending != nil })
	sw.take()
	if ensured.Load() != 0 {
		t.Error("a local daemon was started for a remote")
	}
	sw.start(machine{}, "", "", func() (string, error) { return "a", nil })
	waitFor(t, "local ready", func() bool { sw.mu.Lock(); defer sw.mu.Unlock(); return sw.pending != nil })
	if ensured.Load() != 1 {
		t.Errorf("ensure called %d times for a local target", ensured.Load())
	}
}

// A reconnect gives up when a switch lands, so the user can leave a dead machine.
func TestSwitcherWakesReconnect(t *testing.T) {
	sw, _ := newTestSwitcher(func(machine) (io.ReadWriteCloser, error) { return &closeCounter{}, nil })
	stop := sw.offline()
	sw.start(machine{}, "", "", func() (string, error) { return "a", nil })
	select {
	case <-stop:
	case <-time.After(2 * time.Second):
		t.Fatal("offline channel not closed by a ready switch")
	}
	if sw.take() == nil {
		t.Error("no handoff")
	}
}

// Over ssh the picker's list must come back at once, whatever the link does.
func TestWorkspaceHookNeverWaitsOnRemote(t *testing.T) {
	dir := t.TempDir()
	ssh := filepath.Join(dir, "ssh")
	os.WriteFile(ssh, []byte("#!/bin/sh\nexec sleep 3\n"), 0755)
	t.Setenv("GTMUX_SSH", ssh)
	t.Setenv("GTMUX_SOCK", filepath.Join(dir, "s"))
	c := bgcache.New(time.Hour)
	done := make(chan struct{}, 2) // both lookups outlive the calls: wait, so they can't run into the next test
	start := time.Now()
	rep, err := workspaceHook(c, devbox, true, &proto.WorkspaceRequest{Op: "list"}, func() { done <- struct{}{} }, func(error) {})
	if err != nil || !strings.Contains(rep.Status, "loading") {
		t.Fatalf("first list: %+v, %v", rep, err)
	}
	if _, err := workspaceHook(c, devbox, true, &proto.WorkspaceRequest{Op: "refresh"}, nil, func(error) { done <- struct{}{} }); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("hook waited %v on ssh", d)
	}
	for range 2 {
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("a background lookup never finished")
		}
	}
}

// The local path stays a plain call: it works against a bare socket.
func TestWorkspaceHookLocalIsDirect(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "s")
	t.Setenv("GTMUX_SOCK", sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var msg proto.ClientMsg
		if gobDecode(conn, &msg) != nil || msg.Workspace == nil {
			return
		}
		gobEncode(conn, &proto.ServerMsg{Ack: &proto.Ack{Ok: true}, Workspace: &proto.WorkspaceReply{Workspace: "w"}})
	}()
	rep, err := workspaceHook(bgcache.New(time.Hour), machine{}, false, &proto.WorkspaceRequest{Op: "list"}, nil, func(error) {})
	if err != nil || rep.Workspace != "w" {
		t.Fatalf("%+v, %v", rep, err)
	}
}

func TestWorkspaceRequestEnv(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "/laptop/agent")
	act := []string{"workspace-open", `""`, "proj"}
	if req := workspaceRequest(act, false); len(req.Env) != 0 || req.Workspace != "" || req.Project != "proj" {
		t.Errorf("remote request carries the laptop's environment: %+v", req)
	}
	if req := workspaceRequest(act, true); req.Env["SSH_AUTH_SOCK"] != "/laptop/agent" {
		t.Errorf("local request lost its agent: %+v", req)
	}
	n := workspaceRequest([]string{"workspace-new", "ws", "n", "tpl", "1", "0"}, false)
	if n.Op != "new" || n.Template != "tpl" || !n.GitHub || n.Private {
		t.Errorf("%+v", n)
	}
}

func gobDecode(r io.Reader, v any) error { return gob.NewDecoder(r).Decode(v) }
func gobEncode(w io.Writer, v any) error { return gob.NewEncoder(w).Encode(v) }

func TestMachineByName(t *testing.T) {
	hosts := []machine{devbox, {Name: "me", Self: true}}
	other := machine{Name: "adhoc", Host: "adhoc"}
	for _, tc := range []struct {
		name string
		want machine
		ok   bool
	}{
		{"local", machine{}, true},
		{"devbox", devbox, true},
		{"adhoc", other, true}, // attached, not configured
		{"me", machine{}, false},
		{"nope", machine{}, false},
	} {
		got, ok := machineByName(tc.name, hosts, other)
		if ok != tc.ok || got != tc.want {
			t.Errorf("machineByName(%q) = %v, %v; want %v, %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

// kick cuts a backoff short, so the sidebar's offline header connects now.
func TestFeedKickRetriesNow(t *testing.T) {
	fastFeeds(t)
	feedOfflineMax = time.Hour
	backoffMin = time.Hour
	n := fakeNet{"": &fakeHost{}, "d": &fakeHost{}}
	n["d"].fail(&OfflineError{Host: "d", Msg: "refused"})
	d := machine{Name: "d", Host: "d"}
	fs := newFeeds(n.dial, nil, nil)
	fs.reconcile([]machine{d}, machine{})
	defer fs.close()
	waitFor(t, "d offline", func() bool { return fs.status(d) == statusOffline })
	n["d"].fail(nil)
	n["d"].push(agentSnap("api", 1, "t"))
	fs.kick(d)
	waitFor(t, "d online without waiting an hour", func() bool { return fs.status(d) == statusOnline })
}
