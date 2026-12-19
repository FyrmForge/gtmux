package client

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/gtmux/internal/config"
	"github.com/FyrmForge/gtmux/internal/emu"
	"github.com/FyrmForge/gtmux/internal/proto"
)

func namedSnap(names ...string) *proto.StateSnapshot {
	s := &proto.StateSnapshot{}
	for _, n := range names {
		s.Sessions = append(s.Sessions, proto.SnapSession{Name: n})
	}
	return s
}

// findPicker is what the server sends for find-session with two local sessions.
func findPicker() *picker {
	return newPicker(&proto.OpenPicker{
		Title: "find session", Verb: "switch-session", Filter: true,
		Items:    []string{"a (attached)", "b"},
		Targets:  []string{"a", "b"},
		Previews: [][]emu.Line{snapOf("pa"), snapOf("pb")},
		Sel:      0,
	})
}

func TestFeedsOthers(t *testing.T) {
	fastFeeds(t)
	legion := machine{Name: "legion", Host: "legion"}
	gpu := machine{Name: "gpu", Host: "gpu"}
	cold := machine{Name: "cold", Host: "cold"}
	n := fakeNet{"": &fakeHost{}, "legion": &fakeHost{}, "gpu": &fakeHost{}, "cold": &fakeHost{}}
	n["cold"].fail(errors.New("down"))
	fs := newFeeds(n.dial, nil, nil)
	defer fs.close()
	hosts := []machine{legion, gpu, cold}
	fs.reconcile(hosts, machine{})
	n[""].push(namedSnap("dots"))
	n["legion"].push(namedSnap("ff/gtmux", "x"))
	n["gpu"].push(namedSnap("a:b"))
	waitFor(t, "online", func() bool {
		return len(fs.others(hosts, machine{})) == 2
	})

	// Attached here: legion, gpu in config order; cold (offline) adds nothing.
	got := fs.others(hosts, machine{})
	if len(got) != 2 || got[0].label != "legion" || got[1].label != "gpu" ||
		!slices.Equal(got[0].sessions, []string{"ff/gtmux", "x"}) || !slices.Equal(got[1].sessions, []string{"a:b"}) {
		t.Fatalf("others = %+v", got)
	}

	// Attached to legion: this computer first, by hostname, then gpu.
	got = fs.others(hosts, legion)
	if len(got) != 2 || !got[0].beforeAttached || got[1].beforeAttached || got[0].label != config.Hostname() || isRemote(got[0].m) || got[1].label != "gpu" {
		t.Fatalf("others from legion = %+v", got)
	}

	// No hosts: nothing to merge.
	if got := fs.others(nil, machine{}); len(got) != 0 {
		t.Fatalf("others without hosts = %+v", got)
	}
}

func TestPickerMerge(t *testing.T) {
	legion := machine{Name: "legion", Host: "legion"}
	far := []farMachine{
		{m: machine{}, label: "binstar", sessions: []string{"dots"}},
		{m: legion, label: "legion", sessions: []string{"ff/gtmux", "my work", `it's:x`}},
	}
	p := findPicker()
	p.merge(far)
	wantItems := []string{"a (attached)", "b", "binstar:dots", "legion:ff/gtmux", "legion:my work", "legion:it's:x"}
	wantTargets := []string{"a", "b", "local:dots", "legion:ff/gtmux", "legion:my work", "legion:it's:x"}
	if !slices.Equal(p.items, wantItems) || !slices.Equal(p.targets, wantTargets) {
		t.Fatalf("items %q targets %q", p.items, p.targets)
	}
	if len(p.previews) != len(p.items) || p.sel != 0 {
		t.Fatalf("previews %d, sel %d", len(p.previews), p.sel)
	}

	// Every target is one routing accepts, down to the same machine and session.
	for i := 2; i < len(p.targets); i++ {
		r, cross, _ := routeSwitch([]string{"switch-session", p.targets[i]}, []machine{legion}, machine{})
		if i == 2 {
			if cross {
				t.Fatalf("local row crossed when attached here")
			}
			continue
		}
		if !cross || r.to.Name != "legion" || r.session != wantTargets[i][len("legion:"):] {
			t.Fatalf("row %d: route %+v cross %v", i, r, cross)
		}
	}
	// Attached to legion, the local row crosses to this computer.
	r, cross, _ := routeSwitch([]string{"switch-session", p.targets[2]}, []machine{legion}, legion)
	if !cross || isRemote(r.to) || r.session != "dots" {
		t.Fatalf("local row from legion: %+v cross %v", r, cross)
	}

	// Enter on a far row sends the target as one argv word.
	p.filter = "my work"
	if res := p.commit(); !slices.Equal(res.action, []string{"switch-session", "legion:my work"}) {
		t.Fatalf("action %q", res.action)
	}

	// Typing a machine name filters to it.
	q := findPicker()
	q.merge(far)
	q.filter = "binstar"
	if v := q.view(); len(v) != 1 || q.items[v[0]] != "binstar:dots" {
		t.Fatalf("view = %v", v)
	}
}

