// Package server implements the gtmux daemon. One daemon process serves
// every session; each session is a single goroutine that owns its
// windows/panes and runs independently of whether a client is attached, so
// detaching and reattaching never disturbs its state.
package server

import (
	"bufio"
	"encoding/gob"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/FyrmForge/gtmux/internal/config"
	"github.com/FyrmForge/gtmux/internal/proto"
	"github.com/FyrmForge/gtmux/internal/workspace"
)

// registry is the daemon's lookup of live sessions by name. It's touched
// only rarely (session create/lookup/remove, not the PTY/redraw hot path),
// so a plain mutex is simpler here than routing everything through channels.
type registry struct {
	mu       sync.Mutex
	sessions map[string]*session
	nameFmt  string // fmt template for auto-named sessions; contains %d
	// lastSession is the name a client last switched away from — the target for
	// switch-client -l. ponytail: server-global, not per-client (gtmux clients
	// have no persistent identity across the switch handoff); good enough for the
	// common single-client case, per-client if multi-client -l ever matters.
	lastSession string
	// runtimeBinds records runtime bind-key/unbind-key commands (id → display
	// line) so list-keys can report them. Config binds live in each client's Lua
	// VM and are opaque here, so list-keys shows only these runtime ones.
	runtimeBinds map[string]string
	// mainPaneW/H size the main pane in main-vertical/main-horizontal layouts
	// (tmux's main-pane-width/height); read by each session's owner goroutine.
	mainPaneW, mainPaneH int
	// baseIndex/paneBaseIndex offset displayed+targeted window/pane numbers.
	baseIndex, paneBaseIndex int
	// displayTime is how long a transient status message stays up, in ms. Read
	// once by each session's owner goroutine (like base-index) and overridable
	// per session at runtime via set-option.
	displayTime int
	// messageLimit caps each session's show-messages log (tmux's message-limit).
	messageLimit int
	// autoRename/allowRename/autoRenameFmt drive window naming; read once per
	// session goroutine (like base-index) and runtime-overridable per session.
	autoRename, allowRename bool
	autoRenameFmt           string
	// session lifecycle policy (read once per session goroutine).
	destroyUnattached, detachOnDestroy bool
	// visual-activity / visual-bell: status message on an alert.
	visualActivity, visualBell bool
	// pane-border-status / -format: reserved per-pane label row.
	paneBorderStatus, paneBorderFormat string
	// windowSize is the multi-client grid policy: latest/smallest/largest.
	windowSize string
	// aggressiveResize (tmux's aggressive-resize) sizes a shared window only to
	// sessions where it's the current window; default off.
	aggressiveResize bool
	// synchronizePanes (tmux's synchronize-panes) mirrors input to every pane in
	// a window; session-wide default, per-window overridable. Default off.
	synchronizePanes bool
	// remainOnExit (tmux's remain-on-exit): "off"/"on"/"failed" default for panes
	// whose process exits; a window option, per-window overridable at runtime.
	remainOnExit     string
	copyCommand      string
	updateEnv        []string
	focusEvents      bool
	allowPassthrough bool
	// bellAction/activityAction (tmux's bell-action/activity-action) scope which
	// windows alert: any/none/current/other. Read once per session goroutine.
	bellAction, activityAction string
	// exitEmpty (tmux's exit-empty, default on): the daemon exits when its last
	// session closes. Server-global; a runtime set-option updates it under mu.
	exitEmpty bool
	// hooks are the global event→command bindings; each session copies them at
	// start, so runtime set-hook mutates only that session's copy.
	hooks map[string][]string
	// globalEnv is set-environment -g. Unlike hooks it's read live at each pane
	// spawn (through the locked accessors below), so a runtime `set -g` reaches
	// every session's future panes — tmux's cross-session global-env semantics.
	globalEnv map[string]string
	// clientOpts is the last value of each client option pushed via set-option,
	// replayed to a late-attaching client so it inherits runtime option changes
	// (HISTORY.md, runtime-options). Guarded by mu with the rest of the registry.
	clientOpts map[string]string
	// userOpts is the server-global @foo store (set -g @foo / set -gu @foo):
	// shared widget state across every client and session, exported in each
	// StateSnapshot. Guarded by mu.
	userOpts map[string]string
	// upgrading is set while an in-place upgrade dumps state; connections
	// accepted meanwhile are parked (their fds handed to the new image).
	upgrading bool
	parked    []*os.File
	// lnFile is the listening socket as a file, for the upgrade handoff.
	lnFile *os.File
	// wait-for channels: script sync primitives. Guarded by waitMu (separate from
	// mu since a lock/wait blocks the connection goroutine while held-registered).
	waitMu sync.Mutex
	waitCh map[string]*waitChan
	// snapshots is each session's self-reported summary (windows/panes), stored on
	// its 1s tick so cross-session widget queries (gtmux.sessions/find_panes) see
	// detached sessions too. snapWant counts attached clients that use widgets; the
	// summary build + status stamp are skipped when it's zero. Guarded by mu.
	snapshots map[string]*proto.SnapSession
	snapWant  int
	// ws is the workspace manager (gtmux.workspace.*); never nil, errors
	// politely when no workspaces are configured.
	ws      *workspace.Manager
	opening map[string]*sync.Mutex // per-project workspace-open locks (workspace.go)
}

