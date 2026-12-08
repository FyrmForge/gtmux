package client

import (
	"testing"

	"github.com/FyrmForge/gtmux/internal/emu"
)

func proseTestLine(s string) emu.Line {
	l := make(emu.Line, len([]rune(s)))
	for i, r := range []rune(s) {
		l[i] = emu.Glyph{Char: r, FG: emu.DefaultFG, BG: emu.DefaultBG}
	}
	return l
}

func TestProseLine(t *testing.T) {
	src := proseTestLine(`the Server ran 3 tests, see "docs" or ` + "`go test`")
	out := proseLine(nil, src, nil)

	at := func(i int) emu.Glyph { return out[i] }
	if at(0).Mode&emu.AttrDim == 0 {
		t.Error("'the' should be dim (function word)")
	}
	if at(4).Mode&emu.AttrBold == 0 {
		t.Error("'Server' should be bold (capitalized)")
	}
	if at(15).FG != emu.Cyan {
		t.Errorf("'3' should be cyan, got %v", at(15).FG)
	}
	if at(31).FG != emu.Green { // inside "docs"
		t.Errorf(`"docs" should be green, got %v`, at(31).FG)
	}
	if at(len(out)-2).FG != emu.Yellow { // inside `go test`
		t.Errorf("code span should be yellow, got %v", at(len(out)-2).FG)
	}

	// App-styled cells are untouchable: a red word keeps its color and never
	// leaks category state into neighbors.
	styled := proseTestLine("ok the end")
	styled[3].FG = emu.Red // 't' of "the"
	out = proseLine(nil, styled, nil)
	if out[3].FG != emu.Red || out[3].Mode&emu.AttrDim != 0 {
		t.Error("app-styled cell was recolored")
	}
	// Source must never be mutated (toggle-off must revert on repaint).
	if src[0].Mode&emu.AttrDim != 0 {
		t.Error("proseLine mutated its input")
	}
}

// A quote split by a wrap: the closing mark on the continuation row must not
// open a new span that greens the rest of the row.
func TestProseLineUnclosedSpan(t *testing.T) {
	for _, s := range []string{`one-time payments", which doesn't`, "run `go", `say "Terms for`} {
		out := proseLine(nil, proseTestLine(s), nil)
		for i, g := range out {
			if g.FG == emu.Green || g.FG == emu.Yellow {
				t.Errorf("%q: cell %d (%q) colored as a span", s, i, g.Char)
			}
		}
	}
}

func proseGreen(l emu.Line, from, to int) bool {
	for _, g := range l[from:to] {
		if g.FG != emu.Green {
			return false
		}
	}
	return true
}

// A quote split across two rows is colored on both, only when both agree.
func TestProseLineCarry(t *testing.T) {
	prev := proseTestLine(`say "Terms for`)
	src := proseTestLine(`one-time payments", which doesn't`)

	out := proseLine(prev, src, nil)
	if !proseGreen(out, 0, len(`one-time payments"`)) {
		t.Error("continuation up to the closing quote should be green")
	}
	for i := len(`one-time payments"`); i < len(out); i++ {
		if out[i].FG == emu.Green {
			t.Errorf("cell %d (%q) after the closing quote is green", i, out[i].Char)
		}
	}

	outPrev := proseLine(nil, prev, src)
	if !proseGreen(outPrev, len(`say `), len(prev)) {
		t.Error("opening half should be green when next closes it")
	}

	// prev ends open but src has no closing mark: nothing carries.
	for i, g := range proseLine(prev, proseTestLine("no marks here"), nil) {
		if g.FG == emu.Green {
			t.Errorf("cell %d green without a closing mark", i)
		}
	}
}
