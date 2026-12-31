package crew

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/viper"

	"github.com/weside-ai/weside-cli/internal/api"
	"github.com/weside-ai/weside-cli/internal/auth"
	"github.com/weside-ai/weside-cli/internal/config"
)

// The tests run in a synctest bubble: time.Sleep turns a clock of its own and
// takes no real time. The server therefore answers in memory, as the transport
// of every client in the process.

const (
	testCircle = 41
	ourID      = "machine-one"
	otherID    = "machine-two"
	entryA     = "11111111-1111-4111-8111-111111111111"
	entryB     = "22222222-2222-4222-8222-222222222222"
)

// weside is a server that keeps the board's contract.
type weside struct {
	t  *testing.T
	mu sync.Mutex

	accepts map[string]any
	owner   string // document_id, "" while there is no board
	rev     int64  // 0: only a full batch fits
	movedAt any
	sentAt  time.Time // of the last batch stored
	digest  string    // of the last batch stored, without its time
	items   map[string]map[string]any
	sources map[string]any
	refused any
	load    any
	log     []map[string]any
	entries []map[string]any // waiting for a receipt
	results map[string]any
	given   []map[string]any // answers to companions' questions, oldest first

	batches  []sentBatch
	requests []string      // "METHOD path", in order
	streams  int           // open now
	mute     bool          // streams stay open without a heartbeat
	hold     bool          // entries are not handed out
	life     time.Duration // of a stream, 0: no end

	intercept func(r *http.Request, body map[string]any) *http.Response // nil answer: go on
	netErr    error
	slow      func(r *http.Request) time.Duration // before weside looks at a request

	refresh   string // the one valid refresh token
	issued    []string
	authFail  func() (*http.Response, error)
	renewals  int
	tokenLife time.Duration
	account   string // who signs in and whom a renewal is for
}

type sentBatch struct {
	at   time.Time
	body map[string]any
}

func problem(status int, slug string, extra map[string]any) *http.Response {
	body := map[string]any{"type": "https://weside.test/errors/" + slug, "status": status, "detail": "SERVER-SENTENCE"}
	maps.Copy(body, extra)
	return reply(status, body)
}

func reply(status int, body any) *http.Response {
	rec := httptest.NewRecorder()
	rec.WriteHeader(status)
	_ = json.NewEncoder(rec).Encode(body)
	return rec.Result()
}

func (w *weside) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	if r.URL.Host == "auth.test" {
		return w.token(r)
	}
	w.mu.Lock()
	slow := w.slow
	w.mu.Unlock()
	if slow != nil {
		select {
		case <-time.After(slow(r)):
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.requests = append(w.requests, r.Method+" "+r.URL.Path)
	if w.netErr != nil {
		return nil, w.netErr
	}
	var body map[string]any
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			w.t.Errorf("a body that is no JSON: %v", err)
		}
	}
	if got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); !w.valid(got) {
		return problem(http.StatusUnauthorized, "not-authenticated", nil), nil
	}
	if w.intercept != nil {
		if resp := w.intercept(r, body); resp != nil {
			return resp, nil
		}
	}
	switch r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/v2/crew") {
	case "GET ":
		return reply(200, map[string]any{"boards": []any{}, "accepts": w.accepts}), nil
	case "GET /41/state":
		return reply(200, w.state()), nil
	case "GET /41/changes":
		return w.changes(r.URL.Query().Get("after")), nil
	case "POST /41/batches":
		return w.store(body), nil
	case "GET /41/stream":
		return w.openStream(r)
	case "GET /41/questions":
		return w.questions(r.URL.Query().Get("closed_before")), nil
	}
	if key, ok := strings.CutPrefix(r.URL.Path, "/api/v2/crew/41/questions/"); ok && r.Method == http.MethodPost {
		return w.answer(strings.TrimSuffix(key, "/answers"), body), nil
	}
	w.t.Errorf("unexpected request %s %s", r.Method, r.URL)
	return problem(404, "not-found", nil), nil
}

func (w *weside) valid(token string) bool {
	return len(w.issued) > 0 && token == w.issued[len(w.issued)-1] && !expired(token)
}

func (w *weside) token(r *http.Request) (*http.Response, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.renewals++
	if w.authFail != nil {
		return w.authFail()
	}
	_ = r.ParseForm()
	if r.Form.Get("refresh_token") != w.refresh {
		return reply(400, map[string]any{"error": "invalid_grant"}), nil
	}
	w.refresh = fmt.Sprintf("refresh-%d", w.renewals)
	return reply(200, map[string]any{"access_token": w.issue(), "refresh_token": w.refresh}), nil
}

