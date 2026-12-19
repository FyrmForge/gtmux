package client

import (
	"encoding/gob"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/FyrmForge/gtmux/internal/config"
	"github.com/FyrmForge/gtmux/internal/emu"
	"github.com/FyrmForge/gtmux/internal/proto"
)

// Status of a machine in the background feed, as gtmux.hosts() reports it.
const (
	statusConnecting   = "connecting"
	statusOnline       = "online"
	statusOffline      = "offline"
	statusLogin        = "login_needed"
	statusNotInstalled = "not_installed"
	statusVersion      = "version_mismatch"
)

// Retry pacing of the feed. Vars so tests can shrink them.
var (
	feedOfflineMax = 30 * time.Second // offline backs off from backoffMin up to this
	feedLoginMin   = 5 * time.Minute  // failed logins can trip fail2ban: go slowly
	feedLoginMax   = 10 * time.Minute
	feedRare       = time.Minute // not installed, version mismatch: only a human fixes those
	feedLocalPoll  = 2 * time.Second
	feedRepaint    = 500 * time.Millisecond // at most one widget repaint per this
)

// backoffTo is d doubled n-1 times, capped at limit.
func backoffTo(d, limit time.Duration, n int) time.Duration {
	for i := 1; i < n && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}

// feedDelay is the pause before the next dial after n failures in a row with
// the same status.
func feedDelay(status string, n int) time.Duration {
	switch status {
	case statusNotInstalled, statusVersion:
		return feedRare
	case statusLogin:
		return backoffTo(feedLoginMin, feedLoginMax, n)
	}
	return backoffTo(backoffMin, feedOfflineMax, n)
}

// localOldReason is shown for a local daemon older than this client.
const localOldReason = "server is older than this gtmux: run `gtmux upgrade`"

// feedStatusOf turns a failed dial into a status and a short reason.
func feedStatusOf(err error) (status, reason string) {
	var ln *LoginNeededError
	var ni *NotInstalledError
	var ve *VersionError
	var oe *OfflineError
	switch {
	case errors.As(err, &ln):
		return statusLogin, "sign in needed"
	case errors.As(err, &ni):
		return statusNotInstalled, "gtmux not found there"
	case errors.As(err, &ve):
		switch {
		case ve.Remote == 0:
			return statusVersion, "gtmux there is too old"
		case ve.RemoteOlder:
			return statusVersion, "gtmux there is older"
		}
		return statusVersion, "gtmux there is newer"
	case errors.As(err, &oe):
		return statusOffline, shorten(oe.Msg)
	}
	return statusOffline, shorten(err.Error())
}

func shorten(s string) string {
	if r := []rune(s); len(r) > 80 {
		return string(r[:80])
	}
	return s
}

// hostState is what the feed knows about one machine.
type hostState struct {
	status string
	reason string
	snap   *proto.StateSnapshot // nil unless online and connected
	// tr classifies this machine's panes only: pane ids repeat across machines.
	// Its changes are dropped, only the attached machine fires events.
	tr agentTracker
}

// feeds runs one background watch per machine and keeps what they report. It
// lives outside the compositor, which is rebuilt on every switch.
//
// mu is a leaf lock: lock order is cfgMu -> compMu -> mu, encMu apart. It is
// never held across I/O or while calling onChange or onPreview, so a widget
// hook (which runs under compMu) reads state without ever waiting on a network.
type feeds struct {
	mu        sync.Mutex
	dial      func(machine) (io.ReadWriteCloser, error)
	onChange  func()                              // repaint widgets; called without mu
	onPreview func(full string, lines []emu.Line) // called without mu
	defs      []config.AgentDef
	byKey     map[string]*feed
	closed    bool
	repaint   *time.Timer // non-nil while a coalesced repaint is waiting
}

func newFeeds(dial func(machine) (io.ReadWriteCloser, error), onChange func(), onPreview func(string, []emu.Line)) *feeds {
	return &feeds{dial: dial, onChange: onChange, onPreview: onPreview, byKey: map[string]*feed{}}
}

// feed is the watch of one machine: one goroutine (run) dials, serves and
// backs off until stop. serve adds a second one per connection.
type feed struct {
	fs *feeds
	m  machine
	// Guarded by fs.mu.
	st       hostState
	conn     io.Closer // the live connection, nil between dials
	stopping bool
	prev     struct{ local, full string } // the last preview asked on this connection

	wake chan struct{} // a preview request is waiting in prev
	kick chan struct{} // retry now: cuts a backoff short
	quit chan struct{}
	done chan struct{} // closed when run has returned
}

