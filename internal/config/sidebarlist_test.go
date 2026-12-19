package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	lua "github.com/yuin/gopher-lua"

	"github.com/FyrmForge/gtmux/internal/emu"
	"github.com/FyrmForge/gtmux/internal/proto"
)

// canvasText reads a rendered canvas back as lines of text, right-trimmed.
func canvasText(cv *Canvas) []string {
	out := make([]string, cv.H)
	for r := 0; r < cv.H; r++ {
		var b strings.Builder
		for c := 0; c < cv.W; c++ {
			g, _ := cv.At(c, r)
			if g.Char == 0 {
				b.WriteByte(' ')
				continue
			}
			b.WriteRune(g.Char)
		}
		out[r] = strings.TrimRight(b.String(), " ")
	}
	return out
}

// Unfocused, the caret IS the you-are-here marker: it follows whatever session
// the client is attached to, including a switch made outside the dock (a click,
// another keybind), not the last row the keyboard left it on.
func TestSidebarCaretTracksCurrentSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.lua")
	if err := os.WriteFile(path, []byte(`require("gtmux.sidebar"){ size = 24, title = false, spinner = false }`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, binds := LoadClient(path)
	defer binds.Close()
	w := lastWidget(cfg)

	attached := "three"
	binds.Hooks = WidgetHooks{
		Snapshot: func() *proto.StateSnapshot {
			return &proto.StateSnapshot{Sessions: []proto.SnapSession{
				{Name: "one", Windows: []proto.SnapWindow{{Index: 1, Active: true}}},
				{Name: "two", Windows: []proto.SnapWindow{{Index: 1, Active: true}}},
				{Name: "three", Windows: []proto.SnapWindow{{Index: 1, Active: true}}},
			}}
		},
		Context: func() map[string]string { return map[string]string{"session": attached, "pane": "%1"} },
	}

	caretRow := func(state *lua.LTable) (int, *lua.LTable) {
		cv, _, st, _ := binds.RunComponent(w.Component, state, 24, 14, emu.White, emu.Black, 0)
		for r, l := range canvasText(cv) {
			if strings.Contains(l, ">") {
				return r, st
			}
		}
		return -1, st
	}

	// First ever draw, keyboard never used: the caret is already on "three".
	row, state := caretRow(nil)
	cv, _, _, _ := binds.RunComponent(w.Component, state, 24, 14, emu.White, emu.Black, 0)
	if row < 0 || !strings.Contains(canvasText(cv)[row], "three") {
		t.Fatalf("caret row %d is not the attached session:\n%s", row, strings.Join(canvasText(cv), "\n"))
	}

	// Switched elsewhere (mouse click on a row, another bind): the caret follows.
	attached = "one"
	row, state = caretRow(state)
	cv, _, _, _ = binds.RunComponent(w.Component, state, 14, 14, emu.White, emu.Black, 0)
	if row < 0 || !strings.Contains(canvasText(cv)[row], "one") {
		t.Fatalf("caret stayed put after an outside switch; rows:\n%s", strings.Join(canvasText(cv), "\n"))
	}
}

// The two rules bracketing the attached session are lit; every other rule stays
// dim, so the active block reads as one band.
func TestSidebarActiveRulesLit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.lua")
	if err := os.WriteFile(path, []byte(`require("gtmux.sidebar"){ size = 24, title = false, spinner = false }`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, binds := LoadClient(path)
	defer binds.Close()
	binds.Hooks = WidgetHooks{
		Snapshot: func() *proto.StateSnapshot {
			return &proto.StateSnapshot{Sessions: []proto.SnapSession{
				{Name: "one", Windows: []proto.SnapWindow{{Index: 1, Active: true}}},
				{Name: "two", Windows: []proto.SnapWindow{{Index: 1, Active: true}}},
				{Name: "three", Windows: []proto.SnapWindow{{Index: 1, Active: true}}},
				{Name: "four", Windows: []proto.SnapWindow{{Index: 1, Active: true}}},
			}}
		},
		// Attached to "two": the rules above and below it are the lit pair.
		Context: func() map[string]string { return map[string]string{"session": "two", "pane": "%1"} },
	}
	cv, _, _, _ := binds.RunComponent(lastWidget(cfg).Component, nil, 24, 14, emu.White, emu.Black, 0)

	// The attached session's own name is the reference "lit" colour.
	var green emu.Color
	for r, l := range canvasText(cv) {
		if strings.Contains(l, " two") {
			g, _ := cv.At(4, r) // first letter of the session name
			green = g.FG
		}
	}
	var lit, dim int
	for r, l := range canvasText(cv) {
		if !strings.HasPrefix(l, "│ ──") { // the inset rules, not the box's own borders
			continue
		}
		g, _ := cv.At(2, r) // a dash cell inside the inset rule
		if g.FG == green {
			lit++
		} else {
			dim++
		}
	}
	if lit != 2 {
		t.Fatalf("lit rules = %d, want the 2 bracketing the attached session", lit)
	}
	if dim != 1 {
		t.Fatalf("dim rules = %d, want 1 (between three and four)", dim)
	}
}

// The sidebar is ONE list: every session, its agent panes nested beneath, a
// blank line between groups. The cursor lands on items, never on a spacer.
func TestSidebarUnifiedList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.lua")
	if err := os.WriteFile(path, []byte(`require("gtmux.sidebar"){ size = 24, title = false, spinner = false }`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, binds := LoadClient(path)
	defer binds.Close()
	w := lastWidget(cfg)

	binds.Hooks = WidgetHooks{
		Snapshot: func() *proto.StateSnapshot {
			return &proto.StateSnapshot{Sessions: []proto.SnapSession{
				{Name: "one", Windows: []proto.SnapWindow{{Index: 1, Active: true, Panes: []proto.PaneInfo{
					{Number: 1, ID: 11, Command: "claude", Title: "t"},
				}}}},
				{Name: "two", Windows: []proto.SnapWindow{{Index: 1, Active: true, Panes: []proto.PaneInfo{
					{Number: 1, ID: 22, Command: "codex", Title: "t"},
				}}}},
				{Name: "three", Windows: []proto.SnapWindow{{Index: 1, Active: true, Panes: []proto.PaneInfo{
					{Number: 1, ID: 33, Command: "zsh", Title: "t"},
				}}}},
			}}
		},
		Context:    func() map[string]string { return map[string]string{"session": "one", "pane": "%99"} },
		AgentState: func(int) string { return "idle" },
	}

	// The cursor is drawn even unfocused, so its position survives a blur.
	cv, _, state, _ := binds.RunComponent(w.Component, nil, 24, 14, emu.White, emu.Black, 0)
	got := canvasText(cv)
	if !strings.Contains(strings.Join(got, "\n"), ">") {
		t.Fatalf("unfocused dock drew no cursor:\n%s", strings.Join(got, "\n"))
	}
	// Sessions each carry their agent beneath them, one blank line per group.
	want := []string{"one", "! Claude", "two", "! Codex", "three"}
	joined := strings.Join(got, "\n")
	at := -1
	for _, frag := range want {
		i := strings.Index(joined, frag)
		if i <= at {
			t.Fatalf("expected %q after the previous entry, in order; got:\n%s", frag, joined)
		}
		at = i
	}

	// Focused: the cursor shows, and j/k walks items without stopping on a
	// spacer row (every stop is a line with content).
	state = binds.MarkFocused(state, true)
	for i := 0; i < 5; i++ {
		cv, _, state, _ = binds.RunComponent(w.Component, state, 24, 14, emu.White, emu.Black, 0)
		row := -1
		for r, l := range canvasText(cv) {
			if strings.Contains(l, ">") {
				row = r
			}
		}
		if row < 0 {
			t.Fatalf("focused dock drew no cursor on step %d:\n%s", i, strings.Join(canvasText(cv), "\n"))
		}
		if strings.TrimSpace(strings.ReplaceAll(canvasText(cv)[row], ">", "")) == "" {
			t.Fatalf("cursor parked on a blank spacer row on step %d", i)
		}
		binds.RunKey(w.OnKey, "j", state)
	}
}

// The cursor remembers the session NAME, not its index. Kill a session ABOVE
// the cursor and the list shifts up — an index-based cursor would then switch
// you to a session you never previewed.
func TestSidebarCursorSurvivesListShift(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.lua")
	if err := os.WriteFile(path, []byte(`require("gtmux.sidebar"){ size = 24, title = false, spinner = false }`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, binds := LoadClient(path)
	defer binds.Close()
	w := lastWidget(cfg)

	names := []string{"one", "two", "three", "four"}
	binds.Hooks = WidgetHooks{
		Snapshot: func() *proto.StateSnapshot {
			snap := &proto.StateSnapshot{}
			for _, n := range names {
				snap.Sessions = append(snap.Sessions, proto.SnapSession{
					Name: n, Windows: []proto.SnapWindow{{Index: 1, Active: true}}})
			}
			return snap
		},
		Context: func() map[string]string { return map[string]string{"session": "one", "pane": "%1"} },
	}

	_, _, state, _ := binds.RunComponent(w.Component, nil, 24, 20, emu.White, emu.Black, 0)
	state = binds.MarkFocused(state, true)
	_, _, state, _ = binds.RunComponent(w.Component, state, 24, 20, emu.White, emu.Black, 0)
	// Walk down to "two".
	for i := 0; i < 1; i++ {
		binds.RunKey(w.OnKey, "j", state)
		_, _, state, _ = binds.RunComponent(w.Component, state, 24, 20, emu.White, emu.Black, 0)
	}

	// A session above the cursor goes away; the list shifts up under it.
	names = []string{"two", "three", "four"}
	_, _, state, _ = binds.RunComponent(w.Component, state, 24, 20, emu.White, emu.Black, 0)

	ops, _ := binds.RunKey(w.OnKey, "Enter", state)
	var target string
	for _, op := range ops {
		if len(op.Action) == 3 && op.Action[0] == "switch-client" {
			target = op.Action[2]
		}
	}
	if target != "two" {
		t.Fatalf("Enter switched to %q, want the session the cursor was on (two)", target)
	}
}

// The list can be taller than the dock: walking down scrolls, instead of
// leaving the cursor on a row that isn't painted.
func TestSidebarCursorStaysVisible(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.lua")
	if err := os.WriteFile(path, []byte(`require("gtmux.sidebar"){ size = 24, title = false, spinner = false }`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, binds := LoadClient(path)
	defer binds.Close()
	w := lastWidget(cfg)

	binds.Hooks = WidgetHooks{
		Snapshot: func() *proto.StateSnapshot {
			snap := &proto.StateSnapshot{}
			for _, n := range []string{"s1", "s2", "s3", "s4", "s5", "s6", "s7", "s8"} {
				snap.Sessions = append(snap.Sessions, proto.SnapSession{
					Name: n, Windows: []proto.SnapWindow{{Index: 1, Active: true}}})
			}
			return snap
		},
		Context: func() map[string]string { return map[string]string{"session": "s1", "pane": "%1"} },
	}

	_, _, state, _ := binds.RunComponent(w.Component, nil, 24, 6, emu.White, emu.Black, 0)
	state = binds.MarkFocused(state, true)
	for i := 0; i < 6; i++ {
		binds.RunKey(w.OnKey, "j", state)
		var cv *Canvas
		cv, _, state, _ = binds.RunComponent(w.Component, state, 24, 6, emu.White, emu.Black, 0)
		if !strings.Contains(strings.Join(canvasText(cv), "\n"), ">") {
			t.Fatalf("cursor scrolled out of view after %d moves:\n%s", i+1, strings.Join(canvasText(cv), "\n"))
		}
	}
}

// Focused, the frame goes green: the ">" caret is one cell and easy to lose on
// a wide screen, so the border says which surface is eating your keys.
func TestSidebarBorderGreenWhenFocused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.lua")
	if err := os.WriteFile(path, []byte(`require("gtmux.sidebar"){ size = 24 }`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, binds := LoadClient(path)
	defer binds.Close()
	w := lastWidget(cfg)
	binds.Hooks = WidgetHooks{
		Snapshot: func() *proto.StateSnapshot {
			return &proto.StateSnapshot{Sessions: []proto.SnapSession{
				{Name: "one", Windows: []proto.SnapWindow{{Index: 1, Active: true}}},
			}}
		},
		Context: func() map[string]string { return map[string]string{"session": "one", "pane": "%1"} },
	}

	corner := func(state *lua.LTable) emu.Color {
		cv, _, _, _ := binds.RunComponent(w.Component, state, 24, 8, emu.White, emu.Black, 0)
		g, _ := cv.At(0, 0)
		return g.FG
	}

	_, _, st, _ := binds.RunComponent(w.Component, nil, 24, 8, emu.White, emu.Black, 0)
	if got := corner(st); got != emu.Cyan {
		t.Fatalf("unfocused border %v, want cyan", got)
	}
	if got := corner(binds.MarkFocused(st, true)); got != emu.Green {
		t.Fatalf("focused border %v, want green", got)
	}
}

// sort = "recent": current session on top, then this client's last-used order;
// never-visited sessions keep server order below.
func TestSidebarSortRecent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.lua")
	if err := os.WriteFile(path, []byte(`require("gtmux.sidebar"){ size = 24, title = false, spinner = false, sort = "recent" }`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, binds := LoadClient(path)
	defer binds.Close()
	w := lastWidget(cfg)

	attached := "two"
	binds.Hooks = WidgetHooks{
		Snapshot: func() *proto.StateSnapshot {
			var ss []proto.SnapSession
			for _, n := range []string{"one", "two", "three", "four"} {
				ss = append(ss, proto.SnapSession{Name: n, Windows: []proto.SnapWindow{{Index: 1, Active: true}}})
			}
			return &proto.StateSnapshot{Sessions: ss}
		},
		Context: func() map[string]string { return map[string]string{"session": attached, "pane": "%1"} },
	}
	var state *lua.LTable
	order := func() string {
		var cv *Canvas
		cv, _, state, _ = binds.RunComponent(w.Component, state, 24, 20, emu.White, emu.Black, 0)
		var names []string
		for _, l := range canvasText(cv)[2:] {
			for _, n := range []string{"one", "two", "three", "four"} {
				if strings.Contains(l, " "+n) {
					names = append(names, n)
				}
			}
		}
		return strings.Join(names, ",")
	}

	if got := order(); got != "two,one,three,four" {
		t.Fatalf("first draw: got %s", got)
	}
	attached = "four"
	order()
	attached = "three"
	if got := order(); got != "three,four,two,one" {
		t.Fatalf("after switches: got %s", got)
	}
}

// hostRig drives the sidebar with several machines. The attached machine is
// read live (snap, ctx), every other one comes from hosts, as in the client.
type hostRig struct {
	t        *testing.T
	binds    *ClientBinds
	w        WidgetSpec
	state    *lua.LTable
	hosts    []HostView
	attached string // machine key the live data belongs to
	session  string
	pane     string
	live     proto.StateSnapshot
	ops      []BindOp // everything the draws emitted since the last take
	h, wcols int
}

func newHostRig(t *testing.T, luaOpts string) *hostRig {
	t.Helper()
	path := filepath.Join(t.TempDir(), "client.lua")
	src := `gtmux.hostname = "laptop"
require("gtmux.sidebar"){ size = 25, title = false, spinner = false, ` + luaOpts + ` }`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, binds := LoadClient(path)
	t.Cleanup(binds.Close)
	r := &hostRig{t: t, binds: binds, w: lastWidget(cfg), attached: "local", h: 30, wcols: 25}
	binds.Hooks = WidgetHooks{
		Snapshot: func() *proto.StateSnapshot { return &r.live },
		Context: func() map[string]string {
			return map[string]string{"session": r.session, "pane": r.pane, "machine": r.attached}
		},
		AgentState: func(int) string { return "idle" },
		Hosts:      func() []HostView { return r.hosts },
	}
	return r
}

// sess is a live session with agent panes (pane id -> command).
func liveSession(name string, panes ...int) proto.SnapSession {
	s := proto.SnapSession{Name: name}
	w := proto.SnapWindow{Index: 1, Active: true}
	for i, id := range panes {
		w.Panes = append(w.Panes, proto.PaneInfo{Number: i + 1, ID: id, Command: "claude", Title: "t"})
	}
	s.Windows = []proto.SnapWindow{w}
	return s
}

func hostSession(machine, name string, panes ...int) SessionView {
	sv := SessionView{Name: name, Target: machine + ":" + name}
	for i, id := range panes {
		sv.Agents = append(sv.Agents, AgentView{ID: id, Command: "claude", Title: "t", State: "idle", Window: 1, Number: i + 1})
	}
	return sv
}

// draw paints once and returns the rows; the ops it emitted are kept in r.ops.
func (r *hostRig) draw() []string {
	return canvasText(r.drawCanvas())
}

func (r *hostRig) drawCanvas() *Canvas {
	r.t.Helper()
	cv, _, st, ops := r.binds.RunComponent(r.w.Component, r.state, r.wcols, r.h, emu.White, emu.Black, 0)
	r.state = st
	r.ops = append(r.ops, ops...)
	return cv
}

func (r *hostRig) focus() {
	r.draw()
	r.state = r.binds.MarkFocused(r.state, true)
	r.draw()
}

// key sends one key and returns what it asked for, then redraws.
func (r *hostRig) key(k string) (ops []BindOp, closed bool) {
	r.t.Helper()
	ops, closed = r.binds.RunKey(r.w.OnKey, k, r.state)
	r.draw()
	return
}

func (r *hostRig) takeOps() []BindOp {
	o := r.ops
	r.ops = nil
	return o
}

// commands are the run_command lines among ops.
func commands(ops []BindOp) []string {
	var out []string
	for _, op := range ops {
		if op.Command != "" {
			out = append(out, op.Command)
		}
	}
	return out
}

// switchTo is the switch-client target among ops, "" when none.
func switchTo(ops []BindOp) string {
	for _, op := range ops {
		if len(op.Action) == 3 && op.Action[0] == "switch-client" && op.Action[1] == "-t" {
			return op.Action[2]
		}
	}
	return ""
}

// rowName is the text of a drawn row without the border or cursor.
func rowName(l string) string {
	return strings.Trim(l, "│> ")
}

func (r *hostRig) cursorLine() string {
	cv := r.drawCanvas()
	for y, line := range canvasText(cv) {
		for x := 1; x <= 2; x++ {
			if g, _ := cv.At(x, y); g.Char == '>' && g.FG == emu.Green {
				return rowName(line)
			}
		}
	}
	return ""
}

// walk puts the cursor on the row whose text is want, by pressing j.
func (r *hostRig) walk(want string) {
	r.t.Helper()
	for i := 0; i < 60; i++ {
		r.key("k") // to the top first: walking only down could pass it
	}
	for i := 0; i < 60; i++ {
		if r.cursorLine() == want {
			return
		}
		r.key("j")
	}
	r.t.Fatalf("cursor never reached %q:\n%s", want, strings.Join(r.draw(), "\n"))
}

// twoMachines: laptop (this machine, attached, session api) and devbox, both
// with a session called api and the same pane ids.
func twoMachines(r *hostRig) {
	r.attached, r.session, r.pane = "local", "api", "%3"
	r.live = proto.StateSnapshot{Sessions: []proto.SnapSession{liveSession("api", 2, 3), liveSession("notes")}}
	r.hosts = []HostView{
		{Name: "local", Hostname: "laptop", Local: true, Attached: true, Status: "online"},
		{
			Name: "devbox", Status: "online",
			Sessions: []SessionView{hostSession("devbox", "api", 2, 3), hostSession("devbox", "web")},
		},
	}
}

func TestSidebarHostsEmptyShowsHostname(t *testing.T) {
	r := newHostRig(t, "")
	r.live = proto.StateSnapshot{Sessions: []proto.SnapSession{liveSession("api", 2), liveSession("notes")}}
	r.session, r.pane = "api", "%2"
	with := strings.Join(r.draw(), "\n")
	r.binds.Hooks.Hosts = nil // the hook was never installed
	if without := strings.Join(r.draw(), "\n"); with != without {
		t.Fatalf("an empty hosts list changed the drawing:\n%s\n--\n%s", with, without)
	}
	if rowName(r.draw()[1]) != "laptop" {
		t.Fatalf("missing local hostname:\n%s", with)
	}
}

func TestSidebarSectionsTwoMachinesSameNames(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	lines := r.draw()
	rows := strings.Join(lines, "\n")
	t.Logf("\n%s", rows)
	if rowName(lines[1]) != "laptop" || strings.Count(rows, "laptop") != 1 ||
		strings.Count(rows, "devbox") != 1 || !strings.Contains(rows, "│ devbox  ") {
		t.Fatalf("expected one plain heading per host:\n%s", rows)
	}
	order := []string{"laptop", "api", "Claude", "notes", "devbox", "api", "web"}
	at := 0
	for _, frag := range order {
		i := strings.Index(rows[at:], frag)
		if i < 0 {
			t.Fatalf("%q not found in order after offset %d:\n%s", frag, at, rows)
		}
		at += i + len(frag)
	}
	if strings.Contains(rows, "local") {
		t.Fatalf("the local header must show the hostname, not the word local:\n%s", rows)
	}
}

// Every status, long names and reasons: nothing runs past the dock and the
// words are the short ones.
func TestSidebarStatusesAndClipping(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	r.hosts = append(r.hosts,
		HostView{Name: "a-very-long-machine-name-indeed", Status: "online"},
		HostView{Name: "off", Status: "offline", Reason: "dial tcp 10.0.0.5:22: connect: connection refused after a long time"},
		HostView{Name: "conn", Status: "connecting"},
		HostView{Name: "login", Status: "login_needed"},
		HostView{Name: "noinst", Status: "not_installed"},
		HostView{Name: "old", Status: "version_mismatch"},
	)
	r.h = 40
	rows := r.draw()
	text := strings.Join(rows, "\n")
	t.Logf("\n%s", text)
	for _, want := range []string{"no sessions", "offline", "connecting", "login needed", "not installed", "update needed", "a-very-long-machine-…"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q:\n%s", want, text)
		}
	}
	for _, l := range rows {
		if n := len([]rune(l)); n > 25 {
			t.Errorf("row is %d columns wide: %q", n, l)
		}
	}
	// A reason never shows in the dock, but it must not break a header either.
	if strings.Contains(text, "dial tcp") {
		t.Errorf("the reason leaked into the dock:\n%s", text)
	}
}

func headerStyle(t *testing.T, r *hostRig, name string) emu.Color {
	t.Helper()
	cv, _, _, _ := r.binds.RunComponent(r.w.Component, r.state, r.wcols, r.h, emu.White, emu.Black, 0)
	for row, l := range canvasText(cv) {
		if strings.Contains(l, name) {
			g, _ := cv.At(strings.Index(l, name), row)
			return g.FG
		}
	}
	t.Fatalf("no row with %q", name)
	return 0
}

func TestSidebarHeaderColours(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	r.hosts = append(r.hosts,
		HostView{Name: "off", Status: "offline"},
		HostView{Name: "login", Status: "login_needed"},
		HostView{Name: "noinst", Status: "not_installed"},
	)
	r.h = 40
	online, off := headerStyle(t, r, "devbox"), headerStyle(t, r, "off")
	login, noinst := headerStyle(t, r, "login"), headerStyle(t, r, "noinst")
	session := headerStyle(t, r, "web")
	if online == session || off == online || login == online || login == off {
		t.Fatalf("headers are not told apart: online %v session %v off %v login %v", online, session, off, login)
	}
	if login != noinst {
		t.Errorf("login needed and not installed should share the act-here colour: %v %v", login, noinst)
	}
}

func TestSidebarPreviousSessionMarker(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	check := func(want string) {
		t.Helper()
		cv := r.drawCanvas()
		var markers []string
		host := ""
		for y, line := range canvasText(cv) {
			name := rowName(line)
			if name == "laptop" || name == "devbox" {
				host = name
			}
			if g, _ := cv.At(2, y); g.Char == '>' {
				colour := map[emu.Color]string{emu.Green: "green", emu.DarkGrey: "grey"}[g.FG]
				markers = append(markers, colour+" "+host+":"+name)
			}
		}
		if got := strings.Join(markers, ", "); got != want {
			t.Fatalf("markers %q, want %q", got, want)
		}
	}
	check("green laptop:api")
	r.session = "notes"
	check("grey laptop:api, green laptop:notes")
	r.focus()
	r.key("k")
	check("green laptop:api")
	r.key("j")
	check("grey laptop:api, green laptop:notes")
	r.state = r.binds.MarkFocused(r.state, false)
	r.attached, r.session = "devbox", "api"
	r.hosts[0].Attached, r.hosts[1].Attached = false, true
	r.hosts[0].Sessions = []SessionView{hostSession("local", "api"), hostSession("local", "notes")}
	r.live.Sessions = []proto.SnapSession{liveSession("api")}
	check("grey laptop:notes, green devbox:api")
}

func TestSidebarCursorWalksHeadersAndSessions(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	// Unfocused it sits on the current session; focusing keeps it there.
	if got := r.cursorLine(); got != "api" {
		t.Fatalf("cursor starts on %q, want the current session api", got)
	}
	r.focus()
	var stops []string
	for i := 0; i < 5; i++ {
		stops = append(stops, r.cursorLine())
		r.key("j")
	}
	if got, want := strings.Join(stops, ","), "api,notes,devbox,api,web"; got != want {
		t.Fatalf("stops %s, want %s", got, want)
	}
	r.key("k")
	r.key("k")
	if got := r.cursorLine(); got != "devbox" {
		t.Fatalf("k did not come back to the header: %q", got)
	}
}

// Enter on a session of the other machine switches with its machine prefix,
// and the session of the same name on this machine is a different row.
func TestSidebarEnterOnRemoteSessionAndPreview(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	r.focus()
	r.walk("devbox")
	r.key("j") // onto devbox:api
	r.takeOps()
	if r.cursorLine() != "api" {
		t.Fatalf("not on api:\n%s", strings.Join(r.draw(), "\n"))
	}
	ops, closed := r.key("Enter")
	if got := switchTo(ops); got != "devbox:api" || !closed {
		t.Fatalf("Enter went to %q (closed %v), want devbox:api", got, closed)
	}
}

func previewOf(ops []BindOp) *string {
	for _, op := range ops {
		if op.Preview != nil {
			return op.Preview
		}
	}
	return nil
}

func TestSidebarPreviewTargets(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	r.focus()
	r.walk("web")
	r.key("k")
	ops, _ := r.key("k") // the devbox header
	if p := previewOf(ops); p == nil || *p != "" {
		t.Fatalf("a header must clear the preview, got %v", p)
	}
	ops, _ = r.key("k") // notes: a session of the attached machine, no prefix
	if p := previewOf(ops); p == nil || *p != "notes" {
		t.Fatalf("preview on an attached session: %v", p)
	}
	r.key("j")
	r.key("j")
	ops, _ = r.key("j") // devbox:web
	if p := previewOf(ops); p == nil || *p != "devbox:web" {
		t.Fatalf("preview on a remote session: %v", p)
	}
}

// A feed update that adds or removes rows above the cursor must not move it.
func TestSidebarCursorStableWhenFeedChanges(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	r.focus()
	r.walk("web")
	// Rows appear above: devbox gains a session before web, laptop gains one.
	r.hosts[1].Sessions = []SessionView{hostSession("devbox", "aaa"), hostSession("devbox", "api", 2, 3), hostSession("devbox", "web")}
	r.live.Sessions = append([]proto.SnapSession{liveSession("zero")}, r.live.Sessions...)
	if got := r.cursorLine(); got != "web" {
		t.Fatalf("cursor jumped to %q", got)
	}
	// And rows vanish above it.
	r.hosts[1].Sessions = []SessionView{hostSession("devbox", "web")}
	r.live.Sessions = r.live.Sessions[2:]
	if got := r.cursorLine(); got != "web" {
		t.Fatalf("cursor jumped to %q after removal", got)
	}
	ops, _ := r.key("Enter")
	if got := switchTo(ops); got != "devbox:web" {
		t.Fatalf("Enter went to %q", got)
	}
}

// The cursor on devbox:api stays there when laptop's api (same name) changes.
func TestSidebarCursorKeyedByMachine(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	r.focus()
	r.walk("devbox")
	r.key("j") // devbox:api
	r.live.Sessions = []proto.SnapSession{liveSession("notes"), liveSession("api", 2, 3)}
	r.draw()
	ops, _ := r.key("Enter")
	if got := switchTo(ops); got != "devbox:api" {
		t.Fatalf("Enter went to %q, want devbox:api", got)
	}
}

func TestSidebarHeaderActions(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	r.hosts = append(r.hosts,
		HostView{Name: "empty", Status: "online"},
		HostView{Name: "gone", Status: "offline"},
		HostView{Name: "login", Status: "login_needed"},
		HostView{Name: "noinst", Status: "not_installed"},
		HostView{Name: "old", Status: "version_mismatch"},
		HostView{Name: "my box", Status: "connecting"},
	)
	r.h = 60
	r.focus()
	enter := func(header string) ([]BindOp, bool) {
		r.walk(header)
		return r.key("Enter")
	}

	// Never been on devbox: its first session.
	ops, closed := enter("devbox")
	if got := switchTo(ops); got != "devbox:api" || !closed {
		t.Fatalf("devbox first visit: %q closed=%v", got, closed)
	}
	// Visit devbox:web, come back; then devbox's header means web.
	r.attached, r.session = "devbox", "web"
	r.live = proto.StateSnapshot{Sessions: []proto.SnapSession{liveSession("web")}}
	r.hosts[0].Attached, r.hosts[1].Attached = false, true
	r.hosts[0].Sessions = []SessionView{hostSession("local", "api", 2, 3), hostSession("local", "notes")}
	r.draw()
	r.attached, r.session = "local", "api"
	r.live = proto.StateSnapshot{Sessions: []proto.SnapSession{liveSession("api", 2, 3), liveSession("notes")}}
	r.hosts[0].Attached, r.hosts[1].Attached = true, false
	r.draw()
	ops, _ = enter("devbox")
	if got := switchTo(ops); got != "devbox:web" {
		t.Fatalf("last used survived the switch? got %q, want devbox:web", got)
	}

	// The machine you are on: the most recent other session, not this one.
	ops, closed = enter("laptop")
	if got := switchTo(ops); got != "notes" || !closed {
		t.Fatalf("laptop header: %q closed=%v", got, closed)
	}

	// Nothing else to go to: just close the dock.
	r.live = proto.StateSnapshot{Sessions: []proto.SnapSession{liveSession("api", 2, 3)}}
	r.draw()
	ops, closed = enter("laptop")
	if len(ops) != 0 || !closed {
		t.Fatalf("lone session: ops %v closed=%v, want just close", ops, closed)
	}

	// A machine with no sessions makes one there.
	ops, _ = enter("empty")
	if c := commands(ops); len(c) != 1 || c[0] != "new-session -s empty:" {
		t.Fatalf("empty machine: %v", c)
	}
	// Not online: the client op, and the dock stays open.
	for _, name := range []string{"gone", "login", "noinst", "old", `my box`} {
		ops, closed = enter(name)
		want := "connect-machine " + strings.ReplaceAll(name, " ", `\ `)
		if c := commands(ops); len(c) != 1 || c[0] != want || closed {
			t.Fatalf("%s: commands %v closed=%v, want %q and the dock open", name, c, closed, want)
		}
	}
}

func TestSidebarClickOnHeaderAndRemoteSession(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	r.hosts = append(r.hosts, HostView{Name: "login", Status: "login_needed"})
	rows := r.draw()
	rowOf := func(s string) int {
		for i, l := range rows {
			if strings.Contains(l, s) {
				return i
			}
		}
		t.Fatalf("no row %q", s)
		return -1
	}
	click := func(row int) []BindOp { return r.binds.RunClick(r.w.OnClick, row, "", 3) }
	if got := switchTo(click(rowOf("web"))); got != "devbox:web" {
		t.Fatalf("click on a remote session: %q", got)
	}
	if got := switchTo(click(rowOf("devbox"))); got != "devbox:api" {
		t.Fatalf("click on an online header: %q", got)
	}
	if c := commands(click(rowOf("login needed"))); len(c) != 1 || c[0] != "connect-machine login" {
		t.Fatalf("click on the status line: %v", c)
	}
	if c := commands(click(rowOf("login"))); len(c) != 1 || c[0] != "connect-machine login" {
		t.Fatalf("click on a header needing a login: %v", c)
	}
}

func TestSidebarSortRecentPerSection(t *testing.T) {
	r := newHostRig(t, `sort = "recent"`)
	twoMachines(r)
	r.live.Sessions = []proto.SnapSession{liveSession("a"), liveSession("b"), liveSession("c")}
	r.hosts[1].Sessions = []SessionView{hostSession("devbox", "x"), hostSession("devbox", "y"), hostSession("devbox", "z")}
	r.session = "b"
	order := func() string {
		var out []string
		for _, l := range r.draw() {
			for _, n := range []string{"a", "b", "c", "x", "y", "z", "devbox"} {
				if rowName(l) == n {
					out = append(out, n)
				}
			}
		}
		return strings.Join(out, "")
	}
	if got := order(); got != "bacdevboxxyz" {
		t.Fatalf("current session first in the attached section, others in server order: %s", got)
	}
	// Visit devbox:z, then come back to laptop:c.
	r.attached, r.session = "devbox", "z"
	r.hosts[0].Attached, r.hosts[1].Attached = false, true
	r.live.Sessions = []proto.SnapSession{liveSession("x"), liveSession("y"), liveSession("z")}
	r.hosts[0].Sessions = []SessionView{hostSession("local", "a"), hostSession("local", "b"), hostSession("local", "c")}
	r.draw()
	r.attached, r.session = "local", "c"
	r.hosts[0].Attached, r.hosts[1].Attached = true, false
	r.live.Sessions = []proto.SnapSession{liveSession("a"), liveSession("b"), liveSession("c")}
	if got := order(); got != "cbadevboxzxy" {
		t.Fatalf("recent inside each section: %s", got)
	}
}

// Pane ids repeat across machines. A mark made for the focused pane of this
// machine must not grey the same id on another, and a mark on another machine
// is never sent to this server.
func TestSidebarSeenKeyedByMachine(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	r.pane = "%3"
	rows := strings.Join(r.draw(), "\n")
	// laptop api %3 is focused: seen, set on this server. devbox api %3: awaiting.
	if got := commands(r.takeOps()); len(got) != 1 || got[0] != "set -g @seen_3 1" {
		t.Fatalf("commands %v, want one set for the attached pane", got)
	}
	if strings.Count(rows, "!") < 1 {
		t.Fatalf("devbox's agents must still say awaiting:\n%s", rows)
	}
	// Redrawing queues nothing more.
	r.draw()
	if got := commands(r.takeOps()); len(got) != 0 {
		t.Fatalf("re-queued: %v", got)
	}
	// Seen on the host itself is read from that host's options.
	r.hosts[1].Options = map[string]string{"@seen_2": "1", "@seen_3": "1"}
	rows = strings.Join(r.draw(), "\n")
	if strings.Count(rows[strings.Index(rows, "devbox"):], "!") != 0 {
		t.Fatalf("host options not read:\n%s", rows)
	}
	if got := commands(r.takeOps()); len(got) != 0 {
		t.Fatalf("reading marks must not send anything: %v", got)
	}
}

// An agent that works again on a machine we are not attached to is re-armed in
// this client only, and shows awaiting when it finishes.
func TestSidebarSeenRearmOnOtherMachine(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	r.pane = "%99"
	r.hosts[1].Options = map[string]string{"@seen_3": "1"}
	count := func() int { return strings.Count(strings.Join(r.draw(), "\n"), "!") }
	r.hosts[1].Sessions[0].Agents[1].State = "idle"
	// The laptop's own api agents are awaiting: 2. devbox %3 is seen, %2 awaiting: 1.
	base := count()
	r.hosts[1].Sessions[0].Agents[1].State = "busy"
	r.draw()
	r.hosts[1].Sessions[0].Agents[1].State = "idle"
	if got := count(); got != base+1 {
		t.Fatalf("a re-armed agent should show awaiting once idle: %d marks, was %d", got, base)
	}
	if got := commands(r.takeOps()); len(got) != 0 {
		t.Fatalf("re-arming another machine sent %v", got)
	}
}

// After a machine switch the old machine's panes are not vanished panes: no
// unset may go to the new machine's server. A pane that really goes away on
// the attached machine still is unset.
func TestSidebarSeenCleanupOnlyOwnPanes(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	r.pane = "%99"
	r.draw()
	r.takeOps()

	// Switch to devbox: its snapshot has other pane ids, laptop's are gone from it.
	r.attached, r.session = "devbox", "api"
	r.hosts[0].Attached, r.hosts[1].Attached = false, true
	// Panes 2 and 3 exist there too, not as agents, and carry marks of their own.
	r.live = proto.StateSnapshot{
		Sessions: []proto.SnapSession{liveSession("api", 7, 8)},
		Options:  map[string]string{"@seen_2": "1", "@seen_3": "1"},
	}
	r.hosts[0].Sessions = []SessionView{hostSession("local", "api", 2, 3)}
	r.draw()
	r.draw()
	if got := commands(r.takeOps()); len(got) != 0 {
		t.Fatalf("a machine switch unset marks on the new server: %v", got)
	}
	// Pane 8 closes on devbox: that one is unset, and only that one.
	r.live = proto.StateSnapshot{Sessions: []proto.SnapSession{liveSession("api", 7, 8)}, Options: map[string]string{"@seen_2": "1", "@seen_3": "1", "@seen_8": "1"}}
	r.draw()
	r.takeOps()
	r.live = proto.StateSnapshot{Sessions: []proto.SnapSession{liveSession("api", 7)}, Options: map[string]string{"@seen_2": "1", "@seen_3": "1", "@seen_8": "1"}}
	r.draw()
	if got := commands(r.takeOps()); len(got) != 1 || got[0] != "set -g -u @seen_8" {
		t.Fatalf("closing a pane: %v", got)
	}
	// And back again: laptop's 2 and 3 are not gone from devbox's point of view.
	r.attached, r.session = "local", "api"
	r.hosts[0].Attached, r.hosts[1].Attached = true, false
	r.live = proto.StateSnapshot{Sessions: []proto.SnapSession{liveSession("api", 2, 3)}}
	r.draw()
	r.draw()
	if got := commands(r.takeOps()); len(got) != 0 {
		t.Fatalf("switching back unset marks: %v", got)
	}
}

// What was re-armed here while on another machine reaches its server when we
// attach to it, so the two agree again.
func TestSidebarSeenFlushedOnAttach(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	r.pane = "%99"
	r.hosts[1].Options = map[string]string{"@seen_3": "1"}
	r.draw()
	r.hosts[1].Sessions[0].Agents[1].State = "busy"
	r.draw() // re-armed locally only
	if got := commands(r.takeOps()); len(got) != 0 {
		t.Fatalf("sent while on another machine: %v", got)
	}
	r.attached, r.session = "devbox", "api"
	r.hosts[0].Attached, r.hosts[1].Attached = false, true
	r.live = proto.StateSnapshot{
		Sessions: []proto.SnapSession{liveSession("api", 2, 3)},
		Options:  map[string]string{"@seen_3": "1"},
	}
	r.draw()
	found := false
	for _, c := range commands(r.takeOps()) {
		found = found || c == "set -g -u @seen_3"
	}
	if !found {
		t.Fatalf("the pending re-arm was not sent on attach")
	}
}

func TestSidebarScrollsAcrossSections(t *testing.T) {
	r := newHostRig(t, "")
	twoMachines(r)
	var many []SessionView
	for _, n := range []string{"s1", "s2", "s3", "s4", "s5", "s6"} {
		many = append(many, hostSession("devbox", n, 1))
	}
	r.hosts[1].Sessions = many
	r.hosts = append(r.hosts, HostView{Name: "last", Status: "online", Sessions: many[:3]})
	r.h = 8
	r.focus()
	for i := 0; i < 14; i++ {
		r.key("j")
		if r.cursorLine() == "" {
			t.Fatalf("cursor scrolled out of view after %d moves:\n%s", i+1, strings.Join(r.draw(), "\n"))
		}
	}
	for i := 0; i < 14; i++ {
		r.key("k")
		if r.cursorLine() == "" {
			t.Fatalf("cursor scrolled out of view going up, move %d", i+1)
		}
	}
}
