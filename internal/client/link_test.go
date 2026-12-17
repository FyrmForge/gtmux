package client

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNextBackoff(t *testing.T) {
	d := backoffMin
	var got []time.Duration
	for range 6 {
		got = append(got, d)
		d = nextBackoff(d)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 10 * time.Second, 10 * time.Second}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("backoff %v, want %v", got, want)
		}
	}
}

func TestLinkHealth(t *testing.T) {
	now := time.Unix(1000, 0)
	tests := []struct {
		name         string
		silent       time.Duration
		lag          time.Duration
		wantLag, die bool
	}{
		{"fine", 500 * time.Millisecond, 100 * time.Millisecond, false, false},
		{"exactly 1s is not lagging", time.Second, time.Second, false, false},
		{"slow round trip", time.Second, 1500 * time.Millisecond, true, false},
		{"9s silent", 9 * time.Second, 9 * time.Second, true, false},
		{"10s silent is not yet dead", 10 * time.Second, 0, false, false},
		{"over 10s silent", 10*time.Second + time.Millisecond, 0, false, true},
	}
	for _, tc := range tests {
		lagging, dead := linkHealth(now, now.Add(-tc.silent), tc.lag)
		if lagging != tc.wantLag || dead != tc.die {
			t.Errorf("%s: lagging=%v dead=%v", tc.name, lagging, dead)
		}
	}
}

// The watchdog reads only what was received. Pings that go out unanswered make
// the link lag, and only silence kills it.
func TestLinkMon(t *testing.T) {
	var l linkMon
	t0 := time.Unix(1000, 0)
	l.recv(t0)
	l.pinged(t0)
	if lag, dead := l.health(t0.Add(500 * time.Millisecond)); lag || dead {
		t.Errorf("fresh ping: lag=%v dead=%v", lag, dead)
	}
	if lag, dead := l.health(t0.Add(3 * time.Second)); !lag || dead {
		t.Errorf("unanswered ping: lag=%v dead=%v", lag, dead)
	}
	l.pinged(t0.Add(2 * time.Second)) // a second ping must not hide the oldest one
	if lag, _ := l.health(t0.Add(3 * time.Second)); !lag {
		t.Error("newer ping hid the unanswered one")
	}
	l.recv(t0.Add(3 * time.Second))
	l.ponged(t0.UnixNano(), t0.Add(3*time.Second))
	if lag, _ := l.health(t0.Add(3 * time.Second)); !lag {
		t.Error("a 3s round trip should still show as lagging")
	}
	l.pinged(t0.Add(4 * time.Second))
	l.recv(t0.Add(4 * time.Second))
	l.ponged(t0.Add(4*time.Second).UnixNano(), t0.Add(4*time.Second+50*time.Millisecond))
	if lag, dead := l.health(t0.Add(5 * time.Second)); lag || dead {
		t.Errorf("recovered: lag=%v dead=%v", lag, dead)
	}
	if _, dead := l.health(t0.Add(20 * time.Second)); !dead {
		t.Error("16s of silence should be dead")
	}
}

type nopConn struct{ closed chan struct{} }

func (nopConn) Read([]byte) (int, error)    { return 0, io.EOF }
func (nopConn) Write(p []byte) (int, error) { return len(p), nil }
func (c nopConn) Close() error              { close(c.closed); return nil }

func fastTimings(t *testing.T) {
	oldMin, oldMax, oldTick := backoffMin, backoffMax, tickEvery
	backoffMin, backoffMax, tickEvery = 20*time.Millisecond, 80*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { backoffMin, backoffMax, tickEvery = oldMin, oldMax, oldTick })
}

func TestReconnectBacksOffThenConnects(t *testing.T) {
	fastTimings(t)
	var mu sync.Mutex
	var tries []time.Time
	dialFn := func(machine) (io.ReadWriteCloser, error) {
		mu.Lock()
		defer mu.Unlock()
		tries = append(tries, time.Now())
		if len(tries) < 5 {
			return nil, &OfflineError{Host: "devbox", Msg: "refused"}
		}
		return nopConn{}, nil
	}
	var texts []string
	conn, err := reconnect(devbox, dialFn, func(s string) { texts = append(texts, s) }, make(chan struct{}))
	if err != nil || conn == nil {
		t.Fatalf("got %v, %v", conn, err)
	}
	// Waits between tries follow 20, 40, 80, 80 ms: at least that long each.
	want := []time.Duration{20, 40, 80, 80}
	for i, w := range want {
		if gap := tries[i+1].Sub(tries[i]); gap < w*time.Millisecond {
			t.Errorf("gap %d was %v, want at least %v", i, gap, w*time.Millisecond)
		}
	}
	if len(texts) == 0 || !strings.HasPrefix(texts[0], "reconnecting devbox ") {
		t.Errorf("notice: %q", texts)
	}
}

func TestReconnectStopsOnlyWhenAHumanIsNeeded(t *testing.T) {
	fastTimings(t)
	for _, e := range []error{&VersionError{Host: "devbox"}, &NotInstalledError{Host: "devbox"}} {
		n := 0
		_, err := reconnect(devbox, func(machine) (io.ReadWriteCloser, error) { n++; return nil, e }, func(string) {}, make(chan struct{}))
		if err != e || n != 1 {
			t.Errorf("%T: err=%v after %d tries", e, err, n)
		}
	}
	// Login needed keeps retrying and says so.
	oldMin, oldMax := feedLoginMin, feedLoginMax
	feedLoginMin, feedLoginMax = 5*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { feedLoginMin, feedLoginMax = oldMin, oldMax })
	n := 0
	var last string
	conn, err := reconnect(devbox, func(machine) (io.ReadWriteCloser, error) {
		if n++; n < 3 {
			return nil, &LoginNeededError{Host: "devbox"}
		}
		return nopConn{}, nil
	}, func(s string) { last = s }, make(chan struct{}))
	if err != nil || conn == nil {
		t.Fatalf("got %v, %v", conn, err)
	}
	if last != "login needed on devbox" {
		t.Errorf("notice after a login failure: %q", last)
	}
}

