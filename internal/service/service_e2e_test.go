//go:build e2e && (linux || darwin)

package service

// The built CLI on a real system against a fake weside. Without a manager it
// runs anywhere, in a home of its own:
//
//	go test -tags e2e ./internal/service -run TestSystem
//
// With E2E_MANAGER=systemd or launchd it uses the real home of this user and the
// system's own services: only on a machine made for it (service.yml).

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "e2e-collector" {
		standIn(os.Args[2])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "e2e-sleep" {
		time.Sleep(time.Hour)
		return
	}
	os.Exit(m.Run())
}

const entryID = "11111111-1111-4111-8111-111111111111"

// standIn is the collector of these tests: it holds a lock, writes the document
// each second, applies an entry once and starts a program that stays in its group
// and one that leaves it.
func standIn(stateDir string) {
	dir := filepath.Join(stateDir, "crew")
	_ = os.MkdirAll(dir, 0o700)
	note := func(name, text string) {
		f, _ := os.OpenFile(filepath.Join(stateDir, name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		_, _ = fmt.Fprintln(f, text)
		_ = f.Close()
	}
	note("runs", fmt.Sprint(os.Getpid()))
	for _, detach := range []bool{false, true} {
		cmd := exec.Command(os.Args[0], "e2e-sleep")
		name := "attached"
		if detach {
			name, cmd.SysProcAttr = "detached", &syscall.SysProcAttr{Setsid: true}
		}
		if err := cmd.Start(); err == nil {
			note(name, fmt.Sprint(cmd.Process.Pid))
		}
	}
	home, _ := os.UserHomeDir()
	idFile := filepath.Join(home, ".weside", "crew", "document_id")
	if _, err := os.Stat(idFile); err != nil {
		_ = os.WriteFile(idFile, []byte(fmt.Sprintf("machine-%d\n", time.Now().UnixNano())), 0o600)
	}
	entry := filepath.Join(dir, "41.entries", entryID)
	for {
		id, _ := os.ReadFile(idFile)
		doc, _ := json.Marshal(map[string]any{
			"schema_version": 1, "document_id": strings.TrimSpace(string(id)), "items": []any{map[string]any{ // it changes all the time, so batches follow each other quickly
				"kind": "session", "key": "a", "source": "claude", "facts": map[string]any{"n": time.Now().Unix()}, "text": map[string]any{},
			}},
			"sources": map[string]any{"claude": map[string]any{"read": true}},
		})
		_ = writeJSON(filepath.Join(dir, "41.json"), json.RawMessage(doc))
		if _, err := os.Stat(entry + ".json"); err == nil {
			if _, err := os.Stat(entry + ".result.json"); err != nil {
				note("applied", entryID)
				_ = writeJSON(entry+".result.json", map[string]any{"result": "applied", "at": time.Now().UTC().Format(time.RFC3339), "detail": nil})
			}
		}
		time.Sleep(time.Second)
	}
}

// fakeWeside keeps as much of the board's contract as a carrier needs.
type fakeWeside struct {
	mu      sync.Mutex
	batches []time.Time
	ids     []string // document ids seen
	auth    []string // tokens seen
	entry   bool     // to be handed out
	results int
}

func (f *fakeWeside) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	answer := func(v any) { w.Header().Set("Content-Type", "application/json"); _ = json.NewEncoder(w).Encode(v) }
	f.mu.Lock()
	if token := r.Header.Get("Authorization"); !slices.Contains(f.auth, token) {
		f.auth = append(f.auth, token)
	}
	f.mu.Unlock()
	board := map[string]any{"moved_at": nil, "refused": nil}
	switch strings.TrimPrefix(r.URL.Path, "/api/v2/crew") {
	case "":
		answer(map[string]any{"accepts": map[string]any{"accepts_version": "v1", "kinds": map[string]any{"session": map[string]any{"facts": []string{"n"}}}, "nested": map[string]any{}}})
	case "/41/state":
		answer(map[string]any{"cursor": "c", "board": board, "sources": map[string]any{}, "items": []any{}})
	case "/41/changes":
		answer(map[string]any{"changes": []any{}, "cursor": "c", "complete": true, "more": false, "sources": map[string]any{}, "board": board})
	case "/41/batches":
		var body struct {
			DocumentID string           `json:"document_id"`
			Revision   int              `json:"revision"`
			Receipts   []string         `json:"receipts"`
			Results    []map[string]any `json:"results"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.batches = append(f.batches, time.Now())
		if !slices.Contains(f.ids, body.DocumentID) {
			f.ids = append(f.ids, body.DocumentID)
		}
		if len(body.Receipts) > 0 {
			f.entry = false
		}
		f.results += len(body.Results)
		f.mu.Unlock()
		answer(map[string]any{"revision": body.Revision, "cursor": "c"})
	case "/41/stream":
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			f.mu.Lock()
			entry := f.entry
			f.mu.Unlock()
			if entry {
				_, _ = fmt.Fprintf(w, "event: entry\ndata: {\"entry_id\":%q,\"kind\":\"answer\",\"target\":null,\"text\":null}\n\n", entryID)
			}
			_, _ = fmt.Fprint(w, "event: heartbeat\ndata: {\"cursor\":\"c\",\"accepts_version\":\"v1\"}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeWeside) sent() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.batches)
}

// loginFile is what `weside auth login` stores; nobody checks its signature.
func loginFile() []byte {
	claims := base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"sub":"account-one","exp":%d}`, time.Now().Add(24*time.Hour).Unix()))
	return fmt.Appendf(nil, `{"access_token":"stored.%s.sig"}`, claims)
}

func buildCLI(t *testing.T, dir, version string) string {
	t.Helper()
	if dir := os.Getenv("E2E_PROGRAMS"); dir != "" {
		return filepath.Join(dir, "weside-"+version)
	}
	path := filepath.Join(dir, "weside-"+version)
	cmd := exec.Command("go", "build", "-ldflags", "-X github.com/weside-ai/weside-cli/cmd.version="+version, "-o", path, "../..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building: %v\n%s", err, out)
	}
	return path
}

