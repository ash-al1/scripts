package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/filepicker"
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/sahilm/fuzzy"
)

const (
	minWidth    = 80 // below this the notes column is hidden
	genreWidth  = 8
	papersWidth = 38
	notesLeft   = 56 // everything on a row that is not the notes column
	statusTime  = 10 * time.Second
	scrollPause = time.Second
	scrollStep  = 250 * time.Millisecond
)

type mode int

const (
	modeMain mode = iota
	modeOpen
	modePicker
	modeName // names a new note, over the picker
	modeGenre
	modeConfirm
)

const (
	colGenre = iota
	colPapers
	colNotes
)

var (
	plain    = lipgloss.NewStyle()
	reverse  = lipgloss.NewStyle().Reverse(true)
	bold     = lipgloss.NewStyle().Bold(true)
	dim      = lipgloss.NewStyle().Faint(true)
	boxStyle = lipgloss.NewStyle().Border(lipgloss.NormalBorder()).Padding(0, 1)
)

type model struct {
	dir    string
	state  State
	genres []Genre // all genres, empty ones too

	mode     mode
	col      int
	genreCur int // index into visible()
	paperCur int

	width, height int

	status   string
	statusID int

	note      string   // text of the selected paper's note
	noteMore  bool     // the file is longer than note
	noteFor   string   // the paper name that note belongs to
	noteLines []string // note wrapped to noteWidth
	noteWidth int      // 0 if note is not wrapped yet
	noteTop   int      // first line shown

	openSel      int    // open prompt: 0 pdf, 1 notes
	confirmSel   int    // delete prompt: 0 cancel, 1 go ahead
	confirmGenre string // the genre to remove, or empty to delete the paper
	genreInput   string // genre picker
	genreSel     int
	picker       filepicker.Model
	nameInput    string // name of the new note

	searching bool
	typing    bool // the query is being edited
	query     string
	noteText  map[string]string // lower-case notes by paper name, only while searching
	results   []Paper
	resultCur int
	// Where the cursor was before the search.
	oldCol   int
	oldGenre string
	oldPaper string

	// Scrolling of long selected names.
	scrollFor string // what is scrolling; a change resets the position
	scrollID  int
	scrollOff int
	scrolling bool
}

type (
	clearStatusMsg int
	scrollMsg      int
)

func newModel(dir string, st State, genres []Genre, warn string) model {
	m := model{dir: dir, state: st, genres: genres}
	if warn != "" {
		m.status, m.statusID = warn, 1
	}
	m.loadNote()
	return m
}

func (m model) Init() tea.Cmd {
	if m.status == "" {
		return nil
	}
	return clearStatusAfter(m.statusID)
}

func clearStatusAfter(id int) tea.Cmd {
	return tea.Tick(statusTime, func(time.Time) tea.Msg { return clearStatusMsg(id) })
}

func (m *model) setStatus(s string) tea.Cmd {
	m.status = s
	m.statusID++
	return clearStatusAfter(m.statusID)
}

// Selection

func (m model) visible() []Genre { return visibleGenres(m.genres) }

func (m model) selectedPaper() (Paper, bool) {
	if m.searching {
		if m.resultCur < len(m.results) {
			return m.results[m.resultCur], true
		}
		return Paper{}, false
	}
	gs := m.visible()
	if m.genreCur >= len(gs) || m.paperCur >= len(gs[m.genreCur].Papers) {
		return Paper{}, false
	}
	return gs[m.genreCur].Papers[m.paperCur], true
}

// loadNote reads the note of the selected paper. The scroll position stays if
// it is the same paper as before.
func (m *model) loadNote() tea.Cmd {
	m.note, m.noteMore, m.noteWidth = "", false, 0
	p, ok := m.selectedPaper()
	if p.Name != m.noteFor {
		m.noteFor, m.noteTop = p.Name, 0
	}
	if !ok {
		return nil
	}
	text, more, err := readNote(notePath(m.dir, p))
	if err != nil {
		return m.setStatus(err.Error())
	}
	m.note, m.noteMore = clean(text), more
	return nil
}

// refresh reads the library again and puts the cursor on the given paper.
func (m *model) refresh(genre, name string) tea.Cmd {
	genres, err := scan(m.dir, m.state)
	if err != nil {
		return m.setStatus(err.Error())
	}
	m.genres = genres
	if m.searching {
		m.findResults()
		m.resultCur = 0
		for i, p := range m.results {
			if p.Name == name && p.Genre == genre {
				m.resultCur = i
			}
		}
	} else {
		m.selectPaper(genre, name)
	}
	return m.loadNote()
}

