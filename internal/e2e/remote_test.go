//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/FyrmForge/gtmux/internal/harness"
)

// remoteRig is a harness server standing in for a remote machine, reached by
// the CLI under test through a fake ssh. The client's own socket has no daemon.
type remoteRig struct {
	srv      *harness.Client // a client on the "remote" server, session "default"
	env      []string
	ssh      string // the fake ssh script
	localSck string
	pidFile  string // one line per fake ssh start: its pid
	timeFile string // one line per fake ssh start: unix nanoseconds
	gate     string // while this file exists the fake ssh refuses to connect
	login    string // while it exists a background (BatchMode) ssh is refused; an interactive one removes it
	loginBad string // while it exists every ssh is refused with a login error
	drop     string // the next ssh start lets the handshake through, then hangs up (once)
}

func newRemoteRig(t *testing.T) *remoteRig { return newRemoteRigWith(t, "", "") }

// newRemoteRigWith is newRemoteRig with config for the remote server and for
// the client files its CLI commands read (hosts, new_session_host).
func newRemoteRigWith(t *testing.T, clientLua, serverLua string) *remoteRig {
	t.Helper()
	srv := harness.StartWithConfig(t, clientLua, serverLua)
	srv.WaitForStatus("default")
	dir, err := os.MkdirTemp("", "gr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	r := &remoteRig{
		srv:      srv,
		localSck: filepath.Join(dir, "local"),
		pidFile:  filepath.Join(dir, "pids"),
		timeFile: filepath.Join(dir, "times"),
		gate:     filepath.Join(dir, "down"),
		login:    filepath.Join(dir, "login"),
		loginBad: filepath.Join(dir, "loginbad"),
		drop:     filepath.Join(dir, "drop"),
	}
	script := "#!/bin/sh\n" +
		"for a; do last=$a; done\n" +
		"[ -e " + r.gate + " ] && { echo 'ssh: connect to host: Connection refused' >&2; exit 255; }\n" +
		"[ -e " + r.loginBad + " ] && { echo 'Permission denied (publickey).' >&2; exit 255; }\n" +
		"if [ -e " + r.login + " ]; then\n" +
		"  case \" $* \" in *\" BatchMode=yes \"*) echo 'Permission denied (publickey).' >&2; exit 255;; esac\n" +
		"  rm -f " + r.login + "\n" +
		"fi\n" +
		"echo $$ >> " + r.pidFile + "\n" +
		"date +%s%N >> " + r.timeFile + "\n" +
		"export GTMUX_SOCK=" + srv.Sock() + " XDG_CONFIG_HOME=" + srv.ConfigDir() + " PATH=" + filepath.Dir(srv.Bin()) + ":$PATH\n" +
		"echo 'Last login: noise'\n" +
		"if [ -e " + r.drop + " ]; then\n" +
		"  rm -f " + r.drop + "\n" +
		"  eval \"$last\" | { IFS= read -r l; printf '%s\\n' \"$l\"; }\n" +
		"  exit 0\n" +
		"fi\n" +
		// exec: the pid in the file is the process that holds the connection.
		"eval \"exec $last\"\n"
	r.ssh = filepath.Join(dir, "ssh")
	if err := os.WriteFile(r.ssh, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	r.env = []string{"GTMUX_SOCK=" + r.localSck, "GTMUX_SSH=" + r.ssh}
	return r
}

func (r *remoteRig) pids(t *testing.T) []string {
	b, _ := os.ReadFile(r.pidFile)
	return strings.Fields(string(b))
}

func (r *remoteRig) attach(t *testing.T, target string) *harness.Client {
	t.Helper()
	return r.srv.SpawnTTYEnv(80, 24, r.env, "attach", target)
}

func TestRemoteAttachAndDetach(t *testing.T) {
	r := newRemoteRig(t)
	c := r.attach(t, "devbox:default")
	c.WaitForStatus("default")
	c.TypeLine("echo REMOTE-$((6*7))")
	c.WaitForText("REMOTE-42")
	if _, err := os.Stat(r.localSck); err == nil {
		t.Error("a remote attach started a local daemon")
	}

	c.Prefix("d")
	code, ok := c.WaitExit(5 * time.Second)
	if !ok || code != 0 {
		t.Fatalf("detach: exited=%v code=%d", ok, code)
	}
	time.Sleep(1500 * time.Millisecond) // a wrongly reconnecting client would dial again by now
	if n := len(r.pids(t)); n != 1 {
		t.Errorf("detach reconnected: %d ssh starts", n)
	}
}

func TestRemoteCLI(t *testing.T) {
	r := newRemoteRig(t)
	run := func(args ...string) (string, error) { return r.srv.RunEnv(r.env, args...) }

	if out, err := run("ls", "devbox:"); err != nil || !strings.Contains(out, "default: 1 windows") {
		t.Fatalf("ls: %q, %v", out, err)
	}
	if _, err := run("run", "devbox:default", "new-window"); err != nil {
		t.Fatalf("run: %v", err)
	}
	if out, _ := run("ls", "devbox:"); !strings.Contains(out, "default: 2 windows") {
		t.Errorf("run did not reach the remote session: %q", out)
	}
	if out, err := run("new", "-d", "devbox:made"); err != nil {
		t.Fatalf("new -d: %q, %v", out, err)
	}
	if _, err := run("has-session", "devbox:made"); err != nil {
		t.Errorf("has-session on a remote session: %v", err)
	}
	if _, err := run("has-session", "devbox:nope"); err == nil {
		t.Error("has-session on a missing remote session succeeded")
	}
	if out, err := run("rename", "devbox:made", "renamed"); err != nil {
		t.Fatalf("rename: %q, %v", out, err)
	}
	if _, err := run("has-session", "devbox:renamed"); err != nil {
		t.Errorf("rename did not stick: %v", err)
	}
	if out, err := run("kill", "devbox:renamed"); err != nil {
		t.Fatalf("kill: %q, %v", out, err)
	}
	if _, err := run("has-session", "devbox:renamed"); err == nil {
		t.Error("session survived kill")
	}
	if _, err := os.Stat(r.localSck); err == nil {
		t.Error("remote CLI commands started a local daemon")
	}
	// A bare name still means the local daemon, which the rig leaves running
	// on the harness socket; the fake ssh was not involved.
	before := len(r.pids(t))
	if out, err := r.srv.RunEnv(nil, "ls"); err != nil || !strings.Contains(out, "default:") {
		t.Errorf("bare ls: %q, %v", out, err)
	}
	if len(r.pids(t)) != before {
		t.Error("a bare name went through ssh")
	}
}

func TestRemoteReconnect(t *testing.T) {
	r := newRemoteRig(t)
	c := r.attach(t, "devbox:default")
	c.WaitForStatus("default")
	c.TypeLine("KEPT=abc")
	c.TypeLine("echo up-$KEPT")
	c.WaitForText("up-abc")

	// Link down: ssh dies and new ones are refused.
	if err := os.WriteFile(r.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	pids := r.pids(t)
	if len(pids) != 1 {
		t.Fatalf("want one ssh, got %v", pids)
	}
	killPID(t, pids[0])
	c.WaitForUntil(5*time.Second, func(s *harness.Screen) bool { return s.Status().Has("reconnecting devbox") })
	c.WaitForUntil(5*time.Second, func(s *harness.Screen) bool { return s.Status().Has("reconnecting devbox 2s") })
	c.WaitForText("up-abc") // the last frame stays

	// Typed while disconnected: dropped, not replayed later.
	c.TypeLine("echo DROPPED-$KEPT")

	os.Remove(r.gate)
	c.WaitForUntil(20*time.Second, func(s *harness.Screen) bool {
		return !strings.Contains(s.String(), "reconnecting") && len(r.pids(t)) == 2
	})
	c.TypeLine("echo back-$KEPT")
	c.WaitForText("back-abc") // shell state set before the drop survived
	time.Sleep(300 * time.Millisecond)
	if scr := c.Screen().String(); strings.Contains(scr, "DROPPED-abc") {
		t.Errorf("keys typed while disconnected were replayed:\n%s", scr)
	}

	// And a clean detach after a reconnect still ends the client for good.
	c.Prefix("d")
	if code, ok := c.WaitExit(5 * time.Second); !ok || code != 0 {
		t.Fatalf("detach after reconnect: exited=%v code=%d", ok, code)
	}
}

func TestRemoteDetachWhileDisconnected(t *testing.T) {
	r := newRemoteRig(t)
	c := r.attach(t, "devbox:default")
	c.WaitForStatus("default")
	if err := os.WriteFile(r.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	killPID(t, r.pids(t)[0])
	c.WaitForUntil(5*time.Second, func(s *harness.Screen) bool { return s.Status().Has("reconnecting devbox") })
	c.Prefix("d")
	code, ok := c.WaitExit(5 * time.Second)
	if !ok || code != 0 {
		t.Fatalf("detach while disconnected: exited=%v code=%d", ok, code)
	}
}

func TestRemoteSessionGone(t *testing.T) {
	r := newRemoteRig(t)
	if _, err := r.srv.RunEnv(r.env, "new", "-d", "devbox:doomed"); err != nil {
		t.Fatal(err)
	}
	c := r.attach(t, "devbox:doomed")
	c.WaitForStatus("doomed")
	if err := os.WriteFile(r.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	pids := r.pids(t)
	killPID(t, pids[len(pids)-1]) // the attach, not the earlier new -d
	c.WaitForUntil(5*time.Second, func(s *harness.Screen) bool { return s.Status().Has("reconnecting devbox") })
	// The session dies on the remote while the link is down (server side, no ssh).
	r.srv.Run("kill", "doomed")
	os.Remove(r.gate)
	code, ok := c.WaitExit(20 * time.Second)
	if !ok || code == 0 {
		t.Fatalf("want a non-zero exit when the session is gone: exited=%v code=%d", ok, code)
	}
	c.WaitForRaw([]byte("is gone"))
}

func killPID(t *testing.T, pid string) {
	t.Helper()
	n, err := strconv.Atoi(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(n, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
}

// A link that stays up but says nothing: pings keep an idle one alive past the
// 10s watchdog, and a frozen far end is called lagging, then replaced.
func TestRemoteSilentLink(t *testing.T) {
	r := newRemoteRig(t)
	c := r.attach(t, "devbox:default")
	c.WaitForStatus("default")
	c.TypeLine("KEPT=xyz")
	time.Sleep(11 * time.Second)
	if n := len(r.pids(t)); n != 1 {
		t.Fatalf("an idle but healthy link was reconnected (%d ssh starts): pongs are not arriving", n)
	}

	pid, _ := strconv.Atoi(r.pids(t)[0])
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	c.WaitForUntil(8*time.Second, func(s *harness.Screen) bool { return s.Status().Has("lagging devbox") })
	c.WaitForUntil(20*time.Second, func(s *harness.Screen) bool { return len(r.pids(t)) == 2 })
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool {
		return !strings.Contains(s.String(), "lagging") && !strings.Contains(s.String(), "reconnecting")
	})
	c.TypeLine("echo still-$KEPT")
	c.WaitForText("still-xyz")
}

// pairRig is a local daemon with a client attached, plus the remote rig. Both
// machines have a session called api with two panes and the same pane ids; a
// shell variable in each pane says which machine it is on.
type pairRig struct {
	*remoteRig
	local *harness.Client
}

const pairLua = `
gtmux.hosts{ { name = "devbox" } }
gtmux.bind("D", function() gtmux.switch_client("-t", "devbox:api") end)
gtmux.bind("L", function() gtmux.switch_client("-t", "local:api") end)
gtmux.bind("B", function() gtmux.switch_client("-l") end)
gtmux.bind("E", function() gtmux.switch_client("-t", "default") end)
gtmux.bind("M", function() gtmux.switch_client("-t", "devbox:nope") end)
gtmux.bind("F", function() gtmux.switch_client("-t", "devbox:api:%2") end)
gtmux.bind("G", function() gtmux.switch_client("-t", "local:api:%2") end)
gtmux.bind("S", function() gtmux.run_command("new-session -s fresh") end)
gtmux.bind("A", function() gtmux.run_command("new-session") end)
gtmux.bind("W", function() gtmux.workspace.open("work", "alpha") end)
gtmux.bind("H", function() gtmux.run_command("set-option new_session_host devbox") end)
`

func newPair(t *testing.T, clientLua, remoteServerLua string) *pairRig {
	return newPairWith(t, clientLua, remoteServerLua, nil)
}

// newPairWith is newPair where prep may change the fake ssh before the local
// client, which dials at once, starts.
func newPairWith(t *testing.T, clientLua, remoteServerLua string, prep func(*remoteRig)) *pairRig {
	t.Helper()
	r := newRemoteRigWith(t, "", remoteServerLua)
	if prep != nil {
		prep(r)
	}
	t.Setenv("GTMUX_SSH", r.ssh)
	local := harness.StartWithConfig(t, pairLua+clientLua, "")
	local.WaitForStatus("default")
	for where, c := range map[string]*harness.Client{"local": local, "remote": r.srv} {
		c.Run("new", "-d", "api")
		c.Run("run", "api", "split-window")
		c.Run("run", "api", "select-pane", "-t", "%3")
		for _, pane := range []string{"%2", "%3"} {
			markPane(t, c, pane, where)
		}
	}
	ids := func(c *harness.Client) string {
		return strings.TrimSpace(c.Run("run", "api", "list-panes", "-F", "#{pane_id}"))
	}
	if a, b := ids(local), ids(r.srv); a != b || !strings.Contains(a, "%2") {
		t.Fatalf("the two machines should have the same pane ids: %q vs %q", a, b)
	}
	return &pairRig{remoteRig: r, local: local}
}

// markPane sets WHERE in a pane's shell. A cold login shell can drop what is
// typed while it starts, so it asks again until the shell has answered.
func markPane(t *testing.T, c *harness.Client, pane, where string) {
	t.Helper()
	for i := 0; i < 30; i++ {
		c.Run("run", "api", "send-keys", "-t", pane, "export WHERE="+where+"; echo SET-$WHERE", "Enter")
		time.Sleep(500 * time.Millisecond)
		if strings.Contains(c.Run("run", "api", "capture-pane", "-p", "-t", pane), "SET-"+where) {
			return
		}
	}
	t.Fatalf("pane %s never took WHERE", pane)
}

func (p *pairRig) activePane(c *harness.Client) string {
	return strings.TrimSpace(c.Run("run", "api", "display-message", "-p", "#{pane_id}"))
}

// at types into the focused pane until the machine marker it prints is the
// wanted one. Typing again is the wait: both machines call the session api, so
// until the switch lands the line is simply answered by the machine left behind.
func at(t *testing.T, c *harness.Client, want string) {
	t.Helper()
	for i := 0; i < 8; i++ {
		tag := strconv.Itoa(atSeq)
		atSeq++
		c.TypeLine(`echo "is-[$WHERE]-` + tag + `"`)
		deadline := time.Now().Add(1500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if strings.Contains(c.Screen().String(), "is-["+want+"]-"+tag) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	t.Fatalf("never reached %q; screen:\n%s", want, c.Screen().String())
}

var atSeq int

func waitSwitch(c *harness.Client, session string) {
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return s.Status().Has(session) })
}

func TestSwitchLocalToRemoteAndBack(t *testing.T) {
	p := newPair(t, "", "")
	c := p.local
	c.Prefix("D")
	waitSwitch(c, "api")
	at(t, c, "remote")
	if len(p.pids(t)) == 0 {
		t.Error("the switch did not go through ssh")
	}
	c.Prefix("L")
	at(t, c, "local")

	// -l goes back across machines.
	c.Prefix("B")
	at(t, c, "remote")
	// A switch within the machine clears that: -l is then the server's own.
	c.Prefix("E")
	at(t, c, "") // the remote's default session has no marker
	c.Prefix("B")
	at(t, c, "remote")
	c.Prefix("L")
	at(t, c, "local")
}

func TestSwitchFocusesPaneOnOtherMachine(t *testing.T) {
	p := newPair(t, "", "")
	if p.activePane(p.srv) != "%3" || p.activePane(p.local) != "%3" {
		t.Fatalf("setup: active panes %q %q", p.activePane(p.srv), p.activePane(p.local))
	}
	p.local.Prefix("F") // devbox:api:%2
	waitSwitch(p.local, "api")
	at(t, p.local, "remote")
	if got := p.activePane(p.srv); got != "%2" {
		t.Errorf("remote active pane = %q, want %%2", got)
	}
	if got := p.activePane(p.local); got != "%3" {
		t.Errorf("the local api session was touched: active pane %q", got)
	}
	p.local.Prefix("G") // local:api:%2
	at(t, p.local, "local")
	if got := p.activePane(p.local); got != "%2" {
		t.Errorf("local active pane = %q, want %%2", got)
	}
}

func TestSwitchUnreachableStaysPut(t *testing.T) {
	p := newPair(t, "", "")
	c := p.local
	if err := os.WriteFile(p.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	c.Prefix("D")
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return s.Status().Has("offline") })
	c.TypeLine("echo here-$((6*7))") // still the local default session, still usable
	c.WaitForText("here-42")
	// The reason goes away by itself.
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return !s.Status().Has("offline") })
	// A missing session is a different reason, same outcome.
	os.Remove(p.gate)
	c.Prefix("M")
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return s.Status().Has("no such session") })
	c.TypeLine("echo again-$((6*7))")
	c.WaitForText("again-42")
	// And the machine is fine once it is back.
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return !s.Status().Has("no such session") })
	c.Prefix("D")
	waitSwitch(c, "api")
	at(t, c, "remote")
}

