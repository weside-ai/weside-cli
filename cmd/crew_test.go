package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// crewServer serves a board heard an hour ago and records the moves to it.
func crewServer(t *testing.T, state string, move http.HandlerFunc) (home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("WESIDE_TOKEN", "test-token")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/crew/41/state", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(state)) })
	mux.HandleFunc("POST /api/v2/crew/41/move", move)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"type":"https://api.weside.ai/errors/circle-not-found","detail":"Circle not found."}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	viper.Set("api_url", srv.URL)
	prevStdin := stdinReader
	t.Cleanup(func() {
		viper.Set("api_url", "")
		stdinReader, crewMoveYes = prevStdin, false
	})
	return home
}

const heardBoard = `{"cursor":"c","board":{"heard_at":"2000-01-01T09:00:00Z"},"sources":{},"items":[]}`

func TestCrewMove(t *testing.T) {
	var asked []string
	home := crewServer(t, heardBoard, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		asked = append(asked, body["document_id"])
		_, _ = w.Write([]byte(`{"ended":2}`))
	})
	path := filepath.Join(home, ".weside", "crew", "document_id")

	stdinReader = strings.NewReader("\n")
	out, err := runRootErr(t, "crew", "move", "41")
	if err == nil || len(asked) != 0 {
		t.Fatalf("moved without a yes: %v, %v", err, asked)
	}
	for _, want := range []string{"last heard at 2000-01-01T09:00:00Z", "do not arrive", "stays unclear whether they took effect", "[y/N]"} {
		if !strings.Contains(out, want) {
			t.Errorf("the question lacks %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("a refused question left an id behind")
	}

	stdinReader = strings.NewReader("y\n")
	runRoot(t, "crew", "move", "41")
	first, err := os.Stat(path)
	if err != nil || len(asked) != 1 || len(asked[0]) < 8 {
		t.Fatalf("the id was not made and sent: %v, %v", err, asked)
	}

	// Again, as after a lost answer: the same id, and the file is written anew,
	// which is what the carrier waits for.
	stdinReader = strings.NewReader("")
	runRoot(t, "crew", "move", "41", "--yes")
	second, err := os.Stat(path)
	if err != nil || len(asked) != 2 || asked[1] != asked[0] {
		t.Fatalf("the second move: %v, %v", err, asked)
	}
	if os.SameFile(first, second) {
		t.Error("the id's file was not written anew")
	}
}

// A move that fails leaves the id's file as it was, and says when it may have
// happened all the same.
func TestCrewMoveKeepsTheFileUntilTheAnswer(t *testing.T) {
	refuse := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
	}
	for name, tt := range map[string]struct {
		file   string // "" is a missing one
		answer http.HandlerFunc
		unsure bool
	}{
		"504":                     {"machine-one\n", refuse(504), true},
		"502, damaged id":         {"no id!\n", refuse(502), true},
		"504, no id":              {"", refuse(504), true},
		"lost answer, damaged id": {"no id!\n", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, true},
		"403, damaged id":         {"no id!\n", refuse(403), false},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex // a lost answer leaves its handler behind
			var sent []string
			fail := true
			home := crewServer(t, heardBoard, func(w http.ResponseWriter, r *http.Request) {
				var body map[string]string
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				defer mu.Unlock()
				sent = append(sent, body["document_id"])
				if fail {
					tt.answer(w, r)
					return
				}
				_, _ = w.Write([]byte(`{"ended":0}`))
			})
			path := filepath.Join(home, ".weside", "crew", "document_id")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if tt.file != "" {
				if err := os.WriteFile(path, []byte(tt.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := os.Stat(path)
			_, err := runRootErr(t, "crew", "move", "41", "--yes")
			if err == nil {
				t.Fatal("a failed move reports success")
			}
			if got := strings.Contains(err.Error(), "may have moved") && strings.Contains(err.Error(), "again is safe"); got != tt.unsure {
				t.Errorf("the error is %q", err)
			}
			after, _ := os.Stat(path)
			if before == nil && after != nil || before != nil && !os.SameFile(before, after) {
				t.Error("the id's file changed without a move")
			}

			mu.Lock()
			fail = false
			mu.Unlock()
			runRoot(t, "crew", "move", "41", "--yes")
			data, err := os.ReadFile(path)
			mu.Lock()
			defer mu.Unlock()
			if err != nil || len(sent) != 2 || sent[0] != sent[1] || strings.TrimSpace(string(data)) != sent[1] {
				t.Errorf("the repeat sent %v, the file holds %q", sent, data)
			}
			if left, _ := os.ReadDir(filepath.Dir(path)); len(left) != 1 {
				t.Errorf("%d files beside the id", len(left)-1)
			}
		})
	}
}

func TestCrewServeSendsNoTokenInTheClear(t *testing.T) {
	crewServer(t, heardBoard, func(http.ResponseWriter, *http.Request) {})
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // whoever gets past the check ends at once
	for url, refused := range map[string]bool{
		"http://api.weside.ai": true, "HTTP://crew.test": true, "crew.test": true, "http://localhost.crew.test": true,
		"https://crew.test": false, "http://localhost:8000": false, "http://127.0.0.1:8000": false, "http://[::1]:8000": false,
	} {
		viper.Set("api_url", url)
		cmd := &cobra.Command{}
		cmd.SetContext(ctx)
		crewStateDir = t.TempDir()
		err := crewServeCmd.RunE(cmd, []string{"41"})
		crewStateDir = ""
		if got := err != nil && strings.Contains(err.Error(), "https"); got != refused {
			t.Errorf("crew serve against %s = %v", url, err)
		}
	}
}

func TestCrewServeEndsForAnotherAPI(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	write := func(text string) {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", t.TempDir())
	viper.Reset()
	t.Cleanup(viper.Reset)
	write("api_url: https://one.test\n")
	viper.SetConfigFile(file)
	if err := viper.ReadInConfig(); err != nil {
		t.Fatal(err)
	}
	crewAccount = "account-one"
	t.Cleanup(func() { crewAccount = "" })
	opts, err := crewOptions(41, nil)
	if err == nil && (opts.Account != "account-one" || opts.SignedIn == nil) {
		t.Errorf("the carrier is told account %q", opts.Account)
	}
	if err != nil || opts.ConfigFile != file {
		t.Fatalf("crewOptions() watches %q, %v", opts.ConfigFile, err)
	}
	write("api_url: https://one.test\ndefault_companion: ada\n")
	if opts.Reload() {
		t.Error("another companion ends the carrier")
	}
	write("api_url: https://two.test\n")
	if !opts.Reload() {
		t.Error("another API does not end it")
	}
}

func TestCrewOfSomeoneElse(t *testing.T) {
	crewServer(t, heardBoard, func(http.ResponseWriter, *http.Request) { t.Error("moved") })
	for _, args := range [][]string{{"crew", "move", "42", "--yes"}, {"crew", "state", "42"}} {
		if _, err := runRootErr(t, args...); err == nil || err.Error() != "there is no such circle" {
			t.Errorf("%v = %v", args, err)
		}
	}
	for _, arg := range []string{"0", "crew", "1x", "7/state"} {
		if _, err := runRootErr(t, "crew", "state", arg); err == nil || !strings.Contains(err.Error(), "no circle id") {
			t.Errorf("crew state %q = %v", arg, err)
		}
	}
}

func TestCrewMoveWithoutABoard(t *testing.T) {
	crewServer(t, `{"cursor":"c","board":null,"sources":{},"items":[]}`, func(http.ResponseWriter, *http.Request) { t.Error("moved") })
	if _, err := runRootErr(t, "crew", "move", "41", "--yes"); err == nil || !strings.Contains(err.Error(), "no board yet") {
		t.Errorf("crew move = %v", err)
	}
}

func TestCrewStateEscapesControls(t *testing.T) {
	crewServer(t, `{"cursor":"c","board":{"heard_at":"2000-01-01T09:00:00Z","silent":true},
		"sources":{"claude":{"read":false,"gap":"failed","collected_at":null}},
		"items":[{"kind":"session","key":"a","facts":{"name":"ada","activity":"working"},"text":{"doing":"\u001b[2Jtests"}},
		         {"kind":"question","key":"q","facts":{},"text":null}]}`, func(http.ResponseWriter, *http.Request) {})
	out := captureStdout(t, func() error { _, err := runRootErr(t, "crew", "state", "41"); return err })
	for _, want := range []string{"silent, last heard", "no: failed", "ada", "tests", "1 question"} {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
	if bytes.ContainsRune([]byte(out), 0x1b) {
		t.Errorf("a control character reached the terminal: %q", out)
	}
}