// syncNote wraps the note to the column and keeps the scroll position inside
// it. Notes wrap here and not in View, so that scrolling a long note is cheap.
func (m *model) syncNote() {
	if m.width < minWidth {
		if m.col == colNotes {
			m.col = colPapers
		}
		return
	}
	if w := m.width - notesLeft; w != m.noteWidth {
		old := len(m.noteLines)
		m.noteLines = wrapNote(m.note, m.noteMore, w)
		if m.noteWidth != 0 && old > 0 {
			m.noteTop = m.noteTop * len(m.noteLines) / old // the window was resized
		}
		m.noteWidth = w
	}
	m.noteTop = max(min(m.noteTop, len(m.noteLines)-m.rows()), 0)
}

// moveCol moves the cursor one column. first is the leftmost column allowed.
func (m *model) moveCol(k string, first int) tea.Cmd {
	old, last := m.col, colPapers
	if _, ok := m.selectedPaper(); ok && m.width >= minWidth {
		last = colNotes
	}
	if k == "left" {
		m.col = max(m.col-1, first)
	} else {
		m.col = min(m.col+1, last)
	}
	if m.col == colNotes && old != colNotes {
		return m.loadNote() // it may have changed in the editor
	}
	return nil
}

func (m *model) selectPaper(genre, name string) {
	m.genreCur, m.paperCur = 0, 0
	for i, g := range m.visible() {
		if g.Name != genre {
			continue
		}
		m.genreCur = i
		for j, p := range g.Papers {
			if p.Name == name {
				m.paperCur = j
			}
		}
		return
	}
}

// Search

// startSearch reads every note once and keeps the text until the search ends.
func (m *model) startSearch() tea.Cmd {
	if p, ok := m.selectedPaper(); ok {
		m.oldGenre, m.oldPaper = p.Genre, p.Name
	} else {
		m.oldGenre, m.oldPaper = "", ""
	}
	m.oldCol = m.col
	var cmd tea.Cmd
	m.noteText = map[string]string{}
	for _, g := range m.genres {
		for _, p := range g.Papers {
			text, _, err := readNote(notePath(m.dir, p))
			if err != nil {
				cmd = m.setStatus(err.Error())
				continue
			}
			m.noteText[p.Name] = strings.ToLower(text)
		}
	}
	m.searching, m.typing, m.query = true, true, ""
	m.col = colGenre
	m.findResults()
	m.resultCur = 0
	return tea.Batch(cmd, m.loadNote())
}

// endSearch returns to the normal view. The cursor stays on the chosen result,
// or goes back to where it was if the user never moved to the results.
func (m *model) endSearch() tea.Cmd {
	genre, name, col := m.oldGenre, m.oldPaper, m.oldCol
	if p, ok := m.selectedPaper(); ok && !m.typing {
		genre, name, col = p.Genre, p.Name, colPapers
	}
	m.searching, m.typing, m.query = false, false, ""
	m.noteText, m.results, m.resultCur = nil, nil, 0
	m.col = col
	m.selectPaper(genre, name)
	return m.loadNote()
}

// findResults matches the query against every filename (fuzzy) and every note
// (substring, ignoring case).
func (m *model) findResults() {
	var all []Paper
	for _, g := range m.genres {
		all = append(all, g.Papers...)
	}
	names := make([]string, len(all))
	for i, p := range all {
		names[i] = p.Name
	}
	match := make([]bool, len(all))
	for _, f := range fuzzy.FindNoSort(m.query, names) {
		match[f.Index] = true
	}
	query := strings.ToLower(m.query)
	m.results = nil
	for i, p := range all {
		if match[i] || strings.Contains(m.noteText[p.Name], query) {
			m.results = append(m.results, p)
		}
	}
	slices.SortStableFunc(m.results, func(a, b Paper) int {
		return byRecent(a.LastOpened, b.LastOpened, a.Name, b.Name)
	})
}

