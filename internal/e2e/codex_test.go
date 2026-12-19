//go:build e2e && linux

package e2e

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/FyrmForge/gtmux/internal/harness"
)

// An idle title stays unchanged while the worker starts and finishes.
func TestCodexSubagentSidebar(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	dir := filepath.Join(home, "app-server-control")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(dir, "app-server-control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var waiting, done atomic.Bool
	var unrelatedReads atomic.Int32
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			var req struct {
				ID     int
				Method string
				Params struct {
					ThreadID     string
					IncludeTurns bool
				}
			}
			if wsjson.Read(r.Context(), conn, &req) != nil {
				return
			}
			result := map[string]any{}
			switch req.Method {
			case "initialize":
			case "initialized":
				continue
			case "thread/loaded/list":
				result["data"] = []string{"root", "gone", "child", "other", "worker", "second"}
			case "thread/read":
				if req.Params.IncludeTurns {
					t.Error("requested turn history")
				}
				// An unrelated thread disappears after listing.
				if req.Params.ThreadID == "gone" {
					if wsjson.Write(r.Context(), conn, map[string]any{"id": req.ID, "error": map[string]any{"code": -32600, "message": "thread unloaded"}}) != nil {
						return
					}
					continue
				}
				thread := map[string]any{"id": req.Params.ThreadID, "sessionId": "root", "cwd": home, "name": "Planning"}
				switch req.Params.ThreadID {
				case "other", "worker":
					thread["sessionId"] = "other"
					thread["cwd"] = "/unrelated"
					if req.Params.ThreadID == "worker" {
						unrelatedReads.Add(1)
						thread["parentThreadId"] = "other"
					}
				case "child", "second":
					thread["parentThreadId"] = "root"
					if !done.Load() {
						status := map[string]any{"type": "active"}
						if req.Params.ThreadID == "second" && waiting.Load() {
							status["activeFlags"] = []string{"waitingOnApproval"}
						}
						thread["status"] = status
					}
				}
				result["thread"] = thread
			default:
				t.Errorf("unexpected method %s", req.Method)
				return
			}
			if wsjson.Write(r.Context(), conn, map[string]any{"id": req.ID, "result": result}) != nil {
				return
			}
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()
	bin, err := os.ReadFile("/bin/sleep")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(home, "codex"), bin, 0700); err != nil {
		t.Fatal(err)
	}
	c := harness.StartWithConfig(t, `require("gtmux.sidebar"){size=25, min_cols=0, title=false, spinner=false}`, "")
	c.WaitFor(func(s *harness.Screen) bool { return s.Row(1).String() != "" })
	c.TypeLine(`cd "$CODEX_HOME" && printf '\033]2;Planning\007' && ./codex 60`)
	wait := func(label string) {
		c.WaitForUntil(10*time.Second, func(s *harness.Screen) bool { return strings.Contains(s.String(), label) })
	}
	wait("~ Codex")
	waiting.Store(true)
	wait("⚠ Codex")
	waiting.Store(false)
	wait("~ Codex")
	done.Store(true)
	wait("· Codex")
	if n := unrelatedReads.Load(); n != 1 {
		t.Errorf("read unrelated worker %d times, want only initial discovery", n)
	}
}
