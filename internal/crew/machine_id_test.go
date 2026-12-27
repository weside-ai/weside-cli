package crew

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestEnsureID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crew", "document_id")
	if _, err := readID(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("readID() = %v; a missing file is no unreadable one", err)
	}

	// Two makers at once end with one id.
	var wg sync.WaitGroup
	ids := make([]string, 8)
	for i := range ids {
		wg.Go(func() { ids[i], _ = EnsureID(path) })
	}
	wg.Wait()
	for _, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatalf("ids = %v", ids)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", info.Mode(), err)
	}
	if left, _ := os.ReadDir(filepath.Dir(path)); len(left) != 1 {
		t.Errorf("%d files left behind", len(left)-1)
	}

	if err := os.WriteFile(path, []byte("no id!\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readID(path); !errors.Is(err, ErrNoID) {
		t.Fatalf("readID() = %v, want ErrNoID", err)
	}
	id, err := EnsureID(path)
	if err != nil || id == ids[0] || !idForm.MatchString(id) {
		t.Fatalf("EnsureID() = %q, %v", id, err)
	}
	if again, err := readID(path); err != nil || again != id {
		t.Errorf("the file holds %q, %v", again, err)
	}
}