func TestSwitchLoginNeededHandsOverAndReturns(t *testing.T) {
	p := newPair(t, "", "")
	c := p.local
	if err := os.WriteFile(p.login, nil, 0600); err != nil {
		t.Fatal(err)
	}
	c.Prefix("D") // background ssh is refused, so the client execs `attach --return`
	waitSwitch(c, "api")
	at(t, c, "remote")
	if _, err := os.Stat(p.login); err == nil {
		t.Error("the interactive login never ran")
	}
	// Back to local with the new process works like any other.
	c.Prefix("L")
	at(t, c, "local")
}

func TestSwitchLoginFailsGoesBack(t *testing.T) {
	p := newPair(t, "", "")
	c := p.local
	if err := os.WriteFile(p.loginBad, nil, 0600); err != nil {
		t.Fatal(err)
	}
	c.Prefix("D")
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return strings.Contains(s.String(), "press Enter") })
	c.WaitForText("Permission denied") // the reason stays readable until Enter
	c.Key('\r')
	c.WaitForStatus("default") // back where it came from, in the local daemon
	c.TypeLine("echo back-$((6*7))")
	c.WaitForText("back-42")
}

// typed into a read-only client must reach no pane: the line goes in and the
// pane's screen is checked on the server that owns it.
func assertReadOnly(t *testing.T, ro *harness.Client, owner *harness.Client, session, pane string) {
	t.Helper()
	ro.TypeLine("echo ro-leak-$((6*7))")
	time.Sleep(time.Second)
	if out := owner.Run("run", session, "capture-pane", "-p", "-t", pane); strings.Contains(out, "ro-leak") {
		t.Fatalf("a read-only client typed into %s:%s:\n%s", session, pane, out)
	}
}