// wantSnapshot adjusts the count of attached clients that use widget queries. A
// widget client bumps it +1 on attach, -1 on detach; when it hits zero the
// per-session summary build and the status stamp are skipped (common no-widget
// path pays nothing).
func (r *registry) wantSnapshot(delta int) {
	r.mu.Lock()
	if r.snapWant += delta; r.snapWant < 0 {
		r.snapWant = 0
	}
	r.mu.Unlock()
}

func (r *registry) snapshotsActive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapWant > 0
}

// putSnapshot stores a session's current summary (called from its owner
// goroutine each tick when snapshots are active).
func (r *registry) putSnapshot(name string, s *proto.SnapSession) {
	r.mu.Lock()
	if r.snapshots == nil {
		r.snapshots = map[string]*proto.SnapSession{}
	}
	r.snapshots[name] = s
	r.mu.Unlock()
}

// allSnapshots returns every session's summary, sorted by name for a stable
// widget list order (tmux lists sessions alphabetically).
func (r *registry) allSnapshots() []proto.SnapSession {
	r.mu.Lock()
	names := make([]string, 0, len(r.snapshots))
	for n := range r.snapshots {
		names = append(names, n)
	}
	out := make([]proto.SnapSession, 0, len(names))
	sort.Strings(names)
	for _, n := range names {
		out = append(out, *r.snapshots[n])
	}
	r.mu.Unlock()
	return out
}

// waitChan is one wait-for channel: signal/wait (-S wakes bare waiters) and
// lock/unlock (-L acquires or queues, -U releases one or clears the lock).
type waitChan struct {
	locked bool
	signal []chan struct{} // bare `wait-for chan` waiters, all released by -S
	lockq  []chan struct{} // `wait-for -L chan` waiters, released one at a time by -U
}

// waitFor implements tmux's wait-for: `-S` signal, `-L` lock, `-U` unlock, or
// (no flag) wait. Lock/wait block the calling connection goroutine until
// released — never a session goroutine, so nothing stalls.
func (r *registry) waitFor(args []string) error {
	mode, name := "wait", ""
	for _, a := range args {
		switch a {
		case "-S":
			mode = "signal"
		case "-L":
			mode = "lock"
		case "-U":
			mode = "unlock"
		default:
			if !strings.HasPrefix(a, "-") {
				name = a
			}
		}
	}
	if name == "" {
		return fmt.Errorf("wait-for: no channel")
	}

	r.waitMu.Lock()
	wc := r.waitCh[name]
	if wc == nil {
		wc = &waitChan{}
		r.waitCh[name] = wc
	}
	switch mode {
	case "signal":
		for _, c := range wc.signal {
			close(c)
		}
		wc.signal = nil
		r.waitMu.Unlock()
	case "unlock":
		if len(wc.lockq) > 0 {
			c := wc.lockq[0]
			wc.lockq = wc.lockq[1:]
			close(c) // wake one -L waiter; it inherits the lock (stays locked)
		} else {
			wc.locked = false
		}
		r.waitMu.Unlock()
	case "lock":
		if !wc.locked {
			wc.locked = true
			r.waitMu.Unlock()
		} else {
			ch := make(chan struct{})
			wc.lockq = append(wc.lockq, ch)
			r.waitMu.Unlock()
			<-ch // released by a -U, which leaves the lock held for us
		}
	default: // wait
		ch := make(chan struct{})
		wc.signal = append(wc.signal, ch)
		r.waitMu.Unlock()
		<-ch
	}
	return nil
}

