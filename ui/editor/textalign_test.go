package editor

import (
	"strings"
	"testing"

	"github.com/egoist/mygo/style"
)

func TestTextAlignPlacesRowsInTheRoom(t *testing.T) {
	short := "Centered title   "
	long := strings.Repeat("words that wrap ", 30)
	doc := short + "\n" + long + "\n\n" + strings.Repeat("x", 400)
	text := strings.TrimRight(short, " ")
	empty := len(short) + 1 + len(long) + 1
	mount := func(a style.Alignment, wrap bool) (*editor, func(int) float32) {
		st := &State{Buffer: NewBuffer(doc), TextAlign: a, SoftWrap: wrap}
		tt := newTester(func() { View(st).Style(fillStyle) }, 600, 400)
		tt.Frame()
		return &st.ed, func(off int) float32 {
			t.Helper()
			r, ok := st.ed.caretRect(off)
			if !ok {
				t.Fatalf("no caret at %d", off)
			}
			return r.X
		}
	}

	if _, x := mount(style.Start, true); x(0) != 0 || x(empty) != 0 {
		t.Errorf("Start: the lines start at %v and %v", x(0), x(empty))
	}

	ed, x := mount(style.Center, true)
	room := ed.textWidth()
	left, right := x(0), x(len(text))
	if left <= 0 || abs32(left-(room-right)) > 1 {
		t.Errorf("Center: the text is at %v to %v in %v, the spaces after it counted", left, right, room)
	}
	if off := ed.offsetAt(x(4)+1, ed.rowTop(0)+1); off != 4 {
		t.Errorf("Center: a click on the caret at 4 gives %d", off)
	}
	if got := x(empty); abs32(got-room/2) > 1 {
		t.Errorf("Center: the caret of an empty line is at %v, not in the middle of %v", got, room/2)
	}

	ed, x = mount(style.End, true)
	if got := x(len(text)); abs32(got-room) > 1 {
		t.Errorf("End: the text ends at %v, not at %v", got, room)
	}
	l := ed.view.line(1)
	if len(l.rows) < 2 {
		t.Fatalf("the long line does not wrap in %v", room)
	}
	for i, r := range l.rows[:len(l.rows)-1] {
		if end := r.indent + r.width - ed.view.runsWidth(l.disp, l.faces, r.to-1, r.to); abs32(end-room) > 1 {
			t.Errorf("End: row %d of the wrapped line ends at %v, not at %v", i, end, room)
		}
	}

	if _, x := mount(style.End, false); x(empty+1) != 0 || abs32(x(len(text))-room) > 1 {
		t.Errorf("End without wrap: the line wider than the room starts at %v, the short one ends at %v", x(empty+1), x(len(text)))
	}
}

func abs32(f float32) float32 {
	if f < 0 {
		return -f
	}
	return f
}
