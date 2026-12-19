package server

import (
	"testing"
	"time"
)

func TestCodexThreadActivity(t *testing.T) {
	root := codexThread{ID: "root", SessionID: "root", Name: "Plan the work", Cwd: "/src/repo"}
	root.Status.Type = "idle"
	worker := codexThread{ID: "child", SessionID: "root", ParentThreadID: "root"}
	worker.Status.Type = "active"
	const title = "Plan the... | repo"
	check := func(want, label string, threads ...codexThread) {
		t.Helper()
		if got := codexThreadActivity(threads, root.Cwd, label); got != want {
			t.Fatalf("%q: got %q, want %q", label, got, want)
		}
	}
	check("busy", title, root, worker)
	check("busy", "Plan the work | repo", worker, root)
	other := root
	other.SessionID = "other"
	check("", title, other, worker)
	check("", title, root, other, worker)
	other.Cwd = "/other/repo"
	check("", title, other, worker)
	nested := worker
	nested.ID = "nested"
	nested.ParentThreadID = worker.ID
	check("busy", title, root, nested)
	for _, flag := range []string{"waitingOnUserInput", "waitingOnApproval"} {
		nested.Status.ActiveFlags = []string{flag}
		check("waiting", "⠼ "+title, root, worker, nested)
		check("waiting", title, nested, root, worker)
		check("", title, other, nested)
		root.Status.Type = "active"
		root.Status.ActiveFlags = []string{flag}
		check("waiting", title, root, worker)
		check("waiting", title, root)
		root.Status.ActiveFlags = nil
	}
	worker.Status.Type = "idle"
	check("", title, root, worker)
}

func TestCodexWorkingDir(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"codex"}, "/src"},
		{[]string{"node", "/bin/codex", "-C", "../other repo"}, "/other repo"},
		{[]string{"codex", "--cd", "/work/project"}, "/work/project"},
		{[]string{"codex", "--cd=./repo"}, "/src/repo"},
		{[]string{"codex", "-Crepo"}, "/src/repo"},
		{[]string{"codex", "--", "-C", "ignored"}, "/src"},
	} {
		if got := codexWorkingDir("/src", tc.args); got != tc.want {
			t.Errorf("%v: got %q want %q", tc.args, got, tc.want)
		}
	}
}

func TestCodexCacheReattach(t *testing.T) {
	now := time.Now()
	c := codexCache{next: now.Add(-time.Minute), threads: []codexThread{{ID: "stale"}}}
	started := make(chan bool, 1)
	got := c.snapshot(now, "/repo", func(prev []codexThread, dirs map[string]bool) []codexThread {
		started <- len(prev) == 0 && dirs["/repo"]
		return nil
	})
	if len(got) != 0 || !<-started {
		t.Fatal("stale activity survived reattach")
	}
}