// setGlobalEnv sets or (unset) clears a global environment variable.
func (r *registry) setGlobalEnv(name, value string, unset bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if unset {
		delete(r.globalEnv, name)
	} else {
		r.globalEnv[name] = value
	}
}

// globalEnvCopy returns a snapshot of the global environment.
func (r *registry) globalEnvCopy() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := make(map[string]string, len(r.globalEnv))
	for k, v := range r.globalEnv {
		m[k] = v
	}
	return m
}

// setClientOpt records the latest value of a client option (for late-attach
// replay).
func (r *registry) setClientOpt(name, value string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clientOpts[name] = value
}

// setUserOpt stores (or with unset, removes) a global @foo user option.
func (r *registry) setUserOpt(name, value string, unset bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if unset {
		delete(r.userOpts, name)
	} else {
		r.userOpts[name] = value
	}
}

// userOptsCopy returns a snapshot of the global @foo options.
func (r *registry) userOptsCopy() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := make(map[string]string, len(r.userOpts))
	for k, v := range r.userOpts {
		m[k] = v
	}
	return m
}

// clientOptsCopy returns a snapshot of the recorded client options.
func (r *registry) clientOptsCopy() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := make(map[string]string, len(r.clientOpts))
	for k, v := range r.clientOpts {
		m[k] = v
	}
	return m
}

// resolve picks the session a client wants to attach to. create (`gtmux new`)
// makes a fresh session — auto-named if name is "", else the given name unless
// it's taken. Otherwise (`gtmux attach`) the session must already exist: a bare
// "" attaches the lone session if there's exactly one, else it's an error.
func (r *registry) resolve(name string, create bool, cols, rows int, cwd string) (*session, error) {
	return r.resolveGroup(name, create, cols, rows, cwd, "")
}

// createWithEnv creates a session whose first pane already has env (workspace
// sessions), instead of set-environment + respawn after the fact.
func (r *registry) createWithEnv(name string, cols, rows int, cwd string, env map[string]string) (*session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.createLocked(name, cols, rows, cwd, "", env)
}

// createLocked registers and starts a new session ("" = auto-named); env
// seeds its set-environment map before the first pane spawns. Caller holds r.mu.
func (r *registry) createLocked(name string, cols, rows int, cwd, groupTarget string, env map[string]string) (*session, error) {
	if name == "" {
		name = r.autoName()
	} else if _, taken := r.sessions[name]; taken {
		return nil, fmt.Errorf("duplicate session: %s", name)
	}
	s := newSession(name)
	s.initEnv = env
	r.sessions[name] = s
	go s.run(r, cols, rows, cwd, groupTarget, nil)
	return s, nil
}

func (r *registry) resolveGroup(name string, create bool, cols, rows int, cwd, groupTarget string) (*session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if create {
		return r.createLocked(name, cols, rows, cwd, groupTarget, nil)
	}

	if name == "" {
		switch len(r.sessions) {
		case 0:
			return nil, fmt.Errorf("no sessions (use: gtmux new)")
		case 1:
			for _, s := range r.sessions {
				return s, nil
			}
		default:
			names := make([]string, 0, len(r.sessions))
			for n := range r.sessions {
				names = append(names, n)
			}
			sort.Strings(names)
			return nil, fmt.Errorf("multiple sessions, specify one: %s", strings.Join(names, ", "))
		}
	}
	if s, ok := r.sessions[name]; ok {
		return s, nil
	}
	return nil, fmt.Errorf("no such session: %s", name)
}

