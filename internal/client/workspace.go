package client

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	lua "github.com/yuin/gopher-lua"
	"golang.org/x/term"

	"github.com/FyrmForge/gtmux/internal/bgcache"
	"github.com/FyrmForge/gtmux/internal/config"
	"github.com/FyrmForge/gtmux/internal/emu"
	"github.com/FyrmForge/gtmux/internal/proto"
	"github.com/FyrmForge/gtmux/internal/workspace"
)

// An explicit picker selection wins over the default for ordinary actions.
// Never fall back to another machine if a selected host has disappeared.
func workspaceHost(key string, cfg config.ClientConfig, cur machine) (machine, error) {
	if key == "" {
		return newHost(cfg.Hosts, cfg.NewSessionHost, cur), nil
	}
	if m, ok := machineByName(key, cfg.Hosts, cur); ok {
		return m, nil
	}
	return machine{}, fmt.Errorf("no such machine %s", key)
}

func validWorkspaceAction(action []string) bool {
	return len(action) == 3 && action[0] == "workspace-open" || len(action) == 6 && action[0] == "workspace-new"
}

func splitWorkspaceHost(action []string) (string, []string) {
	if len(action) > 0 && validWorkspaceAction(action[:len(action)-1]) {
		return action[len(action)-1], action[:len(action)-1]
	}
	return "", action
}

// workspaceQuery sends one WorkspaceRequest and returns the reply.
func workspaceQuery(m machine, req *proto.WorkspaceRequest) (*proto.WorkspaceReply, error) {
	reply, err := oneShotReply(m, &proto.ClientMsg{Workspace: req})
	if err != nil {
		return nil, err
	}
	if reply.Workspace == nil {
		return &proto.WorkspaceReply{}, nil
	}
	return reply.Workspace, nil
}

// wsResult is a cached "list" answer, errors included.
type wsResult struct {
	Rep *proto.WorkspaceReply
	Err string
}

// workspaceHook is workspaceQuery for the picker, which asks while the UI lock
// is held. With bg unset (this laptop, attached to it) it is a direct call.
// Otherwise it must never block: a list is
// served from cache and refreshed in the background (fresh then repaints), and
// a write (refresh, temp-rm) runs in the background with failures reported to
// failed. The first list of a machine answers "loading" until it lands.
func workspaceHook(c *bgcache.Cache, m machine, bg bool, req *proto.WorkspaceRequest, fresh func(), failed func(error)) (*proto.WorkspaceReply, error) {
	if !bg {
		return workspaceQuery(m, req)
	}
	if req.Op != "list" {
		go func() {
			err := ensureLocal(m)
			if err == nil {
				_, err = workspaceQuery(m, req)
			}
			if err != nil {
				failed(err)
			}
		}()
		return &proto.WorkspaceReply{}, nil
	}
	key := qualify(m, "") + "\x00" + req.Workspace + "\x00" + req.Session
	raw := c.GetThen(key, func() string {
		var rep *proto.WorkspaceReply
		err := ensureLocal(m)
		if err == nil {
			rep, err = workspaceQuery(m, req)
		}
		r := wsResult{Rep: rep}
		if err != nil {
			r.Err = err.Error()
		}
		b, _ := json.Marshal(r)
		return string(b)
	}, fresh)
	var r wsResult
	if raw == "" || json.Unmarshal([]byte(raw), &r) != nil {
		return &proto.WorkspaceReply{Status: "loading " + machineLabel(m) + "..."}, nil
	}
	if r.Err != "" {
		return nil, fmt.Errorf("%s", r.Err)
	}
	return r.Rep, nil
}

// ensureLocal starts the local daemon when m is this laptop: a client attached
// to a remote may have none yet.
func ensureLocal(m machine) error {
	if isRemote(m) {
		return nil
	}
	return ensureServer()
}

