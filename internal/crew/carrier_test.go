package crew

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/weside-ai/weside-cli/internal/api"
	"github.com/weside-ai/weside-cli/internal/auth"
	"github.com/weside-ai/weside-cli/internal/config"
)

func TestChangeHeartbeatRestartAndResync(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy"), session("b", "busy")))
		w.start()
		if b := w.last(); !isFull(b) || len(w.sent()) != 1 {
			t.Fatalf("a start sends %d batches, full %v", len(w.sent()), isFull(b))
		}
		w.wantKeys(w.last(), "items", "a", "b")

		w.pass(7 * time.Second)
		changed := time.Now()
		w.write(w.newDoc(session("a", "idle")))
		w.pass(15 * time.Second)
		all := w.sent()
		if len(all) != 2 || all[1].at.Sub(changed) > 15*time.Second || isFull(all[1].body) {
			t.Fatalf("batches after the change: %d", len(all))
		}
		w.wantKeys(all[1].body, "items", "a")
		w.wantKeys(all[1].body, "removed", "b")
		if all[1].body["members"] != nil || all[1].body["settings"] != nil {
			t.Error("unchanged members or settings were sent again")
		}

		w.pass(10 * time.Minute)
		all = w.sent()
		for i, b := range all[2:] {
			w.wantKeys(b.body, "items")
			w.wantKeys(b.body, "removed")
			if gap := b.at.Sub(all[i+1].at); gap != time.Minute {
				t.Errorf("heartbeat after %v, want a minute", gap)
			}
		}
		if len(all) < 11 {
			t.Errorf("%d batches in ten quiet minutes", len(all))
		}

		w.stop()
		w.start()
		if !isFull(w.last()) {
			t.Error("a restart does not send the full state")
		}

		w.with(func() { w.rev = 0 }) // as after a move there and back
		w.write(w.newDoc(session("a", "blocked"), session("c", "busy")))
		w.pass(31 * time.Second)
		if !isFull(w.last()) {
			t.Fatal("crew-resync-required is not answered with the full state")
		}
		w.wantKeys(w.last(), "items", "a", "c")
	})
}

func TestChangesNeverComeFasterThanTheLimit(t *testing.T) {
	inWorld(t, func(w *world) {
		w.start()
		for i := range 60 {
			w.write(w.newDoc(session("a", strings.Repeat("x", i+1))))
			w.pass(2 * time.Second)
		}
		all := w.sent()
		for i := range all[1:] {
			if gap := all[i+1].at.Sub(all[i].at); gap < 15*time.Second {
				t.Errorf("two batches within %v", gap)
			}
		}
		if len(all) < 8 {
			t.Errorf("%d batches in two busy minutes", len(all))
		}
	})
}

// A source that was not read says nothing about its items, and a lost answer
// neither loses nor doubles a change.
func TestUnreadSourceRemovesNothing(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy"), session("b", "busy")))
		w.start()
		d := w.newDoc()
		d["sources"].(map[string]any)["claude"] = map[string]any{"collected_at": nil, "every_s": 60, "read": false, "gap": "failed"}
		w.write(d)
		w.pass(15 * time.Second)
		w.wantKeys(w.last(), "removed")
		if len(w.items) != 2 {
			t.Errorf("weside holds %d items, want 2", len(w.items))
		}
		w.write(w.newDoc(session("a", "busy")))
		w.pass(15 * time.Second)
		w.wantKeys(w.last(), "removed", "b")
	})
}

func TestLostAnswer(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		lose := true
		w.with(func() {
			w.intercept = func(r *http.Request, body map[string]any) *http.Response {
				if r.Method == http.MethodPost && lose {
					lose = false
					_ = w.store(body)
					return problem(502, "bad-gateway", nil)
				}
				return nil
			}
		})
		w.write(w.newDoc(session("a", "idle"), session("b", "busy")))
		w.pass(2 * time.Minute)
		if len(w.items) != 2 || w.items["session/a"]["facts"].(map[string]any)["state"] != "idle" {
			t.Errorf("weside holds %v", w.items)
		}
		if b := w.boardFile(); !b.Reachable || b.Reason != nil {
			t.Errorf("reachable %v, reason %v", b.Reachable, b.Reason)
		}
	})
}

// AC 9.
func TestADayWithRunningTokens(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		for range 24 {
			w.pass(time.Hour)
		}
		if w.renewals < 24 {
			t.Fatalf("%d renewals in a day of one-hour tokens", w.renewals)
		}
		all := w.sent()
		if late := time.Since(all[len(all)-1].at); late > time.Minute {
			t.Errorf("the last batch is %v old", late)
		}
		for i := range all[1:] {
			if gap := all[i+1].at.Sub(all[i].at); gap > 70*time.Second {
				t.Errorf("a gap of %v at a renewal", gap)
			}
		}

		// Every way out of the process, with the errors that carry a request.
		w.with(func() { w.netErr = errDial })
		w.pass(time.Hour)
		w.with(func() {
			w.netErr = nil
			w.authFail = func() (*http.Response, error) { return reply(400, map[string]any{"error": "invalid_grant"}), nil }
		})
		w.pass(2 * time.Hour)
		if r := w.boardFile().Reason; r == nil || r.Code != ReasonLogin {
			t.Fatalf("reason = %v", r)
		}
		var found []string
		w.must(filepath.WalkDir(w.opts.StateDir, func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				data, _ := os.ReadFile(path) //nolint:gosec // the test's own folder
				found = append(found, string(data))
			}
			return err
		}))
		for _, text := range slices.Concat(found, w.logged, os.Args) {
			for _, secret := range []string{"SECRET.", "refresh-", "SERVER-SENTENCE"} {
				if strings.Contains(text, secret) {
					t.Errorf("%q stands in %.200q", secret, text)
				}
			}
		}
	})
}

// AC 10, the answers no retry repairs.
func TestFinalAnswers(t *testing.T) {
	every := func(resp func() *http.Response) func(*world) {
		return func(w *world) {
			w.intercept = func(*http.Request, map[string]any) *http.Response { return resp() }
		}
	}
	tests := []struct {
		name, code string
		set        func(*world)
	}{
		{"the login was revoked, seen at the renewal", ReasonLogin, func(w *world) {
			w.authFail = func() (*http.Response, error) { return reply(400, map[string]any{"error": "invalid_grant"}), nil }
			w.issued = append(w.issued, "SECRET.e30.sig")
		}},
		{"the login is rejected even when renewed", ReasonLogin, every(func() *http.Response { return problem(401, "not-authenticated", nil) })},
		{"a second factor", ReasonSecondFactor, every(func() *http.Response { return problem(403, "mfa-client-unsupported", nil) })},
		{"no such circle", ReasonNoCircle, every(func() *http.Response { return problem(404, "circle-not-found", nil) })},
		{"the default circle", ReasonNoCircle, every(func() *http.Response { return problem(409, "crew-default-circle", nil) })},
		{"another machine's board", ReasonOtherMachine, func(w *world) {
			w.owner, w.movedAt = otherID, "2000-01-01T00:00:00+00:00"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.write(w.newDoc(session("a", "busy")))
				w.start()
				w.with(func() { tt.set(w) })
				w.pass(5 * time.Minute)
				b := w.boardFile()
				if b.Reachable || b.Reason == nil || b.Reason.Code != tt.code {
					t.Fatalf("reachable %v, reason %+v, want %s", b.Reachable, b.Reason, tt.code)
				}
				if b.State == nil {
					t.Error("the last good state is gone")
				}
				quiet, renewals := w.requested(), w.renewals
				w.write(w.newDoc(session("a", "idle")))
				w.pass(time.Hour)
				if n := w.requested() - quiet; n != 0 || w.renewals != renewals {
					t.Errorf("%d requests and %d renewals after a final answer", n, w.renewals-renewals)
				}
				if n := w.logs(b.Reason.Text); n != 1 {
					t.Errorf("the reason was said %d times: %q", n, w.logged)
				}

				if tt.code == ReasonOtherMachine {
					if !strings.Contains(b.Reason.Text, "since 2000-01-01 00:00 UTC") || !strings.Contains(b.Reason.Text, "weside crew move 41") ||
						deref(b.Reason.MovedAt) != "2000-01-01T00:00:00+00:00" {
						t.Errorf("reason = %+v", b.Reason)
					}
					w.login() // a login does not move a board
					w.pass(time.Minute)
					if n := w.requested() - quiet; n != 0 {
						t.Errorf("%d requests to another machine's board after a login", n)
					}
					return
				}
				w.with(func() { w.intercept, w.authFail = nil, nil })
				w.login()
				w.pass(20 * time.Second)
				if b := w.boardFile(); !b.Reachable || b.Reason != nil {
					t.Errorf("after a new login: reachable %v, reason %+v", b.Reachable, b.Reason)
				}
				if w.items["session/a"]["facts"].(map[string]any)["state"] != "idle" {
					t.Error("the change made during the silence did not arrive")
				}
			})
		})
	}
}

// A login saved while the old one is being refused is not overlooked.
func TestLoginDuringTheRefusalIsTaken(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		refused := 0
		connect := w.opts.Connect
		w.opts.Connect = func() (*api.Client, error) {
			client, err := connect()
			if err != nil {
				refused++
				if refused == 1 {
					w.with(func() { w.authFail = nil })
					w.login()
				}
			}
			return client, err
		}
		w.start()
		w.with(func() {
			w.authFail = func() (*http.Response, error) { return reply(400, map[string]any{"error": "invalid_grant"}), nil }
		})
		w.pass(2 * time.Hour)
		if b := w.boardFile(); refused != 1 || !b.Reachable || b.Reason != nil {
			t.Errorf("%d refusals, reachable %v, reason %+v", refused, b.Reachable, b.Reason)
		}
	})
}

type timeoutError struct{ error }

func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

// AC 10, what goes by itself, also while the token is renewed.
func TestPassingTroubleIsRetried(t *testing.T) {
	status := func(code int) func(*world) {
		return func(w *world) {
			w.intercept = func(*http.Request, map[string]any) *http.Response { return problem(code, "trouble", nil) }
		}
	}
	renewal := func(resp *http.Response, err error) func(*world) {
		return func(w *world) {
			w.authFail = func() (*http.Response, error) {
				if resp != nil {
					return reply(resp.StatusCode, map[string]any{}), nil
				}
				return nil, err
			}
			w.issued = append(w.issued, "SECRET.e30.sig") // what is stored holds no more
		}
	}
	tests := []struct {
		name, code string
		set        func(*world)
	}{
		{"no network", ReasonNetwork, func(w *world) { w.netErr = errDial }},
		{"no answer", ReasonNoAnswer, func(w *world) { w.netErr = timeoutError{errors.New("late")} }},
		{"429", ReasonServer, status(429)},
		{"503", ReasonServer, status(503)},
		{"a 404 of a server without the route", ReasonServer, status(404)},
		{"no network at the renewal", ReasonNetwork, renewal(nil, errDial)},
		{"503 at the renewal", ReasonServer, renewal(reply(503, nil), nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.write(w.newDoc(session("a", "busy")))
				w.start()
				w.pass(2 * time.Minute)
				var tries []time.Time
				w.with(func() { tt.set(w) })
				prev := w.requested() + w.renewals
				for range 3600 {
					w.pass(time.Second)
					if n := w.requested() + w.renewals; n != prev {
						tries, prev = append(tries, time.Now()), n
					}
				}
				var longest time.Duration
				for i := range tries[1:] {
					longest = max(longest, tries[i+1].Sub(tries[i]))
				}
				if longest > 5*time.Minute+time.Second || longest < 2*time.Minute {
					t.Errorf("the longest pause is %v", longest)
				}
				if len(tries) > 60 {
					t.Errorf("%d tries in an hour", len(tries))
				}
				b := w.boardFile()
				if b.Reachable || b.Reason == nil || b.Reason.Code != tt.code {
					t.Fatalf("reachable %v, reason %+v, want %s", b.Reachable, b.Reason, tt.code)
				}
				w.write(w.newDoc(session("a", "idle")))
				w.with(func() {
					w.intercept, w.netErr, w.authFail = nil, nil, nil
				})
				w.pass(6 * time.Minute)
				if b := w.boardFile(); !b.Reachable || b.Reason != nil {
					t.Errorf("afterwards: reachable %v, reason %+v", b.Reachable, b.Reason)
				}
				if w.items["session/a"]["facts"].(map[string]any)["state"] != "idle" {
					t.Error("the newest state did not arrive")
				}
			})
		})
	}
}

func TestRetryAfterIsKept(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.with(func() {
			w.intercept = func(*http.Request, map[string]any) *http.Response {
				resp := problem(429, "rate-limited", nil)
				resp.Header.Set("Retry-After", "120")
				return resp
			}
		})
		w.start()
		n := w.requested()
		w.pass(119 * time.Second)
		if w.requested() != n {
			t.Error("asked again before Retry-After was over")
		}
		w.pass(3 * time.Second)
		if w.requested() == n {
			t.Error("not asked again after Retry-After")
		}
	})
}

// AC 19.
func TestSilentStreamIsReplaced(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		count := func() (n int) {
			w.with(func() {
				for _, r := range w.requests {
					if strings.HasSuffix(r, "/stream") {
						n++
					}
				}
			})
			return n
		}
		w.with(func() { w.mute = true })
		w.pass(40 * time.Second)
		if count() != 1 {
			t.Fatalf("%d streams before the time was over", count())
		}
		w.with(func() { w.mute = false })
		w.pass(3 * time.Second) // the next heartbeat is due later than the watchdog
		w.with(func() { w.mute = true })
		w.pass(75 * time.Second)
		if n := count(); n < 2 || w.streams != 1 {
			t.Errorf("%d streams opened, %d open", n, w.streams)
		}
	})
}

// AC 20: the file is there before the receipt goes out.
func TestEntryIsWrittenBeforeItsReceipt(t *testing.T) {
	for name, target := range map[string]any{"with a target": map[string]any{"kind": "question", "key": "q"}, "without one": nil} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.write(w.newDoc(question("q", "open", "")))
				w.with(func() {
					w.movedAt = "2000-01-01T00:00:00Z"
					w.intercept = func(_ *http.Request, body map[string]any) *http.Response {
						receipts, _ := body["receipts"].([]any)
						if len(receipts) > 0 && !exists(w.files.entry(entryA)) {
							t.Error("a receipt went out before its entry was written")
						}
						return nil
					}
				})
				w.start()
				w.pass(20 * time.Second)
				arrived := time.Now()
				e := entry(entryA)
				if target == nil {
					delete(e, "target")
					delete(e, "text")
				}
				w.with(func() { w.entries = append(w.entries, e) })
				w.pass(17 * time.Second)
				if len(w.entries) != 0 {
					t.Fatal("no receipt within 15 seconds")
				}
				all := w.sent()
				if late := all[len(all)-1].at.Sub(arrived); late > 16*time.Second {
					t.Errorf("the receipt came after %v", late)
				}

				data, err := os.ReadFile(w.files.entry(entryA))
				w.must(err)
				for _, want := range []string{`"document_id":"machine-one"`, `"moved_at":"2000-01-01T00:00:00Z"`, `"text":null`, `"target":` + mustJSON(target)} {
					if !strings.Contains(string(data), want) {
						t.Errorf("the entry file lacks %s: %s", want, data)
					}
				}
				if info, err := os.Stat(w.files.entry(entryA)); err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("mode %v, %v", info.Mode(), err)
				}

				// Delivered again: nothing is written twice, the receipt goes again.
				before := markOf(w.files.entry(entryA))
				w.with(func() { w.entries = append(w.entries, e) })
				w.stop()
				w.start()
				w.pass(20 * time.Second)
				if !markOf(w.files.entry(entryA)).same(before) || len(w.entries) != 0 {
					t.Errorf("a repeated delivery: rewritten or without a receipt (%d wait)", len(w.entries))
				}
			})
		})
	}
}

