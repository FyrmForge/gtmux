package client

import (
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/gtmux/internal/config"
	"github.com/FyrmForge/gtmux/internal/proto"
)

// noticeTTL is how long a failed switch stays on the status row.
const noticeTTL = 4 * time.Second

// sameMachine reports whether a and b are the same machine. Every spelling of
// "this laptop" is one machine; remote ones are told apart by name, so a
// reloaded config that tweaks a host's settings still means the same machine.
func sameMachine(a, b machine) bool {
	if isRemote(a) != isRemote(b) {
		return false
	}
	return !isRemote(a) || machineName(a) == machineName(b)
}

// machineKey is the name the sidebar uses for m: "local" for this laptop.
func machineKey(m machine) string {
	if !isRemote(m) {
		return "local"
	}
	return machineName(m)
}

// machineByName finds a configured machine, "local", or the attached one.
func machineByName(name string, hosts []machine, cur machine) (machine, bool) {
	if name == "local" {
		return machine{}, true
	}
	if h := findHost(withCurrent(hosts, cur), name); h != nil && !h.Self {
		return *h, true
	}
	return machine{}, false
}

// pickSession names the session an attach with no name lands in: the only one,
// else the first by name, else a new one.
func pickSession(m machine) (string, error) {
	list, err := listSessionsMode(m, isRemote(m))
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return createSession(m, "", "")
	}
	return slices.MinFunc(list, func(a, b proto.SessionInfo) int { return strings.Compare(a.Name, b.Name) }).Name, nil
}

// machineLabel is what a notice calls m.
func machineLabel(m machine) string {
	if !isRemote(m) {
		return "local"
	}
	return machineName(m)
}

// lastSwitch is the machine and session a cross-machine switch came from.
type lastSwitch struct {
	m       machine
	session string
}

// qualify writes machine:session, the form --return and exec'd attaches use.
func qualify(m machine, session string) string {
	if !isRemote(m) {
		return "local:" + session
	}
	return machineName(m) + ":" + session
}

// newHost resolves new_session_host (decision 15) to a machine. cur is what
// "current" means: the attached machine inside a client, local on the CLI.
func newHost(hosts []machine, setting string, cur machine) machine {
	switch setting {
	case "", "local":
		return machine{}
	case "current":
		return cur
	}
	if h := findHost(hosts, setting); h != nil && !h.Self {
		return *h
	}
	return machine{}
}

// route is a switch to another machine: where, which session, and what to
// focus there first (a pane id, or a window index).
type route struct {
	to      machine
	session string
	pane    string
	window  string
}

// routeSwitch looks at a switch-client -t X / switch-session X [window] action.
// cross is true when X names a machine other than cur; then r says where to go
// and the action must not reach the server. Otherwise act is what to send: the
// action itself, or with a prefix naming this very machine stripped, since the
// server only knows bare session names. -n, -p, -T and the rest pass through.
func routeSwitch(action []string, hosts []machine, cur machine) (r route, cross bool, act []string) {
	act = action
	i := -1
	switch {
	case len(action) >= 2 && action[0] == "switch-session":
		i = 1
	case len(action) > 0 && action[0] == "switch-client":
		for j := 1; j+1 < len(action); j++ {
			if action[j] == "-t" {
				i = j + 1
				break
			}
		}
	}
	if i < 0 {
		return
	}
	hosts = withCurrent(hosts, cur)
	// No local lookup: this runs on the input and receive goroutines. A name
	// that only a local session owns therefore means the current machine.
	t, err := parseTarget(action[i], hosts, func(string) bool { return false }, false)
	if err != nil || t.Current {
		return
	}
	if sameMachine(t.Machine, cur) {
		v := t.Session
		if t.Pane != "" {
			v += ":" + t.Pane
		}
		act = slices.Clone(action)
		act[i] = v
		return
	}
	r = route{to: t.Machine, session: t.Session, pane: t.Pane}
	if action[0] == "switch-session" && len(action) > i+1 {
		r.window = action[i+1]
	}
	return r, true, action
}

