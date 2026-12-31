package crew

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// What weside answers on /api/v2/crew.

// accepts is what weside takes today: names, never values. A newer machine sends
// no more than this, since an unknown field refuses the whole batch.
type accepts struct {
	Version string                `json:"accepts_version"`
	Kinds   map[string]kindFields `json:"kinds"`
	Batch   []string              `json:"batch"`
	// Nested are the fields inside a batch's fields: settings, members, sources,
	// results, refused.
	Nested map[string][]string `json:"nested"`
}

type kindFields struct {
	Facts []string `json:"facts"`
	Text  []string `json:"text"`
}

// keep returns the fields of m that names holds; what falls away is told.
func keep(m map[string]any, names []string, where string, leftOut func(string)) map[string]any {
	out := make(map[string]any, len(m))
	for name, value := range m {
		if slices.Contains(names, name) {
			out[name] = value
		} else {
			leftOut(where + "." + name)
		}
	}
	return out
}

// nested filters one object inside the batch field of that name.
func (a *accepts) nested(field string, m map[string]any, leftOut func(string)) map[string]any {
	names, ok := a.Nested[field]
	if !ok {
		return m
	}
	return keep(m, names, field, leftOut)
}

// within filters v like nested and what lies in it by its path, joined with
// dots; a list adds nothing to the path.
func (a *accepts) within(path string, v any, leftOut func(string)) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for name, value := range a.nested(path, v, leftOut) {
			out[name] = a.within(path+"."+name, value, leftOut)
		}
		return out
	case []any:
		out := make([]any, 0, len(v))
		for _, value := range v {
			out = append(out, a.within(path, value, leftOut))
		}
		return out
	}
	return v
}

// stored is the answer to a batch.
type stored struct {
	Revision int64 `json:"revision"`
}

// changesPage is one page of the log. Cursor is its end; More says to read on.
type changesPage struct {
	Changes  []map[string]any `json:"changes"`
	Cursor   string           `json:"cursor"`
	Complete bool             `json:"complete"`
	More     bool             `json:"more"`
	Sources  map[string]any   `json:"sources"`
	Board    map[string]any   `json:"board"`
}

// given is an answer to a companion's question as the terminal wrote it at the
// click. What is sent of it stays as raw as it stood there.
type given struct {
	id             string
	ClientAnswerID string          `json:"client_answer_id"`
	QuestionKey    string          `json:"question_key"`
	QuestionID     json.RawMessage `json:"question_id"`
	CompanionName  json.RawMessage `json:"companion_name"`
	Kind           string          `json:"kind"`
	Text           json.RawMessage `json:"text"`
	WrittenAt      json.RawMessage `json:"question_written_at"` // the question's, as it was shown
	SeenAnswer     json.RawMessage `json:"seen_answer"`
	AnsweredAt     string          `json:"answered_at"`
}

// namesQuestion refuses a key that would lead the route's path elsewhere: escaping
// leaves dots as they are.
func (g *given) namesQuestion() bool {
	return g.QuestionKey != "" && g.QuestionKey != "." && g.QuestionKey != ".."
}

func (g *given) answeredAt() time.Time {
	at, _ := time.Parse(time.RFC3339, g.AnsweredAt)
	return at
}

func (g *given) before(other *given) bool {
	if n := g.answeredAt().Compare(other.answeredAt()); n != 0 {
		return n < 0
	}
	return g.id < other.id
}

// body holds no more than weside's route takes: an unknown field refuses the answer.
func (g *given) body() map[string]any {
	body := map[string]any{"kind": g.Kind, "client_answer_id": g.ClientAnswerID}
	for name, value := range map[string]json.RawMessage{
		"text": g.Text, "question_written_at": g.WrittenAt, "seen_answer": g.SeenAnswer,
	} {
		if value != nil {
			body[name] = value
		}
	}
	return body
}

const (
	outcomeSuperseded = "superseded" // weside's word for such an answer too
	outcomeChanged    = "changed"
	outcomeWithdrawn  = "withdrawn"
	outcomeRefused    = "refused"
)

// outcome says to the terminal why an answer does not count.
type outcome struct {
	Outcome       string          `json:"outcome"`
	Reason        *string         `json:"reason"`        // of refused
	AnsweredFrom  *string         `json:"answered_from"` // of superseded: the answer that counts
	QuestionKey   string          `json:"question_key"`
	QuestionID    json.RawMessage `json:"question_id"`
	CompanionName json.RawMessage `json:"companion_name"`
	At            string          `json:"at"`
}

// untilAnswered reports whether it stands as long as the question is open and
// has no later answer, however long that is.
func (o *outcome) untilAnswered() bool {
	return o.Outcome == outcomeChanged || o.Outcome == outcomeRefused
}

// questionsPage is one page of the questions with their answers.
type questionsPage struct {
	Questions    []answeredQuestion `json:"questions"`
	ClosedBefore string             `json:"closed_before"` // "" when there are no older ones
}

type answeredQuestion struct {
	Key     string `json:"key"`
	Answers []struct {
		EntryID        string `json:"entry_id"`
		ClientAnswerID string `json:"client_answer_id"`
		Kind           string `json:"kind"`
		Result         string `json:"result"`
		AnsweredFrom   string `json:"answered_from"`
	} `json:"answers"`
}

// counting says where the answer came from that counts instead of ours: the one
// weside named, else the one that closed the question.
func (q *answeredQuestion) counting(ours, named string) *string {
	for _, a := range q.Answers {
		closed := a.Result == "applied" && (a.Kind == "accept" || a.Kind == "deny")
		if a.ClientAnswerID != ours && (named != "" && a.EntryID == named || named == "" && closed) {
			return &a.AnsweredFrom
		}
	}
	return nil
}

type heartbeat struct {
	Cursor         string `json:"cursor"`
	AcceptsVersion string `json:"accepts_version"`
}

// maxFrame bounds one line of the stream; an entry's text has 8,000 characters.
const maxFrame = 1 << 20

// readFrames calls handle for every event of an SSE stream until it ends.
func readFrames(r io.Reader, handle func(event string, data []byte) error) error {
	lines := bufio.NewScanner(r)
	lines.Buffer(make([]byte, 0, 64<<10), maxFrame)
	var event string
	var data []string
	for lines.Scan() {
		line := lines.Text()
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch {
		case line == "":
			if event != "" {
				if err := handle(event, []byte(strings.Join(data, "\n"))); err != nil {
					return err
				}
			}
			event, data = "", nil
		case field == "event":
			event = value
		case field == "data":
			data = append(data, value)
		}
	}
	if err := lines.Err(); err != nil {
		return err
	}
	return io.EOF
}

// parseEntry reads an entry as it came. target and text are there also when
// they are null, whatever weside left out.
func parseEntry(data []byte) (id string, entry map[string]any, err error) {
	if err := json.Unmarshal(data, &entry); err != nil {
		return "", nil, errors.New("an entry that is no JSON object")
	}
	id, _ = entry["entry_id"].(string)
	if !entryID.MatchString(id) {
		return "", nil, errors.New("an entry without a usable id")
	}
	for _, name := range []string{"target", "text"} {
		if _, ok := entry[name]; !ok {
			entry[name] = nil
		}
	}
	return id, entry, nil
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func strPtr(v any) *string {
	if s, ok := v.(string); ok {
		return &s
	}
	return nil
}

func samePtr(a, b *string) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func mustJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil { // a value that came out of a JSON file
		panic(fmt.Sprintf("crew: marshaling: %v", err))
	}
	return string(data)
}