// issue makes a new access token; only the newest one is taken.
func (w *weside) issue() string {
	payload := mustJSON(map[string]any{"exp": time.Now().Add(w.tokenLife).Unix(), "n": len(w.issued), "sub": w.account})
	token := "SECRET." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".sig"
	w.issued = append(w.issued, token)
	return token
}

func expired(token string) bool {
	raw, _ := base64.RawURLEncoding.DecodeString(strings.Split(token, ".")[1])
	var claims struct{ Exp int64 }
	_ = json.Unmarshal(raw, &claims)
	return time.Now().Unix() >= claims.Exp
}

func (w *weside) cursor() string { return fmt.Sprintf("c%d", len(w.log)) }

func (w *weside) board() any {
	if w.owner == "" {
		return nil
	}
	return map[string]any{"moved_at": w.movedAt, "refused": w.refused, "heard_at": stamp(time.Now())}
}

func (w *weside) state() map[string]any {
	items := []any{}
	for _, key := range slices.Sorted(maps.Keys(w.items)) {
		items = append(items, w.items[key])
	}
	return map[string]any{"cursor": w.cursor(), "board": w.board(), "sources": w.sources, "items": items}
}

func (w *weside) changes(after string) *http.Response {
	from := 0
	if after != "" {
		if _, err := fmt.Sscanf(after, "c%d", &from); err != nil || from > len(w.log) {
			return problem(400, "crew-changes-invalid", map[string]any{"field": "after"})
		}
	}
	const page = 3
	to := min(from+page, len(w.log))
	return reply(200, map[string]any{
		"changes": append([]map[string]any{}, w.log[from:to]...), "cursor": fmt.Sprintf("c%d", to),
		"complete": true, "more": to < len(w.log), "sources": w.sources, "board": w.board(),
	})
}

func (w *weside) store(body map[string]any) *http.Response {
	w.batches = append(w.batches, sentBatch{time.Now(), body})
	if place, field := w.foreign(body); field != "" {
		return problem(422, "validation-error", map[string]any{"place": place, "field": field})
	}
	full := body["after_revision"] == nil
	if w.owner == "" && full {
		w.owner = str(body["document_id"])
	}
	if w.owner != body["document_id"] {
		return problem(409, "crew-other-machine", map[string]any{"moved_at": w.movedAt})
	}
	rev := int64(body["revision"].(float64))
	sentAt, _ := time.Parse(time.RFC3339, str(body["sent_at"]))
	digest := mustJSON([]any{body["after_revision"], body["items"], body["removed"], body["members"], body["sources"], body["settings"], body["refused"], body["load"]})
	replay := !full && w.rev != 0 && rev == w.rev && digest == w.digest
	behind := w.sentAt.Sub(sentAt)
	switch {
	case !full && !replay && (w.rev == 0 || int64(body["after_revision"].(float64)) != w.rev),
		full && w.rev != 0 && behind > 0 && behind < 10*time.Minute: // overtaken
		return problem(409, "crew-resync-required", nil)
	}
	w.rev, w.sentAt, w.digest = rev, sentAt, digest
	read := map[string]bool{}
	for name, source := range body["sources"].(map[string]any) {
		w.sources[name] = source
		read[name] = source.(map[string]any)["read"] == true
	}
	named := map[string]bool{}
	for _, it := range objects(body["items"]) {
		key := str(it["kind"]) + "/" + str(it["key"])
		named[key] = true
		it["origin"] = "machine"
		op := "added"
		if w.items[key] != nil {
			op = "changed"
		}
		w.items[key] = it
		w.log = append(w.log, map[string]any{
			"kind": it["kind"], "key": it["key"], "op": op, "after": it["facts"],
			"text": map[string]any{"after": it["text"]}, "logged_at": stamp(time.Now()),
		})
	}
	gone := []string{}
	for _, r := range objects(body["removed"]) {
		gone = append(gone, str(r["kind"])+"/"+str(r["key"]))
	}
	if full {
		for key, it := range w.items {
			if !named[key] && read[str(it["source"])] {
				gone = append(gone, key)
			}
		}
	}
	for _, key := range gone {
		kind, id, _ := strings.Cut(key, "/")
		delete(w.items, key)
		w.log = append(w.log, map[string]any{"kind": kind, "key": id, "op": "removed", "logged_at": stamp(time.Now())})
	}
	w.refused = body["refused"]
	if load, named := body["load"]; named || full {
		w.load = load
	}
	receipts, _ := body["receipts"].([]any)
	w.entries = slices.DeleteFunc(w.entries, func(e map[string]any) bool { return slices.Contains(receipts, e["entry_id"]) })
	for _, r := range objects(body["results"]) {
		w.results[str(r["entry_id"])] = r["result"]
	}
	return reply(200, map[string]any{"revision": rev, "cursor": w.cursor()})
}