// -r survives the exec'd attach of a login handover, and the fall back to --return.
func TestReadOnlySurvivesLoginHandover(t *testing.T) {
	p := newPair(t, "", "")
	ro := p.local.NewPeerReadOnly(80, 24)
	ro.WaitForStatus("default") // --return needs the live session name
	if err := os.WriteFile(p.login, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ro.Prefix("D") // handover: exec gtmux attach devbox:api -r --return local:default
	waitSwitch(ro, "api")
	if _, err := os.Stat(p.login); err == nil {
		t.Fatal("the interactive login never ran")
	}
	assertReadOnly(t, ro, p.srv, "api", "%3")

	// Same again when the login fails and the client falls back to --return.
	ro2 := p.local.NewPeerReadOnly(80, 24)
	ro2.WaitForStatus("default")
	if err := os.WriteFile(p.loginBad, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ro2.Prefix("D")
	ro2.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return strings.Contains(s.String(), "press Enter") })
	ro2.Key('\r')
	ro2.WaitForStatus("default")
	assertReadOnly(t, ro2, p.local, "default", "%1")
}

// --return: failing again on the way back ends the process, it does not loop.
func TestAttachReturnFailsTwice(t *testing.T) {
	r := newRemoteRig(t)
	if err := os.WriteFile(r.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	c := r.srv.SpawnTTYEnv(80, 24, r.env, "attach", "devbox:api", "--return", "devbox:default")
	c.WaitForRaw([]byte("press Enter to go back to devbox:default"))
	c.Key('\r')
	code, ok := c.WaitExit(10 * time.Second)
	if !ok || code == 0 {
		t.Fatalf("want a non-zero exit after both fail: exited=%v code=%d", ok, code)
	}
}

// --return: a target that works never shows the way back.
func TestAttachReturnNotNeeded(t *testing.T) {
	r := newRemoteRig(t)
	c := r.srv.SpawnTTYEnv(80, 24, r.env, "attach", "devbox:default", "--return", "local:nothing")
	c.WaitForStatus("default")
	c.TypeLine("echo ok-$((6*7))")
	c.WaitForText("ok-42")
	if c.RawContains([]byte("press Enter")) {
		t.Error("the return prompt showed on a good attach")
	}
}

// A session renamed while attached is rejoined by its new name, and a bare
// `attach devbox:` is not guessed again.
func TestRemoteRenameThenDropThenReconnect(t *testing.T) {
	r := newRemoteRig(t)
	r.srv.Run("new", "-d", "old")
	c := r.attach(t, "devbox:old")
	c.WaitForStatus("old")
	if out, err := r.srv.RunEnv(r.env, "rename", "devbox:old", "newname"); err != nil {
		t.Fatalf("rename: %q %v", out, err)
	}
	c.WaitForStatus("newname")
	// A second session appears, so a bare name could not be guessed.
	r.srv.Run("new", "-d", "other")
	if err := os.WriteFile(r.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	killPID(t, r.pids(t)[0]) // the attach; the rename started another ssh after it
	c.WaitForUntil(5*time.Second, func(s *harness.Screen) bool { return s.Status().Has("reconnecting devbox") })
	os.Remove(r.gate)
	c.WaitForUntil(20*time.Second, func(s *harness.Screen) bool {
		return !strings.Contains(s.String(), "reconnecting") && s.Status().Has("newname")
	})
	c.TypeLine("echo alive-$((6*7))")
	c.WaitForText("alive-42")
}

func TestRemoteBareAttachRejoinsByLiveName(t *testing.T) {
	r := newRemoteRig(t) // one session: default, so `attach devbox:` picks it
	c := r.srv.SpawnTTYEnv(80, 24, r.env, "attach", "devbox:")
	c.WaitForStatus("default")
	r.srv.Run("new", "-d", "other") // now a bare reattach would be ambiguous
	if err := os.WriteFile(r.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	pids := r.pids(t)
	killPID(t, pids[len(pids)-1])
	c.WaitForUntil(5*time.Second, func(s *harness.Screen) bool { return s.Status().Has("reconnecting devbox") })
	os.Remove(r.gate)
	c.WaitForUntil(20*time.Second, func(s *harness.Screen) bool {
		return !strings.Contains(s.String(), "reconnecting") && s.Status().Has("default")
	})
	c.TypeLine("echo alive-$((6*7))")
	c.WaitForText("alive-42")
}

// The link drops after the handshake and before the first layout: the client
// goes to the reconnect path, after a pause, instead of exiting.
func TestRemoteDropBeforeFirstLayout(t *testing.T) {
	r := newRemoteRig(t)
	if err := os.WriteFile(r.drop, nil, 0600); err != nil {
		t.Fatal(err)
	}
	c := r.attach(t, "devbox:default")
	c.WaitForUntil(20*time.Second, func(s *harness.Screen) bool { return s.Status().Has("default") && len(r.pids(t)) == 2 })
	c.TypeLine("echo up-$((6*7))")
	c.WaitForText("up-42")
	b, _ := os.ReadFile(r.timeFile)
	ts := strings.Fields(string(b))
	if len(ts) != 2 {
		t.Fatalf("ssh starts: %v", ts)
	}
	t0, _ := strconv.ParseInt(ts[0], 10, 64)
	t1, _ := strconv.ParseInt(ts[1], 10, 64)
	if gap := time.Duration(t1 - t0); gap < 900*time.Millisecond {
		t.Errorf("redialled after %v, want a pause", gap)
	}
}

// useDevbox sets new_session_host for the running client. In the config it
// would send the harness's own first attach to the remote.
func useDevbox(c *harness.Client) {
	c.Prefix("H")
	time.Sleep(200 * time.Millisecond)
}

func sessions(c *harness.Client) string { return c.Run("ls") }

func TestNewSessionHostRemote(t *testing.T) {
	p := newPair(t, "", "")
	c := p.local
	useDevbox(c)
	c.Prefix("S") // new-session -s fresh
	waitSwitch(c, "fresh")
	at(t, c, "") // a new shell on the remote has no marker
	if !strings.Contains(sessions(p.srv), "fresh") {
		t.Errorf("remote has no fresh session: %q", sessions(p.srv))
	}
	if strings.Contains(sessions(p.local), "fresh") {
		t.Errorf("the session was made locally too: %q", sessions(p.local))
	}
}

func TestNewSessionHostRemoteAutoName(t *testing.T) {
	p := newPair(t, "", "")
	useDevbox(p.local)
	before := sessions(p.srv)
	p.local.Prefix("A") // new-session, no name: the remote picks it
	p.local.WaitForUntil(10*time.Second, func(s *harness.Screen) bool {
		for _, ln := range strings.Split(sessions(p.srv), "\n") {
			name, _, ok := strings.Cut(ln, ":")
			if ok && !strings.Contains(before, ln) && s.Status().Has(name) {
				return true
			}
		}
		return false
	})
}

func TestNewSessionHostUnreachableCreatesNothing(t *testing.T) {
	p := newPair(t, "", "")
	c := p.local
	useDevbox(c)
	if err := os.WriteFile(p.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	c.Prefix("S")
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return s.Status().Has("offline") })
	c.Prefix("W")
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return s.Status().Has("offline") })
	if strings.Contains(sessions(p.local), "fresh") || strings.Contains(sessions(p.local), "work") {
		t.Errorf("fell back to the local machine: %q", sessions(p.local))
	}
	if strings.Contains(sessions(p.srv), "fresh") || strings.Contains(sessions(p.srv), "work") {
		t.Errorf("remote got a session while unreachable: %q", sessions(p.srv))
	}
	c.TypeLine("echo here-$((6*7))")
	c.WaitForText("here-42")
}