func (m model) updateSearch(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	k := msg.String()
	if k == "esc" {
		return m, m.endSearch()
	}
	if m.typing {
		switch {
		case k == "enter":
			m.typing, m.col = false, colPapers
			return m, nil
		case k == "backspace":
			r := []rune(m.query)
			if len(r) == 0 {
				return m, nil
			}
			m.query = string(r[:len(r)-1])
		case msg.Text != "":
			m.query += cleanName(msg.Text)
		default:
			return m, nil
		}
		m.findResults()
		m.resultCur = 0
		return m, m.loadNote()
	}
	p, ok := m.selectedPaper()
	switch k = arrow(k); k {
	case "left", "right":
		return m, m.moveCol(k, colPapers)
	case "up", "down":
		if m.col == colNotes {
			m.noteTop += delta(k)
			return m, nil
		}
		m.resultCur = clampIdx(m.resultCur+delta(k), len(m.results))
		return m, m.loadNote()
	case "o":
		if ok {
			return m, m.askOpen(p)
		}
	case "d":
		if ok {
			m.mode, m.confirmSel, m.confirmGenre = modeConfirm, 0, ""
		}
	}
	return m, nil
}

// Opening files

// open opens path in its default app and sets the paper's last-opened time.
func (m *model) open(p Paper, path string) tea.Cmd {
	if err := openWithDefaultApp(path); err != nil {
		return m.setStatus("open: " + err.Error())
	}
	m.state.LastOpened[p.Name] = time.Now().UTC()
	var cmd tea.Cmd
	if err := saveState(m.dir, m.state); err != nil {
		cmd = m.setStatus("save state: " + err.Error())
	}
	return tea.Batch(cmd, m.refresh(p.Genre, p.Name))
}

// askOpen opens the open prompt. A note with no PDF opens at once.
func (m *model) askOpen(p Paper) tea.Cmd {
	if isNoteName(p.Name) {
		return m.openNote(p)
	}
	m.mode, m.openSel = modeOpen, 0
	return nil
}

func (m *model) openNote(p Paper) tea.Cmd {
	if err := createNote(m.dir, p); err != nil && !errors.Is(err, fs.ErrExist) {
		return m.setStatus("create note: " + err.Error())
	}
	return m.open(p, notePath(m.dir, p))
}

// Upload

func (m *model) startUpload() tea.Cmd {
	home, err := os.UserHomeDir()
	if err != nil {
		return m.setStatus(err.Error())
	}
	start := home
	if info, err := os.Stat(filepath.Join(home, "Downloads")); err == nil && info.IsDir() {
		start = filepath.Join(home, "Downloads")
	}
	fp := filepicker.New()
	fp.CurrentDirectory = start
	fp.AllowedTypes = pdfTypes()
	fp.ShowPermissions, fp.ShowSize, fp.ShowHidden = false, false, false
	fp.AutoHeight = false
	fp.SetHeight(m.pickerHeight())
	fp.KeyMap = filepicker.KeyMap{
		Up:     key.NewBinding(key.WithKeys("up", "k")),
		Down:   key.NewBinding(key.WithKeys("down", "j")),
		Back:   key.NewBinding(key.WithKeys("left", "h")),
		Open:   key.NewBinding(key.WithKeys("right", "l", "enter")),
		Select: key.NewBinding(key.WithKeys("enter")),
	}
	fp.Styles = filepicker.Styles{
		DisabledCursor:   dim,
		Cursor:           plain,
		Symlink:          plain,
		Directory:        bold,
		File:             plain,
		DisabledFile:     dim,
		Permission:       dim,
		Selected:         reverse,
		DisabledSelected: dim,
		FileSize:         dim,
		EmptyDirectory:   dim.SetString("empty folder"),
	}
	m.picker, m.mode = fp, modePicker
	return fp.Init()
}

// pdfTypes returns every upper and lower case form of ".pdf". The file picker
// compares extensions exactly.
func pdfTypes() []string {
	var out []string
	for i := range 8 {
		b := []byte(".pdf")
		for j := range 3 {
			if i>>j&1 == 1 {
				b[j+1] -= 'a' - 'A'
			}
		}
		out = append(out, string(b))
	}
	return out
}

func (m model) pickerHeight() int { return max(m.height-5, 1) }

// upload adds the chosen file, then opens its empty note.
func (m *model) upload(src string) tea.Cmd {
	name, err := uploadPDF(m.dir, src)
	if name == "" {
		return m.setStatus(err.Error())
	}
	m.mode, m.col = modeMain, colPapers
	if err != nil {
		return tea.Batch(m.refresh(unsorted, name), m.setStatus(err.Error()))
	}
	return m.openNew(Paper{Name: name, Genre: unsorted}, "file added")
}