// workspaceRequest turns a workspace-open/-new action into its one-shot
// request. Env carries SSH_AUTH_SOCK for a local daemon only: the environment
// of this machine is never sent to a remote, whose own proxy supplies it.
func workspaceRequest(action []string, local bool) *proto.WorkspaceRequest {
	unquote := func(s string) string {
		if s == `""` {
			return ""
		}
		return s
	}
	req := &proto.WorkspaceRequest{Op: "open", Workspace: unquote(action[1]), Project: unquote(action[2])}
	if local {
		req.Env = map[string]string{"SSH_AUTH_SOCK": os.Getenv("SSH_AUTH_SOCK")}
	}
	if action[0] == "workspace-new" {
		req.Op, req.Template, req.GitHub, req.Private = "new", action[3], action[4] == "1", action[5] == "1"
	}
	return req
}

// inGtmuxPane reports whether this process runs in a pane of the local daemon.
func inGtmuxPane() bool {
	parts := strings.SplitN(os.Getenv("GTMUX"), ",", 3)
	return len(parts) == 3 && parts[0] == proto.SockPath()
}

// insideSession returns the session this process runs in when it's a pane of
// THIS daemon ($GTMUX = "sock,pid,name"), else "". $GTMUX's name is from when
// the pane spawned, so after a rename-session it's stale: confirm it still
// holds our pane ($GTMUX_PANE), else find the session that does.
func insideSession() string {
	if !inGtmuxPane() {
		return ""
	}
	name, pane := strings.SplitN(os.Getenv("GTMUX"), ",", 3)[2], os.Getenv("GTMUX_PANE")
	if pane == "" {
		return name
	}
	holds := func(s string) bool {
		out, err := Command(s, []string{"display-message", "-p", "-t", pane, "#{pane_id}"})
		return err == nil && strings.TrimSpace(out) == pane
	}
	if holds(name) {
		return name
	}
	if sessions, err := listSessions(machine{}); err == nil {
		for _, s := range sessions {
			if s.Name != name && holds(s.Name) {
				return s.Name
			}
		}
	}
	return name
}

// wsNewOrder accepts workspacer's order, `<ws> new|n [<name>] [flags]`
// (what the `ff` alias gives `ff new`), as `new <ws> [<name>] [flags]`. A
// project literally named new/n opens from the picker instead.
func wsNewOrder(args []string) []string {
	if len(args) < 2 || (args[1] != "new" && args[1] != "n") {
		return args
	}
	switch args[0] {
	case "new", "home", "refresh":
		return args
	}
	return append([]string{"new", args[0]}, args[2:]...)
}

// Workspace is `gtmux workspace|ws [refresh] [<ws> [<project>]]` and
// `gtmux ws new [<ws>] [<name>] [--template T] [--gh] [--private]`
// (also `<ws> new|n ...`, and workspacer's single-dash flags).
func Workspace(args []string) error {
	// Outside gtmux new_session_host picks the machine; inside, the pane's own
	// server does, as it always has.
	host := cliNewHost()
	if !isRemote(host) {
		if err := ensureServer(); err != nil {
			return err
		}
	}
	args = wsNewOrder(args)
	inside := insideSession()
	if len(args) > 0 && args[0] == "home" { // gtmux ws home [<ws>]
		if len(args) > 2 {
			return fmt.Errorf("usage: gtmux ws home [<ws>]")
		}
		ws := ""
		if len(args) == 2 {
			ws = args[1]
		}
		return runAction(inside, host, []string{"workspace-open", ws, workspace.HomeProject})
	}
	if len(args) > 0 && args[0] == "refresh" {
		ws := ""
		if len(args) > 1 {
			ws = args[1]
		}
		_, err := workspaceQuery(host, &proto.WorkspaceRequest{Op: "refresh", Workspace: ws, Session: inside})
		return err
	}
	var action []string // the session command that does the work
	if len(args) > 0 && args[0] == "new" {
		var pos []string
		tpl, gh, priv, flags := "", false, false, false
		for i := 1; i < len(args); i++ {
			switch a := args[i]; a {
			case "--gh", "-gh":
				gh, flags = true, true
			case "--private", "-private":
				priv, flags = true, true
			case "--template", "-template":
				if i+1 >= len(args) {
					return fmt.Errorf("--template needs a name")
				}
				i++
				tpl, flags = args[i], true
			default:
				if strings.HasPrefix(a, "-") {
					return fmt.Errorf("ws new: unknown flag %s", a)
				}
				pos = append(pos, a)
			}
		}
		if len(pos) > 2 {
			return fmt.Errorf("ws new: too many arguments: %s", strings.Join(pos[2:], " "))
		}
		if flags && len(pos) < 2 {
			return fmt.Errorf("ws new: flags need both <ws> and <name>")
		}
		if priv && !gh {
			return fmt.Errorf("ws new: --private needs --gh")
		}
		pos = append(pos, "", "")
		if flags { // fully specified: no wizard
			b := map[bool]string{true: "1", false: "0"}
			action = []string{"workspace-new", pos[0], pos[1], tpl, b[gh], b[priv]}
		} else {
			var ok bool
			var err error
			if action, ok, err = pickStandalone(&host, pos[0], inside, true, pos[1]); err != nil || !ok {
				return err
			}
		}
	} else {
		ws, project := "", ""
		if len(args) > 0 {
			ws = args[0]
		}
		if len(args) > 1 {
			project = args[1]
		}
		action = []string{"workspace-open", ws, project}
		if project == "" {
			var ok bool
			var err error
			if action, ok, err = pickStandalone(&host, ws, inside, false, ""); err != nil || !ok {
				return err
			}
		}
	}
	return runAction(inside, host, action)
}

