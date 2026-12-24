package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

var specialKeys = map[string]rune{
	"up": tea.KeyUp, "down": tea.KeyDown, "left": tea.KeyLeft, "right": tea.KeyRight,
	"enter": tea.KeyEnter, "esc": tea.KeyEscape, "backspace": tea.KeyBackspace, "delete": tea.KeyDelete,
}

// press sends keys separated by spaces. It does not run commands.
func press(m model, keys string) model {
	for _, k := range strings.Fields(keys) {
		msg := tea.KeyPressMsg{Text: k, Code: []rune(k)[0]}
		if code, ok := specialKeys[k]; ok {
			msg = tea.KeyPressMsg{Code: code}
		}
		next, _ := m.Update(msg)
		m = next.(model)
	}
	return m
}

func resize(m model, w, h int) model {
	next, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	return next.(model)
}

func start(t *testing.T, papers map[string]string, w, h int) model {
	t.Helper()
	dir := library(t, papers)
	t.Setenv("PATH", t.TempDir()) // never start a real app
	st, warn, err := loadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	genres, err := scan(dir, st)
	if err != nil {
		t.Fatal(err)
	}
	return resize(newModel(dir, st, genres, warn), w, h)
}

func screen(m model) []string { return strings.Split(ansi.Strip(m.render()), "\n") }

func selected(m model) string {
	p, _ := m.selectedPaper()
	return p.Genre + "/" + p.Name
}

func numbered(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "line %d\n", i+1)
	}
	return b.String()
}

var sample = map[string]string{
	"A/one.pdf": numbered(100), "A/two.pdf": "short", "A/" + strings.Repeat("長い", 30) + ".pdf": "x",
	"B/three.pdf": "Wavelet text", "LongGenreName/four.pdf": "",
}

func TestViewFitsTheTerminal(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {79, 24}, {120, 40}, {20, 5}, {3, 3}, {1, 1}, {200, 4}} {
		for _, keys := range []string{"", "right", "right right j j", "o", "g", "g x", "d", "right d", "/", "/ w", "/ t enter l", "n", "n c 1 2"} {
			m := press(start(t, sample, size[0], size[1]), keys)
			lines := strings.Split(m.render(), "\n")
			if len(lines) > size[1] {
				t.Errorf("%v %q: %d lines", size, keys, len(lines))
			}
			for _, l := range lines {
				if w := lipgloss.Width(l); w > size[0] {
					t.Errorf("%v %q: line is %d wide: %q", size, keys, w, l)
				}
			}
		}
	}
}

func TestNarrowHidesNotes(t *testing.T) {
	m := press(start(t, sample, 79, 24), "right right right")
	if m.col != colPapers {
		t.Error("the cursor is in the hidden column")
	}
	s := strings.Join(screen(m), "\n")
	if !strings.Contains(s, "increase terminal width") || strings.Contains(s, "line 1") {
		t.Error(s)
	}
	m = resize(press(resize(m, 80, 24), "right"), 79, 24)
	if m.col != colPapers {
		t.Error("the cursor stayed in the hidden column")
	}
}

// Every line of a note must be reachable, one step at a time.
func TestNoteScroll(t *testing.T) {
	m := press(start(t, sample, 80, 24), "l l") // 19 rows
	if m.col != colNotes || !strings.Contains(m.render(), reverse.Render("notes")) {
		t.Fatal("the notes column is not active")
	}
	first := func() string { return strings.TrimSpace(ansi.Cut(screen(m)[3], 54, 80)) }
	last := func() string { return strings.TrimSpace(ansi.Cut(screen(m)[21], 54, 80)) }
	if first() != "line 1" || last() != "..." {
		t.Fatal(first(), last())
	}
	for i := 2; i <= 82; i++ {
		m = press(m, "j")
		if want := fmt.Sprint("line ", i); first() != want {
			t.Fatalf("top line is %q, want %q", first(), want)
		}
	}
	if last() != "line 100" {
		t.Error("the end does not show:", last())
	}
	m = press(m, "j down j")
	if first() != "line 82" {
		t.Error("scrolled past the end:", first())
	}
	m = press(m, "k up")
	if first() != "line 80" {
		t.Error("k and up:", first())
	}
	if before := selected(m); before != "A/one.pdf" {
		t.Error("scrolling moved the cursor to", before)
	}
	if m = press(m, "h j"); m.noteTop != 0 || selected(m) == "A/one.pdf" {
		t.Error("the next note does not start at its top")
	}
}

