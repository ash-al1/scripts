// Bradley is a TUI that manages research PDFs and their markdown notes.
//
// Build (Go 1.25 or newer):
//
//	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bradley .
package main

import (
	"fmt"
	"os"

	tea "charm.land/bubbletea/v2"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "bradley:", err)
		os.Exit(1)
	}
}

func run() error {
	dir, err := dataDir()
	if err != nil {
		return err
	}
	st, warn, err := loadState(dir)
	if err != nil {
		return err
	}
	genres, err := scan(dir, st)
	if err != nil {
		return err
	}
	_, err = tea.NewProgram(newModel(dir, st, genres, warn)).Run()
	return err
}