// withCurrent adds cur to hosts when it came from the command line and is not
// configured, so "foo:api" while attached to foo means this machine.
func withCurrent(hosts []machine, cur machine) []machine {
	if isRemote(cur) && findHost(hosts, cur.Name) == nil {
		return append(slices.Clone(hosts), cur)
	}
	return hosts
}

// isLast is switch-client -l (and no -t): back to where the client came from.
func isLast(action []string) bool {
	return len(action) > 0 && action[0] == "switch-client" && slices.Contains(action[1:], "-l") && !slices.Contains(action[1:], "-t")
}

// newSessionArgs reads new-session's -s, -c and -t. nameAt is the index of the
// -s value in action, or -1.
func newSessionArgs(action []string) (name, dir string, group bool, nameAt int) {
	nameAt = -1
	for i := 1; i < len(action); i++ {
		switch action[i] {
		case "-s":
			if i+1 < len(action) {
				name, nameAt = action[i+1], i+1
				i++
			}
		case "-c":
			if i+1 < len(action) {
				dir = action[i+1]
				i++
			}
		case "-t":
			group = true
			i++
		}
	}
	return
}

// routeNewSession decides where new-session runs. A machine in -s wins
// ("devbox:api"); otherwise new_session_host. cross is true when that is not
// cur. When it is cur, act is the action with any machine prefix stripped.
func routeNewSession(action []string, cfg config.ClientConfig, cur machine) (to machine, name, dir string, cross bool, act []string) {
	act = action
	name, dir, group, at := newSessionArgs(action)
	if group {
		return cur, name, dir, false, act
	}
	if name != "" {
		if t, err := parseTarget(name, withCurrent(cfg.Hosts, cur), func(string) bool { return false }, false); err == nil && !t.Current {
			name = t.Session
			if sameMachine(t.Machine, cur) {
				act = slices.Clone(action)
				act[at] = name
				return cur, name, dir, false, act
			}
			return t.Machine, name, dir, true, act
		}
	}
	to = newHost(cfg.Hosts, cfg.NewSessionHost, cur)
	return to, name, dir, !sameMachine(to, cur), act
}

// checkSession is the prep of a plain switch: the session must exist on r.to,
// and a pane or window named with it is focused there first, as the server does
// for its own sessions. Background dials only: it never prompts.
func checkSession(r route) (string, error) {
	var msg *proto.ClientMsg
	switch {
	case r.pane != "":
		msg = &proto.ClientMsg{Command: &proto.CommandRequest{Session: r.session, Args: []string{"select-pane", "-t", r.pane}}}
	case r.window != "":
		msg = &proto.ClientMsg{Command: &proto.CommandRequest{Session: r.session, Args: []string{"select-window", "-t", r.window}}}
	default:
		msg = &proto.ClientMsg{HasSession: &proto.HasSessionRequest{Name: r.session}}
	}
	_, err := oneShotMode(r.to, msg, false)
	return r.session, err
}

// createSession is the prep of new-session on another machine: make it there,
// detached, and return its name (the server picks one when name is empty).
func createSession(to machine, name, dir string) (string, error) {
	ack, err := oneShotMode(to, &proto.ClientMsg{NewSession: &proto.NewSessionRequest{Name: name, Cwd: dir}}, false)
	if err != nil {
		return "", err
	}
	switch {
	case ack.Out != "":
		return ack.Out, nil
	case name != "":
		return name, nil
	}
	return "", errors.New("session created, but " + machineLabel(to) + " did not say its name (update gtmux there)")
}

// switcher moves the client to another machine without ever blocking the
// goroutine that asked. The connection in use stays live while a goroutine
// dials the new one; only when that is ready is it handed to the connect loop
// (take), and the old connection closed. A second start replaces a first one
// still in flight. mu is a leaf lock: nothing is called while holding it.
type switcher struct {
	mu      sync.Mutex
	gen     int
	done    bool
	live    io.Closer
	pending *handoff
	stop    chan struct{}

	dial   func(machine) (io.ReadWriteCloser, error)
	ensure func() error                          // starts the local daemon when it is the target
	say    func(text string, ttl time.Duration)  // a notice on the status row
	leave  func(m machine, session string) error // hand the terminal to an interactive attach
	// restore puts the terminal back if the dial goroutine panics.
	restore func()
}

