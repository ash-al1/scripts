package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// library makes a data dir in a temp folder. Keys are "Genre/name.pdf", or
// "Genre/name.md" for a note with no PDF. Every paper gets a note with the given
// text. The trash and the home folder are in
// temp folders too, so tests never touch real files.
func library(t *testing.T, papers map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("BRADLEY_DIR", dir)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", "")
	for path, note := range papers {
		write(t, filepath.Join(dir, "pdfs", path), "%PDF-1.4 "+path)
		write(t, notePath(dir, Paper{Name: filepath.Base(path), Genre: filepath.Dir(path)}), note)
	}
	return dir
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func trashFiles(t *testing.T) []string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(os.Getenv("HOME"), ".local/share/Trash/files/*"))
	infos, _ := filepath.Glob(filepath.Join(os.Getenv("HOME"), ".local/share/Trash/info/*.trashinfo"))
	if len(files) != len(infos) {
		t.Fatalf("%d trashed files but %d info files", len(files), len(infos))
	}
	for i := range files {
		files[i] = filepath.Base(files[i])
	}
	return files
}

func at(day int) time.Time { return time.Date(2026, 9, day, 10, 0, 0, 0, time.UTC) }

func TestScanAndOrder(t *testing.T) {
	dir := library(t, map[string]string{
		"B/old.pdf": "", "B/new.PDF": "", "B/never.pdf": "", "A/x.pdf": "", "unsorted/Zed.pdf": "",
	})
	write(t, filepath.Join(dir, "pdfs/A/.hidden.pdf"), "")
	write(t, filepath.Join(dir, "pdfs/A/notes.txt"), "")
	write(t, filepath.Join(dir, "pdfs/A/deep/er.pdf"), "")
	write(t, filepath.Join(dir, "pdfs/loose.pdf"), "")
	write(t, filepath.Join(dir, "knowledge/guide.pdf"), "")
	os.MkdirAll(filepath.Join(dir, "pdfs/Empty"), 0o755)

	st := newState()
	st.LastOpened["old.pdf"], st.LastOpened["new.PDF"] = at(1), at(2)
	genres, err := scan(dir, st)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, g := range genres {
		got = append(got, g.Name+":")
		for _, p := range g.Papers {
			got = append(got, p.Name)
		}
	}
	want := "B: new.PDF old.pdf never.pdf A: x.pdf Empty: unsorted: Zed.pdf"
	if s := strings.Join(got, " "); s != want {
		t.Errorf("got  %s\nwant %s", s, want)
	}
	if n := len(visibleGenres(genres)); n != 3 {
		t.Errorf("%d visible genres, want 3", n)
	}
}

func TestState(t *testing.T) {
	dir := library(t, nil)
	st, warn, err := loadState(dir)
	if err != nil || warn != "" || len(st.LastOpened) != 0 {
		t.Fatal(st, warn, err)
	}
	st.LastOpened["a.pdf"] = at(3)
	if err := saveState(dir, st); err != nil {
		t.Fatal(err)
	}
	if st, _, _ = loadState(dir); !st.LastOpened["a.pdf"].Equal(at(3)) {
		t.Error("time was not saved", st)
	}
	if exists(filepath.Join(dir, "state.json.tmp")) {
		t.Error("temp file is still there")
	}

	write(t, filepath.Join(dir, "state.json"), "{oops")
	st, warn, err = loadState(dir)
	if err != nil || warn == "" || len(st.LastOpened) != 0 {
		t.Fatal(st, warn, err)
	}
	bad, _ := filepath.Glob(filepath.Join(dir, "state.json.bad.*"))
	if len(bad) != 1 || read(t, bad[0]) != "{oops" {
		t.Error("the corrupt file was not kept", bad)
	}
}