// autoName returns the lowest-numbered name matching nameFmt not already in
// use. Terminates because nameFmt is validated to contain %d, so each i
// yields a distinct string. Caller holds r.mu.
func (r *registry) autoName() string {
	for i := 0; ; i++ {
		name := fmt.Sprintf(r.nameFmt, i)
		if _, taken := r.sessions[name]; !taken {
			return name
		}
	}
}

// get looks up a session without creating one.
func (r *registry) get(name string) (*session, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[name]
	return s, ok
}

func (r *registry) remove(name string) { r.removeThen(name, nil) }

// removeThen drops the session, then runs after (if any) once it is out of the
// registry, so removeTemp never queries the dying session. Last session with
// exit-empty: after runs inline before os.Exit (no peers left to query, so it
// can't deadlock). Otherwise it runs in a goroutine: removeTemp queries peers
// and must stay off the owner goroutine.
func (r *registry) removeThen(name string, after func()) {
	r.mu.Lock()
	delete(r.sessions, name)
	delete(r.snapshots, name)
	empty := len(r.sessions) == 0 && r.exitEmpty
	r.mu.Unlock()
	if after != nil && !empty {
		go after()
	}
	if empty {
		if after != nil {
			after()
		}
		// exit-empty (tmux default on): last session gone, shut the daemon down.
		// Mirror kill-server's cleanup — os.Exit skips deferred socket removal.
		os.Remove(proto.SockPath())
		os.Exit(0)
	}
}

// setExitEmpty updates the server-global exit-empty option at runtime.
func (r *registry) setExitEmpty(v bool) {
	r.mu.Lock()
	r.exitEmpty = v
	r.mu.Unlock()
}

// exitEmptyOn reports the current exit-empty setting.
func (r *registry) exitEmptyOn() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.exitEmpty
}

// relabel moves a session to a new registry key, without touching s.name.
// Safe to call from a session's own owner goroutine (e.g. handling a
// prefix+$ rename prompt), since it only ever takes r.mu, never s.events.
func (r *registry) relabel(oldName, newName string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.sessions[newName]; exists {
		return fmt.Errorf("session %q already exists", newName)
	}
	s, ok := r.sessions[oldName]
	if !ok {
		return fmt.Errorf("no such session: %s", oldName)
	}
	delete(r.sessions, oldName)
	delete(r.snapshots, oldName) // the owner re-reports under the new name next tick
	r.sessions[newName] = s
	return nil
}

// rename is for external callers (not a session's own goroutine): it
// relabels the registry entry, then asks the session's owner goroutine to
// update its own name field, since that field is otherwise only ever
// touched by that goroutine.
func (r *registry) rename(oldName, newName string) error {
	if err := r.relabel(oldName, newName); err != nil {
		return err
	}
	s, _ := r.get(newName)
	s.rename(newName)
	return nil
}

// names returns every live session's name, sorted. Unlike list, it never
// round-trips through session goroutines, so it's safe to call from one —
// which is exactly what choose-session does.
func (r *registry) recordBind(id, line string) {
	r.mu.Lock()
	if r.runtimeBinds == nil {
		r.runtimeBinds = map[string]string{}
	}
	r.runtimeBinds[id] = line
	r.mu.Unlock()
}

func (r *registry) removeBind(id string) {
	r.mu.Lock()
	delete(r.runtimeBinds, id)
	r.mu.Unlock()
}

func (r *registry) listBinds() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	lines := make([]string, 0, len(r.runtimeBinds))
	for _, l := range r.runtimeBinds {
		lines = append(lines, l)
	}
	sort.Strings(lines)
	return lines
}

func (r *registry) setLastSession(name string) {
	r.mu.Lock()
	r.lastSession = name
	r.mu.Unlock()
}

func (r *registry) getLastSession() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastSession
}

