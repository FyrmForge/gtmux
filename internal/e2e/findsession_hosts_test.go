//go:build e2e

package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/gtmux/internal/config"
	"github.com/FyrmForge/gtmux/internal/harness"
)

// A slow feed must populate the already-open finder without reopening it.
func openFinder(t *testing.T, c *harness.Client, want string) {
	t.Helper()
	c.Prefix("s")
	c.WaitForText("❯")
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return strings.Contains(s.String(), want) })
}

// prefix+s lists the other machine's sessions as machine:session; filtering by
// the machine name, its screen shows in the preview, Enter lands there, and
// from there this computer's sessions are listed the same way.
func TestFindSessionAcrossMachines(t *testing.T) {
	p := newPair(t, "", "")
	c := p.local

	host := config.Hostname()
	checkOrder := func() {
		t.Helper()
		screen := c.Screen()
		var got []string
		for row := 0; row < 24; row++ {
			line := screen.Row(row).String()
			if !strings.Contains(line, "│") {
				continue
			}
			for _, label := range []string{host + ":api", "devbox:api"} {
				if strings.Contains(line, label) {
					got = append(got, label)
				}
			}
		}
		if strings.Join(got, ",") != host+":api,devbox:api" {
			t.Fatalf("expected local api before devbox api, got %v:\n%s", got, screen.String())
		}
	}
	openFinder(t, c, "devbox:api")
	checkOrder()
	p.srv.Run("new", "-d", "late")
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return strings.Contains(s.String(), "devbox:late") })
	c.Type("devbox:api")
	c.WaitFor(func(s *harness.Screen) bool {
		txt := s.String()
		return strings.Contains(txt, "SET-remote") && !strings.Contains(txt, "SET-local")
	})
	c.Key('\r')
	waitSwitch(c, "api")
	at(t, c, "remote")

	openFinder(t, c, host+":api")
	checkOrder()
	c.Type(host + ":api")
	c.WaitFor(func(s *harness.Screen) bool { return strings.Contains(s.String(), "SET-local") })
	c.Key('\r')
	at(t, c, "local")
}

func TestPickerChooseHostAndCreate(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	p, _ := workspaceRig(t)
	c := p.local
	openFinder(t, c, "devbox:api")
	c.Ctrl('g')
	c.WaitForText("find session · " + config.Hostname())
	c.Ctrl('g')
	c.WaitForText("find session · devbox")
	c.Ctrl('o')
	c.WaitForText("new session on devbox")
	c.TypeLine("from-finder")
	waitSwitch(c, "● from-finder")
	if !strings.Contains(sessions(p.srv), "from-finder") || strings.Contains(sessions(p.local), "from-finder") {
		t.Fatal("wrong server for new session")
	}

	// Viewing a remote session must not change the workspace picker's home.
	c.Prefix("P")
	c.WaitForText(config.Hostname() + " · workspace:")
	c.Ctrl('g')
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return strings.Contains(s.String(), "beta") })
	c.TypeLine("beta")
	waitSwitch(c, "work/beta")
	if !strings.Contains(sessions(p.srv), "work/beta") || strings.Contains(sessions(p.local), "work/beta") {
		t.Fatal("wrong server for workspace")
	}

	openFinder(t, c, config.Hostname()+":api")
	c.Ctrl('o')
	c.WaitForText("new session on " + config.Hostname())
	c.TypeLine("home-again")
	waitSwitch(c, "● home-again")
	if !strings.Contains(sessions(p.local), "home-again") || strings.Contains(sessions(p.srv), "home-again") {
		t.Fatal("new session did not default to client host")
	}
}

// A standalone picker has no attached compositor or feed connections.
func TestStandalonePickerChooseHost(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	p, _ := workspaceRig(t)
	c := p.local.SpawnTTY(100, 24, "ws", "")
	c.WaitForText(config.Hostname() + " · workspace:")
	c.Ctrl('g')
	c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return strings.Contains(s.String(), "beta") })
	c.TypeLine("beta")
	waitSwitch(c, "work/beta")
	if !strings.Contains(sessions(p.srv), "work/beta") || strings.Contains(sessions(p.local), "work/beta") {
		t.Fatal("standalone picker used the wrong workspace host")
	}
}