// keyOf identifies a machine: "" is this one.
func keyOf(m machine) string {
	if !isRemote(m) {
		return ""
	}
	return machineName(m)
}

// watchList is the machines to watch, in display order: local first, then the
// config order (entries that are this machine are local), then the attached
// machine when it is not configured. No hosts configured means no watches.
func watchList(hosts []machine, cur machine) []machine {
	if len(hosts) == 0 {
		return nil
	}
	out := []machine{{}}
	for _, h := range hosts {
		if !h.Self {
			out = append(out, h)
		}
	}
	if isRemote(cur) && findHost(hosts, cur.Name) == nil {
		out = append(out, cur)
	}
	return out
}

// reconcile starts and stops watches so they match hosts and the attached
// machine: new machines start, gone ones stop, changed ones restart.
func (fs *feeds) reconcile(hosts []machine, cur machine) {
	var stale []*feed
	changed := false
	fs.mu.Lock()
	if fs.closed {
		fs.mu.Unlock()
		return
	}
	keep := map[string]bool{}
	for _, m := range watchList(hosts, cur) {
		k := keyOf(m)
		keep[k] = true
		if f := fs.byKey[k]; f != nil {
			if f.m == m {
				continue
			}
			stale = append(stale, f)
		}
		f := &feed{
			fs: fs, m: m, st: hostState{status: statusConnecting},
			wake: make(chan struct{}, 1), kick: make(chan struct{}, 1), quit: make(chan struct{}), done: make(chan struct{}),
		}
		fs.byKey[k] = f
		go f.run()
		changed = true
	}
	for k, f := range fs.byKey {
		if !keep[k] {
			stale = append(stale, f)
			delete(fs.byKey, k)
			changed = true
		}
	}
	fs.mu.Unlock()
	for _, f := range stale {
		f.stop()
	}
	if changed {
		fs.changed()
	}
}

// close stops every watch and waits for them. The feeds are unusable after.
func (fs *feeds) close() {
	fs.mu.Lock()
	fs.closed = true
	all := fs.byKey
	fs.byKey = map[string]*feed{}
	if fs.repaint != nil {
		fs.repaint.Stop()
	}
	fs.mu.Unlock()
	for _, f := range all {
		f.stop()
	}
}

// setAgents installs the gtmux.agents{} definitions the classifiers use.
func (fs *feeds) setAgents(defs []config.AgentDef) {
	fs.mu.Lock()
	fs.defs = defs
	fs.mu.Unlock()
}

// changed asks for a widget repaint, at most one per feedRepaint.
func (fs *feeds) changed() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.closed || fs.repaint != nil || fs.onChange == nil {
		return
	}
	fs.repaint = time.AfterFunc(feedRepaint, func() {
		fs.mu.Lock()
		fs.repaint = nil
		closed := fs.closed
		fs.mu.Unlock()
		if !closed {
			fs.onChange()
		}
	})
}

// update takes a snapshot from f's connection.
func (fs *feeds) update(f *feed, snap *proto.StateSnapshot) {
	fs.mu.Lock()
	f.st.status, f.st.reason, f.st.snap = statusOnline, "", snap
	f.st.tr.agentDefs = fs.defs
	f.st.tr.detectAgentStates(snap)
	f.st.tr.drainAgentChanges()
	fs.mu.Unlock()
	fs.changed()
}

// down records that f has no connection: the name stays, the sessions go.
func (fs *feeds) down(f *feed, status, reason string) {
	fs.mu.Lock()
	same := f.st.status == status && f.st.reason == reason && f.st.snap == nil
	f.st = hostState{status: status, reason: reason}
	fs.mu.Unlock()
	if !same {
		fs.changed()
	}
}

// status is the state of m's watch, "" when there is none.
func (fs *feeds) status(m machine) string {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if f := fs.byKey[keyOf(m)]; f != nil {
		return f.st.status
	}
	return ""
}

// kick makes m's watch retry now instead of waiting out its backoff.
func (fs *feeds) kick(m machine) {
	fs.mu.Lock()
	f := fs.byKey[keyOf(m)]
	fs.mu.Unlock()
	if f != nil {
		select {
		case f.kick <- struct{}{}:
		default:
		}
	}
}

// preview asks m's watch connection for a screen. local is the target as that
// machine's server knows it, full what the caller will match the reply
// against. False when that machine has no live connection.
func (fs *feeds) preview(m machine, local, full string) bool {
	fs.mu.Lock()
	f := fs.byKey[keyOf(m)]
	if f == nil || f.conn == nil || f.st.status != statusOnline {
		fs.mu.Unlock()
		return false
	}
	f.prev.local, f.prev.full = local, full
	fs.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
	return true
}