// Temp is `gtmux temp|t [<name>]` (open/create; no name = next number) and
// `gtmux temp rm <name>`.
func Temp(args []string) error {
	host := cliNewHost()
	if !isRemote(host) {
		if err := ensureServer(); err != nil {
			return err
		}
	}
	if len(args) > 0 && args[0] == "rm" {
		if len(args) != 2 {
			return fmt.Errorf("usage: gtmux temp rm <name>")
		}
		_, err := workspaceQuery(host, &proto.WorkspaceRequest{Op: "temp-rm", Project: args[1]})
		return err
	}
	if len(args) > 1 {
		return fmt.Errorf("usage: gtmux temp [<name>] | gtmux temp rm <name>")
	}
	name := ""
	if len(args) == 1 {
		name = args[0]
	} else if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, "temp name (empty = next number): ")
		name = readName(os.Stdin)
	}
	return runAction(insideSession(), host, []string{"workspace-open", "temp", name})
}

// readName reads one line from r, trimmed; EOF or error yields "".
func readName(r io.Reader) string {
	line, _ := bufio.NewReader(r).ReadString('\n')
	return strings.TrimSpace(line)
}

// runAction carries out a workspace-open/-new action: inside gtmux the daemon
// builds and switches the acting client (never a nested attach); outside, a
// one-shot request to host builds it and this process becomes `gtmux attach`.
func runAction(inside string, host machine, action []string) error {
	if inside != "" {
		_, err := Command(inside, action)
		return err
	}
	req := workspaceRequest(action, !isRemote(host))
	if req.Op == "new" {
		fmt.Fprintf(os.Stderr, "creating %s…\n", req.Project)
	} else {
		fmt.Fprintf(os.Stderr, "opening %s %s…\n", req.Workspace, req.Project)
	}
	rep, err := workspaceQuery(host, req)
	if err != nil {
		return err
	}
	// Exec, not an in-process Attach: the picker's stdin reader is parked in a
	// blocking Read and would steal the first keystroke from the attach.
	self, err := os.Executable()
	if err != nil {
		return err
	}
	target := rep.Session
	if isRemote(host) {
		target = qualify(host, rep.Session)
	}
	return syscall.Exec(self, []string{"gtmux", "attach", target}, os.Environ())
}

