package client

import (
	"testing"

	"github.com/FyrmForge/gtmux/internal/config"
	"github.com/FyrmForge/gtmux/internal/proto"
)

// snap builds a one-session/one-window/one-pane snapshot for the state machine.
func snap(cmd, title string, bell, focused bool) *proto.StateSnapshot {
	return &proto.StateSnapshot{Sessions: []proto.SnapSession{{
		Name: "s", Attached: focused,
		Windows: []proto.SnapWindow{{
			Index: 0, Active: focused, Bell: bell,
			Panes: []proto.PaneInfo{{ID: 7, Command: cmd, Title: title, Active: focused}},
		}},
	}}}
}

func TestDetectAgentStates(t *testing.T) {
	c := newCompositor()
	c.agentDefs = []config.AgentDef{{Match: "claude", Busy: []string{"✳"}}}

	c.detectAgentStates(snap("claude", "✳ thinking", false, false)) // seed tick
	if got := c.drainAgentChanges(); len(got) != 0 {
		t.Fatalf("seed tick fired changes: %+v", got)
	}
	if c.agentState[7] != "busy" {
		t.Fatalf("state after seed = %q, want busy", c.agentState[7])
	}

	c.detectAgentStates(snap("claude", "done summary", true, false)) // bell edge
	ch := c.drainAgentChanges()
	if len(ch) != 1 || ch[0].state != "done" || ch[0].pane != 7 {
		t.Fatalf("bell edge changes = %+v, want one done for pane 7", ch)
	}

	c.detectAgentStates(snap("claude", "done summary", true, true)) // focus acks
	ch = c.drainAgentChanges()
	if len(ch) != 1 || ch[0].state != "idle" {
		t.Fatalf("focus ack changes = %+v, want one idle", ch)
	}

	c.detectAgentStates(snap("zsh", "", false, false)) // agent exited
	if _, ok := c.agentState[7]; ok {
		t.Fatal("state survived the agent exiting")
	}
}

// opencode never marks the title while working and never rings the bell — its
// only live signal is an "esc interrupt" hint on the pane's bottom rows, which
// the server ships as PaneInfo.ScreenTail. Without busy_screen the pane sat at
// idle forever, so the dock showed a permanent "awaiting you" flag.
func TestDetectAgentStatesBusyFromScreenTail(t *testing.T) {
	c := newCompositor()
	c.agentDefs = []config.AgentDef{{Match: "opencode", BusyScreen: "esc interrupt"}}
	tail := func(s string) *proto.StateSnapshot {
		sn := snap("opencode", "OC | count to ten", false, false)
		sn.Sessions[0].Windows[0].Panes[0].ScreenTail = s
		return sn
	}

	c.detectAgentStates(tail("  /tmp   9.1K (1%)\n")) // seed: not working
	c.drainAgentChanges()
	if c.agentState[7] != "idle" {
		t.Fatalf("state with no marker = %q, want idle", c.agentState[7])
	}

	c.detectAgentStates(tail(" ⬝⬝■■■■  esc interrupt      tab agents\n"))
	ch := c.drainAgentChanges()
	if len(ch) != 1 || ch[0].state != "busy" || ch[0].pane != 7 {
		t.Fatalf("screen marker changes = %+v, want one busy for pane 7", ch)
	}

	// Marker gone and no bell: opencode goes back to idle, not done.
	c.detectAgentStates(tail("  /tmp   9.1K (1%)\n"))
	ch = c.drainAgentChanges()
	if len(ch) != 1 || ch[0].state != "idle" {
		t.Fatalf("marker cleared changes = %+v, want one idle", ch)
	}
}

// An animated spinner cycles frames, so busy is a list: any frame in the title
// means working. Matching one frame only (the old Busy string) read the other
// frames as idle — with Claude Code's static ✳ matched instead, inverted.
func TestDetectAgentStatesBusyFrames(t *testing.T) {
	c := newCompositor()
	c.agentDefs = []config.AgentDef{{Match: "claude", Busy: []string{"◐", "◑", "◒", "◓"}}}

	c.detectAgentStates(snap("claude", "✳ idle summary", false, false)) // seed
	if c.agentState[7] != "idle" {
		t.Fatalf("state with no frame = %q, want idle", c.agentState[7])
	}
	for _, title := range []string{"◐ working", "◑ working", "◒ working", "◓ working"} {
		c.agentState[7] = "idle"
		c.detectAgentStates(snap("claude", title, false, false))
		if c.agentState[7] != "busy" {
			t.Fatalf("state for title %q = %q, want busy", title, c.agentState[7])
		}
		c.drainAgentChanges()
	}
}

// A worker prompt must stay visible over both a title spinner and a bell,
// even in the focused pane. Clearing the prompt restores normal detection.
func TestCodexPromptPriority(t *testing.T) {
	c := newCompositor()
	c.agentDefs = []config.AgentDef{{Match: "codex", Busy: []string{"⠼"}}}
	check := func(title, activity, want string) {
		t.Helper()
		s := snap("codex", title, true, true)
		s.Sessions[0].Windows[0].Panes[0].AgentActivity = activity
		c.detectAgentStates(s)
		if got := c.agentState[7]; got != want {
			t.Fatalf("title %q, activity %q: got %q, want %q", title, activity, got, want)
		}
	}
	check("⠼ Plan", "", "busy")
	check("⠼ Plan", "waiting", "waiting")
	check("⠼ Plan", "", "busy")
	check("Plan", "waiting", "waiting")
	check("Plan", "", "idle")
}

func TestCodexDeferredBell(t *testing.T) {
	for _, activity := range []string{"busy", "waiting"} {
		t.Run(activity, func(t *testing.T) {
			c := newCompositor()
			c.agentDefs = []config.AgentDef{{Match: "codex"}}
			tick := func(signal string, bell, focused bool, want string) {
				t.Helper()
				s := snap("codex", "Plan | repo", bell, focused)
				s.Sessions[0].Windows[0].Panes[0].AgentActivity = signal
				c.detectAgentStates(s)
				if got := c.agentState[7]; got != want {
					t.Fatalf("state %q, want %q", got, want)
				}
			}
			tick(activity, false, false, activity)
			tick(activity, true, false, activity)
			tick("", true, false, "done")
			tick("", true, false, "done")
			if changes := c.drainAgentChanges(); len(changes) != 1 || changes[0].state != "done" {
				t.Fatalf("completion events: %+v", changes)
			}
			tick(activity, false, false, activity)
			tick(activity, true, false, activity)
			tick(activity, true, true, activity)
			tick("", false, false, "idle")
		})
	}
}
