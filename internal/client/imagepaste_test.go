package client

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/FyrmForge/gtmux/internal/config"
	"github.com/FyrmForge/gtmux/internal/proto"
)

func TestImagePasteAgentPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.lua")
	if err := os.WriteFile(path, []byte(`
gtmux.hosts{{name = "blocked", image_paste = false}}
gtmux.agents{
  {match="opencode", image_paste="off"},
  {match="custom", image_paste="@{path}"},
  {match="bad", image_paste="{path}\n"},
}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, binds := config.LoadClient(path)
	defer binds.Close()
	if len(cfg.Hosts) != 1 || !cfg.Hosts[0].DisableImagePaste {
		t.Fatal("host opt-out lost")
	}
	c := newCompositor()
	c.agentDefs = binds.Agents
	c.layout = &proto.Layout{Panes: []proto.PaneRect{{ID: 7, Active: true}}}
	c.status = &proto.StatusInfo{ImagePastePGID: 42, Vars: map[string]string{"pane_id": "%7"}}
	for cmd, want := range map[string]string{"codex": "{path}", "opencode": "", "custom": "@{path}", "bad": "", "claude": "", "my-codex": "", "sh": ""} {
		c.status.Vars["pane_command"] = cmd
		target := c.imageTarget()
		if want == "" {
			if target != nil {
				t.Errorf("unexpected paste for %s", cmd)
			}
		} else if target == nil || target.Template != want || target.PaneID != 7 || target.PGID != 42 {
			t.Errorf("%s target = %+v", cmd, target)
		}
	}
	c.status.Vars["pane_command"] = "codex"
	c.status.ImagePastePGID = 0
	if c.imageTarget() != nil {
		t.Error("old server allowed paste")
	}
	c.status.ImagePastePGID = 42
	c.layout.Panes[0].Active = false
	if c.imageTarget() != nil {
		t.Error("stale pane allowed paste")
	}
}

func TestImageClipboardProviders(t *testing.T) {
	for _, tc := range []struct{ platform, env, bin string }{
		{"darwin", "", "/usr/bin/osascript"},
		{"linux", "WAYLAND_DISPLAY", "wl-paste"},
		{"linux", "DISPLAY", "xclip"},
		{"linux", "WSL_INTEROP", "powershell.exe"},
		{"linux", "", ""},
	} {
		cmds := clipboardCommands(tc.platform, func(k string) string {
			if k == tc.env {
				return "test"
			}
			return ""
		})
		got := ""
		if len(cmds) > 0 {
			got = cmds[0][0]
		}
		if got != tc.bin {
			t.Errorf("%s %s: %q, want %q", tc.platform, tc.env, got, tc.bin)
		}
	}
}
