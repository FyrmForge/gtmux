//go:build e2e && linux

package e2e

import (
	"bytes"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/FyrmForge/gtmux/internal/harness"
)

// Use cat -v as an agent so the actual PTY input, including paste markers,
// is visible. Only the attaching client has the simulated clipboard.
func TestRemoteImagePaste(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	r := newRemoteRigWith(t, `gtmux.agents{{match="cat", image_paste="@{path}"}}`, "")
	dir := t.TempDir()
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "clipboard")
	if err := os.WriteFile(src, img.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	const provider = `#!/bin/sh
if [ -e "$CLIP_SRC.wait" ]; then
  touch "$CLIP_SRC.started"
  while [ -e "$CLIP_SRC.wait" ]; do sleep 0.02; done
fi
cat "$CLIP_SRC"
`
	if err := os.WriteFile(filepath.Join(dir, "wl-paste"), []byte(provider), 0700); err != nil {
		t.Fatal(err)
	}
	r.env = append(r.env, "PATH="+dir+":"+os.Getenv("PATH"), "WAYLAND_DISPLAY=test", "CLIP_SRC="+src, "WSL_INTEROP=", "WSL_DISTRO_NAME=")
	c := r.srv.SpawnTTYEnv(160, 24, r.env, "attach", "devbox:default")
	c.WaitForStatus("default")
	c.TypeLine(`stty raw -echo; printf '\033[?2004h'; cat -v`)
	c.WaitForStatus("cat")
	c.Ctrl('v')
	c.WaitForText(".png^[[201~")
	re := regexp.MustCompile(`\^\[\[200~@(/tmp/gtmux-image-[0-9]+\.png)\^\[\[201~`)
	m := re.FindStringSubmatch(c.Screen().String())
	if m == nil {
		t.Fatalf("missing bracketed image: %s", c.Screen().String())
	}
	if got, err := os.ReadFile(m[1]); err != nil || !bytes.Equal(got, img.Bytes()) {
		t.Fatalf("remote image differs: %v", err)
	}
	if st, err := os.Stat(m[1]); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("expected private file: %v %v", st, err)
	}
	// Extended keyboard Ctrl+V attaches once, and pasted Ctrl+V stays data.
	c.Type("\x1b[118;5u")
	c.WaitFor(func(s *harness.Screen) bool { return len(re.FindAllString(s.String(), -1)) == 2 })
	files := re.FindAllStringSubmatch(c.Screen().String(), -1)
	for _, match := range files {
		defer os.Remove(match[1])
	}
	c.Type("\x1b[200~\x16\x1b[201~")
	c.WaitForText("^[[200~^V^[[201~")
	if err := os.WriteFile(src, []byte("unrelated text"), 0600); err != nil {
		t.Fatal(err)
	}
	c.Ctrl('v')
	c.WaitFor(func(s *harness.Screen) bool { return strings.Count(s.String(), "^V") == 2 })
	// Change focus while the client is fetching the image. The new pane
	// must never receive the paste, even before its first status tick.
	if err := os.WriteFile(src, img.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src+".wait", nil, 0600); err != nil {
		t.Fatal(err)
	}
	c.Ctrl('v')
	c.WaitFor(func(*harness.Screen) bool { _, err := os.Stat(src + ".started"); return err == nil })
	r.srv.Run("run", "default", "split-window")
	c.WaitFor(func(s *harness.Screen) bool { return s.Col(12, '─') >= 0 || s.Col(11, '─') >= 0 })
	if err := os.Remove(src + ".wait"); err != nil {
		t.Fatal(err)
	}
	c.WaitForText("Image paste cancelled")
	r.srv.Run("new", "-d", "keepalive")
	r.srv.Run("kill", "default")
	for _, match := range files {
		if _, err := os.Stat(match[1]); !os.IsNotExist(err) {
			t.Errorf("image left behind after session ended: %s", match[1])
		}
	}
}