// previewReply paints only for the request this connection last made, so a
// reply can never be taken for another machine's.
func (f *feed) previewReply(p *proto.Preview) {
	f.fs.mu.Lock()
	full := ""
	if f.prev.local != "" && f.prev.local == p.Target {
		full = f.prev.full
	}
	f.fs.mu.Unlock()
	if full != "" && f.fs.onPreview != nil {
		f.fs.onPreview(full, p.Lines)
	}
}

// others is the sessions of every online machine but cur, in display order, for
// a session picker. A machine that is not online has none to list. This
// computer is named by its hostname, as the sidebar does.
func (fs *feeds) others(hosts []machine, cur machine) []farMachine {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	var out []farMachine
	before := true
	for _, m := range watchList(hosts, cur) {
		if sameMachine(m, cur) {
			before = false
			continue
		}
		f := fs.byKey[keyOf(m)]
		if f == nil || f.st.status != statusOnline || f.st.snap == nil {
			continue
		}
		fm := farMachine{m: m, label: machineName(m), beforeAttached: before}
		if !isRemote(m) {
			fm.label = config.Hostname()
		}
		for _, s := range f.st.snap.Sessions {
			fm.sessions = append(fm.sessions, s.Name)
		}
		if len(fm.sessions) > 0 {
			out = append(out, fm)
		}
	}
	return out
}

// view is gtmux.hosts(): a copy of every watched machine in display order.
// cur is the attached machine.
func (fs *feeds) view(hosts []machine, cur machine) []config.HostView {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	var out []config.HostView
	for _, m := range watchList(hosts, cur) {
		hv := config.HostView{
			Name:     machineName(m),
			Hostname: m.Hostname,
			Status:   statusConnecting,
			Attached: sameMachine(m, cur),
			Local:    !isRemote(m),
		}
		if hv.Local {
			hv.Name, hv.Hostname = "local", config.Hostname()
		}
		f := fs.byKey[keyOf(m)]
		if f == nil {
			out = append(out, hv)
			continue
		}
		hv.Status, hv.Reason = f.st.status, f.st.reason
		if snap := f.st.snap; snap != nil {
			hv.Options = make(map[string]string, len(snap.Options))
			for k, v := range snap.Options {
				hv.Options[k] = v
			}
			for _, s := range snap.Sessions {
				sv := config.SessionView{
					Name: s.Name, Target: qualify(m, s.Name),
					Windows: len(s.Windows), Attached: s.Attached,
				}
				for _, w := range s.Windows {
					for _, p := range w.Panes {
						if st, ok := f.st.tr.agentState[p.ID]; ok {
							sv.Agents = append(sv.Agents, config.AgentView{
								ID: p.ID, Command: p.Command, Title: p.Title,
								State: st, Window: w.Index, Number: p.Number,
							})
						}
					}
				}
				hv.Sessions = append(hv.Sessions, sv)
			}
		}
		out = append(out, hv)
	}
	return out
}

var errFeedStopped = errors.New("feed stopped")

func (f *feed) stopped() bool {
	select {
	case <-f.quit:
		return true
	default:
		return false
	}
}

// stop ends the watch and waits for its goroutines.
func (f *feed) stop() {
	f.fs.mu.Lock()
	first := !f.stopping
	f.stopping = true
	c := f.conn
	f.fs.mu.Unlock()
	if first {
		close(f.quit)
		if c != nil {
			c.Close()
		}
	}
	<-f.done
}

// sleep waits d, false if the watch was stopped meanwhile.
func (f *feed) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-f.kick:
		return true
	case <-f.quit:
		return false
	}
}

// dialOnce dials without blocking the stop: a dial still running when the watch
// ends closes what it gets by itself (it is bounded by dialTimeout).
func (f *feed) dialOnce() (io.ReadWriteCloser, error) {
	type result struct {
		conn io.ReadWriteCloser
		err  error
	}
	res := make(chan result, 1)
	go func() {
		c, err := f.fs.dial(f.m)
		res <- result{c, err}
	}()
	select {
	case r := <-res:
		return r.conn, r.err
	case <-f.quit:
		go func() {
			if r := <-res; r.conn != nil {
				r.conn.Close()
			}
		}()
		return nil, errFeedStopped
	}
}

