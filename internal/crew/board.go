package crew

import (
	"encoding/json"
	"os"
	"time"
)

// Reason codes of the board file, a closed list both sides know.
const (
	ReasonNetwork      = "network"
	ReasonNoAnswer     = "no_answer"
	ReasonServer       = "server"
	ReasonLogin        = "login"
	ReasonSecondFactor = "second_factor"
	ReasonNoCircle     = "no_circle"
	ReasonOtherMachine = "other_machine"
	ReasonRefused      = "refused"
	ReasonVersion      = "version"
	ReasonNoDocument   = "no_document"
	ReasonOtherAccount = "other_account"
)

// Reason says why the board file is not weside's newest word. Its text is ours
// alone: no answer's body, no path, no token.
type Reason struct {
	Code    string  `json:"code"`
	Text    string  `json:"text"`
	MovedAt *string `json:"moved_at"`
	Found   *int    `json:"found"`
	Known   *int    `json:"known"`
}

// boardFile is <circle id>.weside.json, what the terminal shows.
type boardFile struct {
	SchemaVersion int              `json:"schema_version"`
	ReadAt        *string          `json:"read_at"`
	SentAt        *string          `json:"sent_at"` // of the last batch weside confirmed, one without content too
	Reachable     bool             `json:"reachable"`
	Reason        *Reason          `json:"reason"`
	State         map[string]any   `json:"state"`
	Changes       []map[string]any `json:"changes"`
}

// loadBoardFile goes on with what the last run knew, so a start without a
// network does not blank the terminal.
func loadBoardFile(path string) boardFile {
	var b boardFile
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &b)
	}
	if b.SchemaVersion != SchemaVersion {
		b = boardFile{}
	}
	b.SchemaVersion = SchemaVersion
	if b.Changes == nil {
		b.Changes = []map[string]any{}
	}
	return b
}

func (b *boardFile) cursor() string { return str(b.State["cursor"]) }

// apply brings the state up to date with rows of the log. It reports false when
// a row cannot say the new value, so the state has to be read anew: a member's
// text is logged without its words.
func (b *boardFile) apply(rows []map[string]any) bool {
	items := objects(b.State["items"])
	at := make(map[itemKey]int, len(items))
	for i, it := range items {
		at[itemKey{str(it["kind"]), str(it["key"])}] = i
	}
	complete := true
	for _, row := range rows {
		key := itemKey{str(row["kind"]), str(row["key"])}
		switch key.kind {
		case "entry": // an entry reaches the machine by the stream alone
			continue
		case "carrier", "source": // say when something was silent; no items of the board
			b.Changes = append(b.Changes, row)
			continue
		case "session":
			b.Changes = append(b.Changes, row)
		case kindMember:
			complete = false
			continue
		}
		i, known := at[key]
		if row["op"] == "removed" {
			if known {
				items[i] = nil
				delete(at, key)
			}
			continue
		}
		if !known {
			i = len(items)
			items = append(items, map[string]any{"kind": key.kind, "key": key.key})
			at[key] = i
		}
		for _, name := range []string{"origin", "source", "written_at", "text_unreadable"} {
			if value, ok := row[name]; ok {
				items[i][name] = value
			}
		}
		items[i]["facts"] = row["after"]
		text, _ := row["text"].(map[string]any)
		items[i]["text"] = text["after"]
	}
	left := make([]any, 0, len(items))
	for _, it := range items {
		if it != nil {
			left = append(left, it)
		}
	}
	b.State["items"] = left
	return complete
}

// forget drops the lanes' rows older than a day.
func (b *boardFile) forget(now time.Time) {
	kept := b.Changes[:0]
	for _, row := range b.Changes {
		at, err := time.Parse(time.RFC3339, str(row["logged_at"]))
		if err != nil || now.Sub(at) <= 24*time.Hour {
			kept = append(kept, row)
		}
	}
	b.Changes = kept
}

func (b *boardFile) write(path string) error {
	return ReplaceFile(path, []byte(mustJSON(b)), false)
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// Report is what a carrier last said about its circle.
type Report struct {
	SentAt    time.Time // zero: never
	Reachable bool
	Reason    *Reason
}

// ReadReport reads a circle's board file. A missing one is an empty report.
func ReadReport(stateDir string, circle int) Report {
	b := loadBoardFile(newFiles(stateDir, circle).board())
	at, _ := time.Parse(time.RFC3339, deref(b.SentAt))
	return Report{SentAt: at, Reachable: b.Reachable, Reason: b.Reason}
}
