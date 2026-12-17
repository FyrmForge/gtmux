//go:build e2e

package e2e

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/gtmux/internal/harness"
	"github.com/FyrmForge/gtmux/internal/proto"
)

// deployRig is a fake "devbox": ssh is a script that runs the remote command
// with its own HOME, PATH and GTMUX_SOCK under a temp directory, so a deploy
// can only ever resolve and write paths in there. The client under test has no
// local daemon.
type deployRig struct {
	t      *testing.T
	h      *harness.Client // only for the built binary
	root   string
	home   string
	sock   string
	ssh    string
	env    []string // for the client under test
	remote string   // home/.local/bin/gtmux
}

var realGtmux = filepath.Join(os.Getenv("HOME"), "go", "bin", "gtmux")

func fileSum(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func newDeployRig(t *testing.T, homeName string) *deployRig {
	t.Helper()
	// The user's real binary must be untouched whatever happens here.
	before := fileSum(realGtmux)
	t.Cleanup(func() {
		if after := fileSum(realGtmux); after != before {
			t.Errorf("the real %s changed during the test", realGtmux)
		}
	})
	root, err := os.MkdirTemp("", "gd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			b, _ := os.ReadFile(filepath.Join(root, "cmds"))
			t.Logf("remote commands:\n%s", b)
		}
		filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				os.Chmod(p, 0755)
			}
			return nil
		})
		os.RemoveAll(root)
	})
	r := &deployRig{t: t, h: harness.Start(t), root: root, home: filepath.Join(root, homeName), sock: filepath.Join(root, "sock")}
	r.remote = filepath.Join(r.home, ".local", "bin", "gtmux")
	if err := os.MkdirAll(filepath.Join(root, "fakebin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.home, 0755); err != nil {
		t.Fatal(err)
	}
	clientHome := filepath.Join(root, "clienthome")
	os.MkdirAll(clientHome, 0755)

	// Nothing on the remote PATH may resolve the user's gtmux.
	if out, _ := exec.Command("env", "PATH=/usr/bin:/bin", "sh", "-c", "command -v gtmux").Output(); len(out) > 0 {
		t.Fatalf("a gtmux is on /usr/bin:/bin: %s", out)
	}
	wrap := func(name, body string) {
		if err := os.WriteFile(filepath.Join(root, "fakebin", name), []byte("#!/bin/sh\n"+body), 0755); err != nil {
			t.Fatal(err)
		}
	}
	wrap("uname", "if [ -e "+root+"/uname ]; then cat "+root+"/uname; else exec /usr/bin/uname \"$@\"; fi\n")
	wrap("chmod", "/usr/bin/chmod \"$@\" || exit $?\nif [ -e "+root+"/nostart ]; then printf junk > \"$2\"; fi\nexit 0\n")

	script := "#!/bin/sh\n" +
		"for a; do last=$a; done\n" +
		"printf '%s\\n' \"$last\" >> " + root + "/cmds\n" +
		// The guard: every quoted absolute path in the command lies in the test dir.
		"bad=$(printf '%s\\n' \"$last\" | grep -o \"'/[^']*'\" | grep -v \"^'" + root + "\")\n" +
		"[ -z \"$bad\" ] || { echo \"guard: path outside the test dir: $bad\" >&2; exit 99; }\n" +
		"export HOME='" + r.home + "' PATH=" + root + "/fakebin:/usr/bin:/bin GTMUX_SOCK=" + r.sock + " SHELL=/bin/sh XDG_CONFIG_HOME=" + root + "/cfg\n" +
		"if [ -e " + root + "/cut ]; then case \"$last\" in *\"cat >\"*)\n" +
		"  head -c 4096 | eval \"$last\"; [ \"$(cat " + root + "/cut)\" = die ] && exit 255; exit 0;; esac; fi\n" +
		"echo 'Last login: noise'\n" +
		"eval \"exec $last\"\n"
	r.ssh = filepath.Join(root, "ssh")
	if err := os.WriteFile(r.ssh, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	r.env = []string{"HOME=" + clientHome, "GTMUX_SOCK=" + filepath.Join(root, "local"), "GTMUX_SSH=" + r.ssh}

	// Stop whatever server the remote side started, by its own isolated socket.
	t.Cleanup(func() {
		if _, err := os.Stat(r.sock); err == nil {
			cmd := exec.Command(r.h.Bin(), "kill-server")
			cmd.Env = append(os.Environ(), "GTMUX_SOCK="+r.sock, "HOME="+r.home)
			cmd.Run()
		}
	})
	return r
}

func (r *deployRig) flag(name, body string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.root, name), []byte(body), 0644); err != nil {
		r.t.Fatal(err)
	}
}