func TestUpload(t *testing.T) {
	dir := library(t, map[string]string{"A/have.pdf": ""})
	write(t, filepath.Join(dir, "notes/orphan.md"), "keep me")
	in := t.TempDir()
	reject := map[string]string{
		"fake.pdf": "nope", "text.txt": "%PDF-", "HAVE.PDF": "%PDF-", "orphan.pdf": "%PDF-",
	}
	for name, text := range reject {
		write(t, filepath.Join(in, name), text)
		if got, err := uploadPDF(dir, filepath.Join(in, name)); err == nil || got != "" {
			t.Errorf("%s was accepted", name)
		}
		if read(t, filepath.Join(in, name)) != text {
			t.Errorf("%s changed", name)
		}
	}
	if _, err := uploadPDF(dir, filepath.Join(dir, "pdfs/A/have.pdf")); err == nil {
		t.Error("accepted a file from the data dir")
	}
	src := filepath.Join(in, "Good One.PDF")
	write(t, src, "%PDF-1.7")
	name, err := uploadPDF(dir, src)
	if err != nil || name != "Good One.PDF" {
		t.Fatal(name, err)
	}
	if exists(src) || !exists(filepath.Join(dir, "pdfs/unsorted/Good One.PDF")) || read(t, notePath(dir, Paper{Name: name})) != "" {
		t.Error("upload is incomplete")
	}
}

func TestCopyThenRemove(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	write(t, a, "text")
	write(t, b, "other")
	if err := moveFile(a, b); err != errExists {
		t.Error("moveFile replaced a file:", err)
	}
	if err := copyThenRemove(a, b); err == nil || read(t, a) != "text" || read(t, b) != "other" {
		t.Error("copyThenRemove replaced a file:", err)
	}
	if err := copyThenRemove(a, filepath.Join(dir, "c")); err != nil || exists(a) || read(t, filepath.Join(dir, "c")) != "text" {
		t.Error("copy failed:", err)
	}
}

func TestDeletePaper(t *testing.T) {
	dir := library(t, map[string]string{"A/a b?.pdf": "my note", "A/keep.pdf": "keep"})
	p := Paper{Name: "a b?.pdf", Genre: "A"}
	if err := deletePaper(dir, p); err != nil {
		t.Fatal(err)
	}
	if exists(paperPath(dir, p)) || exists(notePath(dir, p)) {
		t.Error("files are still in the library")
	}
	if got := trashFiles(t); !slices.Equal(got, []string{"a b?.md", "a b?.pdf"}) {
		t.Error("trash:", got)
	}
	info := read(t, filepath.Join(os.Getenv("HOME"), ".local/share/Trash/info/a b?.md.trashinfo"))
	if !strings.HasPrefix(info, "[Trash Info]\nPath="+dir+"/notes/a%20b%3F.md\nDeletionDate=20") {
		t.Error("info:", info)
	}
	if read(t, notePath(dir, Paper{Name: "keep.pdf"})) != "keep" {
		t.Error("another note changed")
	}

	// The same name again must not replace what is in the trash.
	write(t, paperPath(dir, p), "%PDF- second")
	if err := deletePaper(dir, p); err != nil { // it has no note this time
		t.Fatal(err)
	}
	if got := trashFiles(t); len(got) != 3 || !slices.Contains(got, "a b?.2.pdf") {
		t.Error("trash:", got)
	}
}

func TestDeletePaperAllOrNothing(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	dir := library(t, map[string]string{"A/a.pdf": "my note"})
	notes := filepath.Join(dir, "notes")
	os.Chmod(notes, 0o555) // the note cannot leave its folder
	defer os.Chmod(notes, 0o755)
	if err := deletePaper(dir, Paper{Name: "a.pdf", Genre: "A"}); err == nil {
		t.Fatal("no error")
	}
	if !exists(filepath.Join(dir, "pdfs/A/a.pdf")) || read(t, filepath.Join(notes, "a.md")) != "my note" {
		t.Error("the paper is half deleted")
	}
	if got := trashFiles(t); len(got) != 0 {
		t.Error("trash:", got)
	}
}

func TestDeletePaperKeepsSharedNote(t *testing.T) {
	dir := library(t, map[string]string{"A/a.pdf": "shared", "B/a.pdf": "shared"})
	if err := deletePaper(dir, Paper{Name: "a.pdf", Genre: "A"}); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(dir, "pdfs/B/a.pdf")) || read(t, notePath(dir, Paper{Name: "a.pdf"})) != "shared" {
		t.Error("the other paper lost its files")
	}
}

