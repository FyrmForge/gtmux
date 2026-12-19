//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/gtmux/internal/config"
	"github.com/FyrmForge/gtmux/internal/emu"
	"github.com/FyrmForge/gtmux/internal/harness"
)

// sidebarLua is the sidebar over the pair rig's machines plus three more that
// are in other states: gpu needs a login, cold can be gated off, noinst has no
// gtmux. Prefix+O puts the cursor in the dock.
const sidebarLua = `
require("gtmux.sidebar"){ size = 25, min_cols = 0 }
gtmux.hosts{ { name = "gpu" }, { name = "cold" }, { name = "noinst" } }
gtmux.bind("O", function() gtmux.focus_dock("sidebar") end)
`

// hostSSH is a fake ssh that tells machines apart by name. gpu behaves as the
// rig's login file says, cold is refused while the gate file exists, noinst
// has no gtmux, everything else is the remote server.
func hostSSH(t *testing.T, r *remoteRig) {
	t.Helper()
	script := "#!/bin/sh\n" +
		"for a; do host=$last; last=$a; done\n" +
		"case \"$host\" in\n" +
		"  noinst) echo 'sh: gtmux: not found' >&2; exit 127;;\n" +
		"  cold) [ -e " + r.gate + " ] && { echo 'ssh: connect to host cold port 22: Connection refused' >&2; exit 255; };;\n" +
		"  gpu) if [ -e " + r.login + " ]; then\n" +
		"         case \" $* \" in *\" BatchMode=yes \"*) echo 'Permission denied (publickey).' >&2; exit 255;; esac\n" +
		"         rm -f " + r.login + "\n" +
		"       fi;;\n" +
		"esac\n" +
		"echo $$ >> " + r.pidFile + "\n" +
		"export GTMUX_SOCK=" + r.srv.Sock() + " XDG_CONFIG_HOME=" + r.srv.ConfigDir() + " PATH=" + filepath.Dir(r.srv.Bin()) + ":$PATH\n" +
		"eval \"exec $last\"\n"
	if err := os.WriteFile(r.ssh, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
}

// sidebarPair starts the rig with gpu needing a login and/or cold refused from
// the first dial: the client dials at once, so the files must exist before it.
func sidebarPair(t *testing.T, login, gate bool) *pairRig {
	t.Helper()
	return newPairWith(t, sidebarLua, "", func(r *remoteRig) {
		hostSSH(t, r)
		for file, on := range map[string]bool{r.login: login, r.gate: gate} {
			if on {
				if err := os.WriteFile(file, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}

// dock is the sidebar's 25 columns as text.
func dock(c *harness.Client) string {
	var out []string
	s := c.Screen()
	for r := 0; r < 24; r++ {
		row := []rune(string(s.Row(r)))
		if len(row) > 25 {
			row = row[:25]
		}
		out = append(out, string(row))
	}
	return strings.Join(out, "\n")
}

func waitDock(c *harness.Client, want ...string) {
	c.WaitForUntil(20*time.Second, func(s *harness.Screen) bool {
		d := dock(c)
		for _, w := range want {
			if !strings.Contains(d, w) {
				return false
			}
		}
		return true
	})
}

// openDock focuses the dock and waits until it has the keys: its frame goes
// green. Keys sent earlier would land in the pane.
func openDock(c *harness.Client) {
	c.Prefix("O")
	c.WaitForUntil(5*time.Second, func(s *harness.Screen) bool { return s.Cell(0, 0).FG == emu.Green })
}

// walkTo moves the dock's cursor down to the row that is want.
func walkTo(t *testing.T, c *harness.Client, want string) {
	t.Helper()
	for i := 0; i < 30; i++ {
		c.Type("k")
	}
	time.Sleep(200 * time.Millisecond)
	for i := 0; i < 30; i++ {
		s := c.Screen()
		for row := 0; row < 24; row++ {
			col := s.Col(row, '>')
			line := []rune(s.Row(row).String())
			if (col == 1 || col == 2) && s.Cell(row, col).FG == emu.Green &&
				strings.Contains(string(line[:min(25, len(line))]), want) {
				return
			}
		}
		c.Type("j")
		time.Sleep(60 * time.Millisecond)
	}
	t.Fatalf("cursor never reached %q:\n%s", want, dock(c))
}

// All three states at once, as a user sees them, and a header or session of
// another machine reached with the keyboard.
func TestSidebarMachinesRenderAndEnterRemoteSession(t *testing.T) {
	p := sidebarPair(t, true, true)
	c := p.local
	waitDock(c, config.Hostname(), "devbox", "gpu", "login needed", "cold", "offline", "noinst", "not installed")
	t.Logf("sidebar with four machines in different states:\n%s", dock(c))
	// Both machines have a session called api: the second one is the remote's.
	openDock(c)
	walkTo(t, c, "devbox")
	c.Type("j") // devbox's first session, api
	c.Key('\r')
	waitSwitch(c, "api")
	at(t, c, "remote")
}

func TestSidebarHeaderOnline(t *testing.T) {
	p := sidebarPair(t, false, false)
	c := p.local
	waitDock(c, "devbox")
	// Never been there: its first session. Then back, and again: the last one used.
	openDock(c)
	walkTo(t, c, "devbox")
	c.Key('\r')
	waitSwitch(c, "api")
	at(t, c, "remote")
	c.Prefix("E") // devbox's own default session
	waitSwitch(c, "default")
	c.Prefix("L") // back to the local api
	at(t, c, "local")
	openDock(c)
	walkTo(t, c, "devbox")
	c.Key('\r')
	waitSwitch(c, "default") // last used there survived the machine switches
	c.TypeLine(`echo "is-[$WHERE]-hdr"`)
	c.WaitForText("is-[]-hdr")
	// On the machine you are on: the most recent other session.
	openDock(c)
	walkTo(t, c, "devbox")
	c.Key('\r')
	waitSwitch(c, "api")
}

func TestSidebarHeaderLoginNeededHandsOver(t *testing.T) {
	p := sidebarPair(t, true, false)
	c := p.local
	waitDock(c, "gpu", "login needed")
	openDock(c)
	walkTo(t, c, "gpu")
	c.Key('\r')          // restores the terminal and execs `attach gpu: --return ...`
	waitSwitch(c, "api") // two sessions there: the first by name
	if _, err := os.Stat(p.login); err == nil {
		t.Fatal("the interactive login never ran")
	}
	at(t, c, "remote")
	c.Prefix("L")
	at(t, c, "local")
}

func TestSidebarHeaderOfflineRetriesAndSaysWhy(t *testing.T) {
	p := sidebarPair(t, false, true)
	c := p.local
	waitDock(c, "cold", "offline")
	openDock(c)
	walkTo(t, c, "cold")
	c.Key('\r')
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return s.Status().Has("cold") && s.Status().Has("Connection refused") })
	// The machine comes back: Enter now, no waiting out the backoff.
	os.Remove(p.gate)
	c.Key('\r')
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool {
		return strings.Contains(dock(c), "cold") && !strings.Contains(dock(c), "offline")
	})
}

// Not installed: the terminal is handed over, the attach fails there and Enter
// comes back to where the client was.
func TestSidebarHeaderNotInstalledGoesBack(t *testing.T) {
	p := sidebarPair(t, false, false)
	c := p.local
	c.Resize(80, 30) // Leave room for the final host’s status below four expanded hosts.
	waitDock(c, "noinst", "not installed")
	openDock(c)
	walkTo(t, c, "noinst")
	c.Key('\r')
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return strings.Contains(s.String(), "press Enter") })
	c.Key('\r')
	c.WaitForStatus("default") // --return names the session it left
	c.TypeLine("echo back-$((6*7))")
	c.WaitForText("back-42")
}

// attach NAME: with --return after a sign-in: the only session, else the
// first, and a new one when there is none.
func TestAttachReturnEmptyNamePicks(t *testing.T) {
	r := newRemoteRig(t)
	c := r.srv.SpawnTTYEnv(80, 24, r.env, "attach", "devbox:", "--return", "local:nothing")
	c.WaitForStatus("default") // the only one
	r.srv.Run("new", "-d", "aaa")
	c2 := r.srv.SpawnTTYEnv(80, 24, r.env, "attach", "devbox:", "--return", "local:nothing")
	c2.WaitForStatus("aaa") // two now: the first by name
}

func TestAttachReturnEmptyNameCreatesWhenNone(t *testing.T) {
	r := newRemoteRig(t)
	r.srv.Run("kill", "default")                   // the last session: the server goes, and the proxy starts it empty
	t.Cleanup(func() { r.srv.Run("kill-server") }) // the proxy's server is not a child of this test
	c := r.srv.SpawnTTYEnv(80, 24, r.env, "attach", "devbox:", "--return", "local:nothing")
	c.WaitForStatus("0") // the server's own name for a new session
	c.TypeLine("echo made-$((6*7))")
	c.WaitForText("made-42")
}
