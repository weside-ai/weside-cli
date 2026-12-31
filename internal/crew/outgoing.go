package crew

import (
	"crypto/sha256"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"
)

const (
	maxDeltaItems = 500 // weside's limit for a batch that is no full one
	maxAnswers    = 1000
	kindQuestion  = "question"
	kindMember    = "member_state"
)

type itemKey struct{ kind, key string }

// view is the document as weside takes it today, ready to compare and to send.
type view struct {
	items    map[itemKey]viewItem
	order    []itemKey
	members  string // JSON; "" when the crew file was not read
	settings string
	sources  map[string]map[string]any
	readings string // the sources without their times: what counts as a change of them
	load     *load  // nil: the document has none, or weside takes none
	// The fields that stand alone as they go out; nil like load. None is in the
	// digest. A change of the reach makes a batch due, one of the others does not.
	commands, reach, messageTo json.RawMessage
	digest                     [sha256.Size]byte
	kinds                      map[string]kindFields // what weside takes
}

type viewItem struct {
	raw    string
	source string
	// A closed question and a member's text never go by being absent: weside
	// keeps the one for its days, the other as long as the member.
	stays    bool
	closed   bool
	closedAt string
}

// newView filters doc by what weside names in a; leftOut hears each name that
// falls away.
func newView(doc *document, a *accepts, leftOut func(string)) *view {
	v := &view{items: make(map[itemKey]viewItem, len(doc.Items)), sources: map[string]map[string]any{}, kinds: a.Kinds}
	for _, it := range doc.Items {
		fields, ok := a.Kinds[it.Kind]
		if !ok {
			leftOut(it.Kind)
			continue
		}
		key := itemKey{it.Kind, it.Key}
		state := str(it.Facts["state"])
		closed := it.Kind == kindQuestion && state != "" && state != "open"
		if _, twice := v.items[key]; !twice {
			v.order = append(v.order, key)
		}
		v.items[key] = viewItem{
			raw: mustJSON(item{
				Kind: it.Kind, Key: it.Key, Source: it.Source, WrittenAt: it.WrittenAt,
				Facts: keep(it.Facts, fields.Facts, it.Kind+".facts", leftOut),
				Text:  keep(it.Text, fields.Text, it.Kind+".text", leftOut),
			}),
			source:   it.Source,
			stays:    closed || it.Kind == kindMember,
			closed:   closed,
			closedAt: str(it.Facts["closed_at"]),
		}
	}
	readings := map[string]any{}
	v.load = newLoad(doc, a, leftOut)
	v.commands = newLoneField(doc.Commands, fieldCommands, a, leftOut)
	v.reach = newLoneField(doc.CommandReach, fieldReach, a, leftOut)
	v.messageTo = newLoneField(doc.MessageTo, fieldMessageTo, a, leftOut)
	for name, source := range doc.Sources {
		if _, ok := loadSources[name]; ok {
			continue // goes with the load, and is no news either
		}
		v.sources[name] = a.nested("sources", source, leftOut)
		reading := maps.Clone(v.sources[name])
		delete(reading, "collected_at")
		readings[name] = reading
	}
	v.readings = mustJSON(readings)
	if doc.Members != nil {
		members := make([]map[string]any, 0, len(doc.Members))
		for _, m := range doc.Members {
			members = append(members, a.nested("members", m, leftOut))
		}
		v.members = mustJSON(members)
	}
	if doc.Settings != nil {
		v.settings = mustJSON(a.nested("settings", doc.Settings, leftOut))
	}
	h := sha256.New()
	for _, key := range v.order {
		h.Write([]byte(v.items[key].raw))
	}
	h.Write([]byte(v.members + v.settings + v.readings))
	h.Sum(v.digest[:0])
	return v
}

// The fields of the batch that are held back alone when weside refuses them.
const (
	fieldCommands  = "commands"
	fieldReach     = "command_reach"
	fieldMessageTo = "message_to"
)

// lonePaths are the paths inside each lone field. A field goes out only when
// weside names every one of them.
var lonePaths = map[string][]string{
	fieldCommands:  {fieldCommands},
	fieldReach:     {fieldReach, fieldReach + ".sessions", fieldReach + ".versions"},
	fieldMessageTo: {fieldMessageTo},
}