func TestPickerMergeUnchangedWithoutOthers(t *testing.T) {
	p := findPicker()
	p.merge(nil)
	if len(p.items) != 2 || len(p.far) != 0 || len(p.previews) != 2 {
		t.Fatalf("picker changed: %+v", p)
	}
	// Not a session picker: left alone.
	w := &picker{verb: "select-window", items: []string{"0"}, targets: []string{"0"}}
	w.merge([]farMachine{{label: "x", sessions: []string{"s"}}})
	if len(w.items) != 1 {
		t.Fatal("window picker merged")
	}
}

func TestPickerMergeNoPreviewsAndOneSession(t *testing.T) {
	far := []farMachine{{m: machine{Name: "legion", Host: "legion"}, label: "legion", sessions: []string{"s"}}}
	p := newPicker(&proto.OpenPicker{Title: "find session", Verb: "switch-session", Filter: true,
		Items: []string{"a"}, Targets: []string{"a"}})
	p.merge(far)
	if len(p.items) != 2 || len(p.previews) != 0 || len(p.far) != 0 || p.finder() {
		t.Fatalf("picker = %+v", p)
	}
	c := newCompositor()
	c.picker = p
	c.askPreview = func(machine, string, string) bool { t.Fatal("asked without previews"); return false }
	c.askFar()
	if p.setFar("legion:s", snapOf("x")) {
		t.Fatal("reply taken with no preview slots")
	}

	one := newPicker(&proto.OpenPicker{Title: "find session", Verb: "switch-session", Filter: true,
		Items: []string{"a"}, Targets: []string{"a"}, Previews: [][]emu.Line{snapOf("pa")}})
	one.merge(far)
	if len(one.previews) != 2 || !one.finder() {
		t.Fatalf("one = %+v", one)
	}
}

func TestFarPreviewAskAndReply(t *testing.T) {
	legion := machine{Name: "legion", Host: "legion"}
	p := findPicker()
	p.merge([]farMachine{{m: legion, label: "legion", sessions: []string{"x", "y"}}})
	c := newCompositor()
	c.picker = p
	type req struct{ local, full string }
	var asked []req
	c.askPreview = func(m machine, local, full string) bool {
		if m != legion {
			t.Fatalf("asked %v", m)
		}
		asked = append(asked, req{local, full})
		return true
	}

	// On the attached row (the preselected one): nothing is asked.
	c.askFar()
	if len(asked) != 0 {
		t.Fatalf("asked %v for a local row", asked)
	}
	// A reply nobody asked for lands nowhere.
	if p.setFar("legion:x", snapOf("n")) {
		t.Fatal("unasked reply taken")
	}

	// Highlight legion:x by typing; asked once even if the key repeats.
	c.pickerFeed([]byte("legion:x"))
	c.askFar()
	if len(asked) != 1 || asked[0] != (req{"x", "legion:x"}) {
		t.Fatalf("asked %v", asked)
	}
	// Move to legion:y (sel is 0 after typing, so filter to it).
	c.pickerFeed([]byte("\x7f"))
	c.pickerFeed([]byte("y"))
	if len(asked) != 2 || asked[1] != (req{"y", "legion:y"}) {
		t.Fatalf("asked %v", asked)
	}
	// x's late reply lands in x's own row only, y's slot stays empty.
	if !c.setPreview("legion:x", snapOf("screen x")) {
		t.Fatal("late reply for x refused")
	}
	if p.previews[2] == nil || p.previews[3] != nil {
		t.Fatalf("previews = %v", p.previews)
	}
	// Back to x: kept, no second request.
	c.pickerFeed([]byte("\x7f"))
	c.pickerFeed([]byte("x"))
	if len(asked) != 2 || p.previews[2] == nil {
		t.Fatalf("refetched or blanked: asked %v", asked)
	}
	// A reply for something else is dropped.
	if c.setPreview("legion:zzz", snapOf("?")) {
		t.Fatal("unknown target taken")
	}
	// Popup closed: a late reply for y lands nowhere.
	c.pickerFeed([]byte("\r"))
	if c.picker != nil {
		t.Fatal("picker still open")
	}
	if c.setPreview("legion:y", snapOf("late")) {
		t.Fatal("reply taken after the popup closed")
	}
	if p.previews[3] != nil {
		t.Fatal("closed popup got a reply")
	}
}

