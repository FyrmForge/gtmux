package client

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/term"
)

// offerInstall is false for commands that must stay silent (has-session).
var offerInstall = true

// stdinIsTerminal is a var so tests can stand in a terminal.
var stdinIsTerminal = func() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

// The remote scripts run as `sh -c '<script>' sh <args>`, so the login shell
// (bash, zsh or fish) only ever sees one single-quoted word: no single quotes
// and no backslashes inside them.
const (
	planScript = remotePath + `
echo "uname $(uname -sm)"
echo "home $HOME"
p=$(command -v gtmux 2>/dev/null)
if [ -n "$p" ]; then
  echo "path $p"
  if [ -L "$p" ]; then echo "symlink $(readlink "$p")"; fi
  d=$(dirname "$p")
  if [ -w "$p" ] && [ -w "$d" ]; then echo "writable 1"; fi
  s=$(sha256sum "$p" 2>/dev/null || shasum -a 256 "$p" 2>/dev/null)
  if [ -n "$s" ]; then echo "sum ${s%% *}"; fi
fi
exit 0`

	// $1 temp file, $2 its directory. Stdin is the binary.
	uploadScript = `umask 077; mkdir -p "$2" && cat > "$1"`

	// $1 temp file, $2 size, $3 sha256, $4 target. The target changes only on the
	// last line; every failure before it removes the temp file.
	installScript = `t="$1"; want="$2"; sum="$3"; dst="$4"
fail() { rm -f "$t"; echo "fail $1"; exit 1; }
n=$(wc -c < "$t" | tr -d " ")
[ "$n" = "$want" ] || fail "size $n"
got=$(sha256sum "$t" 2>/dev/null || shasum -a 256 "$t" 2>/dev/null)
got=${got%% *}
[ -z "$got" ] || [ "$got" = "$sum" ] || fail checksum
chmod 755 "$t" || fail chmod
"$t" help >/dev/null 2>&1 || fail start
mv -f "$t" "$dst" || fail move
echo ok`

	// $1 the installed gtmux.
	upgradeScript = `"$1" upgrade 2>&1`
)

// deployPlan is what the remote looked like, and so what a deploy would do.
type deployPlan struct {
	m     machine
	name  string
	exe   *ownExe
	path  string // where gtmux goes
	fresh bool   // there is no gtmux there yet
	same  bool   // the gtmux there is this very build: only its server is old
}

// ownExe is this binary, as it will be copied.
type ownExe struct {
	path string
	size int64
	sum  string
}

