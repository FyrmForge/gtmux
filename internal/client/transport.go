package client

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/FyrmForge/gtmux/internal/config"
	"github.com/FyrmForge/gtmux/internal/proto"
)

// machine names a gtmux server. The zero value is the local daemon.
type machine = config.Host

const (
	handshakePrefix = "gtmux-proto "
	// maxNoise is how many lines of shell startup output to skip before giving up.
	maxNoise = 50
	// remoteCmd runs under the remote login shell, which may be fish or zsh, so
	// it is one sh -c string without single quotes inside. 127 means no gtmux.
	remoteCmd = `sh -c '` + remotePath + `; command -v gtmux >/dev/null 2>&1 || exit 127; exec gtmux proxy'`
	// remotePath is what every remote script puts on PATH, deploy included.
	remotePath = `PATH="$PATH:$HOME/.local/bin:$HOME/go/bin"`
	// noServerMsg starts the error of a local dial that found no daemon.
	noServerMsg = "connect to gtmux server (is it running?)"
)

// dialTimeout bounds a whole background dial, handshake included.
var dialTimeout = 15 * time.Second

// LoginNeededError: ssh needs a password or a host key decision, which a
// background dial never asks for. Redial interactively.
type LoginNeededError struct{ Host string }

func (e *LoginNeededError) Error() string {
	return e.Host + ": ssh needs a password or a host key check. Run `gtmux attach " + e.Host + ":` once in a terminal to sign in"
}

// NotInstalledError: gtmux is not on the remote PATH.
type NotInstalledError struct{ Host string }

func (e *NotInstalledError) Error() string {
	return e.Host + ": gtmux was not found there. Install it on " + e.Host + " (it must be on the PATH of a non-interactive ssh login)"
}

// VersionError: the two ends speak different wire versions. Remote is 0 when
// the remote is too old to have a proxy command at all.
type VersionError struct {
	Host        string
	Remote      int
	RemoteOlder bool
}

func (e *VersionError) Error() string {
	switch {
	case e.Remote == 0:
		return e.Host + ": gtmux there (or the server running there) is too old to be used over ssh. Update gtmux on " + e.Host
	case e.RemoteOlder:
		return fmt.Sprintf("%s: gtmux there is older than this one (version %d, this one speaks %d). Update gtmux on %s", e.Host, e.Remote, proto.Version, e.Host)
	}
	return fmt.Sprintf("%s: gtmux there is newer than this one (version %d, this one speaks %d). Update gtmux on this machine", e.Host, e.Remote, proto.Version)
}

// OfflineError: anything else. Msg is ssh's last stderr line.
type OfflineError struct{ Host, Msg string }

func (e *OfflineError) Error() string { return e.Host + ": offline: " + e.Msg }

// dial opens a background connection to the server on m: it never prompts and
// never touches the terminal.
func dial(m machine) (io.ReadWriteCloser, error) { return dialMode(m, false) }

// dialMode is dial, or with interactive set an ssh that may prompt on the tty
// (password, host key). Use it before raw mode.
func dialMode(m machine, interactive bool) (io.ReadWriteCloser, error) {
	if m.Self || m == (machine{}) {
		conn, err := net.Dial("unix", proto.SockPath())
		if err != nil {
			return nil, fmt.Errorf(noServerMsg+": %w", err)
		}
		return conn, nil
	}
	conn, err := dialSSH(m, interactive)
	if err != nil && interactive && offerable(err) {
		return offerOrHint(m, err)
	}
	return conn, err
}

// sshArgv is everything after the ssh binary. dir holds the ControlPath.
func sshArgv(m machine, interactive bool, dir string) []string {
	return append(sshBase(m, interactive, dir), remoteCmd)
}

// sshBase is sshArgv without the remote command: options, login and host.
func sshBase(m machine, interactive bool, dir string) []string {
	args := []string{
		"-T", "-C",
		"-o", "ServerAliveInterval=5",
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=5",
	}
	if !interactive {
		args = append(args, "-o", "BatchMode=yes")
	}
	// %C is a 40 char hash; unix socket paths top out near 104 bytes. An empty
	// dir means the socket directory is not safe to share a master through.
	if dir != "" && len(dir)+1+40 <= 100 {
		args = append(args,
			"-o", "ControlMaster=auto",
			"-o", "ControlPersist=10m",
			"-o", "ControlPath="+filepath.Join(dir, "%C"),
		)
	}
	if m.ForwardAgent {
		args = append(args, "-A")
	} else {
		args = append(args, "-a")
	}
	if m.User != "" {
		args = append(args, "-l", m.User)
	}
	if m.Port != 0 {
		args = append(args, "-p", strconv.Itoa(m.Port))
	}
	if m.Key != "" {
		args = append(args, "-i", m.Key)
	}
	host := m.Host
	if host == "" {
		host = m.Name
	}
	return append(args, "--", host)
}

// safeSocketDir reports whether dir is a real directory (not a symlink) owned
// by this user that nobody else can enter. Otherwise another user could have
// pre-created it and sit on the ControlPath, so ssh must not use one there.
func safeSocketDir(dir string) bool {
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid() && fi.Mode().Perm()&0o077 == 0
}

