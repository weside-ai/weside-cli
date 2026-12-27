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

// EnsureID returns the machine's id for a move to it. A missing one is made so
// that of two makers one wins and both use its id; an unreadable one is
// replaced.
func EnsureID(path string) (string, error) {
	id, err := readID(path)
	if err == nil {
		return id, nil
	}
	raw := make([]byte, 16)
	_, _ = rand.Read(raw) // never fails
	id = hex.EncodeToString(raw)
	if !errors.Is(err, fs.ErrNotExist) {
		return id, WriteID(path, id)
	}
	own := path + "." + id
	if err := WriteID(own, id); err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(own) }()
	if err := os.Link(own, path); err != nil && !errors.Is(err, fs.ErrExist) {
		return id, WriteID(path, id) // a file system without links
	}
	return readID(path)
}

// WriteID writes the id's file anew, also with the id it already holds: that is
// the signal the carrier waits for after a move.
func WriteID(path, id string) error {
	if err := replaceFile(path, []byte(id+"\n"), true); err != nil {
		return fmt.Errorf("writing the machine's id: %w", err)
	}
	return nil
}
