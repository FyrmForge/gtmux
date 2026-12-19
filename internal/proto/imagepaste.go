package proto

import (
	"bytes"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"strings"
	"unicode"
)

const MaxImagePaste = 10 << 20

// ImagePaste is sent only on an attached connection advertising ImagePastePGID.
// The server chooses the filename. No remote path or shell command is supplied.
type ImagePaste struct {
	PaneID, PGID      int
	Command, Template string
	Data              []byte
}

func ValidImageTemplate(s string) bool {
	return len(s) <= 256 && strings.Count(s, "{path}") == 1 && strings.IndexFunc(s, unicode.IsControl) < 0
}

// ImageExtension checks the header without allocating a decoded bitmap.
func ImageExtension(data []byte) string {
	if len(data) > MaxImagePaste {
		return ""
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 64000000/cfg.Height {
		return ""
	}
	switch format {
	case "png":
		return ".png"
	case "jpeg":
		return ".jpg"
	}
	return ""
}