func (r *registry) names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, 0, len(r.sessions))
	for n := range r.sessions {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// list returns a snapshot of every live session. Queries each session's own
// goroutine for its info rather than reading its state directly.
func (r *registry) list() []proto.SessionInfo {
	r.mu.Lock()
	sessions := make([]*session, 0, len(r.sessions))
	for _, s := range r.sessions {
		sessions = append(sessions, s)
	}
	r.mu.Unlock()

	infos := make([]proto.SessionInfo, len(sessions))
	for i, s := range sessions {
		infos[i] = s.info()
	}
	return infos
}

// targetSession returns the session component of a `-t sess:...` target in
// args, or "" if there's no -t or the target has no session (a leading ":win"
// or a bare "%id"/"win.pane"). It's the name→owner test for cross-session
// command routing. Client-scoped commands (switch-client) return "": their -t
// names where the CLIENT goes, so they must run on the session the client is
// attached to, never be routed to the target. ponytail: an aliased
// switch-client (command-alias) still slips through — aliases are per-session
// state, expanded after routing; use the unaliased name for -t sess:pane.
func targetSession(args []string) string {
	if len(args) > 0 && args[0] == "switch-client" {
		return ""
	}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-t" {
			if c := strings.Index(args[i+1], ":"); c > 0 {
				return args[i+1][:c]
			}
			return ""
		}
	}
	return ""
}

// clearStaleSocket refuses to start if a server is already listening at
// sockPath, and otherwise removes any leftover file from a crashed run so a
// fresh Listen can bind it.
func clearStaleSocket(sockPath string) error {
	conn, err := net.DialTimeout("unix", sockPath, 200*time.Millisecond)
	if err == nil {
		conn.Close()
		return fmt.Errorf("gtmux server already running on %s", sockPath)
	}
	os.Remove(sockPath)
	return nil
}

// Run starts the gtmux daemon and blocks until the listener errors out.
func Run(resumePath string) error {
	sockPath := proto.SockPath()
	var resume *savedServer
	var ln net.Listener
	if resumePath != "" {
		// In-place upgrade: the previous image handed us its listening socket
		// (clients that reconnected meanwhile are queued in its backlog).
		st, err := loadResume(resumePath)
		if err != nil {
			return fmt.Errorf("resume: %w", err)
		}
		resume = st
		lf := os.NewFile(uintptr(st.ListenFD), "gtmux-listener")
		l, err := net.FileListener(lf)
		lf.Close()
		if err != nil {
			return fmt.Errorf("resume listener: %w", err)
		}
		ln = l
		log.Printf("gtmux server resumed on %s (%d sessions)", sockPath, len(st.Sessions))
	} else {
		if err := os.MkdirAll(filepath.Dir(sockPath), 0700); err != nil {
			return err
		}
		if err := clearStaleSocket(sockPath); err != nil {
			return err
		}
		l, err := net.Listen("unix", sockPath)
		if err != nil {
			return err
		}
		ln = l
		log.Printf("gtmux server listening on %s", sockPath)
	}
	defer ln.Close()

	// SIGUSR1 → dump every goroutine's stack to the log. The only way to see
	// what a sluggish session/window actor is blocked on in a live daemon
	// (ptrace is usually locked down; SIGQUIT would kill it).
	go func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGUSR1)
		for range ch {
			log.Printf("SIGUSR1: goroutine dump")
			pprof.Lookup("goroutine").WriteTo(log.Writer(), 2)
		}
	}()

	// Read the server options once at startup.
	cfg := config.LoadServer(config.ServerConfigPath())

	// Seed the config-time-only history-limit before any session (and thus any
	// pane) can spawn, so the package var is written once, read-only after.
	historyLimit = cfg.HistoryLimit
	defaultShell = cfg.DefaultShell
	defaultCommand = cfg.DefaultCommand

	reg := &registry{
		sessions:          map[string]*session{},
		nameFmt:           cfg.SessionName,
		mainPaneW:         cfg.MainPaneWidth,
		mainPaneH:         cfg.MainPaneHeight,
		baseIndex:         cfg.BaseIndex,
		paneBaseIndex:     cfg.PaneBaseIndex,
		displayTime:       cfg.DisplayTime,
		messageLimit:      cfg.MessageLimit,
		autoRename:        cfg.AutomaticRename,
		allowRename:       cfg.AllowRename,
		autoRenameFmt:     cfg.AutomaticRenameFormat,
		destroyUnattached: cfg.DestroyUnattached,
		detachOnDestroy:   cfg.DetachOnDestroy,
		visualActivity:    cfg.VisualActivity,
		visualBell:        cfg.VisualBell,
		paneBorderStatus:  cfg.PaneBorderStatus,
		paneBorderFormat:  cfg.PaneBorderFormat,
		windowSize:        cfg.WindowSize,
		aggressiveResize:  cfg.AggressiveResize,
		synchronizePanes:  cfg.SynchronizePanes,
		remainOnExit:      cfg.RemainOnExit,
		copyCommand:       cfg.CopyCommand,
		updateEnv:         cfg.UpdateEnvironment,
		focusEvents:       cfg.FocusEvents,
		allowPassthrough:  cfg.AllowPassthrough,
		exitEmpty:         cfg.ExitEmpty,
		bellAction:        cfg.BellAction,
		activityAction:    cfg.ActivityAction,
		hooks:             cfg.Hooks,
		globalEnv:         map[string]string{},
		clientOpts:        map[string]string{},
		userOpts:          map[string]string{},
		waitCh:            map[string]*waitChan{},
		ws:                workspace.Start(cfg.Workspaces),
	}
	if lf, err := ln.(*net.UnixListener).File(); err == nil {
		reg.lnFile = lf
	}
	if resume != nil {
		for k, v := range resume.GlobalEnv {
			reg.globalEnv[k] = v
		}
		for k, v := range resume.ClientOpts {
			reg.clientOpts[k] = v
		}
		for k, v := range resume.UserOpts {
			reg.userOpts[k] = v
		}
		for k, v := range resume.RuntimeBinds {
			reg.recordBind(k, v)
		}
		reg.lastSession = resume.LastSession
		nextPaneID.Store(resume.NextPaneID)
		for i := range resume.Sessions {
			ss := resume.Sessions[i]
			s := newSession(ss.Name)
			reg.sessions[ss.Name] = s
			go s.run(reg, ss.Cols, ss.Rows, "", "", &ss)
		}
		for _, fd := range resume.ParkedFDs {
			f := os.NewFile(uintptr(fd), "parked")
			if c, err := net.FileConn(f); err == nil {
				go acceptConn(reg, c)
			}
			f.Close()
		}
	}

	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		if uc, ok := conn.(*net.UnixConn); ok {
			if f, err := uc.File(); err == nil && reg.park(f) {
				continue // upgrade in flight: fd goes to the new image
			} else if f != nil {
				f.Close()
			}
		}
		go acceptConn(reg, conn)
	}
}