// foreign finds a field weside does not name in accepts.
func (w *weside) foreign(body map[string]any) (place any, field string) {
	names := func(v any) []string { list, _ := v.([]string); return list }
	for name := range body {
		if !slices.Contains(names(w.accepts["batch"]), name) {
			return nil, name
		}
	}
	for i, it := range objects(body["items"]) {
		kind, ok := w.accepts["kinds"].(map[string]any)[str(it["kind"])].(map[string]any)
		if !ok {
			return fmt.Sprintf("items[%d]", i), "kind"
		}
		for name := range it {
			if !slices.Contains([]string{"kind", "key", "source", "written_at", "facts", "text"}, name) {
				return fmt.Sprintf("items[%d]", i), name
			}
		}
		for _, part := range []string{"facts", "text"} {
			for name := range it[part].(map[string]any) {
				if !slices.Contains(names(kind[part]), name) {
					return fmt.Sprintf("items[%d]", i), part + "." + name
				}
			}
		}
	}
	return nil, ""
}

// ask puts a companion's question on the board, or its new words.
func (w *weside) ask(key, words, writtenAt string) {
	w.setQuestion(key, map[string]any{
		"kind": "question", "key": key, "origin": "weside", "source": nil, "written_at": writtenAt,
		"facts": map[string]any{"state": "open", "question_id": "W7"}, "text": map[string]any{"ask": words},
	})
}

func (w *weside) setQuestion(key string, it map[string]any) {
	w.items["question/"+key] = it
	row := maps.Clone(it)
	row["op"], row["after"], row["text"] = "changed", it["facts"], map[string]any{"after": it["text"]}
	row["logged_at"] = stamp(time.Now())
	w.log = append(w.log, row)
}

// end closes a question as its companion or an answer does.
func (w *weside) end(key, state string) {
	it := maps.Clone(w.items["question/"+key])
	it["facts"] = map[string]any{"state": state, "question_id": "W7"}
	w.setQuestion(key, it)
}

// answer is the answer route for a companion's question: a known id gives the
// stored answer, the first closing answer holds, and it holds only for the words
// that were seen.
func (w *weside) answer(key string, body map[string]any) *http.Response {
	for name := range body {
		if !slices.Contains([]string{"kind", "text", "client_answer_id", "question_written_at", "seen_answer"}, name) {
			return problem(422, "validation-error", map[string]any{"place": nil, "field": name})
		}
	}
	for _, a := range w.given {
		if a["client_answer_id"] == body["client_answer_id"] {
			return reply(200, a)
		}
	}
	q := w.items["question/"+key]
	state := "withdrawn"
	if q != nil {
		state = str(q["facts"].(map[string]any)["state"])
	}
	closes := body["kind"] == "accept" || body["kind"] == "deny"
	switch {
	case state == "withdrawn":
		return problem(409, "crew-question-not-answerable", map[string]any{"answerable": "closed"})
	case state == "open" && closes && body["question_written_at"] != q["written_at"]:
		return problem(409, "crew-question-changed", nil)
	}
	return reply(200, w.give(key, "cli", body))
}

// give stores an answer from the terminal or the app.
func (w *weside) give(key, from string, body map[string]any) map[string]any {
	a := maps.Clone(body)
	a["question"], a["answered_from"], a["result"] = key, from, "applied"
	a["entry_id"] = fmt.Sprintf("99999999-9999-4999-8999-%012d", len(w.given))
	if str(w.items["question/"+key]["facts"].(map[string]any)["state"]) != "open" {
		a["result"] = "superseded"
	} else if body["kind"] == "accept" || body["kind"] == "deny" {
		w.end(key, "answered")
	}
	w.given = append(w.given, a)
	return a
}

// questions answers the page with everything. A test that wants older pages
// intercepts it.
func (w *weside) questions(string) *http.Response {
	list := []any{}
	for _, name := range slices.Sorted(maps.Keys(w.items)) {
		if key, ok := strings.CutPrefix(name, "question/"); ok {
			answers := []any{}
			for _, a := range slices.Backward(w.given) { // newest first
				if a["question"] == key {
					answers = append(answers, a)
				}
			}
			list = append(list, map[string]any{"key": key, "answers": answers})
		}
	}
	return reply(200, map[string]any{"board": w.board(), "questions": list, "closed_before": nil})
}