// openNew opens the empty note of a paper that was just added.
func (m *model) openNew(p Paper, status string) tea.Cmd {
	m.state.LastOpened[p.Name] = time.Now().UTC()
	if err := saveState(m.dir, m.state); err != nil {
		return tea.Batch(m.refresh(p.Genre, p.Name), m.setStatus("save state: "+err.Error()))
	}
	// Show it even if the open fails.
	cmd := m.refresh(p.Genre, p.Name)
	id := m.statusID
	cmd = tea.Batch(cmd, m.openNote(p))
	if m.statusID != id {
		return cmd // the open failed; keep its message
	}
	return tea.Batch(cmd, m.setStatus(status))
}

// createEntry creates the note named in the prompt, in the current genre, and
// opens it.
func (m *model) createEntry() tea.Cmd {
	genre := unsorted
	if p, ok := m.selectedPaper(); ok {
		genre = p.Genre
	}
	p, err := newNote(m.dir, genre, m.nameInput)
	if err != nil {
		return m.setStatus(err.Error())
	}
	m.mode, m.col = modeMain, colPapers
	return m.openNew(p, "note created")
}

// picking reports whether the file picker is on the screen.
func (m model) picking() bool { return m.mode == modePicker || m.mode == modeName }

// Update

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.handle(msg)
	m = next.(model)
	m.syncNote()
	return m, tea.Batch(cmd, m.syncScroll())
}

func (m model) handle(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = max(msg.Width, 0), max(msg.Height, 0)
		if m.picking() {
			m.picker.SetHeight(m.pickerHeight())
			var cmd tea.Cmd
			m.picker, cmd = m.picker.Update(msg)
			return m, cmd
		}
		return m, nil
	case clearStatusMsg:
		if int(msg) == m.statusID {
			m.status = ""
		}
		return m, nil
	case scrollMsg:
		if int(msg) != m.scrollID {
			return m, nil
		}
		if !m.needsScroll() {
			m.scrolling = false
			return m, nil
		}
		m.scrollOff++
		return m, scrollTick(m.scrollID, scrollStep)
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			return m, tea.Quit
		}
		switch m.mode {
		case modeOpen:
			return m.updateOpen(msg)
		case modePicker:
			return m.updatePicker(msg)
		case modeName:
			return m.updateName(msg)
		case modeGenre:
			return m.updateGenre(msg)
		case modeConfirm:
			return m.updateConfirm(msg)
		}
		return m.updateMain(msg)
	}
	if m.picking() {
		var cmd tea.Cmd
		m.picker, cmd = m.picker.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m model) updatePicker(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeMain
		return m, nil
	case "c":
		m.mode, m.nameInput = modeName, ""
		return m, nil
	}
	var cmd tea.Cmd
	m.picker, cmd = m.picker.Update(msg)
	if ok, path := m.picker.DidSelectFile(msg); ok {
		return m, tea.Batch(cmd, m.upload(path))
	}
	if ok, _ := m.picker.DidSelectDisabledFile(msg); ok {
		return m, tea.Batch(cmd, m.setStatus("not a pdf file"))
	}
	return m, cmd
}

func (m model) updateName(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modePicker
	case "enter":
		return m, m.createEntry()
	case "backspace":
		if r := []rune(m.nameInput); len(r) > 0 {
			m.nameInput = string(r[:len(r)-1])
		}
	default:
		m.nameInput += cleanName(msg.Text)
	}
	return m, nil
}

