package client

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/FyrmForge/gtmux/internal/proto"
)

// Unlike activity detection (substring matching), clipboard access requires
// an exact foreground command. Later Lua definitions override the defaults.
func (c *compositor) imageTarget() *proto.ImagePaste {
	if c == nil || c.popup != nil || c.focusedDock != nil || c.copy != nil || c.locked || c.modal != nil || c.prompt != nil || c.picker != nil {
		return nil
	}
	if c.status == nil || c.status.ImagePastePGID <= 0 || c.layout == nil || c.layout.ShowNumbers {
		return nil
	}
	cmd := c.status.Vars["pane_command"]
	id, err := strconv.Atoi(strings.TrimPrefix(c.status.Vars["pane_id"], "%"))
	if err != nil || cmd == "" {
		return nil
	}
	rect, ok := c.rectFor(id)
	if !ok || !rect.Active {
		return nil
	}
	for i := len(c.agentDefs) - 1; i >= 0; i-- {
		def := c.agentDefs[i]
		if def.Match != cmd || def.ImagePaste == "" {
			continue
		}
		tmpl := def.ImagePaste
		if tmpl == "path" {
			tmpl = "{path}"
		}
		if !proto.ValidImageTemplate(tmpl) {
			return nil
		}
		return &proto.ImagePaste{PaneID: id, PGID: c.status.ImagePastePGID, Command: cmd, Template: tmpl}
	}
	return nil
}

var errLargeClipboard = errors.New("clipboard image exceeds 10 MiB")

type clipboardBuffer struct {
	buf      bytes.Buffer
	tooLarge bool
}

func (b *clipboardBuffer) Write(p []byte) (int, error) {
	if len(p) > proto.MaxImagePaste-b.buf.Len() {
		b.tooLarge = true
		return 0, errLargeClipboard
	}
	return b.buf.Write(p)
}

// Request image types explicitly. Never send plain clipboard text to a host.
func clipboardImage() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, args := range clipboardCommands(runtime.GOOS, os.Getenv) {
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		cmd.WaitDelay = 100 * time.Millisecond
		var out clipboardBuffer
		cmd.Stdout = &out
		err := cmd.Run()
		if out.tooLarge {
			return nil, errLargeClipboard
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil && proto.ImageExtension(out.buf.Bytes()) != "" {
			return out.buf.Bytes(), nil
		}
	}
	return nil, nil
}

func clipboardCommands(platform string, env func(string) string) [][]string {
	if platform == "darwin" {
		return [][]string{{"/usr/bin/osascript", "-l", "JavaScript", "-e", macPasteImage}}
	}
	if platform != "linux" {
		return nil
	}
	var commands [][]string
	for _, mime := range []string{"image/png", "image/jpeg"} {
		if env("WAYLAND_DISPLAY") != "" {
			commands = append(commands, []string{"wl-paste", "--no-newline", "--type", mime})
		} else if env("DISPLAY") != "" {
			commands = append(commands, []string{"xclip", "-selection", "clipboard", "-out", "-target", mime})
		}
	}
	if env("WSL_INTEROP") != "" || env("WSL_DISTRO_NAME") != "" {
		commands = append(commands, []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-STA", "-Command", wslPasteImage})
	}
	return commands
}

const macPasteImage = `ObjC.import('AppKit')
const data = $.NSPasteboard.generalPasteboard.dataForType($.NSPasteboardTypeTIFF)
if (data && !data.isNil()) {
  const rep = $.NSBitmapImageRep.imageRepWithData(data)
  $.NSFileHandle.fileHandleWithStandardOutput.writeData(rep.representationUsingTypeProperties($.NSBitmapImageFileTypePNG, $()))
}`

const wslPasteImage = `Add-Type -AssemblyName System.Windows.Forms
$img = [Windows.Forms.Clipboard]::GetImage()
if ($img) {
  $buf = New-Object IO.MemoryStream
  $img.Save($buf, [Drawing.Imaging.ImageFormat]::Png)
  $buf.WriteTo([Console]::OpenStandardOutput())
}`
