package server

import (
	"os"
	"strings"

	"github.com/FyrmForge/gtmux/internal/proto"
)

type imagePasteEvent struct {
	epoch int
	paste proto.ImagePaste
	path  string
}

func prepareImagePaste(epoch int, req *proto.ImagePaste) imagePasteEvent {
	e := imagePasteEvent{epoch: epoch, paste: *req}
	e.paste.Data = nil // never queue the image in the session
	ext := proto.ImageExtension(req.Data)
	if ext == "" || !proto.ValidImageTemplate(req.Template) || req.PGID <= 0 || req.Command == "" {
		return e
	}
	// Use a predictable, whitespace-free parent on both Linux and macOS.
	// CreateTemp uses exclusive creation and mode 0600.
	f, err := os.CreateTemp("/tmp", "gtmux-image-*"+ext)
	if err != nil {
		return e
	}
	_, err = f.Write(req.Data)
	if closeErr := f.Close(); err != nil || closeErr != nil {
		os.Remove(f.Name())
		return e
	}
	e.path = f.Name()
	return e
}

// Never broadcast an attachment to synchronized panes, or type into the
// shell that replaced an agent while its clipboard request was in flight.
func (e imagePasteEvent) deliver(p *pane) bool {
	if e.path == "" || p == nil || p.id != e.paste.PaneID {
		return false
	}
	command, pgid := p.foregroundCommand()
	if pgid != e.paste.PGID || command != e.paste.Command {
		return false
	}
	text := strings.Replace(e.paste.Template, "{path}", e.path, 1)
	_, err := p.pty.Write(p.filterPaste([]byte("\x1b[200~" + text + "\x1b[201~")))
	return err == nil
}