// sshConn is ssh's stdin/stdout. The three std files are plain *os.File, so
// exec starts no copy goroutines and Wait never blocks on a pipe that the
// ControlPersist master (which inherits stderr) keeps open.
type sshConn struct {
	cmd     *exec.Cmd
	host    string
	in, out *os.File
	br      *bufio.Reader
	errR    *os.File
	errDone chan struct{}
	tail    tail
	once    sync.Once
	// stopOnce makes stop's result stable: Close and a caller that wants the
	// exit code may both ask, and cmd.Wait must run only once.
	stopOnce sync.Once
	code     int
}

// tail keeps the last few KB of stderr.
type tail struct {
	mu sync.Mutex
	b  []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if n := len(t.b); n > 4096 {
		t.b = t.b[n-4096:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

func (c *sshConn) Read(p []byte) (int, error)  { return c.br.Read(p) }
func (c *sshConn) Write(p []byte) (int, error) { return c.in.Write(p) }

// Close ends ssh, reaps it and joins the stderr reader. It unblocks a pending Read.
func (c *sshConn) Close() error {
	c.once.Do(func() {
		c.in.Close()
		c.out.Close()
		c.stop(0)
	})
	return nil
}

// stop waits for ssh to exit, killing it after grace, and returns its exit
// code. The stderr reader gets a moment to drain, then is cut off.
func (c *sshConn) stop(grace time.Duration) int {
	c.stopOnce.Do(func() {
		t := time.AfterFunc(grace, func() { c.cmd.Process.Kill() })
		c.cmd.Wait()
		t.Stop()
		c.errR.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		<-c.errDone
		c.errR.Close()
		c.code = c.cmd.ProcessState.ExitCode()
	})
	return c.code
}

// sshCommand is the ssh binary and its arguments up to the host, with the
// shared ControlPath directory created.
func sshCommand(m machine, interactive bool) (string, []string, error) {
	dir := filepath.Dir(proto.SockPath())
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", nil, fmt.Errorf("create %s: %w", dir, err)
	}
	bin := os.Getenv("GTMUX_SSH")
	if bin == "" {
		bin = "ssh"
	}
	if !safeSocketDir(dir) {
		dir = ""
	}
	return bin, sshBase(m, interactive, dir), nil
}

func dialSSH(m machine, interactive bool) (io.ReadWriteCloser, error) {
	bin, args, err := sshCommand(m, interactive)
	if err != nil {
		return nil, err
	}
	host := m.Host
	if host == "" {
		host = m.Name
	}
	c := &sshConn{host: host, errDone: make(chan struct{})}
	c.cmd = exec.Command(bin, append(args, remoteCmd)...)
	if !interactive {
		// No controlling terminal, so nothing can prompt on it.
		c.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}
	c.cmd.Stdin, c.cmd.Stdout, c.cmd.Stderr = inR, outW, errW
	err = c.cmd.Start()
	inR.Close()
	outW.Close()
	errW.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		errR.Close()
		return nil, &OfflineError{Host: host, Msg: err.Error()}
	}
	c.in, c.out, c.errR = inW, outR, errR
	c.br = bufio.NewReaderSize(outR, 64*1024)
	go func() { io.Copy(&c.tail, errR); close(c.errDone) }()

	if !interactive {
		outR.SetReadDeadline(time.Now().Add(dialTimeout))
	}
	ver, herr := readHandshake(c.br)
	outR.SetReadDeadline(time.Time{})
	if herr == nil && ver == proto.Version {
		return c, nil
	}
	c.in.Close()
	c.out.Close()
	exit := c.stop(2 * time.Second)
	if herr == nil {
		return nil, &VersionError{Host: host, Remote: ver, RemoteOlder: ver < proto.Version}
	}
	return nil, classify(host, exit, c.tail.String(), interactive)
}

// readHandshake skips shell startup noise looking for "gtmux-proto <N>". The
// reader keeps whatever follows the line, which belongs to gob.
func readHandshake(br *bufio.Reader) (int, error) {
	for i := 0; i < maxNoise; i++ {
		line, err := br.ReadSlice('\n')
		if err != nil && err != bufio.ErrBufferFull {
			return 0, err
		}
		if rest, ok := strings.CutPrefix(strings.TrimSpace(string(line)), handshakePrefix); ok {
			if n, err := strconv.Atoi(rest); err == nil {
				return n, nil
			}
		}
	}
	return 0, errors.New("no gtmux handshake in the first " + strconv.Itoa(maxNoise) + " lines")
}

// classify turns a failed dial into one of the typed errors.
func classify(host string, exit int, stderr string, interactive bool) error {
	switch {
	case exit == 127:
		return &NotInstalledError{Host: host}
	case strings.Contains(stderr, "unknown command"):
		// gtmux from before `proxy` existed.
		return &VersionError{Host: host, RemoteOlder: true}
	case !interactive && (strings.Contains(stderr, "Permission denied") || strings.Contains(stderr, "Host key verification failed")):
		return &LoginNeededError{Host: host}
	}
	msg := fmt.Sprintf("ssh exited %d", exit)
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	if l := strings.TrimSpace(lines[len(lines)-1]); l != "" {
		msg = l
	}
	return &OfflineError{Host: host, Msg: msg}
}
