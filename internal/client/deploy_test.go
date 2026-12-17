package client

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGoTarget(t *testing.T) {
	for uname, want := range map[string][2]string{
		"Linux x86_64":   {"linux", "amd64"},
		"Linux aarch64":  {"linux", "arm64"},
		"Darwin arm64":   {"darwin", "arm64"},
		"Darwin x86_64":  {"darwin", "amd64"},
		"FreeBSD amd64":  {"freebsd", "amd64"},
		"Linux armv7l":   {"linux", "arm"},
		"Linux i686":     {"linux", "386"},
		"Linux riscv64":  {"linux", "riscv64"},
		"nonsense":       {"", ""},
		"Linux x86_64 x": {"", ""},
	} {
		if os, arch := goTarget(uname); os != want[0] || arch != want[1] {
			t.Errorf("%q: got %s/%s, want %s/%s", uname, os, arch, want[0], want[1])
		}
	}
}

// shq must hand any path to the remote script unchanged.
func TestShq(t *testing.T) {
	for _, s := range []string{"plain", "a b", "it's", "$HOME", "a;b", "x'y'z", "tab\there", `"q"`} {
		out, err := exec.Command("sh", "-c", "printf %s "+shq(s)).Output()
		if err != nil || string(out) != s {
			t.Errorf("%q came back as %q (%v)", s, out, err)
		}
	}
}

// The login shell may be fish: the scripts ride in single quotes, so they may
// hold none, and no backslash (fish reads those inside single quotes).
func TestRemoteScriptsQuoting(t *testing.T) {
	for name, s := range map[string]string{
		"plan": planScript, "upload": uploadScript, "install": installScript, "upgrade": upgradeScript,
	} {
		if strings.ContainsAny(s, "'\\") {
			t.Errorf("%s script has a single quote or backslash", name)
		}
		if strings.Contains(s, "sudo") {
			t.Errorf("%s script uses sudo", name)
		}
	}
	if !strings.Contains(planScript, remotePath) || !strings.Contains(remoteCmd, remotePath) {
		t.Error("the proxy command and the deploy script must share one PATH string")
	}
}

// A local daemon from before the feed existed hangs up on Watch: the feed says
// to upgrade instead of "no server running".
func TestFeedLocalOldDaemon(t *testing.T) {
	fastFeeds(t)
	dir, err := os.MkdirTemp("", "gt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("GTMUX_SOCK", filepath.Join(dir, "s"))
	ln, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { // reads the request, understands nothing, hangs up
				buf := make([]byte, 4096)
				c.Read(buf)
				c.Close()
			}()
		}
	}()
	fs := newFeeds(dial, nil, nil)
	defer fs.close()
	hosts := []machine{devbox}
	fs.reconcile(hosts, machine{})
	waitFor(t, "the local reason", func() bool {
		h, ok := hostByName(fs, hosts, machine{}, "local")
		return ok && h.Status == statusVersion && strings.Contains(h.Reason, "gtmux upgrade")
	})
}