// acceptConn reads the client's attach request, hands the connection off to
// the named session's owner goroutine, then relays that connection's
// input/resize/close as events to it. It does not itself own any session
// state.
func acceptConn(reg *registry, conn net.Conn) {
	// A gob decoder reads a bufio.Reader exactly message by message, so after
	// ProxyEnv the buffered bytes can be handed to a fresh decoder intact.
	br := bufio.NewReader(conn)
	dec := gob.NewDecoder(br)
	enc := gob.NewEncoder(conn)

	var msg proto.ClientMsg
	var proxyEnv *proto.ProxyEnv
	for {
		msg = proto.ClientMsg{}
		if err := dec.Decode(&msg); err != nil {
			// A connect-then-immediately-hang-up with no message is a health
			// check (auto-spawn's probeSocket), not an error worth logging.
			if err != io.EOF {
				log.Printf("expected attach or list message: %v", err)
			}
			conn.Close()
			return
		}
		if msg.ProxyEnv == nil || proxyEnv != nil {
			break
		}
		// The proxy's peer starts its own gob stream after this message.
		proxyEnv = msg.ProxyEnv
		dec = gob.NewDecoder(br)
	}

	if msg.List != nil {
		enc.Encode(&proto.ServerMsg{SessionList: &proto.SessionList{Sessions: reg.list()}})
		conn.Close()
		return
	}
	if msg.KillSession != nil {
		if s, ok := reg.get(msg.KillSession.Name); ok {
			s.kill()
			enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: true}})
		} else {
			enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: false, Err: "no such session: " + msg.KillSession.Name}})
		}
		conn.Close()
		return
	}
	if msg.Caps != nil {
		enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: true, Out: strconv.Itoa(proto.Version)}})
		conn.Close()
		return
	}
	if msg.HasSession != nil {
		_, ok := reg.get(msg.HasSession.Name)
		if ok {
			enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: true}})
		} else {
			enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: false, Err: "no such session: " + msg.HasSession.Name}})
		}
		conn.Close()
		return
	}
	if msg.NewSession != nil {
		// Detached create: spawn the session's owner goroutine without attaching.
		// Seed a default grid (80x24); the first real attach resizes it.
		ns, err := reg.resolveGroup(msg.NewSession.Name, true, 80, 24, msg.NewSession.Cwd, msg.NewSession.GroupTarget)
		if err != nil {
			enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: false, Err: err.Error()}})
		} else {
			// Out names the session, which matters when the name was auto-picked.
			enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: true, Out: ns.name}})
		}
		conn.Close()
		return
	}
	if msg.Watch != nil {
		reg.watch(conn, dec, enc)
		return
	}
	if msg.Upgrade != nil {
		enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: true}})
		conn.Close()
		if err := reg.upgrade(reg.lnFile); err != nil {
			log.Printf("gtmux: upgrade failed: %v", err)
			reg.mu.Lock()
			reg.upgrading = false
			parked := reg.parked
			reg.parked = nil
			sessions := make([]*session, 0, len(reg.sessions))
			for _, s := range reg.sessions {
				sessions = append(sessions, s)
			}
			reg.mu.Unlock()
			for _, s := range sessions { // lift the dump freeze so they serve again
				s.events <- unfreezeEvent{}
			}
			for _, f := range parked { // serve what we parked ourselves
				if c, err := net.FileConn(f); err == nil {
					go acceptConn(reg, c)
				}
				f.Close()
			}
		}
		return
	}
	if msg.KillServer != nil {
		enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: true}})
		conn.Close()
		// Whole-daemon shutdown: the panes die with the process, which is
		// exactly what kill-server means. os.Exit skips the listener's
		// deferred Close, so remove the socket ourselves — otherwise it's
		// left orphaned and `gtmux list` dials it into "connection refused".
		os.Remove(proto.SockPath())
		os.Exit(0)
	}
	if msg.Command != nil && len(msg.Command.Args) > 0 && msg.Command.Args[0] == "wait-for" {
		// wait-for is a server-global sync primitive, not a session command:
		// handle it here in the connection goroutine (where blocking is fine).
		if err := reg.waitFor(msg.Command.Args[1:]); err != nil {
			enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: false, Err: err.Error()}})
		} else {
			enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: true}})
		}
		conn.Close()
		return
	}
	if msg.Command != nil {
		// A `-t sess:...` target overrides which session the command acts on
		// (tmux's cross-session addressing): route the whole command to that
		// session's goroutine, where the window.pane part resolves locally. Safe
		// here — this is the connection goroutine, not a session goroutine, so no
		// goroutine-to-goroutine deadlock.
		sess := msg.Command.Session
		if ts := targetSession(msg.Command.Args); ts != "" {
			sess = ts
		}
		if s, ok := reg.get(sess); ok {
			out, errText := s.command(msg.Command.Args)
			if errText != "" {
				enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: false, Err: errText}})
			} else {
				enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: true, Out: out}})
			}
		} else {
			enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: false, Err: "no such session: " + sess}})
		}
		conn.Close()
		return
	}
	if msg.Workspace != nil {
		// A request that came through `gtmux proxy` and carries no environment
		// builds with this machine's own agent, never the sender's.
		if len(msg.Workspace.Env) == 0 && proxyEnv != nil {
			msg.Workspace.Env = map[string]string{"SSH_AUTH_SOCK": proxyEnv.Env["SSH_AUTH_SOCK"]}
		}
		if rep, err := reg.handleWorkspace(msg.Workspace); err != nil {
			enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: false, Err: err.Error()}})
		} else {
			enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: true}, Workspace: rep})
		}
		conn.Close()
		return
	}
	if msg.RenameSession != nil {
		if err := reg.rename(msg.RenameSession.Old, msg.RenameSession.New); err != nil {
			enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: false, Err: err.Error()}})
		} else {
			enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: true}})
		}
		conn.Close()
		return
	}
	if msg.Attach == nil {
		log.Printf("expected attach or list message, got neither")
		conn.Close()
		return
	}

	s, err := reg.resolveGroup(msg.Attach.Session, msg.Attach.Create, msg.Attach.Cols, msg.Attach.Rows, msg.Attach.Cwd, msg.Attach.GroupTarget)
	if err != nil {
		enc.Encode(&proto.ServerMsg{Ack: &proto.Ack{Ok: false, Err: err.Error()}})
		conn.Close()
		return
	}
	env := msg.Attach.Env
	if len(env) == 0 && proxyEnv != nil {
		env = proxyEnv.Env
	}
	epoch := s.attach(conn, enc, msg.Attach.Cols, msg.Attach.Rows, msg.Attach.StatusCmds, msg.Attach.StatusInterval, env, msg.Attach.ReadOnly, msg.Attach.WantSnapshot)

	for {
		var m proto.ClientMsg
		if err := dec.Decode(&m); err != nil {
			s.events <- clientGone{epoch: epoch}
			return
		}
		switch {
		case m.ImagePaste != nil:
			if !msg.Attach.ReadOnly {
				// Finish the write on this connection before reading subsequent
				// keys. Disk I/O never holds up the session or other clients.
				e := prepareImagePaste(epoch, m.ImagePaste)
				select {
				case s.events <- e:
				case <-s.gone:
					if e.path != "" {
						os.Remove(e.path)
					}
					return
				}
			}
		case m.Input != nil:
			s.events <- clientInput{epoch: epoch, data: m.Input.Data}
		case m.Mouse != nil:
			s.events <- clientMouse{epoch: epoch, cb: m.Mouse.Cb, x: m.Mouse.X, y: m.Mouse.Y, press: m.Mouse.Press}
		case m.ResizeBorder != nil:
			s.events <- resizeBorderEvent{epoch: epoch, index: m.ResizeBorder.Index, pos: m.ResizeBorder.Pos}
		case m.CopyDrag != nil:
			s.events <- copyDragEvent{epoch: epoch, paneID: m.CopyDrag.PaneID, row: m.CopyDrag.Row, col: m.CopyDrag.Col}
		case m.Preview != nil:
			s.events <- previewRequestEvent{epoch: epoch, target: m.Preview.Target}
		case m.Ping != nil:
			s.events <- pingEvent{epoch: epoch, sent: m.Ping.Sent}
		case m.Resize != nil:
			s.events <- clientResize{epoch: epoch, cols: m.Resize.Cols, rows: m.Resize.Rows}
		case m.SetPaste != nil:
			s.events <- setPasteEvent{text: m.SetPaste.Text, pipe: m.SetPaste.Pipe}
		case m.Action != nil:
			// A keybind whose command carries a `-t sess:...` target routes to
			// that session (tmux's cross-session keybinds). Run on the connection
			// goroutine via command() — not a session goroutine, so no deadlock.
			// Same-session (or overlay-opening) actions take the local path so the
			// acting epoch is known for client-targeted replies. (switch-client
			// is exempt inside targetSession: its -t names where the CLIENT goes.)
			if ts := targetSession(m.Action.Args); ts != "" && ts != s.name && !killSessionFlags(m.Action.Args) {
				if peer, ok := reg.get(ts); ok {
					peer.command(m.Action.Args)
				}
			} else {
				s.events <- actionEvent{epoch: epoch, args: m.Action.Args}
			}
		}
	}
}

// killSessionFlags reports a kill-session carrying -A/-D/-S: those only apply
// to the current session, so the session path rejects them with an error
// instead of forwarding them to the -t peer.
func killSessionFlags(args []string) bool {
	if len(args) == 0 || args[0] != "kill-session" {
		return false
	}
	for _, a := range args[1:] {
		if a == "-A" || a == "-D" || a == "-S" {
			return true
		}
	}
	return false
}