func TestRemoveGenre(t *testing.T) {
	dir := library(t, map[string]string{"A/a.pdf": "na", "A/b.PDF": "nb", "B/c.pdf": "nc"})
	if err := removeGenre(dir, "A"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"pdfs/unsorted/a.pdf", "pdfs/unsorted/b.PDF", "pdfs/B/c.pdf", "notes/a.md", "notes/b.md"} {
		if !exists(filepath.Join(dir, f)) {
			t.Error("missing", f)
		}
	}
	if exists(filepath.Join(dir, "pdfs/A")) {
		t.Error("the folder is still there")
	}
	if err := removeGenre(dir, unsorted); err == nil || !exists(filepath.Join(dir, "pdfs/unsorted/a.pdf")) {
		t.Error("unsorted was removed:", err)
	}
}

func TestRemoveGenreChangesNothingIfBlocked(t *testing.T) {
	for _, extra := range []string{"pdfs/A/data.txt", "pdfs/A/sub/x.pdf", "pdfs/unsorted/b.pdf"} {
		dir := library(t, map[string]string{"A/a.pdf": "", "A/b.pdf": ""})
		write(t, filepath.Join(dir, extra), "mine")
		if err := removeGenre(dir, "A"); err == nil {
			t.Error(extra, "no error")
		}
		for _, f := range []string{"pdfs/A/a.pdf", "pdfs/A/b.pdf", extra} {
			if !exists(filepath.Join(dir, f)) {
				t.Error(extra, "moved", f)
			}
		}
	}
}

func TestNewNote(t *testing.T) {
	dir := library(t, map[string]string{"A/have.pdf": "", "B/12-23.md": "yesterday"})
	write(t, filepath.Join(dir, "notes/orphan.md"), "keep me")
	for _, title := range []string{"", "  ", ".md", ".hidden", "a/b", "../x", "HAVE", "12-23", "orphan"} {
		if p, err := newNote(dir, "A", title); err == nil {
			t.Errorf("%q was accepted as %v", title, p)
		}
	}
	if read(t, filepath.Join(dir, "pdfs/B/12-23.md")) != "yesterday" {
		t.Error("a note was replaced")
	}
	for title, want := range map[string]string{"12-24": "12-24.md", " v1.2 plan ": "v1.2 plan.md", "typed.md": "typed.md"} {
		p, err := newNote(dir, "A", title)
		if err != nil || p.Name != want || read(t, filepath.Join(dir, "pdfs/A", want)) != "" {
			t.Errorf("%q: %v %v", title, p, err)
		}
		if exists(filepath.Join(dir, "notes", want)) {
			t.Error("a second file in notes/ for", title)
		}
	}
	src := filepath.Join(t.TempDir(), "12-24.pdf")
	write(t, src, "%PDF-")
	if _, err := uploadPDF(dir, src); err != errExists || !exists(src) {
		t.Error("a pdf took the name of a note:", err)
	}
}

// A note with no PDF is one file that moves and goes to the trash as one.
func TestNoteOnlyMovesAndDeletes(t *testing.T) {
	dir := library(t, map[string]string{"A/day.md": "text", "A/a.pdf": "na"})
	if err := removeGenre(dir, "A"); err != nil {
		t.Fatal(err)
	}
	p := Paper{Name: "day.md", Genre: unsorted}
	if read(t, notePath(dir, p)) != "text" || exists(filepath.Join(dir, "pdfs/A")) {
		t.Error("the note did not move")
	}
	if err := deletePaper(dir, p); err != nil {
		t.Fatal(err)
	}
	if got := trashFiles(t); !slices.Equal(got, []string{"day.md"}) || exists(paperPath(dir, p)) {
		t.Error("trash:", got)
	}
}

// Files put there by hand can share a name. Their notes are different files.
func TestDeleteBesideNoteOfTheSameName(t *testing.T) {
	dir := library(t, map[string]string{"A/x.pdf": "of the pdf", "A/x.md": "alone"})
	if err := deletePaper(dir, Paper{Name: "x.pdf", Genre: "A"}); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(dir, "pdfs/A/x.md")) != "alone" || exists(filepath.Join(dir, "notes/x.md")) {
		t.Error("the wrong note was deleted")
	}
}