type realSystem struct {
	t       *testing.T
	home    string
	state   string
	program string
	api     string
	manager string
}

func (s *realSystem) command(args ...string) *exec.Cmd {
	cmd := exec.Command(s.program, args...)
	cmd.Env = []string{"HOME=" + s.home, "PATH=" + filepath.Dir(s.program) + ":/usr/bin:/bin:/usr/sbin:/sbin", "WESIDE_TOKEN=token-of-the-shell", "USER=" + os.Getenv("USER")}
	return cmd
}

func (s *realSystem) weside(args ...string) (string, error) {
	out, err := s.command(args...).CombinedOutput()
	s.t.Logf("weside %s: %v\n%s", strings.Join(args, " "), err, out)
	return string(out), err
}

func (s *realSystem) must(args ...string) string {
	s.t.Helper()
	out, err := s.weside(args...)
	if err != nil {
		s.t.Fatal(err)
	}
	return out
}

func (s *realSystem) install() string {
	s.t.Helper()
	self, err := os.Executable()
	must(s.t, err)
	return s.must("--api-url", s.api, "crew", "service", "install", "--crew-dir", s.home, "--state-dir", s.state, "--", self, "e2e-collector", s.state)
}

func (s *realSystem) status() Status {
	s.t.Helper()
	out, _ := s.command("--json", "crew", "service", "status").Output()
	var st Status
	if err := json.Unmarshal(out, &st); err != nil {
		s.t.Fatalf("status prints no object: %v\n%s", err, out)
	}
	return st
}

func (s *realSystem) within(limit time.Duration, what string, ok func() bool) {
	s.t.Helper()
	began := time.Now()
	if !waitFor(limit, func() bool { return ok() || func() bool { time.Sleep(200 * time.Millisecond); return false }() }) {
		out, _ := s.command("crew", "service", "log").CombinedOutput()
		st, _ := s.command("crew", "service", "status").CombinedOutput()
		s.t.Fatalf("not within %v: %s\n%s\n%s", limit, what, st, out)
	}
	s.t.Logf("%s: after %v", what, time.Since(began).Round(100*time.Millisecond))
}

