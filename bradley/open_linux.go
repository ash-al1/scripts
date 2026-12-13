package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// openWithDefaultApp opens path in the system default app. The app runs in its
// own session, with no terminal attached, so it outlives Bradley and cannot
// write over the TUI.
func openWithDefaultApp(path string) error {
	cmd := exec.Command("xdg-open", path)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait() // reap the child
	return nil
}

// trash moves the file at path to the desktop trash, where the user can restore
// it. undo puts it back. The layout is the freedesktop.org trash: files/<name>
// and info/<name>.trashinfo.
func trash(path string) (undo func() error, err error) {
	if _, err := os.Lstat(path); err != nil {
		return nil, err
	}
	data := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(data) {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		data = filepath.Join(home, ".local", "share")
	}
	files, infos := filepath.Join(data, "Trash", "files"), filepath.Join(data, "Trash", "info")
	for _, dir := range []string{files, infos} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}

	// The exclusive create of the info file claims the name in the trash.
	ext := filepath.Ext(path)
	stem := filepath.Base(path)
	stem = stem[:len(stem)-len(ext)]
	for i := 1; i <= 10000; i++ {
		name := stem + ext
		if i > 1 {
			name = fmt.Sprintf("%s.%d%s", stem, i, ext)
		}
		dst, info := filepath.Join(files, name), filepath.Join(infos, name+".trashinfo")
		f, err := os.OpenFile(info, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		_, err = fmt.Fprintf(f, "[Trash Info]\nPath=%s\nDeletionDate=%s\n",
			(&url.URL{Path: path}).EscapedPath(), time.Now().Format("2006-01-02T15:04:05"))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = moveFile(path, dst)
		}
		if err != nil {
			os.Remove(info) // our own file; path is untouched
			if err == errExists {
				continue
			}
			return nil, err
		}
		return func() error {
			if err := moveFile(dst, path); err != nil {
				return err
			}
			return os.Remove(info)
		}, nil
	}
	return nil, errors.New("no free name in the trash")
}
