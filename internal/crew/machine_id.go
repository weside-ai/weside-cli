package crew

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The machine's id: one random line in ~/.weside/crew/document_id, never made
// from a host name, which a restart may change. weside takes a board's data from
// one id only. The collector and `weside crew move` make it, the carrier only
// reads it; its file being written anew is how the carrier learns of a move.

var idForm = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// ErrNoID means: the file is there and holds no id. Only the person's own `crew move`
// replaces it; a new id made silently would lock this machine out of its board.
var ErrNoID = errors.New("holds no machine id")

// IDPath returns the file of this machine's id.
func IDPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("finding home dir: %w", err)
	}
	return filepath.Join(home, ".weside", "crew", "document_id"), nil
}

func readID(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if !idForm.MatchString(id) {
		return "", fmt.Errorf("%s %w", path, ErrNoID)
	}
	return id, nil
}

// PrepareID returns the id for a move to this machine: its own, or a new one
// where the file is missing or holds none. The file stays as it is until
// WriteID, after weside's yes: the carrier takes a new id up at once and would be
// refused with it. A new id waits in a file beside it, so that a repeat after a
// lost answer, or a second move at the same time, takes the same one.
func PrepareID(path string) (string, error) {
	id, err := readID(path)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, ErrNoID) {
		return "", fmt.Errorf("reading the machine's id: %w", err)
	}
	next := nextID(path)
	if id, err := readID(next); err == nil {
		return id, nil
	}
	raw := make([]byte, 16)
	_, _ = rand.Read(raw) // never fails
	id = hex.EncodeToString(raw)
	own := next + "." + id
	if err := writeIDFile(own, id); err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(own) }()
	if err := os.Link(own, next); err == nil {
		return id, nil
	}
	if id, err := readID(next); err == nil {
		return id, nil // another one was first
	}
	return id, writeIDFile(next, id) // no id in it, or a file system without links
}

func nextID(path string) string { return path + ".next" }

// WriteID writes the id's file anew, also with the id it already holds: that is
// the signal the carrier waits for after a move.
func WriteID(path, id string) error {
	if err := writeIDFile(path, id); err != nil {
		return err
	}
	_ = os.Remove(nextID(path))
	return nil
}

func writeIDFile(path, id string) error {
	if err := replaceFile(path, []byte(id+"\n"), true); err != nil {
		return fmt.Errorf("writing the machine's id: %w", err)
	}
	return nil
}