func (w *weside) openStream(r *http.Request) (*http.Response, error) {
	switch {
	case w.owner == "":
		return problem(409, "crew-no-board", nil), nil
	case w.owner != r.URL.Query().Get("document_id"):
		return problem(409, "crew-other-machine", map[string]any{"moved_at": w.movedAt}), nil
	}
	in, out := io.Pipe()
	owner := w.owner
	w.streams++
	go func() {
		defer func() {
			w.mu.Lock()
			w.streams--
			w.mu.Unlock()
			_ = out.Close()
		}()
		handed := map[string]bool{}
		beatAt, opened := time.Now(), time.Now()
		for {
			w.mu.Lock()
			frames := ""
			if w.owner != owner || w.life > 0 && time.Since(opened) >= w.life {
				w.mu.Unlock()
				_, _ = io.WriteString(out, "event: reconnect\ndata: {}\n\n")
				return
			}
			for _, e := range w.entries {
				if id := str(e["entry_id"]); !w.hold && !handed[id] {
					handed[id] = true
					frames += "event: entry\ndata: " + mustJSON(e) + "\n\n"
				}
			}
			if !w.mute && !time.Now().Before(beatAt) {
				beatAt = beatAt.Add(15 * time.Second)
				frames += "event: heartbeat\ndata: " + mustJSON(map[string]any{
					"cursor": w.cursor(), "accepts_version": w.accepts["accepts_version"],
				}) + "\n\n"
			}
			w.mu.Unlock()
			if _, err := io.WriteString(out, frames); frames != "" && err != nil {
				return
			}
			select {
			case <-r.Context().Done():
				_ = out.CloseWithError(r.Context().Err())
				return
			case <-time.After(time.Second):
			}
		}
	}()
	return &http.Response{StatusCode: 200, Body: in, Header: http.Header{}, Request: r}, nil
}

// world is one machine with its files beside the server.
type world struct {
	*weside
	files  files
	opts   Options
	logged []string
	cancel context.CancelFunc
	done   chan error
}

// inWorld runs test in a bubble with a login, an id and an empty state folder.
func inWorld(t *testing.T, test func(w *world)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("WESIDE_TOKEN", "")
		viper.Reset()
		t.Cleanup(viper.Reset)
		viper.Set("api_url", "https://weside.test")
		viper.Set("supabase_url", "https://auth.test")
		viper.Set("supabase_anon_key", "anon")

		server := &weside{
			t: t, items: map[string]map[string]any{}, sources: map[string]any{}, results: map[string]any{},
			refresh: "refresh-0", tokenLife: time.Hour, account: "account-one",
			accepts: map[string]any{
				"accepts_version": "v1", "schema_version": 1,
				"kinds": map[string]any{
					"session":      map[string]any{"facts": []string{"name", "state"}, "text": []string{"doing"}},
					"member_state": map[string]any{"facts": []string{"name"}, "text": []string{"state_text"}},
					"question":     map[string]any{"facts": []string{"state", "cause", "closed_at"}, "text": []string{"ask"}},
				},
				"batch": []string{
					"schema_version", "document_id", "revision", "after_revision", "sent_at", "sources", "items",
					"removed", "members", "settings", "receipts", "results", "refused",
				},
				"nested": map[string]any{
					"sources": []string{"collected_at", "every_s", "read", "gap"}, "members": []string{"key", "name"},
					"settings": []string{"work_item_url", "change_word"},
					"results":  []string{"entry_id", "result", "at", "detail", "detail_state"},
					"refused":  []string{"place", "field"},
					"removed":  []string{"kind", "key"},
					"items":    []string{"kind", "key", "source", "written_at", "facts", "text"},
				},
			},
		}
		previous := http.DefaultTransport
		http.DefaultTransport = server
		t.Cleanup(func() { http.DefaultTransport = previous })

		w := &world{weside: server}
		state := filepath.Join(home, "state")
		w.files = newFiles(state, testCircle)
		w.opts = Options{
			Circle: testCircle, StateDir: state, IDFile: filepath.Join(home, ".weside", "crew", "document_id"),
			Connect: func() (*api.Client, error) {
				token, err := auth.GetToken()
				if err != nil {
					return nil, err
				}
				return api.NewClient(config.APIURL()+"/api/v2", token), nil
			},
			Renew:     func(rejected string) error { _, err := auth.RenewToken(rejected); return err },
			LoginFile: auth.NewStorage(config.APIURL()).FilePath(),
			SignedIn:  auth.SignedInAccount,
			Log: func(line string) {
				w.with(func() { w.logged = append(w.logged, line) })
			},
		}
		w.login()
		w.must(WriteID(w.opts.IDFile, ourID))
		t.Cleanup(w.stop)
		test(w)
	})
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) login() {
	w.mu.Lock()
	tokens := &auth.Tokens{AccessToken: w.issue(), RefreshToken: w.refresh}
	w.mu.Unlock()
	w.must(auth.NewStorage(config.APIURL()).Save(tokens))
}