func workspaceRig(t *testing.T) (*pairRig, string) {
	root := t.TempDir()
	for _, d := range []string{"work/alpha", "work/beta"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	serverLua := `
local ws = gtmux.workspace
ws.root = "` + root + `"
ws.add{ name = "work" }
`
	return newPair(t, "", serverLua), root
}

func TestNewSessionHostWorkspace(t *testing.T) {
	p, _ := workspaceRig(t)
	c := p.local
	useDevbox(c)
	// The picker lists the projects of the machine the session would open on:
	// the local daemon has no workspaces at all.
	c.Prefix("P")
	c.WaitForUntil(15*time.Second, func(s *harness.Screen) bool { return strings.Contains(s.String(), "beta") })
	c.Key(0x1b)
	c.WaitForUntil(5*time.Second, func(s *harness.Screen) bool { return !strings.Contains(s.String(), "beta") })

	c.Prefix("W") // workspace.open("work", "alpha")
	waitSwitch(c, "work/alpha")
	if !strings.Contains(sessions(p.srv), "work/alpha") {
		t.Errorf("remote has no work/alpha: %q", sessions(p.srv))
	}
	if strings.Contains(sessions(p.local), "work/alpha") {
		t.Errorf("opened on the local machine: %q", sessions(p.local))
	}
}

// Outside gtmux the CLI uses new_session_host, with "current" meaning local.
func TestNewSessionHostCLI(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "work", "alpha"), 0o755)
	r := newRemoteRigWith(t, "",
		`local ws = gtmux.workspace
ws.root = "`+root+`"
ws.add{ name = "work" }
`)
	// Written now: in place from the start, the harness's own first attach
	// would go to the remote.
	cfg := filepath.Join(r.srv.ConfigDir(), "gtmux", "client.lua")
	if err := os.WriteFile(cfg, []byte("gtmux.hosts{ { name = \"devbox\" } }\ngtmux.options.new_session_host = \"devbox\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) { return r.srv.RunEnv(r.env, args...) }
	t.Cleanup(func() { r.srv.RunEnv(r.env, "kill-server") }) // a local daemon, if a command wrongly started one

	if out, err := run("new", "-d", "cliq"); err != nil {
		t.Fatalf("new -d: %q %v", out, err)
	}
	if !strings.Contains(sessions(r.srv), "cliq") {
		t.Errorf("new -d did not use new_session_host: %q", sessions(r.srv))
	}
	// An explicit machine beats the setting: local here, and local is not running.
	if out, err := run("ws", "refresh", "work"); err != nil {
		t.Fatalf("ws refresh: %q %v", out, err)
	}
	if _, err := os.Stat(r.localSck); err == nil {
		t.Error("a local daemon was started")
	}
	// Unreachable: an error, nothing made, no fallback to local.
	if err := os.WriteFile(r.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := run("new", "-d", "nope"); err == nil || !strings.Contains(out, "offline") {
		t.Errorf("new -d with devbox down: %q %v", out, err)
	}
	if _, err := os.Stat(r.localSck); err == nil {
		t.Error("fell back to a local daemon")
	}
	if strings.Contains(sessions(r.srv), "nope") {
		t.Error("session made while unreachable")
	}
}

// From a remote session, new_session_host = "local" starts the local daemon
// when it is needed, makes the session there and switches to it.
func TestSwitchRemoteToLocalStartsDaemon(t *testing.T) {
	r := newRemoteRigWith(t, `gtmux.hosts{ { name = "devbox" } }
gtmux.options.new_session_host = "local"
gtmux.bind("S", function() gtmux.run_command("new-session -s fresh") end)
`, "")
	t.Cleanup(func() { r.srv.RunEnv(r.env, "kill-server") })
	c := r.attach(t, "devbox:default")
	c.WaitForStatus("default")
	if _, err := os.Stat(r.localSck); err == nil {
		t.Fatal("setup: a local daemon is already running")
	}
	c.Prefix("S")
	waitSwitch(c, "fresh")
	if out, err := r.srv.RunEnv(r.env, "ls"); err != nil || !strings.Contains(out, "fresh") {
		t.Errorf("local ls: %q %v", out, err)
	}
	if strings.Contains(sessions(r.srv), "fresh") {
		t.Errorf("made on the remote: %q", sessions(r.srv))
	}
}