// AC 20: what could not be written gets no receipt.
func TestNoReceiptForAnEntryThatIsNotWritten(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.must(os.WriteFile(w.files.entries()+"x", nil, 0o600))
		w.start()
		w.must(os.Symlink(w.files.entries()+"x", w.files.entries())) // a folder no file can be made in
		w.with(func() { w.entries = append(w.entries, entry(entryA)) })
		w.pass(time.Minute)
		select {
		case err := <-w.done:
			if err == nil || !strings.Contains(err.Error(), "entr") {
				t.Errorf("Run() = %v, want the write error", err)
			}
			w.cancel = nil
		default:
			t.Error("the carrier goes on without the entry")
		}
		if len(w.entries) != 1 {
			t.Error("a receipt went out for an entry that is not on disk")
		}
	})
}

// AC 20: a result goes out until weside has confirmed it, across a restart.
func TestResultGoesOutUntilItIsConfirmed(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(question("q", "open", "")))
		w.start()
		w.with(func() { w.entries = append(w.entries, entry(entryA)) })
		w.pass(20 * time.Second)
		tried := 0
		w.with(func() {
			w.intercept = func(_ *http.Request, body map[string]any) *http.Response {
				if results, _ := body["results"].([]any); len(results) > 0 {
					tried++
					if tried < 3 {
						return problem(503, "service-unavailable", nil)
					}
				}
				return nil
			}
		})
		w.must(os.WriteFile(w.files.result(entryA), []byte(`{"result":"applied","at":"2000-01-01T00:01:00Z","detail":null}`), 0o600))
		w.pass(16 * time.Second)
		if tried != 1 || !exists(w.files.result(entryA)) {
			t.Fatalf("%d tries, file there %v", tried, exists(w.files.result(entryA)))
		}
		w.stop()
		w.start()
		w.pass(time.Minute)
		if w.results[entryA] != "applied" {
			t.Fatalf("results = %v after %d tries", w.results, tried)
		}
		if exists(w.files.result(entryA)) || exists(w.files.entry(entryA)) {
			t.Error("the files of a confirmed result are still there")
		}
		// A repeat that was on its way is not applied a second time.
		w.with(func() { w.entries = append(w.entries, entry(entryA)) })
		w.pass(time.Minute)
		if exists(w.files.entry(entryA)) {
			t.Error("a finished entry was written again")
		}
	})
}

func TestRefusedResultHoldsNothingElseBack(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.with(func() {
			w.intercept = func(_ *http.Request, body map[string]any) *http.Response {
				if results, _ := body["results"].([]any); len(results) > 0 {
					return problem(422, "validation-error", map[string]any{"place": "results[0]", "field": "at"})
				}
				return nil
			}
		})
		w.must(os.MkdirAll(w.files.entries(), 0o700))
		w.must(os.WriteFile(w.files.result(entryA), []byte(`{"result":"applied","at":"yesterday"}`), 0o600))
		w.write(w.newDoc(session("a", "idle")))
		w.pass(50 * time.Second)
		if w.items["session/a"]["facts"].(map[string]any)["state"] != "idle" {
			t.Error("a refused result keeps the board from being sent")
		}
		if w.logs(`place "results[0]", field "at"`) != 1 {
			t.Errorf("log = %q", w.logged)
		}
	})
}

// AC 21.
func TestLeavesOutWhatWesideDoesNotTake(t *testing.T) {
	inWorld(t, func(w *world) {
		load := map[string]any{
			"kind": "load", "key": "l", "source": "claude", "written_at": "2000-01-01T00:00:00Z",
			"facts": map[string]any{"cpu": 1}, "text": map[string]any{},
		}
		s := session("a", "busy")
		s["facts"].(map[string]any)["mood"] = "calm"
		s["origin"] = "machine" // weside sets it, the machine never sends it
		d := w.newDoc(s, load)
		d["members"] = []any{map[string]any{"key": "ada", "name": "Ada", "may": "merge"}}
		w.write(d)
		w.start()
		w.wantKeys(w.last(), "items", "a")
		if len(w.items) != 1 {
			t.Fatalf("weside holds %d items, want the rest of the document", len(w.items))
		}
		w.pass(5 * time.Minute)
		for _, name := range []string{"load", "session.facts.mood", "members.may"} {
			if n := w.logs("take " + name + " yet"); n != 1 {
				t.Errorf("%s was named %d times in the log", name, n)
			}
		}

		learned := time.Now()
		w.with(func() {
			w.accepts["accepts_version"] = "v2"
			kinds := w.accepts["kinds"].(map[string]any)
			kinds["load"] = map[string]any{"facts": []string{"cpu"}, "text": []string{}}
			kinds["session"].(map[string]any)["facts"] = []string{"name", "state", "mood"}
			w.accepts["nested"].(map[string]any)["members"] = []string{"key", "name", "may"}
		})
		before := len(w.sent())
		w.pass(31 * time.Second) // the next heartbeat, and then 15 seconds
		all := w.sent()
		if len(all) != before+1 {
			t.Fatalf("%d batches after weside learned more at %v", len(all)-before, learned)
		}
		w.wantKeys(all[before].body, "items", "a", "l")
		if !strings.Contains(mustJSON(all[before].body["members"]), "merge") {
			t.Error("the member's new field was not sent")
		}
	})
}

// takeLoad makes weside name the load as accepted, under the version given.
func (w *world) takeLoad(version string) {
	w.with(func() {
		w.accepts["accepts_version"] = version
		w.accepts["batch"] = append(slices.Clone(w.accepts["batch"].([]string)), "load")
		nested := w.accepts["nested"].(map[string]any)
		nested["load"] = []string{"value", "bound_by", "machine", "accounts"}
		nested["load.accounts.items.windows"] = []string{"hours", "used_percent"}
	})
}

// withLoad puts a measurement into d whose load is value.
func withLoad(d doc, value float64) doc {
	d["load"] = map[string]any{
		"value": value, "bound_by": "machine", "machine": map[string]any{"ratio": value},
		"accounts": map[string]any{"ratio": 0.1, "items": []any{
			map[string]any{"number": 1, "windows": []any{map[string]any{"hours": 5, "used_percent": 20, "colour": "red"}}},
		}},
	}
	sources := d["sources"].(map[string]any)
	sources["load_machine"] = map[string]any{"collected_at": stamp(time.Now()), "every_s": 120, "read": true, "gap": nil}
	sources["load_accounts"] = map[string]any{"collected_at": stamp(time.Now()), "every_s": 600, "read": true, "gap": nil}
	return d
}

func loadValue(body map[string]any) any {
	load, _ := body["load"].(map[string]any)
	return load["value"]
}

func (w *world) stateOfA() any {
	facts, _ := w.items["session/a"]["facts"].(map[string]any)
	return facts["state"]
}

// The load goes with batches that go anyway, and its change makes none.
func TestLoadCausesNoRequest(t *testing.T) {
	inWorld(t, func(w *world) {
		w.takeLoad("v1")
		w.write(withLoad(w.newDoc(session("a", "busy")), 0))
		w.start()
		if load := mustJSON(w.last()["load"]); !strings.Contains(load, `"used_percent":20`) || strings.Contains(load, "colour") {
			t.Errorf("the full batch carries %s", load)
		}
		for i := range 30 {
			d := withLoad(w.newDoc(session("a", "busy")), float64(i+1))
			if i%2 == 1 { // a part that comes and goes is no news either
				d["sources"].(map[string]any)["load_accounts"].(map[string]any)["gap"] = "warming_up"
			}
			w.write(d)
			w.pass(20 * time.Second)
		}
		all := w.sent()
		if len(all) != 11 {
			t.Errorf("%d batches in ten minutes in which only the load changed, want 11", len(all))
		}
		for i, b := range all[1:] {
			if got := loadValue(b.body); got != float64(3*(i+1)) || b.body["sources"].(map[string]any)["load_machine"] == nil {
				t.Errorf("heartbeat %d carries the load %v, want the newest, %d", i+1, got, 3*(i+1))
			}
		}

		d := w.newDoc(session("a", "busy"))
		w.write(d) // says nothing of a load
		w.pass(time.Minute)
		if _, named := w.last()["load"]; named || w.load == nil {
			t.Error("a missing load was sent as null")
		}
		d["load"] = nil // the crew measures none any more
		w.write(d)
		w.pass(time.Minute)
		if load, named := w.last()["load"]; !named || load != nil || w.load != nil {
			t.Error("a load of null was taken for a missing one")
		}
	})
}

// A refused document is not sent again because the load beside it changed.
func TestLoadSendsNoRefusedDocument(t *testing.T) {
	inWorld(t, func(w *world) {
		w.takeLoad("v1")
		odd := 0
		w.with(func() {
			w.intercept = func(_ *http.Request, body map[string]any) *http.Response {
				if strings.Contains(mustJSON(body["items"]), "odd") {
					odd++
					return problem(422, "validation-error", map[string]any{"place": "items[0]", "field": "facts.state"})
				}
				return nil
			}
		})
		w.write(withLoad(w.newDoc(session("a", "odd")), 0))
		w.start()
		for i := range 10 {
			w.write(withLoad(w.newDoc(session("a", "odd")), float64(i+1)))
			w.pass(time.Minute)
		}
		if odd != 1 {
			t.Errorf("the refused document went out %d times", odd)
		}
	})
}

// A server that does not name the load gets neither it nor its sources.
func TestLoadWaitsUntilWesideNamesIt(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(withLoad(w.newDoc(session("a", "busy")), 1))
		w.start()
		w.write(withLoad(w.newDoc(session("a", "idle")), 2))
		w.pass(5 * time.Minute)
		for _, b := range w.sent() {
			if _, named := b.body["load"]; named || strings.Contains(mustJSON(b.body["sources"]), "load_") {
				t.Fatalf("sent %s", mustJSON(b.body))
			}
		}
		if w.stateOfA() != "idle" || w.logs("take batch.load yet") != 1 {
			t.Errorf("weside holds %v, log = %q", w.items, w.logged)
		}
		w.takeLoad("v2")
		w.pass(75 * time.Second) // the stream's heartbeat, then ours
		if loadValue(w.last()) != 2.0 {
			t.Errorf("the load did not come once weside named it: %v", w.load)
		}
	})
}

// A refused load is held back alone: the board arrives, and weside hears that
// the load was not read, never that there is none.
func TestRefusedLoadHoldsNothingElseBack(t *testing.T) {
	for _, tt := range []struct {
		name, field string
		atStart     bool
	}{
		{"in a delta", "load.machine.ratio", false},
		{"in the first full batch", "load.accounts.items.windows.used_percent", true},
		{"for one of its sources", "sources.load_accounts.every_s", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.takeLoad("v1")
				tried, broken := 0, true
				w.with(func() {
					w.intercept = func(_ *http.Request, body map[string]any) *http.Response {
						if loadValue(body) != 9.0 || !broken {
							return nil
						}
						tried++
						return problem(422, "validation-error", map[string]any{"place": nil, "field": tt.field})
					}
				})
				if !tt.atStart {
					w.write(withLoad(w.newDoc(session("a", "busy")), 1))
					w.start()
				}
				w.write(withLoad(w.newDoc(session("a", "idle")), 9))
				if tt.atStart {
					w.start()
				}
				unread := func(when string) {
					t.Helper()
					body := w.last()
					load, _ := body["load"].(map[string]any)
					if machine, named := load["machine"]; !named || machine != nil || load["accounts"] != nil || load["value"] != nil {
						t.Errorf("%s: the load is %v, want one with two null parts", when, body["load"])
					}
					for name, every := range map[string]float64{"load_machine": 120, "load_accounts": 600} {
						source, _ := body["sources"].(map[string]any)[name].(map[string]any)
						if source["read"] != false || source["gap"] != "failed" || source["every_s"] != every {
							t.Errorf("%s: %s = %v", when, name, source)
						}
					}
				}
				w.pass(31 * time.Second)
				if w.stateOfA() != "idle" {
					t.Fatal("a refused load keeps the board from being sent")
				}
				unread("after the refusal")
				if b := w.boardFile(); b.Reason != nil {
					t.Errorf("reason = %+v, but the document is not refused", b.Reason)
				}

				w.with(func() { w.rev = 0 }) // the next one has to be full
				w.write(withLoad(w.newDoc(session("a", "blocked")), 9))
				w.pass(31 * time.Second)
				if !isFull(w.last()) || w.stateOfA() != "blocked" {
					t.Fatal("no full state while the load is held back")
				}
				unread("in a full batch")

				w.pass(8 * time.Minute)
				if tried != 1 {
					t.Errorf("the refused load went out %d times within ten minutes", tried)
				}
				w.pass(3 * time.Minute)
				if tried != 2 {
					t.Errorf("tried %d times after ten minutes, want one more", tried)
				}
				w.with(func() { broken = false })
				w.pass(12 * time.Minute)
				if loadValue(w.last()) != 9.0 {
					t.Error("the load does not come back")
				}
			})
		})
	}
}

// During a rollout an older weside may refuse any load although the newer one
// named it. The load comes back without another version being named.
func TestLoadRefusedInEveryForm(t *testing.T) {
	inWorld(t, func(w *world) {
		w.takeLoad("v1")
		older, tried, asked := true, 0, 0
		w.with(func() {
			w.intercept = func(r *http.Request, body map[string]any) *http.Response {
				if r.URL.Path == "/api/v2/crew" {
					asked++
					if asked == 2 { // a failure of this question disturbs nothing
						return problem(502, "bad-gateway", nil)
					}
				}
				if _, named := body["load"]; !named || !older {
					return nil
				}
				tried++
				return problem(422, "validation-error", map[string]any{"place": nil, "field": "load"})
			}
		})
		w.write(withLoad(w.newDoc(session("a", "busy")), 1))
		w.start()
		w.pass(50 * time.Second)
		if w.stateOfA() != "busy" || tried != 2 {
			t.Fatalf("after %d tries with a load weside holds %v", tried, w.items)
		}
		if strings.Contains(mustJSON(w.last()["sources"]), "load_") {
			t.Error("the load's sources went without it")
		}
		w.with(func() { older = false })
		w.pass(9 * time.Minute)
		if asked != 1 || w.load != nil {
			t.Errorf("asked %d times, load %v, before the pause was over", asked, w.load)
		}
		w.pass(3 * time.Minute)
		if b := w.boardFile(); asked != 2 || !b.Reachable {
			t.Errorf("asked %d times, reason %+v", asked, b.Reason)
		}
		w.pass(11 * time.Minute)
		if asked != 3 || loadValue(w.last()) != 1.0 {
			t.Errorf("asked %d times, the load is %v", asked, w.load)
		}
	})
}