func (m model) updateMain(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.searching {
		return m.updateSearch(msg)
	}
	gs := m.visible()
	p, ok := m.selectedPaper()
	switch k := arrow(msg.String()); k {
	case "esc":
		return m, tea.Quit
	case "left", "right":
		return m, m.moveCol(k, colGenre)
	case "up", "down":
		if m.col == colNotes {
			m.noteTop += delta(k)
			return m, nil
		}
		if m.col == colGenre {
			if i := clampIdx(m.genreCur+delta(k), len(gs)); i != m.genreCur {
				m.genreCur, m.paperCur = i, 0
				return m, m.loadNote()
			}
			return m, nil
		}
		if m.genreCur < len(gs) {
			m.paperCur = clampIdx(m.paperCur+delta(k), len(gs[m.genreCur].Papers))
			return m, m.loadNote()
		}
	case "o":
		if ok {
			return m, m.askOpen(p)
		}
	case "d":
		if !ok {
			return m, nil
		}
		if m.col == colGenre {
			return m, m.askRemoveGenre(p.Genre)
		}
		m.mode, m.confirmSel, m.confirmGenre = modeConfirm, 0, ""
	case "n":
		return m, m.startUpload()
	case "/":
		return m, m.startSearch()
	case "g":
		if ok {
			m.mode, m.genreInput = modeGenre, ""
			m.genreSel = max(slices.Index(m.genreChoices(), p.Genre), 0)
		}
	}
	return m, nil
}

// genreChoices lists every genre, with empty ones and unsorted.
func (m model) genreChoices() []string {
	var names []string
	for _, g := range m.genres {
		names = append(names, g.Name)
	}
	if !slices.Contains(names, unsorted) {
		names = append(names, unsorted)
	}
	return names
}

func (m model) updateGenre(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	choices := m.genreChoices()
	switch k := msg.String(); k {
	case "esc":
		m.mode = modeMain
	case "up", "down":
		m.genreSel = clampIdx(m.genreSel+delta(k), len(choices))
	case "backspace":
		if n := len(m.genreInput); n > 0 {
			m.genreInput = m.genreInput[:n-1]
		}
	case "enter":
		return m, m.applyGenre(choices)
	case "delete":
		return m, m.askRemoveGenre(choices[m.genreSel])
	default:
		if t := msg.Text; len(t) == 1 && (t[0] >= 'a' && t[0] <= 'z' || t[0] >= 'A' && t[0] <= 'Z') {
			m.genreInput += t
		}
	}
	return m, nil
}

// applyGenre applies the typed genre, or the one selected in the list if the
// text field is empty.
func (m *model) applyGenre(choices []string) tea.Cmd {
	genre := m.genreInput
	if genre == "" {
		genre = choices[m.genreSel]
	} else if !slices.Contains(choices, genre) {
		for _, c := range choices {
			if strings.EqualFold(c, genre) {
				return m.setStatus("genre " + cleanName(c) + " already exists")
			}
		}
		if !genreName.MatchString(genre) {
			return m.setStatus("genre name must be 1 to 32 letters")
		}
	}
	m.mode = modeMain
	p, ok := m.selectedPaper()
	if !ok || p.Genre == genre {
		return nil
	}
	if err := moveToGenre(m.dir, p, genre); err != nil {
		return m.setStatus(err.Error())
	}
	return tea.Batch(m.refresh(genre, p.Name), m.setStatus("genre set"))
}

func (m model) updateOpen(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch arrow(msg.String()) {
	case "esc":
		m.mode = modeMain
	case "up":
		m.openSel = 0
	case "down":
		m.openSel = 1
	case "enter":
		m.mode = modeMain
		p, ok := m.selectedPaper()
		if !ok {
			return m, nil
		}
		if m.openSel == 0 {
			return m, m.open(p, paperPath(m.dir, p))
		}
		return m, m.openNote(p)
	}
	return m, nil
}

// Delete

// askRemoveGenre opens the delete prompt for a genre.
func (m *model) askRemoveGenre(genre string) tea.Cmd {
	if genre == unsorted {
		return m.setStatus("unsorted cannot be removed")
	}
	m.mode, m.confirmSel, m.confirmGenre = modeConfirm, 0, genre
	return nil
}

func (m model) updateConfirm(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch arrow(msg.String()) {
	case "esc":
		m.mode = modeMain
	case "up":
		m.confirmSel = 0
	case "down":
		m.confirmSel = 1
	case "enter":
		m.mode = modeMain
		if m.confirmSel == 0 {
			return m, nil
		}
		if m.confirmGenre != "" {
			return m, m.removeGenre(m.confirmGenre)
		}
		return m, m.deletePaper()
	}
	return m, nil
}

// removeGenre removes a genre. The cursor follows its papers to unsorted.
func (m *model) removeGenre(genre string) tea.Cmd {
	p, _ := m.selectedPaper()
	err := removeGenre(m.dir, genre)
	if err == nil && p.Genre == genre {
		p.Genre = unsorted
	}
	cmd := m.refresh(p.Genre, p.Name)
	if err != nil {
		return tea.Batch(cmd, m.setStatus(err.Error()))
	}
	return tea.Batch(cmd, m.setStatus("genre removed"))
}