func TestNoteKeepsItsPlace(t *testing.T) {
	m := press(start(t, sample, 80, 24), "l l"+strings.Repeat(" j", 40))
	if r := resize(resize(m, 120, 24), 80, 24); r.noteTop != 40 {
		t.Error("after a resize:", r.noteTop)
	}
	if r := press(m, "h l"); r.noteTop != 40 {
		t.Error("after leaving the column:", r.noteTop)
	}
	// Coming back to the column shows what the editor saved.
	m = press(m, "h")
	write(t, notePath(m.dir, Paper{Name: "one.pdf"}), "changed")
	if m = press(m, "l"); m.noteTop != 0 || !strings.Contains(m.render(), "changed") {
		t.Error("the note is stale")
	}
}

func TestEsc(t *testing.T) {
	m := start(t, sample, 80, 24)
	quits := func(m model) bool {
		_, cmd := m.handle(tea.KeyPressMsg{Code: tea.KeyEscape})
		if cmd == nil {
			return false
		}
		_, ok := cmd().(tea.QuitMsg)
		return ok
	}
	if !quits(m) {
		t.Error("esc does not quit")
	}
	if m = press(m, "l l"); m.col != colNotes || !quits(m) {
		t.Error("esc does not quit from the notes column")
	}
	if quits(press(m, "d")) || quits(press(m, "/")) {
		t.Error("esc quits from a prompt or search")
	}
}

func TestEnterDoesNothingInTheMainView(t *testing.T) {
	m := press(start(t, sample, 80, 24), "right")
	if press(m, "enter").render() != m.render() {
		t.Error("enter changed the view")
	}
}

func TestSearch(t *testing.T) {
	m := press(start(t, sample, 80, 24), "/ W A V E")
	if len(m.results) != 1 || selected(m) != "B/three.pdf" {
		t.Fatal(m.results)
	}
	if m = press(m, "h j k l"); m.query != "WAVEhjkl" {
		t.Error("vim keys must be text here:", m.query)
	}
	m = press(m, "backspace backspace backspace backspace enter l")
	if m.col != colNotes {
		t.Error("cannot read the note of a result")
	}
	if m = press(m, "esc"); m.searching || selected(m) != "B/three.pdf" {
		t.Error("the cursor is not on the result:", selected(m))
	}
}

func TestGenreChange(t *testing.T) {
	m := press(start(t, sample, 80, 24), "right g b enter")
	if m.status != "genre B already exists" || m.mode != modeGenre {
		t.Error(m.status)
	}
	m = press(m, "backspace N e w enter")
	if m.status != "genre set" || selected(m) != "New/one.pdf" {
		t.Error(m.status, selected(m))
	}
}

func TestDeletePaperPrompt(t *testing.T) {
	m := press(start(t, sample, 80, 24), "right d")
	s := strings.Join(screen(m), "\n")
	if !strings.Contains(s, "delete paper one ") {
		t.Fatal(s)
	}
	for _, keys := range []string{"enter", "esc", "j k enter"} { // cancel is the default
		if c := press(m, keys); c.mode != modeMain || selected(c) != "A/one.pdf" || !exists(filepath.Join(m.dir, "pdfs/A/one.pdf")) {
			t.Error(keys, "did not cancel")
		}
	}
	m.state.LastOpened["one.pdf"] = at(1)
	m = press(m, "j enter")
	if m.status != "moved to trash" || selected(m) != "A/two.pdf" || len(trashFiles(t)) != 2 {
		t.Error(m.status, selected(m), trashFiles(t))
	}
	if st, _, _ := loadState(m.dir); len(st.LastOpened) != 0 {
		t.Error("state keeps the deleted paper:", st)
	}
}

func TestDeleteLastPaperOfGenre(t *testing.T) {
	m := press(start(t, sample, 80, 24), "down right d down enter") // B has one paper
	if m.status != "moved to trash" || m.col != colGenre || selected(m) != "LongGenreName/four.pdf" {
		t.Error(m.status, m.col, selected(m))
	}
	m = press(start(t, map[string]string{"A/a.pdf": "n"}, 80, 24), "right d down enter right right d o g")
	if m.mode != modeMain || len(m.visible()) != 0 {
		t.Error("an empty library opens prompts")
	}
}

func TestDeleteFromSearch(t *testing.T) {
	m := press(start(t, sample, 80, 24), "/ w a v e enter d j enter")
	if !m.searching || len(m.results) != 0 || exists(filepath.Join(m.dir, "pdfs/B/three.pdf")) {
		t.Error(m.results)
	}
}

