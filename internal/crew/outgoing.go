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
	digest   [sha256.Size]byte
	kinds    map[string]kindFields // what weside takes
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
	for name, source := range doc.Sources {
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

// confirmed is what weside has said yes to: the ground of the next delta. Its
// view is replaced by each batch with content.
type confirmed struct {
	items map[itemKey]viewItem
	// skipped are the closed questions the last full batch left out. They are no
	// news until they change.
	skipped           map[itemKey]string
	members, settings string
	readings          string
}

// batch is one request to weside and what its yes confirms.
type batch struct {
	body    map[string]any
	content *confirmed // nil: a heartbeat, or one that only says what was refused
	full    bool
	results []string
	receipt []string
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
		members: v.members, settings: v.settings, readings: v.readings,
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
	n.changed = len(n.items) > 0 || len(n.removed) > 0 || n.next.members != base.members ||
		v.settings != base.settings || v.readings != base.readings
	return n
}

// whole is the full state against weside's board as just read. Of the closed
// questions it holds those weside cannot have (closed since it last heard this
// source) and those it still shows as open: after a move that is how an answer
// that took effect here is seen as one.
func (v *view) whole(state map[string]any) news {
	n := news{changed: true, next: &confirmed{
		items: make(map[itemKey]viewItem, len(v.items)), skipped: map[itemKey]string{},
		members: v.members, settings: v.settings, readings: v.readings,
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
}

// ofDocument is false for a refused answer, which is held back alone.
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