// newLoneField cuts one lone field to what weside takes, nil for none.
func newLoneField(raw json.RawMessage, field string, a *accepts, leftOut func(string)) json.RawMessage {
	if raw == nil {
		return nil
	}
	if !slices.Contains(a.Batch, field) {
		leftOut("batch." + field)
		return nil
	}
	for _, path := range lonePaths[field] {
		if _, named := a.Nested[path]; !named {
			leftOut("nested." + path)
			return nil
		}
	}
	var value any
	_ = json.Unmarshal(raw, &value) // it was read as JSON with the document
	if runs, ok := value.(map[string]any); ok && field == fieldReach {
		// Keyed by entry id, which adds nothing to the path, as a list does not.
		for id, run := range runs {
			runs[id] = a.within(field, run, leftOut)
		}
	} else {
		value = a.within(field, value, leftOut)
	}
	return json.RawMessage(mustJSON(value))
}

// loadSources are the two sources that tell the load's age, with the seconds
// between their readings.
var loadSources = map[string]int{"load_machine": 120, "load_accounts": 600}

// loadPause is how long a refused load is held back before it is tried again.
const loadPause = 10 * time.Minute

// load is the machine's load with its two sources. It is in no digest and no
// comparison, so it never makes a batch due: it rides on those that go anyway.
type load struct {
	value   any // nil: the crew measures none
	sources map[string]map[string]any
}

func newLoad(doc *document, a *accepts, leftOut func(string)) *load {
	if doc.Load == nil {
		return nil
	}
	if !slices.Contains(a.Batch, "load") {
		leftOut("batch.load")
		return nil
	}
	l := &load{sources: map[string]map[string]any{}}
	_ = json.Unmarshal(doc.Load, &l.value) // it was read as JSON with the document
	l.value = a.within("load", l.value, leftOut)
	for name := range loadSources {
		if source, ok := doc.Sources[name]; ok {
			l.sources[name] = a.nested("sources", source, leftOut)
		}
	}
	return l
}

// unread stands in for a load weside refused. Null would say that the crew
// measures none. Nothing of the refused one is in it; without a time weside
// keeps that of its last reading.
func (a *accepts) unread() *load {
	quiet := func(string) {}
	l := &load{
		value:   a.within("load", map[string]any{"value": nil, "bound_by": nil, "machine": nil, "accounts": nil}, quiet),
		sources: map[string]map[string]any{},
	}
	for name, every := range loadSources {
		l.sources[name] = a.nested("sources", map[string]any{
			"collected_at": nil, "every_s": every, "read": false, "gap": "failed",
		}, quiet)
	}
	return l
}

// loadHold is what became of a refused load. The zero value sends the real one.
type loadHold struct {
	until time.Time // before it the unread one goes in its place
	out   bool      // that one was refused too: neither goes, until weside is asked again
}

// next is the load of a batch sent now, nil for none.
func (h loadHold) next(v *view, a *accepts, now time.Time) *load {
	switch {
	case v.load == nil || h.out:
		return nil
	case v.load.value != nil && now.Before(h.until):
		return a.unread()
	}
	return v.load
}

// refused notes that weside did not take sent, a load of v or the unread one.
func (h *loadHold) refused(sent *load, v *view, now time.Time) {
	h.out = sent != v.load || sent.value == nil
	h.until = now.Add(loadPause)
}

// asks reports whether weside is to be asked whether it takes a load now.
func (h loadHold) asks(now time.Time) bool { return h.out && !now.Before(h.until) }

// confirmed is what weside has said yes to: the ground of the next delta. Its
// view is replaced by each batch with content.
type confirmed struct {
	items map[itemKey]viewItem
	// skipped are the closed questions the last full batch left out. They are no
	// news until they change.
	skipped           map[itemKey]string
	members, settings string
	readings          string
	reach             string
}

// batch is one request to weside and what its yes confirms.
type batch struct {
	body    map[string]any
	content *confirmed // nil: a heartbeat, or one that only says what was refused
	full    bool
	results []string
	receipt []string
	load    *load // nil: it says nothing of the load
	// tellsRefusal: it carries what weside refused.
	tellsRefusal bool
}

// news is the difference between v and what weside confirmed.
type news struct {
	items   []json.RawMessage
	removed []map[string]string
	next    *confirmed
	changed bool
}

// sees reports whether an item missing in v is gone: its kind is taken and its
// source was read.
func (v *view) sees(kind, source string) bool {
	_, taken := v.kinds[kind]
	return taken && v.sources[source]["read"] == true
}

