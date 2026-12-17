package client

import (
	"bytes"
	"encoding/gob"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/gtmux/internal/proto"
)

// TestProxyOverFakeSSH runs the real binary: a daemon on socket B, a fake ssh
// (GTMUX_SSH) that evals the remote command with GTMUX_SOCK pointing at B, and
// the client dialing through it while its own socket A has no daemon. It lives
// here, not in internal/e2e, because the CLI cannot take a remote target yet.
func TestProxyOverFakeSSH(t *testing.T) {
	root, err := os.MkdirTemp("", "gp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	bin := filepath.Join(root, "bin", "gtmux")
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/FyrmForge/gtmux/cmd/gtmux").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	sockB := filepath.Join(root, "b")
	cfg := filepath.Join(root, "cfg")
	env := append(os.Environ(), "GTMUX_SOCK="+sockB, "XDG_CONFIG_HOME="+cfg)
	srv := exec.Command(bin, "server")
	srv.Env = env
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Process.Kill(); srv.Wait() })
	for i := 0; !probeSocket(sockB); i++ {
		if i > 100 {
			t.Fatal("server never came up")
		}
		time.Sleep(50 * time.Millisecond)
	}

	script := "for a; do last=$a; done\n" +
		"export GTMUX_SOCK=" + sockB + " XDG_CONFIG_HOME=" + cfg + " SSH_AUTH_SOCK=/remote/agent PATH=" + filepath.Dir(bin) + ":$PATH\n" +
		`echo "Last login: noise"` + "\n" +
		`eval "$last"`
	fakeSSH(t, script)
	t.Setenv("GTMUX_SOCK", filepath.Join(root, "a")) // the local socket: nothing listens

	if _, err := listSessions(machine{}); err == nil {
		t.Fatal("local socket should have no daemon")
	}

	// A one-shot request through the proxy.
	if _, err := oneShot(devbox, &proto.ClientMsg{NewSession: &proto.NewSessionRequest{Name: "viaproxy"}}); err != nil {
		t.Fatal(err)
	}
	sessions, err := listSessions(devbox)
	if err != nil || len(sessions) != 1 || sessions[0].Name != "viaproxy" {
		t.Fatalf("list through proxy: %+v, %v", sessions, err)
	}

	// An attach: the gob stream after ProxyEnv must decode on a fresh decoder.
	conn, err := dial(devbox)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	enc, dec := gob.NewEncoder(conn), gob.NewDecoder(conn)
	if err := enc.Encode(&proto.ClientMsg{Attach: &proto.Attach{Session: "viaproxy", Cols: 80, Rows: 24}}); err != nil {
		t.Fatal(err)
	}
	var got bool
	for i := 0; i < 20 && !got; i++ {
		var m proto.ServerMsg
		if err := dec.Decode(&m); err != nil {
			t.Fatal(err)
		}
		if m.Ack != nil && !m.Ack.Ok {
			t.Fatalf("attach refused: %s", m.Ack.Err)
		}
		got = m.Layout != nil
	}
	if !got {
		t.Fatal("no layout after attach")
	}
	// The remote environment, not ours, was used for update-environment.
	out, err := oneShot(devbox, &proto.ClientMsg{Command: &proto.CommandRequest{Session: "viaproxy", Args: []string{"show-environment", "SSH_AUTH_SOCK"}}})
	if err != nil || !strings.Contains(out.Out, "/remote/agent") {
		t.Errorf("show-environment: %+v, %v", out, err)
	}
	if err := enc.Encode(&proto.ClientMsg{Input: &proto.Input{Data: []byte("echo PROXY-OK\r")}}); err != nil {
		t.Fatal(err)
	}
	var screen bytes.Buffer
	for i := 0; i < 200 && !strings.Contains(screen.String(), "PROXY-OK"); i++ {
		var m proto.ServerMsg
		if err := dec.Decode(&m); err != nil {
			t.Fatal(err)
		}
		for _, pc := range m.PaneContent {
			for _, l := range pc.Lines {
				for _, g := range l {
					screen.WriteRune(g.Char)
				}
			}
		}
	}
	if !strings.Contains(screen.String(), "PROXY-OK") {
		t.Errorf("typed input never echoed through the proxy")
	}
}
