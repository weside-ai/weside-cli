package crew

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestPrepareID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crew", "document_id")
	if _, err := readID(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("readID() = %v; a missing file is no unreadable one", err)
	}

	// Two makers at once end with one id.
	var wg sync.WaitGroup
	ids := make([]string, 8)
	for i := range ids {
		wg.Go(func() { ids[i], _ = PrepareID(path) })
	}
	wg.Wait()
	for _, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatalf("ids = %v", ids)
		}
	}
	if _, err := readID(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the id is in place before the move: %v", err)
	}
	if again, err := PrepareID(path); err != nil || again != ids[0] {
		t.Errorf("a repeat takes %q, %v", again, err)
	}
	if err := WriteID(path, ids[0]); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", info.Mode(), err)
	}
	if left, _ := os.ReadDir(filepath.Dir(path)); len(left) != 1 {
		t.Errorf("%d files left behind", len(left)-1)
	}

	// One that cannot be read may hold a good id: nothing is made in its place.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if id, err := PrepareID(path); err == nil {
		t.Errorf("PrepareID() = %q for an unreadable file", id)
	}
}