// During a rollout the stream and the answer can come from two versions.
func TestAcceptsIsAskedAgainWhileTheVersionsDiffer(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		asked := 0
		w.with(func() {
			old := map[string]any{"accepts_version": "v1", "kinds": w.accepts["kinds"], "batch": w.accepts["batch"], "nested": w.accepts["nested"]}
			w.accepts = map[string]any{"accepts_version": "v2", "kinds": w.accepts["kinds"], "batch": w.accepts["batch"], "nested": w.accepts["nested"]}
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if r.URL.Path == "/api/v2/crew" {
					asked++
					if asked < 3 {
						return reply(200, map[string]any{"accepts": old})
					}
				}
				return nil
			}
		})
		w.pass(10 * time.Minute)
		if asked != 3 {
			t.Errorf("asked %d times, want 3: at once, then each minute until the versions agree", asked)
		}
	})
}

// AC 21: a batch weside refuses for its content.
func TestRefusedContentIsToldAndWaitsForAChange(t *testing.T) {
	for name, atStart := range map[string]bool{"a delta": false, "the first full batch": true} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.with(func() {
					w.intercept = func(_ *http.Request, body map[string]any) *http.Response {
						for i, it := range objects(body["items"]) {
							if it["facts"].(map[string]any)["state"] == "odd" {
								w.batches = append(w.batches, sentBatch{time.Now(), body})
								return problem(422, "validation-error", map[string]any{"place": "items[" + string(rune('0'+i)) + "]", "field": "facts.state"})
							}
						}
						return nil
					}
				})
				if !atStart {
					w.write(w.newDoc(session("a", "busy"), session("b", "busy")))
					w.start()
				}
				w.write(w.newDoc(session("a", "idle"), session("b", "odd")))
				if atStart {
					w.start()
				}
				w.pass(40 * time.Second)
				refused, _ := w.refused.(map[string]any)
				if refused["place"] != "items[1]" || refused["field"] != "facts.state" {
					t.Fatalf("weside was told %v", w.refused)
				}
				before := len(w.items)
				w.pass(10 * time.Minute)
				odd := 0
				for _, b := range w.sent() {
					if strings.Contains(mustJSON(b.body["items"]), "odd") {
						odd++
					}
				}
				if odd != 1 || len(w.items) != before {
					t.Errorf("the refused document went out %d times", odd)
				}
				if b := w.boardFile(); !b.Reachable || b.Reason == nil || b.Reason.Code != ReasonRefused {
					t.Errorf("reachable %v, reason %+v", b.Reachable, b.Reason)
				}
				if w.logs(`place "items[1]", field "facts.state"`) != 1 {
					t.Errorf("log = %q", w.logged)
				}

				w.write(w.newDoc(session("a", "idle")))
				w.pass(31 * time.Second)
				if len(w.items) != 1 || w.items["session/a"]["facts"].(map[string]any)["state"] != "idle" {
					t.Errorf("after a change weside holds %v", w.items)
				}
				if w.refused != nil || w.boardFile().Reason != nil {
					t.Error("the refusal still stands")
				}
			})
		})
	}
}

// AC 24: the machine that lost the board.
func TestOldMachineAppliesNothingAfterAMove(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(question("q", "open", "")))
		w.start()
		w.with(func() { w.entries = append(w.entries, entry(entryA), entry(entryB)) })
		w.pass(20 * time.Second)
		if !exists(w.files.entry(entryA)) || !exists(w.files.entry(entryB)) {
			t.Fatal("the entries did not arrive")
		}
		w.must(os.WriteFile(w.files.result(entryB), []byte(`{"result":"applied","at":"2000-01-01T00:00:10Z"}`), 0o600))
		w.with(func() { w.owner, w.rev, w.movedAt = otherID, 0, "2000-01-01T00:00:20+00:00" })
		w.pass(3 * time.Second)

		if exists(w.files.entry(entryA)) || !exists(w.files.stoppedEntry(entryA)) {
			t.Error("an entry without a result can still be applied")
		}
		if w.logs("another machine since") != 1 {
			t.Errorf("log = %q", w.logged)
		}
		n := w.requested()
		w.pass(3 * time.Hour)
		if w.requested() != n {
			t.Error("the old machine goes on asking")
		}

		// The board comes back under a new time: the stopped entry stays stopped.
		w.with(func() { w.owner, w.movedAt = ourID, "2000-01-01T04:00:00Z" })
		w.must(WriteID(w.opts.IDFile, ourID))
		w.pass(20 * time.Second)
		if exists(w.files.entry(entryA)) || !isFull(w.sent()[len(w.sent())-1].body) && w.rev == 0 {
			t.Error("a stopped entry came back")
		}
		if b := w.boardFile(); !b.Reachable || b.Reason != nil {
			t.Errorf("after the move back: %+v", b.Reason)
		}
	})
}

// What a move meets where a message lies: a file cut short, one that cannot be
// read for a while, and one whose id is in stopped/ already.
func TestAMoveKeepsNoTextWhateverLiesThere(t *testing.T) {
	const marker = "QUOKKA-7319"
	for name, disturb := range map[string]func(w *world) (repair func()){
		"cut short": func(w *world) func() {
			w.must(ReplaceFile(w.files.entry(entryA), []byte(`{"text":"`+marker+`","kind":"mess`), false))
			return nil
		},
		"unreadable": func(w *world) func() {
			w.must(os.Chmod(w.files.entry(entryA), 0))
			return func() { w.must(os.Chmod(w.files.entry(entryA), 0o600)) }
		},
		"stopped halfway": func(w *world) func() {
			w.must(ReplaceFile(w.files.stoppedEntry(entryA), []byte(`{"entry_id":"`+entryA+`"}`), false))
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "unreadable" && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("no such file there")
			}
			inWorld(t, func(w *world) {
				w.write(w.newDoc(question("q", "open", "")))
				w.start()
				message := entry(entryA)
				message["kind"], message["text"] = "message", marker
				w.with(func() { w.entries = append(w.entries, message, entry(entryB)) })
				w.pass(20 * time.Second)
				repair := disturb(w)
				w.with(func() { w.owner, w.rev, w.movedAt = otherID, 0, "2000-01-01T00:00:20+00:00" })
				w.pass(3 * time.Second)
				if !exists(w.files.stoppedEntry(entryB)) {
					t.Error("the other entry can still be applied")
				}
				if b := w.boardFile(); b.Reason == nil || b.Reason.Code != ReasonOtherMachine {
					t.Errorf("reason %+v", b.Reason)
				}
				if repair != nil {
					if !exists(w.files.entry(entryA)) || exists(w.files.stoppedEntry(entryA)) {
						t.Error("the unread entry was moved")
					}
					repair()
					w.pass(3 * time.Second)
				}
				kept, err := os.ReadFile(w.files.stoppedEntry(entryA))
				if want := `{"entry_id":"` + entryA + `"}`; err != nil || string(kept) != want {
					t.Errorf("kept %s, %v", kept, err)
				}
				if exists(w.files.entry(entryA)) || len(w.holding(marker)) != 0 {
					t.Errorf("the entry is there: %v; the text is in %v", exists(w.files.entry(entryA)), w.holding(marker))
				}
			})
		})
	}
}

// AC 24: the refusal alone is enough, with no look at the board in between.
func TestRefusalOfABatchStopsTheEntries(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(question("q", "open", "")))
		w.start()
		w.with(func() { w.entries = append(w.entries, entry(entryA)) })
		w.pass(20 * time.Second)
		w.with(func() {
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if r.Method == http.MethodGet {
					return problem(503, "service-unavailable", nil)
				}
				return problem(409, "crew-other-machine", map[string]any{"moved_at": nil})
			}
		})
		w.write(w.newDoc(question("q", "withdrawn", "2000-01-01T00:00:20Z")))
		w.pass(16 * time.Second)
		if exists(w.files.entry(entryA)) || !exists(w.files.stoppedEntry(entryA)) {
			t.Error("an entry can still be applied after the refusal")
		}
	})
}

// AC 24: a frame of a stream that was closed by the refusal is not written.
func TestNothingOfAClosedStreamIsWritten(t *testing.T) {
	inWorld(t, func(w *world) {
		w.must(os.MkdirAll(w.files.dir, 0o700))
		c := &carrier{opts: &w.opts, files: w.files, id: ourID, receipts: map[string]bool{}, told: map[string]bool{}}
		old := &stream{cancel: func(error) {}, closed: make(chan struct{})}
		c.stream = old
		w.must(c.halt(&Reason{Code: ReasonOtherMachine, Text: "moved"}))
		w.must(c.handle(t.Context(), event{from: old, name: "entry", data: []byte(mustJSON(entry(entryA)))}))
		if exists(w.files.entry(entryA)) || len(c.receipts) != 0 {
			t.Error("an entry was taken after the refusal")
		}
	})
}

// AC 24: the machine the board was moved to.
func TestMovedHereSendsTheFullStateWithoutARestart(t *testing.T) {
	inWorld(t, func(w *world) {
		w.with(func() {
			w.owner, w.rev = otherID, 7
			w.sources["board"] = map[string]any{"collected_at": "2000-01-01T00:00:00Z", "read": true}
			for _, q := range []string{"answered-here", "open"} {
				w.items["question/"+q] = question(q, "open", "")
			}
		})
		w.must(os.MkdirAll(w.files.entries(), 0o700))
		w.must(os.WriteFile(w.files.entry(entryA), []byte(`{"entry_id":"`+entryA+`","document_id":"lost-machine","moved_at":null}`), 0o600))
		w.must(os.WriteFile(w.files.result(entryA), []byte(`{"result":"applied","at":"2000-01-01T00:00:00Z"}`), 0o600))
		w.write(w.newDoc(
			question("open", "open", ""),
			question("answered-here", "answered", "1999-12-31T10:00:00Z"),
			question("long-closed", "answered", "1999-12-01T10:00:00Z"),
			question("closed-meanwhile", "withdrawn", "2000-01-01T00:00:00Z"),
		))
		w.start()
		w.pass(time.Hour)
		if b := w.boardFile(); b.Reason == nil || b.Reason.Code != ReasonOtherMachine {
			t.Fatalf("reason = %+v", b.Reason)
		}
		n := len(w.sent())
		w.with(func() { w.owner, w.rev, w.movedAt = ourID, 0, "2000-01-01T01:00:00Z" })
		w.must(WriteID(w.opts.IDFile, ourID))
		w.pass(15 * time.Second)
		all := w.sent()
		if len(all) <= n || !isFull(all[n].body) {
			t.Fatal("no full state within 15 seconds of the move")
		}
		w.wantKeys(all[n].body, "items", "answered-here", "closed-meanwhile", "open")
		if exists(w.files.entry(entryA)) || exists(w.files.result(entryA)) {
			t.Error("an entry of another id is still there")
		}
		if results, _ := all[n].body["results"].([]any); len(results) != 0 {
			t.Error("a result of another id was sent")
		}
	})
}

// AC 27.
func TestEntryOfAnEarlierTimeOfTheBoardIsStopped(t *testing.T) {
	for name, moved := range map[string]bool{"moved away and back": true, "not moved": false} {
		for _, cut := range []string{"down", "cut off"} {
			t.Run(name+", "+cut, func(t *testing.T) {
				inWorld(t, func(w *world) {
					w.write(w.newDoc(question("q", "open", "")))
					w.start()
					w.with(func() { w.entries = append(w.entries, entry(entryA)) })
					w.pass(20 * time.Second)
					if !exists(w.files.entry(entryA)) {
						t.Fatal("the entry did not arrive")
					}
					if cut == "down" {
						w.stop()
					} else {
						w.with(func() { w.netErr, w.mute = errDial, true })
						w.pass(2 * time.Minute)
					}
					w.with(func() {
						if moved {
							w.movedAt, w.rev = "2000-01-02T00:00:00Z", 0
						}
						w.netErr, w.mute = nil, false
						w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
							if strings.HasSuffix(r.URL.Path, "/stream") && exists(w.files.entry(entryA)) == moved {
								t.Errorf("the stream was opened while the entry could be applied: %v", exists(w.files.entry(entryA)))
							}
							return nil
						}
					})
					if cut == "down" {
						w.start()
					}
					w.pass(6 * time.Minute)
					if w.streams != 1 {
						t.Fatalf("%d streams", w.streams)
					}
					if exists(w.files.stoppedEntry(entryA)) != moved {
						t.Errorf("stopped = %v, want %v", !moved, moved)
					}
				})
			})
		}
	}
}

// AC 29.
func TestDocumentOfAnUnknownVersion(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		d := w.newDoc(session("a", "idle"))
		d["schema_version"] = 2
		w.write(d)
		w.pass(time.Second)
		n := len(w.sent())
		w.pass(time.Hour)
		if len(w.sent()) != n {
			t.Error("something was sent beside a document of an unknown version")
		}
		b := w.boardFile()
		if !b.Reachable || b.Reason == nil || b.Reason.Code != ReasonVersion || *b.Reason.Found != 2 || *b.Reason.Known != 1 {
			t.Fatalf("reachable %v, reason %+v", b.Reachable, b.Reason)
		}
		if w.logs("version 2, this CLI knows 1; update the weside CLI") != 1 {
			t.Errorf("log = %q", w.logged)
		}
		w.write(w.newDoc(session("a", "idle")))
		w.pass(3 * time.Second)
		w.wantKeys(w.last(), "items", "a")
		if w.boardFile().Reason != nil {
			t.Error("the reason still stands")
		}
	})
}

// AC 31.
func TestEndsWhenTheProgramChanged(t *testing.T) {
	inWorld(t, func(w *world) {
		w.opts.Binary = filepath.Join(t.TempDir(), "weside")
		w.must(os.WriteFile(w.opts.Binary, []byte("one"), 0o600))
		w.start()
		w.pass(time.Hour)
		if len(w.done) != 0 {
			t.Fatal("ended without a change")
		}
		w.must(ReplaceFile(w.opts.Binary, []byte("two"), false))
		w.pass(3 * time.Second)
		select {
		case err := <-w.done:
			if err != nil {
				t.Errorf("Run() = %v", err)
			}
			w.cancel = nil
		default:
			t.Error("still running after an update")
		}
	})
}

// The first batch opens the board; before it nothing is wrong.
func TestCircleWithoutABoard(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(question("open", "open", ""), question("old", "answered", "1999-12-31T00:00:00Z")))
		w.start()
		w.pass(20 * time.Second)
		w.wantKeys(w.last(), "items", "open")
		if w.streams != 1 {
			t.Errorf("%d streams after the board was opened", w.streams)
		}
	})
}

