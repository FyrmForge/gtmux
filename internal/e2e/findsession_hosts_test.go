//go:build e2e

package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/gtmux/internal/config"
	"github.com/FyrmForge/gtmux/internal/harness"
)

// openFinder opens prefix+s until want is listed: the other machines are
// merged in when it opens, so one opened before their feed is up lacks them.
func openFinder(t *testing.T, c *harness.Client, want string) {
	t.Helper()
	for i := 0; i < 40; i++ {
		c.Prefix("s")
		c.WaitForText("❯")
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if strings.Contains(c.Screen().String(), want) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		c.Key(0x1b)
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("finder never listed %q:\n%s", want, c.Screen().String())
}

// prefix+s lists the other machine's sessions as machine:session; filtering by
// the machine name, its screen shows in the preview, Enter lands there, and
// from there this computer's sessions are listed the same way.
func TestFindSessionAcrossMachines(t *testing.T) {
	p := newPair(t, "", "")
	c := p.local

	openFinder(t, c, "devbox:api")
	c.Type("devbox:api")
	c.WaitFor(func(s *harness.Screen) bool {
		txt := s.String()
		return strings.Contains(txt, "SET-remote") && !strings.Contains(txt, "SET-local")
	})
	c.Key('\r')
	waitSwitch(c, "api")
	at(t, c, "remote")

	host := config.Hostname()
	openFinder(t, c, host+":api")
	c.Type(host + ":api")
	c.WaitFor(func(s *harness.Screen) bool { return strings.Contains(s.String(), "SET-local") })
	c.Key('\r')
	at(t, c, "local")
}
