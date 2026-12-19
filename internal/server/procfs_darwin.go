//go:build darwin

package server

import (
	"bytes"
	"encoding/binary"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// procComm returns pid's short command name via sysctl kern.proc.pid — the
// pure-Go equivalent of tmux osdep-darwin's fallback path (its preferred
// proc_pidinfo needs libproc/cgo). Like tmux, the name truncates at the
// kernel's 16-char p_comm limit.
func procComm(pid int) string {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return ""
	}
	comm := kp.Proc.P_comm
	b := make([]byte, 0, len(comm))
	for _, c := range comm {
		if c == 0 {
			break
		}
		b = append(b, byte(c))
	}
	return string(b)
}

// procCwd returns pid's current working directory. tmux uses
// proc_pidinfo(PROC_PIDVNODEPATHINFO), but that's libproc/cgo territory;
// lsof reads the same kernel state. ~25ms subprocess: called synchronously
// only at split/new-window time; the status tick goes through pane.cwdCached
// (bgcache) so it never blocks the session goroutine.
// ponytail: swap for a cgo libproc call if 1 lsof per pane per 3s ever registers.
func procCwd(pid int) string {
	out, err := exec.Command("lsof", "-a", "-p", strconv.Itoa(pid), "-d", "cwd", "-Fn").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "n") {
			return line[1:]
		}
	}
	return ""
}

// procCommand is comm on macOS. The Linux build unwraps interpreters (`node
// /usr/bin/codex` -> "codex") from /proc/<pid>/cmdline; the sysctl equivalent
// (KERN_PROCARGS2) is a separate job, and nobody has asked for it yet.
func procCommand(pid int) string { return procComm(pid) }

// KERN_PROCARGS2 has argc, the executable path, padding, argv and env.
// Stop after argc so environment entries cannot be mistaken for CLI flags.
func procArgs(pid int) []string {
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(b) < 4 {
		return nil
	}
	argc := binary.NativeEndian.Uint32(b)
	_, b, ok := bytes.Cut(b[4:], []byte{0})
	if !ok {
		return nil
	}
	b = bytes.TrimLeft(b, "\x00")
	var args []string
	for range argc {
		arg, rest, ok := bytes.Cut(b, []byte{0})
		if !ok {
			return nil
		}
		args = append(args, string(arg))
		b = rest
	}
	return args
}
