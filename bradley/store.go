package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	unsorted     = "unsorted"
	maxNoteBytes = 1 << 20
)

// Paper is one entry: a PDF, or a note with no PDF. Its filename is the key and
// is unique in the library.
type Paper struct {
	Name       string // filename, with extension
	Genre      string
	LastOpened time.Time // zero if never opened
	HasNote    bool
}

// Genre is one folder directly under pdfs/.
type Genre struct {
	Name       string
	Papers     []Paper
	LastOpened time.Time // newest of its papers
}

// State is the content of state.json.
type State struct {
	Version    int                  `json:"version"`
	LastOpened map[string]time.Time `json:"last_opened"`
}

func newState() State {
	return State{Version: 1, LastOpened: map[string]time.Time{}}
}

// dataDir returns $BRADLEY_DIR, or the current directory if it is not set.
func dataDir() (string, error) {
	dir := os.Getenv("BRADLEY_DIR")
	if dir == "" {
		return os.Getwd()
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("BRADLEY_DIR: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("BRADLEY_DIR: %s is not a directory", dir)
	}
	return filepath.Abs(dir)
}

func paperPath(dir string, p Paper) string {
	return filepath.Join(dir, "pdfs", p.Genre, p.Name)
}

func noteName(paper string) string {
	return strings.TrimSuffix(paper, filepath.Ext(paper)) + ".md"
}

// notePath is in notes/ for a PDF. A note with no PDF is itself the file in the
// genre folder.
func notePath(dir string, p Paper) string {
	if isNoteName(p.Name) {
		return paperPath(dir, p)
	}
	return filepath.Join(dir, "notes", noteName(p.Name))
}

func hidden(name string) bool { return strings.HasPrefix(name, ".") }

func isPDFName(name string) bool {
	return strings.EqualFold(filepath.Ext(name), ".pdf")
}

func isNoteName(name string) bool { return filepath.Ext(name) == ".md" }

// isPaper reports whether a file in a genre folder is a paper.
func isPaper(f fs.DirEntry) bool {
	return f.Type().IsRegular() && !hidden(f.Name()) && (isPDFName(f.Name()) || isNoteName(f.Name()))
}

// scan reads the library from disk and returns all genres, in display order.
// Missing folders are not an error: they appear on the first upload.
func scan(dir string, st State) ([]Genre, error) {
	notes := map[string]bool{}
	files, err := os.ReadDir(filepath.Join(dir, "notes"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, f := range files {
		if f.Type().IsRegular() && !hidden(f.Name()) {
			notes[f.Name()] = true
		}
	}

	folders, err := os.ReadDir(filepath.Join(dir, "pdfs"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var genres []Genre
	for _, d := range folders {
		if !d.IsDir() || hidden(d.Name()) {
			continue
		}
		g := Genre{Name: d.Name()}
		files, err := os.ReadDir(filepath.Join(dir, "pdfs", g.Name))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if !isPaper(f) {
				continue
			}
			g.Papers = append(g.Papers, Paper{
				Name:    f.Name(),
				Genre:   g.Name,
				HasNote: isNoteName(f.Name()) || notes[noteName(f.Name())],
			})
		}
		genres = append(genres, g)
	}
	order(genres, st)
	return genres, nil
}

// order fills in the last-opened times and sorts the papers in each genre, then
// the genres: newest first, never-opened at the bottom by name.
func order(genres []Genre, st State) {
	for i := range genres {
		g := &genres[i]
		g.LastOpened = time.Time{}
		for j := range g.Papers {
			p := &g.Papers[j]
			p.LastOpened = st.LastOpened[p.Name]
			if p.LastOpened.After(g.LastOpened) {
				g.LastOpened = p.LastOpened
			}
		}
		slices.SortFunc(g.Papers, func(a, b Paper) int {
			return byRecent(a.LastOpened, b.LastOpened, a.Name, b.Name)
		})
	}
	slices.SortFunc(genres, func(a, b Genre) int {
		return byRecent(a.LastOpened, b.LastOpened, a.Name, b.Name)
	})
}

func byRecent(ta, tb time.Time, na, nb string) int {
	if ta.IsZero() != tb.IsZero() {
		if ta.IsZero() {
			return 1
		}
		return -1
	}
	if c := tb.Compare(ta); c != 0 {
		return c
	}
	if c := cmp.Compare(strings.ToLower(na), strings.ToLower(nb)); c != 0 {
		return c
	}
	return cmp.Compare(na, nb)
}

// visibleGenres returns the genres that hold at least one paper.
func visibleGenres(genres []Genre) []Genre {
	var out []Genre
	for _, g := range genres {
		if len(g.Papers) > 0 {
			out = append(out, g)
		}
	}
	return out
}

var genreName = regexp.MustCompile(`^[A-Za-z]{1,32}$`)

// moveToGenre moves the file of p to genre and creates the folder if it is
// missing. The note of a PDF stays where it is.
func moveToGenre(dir string, p Paper, genre string) error {
	if p.Genre == genre {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(dir, "pdfs", genre), 0o755); err != nil {
		return err
	}
	return moveFile(paperPath(dir, p), paperPath(dir, Paper{Name: p.Name, Genre: genre}))
}

// removeGenre moves every paper of genre to unsorted and removes the empty
// folder. It checks everything first, so it changes nothing if a file is in the
// way.
func removeGenre(dir, genre string) error {
	if genre == unsorted {
		return errors.New("unsorted cannot be removed")
	}
	folder := filepath.Join(dir, "pdfs", genre)
	files, err := os.ReadDir(folder)
	if err != nil {
		return err
	}
	for _, f := range files {
		if !isPaper(f) {
			return fmt.Errorf("genre not removed: %s is not a paper", f.Name())
		}
		_, err := os.Lstat(paperPath(dir, Paper{Name: f.Name(), Genre: unsorted}))
		if err == nil {
			return fmt.Errorf("genre not removed: %s is already in unsorted", f.Name())
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	for _, f := range files {
		if err := moveToGenre(dir, Paper{Name: f.Name(), Genre: genre}, unsorted); err != nil {
			return err
		}
	}
	return os.Remove(folder) // fails if the folder is not empty
}

// deletePaper moves the file of p and its note to the trash, or neither of them.
// The note stays if another PDF uses it too.
func deletePaper(dir string, p Paper) error {
	genres, err := scan(dir, newState())
	if err != nil {
		return err
	}
	shared := false
	for _, g := range genres {
		for _, q := range g.Papers {
			if notePath(dir, q) == notePath(dir, p) && (q.Name != p.Name || q.Genre != p.Genre) {
				shared = true
			}
		}
	}
	undo, err := trash(paperPath(dir, p))
	if err != nil || shared || isNoteName(p.Name) {
		return err
	}
	if _, err := trash(notePath(dir, p)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		if uerr := undo(); uerr != nil {
			return fmt.Errorf("%w; the pdf is in the trash: %w", err, uerr)
		}
		return err
	}
	return nil
}

// uploadPDF checks src, moves it to pdfs/unsorted/ and creates its empty note.
// It returns the filename. The name is non-empty once the PDF has moved, even
// if a later step failed.
func uploadPDF(dir, src string) (string, error) {
	info, err := os.Lstat(src)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	name := filepath.Base(src)
	if hidden(name) || !isPDFName(name) {
		return "", errors.New("not a pdf file")
	}
	if ok, err := hasPDFHeader(src); err != nil {
		return "", err
	} else if !ok {
		return "", errors.New("not a pdf file")
	}
	if inDir(dir, src) {
		return "", errors.New("file is already in the bradley folder")
	}

	if err := checkFree(dir, name); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(dir, "pdfs", unsorted), 0o755); err != nil {
		return "", err
	}
	p := Paper{Name: name, Genre: unsorted}
	if err := moveFile(src, paperPath(dir, p)); err != nil {
		return "", err
	}
	if err := createNote(dir, p); err != nil {
		return name, fmt.Errorf("create note: %w", err)
	}
	return name, nil
}

// checkFree returns errExists if a paper or a note already uses name, whatever
// its extension or case.
func checkFree(dir, name string) error {
	genres, err := scan(dir, newState())
	if err != nil {
		return err
	}
	for _, g := range genres {
		for _, p := range g.Papers {
			if strings.EqualFold(noteName(p.Name), noteName(name)) {
				return errExists
			}
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "notes", noteName(name))); err == nil {
		return errExists
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// newNote creates an empty note with no PDF in genre. title is the filename
// without its extension.
func newNote(dir, genre, title string) (Paper, error) {
	title = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(title), ".md"))
	switch {
	case title == "":
		return Paper{}, errors.New("name is empty")
	case hidden(title):
		return Paper{}, errors.New("name cannot start with a dot")
	case strings.Contains(title, "/"):
		return Paper{}, errors.New("name cannot contain /")
	}
	p := Paper{Name: title + ".md", Genre: genre, HasNote: true}
	if err := checkFree(dir, p.Name); err != nil {
		return Paper{}, err
	}
	return p, createNote(dir, p)
}

func hasPDFHeader(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	head := make([]byte, 5)
	_, err = io.ReadFull(f, head)
	return err == nil && string(head) == "%PDF-", nil
}

// inDir reports whether path is inside dir, with symlinks resolved.
func inDir(dir, path string) bool {
	resolve := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		if a, err := filepath.Abs(p); err == nil {
			p = a
		}
		return p
	}
	rel, err := filepath.Rel(resolve(dir), resolve(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

var errExists = errors.New("file already exists")

// moveFile moves a file and never replaces an existing file.
func moveFile(src, dst string) error {
	if _, err := os.Lstat(dst); err == nil {
		return errExists
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	err := os.Rename(src, dst)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	return copyThenRemove(src, dst)
}

// copyThenRemove moves a file across disks. The source is removed only after
// the copy is synced and has the same size.
func copyThenRemove(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = sameSize(src, dst)
	}
	if err != nil {
		os.Remove(dst) // our own partial copy; the source is untouched
		return err
	}
	return os.Remove(src)
}

func sameSize(a, b string) error {
	ia, err := os.Stat(a)
	if err != nil {
		return err
	}
	ib, err := os.Stat(b)
	if err != nil {
		return err
	}
	if ia.Size() != ib.Size() {
		return errors.New("copy is incomplete")
	}
	return nil
}

// createNote creates the empty note of a paper. It fails with fs.ErrExist if
// the note is already there.
func createNote(dir string, p Paper) error {
	path := notePath(dir, p)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	return f.Close()
}

// readNote reads at most maxNoteBytes of a note. more reports that the file is
// longer. A missing note is empty.
func readNote(path string) (text string, more bool, err error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	buf := make([]byte, maxNoteBytes+1)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", false, err
	}
	if n > maxNoteBytes {
		return string(buf[:maxNoteBytes]), true, nil
	}
	return string(buf[:n]), false, nil
}

// loadState reads state.json. A missing file gives empty state. A corrupt file
// is moved aside, and warn says so.
func loadState(dir string) (st State, warn string, err error) {
	path := filepath.Join(dir, "state.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return newState(), "", nil
	}
	if err != nil {
		return newState(), "", err
	}
	if err := json.Unmarshal(data, &st); err == nil {
		st.Version = 1
		if st.LastOpened == nil {
			st.LastOpened = map[string]time.Time{}
		}
		return st, "", nil
	}
	bad := fmt.Sprintf("%s.bad.%d", path, time.Now().Unix())
	if _, err := os.Lstat(bad); !errors.Is(err, fs.ErrNotExist) {
		return newState(), "", fmt.Errorf("state.json is corrupt and %s already exists", filepath.Base(bad))
	}
	if err := os.Rename(path, bad); err != nil {
		return newState(), "", err
	}
	return newState(), "state.json is corrupt, moved to " + filepath.Base(bad), nil
}

// saveState writes state.json atomically: temp file, fsync, rename.
func saveState(dir string, st State) error {
	st.Version = 1
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "state.json.tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "state.json"))
}