// The local board follows weside's own writes within a heartbeat.
func TestBoardFileFollowsWeside(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.pass(16 * time.Second)
		w.with(func() {
			w.items["marker/m"] = map[string]any{"kind": "marker", "key": "m", "origin": "weside", "facts": map[string]any{"red": true}}
			for i := range 5 {
				w.log = append(w.log, map[string]any{
					"kind": "marker", "key": "m", "op": "changed", "origin": "weside", "logged_at": stamp(time.Now()),
					"after": map[string]any{"red": i == 4}, "text": nil,
				})
			}
			w.log = append(w.log, map[string]any{"kind": "entry", "key": entryA, "op": "added", "logged_at": stamp(time.Now())},
				map[string]any{
					"kind": "source", "key": "sessions", "op": "changed", "origin": "weside", "logged_at": stamp(time.Now()),
					"after": map[string]any{"silent_from": stamp(time.Now().Add(-time.Hour)), "silent_until": stamp(time.Now())},
				})
		})
		w.pass(16 * time.Second)
		b := w.boardFile()
		found := false
		for _, it := range objects(b.State["items"]) {
			if it["kind"] == "entry" || it["kind"] == "source" {
				t.Errorf("a row of kind %v stands among the board's items", it["kind"])
			}
			if it["kind"] == "marker" {
				found = it["facts"].(map[string]any)["red"] == true && it["origin"] == "weside"
			}
		}
		if !found || b.cursor() != w.cursor() {
			t.Errorf("the marker is there: %v; cursor %s of %s", found, b.cursor(), w.cursor())
		}
		if len(b.Changes) != 2 || b.Changes[0]["kind"] != "session" || b.Changes[1]["kind"] != "source" {
			t.Errorf("lanes = %v", b.Changes)
		}
		if at, _ := time.Parse(time.RFC3339, deref(b.ReadAt)); time.Since(at) > 15*time.Second {
			t.Errorf("read_at is %v old", time.Since(at))
		}
		w.pass(25 * time.Hour)
		if n := len(w.boardFile().Changes); n != 0 {
			t.Errorf("%d rows older than a day", n)
		}
	})
}

func TestOneCarrierPerCircle(t *testing.T) {
	inWorld(t, func(w *world) {
		w.start()
		err := Run(t.Context(), &w.opts)
		if err == nil || !strings.Contains(err.Error(), "already runs") {
			t.Errorf("Run() = %v", err)
		}
		synctest.Wait()
	})
}

// What weside keeps because its source was not read at a full batch still goes
// once that source is read again.
func TestFullBatchRemembersWhatItCouldNotSee(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy"), session("b", "busy")))
		w.start()
		w.stop()
		d := w.newDoc()
		d["sources"].(map[string]any)["claude"] = map[string]any{"collected_at": nil, "every_s": 60, "read": false, "gap": "failed"}
		w.write(d)
		w.pass(time.Minute)
		w.start()
		w.pass(time.Minute)
		if len(w.items) != 2 {
			t.Fatalf("weside holds %d items, want 2", len(w.items))
		}
		w.write(w.newDoc(session("a", "busy")))
		w.pass(16 * time.Second)
		if len(w.items) != 1 {
			t.Errorf("an ended session stays on the board: %v", w.items)
		}
	})
}

func TestEntryOfAnotherIDIsStoppedBeforeAnythingIsStored(t *testing.T) {
	inWorld(t, func(w *world) {
		w.must(os.MkdirAll(w.files.entries(), 0o700))
		w.must(os.WriteFile(w.files.entry(entryA), []byte(`{"entry_id":"`+entryA+`","document_id":"lost-machine","moved_at":null}`), 0o600))
		w.with(func() {
			w.owner = ourID
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if r.Method == http.MethodPost {
					return problem(503, "service-unavailable", nil)
				}
				if strings.HasSuffix(r.URL.Path, "/stream") && exists(w.files.entry(entryA)) {
					t.Error("the stream was opened while the entry could be applied")
				}
				return nil
			}
		})
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.pass(20 * time.Second)
		if exists(w.files.entry(entryA)) || !exists(w.files.stoppedEntry(entryA)) {
			t.Error("an entry of another id can still be applied")
		}
	})
}

// A refused document goes out again when weside accepts something else.
func TestRefusalEndsWithTheVersionThatMadeIt(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.with(func() {
			sources := w.accepts["nested"].(map[string]any)
			sources["sources"] = append(sources["sources"].([]string), "depth")
			w.accepts["accepts_version"] = "v2"
			w.intercept = func(_ *http.Request, body map[string]any) *http.Response {
				if strings.Contains(mustJSON(body["sources"]), "depth") {
					return problem(422, "validation-error", map[string]any{"place": "sources.claude", "field": "depth"})
				}
				return nil
			}
		})
		w.pass(20 * time.Second)
		d := w.newDoc(session("a", "idle"))
		d["sources"].(map[string]any)["claude"].(map[string]any)["depth"] = 3
		w.write(d)
		w.pass(2 * time.Minute)
		if b := w.boardFile(); b.Reason == nil || b.Reason.Code != ReasonRefused {
			t.Fatalf("reason = %+v", b.Reason)
		}
		w.with(func() { // the version before
			sources := w.accepts["nested"].(map[string]any)
			sources["sources"] = []string{"collected_at", "every_s", "read", "gap"}
			w.accepts["accepts_version"] = "v1"
		})
		w.pass(time.Minute)
		if w.items["session/a"]["facts"].(map[string]any)["state"] != "idle" || w.boardFile().Reason != nil {
			t.Error("the document stays refused under a version that takes it")
		}
	})
}

func TestLanesHoldEachRowOnce(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.pass(20 * time.Second)
		w.with(func() {
			w.log = append(w.log,
				map[string]any{"kind": "session", "key": "x", "op": "added", "after": map[string]any{}, "logged_at": stamp(time.Now())},
				map[string]any{"kind": "member_state", "key": "ada", "op": "changed", "logged_at": stamp(time.Now())},
				map[string]any{"kind": "source", "key": "x", "op": "changed", "logged_at": stamp(time.Now())})
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if strings.HasSuffix(r.URL.Path, "/state") {
					return problem(503, "service-unavailable", nil)
				}
				return nil
			}
		})
		w.pass(2 * time.Minute)
		w.with(func() { w.intercept = nil })
		w.pass(6 * time.Minute)
		n := map[any]int{}
		for _, row := range w.boardFile().Changes {
			if row["key"] == "x" {
				n[row["kind"]]++
			}
		}
		if n["session"] != 1 || n["source"] != 1 {
			t.Errorf("the lanes hold the rows %v times", n)
		}
	})
}

func TestHeartbeatKeepsToThePause(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.pass(2 * time.Minute)
		asked := 0
		w.with(func() {
			w.log = append(w.log, map[string]any{"kind": "marker", "key": "m", "op": "added", "after": map[string]any{}, "logged_at": stamp(time.Now())})
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if !strings.HasSuffix(r.URL.Path, "/changes") {
					return nil
				}
				asked++
				resp := problem(429, "rate-limited", nil)
				resp.Header.Set("Retry-After", "300")
				return resp
			}
		})
		w.pass(4 * time.Minute)
		if asked != 1 {
			t.Errorf("asked %d times within Retry-After", asked)
		}
		w.with(func() { w.intercept = nil })
		w.pass(2 * time.Minute)
		if b := w.boardFile(); b.cursor() != w.cursor() || !b.Reachable {
			t.Errorf("cursor %s of %s, reachable %v", b.cursor(), w.cursor(), b.Reachable)
		}
	})
}

// While an update replaces the program there may be none for a while.
func TestWaitsForTheNewProgram(t *testing.T) {
	inWorld(t, func(w *world) {
		w.opts.Binary = filepath.Join(t.TempDir(), "weside")
		w.must(os.WriteFile(w.opts.Binary, []byte("one"), 0o600))
		w.start()
		w.must(os.Remove(w.opts.Binary))
		w.pass(time.Minute)
		if len(w.done) != 0 {
			t.Fatal("ended with no program to start again")
		}
		w.must(os.WriteFile(w.opts.Binary, []byte("two"), 0o600))
		w.pass(3 * time.Second)
		if len(w.done) != 1 {
			t.Error("still running after the update")
		}
	})
}

// Without a document this circle is no matter of the machine: nothing goes out
// and no entry is taken.
func TestWithoutADocument(t *testing.T) {
	inWorld(t, func(w *world) {
		w.start()
		w.pass(time.Minute)
		if w.requested() != 0 {
			t.Errorf("%d requests before there was a document", w.requested())
		}
		if b := w.boardFile(); b.Reachable || b.Reason == nil || b.Reason.Code != ReasonNoDocument || b.ReadAt != nil {
			t.Errorf("before any contact: %+v", b)
		}
		w.write(w.newDoc(session("a", "busy")))
		w.pass(20 * time.Second)
		if w.streams != 1 {
			t.Fatalf("%d streams", w.streams)
		}
		w.must(os.Remove(w.files.document()))
		w.pass(3 * time.Second)
		last := deref(w.boardFile().ReadAt)
		n := w.requested()
		w.with(func() { w.entries = append(w.entries, entry(entryA)) })
		w.pass(time.Hour)
		if got := w.requested(); got != n || w.streams != 0 {
			t.Errorf("%d requests after the document was deleted, %d streams open", got-n, w.streams)
		}
		if exists(w.files.entry(entryA)) {
			t.Error("an entry was taken")
		}
		if b := w.boardFile(); b.Reachable || b.Reason == nil || b.Reason.Code != ReasonNoDocument || b.State == nil || last == "" || deref(b.ReadAt) != last {
			t.Errorf("reachable %v, reason %+v", b.Reachable, b.Reason)
		}
		w.write(w.newDoc(session("a", "idle")))
		w.pass(35 * time.Second)
		if w.items["session/a"]["facts"].(map[string]any)["state"] != "idle" || len(w.entries) != 0 {
			t.Error("a new document does not start it again")
		}
		if b := w.boardFile(); !b.Reachable || b.Reason != nil {
			t.Errorf("reachable %v, reason %+v", b.Reachable, b.Reason)
		}
	})
}

// A file that cannot be read says nothing about whose entry it is.
func TestUnreadableEntryStays(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.with(func() { w.entries = append(w.entries, entry(entryA)) })
		w.pass(20 * time.Second)
		w.stop()
		good, err := os.ReadFile(w.files.entry(entryA))
		w.must(err)
		w.must(ReplaceFile(w.files.entry(entryA), good[:len(good)/2], false))
		w.start()
		w.pass(5 * time.Minute)
		if !exists(w.files.entry(entryA)) || w.logs("ended with a move") != 0 {
			t.Fatalf("it was stopped: %q", w.logged)
		}
		if w.logs("entry "+entryA+" cannot be read") != 1 {
			t.Errorf("log = %q", w.logged)
		}
		// Readable again, and of another id: looked at again without a restart.
		w.must(ReplaceFile(w.files.entry(entryA), []byte(strings.Replace(string(good), ourID, "lost-machine", 1)), false))
		w.pass(20 * time.Second)
		if exists(w.files.entry(entryA)) || !exists(w.files.stoppedEntry(entryA)) {
			t.Error("it was not looked at again")
		}
	})
}

// Two rejected tokens with work done in between are two renewals, no dead login.
func TestRejectedTokensHoursApart(t *testing.T) {
	inWorld(t, func(w *world) {
		w.tokenLife = 100 * time.Hour
		w.life = 30 * time.Second
		w.login()
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		reject := false
		w.with(func() {
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if !reject || !strings.HasSuffix(r.URL.Path, "/stream") {
					return nil
				}
				reject = false
				return problem(401, "not-authenticated", nil)
			}
		})
		for i := range 3 {
			w.pass(time.Hour)
			w.with(func() { reject = true })
			w.pass(2 * time.Minute)
			if b := w.boardFile(); !b.Reachable {
				t.Fatalf("round %d: %+v", i, b.Reason)
			}
		}
	})
}

// A corrected config is taken at once, whatever the trouble was.
func TestConfigChange(t *testing.T) {
	for _, otherAPI := range []bool{false, true} {
		for _, name := range []string{"retried", "final"} {
			t.Run(fmt.Sprintf("%s, another API %v", name, otherAPI), func(t *testing.T) {
				inWorld(t, func(w *world) {
					w.opts.ConfigFile = filepath.Join(t.TempDir(), "config.yaml")
					w.must(os.WriteFile(w.opts.ConfigFile, []byte("a: 1"), 0o600))
					reloads := 0
					w.opts.Reload = func() bool {
						w.with(func() { reloads++ })
						return otherAPI
					}
					w.write(w.newDoc(session("a", "busy")))
					w.start()
					w.with(func() {
						if name == "retried" {
							w.netErr = errDial
						} else {
							w.intercept = func(*http.Request, map[string]any) *http.Response { return problem(403, "mfa-client-unsupported", nil) }
						}
					})
					w.pass(time.Hour)
					if w.boardFile().Reachable || reloads != 0 {
						t.Fatalf("%d reloads", reloads)
					}
					w.with(func() { w.netErr, w.intercept = nil, nil })
					w.must(os.WriteFile(w.opts.ConfigFile, []byte("a: 22"), 0o600))
					w.pass(18 * time.Second) // a batch waits for its turn
					if reloads != 1 || (len(w.done) == 1) != otherAPI {
						t.Fatalf("%d reloads, ended %v", reloads, len(w.done) == 1)
					}
					if !otherAPI && !w.boardFile().Reachable {
						t.Error("still waiting after the config was corrected")
					}
				})
			})
		}
	}
}

// The same before the board exists, when no stream says that the token is good.
func TestRejectedTokensBeforeTheFirstBatch(t *testing.T) {
	inWorld(t, func(w *world) {
		reject := []string{"/crew", "/state"}
		w.with(func() {
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if len(reject) == 0 || !strings.HasSuffix(r.URL.Path, reject[0]) {
					return nil
				}
				reject = reject[1:]
				return problem(401, "not-authenticated", nil)
			}
		})
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.pass(time.Minute)
		if b := w.boardFile(); len(reject) != 0 || len(w.items) != 1 || !b.Reachable {
			t.Errorf("weside holds %d items, reason %+v", len(w.items), b.Reason)
		}
	})
}

// A full batch weside has overtaken, here after the clock was set back, is built
// anew each time and not sent in a tight loop.
func TestOvertakenFullBatch(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.with(func() { w.owner, w.rev, w.sentAt = ourID, 900, time.Now().Add(5*time.Minute) })
		w.start()
		w.pass(4 * time.Minute)
		times := map[string]bool{}
		all := w.sent()
		for _, b := range all {
			times[str(b.body["sent_at"])] = true
			if !isFull(b.body) {
				t.Error("a delta on a state weside does not have")
			}
		}
		if len(all) < 2 || len(all) > 9 || len(times) != len(all) {
			t.Errorf("%d full batches with %d times of sending in four minutes", len(all), len(times))
		}
		w.write(w.newDoc(session("a", "idle")))
		w.pass(6 * time.Minute)
		if w.items["session/a"] == nil || w.items["session/a"]["facts"].(map[string]any)["state"] != "idle" {
			t.Errorf("weside holds %v", w.items)
		}
		if b := w.boardFile(); !b.Reachable || b.Reason != nil {
			t.Errorf("reachable %v, reason %+v", b.Reachable, b.Reason)
		}
	})
}

// After a lost answer the retry is no repeat when a source was read meanwhile.
func TestLostAnswerWithANewerReading(t *testing.T) {
	for name, newer := range map[string]bool{"the same batch": false, "a newer reading": true} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.write(w.newDoc(session("a", "busy")))
				w.start()
				lose := true
				w.with(func() {
					w.intercept = func(r *http.Request, body map[string]any) *http.Response {
						if r.Method != http.MethodPost || !lose {
							return nil
						}
						lose = false
						_ = w.store(body)
						return problem(502, "bad-gateway", nil)
					}
				})
				w.write(w.newDoc(session("a", "idle")))
				w.pass(16 * time.Second)
				if newer {
					w.write(w.newDoc(session("a", "idle")))
				}
				before := len(w.sent())
				w.pass(time.Minute)
				full := false
				for _, b := range w.sent()[before:] {
					full = full || isFull(b.body)
				}
				if lose || full != newer {
					t.Errorf("a full state followed: %v, want %v", full, newer)
				}
				rows := 0
				for _, row := range w.log {
					if row["key"] == "a" && row["op"] == "changed" && row["after"].(map[string]any)["state"] == "idle" {
						rows++
					}
				}
				if b := w.boardFile(); !b.Reachable || w.items["session/a"]["facts"].(map[string]any)["state"] != "idle" || rows == 0 {
					t.Errorf("weside holds %v, reason %+v", w.items, b.Reason)
				}
			})
		})
	}
}