// deletePaper moves the selected paper and its note to the trash. The cursor
// goes to the next paper in the list.
func (m *model) deletePaper() tea.Cmd {
	p, ok := m.selectedPaper()
	if !ok {
		return nil
	}
	if err := deletePaper(m.dir, p); err != nil {
		return tea.Batch(m.refresh(p.Genre, p.Name), m.setStatus(err.Error()))
	}
	delete(m.state.LastOpened, p.Name)
	serr := saveState(m.dir, m.state)

	list, cur := m.results, m.resultCur
	if !m.searching {
		list, cur = m.visible()[m.genreCur].Papers, m.paperCur
	}
	m.col = colPapers
	var cmd tea.Cmd
	if len(list) > 1 {
		next := min(cur+1, len(list)-1)
		if next == cur {
			next--
		}
		cmd = m.refresh(list[next].Genre, list[next].Name)
	} else {
		// The genre is empty now and leaves the genre column.
		i := m.genreCur
		cmd = m.refresh("", "")
		if !m.searching {
			m.col, m.genreCur = colGenre, clampIdx(i, len(m.visible()))
			cmd = tea.Batch(cmd, m.loadNote())
		}
	}
	if serr != nil {
		return tea.Batch(cmd, m.setStatus("save state: "+serr.Error()))
	}
	return tea.Batch(cmd, m.setStatus("moved to trash"))
}

// Keys

// arrow maps the vim keys to the arrow keys. Use it where no text is typed.
func arrow(k string) string {
	switch k {
	case "h":
		return "left"
	case "j":
		return "down"
	case "k":
		return "up"
	case "l":
		return "right"
	}
	return k
}

func clampIdx(i, n int) int { return max(min(i, n-1), 0) }

func delta(key string) int {
	if key == "up" {
		return -1
	}
	return 1
}

// View

func (m model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	return v
}

func (m model) render() string {
	if m.width == 0 || m.height == 0 {
		return ""
	}
	var box string
	view := m.mainView
	switch m.mode {
	case modePicker:
		view = m.pickerView
	case modeName:
		view, box = m.pickerView, m.nameBox()
	case modeOpen:
		box = m.openBox()
	case modeGenre:
		box = m.genreBox()
	case modeConfirm:
		box = m.confirmBox()
	}
	screen := fit(view(), m.width, m.height)
	if box == "" {
		return screen
	}
	return fit(strings.Split(overlay(screen, box, m.width, m.height), "\n"), m.width, m.height)
}

func (m model) mainView() []string {
	wide := m.width >= minWidth
	gw, pw := m.columnWidths()
	rows := m.rows()

	head := pad(2) + bold.Render("bradley")
	if m.searching {
		head += "  /" + cleanName(m.query)
		if m.typing {
			head += reverse.Render(" ")
		}
	}
	if !wide {
		const msg = "increase terminal width"
		gap := m.width - lipgloss.Width(head) - lipgloss.Width(msg) - 2
		head += pad(max(gap, 1)) + msg
	}
	labels := pad(2) + cell("genre", gw, dim) + pad(2) + cell("files", pw, dim)
	if wide {
		style := dim
		if m.col == colNotes {
			style = reverse
		}
		labels += pad(4) + style.Render("notes")
	}
	lines := []string{head, "", labels}

	var genres []string
	var papers []Paper
	gs := m.visible()
	for _, g := range gs {
		genres = append(genres, g.Name)
	}
	gcur, pcur := m.genreCur, m.paperCur
	if gcur < len(gs) {
		papers = gs[gcur].Papers
	}
	genreStyle := m.rowStyle(colGenre)
	if m.searching {
		genres, gcur = []string{"search"}, 0
		papers, pcur = m.results, m.resultCur
		genreStyle = dim.Inherit(genreStyle)
	}
	var notes []string
	if wide {
		notes = noteWindow(m.noteLines, m.noteTop, rows)
	}

	gtop, ptop := windowTop(gcur, rows), windowTop(pcur, rows)
	for i := range rows {
		line := pad(2)
		name, style := "", plain
		if j := gtop + i; j < len(genres) {
			name = cleanName(genres[j])
			if j == gcur {
				name, style = marquee(name, gw, m.scrollOff), genreStyle
			}
		}
		line += cell(name, gw, style) + pad(2)
		name, style = "", plain
		if j := ptop + i; j < len(papers) {
			name = shownName(papers[j])
			if j == pcur {
				name, style = marquee(name, pw, m.scrollOff), m.rowStyle(colPapers)
			}
		}
		line += cell(name, pw, style)
		if i < len(notes) {
			line += pad(4) + notes[i]
		}
		lines = append(lines, line)
	}
	return append(lines, "", pad(2)+cleanName(m.status))
}