// delta compares v with base.
func (v *view) delta(base *confirmed) news {
	n := news{next: &confirmed{
		items: make(map[itemKey]viewItem, len(v.items)), skipped: map[itemKey]string{},
		members: v.members, settings: v.settings, readings: v.readings, reach: string(v.reach),
	}}
	for _, key := range v.order {
		it := v.items[key]
		if raw, ok := base.skipped[key]; ok && it.closed && raw == it.raw {
			n.next.skipped[key] = raw
			continue
		}
		n.next.items[key] = it
		if base.items[key].raw != it.raw {
			n.items = append(n.items, json.RawMessage(it.raw))
		}
	}
	for key, it := range base.items {
		if _, here := v.items[key]; here || it.stays {
			continue
		}
		if !v.sees(key.kind, it.source) {
			n.next.items[key] = it // not seen is not gone
			continue
		}
		n.removed = append(n.removed, map[string]string{"kind": key.kind, "key": key.key})
	}
	if v.members == "" {
		n.next.members = base.members
	}
	if v.reach == nil {
		n.next.reach = base.reach
	}
	n.changed = len(n.items) > 0 || len(n.removed) > 0 || n.next.members != base.members ||
		v.settings != base.settings || v.readings != base.readings || n.next.reach != base.reach
	return n
}

// whole is the full state against weside's board as just read. Of the closed
// questions it holds those weside cannot have (closed since it last heard this
// source) and those it still shows as open: after a move that is how an answer
// that took effect here is seen as one.
func (v *view) whole(state map[string]any) news {
	n := news{changed: true, next: &confirmed{
		items: make(map[itemKey]viewItem, len(v.items)), skipped: map[itemKey]string{},
		members: v.members, settings: v.settings, readings: v.readings, reach: string(v.reach),
	}}
	open := map[string]bool{}
	for _, it := range objects(state["items"]) {
		facts, _ := it["facts"].(map[string]any)
		key := itemKey{str(it["kind"]), str(it["key"])}
		question := key.kind == kindQuestion
		if question && facts["state"] == "open" {
			open[key.key] = true
		}
		// weside keeps what a source not read lacks. The ground holds it too, so
		// that it goes once the source is read again.
		if _, here := v.items[key]; !here && it["origin"] == "machine" && !v.sees(key.kind, str(it["source"])) {
			n.next.items[key] = viewItem{
				source: str(it["source"]),
				stays:  question && facts["state"] != "open" || key.kind == kindMember,
			}
		}
	}
	sources, _ := state["sources"].(map[string]any)
	for _, key := range v.order {
		it := v.items[key]
		if it.closed && !open[key.key] && !closedSince(it.closedAt, sources[it.source]) {
			n.next.skipped[key] = it.raw
			continue
		}
		n.next.items[key] = it
		n.items = append(n.items, json.RawMessage(it.raw))
	}
	return n
}

// closedSince compares two times of this machine's clock: when the question was
// closed, and when its source was read for the last batch weside has.
func closedSince(closedAt string, source any) bool {
	known, _ := source.(map[string]any)
	closed, err := time.Parse(time.RFC3339, closedAt)
	if err != nil {
		return false
	}
	read, err := time.Parse(time.RFC3339, str(known["collected_at"]))
	return err == nil && !closed.Before(read)
}

// refusal is what weside's 422 named of a batch.
type refusal struct {
	place, field any
	digest       [sha256.Size]byte // of the document that is not sent again
	told         bool
	// alone: it names a field that is held back by itself.
	alone bool
}

// namesLoneField returns the lone field the refusal is about, "" for none.
func (r *refusal) namesLoneField() string {
	if r.place == nil {
		name, _, _ := strings.Cut(str(r.field), ".")
		if _, lone := lonePaths[name]; lone {
			return name
		}
	}
	return ""
}

// namesLoad reports whether the refusal is about the load or one of its two
// sources. Both are fields of the batch itself, so there is no place.
func (r *refusal) namesLoad() bool {
	if r.place != nil {
		return false
	}
	field := str(r.field)
	if strings.HasPrefix(field, "load") {
		return true
	}
	rest, ok := strings.CutPrefix(field, "sources.")
	name, _, _ := strings.Cut(rest, ".")
	return ok && loadSources[name] != 0
}

// ofDocument is false for a refused answer, load or lone field, which are
// held back alone.
func (r *refusal) ofDocument() bool { return r.digest != [sha256.Size]byte{} }

// answer is an entry's result as the applier laid it down.
type answer struct {
	Result      string `json:"result"`
	At          string `json:"at"`
	Detail      any    `json:"detail"`
	DetailState any    `json:"detail_state"`
}

func (a answer) wire(id string) map[string]any {
	return map[string]any{
		"entry_id": id, "result": a.Result, "at": a.At,
		"detail": a.Detail, "detail_state": a.DetailState,
	}
}

func objects(v any) []map[string]any {
	list, _ := v.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, e := range list {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func first(ids []string, n int) []string {
	slices.Sort(ids)
	return ids[:min(len(ids), n)]
}

// answerPlace returns the index of the list a refusal's place names.
func answerPlace(place any, list string) (index string, ok bool) {
	rest, ok := strings.CutPrefix(str(place), list+"[")
	return strings.TrimSuffix(rest, "]"), ok
}