// 413: a document larger than weside takes waits for a change like any other
// refused content.
func TestTooLargeADocumentIsNotSentAgain(t *testing.T) {
	inWorld(t, func(w *world) {
		large := 0
		w.with(func() {
			w.intercept = func(_ *http.Request, body map[string]any) *http.Response {
				if len(mustJSON(body["items"])) < 5000 {
					return nil
				}
				large++
				return problem(413, "payload-too-large", nil)
			}
		})
		w.write(w.newDoc(session("a", strings.Repeat("x", 5000))))
		w.start()
		w.pass(time.Hour)
		if large != 1 {
			t.Errorf("sent %d times", large)
		}
		if b := w.boardFile(); !b.Reachable || b.Reason == nil || b.Reason.Code != ReasonRefused {
			t.Errorf("reachable %v, reason %+v", b.Reachable, b.Reason)
		}
		if w.refused == nil {
			t.Error("weside was not told")
		}
		w.write(w.newDoc(session("a", "idle")))
		w.pass(31 * time.Second)
		if w.items["session/a"] == nil || w.boardFile().Reason != nil {
			t.Error("a smaller document is not sent")
		}
	})
}

// A cursor weside does not take is dropped and the board read anew.
func TestUnusableCursor(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.pass(2 * time.Minute)
		refused := 0
		w.with(func() { // the board was made anew: its log is shorter
			w.log = w.log[:0]
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				after := r.URL.Query().Get("after")
				if strings.HasSuffix(r.URL.Path, "/changes") && after != "" && after != w.cursor() {
					refused++
				}
				return nil
			}
		})
		w.pass(5 * time.Minute)
		if b := w.boardFile(); refused != 1 || b.cursor() != w.cursor() || !b.Reachable {
			t.Errorf("refused %d times; cursor %s of %s, reason %+v", refused, b.cursor(), w.cursor(), b.Reason)
		}
	})
}

// A kind and fields of an entry that came after this CLI go into the file as
// they are; what they mean is the applier's matter.
func TestEntryOfAnUnknownKind(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.with(func() {
			e := entry(entryA)
			e["kind"], e["text"], e["novelty"] = "later", "words", map[string]any{"deep": []any{1.5}}
			e["author"] = map[string]any{"role": "creator"}
			w.entries = append(w.entries, map[string]any{"entry_id": "no id", "kind": 7}, e)
		})
		w.pass(20 * time.Second)
		data, err := os.ReadFile(w.files.entry(entryA))
		w.must(err)
		for _, want := range []string{`"kind":"later"`, `"text":"words"`, `"novelty":{"deep":[1.5]}`, `"author":{"role":"creator"}`} {
			if !strings.Contains(string(data), want) {
				t.Errorf("the entry file lacks %s: %s", want, data)
			}
		}
		if len(w.entries) != 1 || w.streams != 1 {
			t.Errorf("%d entries wait, %d streams", len(w.entries), w.streams)
		}
	})
}

// takeCommands makes weside name of the lone fields those given.
func (w *world) takeCommands(version string, fields ...string) {
	w.with(func() {
		w.accepts["accepts_version"] = version
		w.accepts["batch"] = append(slices.Clone(w.accepts["batch"].([]string)), fields...)
		nested := w.accepts["nested"].(map[string]any)
		nested["commands"] = []string{"name", "options", "reaches", "answered_by"}
		nested["command_reach"] = []string{"sessions", "versions"}
		nested["command_reach.sessions"] = []string{"id", "name", "workers", "arrived_at"}
		nested["command_reach.versions"] = []string{"name", "before", "after", "failed"}
		nested["message_to"] = []string{"name"}
	})
}

// withCommands puts an offer, the course of one run and who gets messages into d.
func withCommands(d doc, offered string, workers int) doc {
	d["commands"] = []any{map[string]any{
		"name": offered, "options": []any{}, "reaches": 3, "answered_by": "line", "colour": "red",
	}}
	d["command_reach"] = map[string]any{"e1": map[string]any{
		"sessions": []any{map[string]any{"id": "a", "name": "n", "workers": workers, "arrived_at": nil, "colour": "red"}},
		"versions": []any{map[string]any{"name": "t", "before": "1", "after": "2", "failed": false, "colour": "red"}},
		"colour":   "red",
	}}
	d["message_to"] = map[string]any{"name": "Ada", "colour": "red"}
	return d
}

func TestCommandFieldsGoAsFarAsWesideNamesThem(t *testing.T) {
	for _, tt := range []struct {
		name  string
		taken []string
	}{
		{"neither", nil},
		{"the offer", []string{"commands"}},
		{"the course", []string{"command_reach"}},
		{"both", []string{"commands", "command_reach"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.takeCommands("v1", tt.taken...)
				w.write(withCommands(w.newDoc(session("a", "busy")), "state", 1))
				w.start()
				body := w.last()
				for _, field := range []string{"commands", "command_reach"} {
					sent, named := body[field]
					if named != slices.Contains(tt.taken, field) || strings.Contains(mustJSON(sent), "colour") {
						t.Errorf("%s = %s", field, mustJSON(sent))
					}
				}
				if w.stateOfA() != "busy" {
					t.Error("the board did not arrive")
				}
			})
		})
	}
}

func TestCommandFieldWaitsForEveryInnerPath(t *testing.T) {
	for path, field := range map[string]string{
		"commands": "commands", "command_reach": "command_reach",
		"command_reach.sessions": "command_reach", "command_reach.versions": "command_reach",
		"message_to": "message_to",
	} {
		t.Run(path, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.takeCommands("v1", "commands", "command_reach", "message_to")
				w.with(func() { delete(w.accepts["nested"].(map[string]any), path) })
				w.write(withCommands(w.newDoc(session("a", "busy")), "state", 1))
				w.start()
				body := w.last()
				if _, named := body[field]; named || w.stateOfA() != "busy" {
					t.Errorf("%s went out without %s: %s", field, path, mustJSON(body[field]))
				}
			})
		})
	}
}

// The offer rides on batches that go anyway; the course of a run makes one due.
// An empty one is sent, a missing one is not named.
func TestCommandChangesAndWhatMakesABatchDue(t *testing.T) {
	inWorld(t, func(w *world) {
		w.takeCommands("v1", "commands", "command_reach")
		d := withCommands(w.newDoc(session("a", "busy")), "state", 1)
		w.write(d)
		w.start()

		before := len(w.sent())
		d["commands"] = []any{}
		w.write(d)
		w.pass(20 * time.Second)
		if n := len(w.sent()) - before; n != 0 {
			t.Fatalf("a change of the offer alone made %d batches", n)
		}
		w.pass(time.Minute)
		if got := mustJSON(w.last()["commands"]); got != "[]" {
			t.Errorf("the emptied offer went as %s", got)
		}

		before = len(w.sent())
		d["command_reach"] = withCommands(w.newDoc(), "state", 2)["command_reach"]
		w.write(d)
		w.pass(10 * time.Second)
		if len(w.sent()) != before+1 || !strings.Contains(mustJSON(w.last()["command_reach"]), `"workers":2`) {
			t.Fatalf("the course did not go at once: %s", mustJSON(w.last()))
		}

		delete(d, "commands")
		delete(d, "command_reach")
		w.write(d)
		w.pass(2 * time.Minute)
		for _, field := range []string{"commands", "command_reach"} {
			if _, named := w.last()[field]; named {
				t.Errorf("the missing %s was sent", field)
			}
		}
	})
}

func TestRefusedCommandFieldHoldsNothingElseBack(t *testing.T) {
	for _, tt := range []struct{ field, place, other string }{
		{"commands", "commands.name", "command_reach"},
		{"command_reach", "command_reach.e1.sessions.workers", "commands"},
		{"message_to", "message_to.name", "commands"},
	} {
		t.Run(tt.field, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.takeCommands("v1", "commands", "command_reach", "message_to")
				tried, broken := 0, true
				w.with(func() {
					w.intercept = func(_ *http.Request, body map[string]any) *http.Response {
						if _, named := body[tt.field]; !named || !broken {
							return nil
						}
						tried++
						return problem(422, "validation-error", map[string]any{"place": nil, "field": tt.place})
					}
				})
				w.write(withCommands(w.newDoc(session("a", "idle")), "state", 1))
				w.start()
				w.pass(31 * time.Second)
				body := w.last()
				if _, named := body[tt.field]; named || body[tt.other] == nil || w.stateOfA() != "idle" {
					t.Fatalf("after the refusal: %s", mustJSON(body))
				}
				if b := w.boardFile(); b.Reason != nil {
					t.Errorf("reason = %+v, but the document is not refused", b.Reason)
				}
				// A change of a held field makes no batch that would go without it.
				before := len(w.sent())
				offered, workers := "resume", 1
				if tt.field == "command_reach" {
					offered, workers = "state", 2
				}
				w.write(withCommands(w.newDoc(session("a", "idle")), offered, workers))
				w.pass(20 * time.Second)
				if n := len(w.sent()) - before; n != 0 {
					t.Errorf("a change while %s is held made %d batches", tt.field, n)
				}
				w.pass(8 * time.Minute)
				if tried != 1 {
					t.Errorf("the refused field went out %d times within ten minutes", tried)
				}
				w.with(func() { broken = false })
				w.pass(4 * time.Minute)
				if _, named := w.last()[tt.field]; !named {
					t.Error("the field does not come back")
				}
			})
		})
	}
}

// Who gets the owner's messages: weside tells null (no coordinator) from left out
// (a machine that takes none), so both arrive as they are.
func TestWhoGetsMessagesGoesOnlyWhereWesideTakesIt(t *testing.T) {
	ada := map[string]any{"name": "Ada", "colour": "red"}
	for _, tt := range []struct {
		name  string
		taken bool
		value any
		want  string // "": not named
	}{
		{"named", true, ada, `{"name":"Ada"}`},
		{"no coordinator", true, nil, "null"},
		{"an older weside", false, ada, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				if tt.taken {
					w.takeCommands("v1", "message_to")
				}
				d := w.newDoc(session("a", "busy"))
				d["message_to"] = tt.value
				w.write(d)
				w.start()
				w.wantMessageTo(tt.want)
				if w.stateOfA() != "busy" {
					t.Error("the board did not arrive")
				}
				if !tt.taken {
					return
				}
				batches := len(w.sent())
				d["message_to"] = map[string]any{"name": "Bo"}
				w.write(d)
				w.pass(20 * time.Second) // past the gap between two batches
				if n := len(w.sent()); n != batches {
					t.Errorf("the change alone sent %d batches", n-batches)
				}
				w.pass(2 * time.Minute)
				w.wantMessageTo(`{"name":"Bo"}`)
				delete(d, "message_to")
				w.write(d)
				w.pass(2 * time.Minute)
				w.wantMessageTo("")
			})
		})
	}
}

// wantMessageTo checks the last batch; "" wants the field not named.
func (w *world) wantMessageTo(want string) {
	w.t.Helper()
	sent, named := w.last()["message_to"]
	if named != (want != "") || named && mustJSON(sent) != want {
		w.t.Errorf("message_to = %s (named %v), want %q", mustJSON(sent), named, want)
	}
}

// holding names the files of the state directory with text in them.
func (w *world) holding(text string) (paths []string) {
	w.t.Helper()
	here := os.DirFS(w.files.dir)
	w.must(fs.WalkDir(here, ".", func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		data, err := fs.ReadFile(here, path)
		if strings.Contains(string(data), text) {
			paths = append(paths, filepath.Join(w.files.dir, path))
		}
		return err
	}))
	return paths
}

// A move of the board ends a waiting message: its words go, its id stays, so it
// does not come back. An entry of another kind is kept as it came.
func TestAMoveLeavesNothingOfAMessageButItsID(t *testing.T) {
	const marker = "QUOKKA-7319"
	inWorld(t, func(w *world) {
		w.write(w.newDoc(question("q", "open", "")))
		w.start()
		message := func() map[string]any {
			e := entry(entryA)
			e["kind"], e["text"] = "message", marker
			return e
		}
		w.with(func() { w.entries = append(w.entries, message(), entry(entryB)) })
		w.pass(20 * time.Second)
		if len(w.holding(marker)) != 1 {
			t.Fatal("the message did not arrive")
		}
		other, err := os.ReadFile(w.files.entry(entryB))
		w.must(err)

		w.with(func() { w.owner, w.rev, w.movedAt = otherID, 0, "2000-01-01T00:00:20+00:00" })
		w.pass(3 * time.Second)
		if held := w.holding(marker); len(held) != 0 {
			t.Errorf("the text is still in %v", held)
		}
		if exists(w.files.entry(entryA)) || !exists(w.files.stoppedEntry(entryA)) {
			t.Error("the message is not stopped")
		}
		if kept, err := os.ReadFile(w.files.stoppedEntry(entryB)); err != nil || !bytes.Equal(kept, other) {
			t.Errorf("the other entry is kept as %s, %v", kept, err)
		}

		w.with(func() {
			w.owner, w.movedAt = ourID, "2000-01-01T04:00:00Z"
			w.entries = append(w.entries, message())
		})
		w.must(WriteID(w.opts.IDFile, ourID))
		w.pass(time.Minute)
		if exists(w.files.entry(entryA)) || len(w.holding(marker)) != 0 {
			t.Error("the stopped message came back")
		}
	})
}

// A message's words lie in its entry file, and in nothing else the carrier
// writes, says or sends.
func TestAMessagesTextStaysInItsEntryFile(t *testing.T) {
	const marker = "QUOKKA-7319"
	inWorld(t, func(w *world) {
		w.takeCommands("v1", "message_to")
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.with(func() {
			e := entry(entryA)
			e["kind"], e["text"], e["sent_from"] = "message", marker, "app"
			w.entries = append(w.entries, e)
		})
		w.pass(time.Minute)
		file := w.files.entry(entryA)
		if holders := w.holding(marker); !slices.Equal(holders, []string{file}) {
			t.Errorf("the text lies in %v, want %s alone", holders, file)
		}
		if info, err := os.Stat(file); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("the entry file: %v, %v", info, err)
		}
		if strings.Contains(strings.Join(w.logged, "\n"), marker) || strings.Contains(mustJSON(w.sent()), marker) {
			t.Error("the text was said or sent")
		}
	})
}

// AC 11: a sign-out ends the open stream at the next look, not at the next request.
func TestSignOutEndsEverythingAtOnce(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.pass(20 * time.Second)
		if w.streams != 1 {
			t.Fatalf("%d streams", w.streams)
		}
		w.logout()
		quiet := w.requested()
		w.pass(2 * time.Second)
		if w.streams != 0 {
			t.Error("the stream is still open with a token of the login that is gone")
		}
		w.write(w.newDoc(session("a", "idle")))
		w.pass(time.Hour)
		if n := w.requested() - quiet; n != 0 || exists(w.opts.LoginFile) {
			t.Errorf("%d requests after the sign-out, login file there: %v", n, exists(w.opts.LoginFile))
		}
		if b := w.boardFile(); b.Reachable || b.Reason == nil || b.Reason.Code != ReasonLogin {
			t.Errorf("reachable %v, reason %+v", b.Reachable, b.Reason)
		}
		w.login()
		w.pass(20 * time.Second)
		if b := w.boardFile(); !b.Reachable || w.streams != 1 {
			t.Errorf("after a new sign-in: %+v, %d streams", b.Reason, w.streams)
		}
	})
}