// install puts content (a script or a binary) at path, mode 755.
func (r *deployRig) install(path string, content []byte) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0755); err != nil {
		r.t.Fatal(err)
	}
}

// old is a gtmux that has no proxy command.
const oldScript = "#!/bin/sh\necho 'unknown command \"proxy\"' >&2\nexit 1\n"

func (r *deployRig) run(args ...string) (string, error) { return r.h.RunEnv(r.env, args...) }

func (r *deployRig) tty(args ...string) *harness.Client {
	return r.h.SpawnTTYEnv(240, 24, r.env, args[0], args[1], args[2:]...)
}

// noTemp fails if a deploy temp file is left next to path.
func (r *deployRig) noTemp(path string) {
	r.t.Helper()
	if m, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".gtmux-deploy-*")); len(m) > 0 {
		r.t.Errorf("temp file left behind: %v", m)
	}
}

// remoteEnv is the environment of the remote machine, for running its gtmux directly.
func (r *deployRig) remoteEnv() []string {
	return append(os.Environ(), "HOME="+r.home, "SHELL=/bin/sh", "GTMUX_SOCK="+r.sock, "XDG_CONFIG_HOME="+filepath.Join(r.root, "cfg"))
}

func (r *deployRig) onRemote(bin string, args ...string) string {
	r.t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = r.remoteEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("%s %v: %v\n%s", bin, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// shellPid asks the shell in session's pane for its pid, through the remote's
// own (current) gtmux.
func (r *deployRig) shellPid(session, name string) string {
	r.t.Helper()
	file := filepath.Join(r.root, name)
	r.onRemote(r.remote, "run", session, "send-keys", "echo $$ > "+file, "Enter")
	for i := 0; i < 100; i++ {
		if b, _ := os.ReadFile(file); strings.HasSuffix(string(b), "\n") {
			return strings.TrimSpace(string(b))
		}
		time.Sleep(50 * time.Millisecond)
	}
	r.t.Fatalf("no pid in %s", file)
	return ""
}

// variant builds gtmux with a different wire version: an "older" or "newer" one.
func variant(t *testing.T, version int) []byte {
	t.Helper()
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(filepath.Dir(strings.TrimSpace(string(out))), "internal", "proto", "proto.go")
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	mod := strings.Replace(string(b), "const Version = 1", fmt.Sprintf("const Version = %d", version), 1)
	if mod == string(b) {
		t.Fatal("proto.Version not found")
	}
	dir := t.TempDir()
	modPath := filepath.Join(dir, "proto.go")
	os.WriteFile(modPath, []byte(mod), 0644)
	ov, _ := json.Marshal(map[string]map[string]string{"Replace": {src: modPath}})
	os.WriteFile(filepath.Join(dir, "overlay.json"), ov, 0644)
	bin := filepath.Join(dir, "gtmux")
	if o, err := exec.Command("go", "build", "-overlay", filepath.Join(dir, "overlay.json"), "-o", bin, "github.com/FyrmForge/gtmux/cmd/gtmux").CombinedOutput(); err != nil {
		t.Fatalf("build variant: %v\n%s", err, o)
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func thisBinary(t *testing.T, r *deployRig) []byte {
	b, err := os.ReadFile(r.h.Bin())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDeployMissingYesAttached(t *testing.T) {
	r := newDeployRig(t, "home")
	c := r.tty("new", "devbox:work")
	c.WaitForText("gtmux isn't on devbox. Install it to " + r.remote + "? [y/N]")
	c.TypeLine("y")
	c.WaitForStatus("work")
	c.TypeLine("echo REMOTE-$((6*7))")
	c.WaitForText("REMOTE-42")
	if !bytes.Equal(thisBinary(t, r), mustRead(t, r.remote)) {
		t.Error("the installed binary is not this one")
	}
	if fi, _ := os.Stat(r.remote); fi.Mode().Perm() != 0755 {
		t.Errorf("mode %v", fi.Mode())
	}
	r.noTemp(r.remote)
	if _, err := os.Stat(r.env[1][len("GTMUX_SOCK="):]); err == nil {
		t.Error("a local daemon was started")
	}
}

func mustRead(t *testing.T, p string) []byte {
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDeployMissingNo(t *testing.T) {
	r := newDeployRig(t, "home")
	c := r.tty("new", "devbox:work")
	c.WaitForText("[y/N]")
	c.TypeLine("")
	code, ok := c.WaitExit(10 * time.Second)
	if !ok || code == 0 {
		t.Fatalf("exit: ok=%v code=%d", ok, code)
	}
	c.WaitForText("nothing was changed. To do it later, run: gtmux deploy devbox")
	if _, err := os.Stat(r.remote); err == nil {
		t.Error("a binary was installed after no")
	}
}

func TestDeployOlderKeepsSessions(t *testing.T) {
	r := newDeployRig(t, "home")
	old := variant(t, 0)
	r.install(r.remote, old)
	r.onRemote(r.remote, "new", "-d", "keep")
	pid := r.shellPid("keep", "pid1")

	c := r.tty("ls", "devbox:")
	c.WaitForText("gtmux on devbox is older than this one. Replace " + r.remote + " with this version? Running sessions are kept. [y/N]")
	c.TypeLine("y")
	c.WaitForText("keep: 1 windows")
	if !bytes.Equal(thisBinary(t, r), mustRead(t, r.remote)) {
		t.Error("the binary was not replaced")
	}
	r.noTemp(r.remote)
	if got := r.shellPid("keep", "pid2"); got != pid {
		t.Errorf("the pane process changed: %s -> %s", pid, got)
	}
}

func TestDeployNewerNoOffer(t *testing.T) {
	r := newDeployRig(t, "home")
	newer := variant(t, 2)
	r.install(r.remote, newer)
	c := r.tty("ls", "devbox:")
	c.WaitForText("newer than this one")
	c.WaitForText("Update gtmux on this machine")
	if code, ok := c.WaitExit(10 * time.Second); !ok || code == 0 {
		t.Fatalf("exit: ok=%v code=%d", ok, code)
	}
	if strings.Contains(c.Screen().String(), "[y/N]") {
		t.Error("asked about a downgrade")
	}
	if !bytes.Equal(newer, mustRead(t, r.remote)) {
		t.Error("the newer binary was touched")
	}
	if out, err := r.run("deploy", "devbox"); err == nil || !strings.Contains(out, "newer than this one") {
		t.Errorf("deploy over a newer remote: %q, %v", out, err)
	}
	if !bytes.Equal(newer, mustRead(t, r.remote)) {
		t.Error("deploy touched the newer binary")
	}
}

func TestDeployWrongCPU(t *testing.T) {
	r := newDeployRig(t, "home")
	r.flag("uname", "Linux riscv64\n")
	out, err := r.run("deploy", "devbox")
	if err == nil || !strings.Contains(out, "nothing was copied") || !strings.Contains(out, "by hand") {
		t.Fatalf("got %q, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(r.home, ".local")); err == nil {
		t.Error("something was created on a machine of the wrong kind")
	}
	// Through the offer: the reason comes instead of the question.
	c := r.tty("new", "devbox:work")
	c.WaitForText("nothing was copied")
	if strings.Contains(c.Screen().String(), "[y/N]") {
		t.Error("asked to install on a machine of the wrong kind")
	}
}

func TestDeployCutOffKeepsOldBinary(t *testing.T) {
	for _, mode := range []string{"die", "short"} {
		t.Run(mode, func(t *testing.T) {
			r := newDeployRig(t, "home")
			r.install(r.remote, []byte(oldScript))
			r.flag("cut", mode)
			out, err := r.run("deploy", "devbox")
			if err == nil {
				t.Fatalf("a cut copy succeeded: %s", out)
			}
			if got := string(mustRead(t, r.remote)); got != oldScript {
				t.Errorf("old binary changed: %q", got)
			}
			r.noTemp(r.remote)
			if !strings.Contains(out, "not touched") {
				t.Errorf("message: %q", out)
			}
		})
	}
}

func TestDeployTempBinaryDoesNotStart(t *testing.T) {
	r := newDeployRig(t, "home")
	r.install(r.remote, []byte(oldScript))
	r.flag("nostart", "")
	out, err := r.run("deploy", "devbox")
	if err == nil || !strings.Contains(out, "does not start there") {
		t.Fatalf("got %q, %v", out, err)
	}
	if got := string(mustRead(t, r.remote)); got != oldScript {
		t.Errorf("old binary changed: %q", got)
	}
	r.noTemp(r.remote)
}

func TestDeployUnwritableAndSymlink(t *testing.T) {
	r := newDeployRig(t, "home")
	ro := filepath.Join(r.home, "go", "bin", "gtmux")
	r.install(ro, []byte(oldScript))
	os.Chmod(filepath.Dir(ro), 0555)
	out, err := r.run("deploy", "devbox")
	if err == nil || !strings.Contains(out, "is not writable") || !strings.Contains(out, "never uses sudo") {
		t.Fatalf("unwritable: %q, %v", out, err)
	}
	if got := string(mustRead(t, ro)); got != oldScript {
		t.Errorf("read-only binary changed: %q", got)
	}
	os.Chmod(filepath.Dir(ro), 0755)

	// A symlink earlier on the PATH is explained, not followed.
	if err := os.MkdirAll(filepath.Dir(r.remote), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ro, r.remote); err != nil {
		t.Fatal(err)
	}
	out, err = r.run("deploy", "devbox")
	if err == nil || !strings.Contains(out, "is a symlink to") {
		t.Fatalf("symlink: %q, %v", out, err)
	}
	if got := string(mustRead(t, ro)); got != oldScript {
		t.Errorf("symlink target changed: %q", got)
	}
}

func TestDeployNotATerminal(t *testing.T) {
	r := newDeployRig(t, "home")
	out, err := r.run("ls", "devbox:")
	if err == nil || !strings.Contains(out, "gtmux deploy devbox") || strings.Contains(out, "[y/N]") {
		t.Fatalf("ls: %q, %v", out, err)
	}
	if _, err := os.Stat(r.remote); err == nil {
		t.Error("installed without asking")
	}
	// has-session is silent even on a terminal, and never asks.
	c := r.tty("has-session", "devbox:x")
	if code, ok := c.WaitExit(10 * time.Second); !ok || code == 0 {
		t.Fatalf("has-session: ok=%v code=%d", ok, code)
	}
	if s := strings.TrimSpace(c.Screen().String()); s != "" {
		t.Errorf("has-session printed %q", s)
	}
}

func TestDeployHomeWithSpace(t *testing.T) {
	r := newDeployRig(t, "my home")
	out, err := r.run("deploy", "devbox:")
	if err != nil {
		t.Fatalf("deploy: %q, %v", out, err)
	}
	if !strings.Contains(out, "workspaces need a server.lua") {
		t.Errorf("output lacks the server.lua note: %q", out)
	}
	if !bytes.Equal(thisBinary(t, r), mustRead(t, r.remote)) {
		t.Error("not installed in the home with a space")
	}
	r.noTemp(r.remote)
	if out, err := r.run("ls", "devbox:"); err != nil || !strings.Contains(out, "no sessions") {
		t.Errorf("ls after deploy: %q, %v", out, err)
	}
	// A second deploy has nothing to do.
	if out, err := r.run("deploy", "devbox"); err != nil || !strings.Contains(out, "already has this gtmux") {
		t.Errorf("second deploy: %q, %v", out, err)
	}
}

// An old daemon under the new binary: it hangs up on the version question, so
// the proxy reports "older" and the offer restarts the server, no copy.
func TestDeployOldDaemonNewBinary(t *testing.T) {
	r := newDeployRig(t, "home")
	data := thisBinary(t, r)
	r.install(r.remote, data)

	ln, err := net.Listen("unix", r.sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var srv *exec.Cmd
	upgraded := make(chan struct{})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				var m proto.ClientMsg
				gob.NewDecoder(conn).Decode(&m)
				if m.Upgrade == nil {
					conn.Close() // what a daemon that does not know the message does
					return
				}
				gob.NewEncoder(conn).Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: true}})
				conn.Close()
				ln.Close()
				os.Remove(r.sock)
				cmd := exec.Command(r.remote, "server")
				cmd.Env = r.remoteEnv()
				mu.Lock()
				if cmd.Start() == nil {
					srv = cmd
				}
				mu.Unlock()
				close(upgraded)
			}()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		if srv != nil {
			srv.Process.Kill()
			srv.Wait()
		}
	})

	c := r.tty("ls", "devbox:")
	c.WaitForText("The gtmux server running on devbox is older than the gtmux installed there. Restart it into the installed one with `gtmux upgrade`? Running sessions are kept. [y/N]")
	c.TypeLine("y")
	c.WaitForText("no sessions")
	select {
	case <-upgraded:
	case <-time.After(5 * time.Second):
		t.Error("the old server was never asked to upgrade")
	}
	if !bytes.Equal(data, mustRead(t, r.remote)) {
		t.Error("the binary was copied although it was current")
	}
	if strings.Contains(string(mustRead(t, filepath.Join(r.root, "cmds"))), "cat >") {
		t.Error("an upload was attempted")
	}
}

// The sidebar's "not installed" header execs `attach <machine>: --return <here>`.
func TestDeployFromReturnPath(t *testing.T) {
	r := newDeployRig(t, "home")
	c := r.tty("attach", "devbox:", "--return", "local:default")
	c.WaitForText("gtmux isn't on devbox. Install it to " + r.remote + "? [y/N]")
	c.TypeLine("n")
	c.WaitForText("press Enter to go back to local:default")
	if _, err := os.Stat(r.remote); err == nil {
		t.Error("installed after no")
	}

	c = r.tty("attach", "devbox:", "--return", "local:default")
	c.WaitForText("[y/N]")
	c.TypeLine("y")
	c.WaitForStatus("1 sh") // landed in a session on the remote
	if !bytes.Equal(thisBinary(t, r), mustRead(t, r.remote)) {
		t.Error("not installed after yes")
	}
}
