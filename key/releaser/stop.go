package releaser

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
)

// A released PIN that the card refused stops the PIN release on this board until a person unlocks it. The stop is the driver's, in
// its state directory, so that a restart of the host or of the driver does not try another released PIN: each try counts against the
// card's retry limit. While the mark is there, Finish of the PIN release sends the card no PIN; a person's unlock removes it.

const stopFile = "pin-release.refused"

// probeFile is written and removed at start, to show that the state directory takes the stop.
const probeFile = "write.probe"

// stop is the mark. The card is locked when it is read or written.
type stop struct {
	dir string // empty: in memory only
	set bool
}

// restore reads the mark at start. Any file under the name is a stop: the mark fails closed, and a person who knows why removes it by
// unlocking the board. A state directory that cannot be written stops the start: a stop that could not be saved would be forgotten
// by the next restart.
func (m *stop) restore(log *slog.Logger) error {
	if m.dir == "" {
		return nil
	}
	_, err := os.Lstat(filepath.Join(m.dir, stopFile))
	switch {
	case err == nil:
		m.set = true
		log.Warn("a released PIN was refused by the card before: no PIN release until a person unlocks the board")
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("the PIN release stop cannot be read: %w", err)
	}
	if err := writeSynced(m.dir, probeFile, "probe\n"); err != nil {
		return fmt.Errorf("the state directory %s cannot be written: %w", m.dir, err)
	}
	if err := os.Remove(filepath.Join(m.dir, probeFile)); err != nil {
		return fmt.Errorf("the state directory %s cannot be written: %w", m.dir, err)
	}
	return nil
}

// mark sets the stop, durably when the driver has a state directory. A stop that cannot be saved still holds in this process, and
// the error says so: the caller ends the driver, which a restart cannot start on a state directory it cannot write (restore).
func (m *stop) mark() error {
	m.set = true
	if m.dir == "" {
		return nil
	}
	if err := writeSynced(m.dir, stopFile, "a released PIN was refused by the card; unlock the board to clear\n"); err != nil {
		return fmt.Errorf("the PIN release stop cannot be saved: %w", err)
	}
	return nil
}

// clear removes the stop after a person unlocked the board.
func (m *stop) clear(log *slog.Logger) {
	if !m.set {
		return
	}
	m.set = false
	if m.dir == "" {
		return
	}
	if err := os.Remove(filepath.Join(m.dir, stopFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Error("the PIN release stop cannot be removed: it holds again after a restart", "error", err.Error())
		return
	}
	if d, err := os.Open(m.dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// writeSynced writes a file durably: a temporary file, synced, renamed, and the directory synced.
func writeSynced(dir, name, text string) error {
	f, err := os.CreateTemp(dir, name+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.WriteString(text); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return err
	}
	d, err := os.Open(dir) //nolint:gosec // the driver's own state directory
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