// ownBinary refuses a binary that cannot be copied faithfully: gone from disk,
// or replaced by another file since it started.
func ownBinary() (*ownExe, error) {
	p, err := os.Executable()
	if err != nil {
		return nil, err
	}
	bad := func(why string) error {
		return fmt.Errorf("this gtmux cannot be copied (%s: %s). Run gtmux again from an installed copy and retry", p, why)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, bad("it is gone or unreadable")
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return nil, bad("it is not a regular file")
	}
	if self, err := os.Stat("/proc/self/exe"); err == nil && !os.SameFile(fi, self) {
		return nil, bad("it was replaced while running")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	return &ownExe{path: p, size: fi.Size(), sum: hex.EncodeToString(h.Sum(nil))}, nil
}

// shq single-quotes s for any POSIX-ish shell (fish too).
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// remoteRun runs script on m through sh -c, interactive so ssh may prompt.
// stdin may be nil. It reads output from files: the ControlPersist master
// inherits stderr and would keep a pipe open for minutes.
func remoteRun(m machine, script string, stdin *os.File, args ...string) (string, error) {
	cmd := "sh -c " + shq(script) + " sh"
	for _, a := range args {
		if strings.ContainsAny(a, "\\\n\x00") {
			return "", fmt.Errorf("unsupported character in %q", a)
		}
		cmd += " " + shq(a)
	}
	bin, base, err := sshCommand(m, true)
	if err != nil {
		return "", err
	}
	so, err := os.CreateTemp("", "gtmux-deploy-")
	if err != nil {
		return "", err
	}
	se, err := os.CreateTemp("", "gtmux-deploy-")
	if err != nil {
		so.Close()
		os.Remove(so.Name())
		return "", err
	}
	defer func() {
		so.Close()
		se.Close()
		os.Remove(so.Name())
		os.Remove(se.Name())
	}()
	c := exec.Command(bin, append(base, cmd)...)
	if stdin != nil {
		c.Stdin = stdin
	}
	c.Stdout, c.Stderr = so, se
	runErr := c.Run()
	out, _ := os.ReadFile(so.Name())
	if runErr == nil {
		return string(out), nil
	}
	errText, _ := os.ReadFile(se.Name())
	last := strings.TrimSpace(string(errText))
	if i := strings.LastIndex(last, "\n"); i >= 0 {
		last = strings.TrimSpace(last[i:])
	}
	if last == "" {
		last = runErr.Error()
	}
	return string(out), errors.New(last)
}

// goTarget maps `uname -sm` to GOOS and GOARCH.
func goTarget(uname string) (string, string) {
	f := strings.Fields(strings.ToLower(uname))
	if len(f) != 2 {
		return "", ""
	}
	arch := f[1]
	switch {
	case arch == "x86_64" || arch == "amd64":
		arch = "amd64"
	case arch == "aarch64" || arch == "arm64":
		arch = "arm64"
	case arch == "i386" || arch == "i686" || arch == "i86pc":
		arch = "386"
	case strings.HasPrefix(arch, "armv"):
		arch = "arm"
	}
	return f[0], arch
}

// planDeploy looks at the remote and decides what a deploy would touch. An
// error says plainly why nothing can be done from here.
func planDeploy(m machine) (*deployPlan, error) {
	name := machineName(m)
	exe, err := ownBinary()
	if err != nil {
		return nil, err
	}
	out, err := remoteRun(m, planScript, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: could not inspect it: %w", name, err)
	}
	kv := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(l, " "); ok {
			kv[k] = strings.TrimSpace(v)
		}
	}
	if os_, arch := goTarget(kv["uname"]); os_ != runtime.GOOS || arch != runtime.GOARCH {
		return nil, fmt.Errorf("%s is %s but this gtmux is %s/%s, so nothing was copied.\n"+
			"Install it by hand: build gtmux for %s/%s (GOOS=%s GOARCH=%s go build -o gtmux ./cmd/gtmux), copy it to ~/.local/bin/gtmux on %s, and run `gtmux upgrade` there if a server is running.",
			name, kv["uname"], runtime.GOOS, runtime.GOARCH, os_, arch, os_, arch, name)
	}
	p := &deployPlan{m: m, name: name, exe: exe}
	switch found := kv["path"]; {
	case found == "":
		p.fresh = true
		p.path = kv["home"] + "/.local/bin/gtmux"
	case !strings.HasPrefix(found, "/"):
		return nil, fmt.Errorf("%s: gtmux resolves to %q there, which is not a file path. Update it by hand", name, found)
	case kv["symlink"] != "":
		return nil, fmt.Errorf("%s: %s is a symlink to %s, so it was not replaced. Update the real file there, or remove the link and run `gtmux deploy %s` again", name, found, kv["symlink"], name)
	case kv["writable"] != "1":
		return nil, fmt.Errorf("%s: %s is not writable by your login there, so it was not replaced (gtmux never uses sudo). Update it as its owner, or put your own copy first on the PATH of non-interactive ssh logins", name, found)
	default:
		p.path = found
		p.same = kv["sum"] == exe.sum
	}
	if strings.ContainsAny(p.path, "\\\n") {
		return nil, fmt.Errorf("%s: the path %q has characters deploy cannot quote safely. Install by hand", name, p.path)
	}
	return p, nil
}

// question is what the install offer asks.
func (p *deployPlan) question() string {
	switch {
	case p.fresh:
		return fmt.Sprintf("gtmux isn't on %s. Install it to %s? [y/N] ", p.name, p.path)
	case p.same:
		return fmt.Sprintf("The gtmux server running on %s is older than the gtmux installed there. Restart it into the installed one with `gtmux upgrade`? Running sessions are kept. [y/N] ", p.name)
	}
	return fmt.Sprintf("gtmux on %s is older than this one. Replace %s with this version? Running sessions are kept. [y/N] ", p.name, p.path)
}