// run dials, serves and retries until stopped. Local is polled cheaply and a
// missing daemon reads as online with no sessions: the feed never starts one.
func (f *feed) run() {
	defer close(f.done)
	local := !isRemote(f.m)
	last, n := "", 0
	for {
		conn, err := f.dialOnce()
		if f.stopped() {
			if conn != nil {
				conn.Close()
			}
			return
		}
		got := false
		var status, reason string
		switch {
		case err == nil:
			got = f.serve(conn)
			if f.stopped() {
				return
			}
			status, reason = statusOffline, "connection lost"
		default:
			status, reason = feedStatusOf(err)
		}
		if status != last {
			last, n = status, 0
		}
		if got {
			n = 0
		}
		n++
		delay := feedDelay(status, n)
		if local {
			status, reason = statusOnline, "no server running"
			if err == nil && !got && daemonVersion() == 0 {
				// It accepted the connection and hung up: a daemon from before
				// the feed existed, still running under a newer binary.
				status, reason = statusVersion, localOldReason
			}
			delay = feedLocalPoll
			if got { // the daemon restarted (upgrade): come back quickly
				delay = backoffMin
			}
		}
		f.fs.down(f, status, reason)
		if !f.sleep(delay) {
			return
		}
	}
}

// serve runs one connection: it asks for the feed, then reads until the link
// ends. Reports whether a snapshot ever arrived.
func (f *feed) serve(conn io.ReadWriteCloser) (got bool) {
	fs := f.fs
	fs.mu.Lock()
	if f.stopping {
		fs.mu.Unlock()
		conn.Close()
		return false
	}
	f.conn = conn
	f.prev.local, f.prev.full = "", ""
	fs.mu.Unlock()
	defer func() {
		fs.mu.Lock()
		f.conn = nil
		fs.mu.Unlock()
	}()

	enc := gob.NewEncoder(conn)
	if enc.Encode(&proto.ClientMsg{Watch: &proto.WatchRequest{}}) != nil {
		conn.Close()
		return false
	}
	var mon linkMon
	mon.recv(time.Now())
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		f.write(conn, enc, &mon, done)
	}()
	dec := gob.NewDecoder(conn)
	for {
		var msg proto.ServerMsg
		if dec.Decode(&msg) != nil {
			break
		}
		mon.recv(time.Now())
		switch {
		case msg.Pong != nil:
			mon.ponged(msg.Pong.Sent, time.Now())
		case msg.Feed != nil:
			got = true
			fs.update(f, msg.Feed)
		case msg.Preview != nil:
			f.previewReply(msg.Preview)
		}
	}
	close(done)
	conn.Close()
	wg.Wait()
	return got
}

// write is the connection's only writer: pings (remote links only, with the
// watchdog that gives up on a silent one) and preview requests.
func (f *feed) write(conn io.Closer, enc *gob.Encoder, mon *linkMon, done <-chan struct{}) {
	defer conn.Close() // a failed write must wake the reader
	var tick <-chan time.Time
	if isRemote(f.m) {
		tk := time.NewTicker(pingEvery)
		defer tk.Stop()
		tick = tk.C
	}
	send := func(m *proto.ClientMsg) bool {
		// A write into a pipe nobody drains blocks: closing frees it.
		t := time.AfterFunc(deadAfter, func() { conn.Close() })
		defer t.Stop()
		return enc.Encode(m) == nil
	}
	for {
		select {
		case <-done:
			return
		case <-tick:
			if _, dead := mon.health(time.Now()); dead {
				return
			}
			if !send(&proto.ClientMsg{Ping: &proto.Ping{Sent: mon.pinged(time.Now())}}) {
				return
			}
		case <-f.wake:
			f.fs.mu.Lock()
			local := f.prev.local
			f.fs.mu.Unlock()
			if local != "" && !send(&proto.ClientMsg{Preview: &proto.PreviewRequest{Target: local}}) {
				return
			}
		}
	}
}

// previewTarget splits a gtmux.preview target for a client attached to cur.
// local is what that machine's own server understands; m is where to ask,
// cross is false when that is the attached machine (the target goes over the
// main connection, with any prefix naming it stripped).
func previewTarget(target string, hosts []machine, cur machine) (m machine, local string, cross bool) {
	t, err := parseTarget(target, withCurrent(hosts, cur), func(string) bool { return false }, false)
	if err != nil || t.Current || sameMachine(t.Machine, cur) {
		if err == nil && !t.Current {
			target = t.Session
			if t.Pane != "" {
				target += ":" + t.Pane
			}
		}
		return cur, target, false
	}
	local = t.Session
	if t.Pane != "" {
		local += ":" + t.Pane
	}
	return t.Machine, local, true
}