func TestRemoveGenrePrompt(t *testing.T) {
	m := press(start(t, sample, 80, 24), "d")
	if s := strings.Join(screen(m), "\n"); !strings.Contains(s, "remove genre A") {
		t.Fatal(s)
	}
	if c := press(m, "enter"); len(c.visible()) != 3 {
		t.Error("cancel removed the genre")
	}
	m = press(m, "down enter")
	if m.status != "genre removed" || selected(m) != "unsorted/one.pdf" || exists(filepath.Join(m.dir, "pdfs/A")) {
		t.Error(m.status, selected(m))
	}
	if m = press(m, "d"); m.mode != modeMain || m.status != "unsorted cannot be removed" {
		t.Error(m.status)
	}
}

// Empty genres show only in the genre picker, so they are removed there.
func TestRemoveEmptyGenre(t *testing.T) {
	m := start(t, map[string]string{"B/b.pdf": ""}, 80, 24)
	os.Mkdir(filepath.Join(m.dir, "pdfs/Empty"), 0o755)
	m.refresh("B", "b.pdf")
	m = press(m, "g down delete down enter")
	if m.status != "genre removed" || exists(filepath.Join(m.dir, "pdfs/Empty")) || selected(m) != "B/b.pdf" {
		t.Error(m.status, selected(m))
	}
}

func TestMarquee(t *testing.T) {
	if got := marquee("short", 8, 3); got != "short" {
		t.Error(got)
	}
	want := []string{"abcdef", "bcdefg", "cdefg ", "defg  ", "efg   ", "fg   a", "g   ab", "   abc", "  abcd", " abcde", "abcdef"}
	for off, w := range want {
		if got := marquee("abcdefg", 6, off); got != w {
			t.Errorf("%d: %q, want %q", off, got, w)
		}
	}
}

func TestCreateNote(t *testing.T) {
	m := press(start(t, sample, 80, 24), "down n c h j c")
	if s := strings.Join(screen(m), "\n"); m.mode != modeName || !strings.Contains(s, "new note") || !strings.Contains(s, "hjc") {
		t.Fatal(s)
	}
	if c := press(m, "esc"); c.mode != modePicker || press(c, "c").nameInput != "" {
		t.Error("esc does not go back to the picker")
	}
	bad := press(m, "backspace backspace backspace t h r e e enter")
	if bad.mode != modeName || bad.status != "file already exists" {
		t.Error("a used name:", bad.mode, bad.status)
	}
	m = press(m, "backspace backspace backspace 1 2 - 2 4 enter")
	if m.mode != modeMain || m.col != colPapers || selected(m) != "B/12-24.md" {
		t.Fatal(m.mode, m.status, selected(m))
	}
	if !exists(filepath.Join(m.dir, "pdfs/B/12-24.md")) {
		t.Error("no file")
	}
	if st, _, _ := loadState(m.dir); st.LastOpened["12-24.md"].IsZero() {
		t.Error("the time was not saved")
	}
	write(t, filepath.Join(m.dir, "pdfs/B/12-24.md"), "zebra")
	if s := press(m, "/ z e b r a"); selected(s) != "B/12-24.md" || !strings.Contains(s.render(), "zebra") {
		t.Error("search does not find the note text")
	}
	if o := press(m, "o"); o.mode != modeMain || !strings.HasPrefix(o.status, "open: ") {
		t.Error("o does not open the note at once:", o.mode, o.status) // the test has no xdg-open
	}
	if s := strings.Join(screen(press(m, "d")), "\n"); !strings.Contains(s, "delete note 12-24 ") {
		t.Error(s)
	}
}

func TestCreateNoteInEmptyLibrary(t *testing.T) {
	if m := press(start(t, nil, 80, 24), "n c a enter"); selected(m) != "unsorted/a.md" {
		t.Error(m.status, selected(m))
	}
}

func TestNamesShowNoExtension(t *testing.T) {
	exact := strings.Repeat("x", papersWidth) // fits only without its extension
	m := start(t, map[string]string{"A/one.PDF": "", "A/v1.5 notes.md": "", "A/" + exact + ".pdf": ""}, 80, 24)
	s := strings.Join(screen(m), "\n")
	for _, want := range []string{"files", "one ", "v1.5 notes ", exact} {
		if !strings.Contains(s, want) {
			t.Errorf("no %q in:\n%s", want, s)
		}
	}
	if low := strings.ToLower(s); strings.Contains(low, ".pdf") || strings.Contains(low, ".md") || strings.Contains(low, "papers") {
		t.Error(s)
	}
	m.selectPaper("A", exact+".pdf")
	if m.needsScroll() {
		t.Error("a name that fits scrolls")
	}
}