// A sign-out while a request is under way: its answer brings nothing back, a
// rejected token no renewed login either.
func TestSignOutDuringARequest(t *testing.T) {
	for name, status := range map[string]int{"stored": 0, "rejected": http.StatusUnauthorized} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.write(w.newDoc(session("a", "busy")))
				w.start()
				w.pass(20 * time.Second)
				out := false
				w.with(func() {
					w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
						if out || !strings.HasSuffix(r.URL.Path, "/batches") {
							return nil
						}
						out = true
						w.logout()
						if status != 0 {
							return problem(status, "not-authenticated", nil)
						}
						return nil
					}
				})
				renewals := w.renewals
				w.write(w.newDoc(session("a", "idle")))
				w.pass(20 * time.Second)
				if !out {
					t.Fatal("nothing was sent")
				}
				quiet := w.requested()
				w.pass(time.Hour)
				if n := w.requested() - quiet; n != 0 || w.renewals != renewals || w.streams != 0 || exists(w.opts.LoginFile) {
					t.Errorf("%d requests, %d renewals, %d streams, login file there: %v",
						n, w.renewals-renewals, w.streams, exists(w.opts.LoginFile))
				}
			})
		})
	}
}

// A sign-out that meets a renewal waits for it and wins.
func TestSignOutDuringARenewal(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.pass(20 * time.Second)
		gone := make(chan error, 1)
		w.with(func() {
			w.authFail = func() (*http.Response, error) {
				w.authFail = nil
				go func() { gone <- auth.NewStorage(config.APIURL()).Delete() }()
				w.mu.Unlock()
				time.Sleep(3 * time.Second)
				w.mu.Lock()
				w.refresh = "refresh-new"
				return reply(200, map[string]any{"access_token": w.issue(), "refresh_token": w.refresh}), nil
			}
		})
		w.pass(time.Hour)
		w.must(<-gone)
		if exists(w.opts.LoginFile) {
			t.Error("the renewal wrote the deleted login anew")
		}
		quiet := w.requested()
		w.pass(time.Hour)
		if n := w.requested() - quiet; n != 0 || w.streams != 0 {
			t.Errorf("%d requests, %d streams after the sign-out", n, w.streams)
		}
	})
}

// AC 11: fixed to an account, the carrier sends for no other one, whether that
// one signs in while it runs or was there before.
func TestAnotherAccountSendsNothing(t *testing.T) {
	inWorld(t, func(w *world) {
		w.opts.Account = "account-one"
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.pass(3 * time.Hour) // renewals of the own login change its file too
		if b := w.boardFile(); w.renewals == 0 || !b.Reachable || w.streams != 1 {
			t.Fatalf("%d renewals, %+v, %d streams", w.renewals, b.Reason, w.streams)
		}
		w.with(func() { w.account = "account-two" })
		w.login()
		quiet := w.requested()
		w.pass(2 * time.Second)
		if w.streams != 0 {
			t.Error("the stream of the former account is still open")
		}
		silent := func(when string) {
			t.Helper()
			w.write(w.newDoc(session("a", "idle")))
			w.pass(time.Hour)
			if n := w.requested() - quiet; n != 0 {
				t.Errorf("%s: %d requests with another account's login", when, n)
			}
			if b := w.boardFile(); b.Reachable || b.Reason == nil || b.Reason.Code != ReasonOtherAccount {
				t.Errorf("%s: reachable %v, reason %+v", when, b.Reachable, b.Reason)
			}
		}
		silent("signed in meanwhile")
		w.stop()
		w.start()
		silent("there from the start")

		w.with(func() { w.account = "account-one" })
		w.login()
		w.pass(20 * time.Second)
		if b := w.boardFile(); !b.Reachable || w.streams != 1 {
			t.Errorf("after the own sign-in: %+v, %d streams", b.Reason, w.streams)
		}
	})
}

// Without an account named, whoever is signed in sends, and a token from the
// environment needs no login file.
func TestNoAccountNamed(t *testing.T) {
	inWorld(t, func(w *world) {
		t.Setenv("WESIDE_TOKEN", w.issued[0])
		w.logout()
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.pass(10 * time.Minute)
		if b := w.boardFile(); !b.Reachable || w.streams != 1 {
			t.Errorf("%+v, %d streams", b.Reason, w.streams)
		}
	})
}

// sent_at is the last batch weside confirmed, one without content too, and it
// goes over a restart.
func TestSentAt(t *testing.T) {
	inWorld(t, func(w *world) {
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		age := func() time.Duration {
			t.Helper()
			at, err := time.Parse(time.RFC3339, deref(w.boardFile().SentAt))
			w.must(err)
			return time.Since(at)
		}
		w.pass(10 * time.Minute)
		if got := age(); got > time.Minute {
			t.Errorf("a quiet crew was last sent %v ago", got)
		}
		w.with(func() {
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if strings.HasSuffix(r.URL.Path, "/batches") {
					return problem(503, "down", nil)
				}
				return nil
			}
		})
		w.pass(10 * time.Minute)
		if got := age(); got < 9*time.Minute {
			t.Errorf("refused batches count as sent: %v ago", got)
		}
		w.stop()
		w.start()
		if got := age(); got < 9*time.Minute {
			t.Errorf("a restart counts as sent: %v ago", got)
		}
	})
}

// In doubt nothing is sent: a login that cannot be read, or that names nobody.
func TestLoginInDoubt(t *testing.T) {
	for name, tt := range map[string]struct{ content, code string }{
		"unreadable":     {`{"access_token": `, ReasonLogin},
		"no token":       {`{}`, ReasonLogin},
		"names nobody":   {`{"access_token": "opaque", "refresh_token": "r"}`, ReasonOtherAccount},
		"damaged claims": {`{"access_token": "a.%%%.c", "refresh_token": "r"}`, ReasonOtherAccount},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.opts.Account = "account-one"
				w.write(w.newDoc(session("a", "busy")))
				w.start()
				w.pass(20 * time.Second)
				good, err := os.ReadFile(w.opts.LoginFile)
				w.must(err)
				w.must(os.WriteFile(w.opts.LoginFile, []byte(tt.content), 0o600))
				quiet := w.requested()
				w.write(w.newDoc(session("a", "idle")))
				w.pass(10 * time.Minute)
				if n := w.requested() - quiet; n != 0 || w.streams != 0 {
					t.Errorf("%d requests, %d streams", n, w.streams)
				}
				if b := w.boardFile(); b.Reachable || b.Reason == nil || b.Reason.Code != tt.code {
					t.Errorf("reachable %v, reason %+v", b.Reachable, b.Reason)
				}
				w.must(ReplaceFile(w.opts.LoginFile, good, false))
				w.pass(20 * time.Second)
				if b := w.boardFile(); !b.Reachable || w.streams != 1 {
					t.Errorf("readable again: %+v, %d streams", b.Reason, w.streams)
				}
			})
		})
	}
}

// Another account signs in while the login is renewed: the renewal keeps that
// one's login as it is, and nothing is sent with it.
func TestAnotherAccountDuringARenewal(t *testing.T) {
	inWorld(t, func(w *world) {
		w.opts.Account = "account-one"
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.pass(20 * time.Second)
		saved := make(chan error, 1)
		w.with(func() {
			w.authFail = func() (*http.Response, error) {
				w.authFail = nil
				renewed := w.issue()
				w.account = "account-two"
				tokens := &auth.Tokens{AccessToken: w.issue(), RefreshToken: "refresh-two"}
				go func() { saved <- auth.NewStorage(config.APIURL()).Save(tokens) }()
				w.mu.Unlock()
				time.Sleep(3 * time.Second)
				w.mu.Lock()
				return reply(200, map[string]any{"access_token": renewed, "refresh_token": "refresh-one"}), nil
			}
		})
		w.pass(2 * time.Hour)
		w.must(<-saved)
		quiet := w.requested()
		w.write(w.newDoc(session("a", "idle")))
		w.pass(time.Hour)
		if account, err := auth.SignedInAccount(); err != nil || account != "account-two" {
			t.Errorf("signed in is %q, %v", account, err)
		}
		if n := w.requested() - quiet; n != 0 || w.streams != 0 || w.boardFile().Reason.Code != ReasonOtherAccount {
			t.Errorf("%d requests, %d streams, %+v", n, w.streams, w.boardFile().Reason)
		}
	})
}

// The login changes while Connect gets the token of a request: that request is
// not made, neither with the former login's token nor with the new one's.
func TestLoginChangesWhileConnecting(t *testing.T) {
	for name, change := range map[string]func(w *world, client *api.Client){
		"signed out": func(w *world, _ *api.Client) { w.logout() },
		"another account": func(w *world, _ *api.Client) {
			w.with(func() { w.account = "account-two" })
			w.login()
		},
		"only the token is another one's": func(w *world, client *api.Client) {
			w.with(func() {
				w.account = "account-two"
				client.Token = w.issue()
				w.account = "account-one"
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(w *world) {
				w.opts.Account = "account-one"
				w.write(w.newDoc(session("a", "busy")))
				connect, change1 := w.opts.Connect, change
				w.opts.Connect = func() (*api.Client, error) {
					client, err := connect()
					if err == nil && change1 != nil {
						change1(w, client)
						change1 = nil
					}
					return client, err
				}
				before := w.requested()
				w.start() // its first look makes the first request
				if n := w.requested() - before; n != 0 {
					t.Errorf("%d requests", n)
				}
			})
		})
	}
}

// A copied home whose machine got an id of its own: the document that came with
// it still names the original's. The board stays the original's until the move.
func TestACopyWithAnIDOfItsOwn(t *testing.T) {
	inWorld(t, func(w *world) {
		w.owner = ourID // the original's board
		w.write(w.newDoc(session("a", "busy")))
		w.must(WriteID(w.opts.IDFile, otherID))
		w.start()
		w.pass(5 * time.Minute)
		if b := w.boardFile(); b.Reachable || b.Reason == nil || b.Reason.Code != ReasonOtherMachine || !strings.Contains(b.Reason.Text, "weside crew move 41") {
			t.Fatalf("reachable %v, reason %+v", b.Reachable, b.Reason)
		}
		if len(w.items) != 0 {
			t.Errorf("the original's board took %v", w.items)
		}
		w.with(func() { w.owner, w.movedAt = otherID, "2000-01-01T04:00:00Z" }) // weside crew move
		w.must(WriteID(w.opts.IDFile, otherID))
		w.pass(20 * time.Second)
		if b := w.boardFile(); !b.Reachable || b.Reason != nil || len(w.items) == 0 {
			t.Errorf("after the move: reachable %v, reason %+v, %d lines", b.Reachable, b.Reason, len(w.items))
		}
	})
}

// --- answers given at the terminal -----------------------------------------------

const (
	theKey   = "weside:7"
	seenAt   = "2000-01-01T08:00:00.123456Z"
	laterAt  = "2000-01-01T09:00:00Z"
	herWords = "HER-WORDS"
)

// terminalAnswer is a file of the terminal: an accept of the question as it stood
// at seenAt.
func terminalAnswer(id string) map[string]any {
	return map[string]any{
		"client_answer_id": id, "question_key": theKey, "question_id": "W7", "companion_name": "Ada",
		"kind": "accept", "text": herWords, "question_written_at": seenAt, "seen_answer": "none",
		"answered_at": stamp(time.Now()),
	}
}

func (w *world) lay(answer map[string]any) {
	w.t.Helper()
	w.must(ReplaceFile(w.files.terminalAnswer(str(answer["client_answer_id"])), []byte(mustJSON(answer)), false))
}

// outcomeOf reads what lies beside an answer, nil for nothing.
func (w *world) outcomeOf(id string) map[string]any {
	w.t.Helper()
	data, err := os.ReadFile(w.files.outcome(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	w.must(err)
	var out map[string]any
	w.must(json.Unmarshal(data, &out))
	return out
}

func (w *world) waits(id string) bool { return exists(w.files.terminalAnswer(id)) }

// posts are the requests to the answer route.
func (w *world) posts() int {
	n := 0
	w.with(func() {
		for _, r := range w.requests {
			if strings.HasPrefix(r, "POST ") && strings.HasSuffix(r, "/answers") {
				n++
			}
		}
	})
	return n
}

// boardAsk is the question as the terminal shows it.
func (w *world) boardAsk() (ask, state string) {
	for _, it := range objects(w.boardFile().State["items"]) {
		if it["key"] == theKey {
			return str(it["text"].(map[string]any)["ask"]), str(it["facts"].(map[string]any)["state"])
		}
	}
	return "", ""
}

// atTheQuestion is a running carrier with an open question of a companion.
func atTheQuestion(t *testing.T, test func(w *world)) {
	t.Helper()
	inWorld(t, func(w *world) {
		w.opts.Account = "account-one"
		w.ask(theKey, "ship it?", seenAt)
		w.write(w.newDoc(session("a", "busy")))
		w.start()
		w.pass(20 * time.Second)
		test(w)
		for _, line := range w.logged {
			if strings.Contains(line, herWords) || strings.Contains(line, "ship it") || strings.Contains(line, "Ada") {
				t.Errorf("the log holds what was said: %s", line)
			}
		}
	})
}

// offline runs change while weside cannot be reached.
func (w *world) offline(change func()) {
	w.with(func() { w.netErr = errDial })
	w.pass(5 * time.Second)
	change()
	w.pass(5 * time.Second)
	w.with(func() { w.netErr = nil })
}

func TestTerminalAnswerReachesWesideOnce(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		var sent map[string]any
		w.with(func() {
			w.intercept = func(r *http.Request, body map[string]any) *http.Response {
				if strings.HasSuffix(r.URL.Path, "/answers") {
					sent = body
				}
				return nil
			}
		})
		answer := terminalAnswer(entryA)
		answer["a_field_of_tomorrow"] = "x"
		w.lay(answer)
		w.pass(2 * time.Second)

		want := map[string]any{
			"kind": "accept", "text": herWords, "client_answer_id": entryA,
			"question_written_at": seenAt, "seen_answer": "none",
		}
		if mustJSON(sent) != mustJSON(want) {
			t.Errorf("sent %v, want %v", sent, want)
		}
		if _, state := w.boardAsk(); state != "answered" || w.waits(entryA) || w.outcomeOf(entryA) != nil {
			t.Errorf("board says %q, answer waits %v, outcome %v", state, w.waits(entryA), w.outcomeOf(entryA))
		}
		w.pass(10 * time.Minute)
		if w.posts() != 1 || len(w.given) != 1 {
			t.Errorf("%d posts, %d answers stored", w.posts(), len(w.given))
		}
	})
}