// pickStandalone runs gtmux.workspace.picker on a blank screen — no attached
// session, no compositor: the component paints a canvas, keys feed its on_key,
// and a workspace-open/-new op ends the loop with that action. Esc/close = !ok.
func pickStandalone(selected *machine, ws, session string, isNew bool, name string) ([]string, bool, error) {
	cfg, binds := config.LoadClient(config.ClientConfigPath())
	defer binds.Close()
	host := *selected
	// Inside a pane the CLI delegates to that pane's server. Outside,
	// browse from this computer even if ordinary commands default elsewhere.
	var hosts []config.HostView
	if session == "" && !isNew && len(cfg.Hosts) > 0 {
		host = machine{}
		if err := ensureLocal(host); err != nil {
			return nil, false, err
		}
		for _, m := range watchList(cfg.Hosts, host) {
			hosts = append(hosts, config.HostView{Name: machineKey(m), Local: !isRemote(m), Hostname: config.Hostname()})
		}
	}
	// With a host selector the user can still switch away from a machine
	// that has no such workspace. Otherwise return the CLI error directly.
	if len(hosts) == 0 {
		if _, err := workspaceQuery(host, &proto.WorkspaceRequest{Op: "list", Workspace: ws, Session: session}); err != nil {
			return nil, false, err
		}
	}
	cache := bgcache.New(time.Second)
	binds.Hooks = config.WidgetHooks{
		Hosts: func() []config.HostView { return hosts },
		Workspace: func(key string, req *proto.WorkspaceRequest) (*proto.WorkspaceReply, error) {
			to := host
			if key != "" {
				var err error
				to, err = workspaceHost(key, cfg, host)
				if err != nil {
					return nil, err
				}
			}
			return workspaceHook(cache, to, isRemote(to), req, nil, func(error) {})
		},
		Context: func() map[string]string { return map[string]string{"session": session} },
	}
	var modal *config.ModalOpen
	for _, op := range binds.RunWorkspacePicker(ws, isNew, name) {
		if op.Modal != nil {
			modal = op.Modal
		}
	}
	if modal == nil || modal.Component == nil {
		return nil, false, fmt.Errorf("gtmux.workspace.picker did not open a picker (client.lua)")
	}

	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return nil, false, err
	}
	os.Stdout.WriteString("\x1b[?1049h\x1b[?25l") // alt screen, hide cursor
	defer func() {
		os.Stdout.WriteString("\x1b[?25h\x1b[?1049l")
		term.Restore(fd, old)
	}()

	keys := make(chan []byte)
	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := os.Stdin.Read(buf)
			if err != nil {
				close(keys)
				return
			}
			keys <- append([]byte(nil), buf[:n]...)
		}
	}()
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	tick := time.NewTicker(time.Second) // live rows while a refresh lands
	defer tick.Stop()

	var state *lua.LTable // created by the first RunComponent, then threaded through
	paint := func(clear bool) {
		cols, rows, err := term.GetSize(int(os.Stdout.Fd()))
		if err != nil {
			cols, rows = 80, 24
		}
		w, h := min(modal.Width, cols), min(modal.Height, rows)
		var cv *config.Canvas
		cv, _, state, _ = binds.RunComponent(modal.Component, state, w, h, cfg.StatusFG, cfg.StatusBG, cfg.StatusAttr)
		var b strings.Builder
		b.WriteString("\x1b[?2026h")
		if clear {
			b.WriteString("\x1b[2J")
		}
		ox, oy := (cols-w)/2, (rows-h)/2
		for y := 0; y < cv.H; y++ {
			line := make(emu.Line, cv.W)
			for x := range line {
				line[x], _ = cv.At(x, y)
			}
			fmt.Fprintf(&b, "\x1b[%d;%dH", oy+y+1, ox+1)
			emu.WriteLine(&b, line)
		}
		b.WriteString("\x1b[?2026l")
		os.Stdout.WriteString(b.String())
	}
	paint(true)
	for {
		select {
		case <-winch:
			paint(true)
		case <-tick.C:
			paint(false)
		case data, okRead := <-keys:
			if !okRead {
				return nil, false, nil
			}
			for _, k := range decodeKeys(data) {
				ops, closed := binds.RunKey(modal.OnKey, k, state)
				for _, op := range ops {
					key, act := splitWorkspaceHost(op.Action)
					if validWorkspaceAction(act) {
						if key != "" {
							to, err := workspaceHost(key, cfg, host)
							if err != nil {
								return nil, false, err
							}
							*selected = to
						}
						return act, true, nil
					}
				}
				if closed {
					return nil, false, nil
				}
			}
			paint(false)
		}
	}
}