// A reply that serves the dock's browse and a popup row at once paints both.
func TestFarPreviewSharesTargetWithDock(t *testing.T) {
	p := findPicker()
	p.merge([]farMachine{{m: machine{Name: "legion", Host: "legion"}, label: "legion", sessions: []string{"x"}}})
	c := newCompositor()
	c.picker = p
	c.askPreview = func(machine, string, string) bool { return true }
	c.wantPreview("legion:x")
	c.pickerFeed([]byte("legion:x"))
	if !c.setPreview("legion:x", snapOf("hi")) || c.preview == nil || p.previews[2] == nil {
		t.Fatalf("dock %v popup %v", c.preview, p.previews)
	}
}

func TestFinderRefreshKeepsSelectionAndPreview(t *testing.T) {
	p := findPicker()
	p.qualifyAttached("local", "laptop")
	dev := machine{Name: "devbox"}
	gpu := machine{Name: "gpu"}
	p.filter = "api"
	if len(p.view()) != 0 {
		t.Fatal("unexpected match before the feed arrived")
	}
	p.merge([]farMachine{{m: dev, label: "devbox", sessions: []string{"api"}}})
	p.far[2].asked = true
	if !p.setFar("devbox:api", snapOf("right preview")) {
		t.Fatal("preview dropped")
	}
	far := []farMachine{{m: gpu, label: "gpu", sessions: []string{"api"}}, {m: dev, label: "devbox", sessions: []string{"aaa", "api"}}}
	p.merge(far)
	if got := p.commit().action; !slices.Equal(got, []string{"switch-session", "devbox:api"}) || p.sel != 1 {
		t.Fatalf("selection moved: %q, index %d", got, p.sel)
	}
	if p.previews[4] == nil || p.previews[2] != nil || p.merge(far) {
		t.Fatal("preview moved to the wrong machine or unchanged feed rebuilt the list")
	}
	p.merge(nil)
	if len(p.view()) != 0 || len(p.items) != 2 || len(p.previews) != 2 || p.commit().action != nil {
		t.Fatal("disconnected sessions still selectable")
	}
	p.filter = "laptop:b"
	if got := p.commit().action; !slices.Equal(got, []string{"switch-session", "local:b"}) {
		t.Fatalf("local hostname filter: %q", got)
	}
}

func TestFinderSameOrderFromEveryMachine(t *testing.T) {
	hosts := []machine{{}, {Name: "devbox"}, {Name: "gpu"}}
	labels := []string{"laptop", "devbox", "gpu"}
	for cur, m := range hosts {
		p := findPicker()
		p.qualifyAttached(machineKey(m), labels[cur])
		var feeds []farMachine
		for i, h := range hosts {
			if i != cur {
				feeds = append(feeds, farMachine{m: h, label: labels[i], sessions: []string{"a", "b"}, beforeAttached: i < cur})
			}
		}
		p.merge(feeds)
		if p.sel != 2*cur || p.previews[p.view()[p.sel]] == nil || p.commit().action[1] != qualify(m, "a") {
			t.Fatalf("wrong selection or preview from %s: %v", labels[cur], p.sel)
		}
		for query, want := range map[string]string{
			"":         "laptop:a,laptop:b,devbox:a,devbox:b,gpu:a,gpu:b",
			":a":       "laptop:a,devbox:a,gpu:a",
			"attached": "",
		} {
			p.filter = query
			var got []string
			for _, i := range p.view() {
				got = append(got, p.items[i])
			}
			if strings.Join(got, ",") != want {
				t.Errorf("from %s filter %q got %v", labels[cur], query, got)
			}
		}
	}
}

func TestSessionFinderHostScopeAndCreation(t *testing.T) {
	p := findPicker()
	p.qualifyAttached("devbox", "devbox")
	p.hosts = []machine{{}, {Name: "devbox"}, {Name: "empty"}}
	p.merge([]farMachine{{label: "laptop", beforeAttached: true, sessions: []string{"a"}}})
	p.feed([]byte("\t"))
	if got := p.commit().action; !slices.Equal(got, []string{"switch-session", "local:a"}) {
		t.Fatalf("local scope: %q", got)
	}
	p.feed([]byte("\x1b[Z\x1b[Z")) // all, then empty
	if p.hostLabel() != "empty" || len(p.view()) != 0 {
		t.Fatalf("unexpected empty scope %s %v", p.hostLabel(), p.view())
	}
	if got := p.feed([]byte("\x0f\r")); got.done {
		t.Fatal("empty name submitted")
	}
	if got := p.feed([]byte("fresh\r")).action; !slices.Equal(got, []string{"picker-new-session", "empty", "fresh"}) {
		t.Fatalf("empty host create: %q", got)
	}
	p = findPicker()
	p.hosts = []machine{{}, {Name: "devbox"}}
	if got := p.feed([]byte("devbox:my work\x0f\r")).action; !slices.Equal(got, []string{"picker-new-session", "devbox", "my work"}) {
		t.Fatalf("qualified create: %q", got)
	}
}