func (w *world) logout() {
	w.t.Helper()
	w.must(auth.NewStorage(config.APIURL()).Delete())
}

func (w *world) start() {
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel, w.done = cancel, make(chan error, 1)
	w.with(func() {})
	go func() { w.done <- Run(ctx, &w.opts) }()
	synctest.Wait()
}

func (w *world) stop() {
	if w.cancel != nil {
		w.with(func() {})
		w.cancel()
		if err := <-w.done; err != nil {
			w.t.Errorf("Run() = %v", err)
		}
		w.cancel = nil
	}
}

// pass turns the clock. Between two calls nothing else runs, so a test may look
// at the server without its lock; taking it here says so to the race detector.
func (w *world) pass(d time.Duration) {
	w.with(func() {})
	time.Sleep(d)
	synctest.Wait()
}

// with changes the server under its lock.
func (w *world) with(change func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	change()
}

// doc is a document of the collector; edit it and write it again.
type doc map[string]any

func (w *world) newDoc(items ...map[string]any) doc {
	list := []any{}
	for _, it := range items {
		list = append(list, it)
	}
	return doc{
		"schema_version": 1, "document_id": ourID, "revision": 1, "items": list,
		"sources": map[string]any{
			"claude": map[string]any{"collected_at": stamp(time.Now()), "every_s": 60, "read": true, "gap": nil},
			"board":  map[string]any{"collected_at": stamp(time.Now()), "every_s": 60, "read": true, "gap": nil},
		},
		"members": []any{map[string]any{"key": "ada", "name": "Ada"}}, "settings": map[string]any{"change_word": "MR"},
		"without_circle": 0,
	}
}

func (w *world) write(d doc) {
	w.t.Helper()
	w.must(ReplaceFile(w.files.document(), []byte(mustJSON(d)), false))
}

func session(key, state string) map[string]any {
	return map[string]any{
		"kind": "session", "key": key, "source": "claude", "written_at": "2000-01-01T00:00:00Z",
		"facts": map[string]any{"name": key, "state": state}, "text": map[string]any{"doing": "tests"},
	}
}

func question(key, state, closedAt string) map[string]any {
	facts := map[string]any{"state": state, "cause": "prod", "closed_at": nil}
	if closedAt != "" {
		facts["closed_at"] = closedAt
	}
	return map[string]any{
		"kind": "question", "key": key, "source": "board", "written_at": "2000-01-01T00:00:00Z",
		"facts": facts, "text": map[string]any{"ask": "ship it?"},
	}
}

func entry(id string) map[string]any {
	return map[string]any{
		"entry_id": id, "kind": "answer", "target": map[string]any{"kind": "question", "key": "q"},
		"text": nil, "created_at": "2000-01-01T00:00:00Z", "expires_at": nil,
	}
}

func (w *world) sent() []sentBatch {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.batches)
}

func (w *world) last() map[string]any {
	w.t.Helper()
	all := w.sent()
	if len(all) == 0 {
		w.t.Fatal("no batch was sent")
	}
	return all[len(all)-1].body
}

func (w *world) requested() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.requests)
}

func (w *world) boardFile() boardFile {
	w.t.Helper()
	data, err := os.ReadFile(w.files.board())
	w.must(err)
	var b boardFile
	w.must(json.Unmarshal(data, &b))
	return b
}

func (w *world) logs(part string) int {
	n := 0
	for _, line := range w.logged {
		if strings.Contains(line, part) {
			n++
		}
	}
	return n
}

func keys(body map[string]any, list string) []string {
	out := []string{}
	for _, it := range objects(body[list]) {
		out = append(out, str(it["key"]))
	}
	slices.Sort(out)
	return out
}

func (w *world) wantKeys(body map[string]any, list string, want ...string) {
	w.t.Helper()
	if got := keys(body, list); !slices.Equal(got, append([]string{}, want...)) {
		w.t.Errorf("%s = %v, want %v", list, got, want)
	}
}

func isFull(body map[string]any) bool { return body["after_revision"] == nil }

var errDial = &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("no route to host")}
