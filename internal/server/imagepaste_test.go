package server

import (
	"bytes"
	"image"
	"image/jpeg"
	"os"
	"strings"
	"testing"

	"github.com/FyrmForge/gtmux/internal/proto"
)

func TestPrepareImagePaste(t *testing.T) {
	var img bytes.Buffer
	if err := jpeg.Encode(&img, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	req := &proto.ImagePaste{PaneID: 7, PGID: 42, Command: "codex", Template: "{path}", Data: img.Bytes()}
	e := prepareImagePaste(1, req)
	defer os.Remove(e.path)
	if !strings.HasSuffix(e.path, ".jpg") || e.paste.Data != nil {
		t.Fatalf("bad paste event: %q", e.path)
	}
	if e.deliver(&pane{id: 8}) {
		t.Error("delivered to changed pane")
	}
	for _, data := range [][]byte{nil, []byte("not an image"), append(img.Bytes(), make([]byte, proto.MaxImagePaste)...)} {
		req.Data = data
		if got := prepareImagePaste(1, req); got.path != "" {
			os.Remove(got.path)
			t.Error("accepted invalid data")
		}
	}
}
