//go:build e2e

package e2e

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/FyrmForge/gtmux/internal/harness"
)

// feedLua draws gtmux.hosts() one line per machine ("H:name:status:sessions"),
// and has a focusable dock whose keys ask for previews on both machines.
const feedLua = `
gtmux.widget{ dock = "top", size = 3, interval = 1, draw = function(c)
  for i, h in ipairs(gtmux.hosts()) do
    local names = {}
    for _, s in ipairs(h.sessions) do names[#names + 1] = s.name end
    c:text(0, i - 1, "H:" .. h.name .. ":" .. h.status .. ":" .. table.concat(names, ","))
  end
end }
gtmux.widget{ dock = "bottom", size = 1, name = "pv", focus = "bind",
  component = function(props, ui) ui:text(0, 0, "PV") end,
  on_key = function(key, ui)
    if key == "1" then gtmux.preview("devbox:api:%2")
    elseif key == "2" then gtmux.preview("local:api:%2")
    else ui:close() end
  end }
gtmux.bind("V", function() gtmux.focus_dock("pv") end)
`

func hostLine(c *harness.Client, name string) string {
	for _, ln := range strings.Split(c.Screen().String(), "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "H:"+name+":") {
			return strings.TrimSpace(ln)
		}
	}
	return ""
}

func waitHost(c *harness.Client, name, want string) {
	c.WaitForUntil(20*time.Second, func(s *harness.Screen) bool {
		return strings.HasPrefix(hostLine(c, name), "H:"+name+":"+want)
	})
}

func alive(pid string) bool {
	n, err := strconv.Atoi(pid)
	if err != nil {
		return false
	}
	return syscall.Kill(n, 0) == nil
}

func TestFeedShowsRemoteSessions(t *testing.T) {
	p := newPair(t, feedLua, "")
	c := p.local
	waitHost(c, "local", "online:api,default") // its own sessions, not the remote's
	waitHost(c, "devbox", "online:api,default")

	// A session made on the remote appears, and disappears when killed.
	p.srv.Run("new", "-d", "fresh")
	waitHost(c, "devbox", "online:api,default,fresh")
	p.srv.Run("kill", "fresh")
	waitHost(c, "devbox", "online:api,default")

	// ssh dies and new ones are refused: the machine stays listed, offline, empty.
	if err := os.WriteFile(p.gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, pid := range p.pids(t) {
		syscall.Kill(atoi(pid), syscall.SIGKILL)
	}
	waitHost(c, "devbox", "offline:")
	if got := hostLine(c, "devbox"); got != "H:devbox:offline:" {
		t.Errorf("offline line = %q, want its name and no sessions", got)
	}
	// And it comes back by itself, with the session that appeared meanwhile.
	p.srv.Run("new", "-d", "later")
	os.Remove(p.gate)
	waitHost(c, "devbox", "online:api,default,later")
	// The local machine was never disturbed.
	if got := hostLine(c, "local"); !strings.HasPrefix(got, "H:local:online:") {
		t.Errorf("local line = %q", got)
	}
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

func TestFeedRemotePreview(t *testing.T) {
	p := newPair(t, feedLua, "")
	c := p.local
	waitHost(c, "devbox", "online:api")
	c.Prefix("V") // focus the dock
	c.WaitForUntil(5*time.Second, func(s *harness.Screen) bool { return s.Status().Has("DOCK") })
	c.Type("1") // devbox:api:%2
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return strings.Contains(s.String(), "SET-remote") })
	if strings.Contains(c.Screen().String(), "SET-local") {
		t.Fatal("the remote preview shows the local machine's pane")
	}
	// Same pane id on this machine: this one must come from the local daemon.
	c.Type("2")
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return strings.Contains(s.String(), "SET-local") })
	if strings.Contains(c.Screen().String(), "SET-remote") {
		t.Fatal("a stale remote reply painted over the local preview")
	}
	c.Type("x") // anything else closes the dock and ends the preview
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return !strings.Contains(s.String(), "SET-local") })
}

// Attached to a remote with no local daemon: the local watch must not start
// one, and nothing is left running after the client goes.
func TestFeedLocalNeverStartedAndNothingLeft(t *testing.T) {
	r := newRemoteRigWith(t, "gtmux.hosts{ { name = \"devbox\" } }\n"+feedLua, "")
	c := r.attach(t, "devbox:default")
	c.WaitForStatus("default")
	waitHost(c, "devbox", "online:default")
	waitHost(c, "local", "online:") // connected, no sessions
	time.Sleep(2500 * time.Millisecond)
	if _, err := os.Stat(r.localSck); err == nil {
		t.Fatal("the local watch started a local daemon")
	}
	pids := r.pids(t)
	if len(pids) < 2 { // the attach and the devbox watch
		t.Fatalf("ssh starts = %v, want the attach and one watch", pids)
	}
	c.Prefix("d")
	if code, ok := c.WaitExit(5 * time.Second); !ok || code != 0 {
		t.Fatalf("detach: exited=%v code=%d", ok, code)
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, pid := range pids {
		for alive(pid) && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if alive(pid) {
			t.Errorf("ssh process %s outlived the client", pid)
		}
	}
}

// `gtmux upgrade` execs the daemon: watch connections drop with the old image
// and the client redials onto the new one by itself.
func TestFeedSurvivesUpgrade(t *testing.T) {
	p := newPair(t, feedLua, "")
	c := p.local
	waitHost(c, "local", "online:api,default")
	if out := c.Run("upgrade"); strings.Contains(out, "error") {
		t.Fatalf("upgrade: %s", out)
	}
	p.local.Run("new", "-d", "after")
	waitHost(c, "local", "online:after,api,default")
	waitHost(c, "devbox", "online:api,default")
}