func TestTerminalAnswerOutlivesAnOutageAndARestart(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		w.offline(func() {
			w.lay(terminalAnswer(entryA))
			w.pass(time.Hour)
			if !w.waits(entryA) || w.outcomeOf(entryA) != nil {
				t.Fatal("an outage ended the answer")
			}
			w.stop()
			w.start()
		})
		w.pass(maxPause)
		if len(w.given) != 1 || w.given[0]["client_answer_id"] != entryA || w.waits(entryA) {
			t.Errorf("stored %v, still waits %v", w.given, w.waits(entryA))
		}
	})
}

// Whatever becomes of the question after weside stored the answer, the repeated
// one gets what was stored.
func TestTerminalAnswerWithALostReply(t *testing.T) {
	for name, then := range map[string]func(w *weside){
		"nothing else": func(*weside) {},
		"changed":      func(w *weside) { w.ask(theKey, "ship both?", laterAt) },
	} {
		t.Run(name, func(t *testing.T) {
			atTheQuestion(t, func(w *world) {
				lost := false
				w.with(func() {
					w.intercept = func(r *http.Request, body map[string]any) *http.Response {
						if !lost && strings.HasSuffix(r.URL.Path, "/answers") {
							lost = true
							_ = w.answer(theKey, body)
							then(w.weside)
							return problem(502, "bad-gateway", nil)
						}
						return nil
					}
				})
				w.lay(terminalAnswer(entryA))
				w.pass(time.Minute)
				if !lost || len(w.given) != 1 || w.waits(entryA) || w.outcomeOf(entryA) != nil {
					t.Errorf("stored %d times, waits %v, outcome %v", len(w.given), w.waits(entryA), w.outcomeOf(entryA))
				}
			})
		})
	}
}

// A 200 that does not name the answer is not weside's word that it has it.
func TestTerminalAnswerNeedsItsOwnReceipt(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		foreign := true
		w.with(func() {
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if foreign && strings.HasSuffix(r.URL.Path, "/answers") {
					return reply(200, map[string]any{"ok": true})
				}
				return nil
			}
		})
		w.lay(terminalAnswer(entryA))
		w.pass(time.Minute)
		if !w.waits(entryA) {
			t.Fatal("the answer is gone and weside never had it")
		}
		w.with(func() { foreign = false })
		w.pass(maxPause)
		if len(w.given) != 1 || w.waits(entryA) {
			t.Errorf("stored %d times, waits %v", len(w.given), w.waits(entryA))
		}
	})
}

// Between the click and the sending weside decided otherwise, or refuses for good.
func TestTerminalAnswerThatDoesNotCount(t *testing.T) {
	refuse := func(status int, slug string, extra map[string]any) func(w *world) {
		return func(w *world) {
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if strings.HasSuffix(r.URL.Path, "/answers") {
					return problem(status, slug, extra)
				}
				return nil
			}
		}
	}
	for name, tc := range map[string]struct {
		meanwhile             func(w *world)
		outcome, reason, from any
		ask, state            string // on the board file beside the outcome
	}{
		"changed": {
			func(w *world) { w.ask(theKey, "ship both?", laterAt) },
			"changed", nil, nil, "ship both?", "open",
		},
		"answered in the app": {
			func(w *world) { w.give(theKey, "app", map[string]any{"kind": "deny", "client_answer_id": "x"}) },
			"superseded", nil, "app", "ship it?", "answered",
		},
		"answered by a companion after a follow-up": {
			func(w *world) {
				w.give(theKey, "app", map[string]any{"kind": "followup", "client_answer_id": "x"})
				w.give(theKey, "companion", map[string]any{"kind": "accept", "client_answer_id": "y"})
			},
			"superseded", nil, "companion", "ship it?", "answered",
		},
		"overtaken": {
			func(w *world) {
				living := w.give(theKey, "app", map[string]any{"kind": "update", "client_answer_id": "x"})
				living["result"] = nil
				refuse(409, "crew-answer-overtaken", map[string]any{"entry_id": living["entry_id"]})(w)
			},
			"superseded", nil, "app", "ship it?", "open",
		},
		"withdrawn": {
			func(w *world) { w.end(theKey, "withdrawn") },
			"withdrawn", nil, nil, "ship it?", "withdrawn",
		},
		"second factor": {refuse(403, "mfa-client-unsupported", nil), "refused", "second_factor", nil, "ship it?", "open"},
		"no circle":     {refuse(404, "circle-not-found", nil), "refused", "no_circle", nil, "ship it?", "open"},
		"content": {
			refuse(422, "validation-error", map[string]any{"place": nil, "field": "text"}),
			"refused", "not_taken", nil, "ship it?", "open",
		},
		"taken":    {refuse(409, "crew-answer-taken", map[string]any{"entry_id": entryB}), "refused", "not_taken", nil, "ship it?", "open"},
		"no board": {refuse(409, "crew-no-board", nil), "refused", "not_taken", nil, "ship it?", "open"},
	} {
		t.Run(name, func(t *testing.T) {
			atTheQuestion(t, func(w *world) {
				w.offline(func() {
					w.lay(terminalAnswer(entryA))
					w.with(func() { tc.meanwhile(w) })
				})
				stored := len(w.given)
				for i := 0; i < 60 && !exists(w.files.outcome(entryA)); i++ {
					w.pass(time.Second)
				}
				got := w.outcomeOf(entryA)
				at, err := time.Parse(time.RFC3339, str(got["at"]))
				if err != nil || time.Since(at) > 2*time.Second {
					t.Errorf("at = %v", got["at"])
				}
				delete(got, "at")
				want := map[string]any{
					"outcome": tc.outcome, "reason": tc.reason, "answered_from": tc.from,
					"question_key": theKey, "question_id": "W7", "companion_name": "Ada",
				}
				if mustJSON(got) != mustJSON(want) {
					t.Errorf("outcome %v, want %v", got, want)
				}
				if ask, state := w.boardAsk(); ask != tc.ask || state != tc.state {
					t.Errorf("the board file says %q, %q", ask, state)
				}
				if w.waits(entryA) {
					t.Error("the answer still lies there")
				}
				posts := w.posts()
				w.with(func() { w.intercept = nil })
				w.stop()
				w.start()
				w.pass(10 * time.Minute)
				if w.posts() != posts {
					t.Error("it was sent again after its outcome")
				}
				if name != "answered in the app" && name != "answered by a companion after a follow-up" && len(w.given) != stored {
					t.Error("it was stored")
				}
			})
		})
	}
}

func TestTerminalAnswerWithoutALogin(t *testing.T) {
	for name, revoke := range map[string]func(w *world){
		"signed out": func(w *world) { w.logout() },
		"revoked": func(w *world) {
			w.with(func() { w.issued, w.refresh = append(w.issued, "another"), "another" })
		},
	} {
		t.Run(name, func(t *testing.T) {
			atTheQuestion(t, func(w *world) {
				w.offline(func() { w.lay(terminalAnswer(entryA)) })
				w.with(func() { w.requests = nil })
				revoke(w)
				w.pass(time.Minute)
				out := w.outcomeOf(entryA)
				if out["outcome"] != "refused" || out["reason"] != "signed_out" || w.waits(entryA) {
					t.Fatalf("outcome %v, waits %v", out, w.waits(entryA))
				}
				w.with(func() { w.refresh = "refresh-new" })
				w.login()
				w.pass(10 * time.Minute)
				if len(w.given) != 0 {
					t.Error("a new sign-in sent an answer the terminal had called lost")
				}
			})
		})
	}
}

// The refusal was of a login that somebody replaced while it was on its way.
func TestTerminalAnswerRefusedForTheLoginBefore(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		signIn := false
		w.with(func() {
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if signIn || !strings.HasSuffix(r.URL.Path, "/answers") {
					return nil
				}
				signIn = true
				w.must(auth.NewStorage(config.APIURL()).Save(&auth.Tokens{AccessToken: w.issue(), RefreshToken: w.refresh}))
				return problem(403, "mfa-session-confirmation-required", nil)
			}
		})
		w.lay(terminalAnswer(entryA))
		w.pass(10 * time.Second)
		if !signIn || len(w.given) != 1 || w.waits(entryA) || w.outcomeOf(entryA) != nil {
			t.Errorf("stored %d, waits %v, outcome %v", len(w.given), w.waits(entryA), w.outcomeOf(entryA))
		}
	})
}

// The outcome was written, then the machine stopped. The terminal said what it
// says, so the answer must not count after all.
func TestStopBetweenOutcomeAndDeletion(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		w.stop()
		w.lay(terminalAnswer(entryA))
		out := map[string]any{
			"outcome": "refused", "reason": "signed_out", "answered_from": nil, "question_key": theKey,
			"question_id": "W7", "companion_name": "Ada", "at": stamp(time.Now()),
		}
		w.must(ReplaceFile(w.files.outcome(entryA), []byte(mustJSON(out)), true))
		w.start()
		w.pass(time.Minute)
		if len(w.given) != 0 || w.waits(entryA) || w.outcomeOf(entryA) == nil {
			t.Errorf("stored %d, waits %v, outcome %v", len(w.given), w.waits(entryA), w.outcomeOf(entryA))
		}
	})
}

func TestUnreadableOutcomeHoldsItsAnswerBack(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		w.stop()
		w.lay(terminalAnswer(entryA))
		w.must(ReplaceFile(w.files.outcome(entryA), []byte(`{"outco`), false))
		w.start()
		w.pass(time.Minute)
		if len(w.given) != 0 || !w.waits(entryA) || w.logs("cannot be read; the answer stays") != 1 {
			t.Errorf("stored %d, waits %v", len(w.given), w.waits(entryA))
		}
	})
}

// Board, outcome, deletion: as long as one of them fails, the next does not come.
func TestOrderOfAnOutcome(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("no such folder there")
	}
	atTheQuestion(t, func(w *world) {
		w.with(func() {
			w.ask(theKey, "ship both?", laterAt)
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if strings.HasSuffix(r.URL.Path, "/state") {
					return problem(500, "internal", nil)
				}
				return nil
			}
		})
		w.lay(terminalAnswer(entryA))
		w.must(os.Chmod(w.files.terminalAnswers(), 0o500)) //nolint:gosec // a folder
		w.pass(time.Minute)
		if !w.waits(entryA) {
			t.Fatal("deleted without the board's new state")
		}
		w.with(func() { w.intercept = nil })
		w.pass(maxPause)
		if ask, _ := w.boardAsk(); ask != "ship both?" || !w.waits(entryA) {
			t.Fatalf("the board says %q; the answer waits %v without an outcome", ask, w.waits(entryA))
		}
		w.must(os.Chmod(w.files.terminalAnswers(), 0o700)) //nolint:gosec // a folder
		w.pass(maxPause)
		if w.outcomeOf(entryA)["outcome"] != "changed" || w.waits(entryA) {
			t.Errorf("outcome %v, waits %v", w.outcomeOf(entryA), w.waits(entryA))
		}
	})
}

// weside has the answer; a login lost after that does not make it one that did
// not arrive.
func TestStoredTerminalAnswerIsNotCalledRefused(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		w.with(func() {
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if strings.HasSuffix(r.URL.Path, "/state") {
					return problem(500, "internal", nil)
				}
				return nil
			}
		})
		w.lay(terminalAnswer(entryA))
		w.pass(3 * time.Second)
		if len(w.given) != 1 {
			t.Fatal("not stored")
		}
		w.logout()
		w.pass(maxPause)
		if w.outcomeOf(entryA) != nil || w.waits(entryA) {
			t.Errorf("outcome %v, waits %v", w.outcomeOf(entryA), w.waits(entryA))
		}
	})
}

// Neither a move of the board nor a refused document nor none at all holds an
// answer up.
func TestTerminalAnswerBesideTheBatch(t *testing.T) {
	for name, trouble := range map[string]func(w *world){
		"moved": func(w *world) {
			w.with(func() { w.owner, w.rev, w.movedAt = otherID, 0, "2000-01-01T10:00:00Z" })
		},
		"refused": func(w *world) {
			w.with(func() {
				w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
					if strings.HasSuffix(r.URL.Path, "/batches") {
						return problem(422, "validation-error", map[string]any{"place": nil, "field": "items"})
					}
					return nil
				}
			})
			w.write(w.newDoc(session("a", "idle")))
		},
		"no document": func(w *world) { w.must(os.Remove(w.files.document())) },
		"unknown version": func(w *world) {
			d := w.newDoc()
			d["schema_version"] = 99
			w.write(d)
		},
	} {
		t.Run(name, func(t *testing.T) {
			atTheQuestion(t, func(w *world) {
				trouble(w)
				w.pass(2 * time.Minute)
				batches := len(w.sent())
				w.lay(terminalAnswer(entryA))
				w.pass(5 * time.Second)
				_, state := w.boardAsk()
				if len(w.given) != 1 || w.waits(entryA) || state != "answered" {
					t.Errorf("stored %d, waits %v, board %q", len(w.given), w.waits(entryA), state)
				}
				if name == "moved" {
					w.pass(10 * time.Minute)
					if b := w.boardFile(); len(w.sent()) != batches || b.Reason == nil || b.Reason.Code != ReasonOtherMachine {
						t.Errorf("%d batches after the move, reason %+v", len(w.sent())-batches, b.Reason)
					}
				}
			})
		})
	}
}

// The outcome could not be written while the login was gone. Then nobody was told
// that the answer is lost, and the new login sends it.
func TestTerminalAnswerRefusedButNotTold(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("no such folder there")
	}
	atTheQuestion(t, func(w *world) {
		w.logout()
		w.lay(terminalAnswer(entryA))
		w.must(os.Chmod(w.files.terminalAnswers(), 0o500)) //nolint:gosec // a folder
		w.pass(time.Minute)
		w.login()
		w.must(os.Chmod(w.files.terminalAnswers(), 0o700)) //nolint:gosec // a folder
		w.pass(maxPause)
		if len(w.given) != 1 || w.waits(entryA) || w.outcomeOf(entryA) != nil {
			t.Errorf("stored %d, waits %v, outcome %v", len(w.given), w.waits(entryA), w.outcomeOf(entryA))
		}
	})
}

// Another account's login sends nothing and ends nothing, not even when that
// login is itself no longer good.
func TestTerminalAnswerWaitsForItsAccount(t *testing.T) {
	for _, revoked := range []bool{false, true} {
		t.Run(fmt.Sprintf("revoked %v", revoked), func(t *testing.T) {
			atTheQuestion(t, func(w *world) {
				w.with(func() { w.account = "account-two" })
				w.login()
				if revoked {
					w.with(func() { w.refresh = "gone" })
				}
				w.lay(terminalAnswer(entryA))
				w.pass(65 * time.Minute) // past the token's end
				if w.posts() != 0 || !w.waits(entryA) || w.outcomeOf(entryA) != nil {
					t.Fatalf("%d posts, waits %v, outcome %v", w.posts(), w.waits(entryA), w.outcomeOf(entryA))
				}
				w.with(func() { w.account = "account-one" })
				w.login()
				w.pass(5 * time.Second)
				if len(w.given) != 1 || w.waits(entryA) {
					t.Errorf("stored %d, waits %v", len(w.given), w.waits(entryA))
				}
			})
		})
	}
}