// A failed login is retried at the slow login pace, not the normal backoff.
func TestReconnectLoginUsesSlowPace(t *testing.T) {
	fastTimings(t) // normal backoff is 20 ms
	oldMin, oldMax := feedLoginMin, feedLoginMax
	feedLoginMin, feedLoginMax = 100*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { feedLoginMin, feedLoginMax = oldMin, oldMax })
	var tries []time.Time
	_, err := reconnect(devbox, func(machine) (io.ReadWriteCloser, error) {
		tries = append(tries, time.Now())
		if len(tries) < 3 {
			return nil, &LoginNeededError{Host: "devbox"}
		}
		return nopConn{}, nil
	}, func(string) {}, make(chan struct{}))
	if err != nil {
		t.Fatal(err)
	}
	for i, w := range []time.Duration{100, 200} {
		if gap := tries[i+1].Sub(tries[i]); gap < w*time.Millisecond {
			t.Errorf("login gap %d was %v, want at least %v", i, gap, w*time.Millisecond)
		}
	}
}

func TestReconnectQuit(t *testing.T) {
	fastTimings(t)
	quit := make(chan struct{})
	late := nopConn{closed: make(chan struct{})}
	release := make(chan struct{})
	dialFn := func(machine) (io.ReadWriteCloser, error) { <-release; return late, nil }
	res := make(chan error, 1)
	go func() { _, err := reconnect(devbox, dialFn, func(string) {}, quit); res <- err }()
	time.Sleep(50 * time.Millisecond) // a dial is in flight
	close(quit)
	select {
	case err := <-res:
		if !errors.Is(err, errDetached) {
			t.Errorf("got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("quit did not stop a reconnect with a dial in flight")
	}
	close(release) // the abandoned dial finishes: its connection must be closed
	select {
	case <-late.closed:
	case <-time.After(time.Second):
		t.Error("connection from an abandoned dial was leaked")
	}
}

func TestSafeSocketDir(t *testing.T) {
	base := t.TempDir()
	mk := func(name string, mode os.FileMode) string {
		p := filepath.Join(base, name)
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	safe := mk("safe", 0700)
	if !safeSocketDir(safe) {
		t.Error("0700 dir of ours should be safe")
	}
	for name, mode := range map[string]os.FileMode{"group": 0770, "groupr": 0750, "other": 0701, "world": 0755} {
		if safeSocketDir(mk(name, mode)) {
			t.Errorf("mode %o should not be safe", mode)
		}
	}
	if safeSocketDir(filepath.Join(base, "missing")) {
		t.Error("a missing dir is not safe")
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(safe, link); err != nil {
		t.Fatal(err)
	}
	if safeSocketDir(link) {
		t.Error("a symlink is not safe: it may point anywhere")
	}
	for _, a := range sshArgv(machine{Name: "x"}, false, "") {
		if strings.HasPrefix(a, "Control") {
			t.Errorf("no safe dir, yet ssh got %q", a)
		}
	}
	// Owned by someone else cannot be built without root; the uid check is the
	// same one the mode check sits next to.
}

func TestVersionErrorText(t *testing.T) {
	old := (&VersionError{Host: "devbox", Remote: 0, RemoteOlder: true}).Error()
	if strings.Contains(old, "protocol 0") || !strings.Contains(old, "Update gtmux on devbox") {
		t.Errorf("pre-proxy remote: %q", old)
	}
	if got := (&VersionError{Host: "devbox", Remote: 99}).Error(); !strings.Contains(got, "Update gtmux on this machine") {
		t.Errorf("newer remote: %q", got)
	}
	if got := (&VersionError{Host: "devbox", Remote: 1, RemoteOlder: true}).Error(); !strings.Contains(got, "Update gtmux on devbox") {
		t.Errorf("older remote: %q", got)
	}
}

func TestCLITarget(t *testing.T) {
	t.Setenv("GTMUX_SOCK", filepath.Join(t.TempDir(), "nodaemon"))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, arg := range []string{"", "api"} {
		if m, s, err := cliTarget(arg); err != nil || m != (machine{}) || s != arg {
			t.Errorf("%q: %v %q %v", arg, m, s, err)
		}
	}
	// No local daemon: the callback says no quietly and the host is used.
	m, s, err := cliTarget("devbox:api")
	if err != nil || m.Host != "devbox" || s != "api" {
		t.Errorf("devbox:api: %+v %q %v", m, s, err)
	}
	if m, s, err = cliTarget("devbox:"); err != nil || m.Host != "devbox" || s != "" {
		t.Errorf("devbox: %+v %q %v", m, s, err)
	}
	if m, s, err = cliTarget("local:api"); err != nil || m != (machine{}) || s != "api" {
		t.Errorf("local:api: %+v %q %v", m, s, err)
	}
	if _, _, err = cliTarget("-oProxyCommand=x:api"); err == nil {
		t.Error("a host starting with - must be refused")
	}
	if _, _, err = cliTarget("devbox:api:%3"); err == nil {
		t.Error("a pane target must be refused by the CLI")
	}
}
