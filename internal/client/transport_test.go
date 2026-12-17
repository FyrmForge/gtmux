package client

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/gtmux/internal/proto"
)

func TestSSHArgv(t *testing.T) {
	full := machine{
		Name:         "gpu",
		Host:         "10.0.0.5",
		User:         "darth",
		Port:         2222,
		Key:          "~/.ssh/k",
		ForwardAgent: true,
	}
	tests := []struct {
		name        string
		m           machine
		interactive bool
		want        []string
	}{
		{
			name: "background, all options, agent on",
			m:    full,
			want: []string{
				"-T", "-C",
				"-o", "ServerAliveInterval=5",
				"-o", "ServerAliveCountMax=3",
				"-o", "ConnectTimeout=5",
				"-o", "BatchMode=yes",
				"-o", "ControlMaster=auto",
				"-o", "ControlPersist=10m",
				"-o", "ControlPath=/s/%C",
				"-A",
				"-l", "darth",
				"-p", "2222",
				"-i", "~/.ssh/k",
				"--", "10.0.0.5", remoteCmd,
			},
		},
		{
			name:        "interactive, host from name, agent off",
			m:           machine{Name: "devbox"},
			interactive: true,
			want: []string{
				"-T", "-C",
				"-o", "ServerAliveInterval=5",
				"-o", "ServerAliveCountMax=3",
				"-o", "ConnectTimeout=5",
				"-o", "ControlMaster=auto",
				"-o", "ControlPersist=10m",
				"-o", "ControlPath=/s/%C",
				"-a",
				"--", "devbox", remoteCmd,
			},
		},
	}
	for _, tc := range tests {
		if got := sshArgv(tc.m, tc.interactive, "/s"); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
	long := sshArgv(machine{Name: "x"}, false, "/"+strings.Repeat("d", 90))
	for _, a := range long {
		if strings.HasPrefix(a, "Control") {
			t.Errorf("ControlPath too long for a unix socket but still passed: %q", long)
		}
	}
	if strings.Contains(remoteCmd, "'") != (strings.Count(remoteCmd, "'") == 2) {
		t.Errorf("remote command must be one single-quoted string: %s", remoteCmd)
	}
}

func TestReadHandshake(t *testing.T) {
	noise := strings.Repeat("motd line\n", 49)
	br := bufio.NewReader(strings.NewReader(noise + "gtmux-proto 1\nGOBDATA"))
	v, err := readHandshake(br)
	if err != nil || v != 1 {
		t.Fatalf("got %d, %v", v, err)
	}
	if rest, _ := br.Peek(7); string(rest) != "GOBDATA" {
		t.Errorf("bytes after the handshake were lost: %q", rest)
	}

	br = bufio.NewReader(strings.NewReader(strings.Repeat("x\n", 50) + "gtmux-proto 1\n"))
	if _, err := readHandshake(br); err == nil {
		t.Error("too much noise: want an error")
	}
	if _, err := readHandshake(bufio.NewReader(strings.NewReader("welcome\n"))); err == nil {
		t.Error("no handshake: want an error")
	}
	if v, err := readHandshake(bufio.NewReader(strings.NewReader("gtmux-proto 7\r\n"))); err != nil || v != 7 {
		t.Errorf("CRLF: got %d, %v", v, err)
	}
}

func TestClassify(t *testing.T) {
	var (
		login *LoginNeededError
		inst  *NotInstalledError
		ver   *VersionError
		off   *OfflineError
	)
	tests := []struct {
		name        string
		exit        int
		stderr      string
		interactive bool
		as          any
	}{
		{"not installed", 127, "", false, &inst},
		{"old remote", 1, "unknown command \"proxy\"\n\nUsage:\n", false, &ver},
		{"denied", 255, "x: Permission denied (publickey).\n", false, &login},
		{"host key", 255, "Host key verification failed.\n", false, &login},
		{"denied interactive", 255, "x: Permission denied (publickey).\n", true, &off},
		{"refused", 255, "ssh: connect to host x port 22: Connection refused\n", false, &off},
	}
	for _, tc := range tests {
		err := classify("x", tc.exit, tc.stderr, tc.interactive)
		if !errors.As(err, tc.as) {
			t.Errorf("%s: got %T %v", tc.name, err, err)
		}
	}
	var oe *OfflineError
	if err := classify("x", 255, "a\nConnection refused\n", false); !errors.As(err, &oe) || oe.Msg != "Connection refused" {
		t.Errorf("offline must carry the last stderr line: %v", err)
	}
	var ve *VersionError
	if err := classify("x", 1, "unknown command", false); !errors.As(err, &ve) || !ve.RemoteOlder {
		t.Errorf("old remote: %v", err)
	}
}

// fakeSSH installs a GTMUX_SSH script with the given body and points the
// socket dir at a temp dir.
func fakeSSH(t *testing.T, body string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "gt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	script := filepath.Join(dir, "ssh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GTMUX_SSH", script)
	t.Setenv("GTMUX_SOCK", filepath.Join(dir, "sock"))
}

var devbox = machine{Name: "devbox", Host: "devbox"}

func TestDialFailures(t *testing.T) {
	var (
		login *LoginNeededError
		inst  *NotInstalledError
		ver   *VersionError
		off   *OfflineError
	)
	tests := []struct {
		name string
		body string
		as   any
	}{
		{"not installed", "exit 127", &inst},
		{"old remote", `echo 'unknown command "proxy"' >&2; exit 1`, &ver},
		{"login", `echo 'x: Permission denied (publickey).' >&2; exit 255`, &login},
		{"newer remote", `echo 'gtmux-proto 99'; sleep 5`, &ver},
		{"offline", `echo 'ssh: Could not resolve hostname devbox' >&2; exit 255`, &off},
		{"too much noise", `i=0; while [ $i -lt 60 ]; do echo noise; i=$((i+1)); done; echo 'gtmux-proto 1'; sleep 5`, &off},
		// The ControlPersist master keeps stderr open after ssh exits.
		{"stderr held open", `(sleep 5 >&2 &) ; echo 'x: Connection refused' >&2; exit 255`, &off},
	}
	for _, tc := range tests {
		fakeSSH(t, tc.body)
		start := time.Now()
		conn, err := dial(devbox)
		if err == nil {
			conn.Close()
			t.Errorf("%s: dial succeeded", tc.name)
			continue
		}
		if !errors.As(err, tc.as) {
			t.Errorf("%s: got %T %v", tc.name, err, err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s: failed dial took %v", tc.name, d)
		}
	}
	var v *VersionError
	fakeSSH(t, `echo 'gtmux-proto 99'; sleep 5`)
	if _, err := dial(devbox); !errors.As(err, &v) || v.Remote != 99 || v.RemoteOlder {
		t.Errorf("newer remote: %+v", v)
	}
}

func TestDialTimeout(t *testing.T) {
	old := dialTimeout
	dialTimeout = 300 * time.Millisecond
	defer func() { dialTimeout = old }()
	fakeSSH(t, `sleep 5`)
	start := time.Now()
	_, err := dial(devbox)
	var off *OfflineError
	if !errors.As(err, &off) {
		t.Fatalf("got %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("hung remote blocked the dial for %v", d)
	}
}

// Close must unblock a pending Read, reap ssh and leave no goroutine behind,
// and the bytes after the handshake line must reach the reader.
func TestSSHConnClose(t *testing.T) {
	fakeSSH(t, `echo 'startup noise'; echo 'gtmux-proto `+strconv.Itoa(proto.Version)+`'; printf HELLO; (sleep 5 >&2 &); exec sleep 5`)
	before := runtime.NumGoroutine()
	conn, err := dial(devbox)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := conn.Read(buf); err != nil || string(buf) != "HELLO" {
		t.Fatalf("read %q, %v", buf, err)
	}
	c := conn.(*sshConn)
	readErr := make(chan error, 1)
	go func() { _, err := conn.Read(buf); readErr <- err }()
	time.Sleep(100 * time.Millisecond)
	conn.Close()
	select {
	case err := <-readErr:
		if err == nil {
			t.Error("pending Read returned no error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not unblock Read")
	}
	if c.cmd.ProcessState == nil {
		t.Error("ssh was not reaped")
	}
	conn.Close() // idempotent
	time.Sleep(200 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before {
		t.Errorf("goroutines leaked: %d -> %d", before, after)
	}
}