func TestTerminalAnswerFilesThatAreNotSent(t *testing.T) {
	whole := func(change func(map[string]any)) string {
		a := terminalAnswer(entryA)
		change(a)
		return mustJSON(a)
	}
	atTheQuestion(t, func(w *world) {
		for name, content := range map[string]string{
			"half written":     whole(func(map[string]any) {})[:90],
			"empty":            "",
			"another's id":     whole(func(a map[string]any) { a["client_answer_id"] = entryB }),
			"no question":      whole(func(a map[string]any) { delete(a, "question_key") }),
			"a dot":            whole(func(a map[string]any) { a["question_key"] = "." }),
			"two dots":         whole(func(a map[string]any) { a["question_key"] = ".." }),
			"no kind":          whole(func(a map[string]any) { delete(a, "kind") }),
			"no zone":          whole(func(a map[string]any) { a["answered_at"] = "2000-01-01T10:00:00" }),
			"a list of things": "[]",
		} {
			w.must(ReplaceFile(w.files.terminalAnswer(entryA), []byte(content), false))
			w.pass(5 * time.Second)
			if w.posts() != 0 || !w.waits(entryA) || w.outcomeOf(entryA) != nil {
				t.Errorf("%s: %d posts, waits %v", name, w.posts(), w.waits(entryA))
			}
		}
		stranger := filepath.Join(w.files.terminalAnswers(), "notes.json")
		w.must(ReplaceFile(stranger, []byte(whole(func(a map[string]any) { a["client_answer_id"] = "notes" })), false))
		w.pass(5 * time.Second)
		if w.posts() != 0 || !exists(stranger) {
			t.Error("a file without an id for a name was taken")
		}
		w.lay(terminalAnswer(entryA)) // now it is whole
		w.pass(5 * time.Second)
		if len(w.given) != 1 {
			t.Error("the whole file was not sent")
		}
	})
}

// weside has the answer and its file cannot be deleted: that must not turn into a
// request a second.
func TestTerminalAnswerThatCannotBeDeleted(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("no such folder there")
	}
	atTheQuestion(t, func(w *world) {
		w.lay(terminalAnswer(entryA))
		w.must(os.Chmod(w.files.terminalAnswers(), 0o500)) //nolint:gosec // a folder
		w.pass(10 * time.Minute)
		before := w.requested()
		w.pass(10 * time.Minute)
		if n := w.requested() - before; len(w.given) != 1 || n > 30 {
			t.Errorf("%d requests in ten minutes, stored %d times", n, len(w.given))
		}
		w.must(os.Chmod(w.files.terminalAnswers(), 0o700)) //nolint:gosec // a folder
		w.pass(maxPause)
		if w.waits(entryA) || w.outcomeOf(entryA) != nil || len(w.given) != 1 {
			t.Errorf("waits %v, stored %d times", w.waits(entryA), len(w.given))
		}
	})
}

// What is no word of weside's on the answer ends nothing, and waits as asked.
func TestTerminalAnswerIsTriedAgain(t *testing.T) {
	bare := func(status int) *http.Response { return reply(status, "<html>a proxy</html>") }
	for name, trouble := range map[string]func() *http.Response{
		"500":           func() *http.Response { return problem(500, "internal", nil) },
		"429":           func() *http.Response { return problem(429, "rate-limit-exceeded", nil) },
		"408":           func() *http.Response { return problem(408, "timeout", nil) },
		"about:blank":   func() *http.Response { return reply(403, map[string]any{"type": "about:blank", "status": 403}) },
		"401":           func() *http.Response { return problem(401, "not-authenticated", nil) }, // the login can be renewed
		"a proxy":       func() *http.Response { return bare(403) },
		"factor unread": func() *http.Response { return problem(403, "mfa-required", nil) },
	} {
		t.Run(name, func(t *testing.T) {
			atTheQuestion(t, func(w *world) {
				down := true
				w.with(func() {
					w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
						if down && strings.HasSuffix(r.URL.Path, "/answers") {
							return trouble()
						}
						return nil
					}
				})
				w.lay(terminalAnswer(entryA))
				w.pass(30 * time.Minute)
				if n := w.posts(); n < 5 || n > 20 {
					t.Errorf("%d tries in half an hour", n)
				}
				w.with(func() { down = false })
				w.pass(maxPause)
				if len(w.given) != 1 || w.waits(entryA) || w.outcomeOf(entryA) != nil {
					t.Errorf("stored %d, waits %v, outcome %v", len(w.given), w.waits(entryA), w.outcomeOf(entryA))
				}
			})
		})
	}
}

// One answer weside stumbles over keeps no other question's from going, and two
// to one question go in the order they were given.
func TestTerminalAnswersDoNotWaitForEachOther(t *testing.T) {
	const entryC = "33333333-3333-4333-8333-333333333333"
	atTheQuestion(t, func(w *world) {
		w.offline(func() {
			w.with(func() {
				w.ask("weside:8", "and this?", seenAt)
				w.intercept = func(_ *http.Request, body map[string]any) *http.Response {
					if body["client_answer_id"] == entryA {
						return problem(500, "internal", nil)
					}
					return nil
				}
			})
			w.lay(terminalAnswer(entryA))
			first, second := terminalAnswer(entryC), terminalAnswer(entryB)
			first["question_key"], first["kind"] = "weside:8", "followup"
			second["question_key"] = "weside:8"
			w.lay(first)
			w.pass(2 * time.Second)
			second["answered_at"] = stamp(time.Now())
			w.lay(second)
		})
		w.pass(maxPause)
		got := []any{}
		for _, a := range w.given {
			got = append(got, a["client_answer_id"], a["result"])
		}
		if want := []any{entryC, "applied", entryB, "applied"}; !slices.Equal(got, want) {
			t.Errorf("stored %v, want %v", got, want)
		}
		if !w.waits(entryA) {
			t.Error("the other one is gone")
		}
	})
}

// A question weside stumbles over has a pause of its own, however long it grew.
func TestTerminalAnswerDoesNotWaitOutAnothersPause(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		w.with(func() {
			w.ask("weside:8", "and this?", seenAt)
			w.intercept = func(_ *http.Request, body map[string]any) *http.Response {
				if body["client_answer_id"] == entryA {
					return problem(500, "internal", nil)
				}
				return nil
			}
		})
		w.lay(terminalAnswer(entryA))
		w.pass(30 * time.Minute)
		other := terminalAnswer(entryB)
		other["question_key"] = "weside:8"
		w.lay(other)
		w.pass(2 * time.Second)
		if len(w.given) != 1 || w.waits(entryB) {
			t.Error("it waits for the other question's pause")
		}
	})
}

// Taken back while the one before it was on its way.
func TestTerminalAnswerTakenBackIsNotSent(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		w.stop()
		w.with(func() {
			w.ask("weside:8", "and this?", seenAt)
			w.intercept = func(_ *http.Request, body map[string]any) *http.Response {
				if body["client_answer_id"] == entryA {
					w.must(os.Remove(w.files.terminalAnswer(entryB)))
				}
				return nil
			}
		})
		second := terminalAnswer(entryB)
		second["question_key"] = "weside:8"
		w.lay(terminalAnswer(entryA))
		w.lay(second)
		w.start()
		w.pass(time.Minute)
		if len(w.given) != 1 {
			t.Errorf("%d answers stored, want the first alone", len(w.given))
		}
	})
}

// Both were given offline. The second does not end the word on the first, which
// nobody can have read before it was written.
func TestOutcomeOutlivesAnAnswerGivenBeforeIt(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		w.offline(func() {
			w.lay(terminalAnswer(entryA))
			w.pass(2 * time.Second)
			second := terminalAnswer(entryB)
			second["kind"] = "followup"
			w.lay(second)
			w.with(func() { w.ask(theKey, "ship both?", laterAt) })
		})
		w.pass(time.Minute)
		if len(w.given) != 1 || w.waits(entryA) || w.outcomeOf(entryA)["outcome"] != "changed" {
			t.Errorf("stored %d, outcome of the first %v", len(w.given), w.outcomeOf(entryA))
		}
	})
}

// The board says closed before the answer is refused: the terminal still has to
// see that it did not arrive.
func TestOutcomeOfAClosedQuestionStandsForADay(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		w.with(func() { w.end(theKey, "answered") })
		w.pass(90 * time.Second)
		w.logout()
		w.lay(terminalAnswer(entryA))
		w.pass(time.Hour)
		if w.outcomeOf(entryA)["reason"] != "signed_out" {
			t.Errorf("outcome %v", w.outcomeOf(entryA))
		}
	})
}

// A slow server holds the stream up for one time limit, not for one a request.
// What is left out is who answered instead, never the outcome.
func TestSlowServerHoldsTheStreamUpOnlyOnce(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		w.with(func() {
			w.give(theKey, "app", map[string]any{"kind": "deny", "client_answer_id": "x"})
			w.slow = func(r *http.Request) time.Duration {
				if strings.Contains(r.URL.Path, "/questions") {
					return 10 * time.Second
				}
				return 0
			}
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if strings.HasSuffix(r.URL.Path, "/questions") {
					return reply(200, map[string]any{"questions": []any{}, "closed_before": "older"})
				}
				return nil
			}
		})
		w.lay(terminalAnswer(entryA))
		w.pass(2 * time.Second)
		w.with(func() { w.entries = append(w.entries, entry(entryB)) })
		w.pass(settleTime + 3*time.Second)
		if !exists(w.files.entry(entryB)) {
			t.Error("the stream is not read")
		}
		out := w.outcomeOf(entryA)
		if from, there := out["answered_from"]; out["outcome"] != "superseded" || from != nil || !there || w.waits(entryA) {
			t.Errorf("outcome %v, waits %v", out, w.waits(entryA))
		}
		if _, state := w.boardAsk(); state != "answered" || w.posts() != 1 || len(w.given) != 2 {
			t.Errorf("board says %q; %d posts, %d stored", state, w.posts(), len(w.given))
		}
	})
}

// The time is over after weside stored the answer and before the board is read:
// it is not sent again and not called refused.
func TestTimeOverAfterTheAnswerIsStored(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		w.with(func() {
			w.slow = func(r *http.Request) time.Duration {
				if strings.HasSuffix(r.URL.Path, "/answers") || strings.HasSuffix(r.URL.Path, "/state") {
					return 20 * time.Second
				}
				return 0
			}
		})
		w.lay(terminalAnswer(entryA))
		w.pass(35 * time.Second)
		if len(w.given) != 1 || !w.waits(entryA) {
			t.Fatalf("stored %d, waits %v before the board was read", len(w.given), w.waits(entryA))
		}
		w.pass(time.Minute)
		if w.posts() != 1 || len(w.given) != 1 || w.waits(entryA) || w.outcomeOf(entryA) != nil {
			t.Errorf("%d posts, stored %d, waits %v, outcome %v", w.posts(), len(w.given), w.waits(entryA), w.outcomeOf(entryA))
		}
	})
}

// The board moved away and back. An answer's look at it already shows the move in
// the board file; the entry of before is stopped all the same.
func TestBoardReadForAnAnswerHidesNoMove(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		const movedAt = "2000-01-02T00:00:00Z"
		w.with(func() { w.entries = append(w.entries, entry(entryA)) })
		w.pass(16 * time.Second)
		w.with(func() { w.entries, w.movedAt = nil, movedAt })
		w.lay(terminalAnswer(entryB))
		w.pass(2 * time.Second)
		head, _ := w.boardFile().State["board"].(map[string]any)
		if head["moved_at"] != movedAt || !exists(w.files.entry(entryA)) {
			t.Fatalf("moved_at %v, entry there %v: this shows nothing", head["moved_at"], exists(w.files.entry(entryA)))
		}
		w.pass(16 * time.Second) // a heartbeat
		if exists(w.files.entry(entryA)) || !exists(w.files.stoppedEntry(entryA)) {
			t.Error("the entry of before the move can still be applied")
		}
	})
}

// 429 is said to all: no answer goes before its time is over.
func TestRetryAfterHoldsEveryTerminalAnswer(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		w.with(func() {
			w.ask("weside:8", "and this?", seenAt)
			w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
				if !strings.HasSuffix(r.URL.Path, "/answers") {
					return nil
				}
				w.intercept = nil
				resp := problem(429, "rate-limit-exceeded", nil)
				resp.Header.Set("Retry-After", "120")
				return resp
			}
		})
		second := terminalAnswer(entryB)
		second["question_key"] = "weside:8"
		w.lay(terminalAnswer(entryA))
		w.pass(2 * time.Second)
		w.lay(second)
		w.pass(115 * time.Second)
		early := w.posts()
		w.pass(10 * time.Second)
		if early != 1 || len(w.given) != 2 {
			t.Errorf("%d posts within Retry-After, %d stored after it", early, len(w.given))
		}
	})
}

// The app answered days ago: the first page no longer holds that question.
func TestTerminalAnswerLearnsLateWhoAnswered(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		w.offline(func() {
			w.lay(terminalAnswer(entryA))
			w.with(func() {
				w.give(theKey, "app", map[string]any{"kind": "accept", "client_answer_id": "x"})
				w.intercept = func(r *http.Request, _ map[string]any) *http.Response {
					if strings.HasSuffix(r.URL.Path, "/questions") && r.URL.Query().Get("closed_before") != "older +1" {
						return reply(200, map[string]any{"questions": []any{}, "closed_before": "older +1"})
					}
					return nil
				}
			})
		})
		w.pass(time.Minute)
		if out := w.outcomeOf(entryA); out["outcome"] != "superseded" || out["answered_from"] != "app" {
			t.Errorf("outcome %v", out)
		}
	})
}

func TestOutcomesGoWhenTheyAreOver(t *testing.T) {
	atTheQuestion(t, func(w *world) {
		put := func(id, outcome string, age time.Duration) {
			w.must(ReplaceFile(w.files.outcome(id), []byte(mustJSON(map[string]any{
				"outcome": outcome, "reason": nil, "answered_from": nil, "question_key": theKey,
				"question_id": "W7", "companion_name": "Ada", "at": stamp(time.Now().Add(-age)),
			})), true))
		}
		stands := func(id string, want bool) {
			t.Helper()
			if exists(w.files.outcome(id)) != want {
				t.Errorf("the outcome stands: %v, want %v", !want, want)
			}
		}
		put(entryB, "refused", 48*time.Hour)
		w.pass(30 * time.Second)
		stands(entryB, true) // the question is still open
		put(entryA, "superseded", 24*time.Hour-time.Minute)
		w.pass(30 * time.Second)
		stands(entryA, true)
		w.pass(2 * time.Minute)
		stands(entryA, false)
		stands(entryB, true)
		w.with(func() { w.end(theKey, "answered") })
		w.pass(time.Minute)
		stands(entryB, false)

		w.with(func() { w.ask(theKey, "ship both?", laterAt) })
		w.pass(time.Minute)
		put(entryA, "changed", 0)
		w.pass(time.Minute)
		stands(entryA, true)
		again := terminalAnswer(entryB)
		again["kind"] = "followup" // leaves the question open
		w.lay(again)
		w.pass(5 * time.Second)
		stands(entryA, false)
	})
}

func TestTerminalAnswerFilesArePrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no modes there")
	}
	atTheQuestion(t, func(w *world) {
		w.with(func() { w.end(theKey, "withdrawn") })
		w.lay(terminalAnswer(entryA))
		w.pass(5 * time.Second)
		for path, want := range map[string]os.FileMode{w.files.outcome(entryA): 0o600, w.files.terminalAnswers(): 0o700} {
			info, err := os.Stat(path)
			w.must(err)
			if got := info.Mode().Perm(); got != want {
				t.Errorf("%s has mode %o, want %o", filepath.Base(path), got, want)
			}
		}
	})
}
