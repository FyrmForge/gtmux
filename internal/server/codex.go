package server

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// All sessions share one background lookup. Only snapshotting a Codex pane
// triggers it. A missing or incompatible daemon leaves title detection intact.
const codexPollInterval = 3 * time.Second
const codexTimeout = 2 * time.Second

type codexCache struct {
	sync.Mutex
	next    time.Time
	dirs    map[string]bool
	threads []codexThread
}

var codexActivity codexCache

func codexPaneActivity(command, dir, title string, pgid int) string {
	if command != "codex" {
		return ""
	}
	if strings.Contains(title, "Action Required") {
		return "waiting"
	}
	dir = codexWorkingDir(dir, procArgs(pgid))
	return codexThreadActivity(codexActivity.snapshot(time.Now(), dir, readCodexThreads), dir, title)
}

func (c *codexCache) snapshot(now time.Time, dir string, fetch func([]codexThread, map[string]bool) []codexThread) []codexThread {
	c.Lock()
	defer c.Unlock()
	if c.dirs == nil {
		c.dirs = make(map[string]bool)
	}
	c.dirs[dir] = true
	if !now.Before(c.next) {
		// Keep the last poll only while its successor could still be in
		// flight. After a gap in widget subscriptions start from the title.
		if now.Sub(c.next) >= codexTimeout {
			c.threads = nil
		}
		c.next = now.Add(codexPollInterval)
		prev, dirs, deadline := c.threads, c.dirs, c.next
		c.dirs = nil
		go func() {
			threads := fetch(prev, dirs)
			c.Lock()
			if c.next == deadline {
				c.threads = threads
			}
			c.Unlock()
		}()
	}
	return c.threads
}

// Resolve the CLI override against the launching shell, including the
// npm wrapper's argv. Keep the pane's actual path unchanged for Lua.
func codexWorkingDir(dir string, args []string) string {
	for i, arg := range args {
		var path string
		switch {
		case arg == "--":
			return dir
		case arg == "-C" || arg == "--cd":
			if i+1 == len(args) {
				return dir
			}
			path = args[i+1]
		case strings.HasPrefix(arg, "--cd="):
			path = strings.TrimPrefix(arg, "--cd=")
		case strings.HasPrefix(arg, "-C"):
			path = strings.TrimPrefix(strings.TrimPrefix(arg, "-C"), "=")
		default:
			continue
		}
		if filepath.IsAbs(path) {
			return filepath.Clean(path)
		}
		if dir != "" && path != "" {
			return filepath.Join(dir, path)
		}
		return dir
	}
	return dir
}

type codexThread struct {
	ID, SessionID, ParentThreadID, Cwd, Name string
	Status                                   struct {
		Type        string
		ActiveFlags []string
	}
}

// The CLI truncates long thread names before the " | project" suffix.
// Don't guess between two threads with the same visible prefix.
func codexThreadActivity(threads []codexThread, dir, title string) string {
	// A worker can request input while the main thread's spinner is moving.
	if r, n := utf8.DecodeRuneInString(title); r >= 0x2800 && r <= 0x28ff {
		title = strings.TrimSpace(title[n:])
	}
	title = strings.TrimSuffix(title, " | "+filepath.Base(dir))
	prefix, short := strings.CutSuffix(title, "...")
	if prefix == "" || dir == "" {
		return ""
	}
	var session string
	for _, t := range threads {
		matches := t.Name == title || (short && strings.HasPrefix(t.Name, prefix))
		if t.ParentThreadID != "" || t.Cwd != dir || !matches {
			continue
		}
		if session != "" {
			return ""
		}
		session = t.SessionID
	}
	if session == "" {
		return ""
	}
	activity := ""
	for _, t := range threads {
		if t.SessionID != session || t.Status.Type != "active" {
			continue
		}
		flags := t.Status.ActiveFlags
		if slices.Contains(flags, "waitingOnApproval") || slices.Contains(flags, "waitingOnUserInput") {
			return "waiting"
		}
		if t.ParentThreadID != "" {
			activity = "busy"
		}
	}
	return activity
}

// Query loaded threads only. thread/list omits spawned workers on Codex
// 0.179, so request metadata for each loaded ID without fetching turns.
func readCodexThreads(prev []codexThread, dirs map[string]bool) []codexThread {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		home = filepath.Join(user, ".codex")
	}
	socket := filepath.Join(home, "app-server-control", "app-server-control.sock")
	ctx, cancel := context.WithTimeout(context.Background(), codexTimeout)
	defer cancel()
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	conn, _, err := websocket.Dial(ctx, "ws://localhost/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: tr}})
	if err != nil {
		return nil
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	call := func(id int, method string, params any) bool {
		return wsjson.Write(ctx, conn, map[string]any{"id": id, "method": method, "params": params}) == nil
	}
	type response struct {
		ID     int
		Result struct {
			Data       []string
			NextCursor string
			Thread     codexThread
		}
	}
	receive := func(minID int) response {
		for {
			var r response
			if wsjson.Read(ctx, conn, &r) != nil {
				return response{}
			}
			if r.ID >= minID {
				return r
			}
		}
	}
	if !call(1, "initialize", map[string]any{"clientInfo": map[string]string{"name": "gtmux", "version": "1"}}) || receive(1).ID != 1 {
		return nil
	}
	if wsjson.Write(ctx, conn, map[string]string{"method": "initialized"}) != nil || !call(2, "thread/loaded/list", map[string]int{"limit": 64}) {
		return nil
	}
	// Bound the work per poll. A partial list could hide a second title match.
	list := receive(2).Result
	ids := list.Data
	if list.NextCursor != "" || len(ids) == 0 || len(ids) > 64 {
		return nil
	}
	// Discover new threads and refresh roots. Skip known workers belonging
	// to projects without a Codex pane, even if a worker uses a worktree.
	known := make(map[string]codexThread, len(prev))
	unrelated := map[string]bool{}
	for _, t := range prev {
		known[t.ID] = t
		if t.ParentThreadID == "" && t.SessionID != "" && !dirs[t.Cwd] {
			unrelated[t.SessionID] = true
		}
	}
	var threads []codexThread
	var pending []string
	for _, id := range ids {
		t := known[id]
		if t.ParentThreadID != "" && unrelated[t.SessionID] {
			t.Status.Type = ""
			threads = append(threads, t)
			continue
		}
		if !call(len(pending)+3, "thread/read", map[string]any{"threadId": id, "includeTurns": false}) {
			return nil
		}
		pending = append(pending, id)
	}
	for range pending {
		r := receive(3)
		if r.ID < 3 || r.ID-3 >= len(pending) {
			return nil
		}
		id := pending[r.ID-3]
		t := r.Result.Thread
		if t.ID != id {
			// A single thread can disappear after listing. Keep its identity
			// for ambiguity checks, but never carry over an old busy flag.
			t = known[id]
			t.Status.Type = ""
		}
		if t.ID != "" {
			threads = append(threads, t)
		}
	}
	return threads
}