func (m model) pickerView() []string {
	lines := []string{
		pad(2) + bold.Render("bradley") + pad(2) + dim.Render("c  new note"),
		"",
		pad(2) + dim.Render(cleanName(m.picker.CurrentDirectory)),
	}
	files := strings.Split(m.picker.View(), "\n")
	for i := range m.pickerHeight() {
		if i < len(files) {
			lines = append(lines, pad(2)+files[i])
		} else {
			lines = append(lines, "")
		}
	}
	return append(lines, "", pad(2)+cleanName(m.status))
}

// rows is the number of list rows in the main view.
func (m model) rows() int { return max(m.height-5, 0) }

func (m model) openBox() string {
	lines := []string{cell("open", 10, dim)}
	for i, s := range []string{"pdf", "notes"} {
		style := plain
		if i == m.openSel {
			style = reverse
		}
		lines = append(lines, cell(s, 10, style))
	}
	return boxStyle.Render(strings.Join(lines, "\n"))
}

const inputWidth = 33 // 32 letters and the cursor

// inputLine draws a text field. The end of a long text shows.
func inputLine(s string) string {
	if n := lipgloss.Width(s); n > inputWidth-1 {
		s = ansi.Cut(s, n-(inputWidth-1), n)
	}
	return s + reverse.Render(" ") + pad(inputWidth-1-lipgloss.Width(s))
}

func (m model) nameBox() string {
	return boxStyle.Render(cell("new note", inputWidth, dim) + "\n" + inputLine(m.nameInput))
}

func (m model) genreBox() string {
	const w = inputWidth
	lines := []string{cell("genre", w, dim), inputLine(m.genreInput), ""}
	selected := reverse
	if m.genreInput != "" {
		selected = bold // enter uses the text, not the list
	}
	choices := m.genreChoices()
	n := max(min(len(choices), 10, m.height-7), 1)
	top := windowTop(m.genreSel, n)
	for i := top; i < min(top+n, len(choices)); i++ {
		style := plain
		if i == m.genreSel {
			style = selected
		}
		lines = append(lines, cell(cleanName(choices[i]), w, style))
	}
	return boxStyle.Render(strings.Join(lines, "\n"))
}

func (m model) confirmBox() string {
	title, yes := "remove genre "+m.confirmGenre, "remove"
	if m.confirmGenre == "" {
		p, _ := m.selectedPaper()
		title, yes = "delete paper "+shownName(p), "delete"
		if isNoteName(p.Name) {
			title = "delete note " + shownName(p)
		}
	}
	title = cleanName(title)
	// A long name stays on one row if the terminal is wide enough.
	w := max(min(lipgloss.Width(title), m.width-4), 1)
	var lines []string
	for _, l := range strings.Split(ansi.Hardwrap(title, w, true), "\n") {
		lines = append(lines, cell(l, w, dim))
	}
	for i, s := range []string{"cancel", yes} {
		style := plain
		if i == m.confirmSel {
			style = reverse
		}
		lines = append(lines, cell(s, w, style))
	}
	return boxStyle.Render(strings.Join(lines, "\n"))
}

// overlay draws box in the middle of screen.
func overlay(screen, box string, w, h int) string {
	bw, bh := lipgloss.Size(box)
	x, y := max((w-bw)/2, 0), max((h-bh)/2, 0)
	return lipgloss.NewCompositor(
		lipgloss.NewLayer(screen),
		lipgloss.NewLayer(box).X(x).Y(y).Z(1),
	).Render()
}

// fit cuts lines to the terminal size.
func fit(lines []string, w, h int) string {
	lines = lines[:min(len(lines), h)]
	for i, l := range lines {
		lines[i] = ansi.Truncate(l, w, "")
	}
	return strings.Join(lines, "\n")
}