// handoff is a connection ready to take over: a dialled, checked machine.
type handoff struct {
	m       machine
	session string
	conn    io.ReadWriteCloser
}

// needsHuman reports whether err wants a terminal: a password, a host key, an
// install or an update.
func needsHuman(err error) bool {
	var ln *LoginNeededError
	var ni *NotInstalledError
	var ve *VersionError
	return errors.As(err, &ln) || errors.As(err, &ni) || errors.As(err, &ve)
}

// start begins a move to m. prep runs on the new goroutine: it checks or
// creates the session on m and returns its name. interactive is the session
// name when the target is already known: a typed error that needs a human then
// hands the terminal to `gtmux attach` instead of showing a notice. A start
// while a handoff is already waiting to be taken is dropped.
func (s *switcher) start(m machine, label, interactive string, prep func() (string, error)) {
	s.mu.Lock()
	if s.done || s.pending != nil {
		s.mu.Unlock()
		return
	}
	s.gen++
	g := s.gen
	s.mu.Unlock()
	s.say(label, 0)
	restore := s.restore
	if restore == nil {
		restore = func() {}
	}
	go func() {
		defer guardPanic(restore)
		conn, session, err := s.connect(m, prep)
		s.mu.Lock()
		if s.gen != g || s.done { // replaced, or detached meanwhile
			s.mu.Unlock()
			if conn != nil {
				conn.Close()
			}
			return
		}
		if err != nil {
			s.mu.Unlock()
			if interactive != "" && needsHuman(err) {
				if lerr := s.leave(m, interactive); lerr == nil {
					return
				}
			}
			s.say(strings.TrimSpace(err.Error()), noticeTTL)
			return
		}
		s.pending = &handoff{m: m, session: session, conn: conn}
		live, stop := s.live, s.stop
		s.stop = nil
		s.mu.Unlock()
		if live != nil {
			live.Close() // unblocks the decode loop, which then takes the handoff
		}
		if stop != nil {
			close(stop)
		}
	}()
}

func (s *switcher) connect(m machine, prep func() (string, error)) (io.ReadWriteCloser, string, error) {
	if !isRemote(m) {
		if err := s.ensure(); err != nil {
			return nil, "", err
		}
	}
	session, err := prep()
	if err != nil {
		return nil, "", err
	}
	conn, err := s.dial(m)
	if err != nil {
		return nil, "", err
	}
	return conn, session, nil
}

// setLive records the connection the decode loop reads. A handoff that landed
// before this call closes it at once.
func (s *switcher) setLive(c io.Closer) {
	s.mu.Lock()
	s.live = c
	p := s.pending
	s.mu.Unlock()
	if p != nil {
		c.Close()
	}
}

// take returns the waiting handoff, if any, and clears it.
func (s *switcher) take() *handoff {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending
	s.pending, s.live = nil, nil
	return p
}

// detach ends the client: a dial in flight closes its connection when it
// finishes, a waiting handoff is closed now, and a reconnect is woken.
func (s *switcher) detach() {
	s.mu.Lock()
	s.done = true
	s.gen++
	p := s.pending
	s.pending = nil
	if s.stop != nil {
		close(s.stop)
		s.stop = nil
	}
	s.mu.Unlock()
	if p != nil {
		p.conn.Close()
	}
}

// offline returns a channel that closes when a reconnect should give up:
// detach, or a switch to another machine that became ready.
func (s *switcher) offline() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := make(chan struct{})
	if s.done || s.pending != nil {
		close(ch)
	} else {
		s.stop = ch
	}
	return ch
}

func (s *switcher) online() {
	s.mu.Lock()
	s.stop = nil
	s.mu.Unlock()
}

// nestedLocal reports whether attaching to the local daemon from here would
// render a session into itself ($GTMUX names this daemon's socket).
func nestedLocal() bool {
	g := os.Getenv("GTMUX")
	if g == "" {
		return false
	}
	sock, _, _ := strings.Cut(g, ",")
	return sock == proto.SockPath()
}
