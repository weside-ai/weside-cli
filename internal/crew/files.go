package crew

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/weside-ai/weside-cli/internal/filelock"
)

// SchemaVersion is the version of the document this carrier reads and of the
// board file it writes.
const SchemaVersion = 1

// StateDir is where the crew's collector and this carrier meet: WE_STATE_DIR,
// else the default of the `we` plugin.
func StateDir() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("WE_STATE_DIR")); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("finding home dir: %w", err)
	}
	return filepath.Join(home, ".claude", "we-state"), nil
}

// files are one circle's files in <state dir>/crew, mode 600 each. They are the
// whole seam to the `we` plugin, whose docs/board.md describes them.
type files struct {
	dir    string
	circle int
}

func newFiles(stateDir string, circle int) files {
	return files{filepath.Join(stateDir, "crew"), circle}
}

func (f files) name(suffix string) string {
	return filepath.Join(f.dir, strconv.Itoa(f.circle)+suffix)
}

func (f files) document() string { return f.name(".json") }
func (f files) board() string    { return f.name(".weside.json") }
func (f files) entries() string  { return f.name(".entries") }
func (f files) stopped() string  { return filepath.Join(f.entries(), "stopped") }

func (f files) stoppedEntry(id string) string { return filepath.Join(f.stopped(), id+".json") }

func (f files) entry(id string) string  { return filepath.Join(f.entries(), id+".json") }
func (f files) result(id string) string { return filepath.Join(f.entries(), id+".result.json") }

// The answers given at the terminal to companions' questions, one file each, and
// beside one what became of it when it does not count.
func (f files) terminalAnswers() string { return f.name(".answers") }

func (f files) terminalAnswer(id string) string {
	return filepath.Join(f.terminalAnswers(), id+".json")
}

func (f files) outcome(id string) string {
	return filepath.Join(f.terminalAnswers(), id+".outcome.json")
}

