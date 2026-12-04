package client

import (
	"strings"
	"testing"
)

func TestReadName(t *testing.T) {
	for in, want := range map[string]string{"foo\n": "foo", "  bar  \n": "bar", "\n": "", "": "", "x": "x"} {
		if got := readName(strings.NewReader(in)); got != want {
			t.Errorf("readName(%q) = %q, want %q", in, got, want)
		}
	}
}