// install copies the binary (unless the remote has it), upgrades a running
// server and dials once more to check the result. The returned connection is
// that dial.
func (p *deployPlan) install(out io.Writer) (io.ReadWriteCloser, error) {
	if !p.same {
		if err := p.copy(out); err != nil {
			return nil, err
		}
	}
	o, uerr := remoteRun(p.m, upgradeScript, nil, p.path)
	switch {
	case uerr == nil:
		fmt.Fprintf(out, "%s: server upgraded in place, sessions kept\n", p.name)
	case strings.Contains(o, noServerMsg):
		fmt.Fprintf(out, "%s: no server was running there\n", p.name)
	default:
		fmt.Fprintf(out, "%s: `gtmux upgrade` failed there: %s\nNothing was killed: the old server keeps running with its sessions. Run `gtmux upgrade` on %s yourself when ready.\n",
			p.name, strings.TrimSpace(o+" "+errText(uerr)), p.name)
	}
	conn, err := dialSSH(p.m, true)
	if err != nil {
		return nil, fmt.Errorf("%s: gtmux is installed, but connecting still fails: %w", p.name, err)
	}
	fmt.Fprintf(out, "%s: ready. Only the gtmux binary was copied: workspaces need a server.lua on %s.\n", p.name, p.name)
	return conn, nil
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// copy streams this binary to a temp file next to the target, checks it, makes
// sure it starts and only then moves it into place.
func (p *deployPlan) copy(out io.Writer) error {
	f, err := os.Open(p.exe.path)
	if err != nil {
		return err
	}
	defer f.Close()
	var r [6]byte
	rand.Read(r[:])
	dir := path.Dir(p.path)
	tmp := dir + "/.gtmux-deploy-" + hex.EncodeToString(r[:])
	cleanup := func() { remoteRun(p.m, `rm -f "$1"`, nil, tmp) }
	fmt.Fprintf(out, "%s: copying gtmux (%d bytes) to %s\n", p.name, p.exe.size, p.path)
	if _, err := remoteRun(p.m, uploadScript, f, tmp, dir); err != nil {
		cleanup()
		return fmt.Errorf("%s: the copy failed: %w. The gtmux there was not touched", p.name, err)
	}
	o, err := remoteRun(p.m, installScript, nil, tmp, strconv.FormatInt(p.exe.size, 10), p.exe.sum, p.path)
	why := ""
	for _, l := range strings.Split(o, "\n") { // shell startup noise may come first
		if l = strings.TrimSpace(l); l == "ok" {
			return nil
		} else if strings.HasPrefix(l, "fail ") {
			why = strings.TrimPrefix(l, "fail ")
		}
	}
	if why == "" { // ssh itself broke: the script may not have cleaned up
		cleanup()
		why = errText(err)
	}
	switch {
	case strings.HasPrefix(why, "start"):
		why = "the copy does not start there (a different libc?)"
	case strings.HasPrefix(why, "size"):
		why = "the copy arrived incomplete (" + why + " bytes of " + strconv.FormatInt(p.exe.size, 10) + ")"
	case why == "checksum":
		why = "the copy arrived damaged (checksum differs)"
	}
	return fmt.Errorf("%s: %s. The gtmux there was not touched", p.name, why)
}

// offerOrHint is dialMode's answer to a remote that is missing or older. It
// asks only a person at a terminal; everyone else gets the error and the
// command to run.
func offerOrHint(m machine, cause error) (io.ReadWriteCloser, error) {
	name := machineName(m)
	if !offerInstall || !stdinIsTerminal() {
		return nil, fmt.Errorf("%w\nto install or update it, run: gtmux deploy %s", cause, name)
	}
	p, err := planDeploy(m)
	if err != nil {
		return nil, err
	}
	fmt.Fprint(os.Stderr, p.question())
	ans, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(ans)); a != "y" && a != "yes" {
		return nil, fmt.Errorf("%w\nnothing was changed. To do it later, run: gtmux deploy %s", cause, name)
	}
	return p.install(os.Stderr)
}

// offerable reports whether err is a missing or older gtmux on the remote.
func offerable(err error) bool {
	var ni *NotInstalledError
	var ve *VersionError
	return errors.As(err, &ni) || (errors.As(err, &ve) && ve.RemoteOlder)
}

// Deploy is `gtmux deploy <machine>`: a configured name or an ssh host, with
// an optional trailing colon.
func Deploy(arg string) error {
	m, session, err := cliTarget(strings.TrimSuffix(arg, ":") + ":")
	if err != nil {
		return err
	}
	if !isRemote(m) || session != "" {
		return fmt.Errorf("deploy needs a machine name or ssh host, not %q", arg)
	}
	var cause error
	if c, derr := dialSSH(m, true); derr == nil {
		c.Close()
	} else if offerable(derr) {
		cause = derr
	} else {
		return derr // a newer remote lands here: no downgrade, no offer
	}
	p, err := planDeploy(m)
	if err != nil {
		return err
	}
	if cause == nil && p.same {
		fmt.Printf("%s already has this gtmux. If its server was started before that install, run `gtmux upgrade` there\n", p.name)
		return nil
	}
	c, err := p.install(os.Stdout)
	if err != nil {
		return err
	}
	return c.Close()
}