// lock holds the circle's one carrier on this machine; the OS drops it with the
// process.
func (f files) lock() (release func(), err error) {
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(f.name(".carrier.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := filelock.TryLock(file); err != nil {
		_ = file.Close()
		if errors.Is(err, filelock.ErrHeld) {
			return nil, fmt.Errorf("a carrier for circle %d already runs on this machine", f.circle)
		}
		return nil, err
	}
	return func() {
		_ = filelock.Unlock(file)
		_ = file.Close()
	}, nil
}

// ReplaceFile writes a file whole, mode 600 from its first byte. A durable one
// is on disk, name and content, when it returns.
func ReplaceFile(path string, data []byte, durable bool) error {
	dir := filepath.Dir(path)
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := syncDir(filepath.Dir(dir)); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp") // mode 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op after the rename
	_, err = tmp.Write(data)
	if err == nil && durable {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if durable {
		return moveDurably(tmp.Name(), path)
	}
	return os.Rename(tmp.Name(), path)
}

// mark is what a file looked like when it was last read. A writer that replaces
// the file makes a new one even within the clock's grain: the old file still
// holds its place on disk while the new one is written.
type mark struct{ info os.FileInfo }

func markOf(path string) mark {
	info, err := os.Stat(path)
	if err != nil {
		return mark{}
	}
	return mark{info}
}

func (m mark) same(other mark) bool {
	if m.info == nil || other.info == nil {
		return m.info == nil && other.info == nil
	}
	return os.SameFile(m.info, other.info) && m.info.Size() == other.info.Size() &&
		m.info.ModTime().Equal(other.info.ModTime())
}

// Watched is a file someone else replaces.
type Watched struct {
	path     string
	is, seen mark
}

// Watch starts from the file as it is now.
func Watch(path string) *Watched { return &Watched{path, markOf(path), markOf(path)} }

// Changed waits for two equal looks, and for a file that is there: an update
// may copy slowly or remove the old one first.
func (w *Watched) Changed() bool {
	now := markOf(w.path)
	settled := now.info != nil && now.same(w.seen)
	w.seen = now
	if !settled || now.same(w.is) {
		return false
	}
	w.is = now
	return true
}

// document is what the collector wrote: always the machine's whole state.
type document struct {
	DocumentID string                    `json:"document_id"`
	Sources    map[string]map[string]any `json:"sources"`
	Items      []item                    `json:"items"`
	Members    []map[string]any          `json:"members"` // nil: not read, not the same as none
	Settings   map[string]any            `json:"settings"`
	Load       json.RawMessage           `json:"load"` // nil: not there; null: the crew measures none
	// Commands is what the machine offers now, CommandReach how far each run of
	// one has come. nil: not there, which an empty one is not.
	Commands     json.RawMessage `json:"commands"`
	CommandReach json.RawMessage `json:"command_reach"`
	// MessageTo is who gets the owner's messages. nil: not there, so the machine
	// takes none; null: the crew has no coordinator.
	MessageTo json.RawMessage `json:"message_to"`
}

type item struct {
	Kind      string         `json:"kind"`
	Key       string         `json:"key"`
	Source    string         `json:"source"`
	WrittenAt string         `json:"written_at"`
	Facts     map[string]any `json:"facts"`
	Text      map[string]any `json:"text"`
}

// versionError is a document of a version this carrier does not know. Nothing
// of it is read.
type versionError struct{ found int }

func (e *versionError) Error() string {
	update := "update the weside CLI"
	if e.found < SchemaVersion {
		update = "update the we plugin"
	}
	return fmt.Sprintf("the crew's document has version %d, this CLI knows %d; %s", e.found, SchemaVersion, update)
}

func readDocument(path string) (*document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var head struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, fmt.Errorf("reading the document: %w", err)
	}
	if head.SchemaVersion != SchemaVersion {
		return nil, &versionError{head.SchemaVersion}
	}
	doc := &document{}
	if err := json.Unmarshal(data, doc); err != nil {
		return nil, fmt.Errorf("reading the document: %w", err)
	}
	return doc, nil
}

// entryID is the only form of an id that may become a file name.
var entryID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// heldEntry is an entry file with what the carrier knew when it wrote it.
type heldEntry struct {
	id         string
	DocumentID string  `json:"document_id"`
	MovedAt    *string `json:"moved_at"`
	hasResult  bool
	unread     bool // the file could not be read: whose entry it is, is not known
}

// heldEntries reads the entry files that are not stopped.
func (f files) heldEntries() ([]heldEntry, error) {
	listed, err := os.ReadDir(f.entries())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	names := map[string]bool{}
	for _, e := range listed {
		names[e.Name()] = true
	}
	var held []heldEntry
	for name := range names {
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || !entryID.MatchString(id) {
			continue
		}
		e := heldEntry{id: id, hasResult: names[id+".result.json"]}
		data, err := os.ReadFile(f.entry(id))
		if errors.Is(err, fs.ErrNotExist) {
			continue // finished since the folder was listed
		}
		e.unread = err != nil || json.Unmarshal(data, &e) != nil || e.DocumentID == ""
		held = append(held, e)
	}
	return held, nil
}

// answered lists the entries with a result, and which of them were received
// under another id than ours.
func (f files) answered(ours string) (ids []string, foreign map[string]bool, err error) {
	listed, err := os.ReadDir(f.entries())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	foreign = map[string]bool{}
	for _, e := range listed {
		id, ok := strings.CutSuffix(e.Name(), ".result.json")
		if !ok || !entryID.MatchString(id) {
			continue
		}
		ids = append(ids, id)
		var held heldEntry
		if data, err := os.ReadFile(f.entry(id)); err == nil && json.Unmarshal(data, &held) == nil {
			foreign[id] = held.DocumentID != ours
		}
	}
	return ids, foreign, nil
}

func (f files) readAnswer(id string) (answer, error) {
	var a answer
	data, err := os.ReadFile(f.result(id))
	if err != nil {
		return a, err
	}
	if err := json.Unmarshal(data, &a); err != nil {
		return a, err
	}
	if a.Result == "" || a.At == "" {
		return a, errors.New("no result or no time")
	}
	return a, nil
}

var errUnread = errors.New("the entry cannot be read")

// stop takes an entry out of the applier's reach for good. Its file stays in
// stopped/, so it is known when it comes again; of a message only the id stays,
// and of one whose kind cannot be told. One that cannot be read is left where it
// is, with errUnread.
func (f files) stop(id string) error {
	if err := os.MkdirAll(f.stopped(), 0o700); err != nil {
		return err
	}
	var held struct {
		Kind string `json:"kind"`
	}
	data, readErr := os.ReadFile(f.entry(id))
	if errors.Is(readErr, fs.ErrNotExist) {
		return nil
	}
	if readErr != nil {
		return fmt.Errorf("%w: %w", errUnread, readErr)
	}
	if json.Unmarshal(data, &held) != nil || held.Kind == "" || held.Kind == "message" {
		// The id first: cut off in between, the next look at the entries stops it again.
		if err := ReplaceFile(f.stoppedEntry(id), []byte(mustJSON(map[string]string{"entry_id": id})), true); err != nil {
			return err
		}
		if err := os.Remove(f.entry(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return syncDir(f.entries())
	}
	err := moveDurably(f.entry(id), f.stoppedEntry(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// drop deletes an entry and its result. The entry goes first: one left without
// its result would be applied again.
func (f files) drop(id string) error {
	for _, path := range []string{f.entry(id), f.result(id)} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// readTerminalAnswers reads the answers given at the terminal and the outcomes
// beside them, both by the answer's id; an outcome that cannot be read is nil.
// unusable are the answers that are not whole or do not say what they answer.
func (f files) readTerminalAnswers() (lying map[string]*given, outcomes map[string]*outcome, unusable []string, err error) {
	listed, err := os.ReadDir(f.terminalAnswers())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil, err
	}
	lying, outcomes = map[string]*given{}, map[string]*outcome{}
	for _, e := range listed {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		id, isOutcome := strings.CutSuffix(name, ".outcome")
		if !ok || !entryID.MatchString(id) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(f.terminalAnswers(), e.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			continue // taken back since the folder was listed
		}
		if isOutcome {
			o := &outcome{}
			if err != nil || json.Unmarshal(data, o) != nil || o.Outcome == "" {
				o = nil
			}
			outcomes[id] = o
			continue
		}
		g := &given{id: id}
		if err != nil || json.Unmarshal(data, g) != nil || g.ClientAnswerID != id || !g.namesQuestion() || g.Kind == "" || g.answeredAt().IsZero() {
			unusable = append(unusable, id)
			continue
		}
		lying[id] = g
	}
	return lying, outcomes, unusable, nil
}

func (f files) dropTerminalAnswer(id string) error {
	if err := os.Remove(f.terminalAnswer(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return syncDir(f.terminalAnswers())
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Document is one circle's document as a file: how old it is, not what it says.
type Document struct {
	Circle    int
	WrittenAt time.Time
}

// Documents lists the documents in a state directory. The collector replaces each
// one whenever it runs, so the file's own time is its age: the numbers and times
// inside stand still while nothing changes.
func Documents(stateDir string) ([]Document, error) {
	listed, err := os.ReadDir(filepath.Join(stateDir, "crew"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var found []Document
	for _, e := range listed {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		circle, err := strconv.Atoi(name)
		if !ok || err != nil || circle <= 0 || strconv.Itoa(circle) != name {
			continue
		}
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			found = append(found, Document{circle, info.ModTime()})
		}
	}
	return found, nil
}

// There reports whether the file was there at the last look.
func (w *Watched) There() bool { return w.seen.info != nil }