func (m model) columnWidths() (genre, papers int) {
	genre = max(min(genreWidth, m.width-2), 0)
	papers = max(min(papersWidth, m.width-4-genre), 0)
	return genre, papers
}

// Scrolling of long names

// scrollKey identifies the selected rows and their widths.
func (m model) scrollKey() string {
	genre := "search"
	if gs := m.visible(); !m.searching {
		genre = ""
		if m.genreCur < len(gs) {
			genre = gs[m.genreCur].Name
		}
	}
	p, _ := m.selectedPaper()
	gw, pw := m.columnWidths()
	return strings.Join([]string{genre, p.Genre, p.Name, fmt.Sprint(gw, pw)}, "\x00")
}

func (m model) needsScroll() bool {
	if m.width <= 0 || m.picking() {
		return false
	}
	gw, pw := m.columnWidths()
	if m.searching {
		if lipgloss.Width("search") > gw {
			return true
		}
	} else if gs := m.visible(); m.genreCur < len(gs) && lipgloss.Width(cleanName(gs[m.genreCur].Name)) > gw {
		return true
	}
	p, ok := m.selectedPaper()
	return ok && lipgloss.Width(shownName(p)) > pw
}

// syncScroll restarts the scrolling when the selection changes. The timer runs
// only while a selected name is too long.
func (m *model) syncScroll() tea.Cmd {
	if k := m.scrollKey(); k != m.scrollFor {
		m.scrollFor = k
		m.scrollID++
		m.scrollOff, m.scrolling = 0, false
	}
	if m.scrolling || !m.needsScroll() {
		return nil
	}
	m.scrolling = true
	return scrollTick(m.scrollID, scrollPause)
}

func scrollTick(id int, d time.Duration) tea.Cmd {
	return tea.Tick(d, func(time.Time) tea.Msg { return scrollMsg(id) })
}

// marquee returns the part of s that shows after off steps, looping with three
// spaces between the end and the start. Names that fit do not move.
func marquee(s string, w, off int) string {
	n := lipgloss.Width(s)
	if n <= w {
		return s
	}
	loop := s + "   "
	off %= n + 3
	return ansi.Cut(loop+loop, off, off+w)
}

// Text helpers

// rowStyle is the style of the selected row in a column.
func (m model) rowStyle(col int) lipgloss.Style {
	if m.col == col {
		return reverse
	}
	return bold
}

// windowTop returns the first row to show so that cur is inside h rows.
func windowTop(cur, h int) int {
	if h <= 0 || cur < h {
		return 0
	}
	return cur - h + 1
}

// cell cuts or pads s to exactly w cells.
func cell(s string, w int, style lipgloss.Style) string {
	s = ansi.Truncate(s, w, "")
	return style.Render(s + pad(w-lipgloss.Width(s)))
}

func pad(n int) string { return strings.Repeat(" ", max(n, 0)) }

// wrapNote wraps note text to w cells. The last line is "..." if the file is
// longer than the text.
func wrapNote(text string, more bool, w int) []string {
	text = strings.TrimRight(text, "\n")
	var lines []string
	if text != "" {
		lines = strings.Split(lipgloss.Wrap(text, w, ""), "\n")
	}
	for i, l := range lines {
		lines[i] = ansi.Truncate(l, w, "")
	}
	if more {
		lines = append(lines, "...")
	}
	return lines
}

// noteWindow returns the h lines of a note that show from line top. The last
// one is "..." if there is more below.
func noteWindow(lines []string, top, h int) []string {
	if h <= 0 || top >= len(lines) {
		return nil
	}
	lines = lines[top:]
	if len(lines) <= h {
		return lines
	}
	return append(slices.Clone(lines[:h-1]), "...")
}

// clean makes note text safe to draw: valid UTF-8, no escape or control codes,
// and tabs as spaces.
func clean(s string) string {
	s = ansi.Strip(strings.ToValidUTF8(s, "�"))
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteRune(r)
		case r == '\t':
			b.WriteString("    ")
		case r < 0x20 || r >= 0x7f && r < 0xa0:
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// cleanName is clean for one-line text.
func cleanName(s string) string {
	return strings.ReplaceAll(clean(s), "\n", " ")
}

// shownName is the name of a paper on the screen, without its extension.
func shownName(p Paper) string {
	return cleanName(strings.TrimSuffix(p.Name, filepath.Ext(p.Name)))
}