// pids the stand-in noted under a name, oldest first.
func (s *realSystem) pids(name string) []int {
	data, _ := os.ReadFile(filepath.Join(s.state, name))
	var pids []int
	for _, word := range strings.Fields(string(data)) {
		var pid int
		if _, err := fmt.Sscan(word, &pid); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

func living(pids []int) (alive []int) {
	for _, pid := range pids {
		if startOf(pid) != "" {
			alive = append(alive, pid)
		}
	}
	return alive
}

func (s *realSystem) children() state {
	var st state
	_ = readJSON(filepath.Join(s.home, ".weside", "crew", "service.state.json"), &st)
	return st
}

func (s *realSystem) carrier() process {
	children := s.children().Children
	for i := range children {
		if children[i].Circle == 41 {
			return children[i].Process
		}
	}
	return process{}
}

// nothingLeft: collector, carrier and all in their groups are gone, what left the group is not.
func (s *realSystem) nothingLeft(when string, carrier process) {
	s.t.Helper()
	if left := append(living(s.pids("runs")), living(s.pids("attached"))...); len(left) > 0 || carrier.alive() {
		s.t.Errorf("%s: %v still run, the carrier %v", when, left, carrier.alive())
	}
	if len(living(s.pids("detached"))) == 0 {
		s.t.Errorf("%s: the detached program was ended", when)
	}
}

func TestSystem(t *testing.T) {
	s := &realSystem{t: t, manager: os.Getenv("E2E_MANAGER")}
	begins := map[string]string{"": BeginsManual, "systemd": BeginsBoot, "launchd": BeginsLogin}[s.manager]
	if when := os.Getenv("E2E_BEGINS"); when != "" {
		begins = when
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	s.home = scratch
	if s.manager != "" {
		s.home, err = os.UserHomeDir()
		must(t, err)
		if _, err := os.Stat(filepath.Join(s.home, ".weside")); err == nil {
			t.Fatal("this machine is somebody's: ~/.weside is there")
		}
	} else if _, err := os.Stat("/run/systemd/system"); err == nil {
		t.Skip("a machine with systemd; only with E2E_MANAGER=systemd, on one made for it")
	}
	s.state = filepath.Join(scratch, "state")
	one, two := buildCLI(t, scratch, "1.0.0"), buildCLI(t, scratch, "2.0.0")
	s.program = filepath.Join(scratch, "weside")
	replace := func(with string) {
		data, err := os.ReadFile(with)
		must(t, err)
		must(t, os.WriteFile(s.program+".new", data, 0o700)) //nolint:gosec // a program
		must(t, os.Rename(s.program+".new", s.program))
	}
	replace(one)
	board := &fakeWeside{entry: true}
	server := httptest.NewServer(board)
	defer server.CloseClientConnections()
	s.api = server.URL
	must(t, os.MkdirAll(filepath.Join(s.home, ".weside"), 0o700))
	must(t, os.WriteFile(filepath.Join(s.home, ".weside", "credentials-dev.json"), loginFile(), 0o600))
	t.Cleanup(func() {
		_, _ = s.weside("crew", "service", "uninstall")
		for _, pid := range living(s.pids("detached")) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	if st := s.status(); st.Service != NotInstalled {
		t.Fatalf("before the install: %+v", st)
	}

	// AC 1
	began := time.Now()
	s.install()
	s.within(2*time.Minute, "the board reaches weside", func() bool { return board.sent() > 0 })
	s.within(time.Minute, "an answer arrives and its result goes back", func() bool {
		board.mu.Lock()
		defer board.mu.Unlock()
		return board.results == 1
	})
	s.within(30*time.Second, "status says that all is well", func() bool { return s.status().OK })
	if took := time.Since(began); took > 2*time.Minute {
		t.Errorf("it took %v", took)
	}
	if st := s.status(); st.Begins.When != begins || st.VersionRunning != "1.0.0" || st.Crews[0].APIURL != s.api {
		t.Errorf("status %+v, begins %+v", st, st.Begins)
	}
	if _, err := s.weside("crew", "service", "status"); err != nil {
		t.Errorf("status exits with %v", err)
	}
	id, err := os.ReadFile(filepath.Join(s.home, ".weside", "crew", "document_id"))
	must(t, err)

	running := func(what string, runs int, before process) {
		t.Helper()
		s.within(3*time.Minute, what, func() bool {
			c := s.carrier()
			return len(s.pids("runs")) >= runs && c.alive() && c != before && s.status().OK
		})
		time.Sleep(3 * time.Second)
		if all := s.pids("runs"); len(all) != runs || len(living(all)) != 1 {
			t.Errorf("%s: the collector was started %d times, want %d; %d run", what, len(all), runs, len(living(all)))
		}
		if len(living(s.pids("attached"))) != 1 {
			t.Errorf("%s: %d attached programs", what, len(living(s.pids("attached"))))
		}
		sent := board.sent()
		s.within(90*time.Second, "it sends again", func() bool { return board.sent() > sent })
	}

	// AC 9: a child dies.
	carrier := s.carrier()
	must(t, syscall.Kill(s.pids("runs")[0], syscall.SIGKILL))
	s.within(time.Minute, "a killed collector comes back", func() bool { return len(s.pids("runs")) == 2 })
	if s.carrier() != carrier {
		t.Error("the carrier was started anew for it")
	}
	must(t, syscall.Kill(carrier.PID, syscall.SIGKILL))
	running("a killed carrier comes back", 2, carrier)

	// AC 9: the CLI is updated.
	carrier = s.carrier()
	replace(two)
	running("the new CLI runs", 3, carrier)
	if st := s.status(); st.VersionRunning != "2.0.0" || st.VersionInstalled != "2.0.0" {
		t.Errorf("after the update %s runs, %s is installed", st.VersionRunning, st.VersionInstalled)
	}

	// AC 9: the service is killed.
	carrier = s.carrier()
	must(t, syscall.Kill(s.children().Service.PID, syscall.SIGKILL))
	if s.manager == "" {
		s.must("crew", "service", "start")
	}
	running("a killed service comes back", 4, carrier)

	// AC 5: stop.
	carrier = s.carrier()
	if out := s.must("crew", "service", "stop"); !strings.Contains(out, "detached itself goes on") {
		t.Errorf("stop says %q", out)
	}
	s.nothingLeft("after stop", carrier)
	sent := board.sent()
	s.must("crew", "service", "start", "--at-boot")
	if out := s.install(); !strings.Contains(out, "still stopped") {
		t.Errorf("install after a stop says %q", out)
	}
	time.Sleep(15 * time.Second)
	if n := board.sent() - sent; n != 0 || len(s.pids("runs")) != 4 {
		t.Errorf("%d batches and %d starts after the stop", n, len(s.pids("runs"))-4)
	}
	if st := s.status(); st.Service != Stopped || st.OK {
		t.Errorf("status after the stop %+v", st)
	}
	s.must("crew", "service", "start")
	running("start takes the stop back", 5, carrier)

	// AC 5: Ctrl-C on `run`. A service that was asked to end stays ended.
	carrier = s.carrier()
	service := s.children().Service
	must(t, syscall.Kill(service.PID, syscall.SIGTERM))
	s.within(30*time.Second, "the service ends", func() bool { return !service.alive() })
	s.nothingLeft("after TERM", carrier)
	run := s.command("crew", "service", "run")
	var said bytes.Buffer
	run.Stdout, run.Stderr = &said, &said
	must(t, run.Start())
	running("run in the foreground", 6, carrier)
	carrier = s.carrier()
	must(t, run.Process.Signal(os.Interrupt))
	if err := run.Wait(); err != nil {
		t.Errorf("run ends with %v\n%s", err, said.String())
	}
	s.nothingLeft("after Ctrl-C", carrier)

	// AC 6
	s.must("crew", "service", "start")
	running("start once more", 7, carrier)
	carrier = s.carrier()
	out := s.must("crew", "service", "uninstall")
	for _, want := range []string{"sign-in", "id", "local files", "in weside stays there", "weside auth logout"} {
		if !strings.Contains(out, want) {
			t.Errorf("uninstall does not mention %q", want)
		}
	}
	s.nothingLeft("after uninstall", carrier)
	left, err := os.ReadDir(filepath.Join(s.home, ".weside", "crew"))
	must(t, err)
	for _, e := range left {
		if strings.HasPrefix(e.Name(), "service") {
			t.Errorf("%s is left", e.Name())
		}
	}
	units := New(s.home, "", nil)
	for _, m := range units.managers() {
		if err := m.remove(); err != nil {
			t.Errorf("%s: %v", m.name(), err)
		}
	}
	s.noUnit()

	now, err := os.ReadFile(filepath.Join(s.home, ".weside", "crew", "document_id"))
	must(t, err)
	board.mu.Lock()
	defer board.mu.Unlock()
	if !bytes.Equal(now, id) || len(board.ids) != 1 {
		t.Errorf("the machine's id changed: %q, %q, weside saw %v", id, now, board.ids)
	}
	if applied, _ := os.ReadFile(filepath.Join(s.state, "applied")); string(applied) != entryID+"\n" || board.results != 1 {
		t.Errorf("the entry was applied %q, %d results", applied, board.results)
	}
	for _, token := range board.auth {
		if strings.Contains(token, "token-of-the-shell") {
			t.Error("the token of the installing shell reached weside")
		}
	}
}

func (s *realSystem) noUnit() {
	s.t.Helper()
	switch s.manager {
	case "systemd":
		if out, err := runSystem("systemctl", "--user", "cat", unitFor["systemd"]); err == nil {
			s.t.Errorf("systemd still knows it:\n%s", out)
		}
	case "launchd":
		if out, err := runSystem("launchctl", "print", fmt.Sprintf("gui/%d/%s", os.Getuid(), unitFor["launchd"])); err == nil {
			s.t.Errorf("launchd still knows it:\n%s", out)
		}
	}
}

var unitFor = map[string]string{"systemd": "weside-crew.service", "launchd": "ai.weside.crew"}

// TestContainer runs TestSystem on a machine with systemd, once where a person may
// let services run without a sign-in and once where not, and restarts the first.
func TestContainer(t *testing.T) {
	if os.Getenv("E2E_CONTAINER") == "" {
		t.Skip("needs docker and a privileged container; set E2E_CONTAINER=yes")
	}
	programs := t.TempDir()
	buildCLI(t, programs, "1.0.0")
	buildCLI(t, programs, "2.0.0")
	self, err := os.Executable()
	must(t, err)
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	machine := func(t *testing.T, name, packages string) {
		docker("build", "-q", "-t", "weside-e2e-"+name, "--build-arg", "PACKAGES="+packages, "-f", "testdata/systemd.Dockerfile", "testdata")
		docker("run", "-d", "--name", name, "--privileged", "--add-host", "weside.test:host-gateway", "weside-e2e-"+name)
		t.Cleanup(func() {
			if t.Failed() {
				out, _ := exec.Command("docker", "exec", name, "journalctl", "--no-pager", "-n", "200").CombinedOutput()
				t.Logf("%s", out)
			}
			_ = exec.Command("docker", "rm", "-f", name).Run()
		})
		booted := func() bool {
			out, _ := exec.Command("docker", "exec", name, "systemctl", "is-system-running").Output()
			return bytes.HasPrefix(out, []byte("running")) || bytes.HasPrefix(out, []byte("degraded"))
		}
		if !waitFor(time.Minute, booted) {
			t.Fatal("the container did not boot")
		}
		docker("exec", name, "mkdir", "-p", "/e2e")
		docker("cp", self, name+":/e2e/test")
		docker("cp", programs+"/.", name+":/e2e/")
		docker("exec", name, "chmod", "-R", "a+rx", "/e2e")
	}
	inside := func(t *testing.T, name, begins string) {
		out, err := exec.Command("docker", "exec", "-u", "ada", "-e", "HOME=/home/ada", "-e", "USER=ada", "-e", "E2E_MANAGER=systemd",
			"-e", "E2E_PROGRAMS=/e2e", "-e", "E2E_BEGINS="+begins, "-w", "/home/ada", name,
			"/e2e/test", "-test.v", "-test.run", "^TestSystem$", "-test.timeout", "20m").CombinedOutput()
		t.Logf("%s", out)
		if err != nil {
			t.Error(err)
		}
	}

	t.Run("no lingering", func(t *testing.T) {
		machine(t, "e2e-signed-in", "")
		// Somebody is signed in all the time; nothing may be promised beyond that.
		docker("exec", "-d", "e2e-signed-in", "su", "-l", "ada", "-c", "sleep infinity")
		inside(t, "e2e-signed-in", BeginsSignedIn)
	})
	t.Run("lingering", func(t *testing.T) {
		machine(t, "e2e-linger", "polkitd")
		inside(t, "e2e-linger", BeginsBoot)
		restart(t, "e2e-linger", docker)
	})
}

// AC 2 and 5: a restart without a sign-in, with the network connected late.
func restart(t *testing.T, name string, docker func(args ...string) string) {
	board := &fakeWeside{}
	listener := listenEverywhere(t)
	server := httptest.NewUnstartedServer(board)
	_ = server.Listener.Close()
	server.Listener = listener
	server.TLS = certificateFor(t, "weside.test")
	server.StartTLS()
	defer server.CloseClientConnections()
	port := portOf(listener)
	api := fmt.Sprintf("https://weside.test:%d", port)

	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "ca.pem"), rootOf(server.TLS), 0o644)) //nolint:gosec // public
	must(t, os.WriteFile(filepath.Join(dir, "login.json"), loginFile(), 0o644))    //nolint:gosec // of nobody
	docker("cp", dir+"/.", name+":/e2e/")
	as := func(args ...string) (string, error) {
		out, err := exec.Command("docker", append([]string{"exec", "-u", "ada", "-e", "HOME=/home/ada", "-e", "SSL_CERT_FILE=/e2e/ca.pem", "-w", "/home/ada", name}, args...)...).CombinedOutput()
		t.Logf("%s: %v\n%s", strings.Join(args, " "), err, out)
		return string(out), err
	}
	status := func() (st Status) {
		out, _ := exec.Command("docker", "exec", "-u", "ada", "-e", "HOME=/home/ada", name, "/e2e/weside-1.0.0", "--json", "crew", "service", "status").Output()
		_ = json.Unmarshal(out, &st)
		return st
	}
	eventually := func(what string, ok func() bool) {
		t.Helper()
		if !waitFor(3*time.Minute, func() bool { time.Sleep(time.Second); return ok() }) {
			_, _ = as("/e2e/weside-1.0.0", "crew", "service", "log")
			t.Fatalf("not so: %s; status %+v", what, status())
		}
	}
	if _, err := as("sh", "-c", fmt.Sprintf("mkdir -p -m 700 .weside state repo && cp /e2e/login.json .weside/credentials-weside.test_%d.json && chmod 600 .weside/*.json", port)); err != nil {
		t.Fatal(err)
	}
	if out, err := as("/e2e/weside-1.0.0", "--api-url", api, "crew", "service", "install", "--crew-dir", "repo", "--state-dir", "state",
		"--keep-env", "SSL_CERT_FILE", "--", "/e2e/test", "e2e-collector", "/home/ada/state"); err != nil || !strings.Contains(out, "It starts with this computer.") {
		t.Fatalf("install: %v", err)
	}
	eventually("it sends", func() bool { return status().OK })

	docker("network", "disconnect", "bridge", name)
	docker("restart", "-t", "20", name)
	eventually("it runs after a restart, and nobody signed in", func() bool { return status().Service == Running })
	sent := board.sent()
	time.Sleep(15 * time.Second)
	if n := board.sent() - sent; n != 0 {
		t.Errorf("%d batches without a network", n)
	}
	docker("network", "connect", "bridge", name)
	eventually("it sends once the network is there", func() bool { return board.sent() > sent && status().OK })

	if _, err := as("/e2e/weside-1.0.0", "crew", "service", "stop"); err != nil {
		t.Fatal(err)
	}
	docker("restart", "-t", "20", name)
	eventually("the machine is up", func() bool { return status().Service == Stopped })
	sent = board.sent()
	time.Sleep(20 * time.Second)
	if n := board.sent() - sent; n != 0 || status().Service != Stopped {
		t.Errorf("after a stop and a restart: %d batches, %s", n, status().Service)
	}
}
