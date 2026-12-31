//go:build linux || darwin

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/weside-ai/weside-cli/internal/auth"
	"github.com/weside-ai/weside-cli/internal/crew"
)

const circle = 41

// fakeCLI answers `version` and stays as a carrier; $HOME tells what it was given.
const fakeCLI = `#!/bin/sh
case "$1" in
version) echo "weside 1.0.0" ;;
--api-url) env > "$HOME/carrier.env"; echo "$*" >> "$HOME/carriers"; exec sleep 300 ;;
esac
`

type fakeManager struct {
	starts, stops int
	isBound       bool
	refuse        error
}

func (m *fakeManager) name() string              { return "fake" }
func (m *fakeManager) install(string) error      { return m.refuse }
func (m *fakeManager) start(*registration) error { m.starts++; return errors.New("not in this test") }
func (m *fakeManager) stop()                     { m.stops++ }
func (m *fakeManager) remove() error             { return nil }
func (m *fakeManager) begins() Begins            { return Begins{When: BeginsBoot, Text: "It starts."} }
func (m *fakeManager) bound() bool               { return m.isBound }

type world struct {
	*Service
	t       *testing.T
	manager *fakeManager
	folder  string
	state   string
	program string
	env     map[string]string
	account string
	login   error
	id      string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	w := &world{
		t: t, manager: &fakeManager{isBound: true}, folder: filepath.Join(home, "repo"), state: filepath.Join(home, "state"),
		program: filepath.Join(home, "bin", "weside"), account: "account-one", id: "machine-one",
		env: map[string]string{"PATH": "/usr/bin:/bin", "LANG": "C.UTF-8"},
	}
	w.Service = New(home, "1.0.0", func(string) (string, error) { return w.account, w.login })
	w.Service.manager = w.manager
	w.machine = func() string { return w.id }
	w.timing = timing{
		tick: 10 * time.Millisecond, grace: 2 * time.Second, fresh: 2 * time.Second,
		firstGap: 100 * time.Millisecond, lastGap: 250 * time.Millisecond, steady: time.Minute, ask: 50 * time.Millisecond,
	}
	for _, dir := range []string{w.folder, filepath.Join(w.state, "crew"), filepath.Dir(w.program)} {
		must(t, os.MkdirAll(dir, 0o700))
	}
	w.script(w.program, fakeCLI)
	return w
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (w *world) script(path, text string) {
	w.t.Helper()
	must(w.t, crew.ReplaceFile(path, []byte(text), false))
	must(w.t, os.Chmod(path, 0o700)) //nolint:gosec // a program
}

// collector writes a stand-in for the plugin's program.
func (w *world) collector(text string) []string {
	w.t.Helper()
	path := filepath.Join(w.Home, "collector")
	w.script(path, "#!/bin/sh\necho run >> $HOME/collector.runs\n"+text+"\n")
	return []string{path, w.folder}
}

// writing is a collector that writes its document all the time, with the same content.
func (w *world) writing() string {
	doc := filepath.Join(w.state, "crew", strconv.Itoa(circle)+".json")
	return "while :; do echo '{\"schema_version\":1}' > " + doc + ".tmp; mv " + doc + ".tmp " + doc + "; sleep 0.1; done"
}

func (w *world) options(command ...string) *InstallOptions {
	return &InstallOptions{
		Folder: w.folder, StateDir: w.state, Command: command, APIURL: "https://weside.test", Program: w.program,
		LookupEnv: func(name string) (string, bool) { v, ok := w.env[name]; return v, ok },
	}
}

// install registers without starting: the manager of these tests starts nothing.
func (w *world) install(command ...string) {
	w.t.Helper()
	if err := w.Install(context.Background(), w.options(command...), &bytes.Buffer{}); !errors.Is(err, ErrNotStarted) {
		w.t.Fatal(err)
	}
}

// serve runs the service until the test ends or stop is called.
func (w *world) serve() (stop func()) {
	w.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := w.Run(ctx, nil); done <- err }()
	ended := false
	stop = func() {
		if !ended {
			ended = true
			cancel()
			must(w.t, <-done)
		}
	}
	w.t.Cleanup(stop)
	return stop
}

// runBriefly is for a service that has to refuse at once. One that runs all the
// same is ended after a while and says no reason, so its test fails, not hangs.
func (w *world) runBriefly() (why string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return w.Run(ctx, nil)
}

func (w *world) eventually(what string, ok func() bool) {
	w.t.Helper()
	if !waitFor(10*time.Second, ok) {
		log, _ := w.Log()
		w.t.Fatalf("not so after ten seconds: %s\n%s", what, log)
	}
}

func (w *world) linesOf(name string) int {
	data, _ := os.ReadFile(filepath.Join(w.Home, name))
	return bytes.Count(data, []byte("\n"))
}

func (w *world) child(n int) *childState {
	st := w.readState()
	return childOf(&st, &Crew{Folder: w.folder}, n)
}

func (w *world) runs(n int) bool { c := w.child(n); return c != nil && c.Process.alive() }

func (w *world) document(age time.Duration) {
	w.t.Helper()
	path := filepath.Join(w.state, "crew", strconv.Itoa(circle)+".json")
	must(w.t, os.WriteFile(path, []byte(`{"schema_version":1}`), 0o600))
	at := time.Now().Add(-age)
	must(w.t, os.Chtimes(path, at, at))
}

func (w *world) report(sentAgo time.Duration, reachable bool, code string) {
	w.t.Helper()
	board := map[string]any{"schema_version": 1, "sent_at": time.Now().Add(-sentAgo).UTC().Format(time.RFC3339), "reachable": reachable, "reason": nil}
	if code != "" {
		board["reason"] = map[string]any{"code": code, "text": "the document has version 2, this CLI knows 1; update the weside CLI"}
	}
	data, err := json.Marshal(board)
	must(w.t, err)
	must(w.t, os.WriteFile(filepath.Join(w.state, "crew", strconv.Itoa(circle)+".weside.json"), data, 0o600))
}

// AC 8
func TestASecondCrewIsRefused(t *testing.T) {
	w := newWorld(t)
	w.install(w.collector("sleep 60")...)
	other := filepath.Join(w.Home, "other")
	must(t, os.Mkdir(other, 0o700))
	o := w.options("sh")
	o.Folder = other
	err := w.Install(context.Background(), o, &bytes.Buffer{})
	want := "This machine already carries the crew in " + w.folder + ". A second crew on one machine is not possible yet. " +
		"To use this one instead, remove the service first: weside crew service uninstall"
	if err == nil || err.Error() != want {
		t.Errorf("Install() = %v", err)
	}
	if r, err := w.load(); err != nil || len(r.Crews) != 1 || r.Crews[0].Folder != w.folder {
		t.Errorf("the first one is gone: %+v, %v", r, err)
	}

	// The same folder by another way in takes the new values.
	link := filepath.Join(w.Home, "link")
	must(t, os.Symlink(w.folder, link))
	o.Folder, o.StateDir = link, filepath.Join(w.Home, "state-two")
	if err := w.Install(context.Background(), o, &bytes.Buffer{}); !errors.Is(err, ErrNotStarted) {
		t.Fatal(err)
	}
	if r, err := w.load(); err != nil || r.Crews[0].StateDir != o.StateDir || r.Crews[0].Folder != w.folder {
		t.Errorf("the new values: %+v, %v", r, err)
	}
}

func TestInstallRefuses(t *testing.T) {
	w := newWorld(t)
	for name, change := range map[string]func(o *InstallOptions){
		"no folder":          func(o *InstallOptions) { o.Folder = filepath.Join(w.Home, "none") },
		"no state directory": func(o *InstallOptions) { o.StateDir = "" },
		"no command":         func(o *InstallOptions) { o.Command = nil },
		"a missing command":  func(o *InstallOptions) { o.Command = []string{"/none/collector"} },
		"a foreign variable": func(o *InstallOptions) { o.KeepEnv = []string{"WESIDE_TOKEN"} },
		"npx":                func(o *InstallOptions) { o.Program = "/home/ada/.npm/_npx/1/node_modules/weside-cli/bin/weside-bin" },
	} {
		o := w.options("sh")
		change(o)
		if err := w.Install(context.Background(), o, &bytes.Buffer{}); err == nil || errors.Is(err, ErrNotStarted) {
			t.Errorf("%s: Install() = %v", name, err)
		}
	}
	for _, login := range []error{auth.ErrLoginRequired, nil} { // signed out; a login that names nobody
		w.login, w.account = login, ""
		if err := w.Install(context.Background(), w.options("sh"), &bytes.Buffer{}); err == nil || errors.Is(err, ErrNotStarted) {
			t.Errorf("login %v: Install() = %v", login, err)
		}
	}
	if _, err := w.load(); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("something was registered: %v", err)
	}
}

// A unit the system refuses leaves the registration, and a second install repairs it.
func TestInstallAgainAfterARefusedUnit(t *testing.T) {
	w := newWorld(t)
	w.manager.refuse = errors.New("no bus")
	err := w.Install(context.Background(), w.options("sh"), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "run the same command again") || w.manager.starts != 0 {
		t.Fatalf("Install() = %v, %d starts", err, w.manager.starts)
	}
	w.manager.refuse = nil
	w.install("sh")
}

// AC 5: a stop outlives a later install, which says so.
func TestInstallKeepsAStop(t *testing.T) {
	w := newWorld(t)
	w.install("sh")
	must(t, w.Stop())
	before := w.manager.starts
	var out bytes.Buffer
	o := w.options("sh", "-c", "new")
	must(t, w.Install(context.Background(), o, &out))
	r, err := w.load()
	must(t, err)
	if !r.Stopped || len(r.Crews[0].Command) != 3 || w.manager.starts != before || !strings.Contains(out.String(), "still stopped") {
		t.Errorf("stopped %v, command %v, said %q", r.Stopped, r.Crews[0].Command, out.String())
	}
	must(t, w.Start(context.Background(), true))
	if why, err := w.runBriefly(); err != nil || !strings.Contains(why, "stopped by you") || w.manager.starts != before {
		t.Errorf("at boot: %q, %v, %d starts", why, err, w.manager.starts-before)
	}
	_ = w.Start(context.Background(), false)
	if r, _ := w.load(); r.Stopped || w.manager.starts != before+1 {
		t.Error("start does not take the stop back")
	}
}

func TestAtBootWithoutAService(t *testing.T) {
	w := newWorld(t)
	must(t, w.Start(context.Background(), true))
	if err := w.Start(context.Background(), false); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("Start() = %v", err)
	}
	if _, err := os.Stat(w.Dir); err == nil {
		t.Error("it left a folder")
	}
}

// AC 12
func TestWhatAChildGets(t *testing.T) {
	w := newWorld(t)
	t.Setenv("WESIDE_TOKEN", "secret-token")
	t.Setenv("OTHER", "other")
	w.env["WESIDE_TOKEN"], w.env["OTHER"] = "secret-token", "other"
	w.env["PATH"] = "/usr/bin::.:bin:/bin:/usr/bin"
	w.env["WE_STATE_DIR"], w.env["HTTPS_PROXY"], w.env["HTTP_PROXY"] = "/we", "http://ada:"+"pass-word"+"@proxy.test:1", "http://proxy.test:1"
	w.env["SSL_CERT_DIR"] = "/certs" // set, but not asked for
	o := w.options(w.collector("env > $HOME/collector.env\n" + w.writing())...)
	o.KeepEnv = []string{"WE_STATE_DIR", "HTTPS_PROXY", "HTTP_PROXY", "SSL_CERT_FILE"}
	var out bytes.Buffer
	if err := w.Install(context.Background(), o, &out); !errors.Is(err, ErrNotStarted) {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "HTTPS_PROXY holds a sign-in") {
		t.Errorf("nothing was said about the proxy: %q", out.String())
	}
	stop := w.serve()
	w.eventually("a carrier runs", func() bool { return w.linesOf("carriers") == 1 })
	stop()

	allowed := map[string]bool{ // the shell of the stand-ins sets the last ones
		"HOME": true, "PATH": true, "LANG": true, "WE_STATE_DIR": true, "HTTP_PROXY": true, "PWD": true, "SHLVL": true, "_": true, "OLDPWD": true,
	}
	for _, name := range []string{"collector.env", "carrier.env"} {
		data, err := os.ReadFile(filepath.Join(w.Home, name))
		must(t, err)
		got := map[string]string{}
		for line := range strings.Lines(string(data)) {
			key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
			got[key] = value
			if !allowed[key] {
				t.Errorf("%s holds %s", name, key)
			}
		}
		if got["PATH"] != "/usr/bin:/bin" || got["WE_STATE_DIR"] != "/we" || got["HTTP_PROXY"] != "http://proxy.test:1" || got["HOME"] != w.Home {
			t.Errorf("%s = %v", name, got)
		}
	}
	args, _ := os.ReadFile(filepath.Join(w.Home, "carriers"))
	if want := "--api-url https://weside.test crew serve 41 --state-dir " + w.state + " --account account-one\n"; string(args) != want {
		t.Errorf("the carrier's arguments: %q", args)
	}
	files, err := os.ReadDir(w.Dir)
	must(t, err)
	for _, e := range files {
		info, _ := e.Info()
		data, _ := os.ReadFile(w.file(e.Name()))
		if info.Mode().Perm() != 0o600 || bytes.Contains(data, []byte("secret-token")) || bytes.Contains(data, []byte("pass-word")) {
			t.Errorf("%s has mode %v or holds a secret", e.Name(), info.Mode())
		}
	}
	if info, _ := os.Stat(w.Dir); len(files) < 3 || info.Mode().Perm() != 0o700 || strings.Contains(out.String(), "pass-word") {
		t.Errorf("%d files, folder %v, said %q", len(files), info.Mode(), out.String())
	}
}

func TestARegistrationOthersMayWrite(t *testing.T) {
	w := newWorld(t)
	w.install(w.collector("sleep 60")...)
	for path, modes := range map[string][2]os.FileMode{w.registrationFile(): {0o622, 0o600}, w.Dir: {0o770, 0o700}} {
		must(t, os.Chmod(path, modes[0]))
		if _, err := w.runBriefly(); err == nil || !strings.Contains(err.Error(), "others may write") {
			t.Errorf("%s: Run() = %v", path, err)
		}
		if st := w.Status(context.Background()); st.OK || len(st.Faults) != 1 || !strings.Contains(st.Faults[0].Text, "uninstall") {
			t.Errorf("%s: status %+v", path, st.Faults)
		}
		must(t, os.Chmod(path, modes[1]))
	}
	if w.linesOf("collector.runs") != 0 {
		t.Error("something was started")
	}
}

// AC 13
func TestACopiedHome(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.install(w.collector(w.writing())...)
	w.id = "machine-two"
	if why, err := w.runBriefly(); err != nil || why != textCopied {
		t.Errorf("Run() = %q, %v", why, err)
	}
	if err := w.Start(context.Background(), false); err == nil || err.Error() != textCopied {
		t.Errorf("Start() = %v", err)
	}
	if w.linesOf("collector.runs") != 0 {
		t.Error("something was started")
	}
	if st := w.Status(context.Background()); !hasFault(st.Faults, "other_machine_home") {
		t.Errorf("status %+v", st.Faults)
	}

	w.manager.isBound = false // no manager: a rebuilt container has another id
	stop := w.serve()
	w.eventually("a carrier runs", func() bool { return w.runs(circle) })
	if st := w.Status(context.Background()); hasFault(st.Faults, "other_machine_home") || !hasFault(st.Warnings, "machine_changed") {
		t.Errorf("status %+v, %+v", st.Faults, st.Warnings)
	}
	stop()
	w.manager.isBound = true
	w.install("sh")
	if st := w.Status(context.Background()); hasFault(st.Faults, "other_machine_home") {
		t.Error("installed anew it is still another machine's")
	}
}

func hasFault(list []Fault, code string) bool {
	for _, f := range list {
		if f.Code == code {
			return true
		}
	}
	return false
}

// AC 10, and that nothing an earlier collector wrote goes out.
func TestAnUnusablePlugin(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.timing.fresh = time.Minute // the old document stays young
	w.document(0)
	w.install(w.collector("[ -e $HOME/old ] && exit 78\n" + w.writing())...)
	must(t, os.WriteFile(filepath.Join(w.Home, "old"), nil, 0o600))
	w.serve()
	w.eventually("the collector is tried again", func() bool { return w.linesOf("collector.runs") >= 3 })
	if w.linesOf("carriers") != 0 {
		t.Fatal("a carrier was started")
	}
	// Not while it is being tried: then nobody knows yet how it ends.
	w.eventually("status names the plugin", func() bool {
		st := w.Status(context.Background())
		return !st.OK && hasFault(st.Faults, "plugin") && strings.Contains(st.Faults[0].Text, "Update the plugin")
	})
	must(t, os.Remove(filepath.Join(w.Home, "old")))
	w.eventually("a carrier after the update", func() bool { return w.runs(circle) })

	// Too old again while a carrier runs: it ends.
	must(t, os.WriteFile(filepath.Join(w.Home, "old"), nil, 0o600))
	must(t, syscall.Kill(-w.child(0).Process.PID, syscall.SIGKILL))
	w.eventually("the carrier ends", func() bool { return !w.runs(circle) })
}

func TestAMissingCommand(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	command := w.collector(w.writing())
	w.install(command...)
	must(t, os.Remove(command[0]))
	w.serve()
	w.eventually("the fault", func() bool { c := w.child(0); return c != nil && c.Code == ExitUnusable && c.Fails > 1 })
	if w.linesOf("carriers") != 0 {
		t.Error("a carrier was started")
	}
}

// An old document starts no carrier, one that is not written any more ends it,
// and the same document written again and again keeps it.
func TestTheAgeOfADocument(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.document(0)
	w.install(w.collector("while [ -e $HOME/hang ]; do sleep 0.05; done\n" + strings.Replace(w.writing(), "while :", "while ! [ -e $HOME/hang ]", 1) + "\nsleep 60")...)
	hang := filepath.Join(w.Home, "hang")
	must(t, os.WriteFile(hang, nil, 0o600))
	w.serve()
	w.eventually("the collector runs", func() bool { return w.runs(0) })
	time.Sleep(300 * time.Millisecond)
	if w.linesOf("carriers") != 0 {
		t.Fatal("a carrier for a document of before")
	}
	must(t, os.Remove(hang))
	w.eventually("a carrier", func() bool { return w.runs(circle) })
	pid := w.child(circle).Process.PID
	time.Sleep(w.timing.fresh * 3 / 2)
	if c := w.child(circle); c.Process.PID != pid {
		t.Error("a document written again with the same content ended its carrier")
	}
	must(t, os.WriteFile(hang, nil, 0o600))
	w.eventually("the carrier of a frozen document ends", func() bool { return !w.runs(circle) })
	if !w.runs(0) {
		t.Error("the collector ended too")
	}
}

// AC 9: the pauses of a child that keeps failing, and none after a good end.
func TestPauses(t *testing.T) {
	v := &supervisor{timing: usual, log: &logFile{path: filepath.Join(t.TempDir(), "log")}}
	s := &slot{name: "circle 41", childState: childState{Circle: circle}}
	end := func(code int, ran time.Duration) time.Duration {
		s.Began = time.Now().Add(-ran)
		v.ended(ending{s, code})
		return s.NextTry.Sub(s.EndedAt)
	}
	for i, want := range []time.Duration{10, 20, 40, 80, 160, 240, 240} {
		if got := end(1, time.Second); got != want*time.Second {
			t.Errorf("pause %d is %v", i, got)
		}
	}
	if got := end(1, 2*time.Minute); got != 10*time.Second {
		t.Errorf("after a good run the pause is %v", got)
	}
	if got := end(0, time.Minute); got != 0 || s.Fails != 0 {
		t.Errorf("after exit 0 the pause is %v", got)
	}
}

// A killed service leaves children only where the system does not end them;
// the next one ends those, and nothing whose number is another one's now.
func TestLeftovers(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.install(w.collector(w.writing())...)
	start := func() process {
		cmd := exec.Command("sleep", "300")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		must(t, cmd.Start())
		go func() { _ = cmd.Wait() }()
		t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
		return processOf(cmd.Process.Pid)
	}
	left, another := start(), start()
	reused := another
	reused.Start = "earlier"
	must(t, writeJSON(w.stateFile(), state{SchemaVersion: schemaVersion, Children: []childState{
		{Folder: w.folder, Process: left}, {Folder: w.folder, Circle: circle, Process: reused},
	}}))
	stop := w.serve()
	w.eventually("the leftover is gone", func() bool { return !left.alive() })
	w.eventually("a carrier", func() bool { return w.runs(circle) })
	if !another.alive() {
		t.Error("a stranger was ended")
	}
	collector, carrier := w.child(0).Process, w.child(circle).Process
	stop()
	if !groupGone(collector.PID) || !groupGone(carrier.PID) {
		t.Error("something is left after the end")
	}
	if c := w.child(0); c.Process.PID != 0 {
		t.Errorf("the state still names %+v", c.Process)
	}
}

// A state without a number names nobody, least of all this process's own group.
func TestNoNumberIsNobody(t *testing.T) {
	for _, pid := range []int{-1, 0, 1} {
		signalGroup(pid, syscall.SIGTERM) // would end this test
		if p := (process{pid, startOf(pid)}); pid != 1 && p.leads() || !groupGone(pid) {
			t.Errorf("%d is somebody", pid)
		}
	}
}

// One that ignores TERM is killed, with what it started.
func TestAnEndIsAnEnd(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.timing.grace = 300 * time.Millisecond
	w.install(w.collector("trap '' TERM\nsleep 300 &\necho $! > $HOME/grandchild\nwhile :; do sleep 0.1; done")...)
	stop := w.serve()
	var pid int
	w.eventually("the grandchild", func() bool {
		data, _ := os.ReadFile(filepath.Join(w.Home, "grandchild"))
		pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		return pid > 0 && startOf(pid) != ""
	})
	stop()
	if startOf(pid) != "" {
		t.Error("the grandchild lives on")
	}
}

func TestOnlyOneServiceRuns(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.install(w.collector(w.writing())...)
	w.serve()
	w.eventually("it runs", func() bool { return w.runs(0) })
	if _, err := w.runBriefly(); !errors.Is(err, errRuns) {
		t.Errorf("a second Run() = %v", err)
	}
	if w.linesOf("collector.runs") != 1 {
		t.Error("a second collector was started")
	}
}

// The CLI is taken over only once the new one answers; until then the children stay.
func TestANewProgram(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.install(w.collector(w.writing())...)
	r, err := w.load()
	must(t, err)
	v := newSupervisor(w.Service, r, crew.Watch(w.registrationFile()), w.logFile())
	done := make(chan bool, 1)
	go func() { done <- v.run(t.Context()) }()
	// The carrier here is a script, which its shell opens only after the start: one
	// replaced before that would be read in its new form.
	w.eventually("a carrier", func() bool { return w.runs(circle) && w.linesOf("carriers") == 1 })
	children := []process{w.child(0).Process, w.child(circle).Process}
	w.script(w.program, "#!/bin/sh\nexit 1\n")
	time.Sleep(300 * time.Millisecond)
	log, _ := w.Log()
	switch {
	case len(done) != 0:
		t.Fatalf("a program that does not answer took over\n%s", log)
	case !children[0].alive():
		t.Fatalf("the collector ended before the new program answered\n%s", log)
	case !children[1].alive():
		t.Fatalf("the carrier ended before the new program answered\n%s", log)
	}
	w.script(w.program, strings.Replace(fakeCLI, "1.0.0", "2.0.0", 1))
	select {
	case replace := <-done:
		if !replace || !groupGone(children[0].PID) || !groupGone(children[1].PID) {
			t.Errorf("replace %v, or children are left", replace)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the new program was not taken")
	}
}

// AC 6, on files; the unit and the processes are the system tests' part.
func TestUninstall(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.install(w.collector(w.writing())...)
	id := w.file("document_id")
	must(t, os.WriteFile(id, []byte("machine-one\n"), 0o600))
	stop := w.serve()
	w.eventually("it runs", func() bool { return w.runs(circle) })
	stop()
	for range 2 { // a second one finds nothing to do
		_, err := w.Uninstall()
		must(t, err)
	}
	left, err := os.ReadDir(w.Dir)
	must(t, err)
	if len(left) != 1 || left[0].Name() != "document_id" {
		t.Errorf("left are %v", left)
	}
}

// AC 4: one row for each state, with its sentence, and one only.
func TestStatus(t *testing.T) {
	type row struct {
		name  string
		set   func(w *world, st *state)
		code  string // "": all is well
		wants string
	}
	collector := func(c childState) func(*world, *state) {
		return func(w *world, st *state) {
			c.Folder, c.EndedAt = w.folder, time.Now()
			st.Children[0] = c
			w.document(time.Hour)
		}
	}
	reason := func(ago time.Duration, reachable bool, code string) func(*world, *state) {
		return func(w *world, _ *state) { w.report(ago, reachable, code) }
	}
	rows := []row{
		{"well", func(*world, *state) {}, "", ""},
		{"a short trouble", reason(time.Minute, false, crew.ReasonNetwork), "", ""},
		{"stopped", func(w *world, _ *state) { r, _ := w.load(); r.Stopped = true; must(w.t, w.save(r)) }, Stopped, "stopped by you"},
		{"well again after failures", func(_ *world, st *state) { st.Children[0].Code, st.Children[0].Fails = ExitUnusable, 2 }, "", ""},
		{"killed", func(_ *world, st *state) { st.Service = process{} }, NotRunning, "service start"},
		{"nothing sent", reason(10*time.Minute, true, ""), "silent", "nothing was sent since 2"},
		{"signed out", func(w *world, _ *state) { w.login = auth.ErrLoginRequired }, "signed_out", "https://weside.test auth login"},
		{"revoked", reason(time.Minute, false, crew.ReasonLogin), crew.ReasonLogin, "auth login"},
		{"second factor", reason(time.Minute, false, crew.ReasonSecondFactor), crew.ReasonSecondFactor, "Signing in again does not help"},
		{"other account", func(w *world, _ *state) { w.account = "account-two" }, crew.ReasonOtherAccount, "install again"},
		{"board elsewhere", reason(time.Minute, false, crew.ReasonOtherMachine), crew.ReasonOtherMachine, "weside crew move 41"},
		{"circle gone", reason(time.Minute, false, crew.ReasonNoCircle), crew.ReasonNoCircle, "/we:setup"},
		{"refused, heartbeats go through", reason(time.Second, true, crew.ReasonRefused), crew.ReasonRefused, "refuses the document"},
		{"no network", reason(10*time.Minute, false, crew.ReasonNetwork), crew.ReasonNetwork, "cannot be reached"},
		{"no document", func(w *world, _ *state) { must(w.t, os.Remove(filepath.Join(w.state, "crew", "41.json"))) }, "no_document", "no document"},
		{"document not written", func(w *world, _ *state) { w.document(10 * time.Minute) }, "document_old", "install again"},
		{"unknown version", reason(time.Second, true, crew.ReasonVersion), crew.ReasonVersion, "update the weside CLI"},
		{"plugin", collector(childState{Code: ExitUnusable, Fails: 2}), "plugin", "Update the plugin"},
		{"collector", collector(childState{Code: 3, Fails: 4}), "collector", "4 times"},
		{"carrier", func(_ *world, st *state) {
			st.Children[1] = childState{Folder: st.Children[1].Folder, Circle: circle, Fails: 1, EndedAt: time.Now()}
		}, "carrier", "once"},
		{"folder", func(w *world, _ *state) { must(w.t, os.Remove(w.folder)) }, "folder_gone", "is gone"},
		{"state directory", func(w *world, _ *state) { must(w.t, os.RemoveAll(w.state)) }, "state_dir_gone", "install again"},
		{"copied", func(w *world, _ *state) { w.id = "machine-two" }, "other_machine_home", "install it anew"},
		{"old version", func(_ *world, st *state) { st.Version = "0.9.0" }, "old_version", "Version 0.9.0 runs, 1.0.0 is installed"},
		{"program gone", func(w *world, _ *state) { must(w.t, os.Remove(w.program)) }, "program", "Install it again"},
	}
	for _, tt := range rows {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)
			w.install("sh")
			w.document(0)
			w.report(time.Second, true, "")
			st := state{SchemaVersion: schemaVersion, Version: "1.0.0", Service: w.self, Children: []childState{
				{Folder: w.folder, Process: w.self}, {Folder: w.folder, Circle: circle, Process: w.self},
			}}
			tt.set(w, &st)
			must(t, writeJSON(w.stateFile(), st))
			got := w.Status(context.Background())
			if tt.code == "" {
				if !got.OK || len(got.Faults) != 0 || got.Crews[0].Circles[0].SentAt == nil {
					t.Errorf("status %+v", got)
				}
				return
			}
			if got.OK || len(got.Faults) != 1 || got.Faults[0].Code != tt.code || !strings.Contains(got.Faults[0].Text, tt.wants) {
				t.Errorf("ok %v, faults %+v", got.OK, got.Faults)
			}
		})
	}
	w := newWorld(t)
	if st := w.Status(context.Background()); st.OK || st.Service != NotInstalled || !hasFault(st.Faults, NotInstalled) {
		t.Errorf("not installed: %+v", st)
	}
}

// AC 3 for a machine without a manager; a system's own refusal is in the file of that system.
func TestWithoutAManager(t *testing.T) {
	m := manual{newWorld(t).Service}
	if b := m.begins(); !strings.Contains(b.Text, "does not start by itself") || b.Step != "weside crew service start --at-boot" {
		t.Errorf("begins() = %+v", b)
	}
}

func TestLogTurnsOver(t *testing.T) {
	w := newWorld(t)
	must(t, os.MkdirAll(w.Dir, 0o700))
	l := w.logFile()
	out := &lines{log: l, who: "collector"}
	long := strings.Repeat("x", 3000)
	for i := range 1000 {
		_, _ = fmt.Fprintf(out, "%d %s\nhalf", i, long)
	}
	_, _ = fmt.Fprint(out, strings.Repeat("y", 3*maxLine))
	l.close()
	for _, path := range []string{l.path, l.older()} {
		if info, err := os.Stat(path); err != nil || info.Size() > logSize || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v", path, info, err)
		}
	}
	data, err := w.Log()
	if err != nil || !bytes.Contains(data, []byte("half999 xxx")) || bytes.Contains(data, []byte("half1 xxx")) {
		t.Errorf("Log() holds %d bytes, %v", len(data), err)
	}
}

func TestMachineID(t *testing.T) {
	if runtime.GOOS == "darwin" && machineID() == "" {
		t.Error("no machine id")
	}
	if hashID("a") == hashID("b") || strings.Contains(hashID("machine"), "machine") {
		t.Error("hashID()")
	}
}

// Children that end while the service ends are nobody's to end twice.
func TestChildrenEndWithTheService(t *testing.T) {
	w := newWorld(t)
	for range 30 {
		v := &supervisor{service: w.Service, timing: w.timing, log: w.logFile(), ends: make(chan ending, 16)}
		c := &crewRun{Crew: Crew{Folder: w.folder}, env: []string{"PATH=/usr/bin:/bin"}, carriers: map[int]*slot{}}
		v.crews = []*crewRun{c}
		c.collector = &slot{name: "collector", argv: []string{"sleep", "60"}}
		v.start(c, c.collector)
		for i := 1; i <= 3; i++ {
			c.carriers[i] = &slot{name: "carrier", argv: []string{"true"}, childState: childState{Circle: i}}
			v.start(c, c.carriers[i])
			<-c.carriers[i].child.done
		}
		v.endAll()
		if c.collector.child != nil && startOf(c.collector.child.PID) != "" {
			t.Fatal("the collector is left")
		}
	}
}

// Exit 0 means again at once, but not in a loop without a pause.
func TestAShortRunWaits(t *testing.T) {
	v := &supervisor{timing: usual, log: &logFile{path: filepath.Join(t.TempDir(), "log")}}
	s := &slot{name: "collector", childState: childState{Began: time.Now()}}
	v.ended(ending{s, 0})
	if got := time.Until(s.NextTry); got < 9*time.Second || got > 10*time.Second {
		t.Errorf("the next start is in %v", got)
	}
}

// A stop given while the service still clears up what an earlier one left.
func TestAStopDuringTheStart(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.timing.grace = time.Second
	w.install(w.collector(w.writing())...)
	cmd := exec.Command("sh", "-c", "trap '' TERM; while :; do sleep 0.1; done")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	must(t, cmd.Start())
	go func() { _ = cmd.Wait() }()
	must(t, writeJSON(w.stateFile(), state{SchemaVersion: schemaVersion, Children: []childState{{Folder: w.folder, Process: processOf(cmd.Process.Pid)}}}))
	time.Sleep(200 * time.Millisecond) // its trap is set
	done := make(chan error, 1)
	go func() { _, err := w.Run(context.Background(), nil); done <- err }()
	time.Sleep(300 * time.Millisecond)
	must(t, w.Stop())
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("it runs on")
	}
	if w.linesOf("collector.runs") != 0 {
		t.Error("the collector was started after the stop")
	}
}

func TestTheLastWordsOfAChild(t *testing.T) {
	w := newWorld(t)
	w.install(w.collector("printf 'no config'; exit 3")...)
	stop := w.serve()
	w.eventually("it ended", func() bool { c := w.child(0); return c != nil && c.Fails > 0 })
	stop()
	if data, _ := w.Log(); !bytes.Contains(data, []byte("collector: no config\n")) {
		t.Errorf("the log holds %s", data)
	}
}

// A TERM that comes while the children end for a new version ends the service:
// the new program would know nothing of it.
func TestAnEndDuringTheChangeOfVersion(t *testing.T) {
	t.Parallel()
	for _, ended := range []bool{false, true} {
		w := newWorld(t)
		became := 0
		w.become = func(string, []string, []string) error { became++; return errors.New("no room") }
		w.install(w.collector("trap 'echo x > $HOME/asked; sleep 0.5; exit 0' TERM; while :; do sleep 0.05; done")...)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() { _, err := w.Run(ctx, nil); done <- err }()
		w.eventually("the collector runs", func() bool { return w.runs(0) && w.linesOf("collector.runs") == 1 })
		time.Sleep(100 * time.Millisecond) // its trap is set
		w.script(w.program, strings.Replace(fakeCLI, "1.0.0", "2.0.0", 1))
		w.eventually("the collector is asked to end", func() bool { return w.linesOf("asked") == 1 })
		if ended {
			cancel()
		}
		var err error
		select {
		case err = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("it does not end")
		}
		log, _ := w.Log()
		if ended && (became != 0 || err != nil) {
			t.Errorf("asked to end, it became the new program %d times: %v", became, err)
		}
		if !ended && (became != 1 || err == nil || !bytes.Contains(log, []byte("service: going on with the new version: no room\n"))) {
			t.Errorf("became %d times, %v, the log holds %s", became, err, log)
		}
	}
}

// A child that has ended is asked nothing: its number may be another one's.
func TestAnEndedChildIsLeftAlone(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	must(t, cmd.Start())
	gone := make(chan struct{})
	go func() { _ = cmd.Wait(); close(gone) }()
	c := &child{process{PID: cmd.Process.Pid}, make(chan struct{})}
	close(c.done)
	c.end(time.Second)
	select {
	case <-gone:
		t.Error("another program was ended")
	case <-time.After(200 * time.Millisecond):
		_ = cmd.Process.Kill()
		<-gone
	}
}

// Two machines must not send under one id. Where a new one is common without a
// copy, as in a rebuilt container, the machine keeps its own.
func TestACopiedHomeGetsAnIDOfItsOwn(t *testing.T) {
	for _, tt := range []struct {
		name          string
		bound, copied bool
		next, aside   bool
	}{
		{"copied", true, true, true, true},
		{"copied, no move was begun", true, true, false, true},
		{"the same machine", true, false, true, false},
		{"no manager", false, true, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)
			w.manager.isBound = tt.bound
			w.install("sh")
			id := filepath.Join(w.Dir, "document_id")
			must(t, os.WriteFile(id, []byte("the-original\n"), 0o600))
			held := map[string]string{id: "the-original\n"}
			if tt.next {
				held[id+".next"] = "the-original-next\n"
				must(t, os.WriteFile(id+".next", []byte(held[id+".next"]), 0o600))
			}
			if tt.copied {
				w.id = "machine-two"
			}
			var out bytes.Buffer
			if err := w.Install(context.Background(), w.options("sh"), &out); !errors.Is(err, ErrNotStarted) {
				t.Fatal(err)
			}
			for path, text := range held {
				if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) != tt.aside {
					t.Errorf("%s: %v", path, err)
				}
				if data, _ := os.ReadFile(path + ".copied"); (string(data) == text) != tt.aside {
					t.Errorf("%s.copied holds %q", path, data)
				}
			}
			if got := strings.Contains(out.String(), "weside crew move <circle-id>"); got != tt.aside {
				t.Errorf("it said %s", out.String())
			}
			must(t, os.WriteFile(id, []byte("its-own-now\n"), 0o600))
			w.install("sh") // once is enough
			if data, _ := os.ReadFile(id); string(data) != "its-own-now\n" {
				t.Errorf("the new id was laid aside: %q", data)
			}
		})
	}
}

// Without an account the carrier would send for whoever is signed in, without an
// address to the CLI's own.
func TestARegistrationWithoutAnAccount(t *testing.T) {
	for _, field := range []string{"account", "api_url"} {
		w := newWorld(t)
		w.install(w.collector("sleep 60")...)
		data, err := os.ReadFile(w.registrationFile())
		must(t, err)
		value := map[string]string{"account": "account-one", "api_url": "https://weside.test"}[field]
		must(t, crew.ReplaceFile(w.registrationFile(), bytes.Replace(data, []byte(`"`+value+`"`), []byte(`""`), 1), true))
		if _, err := w.runBriefly(); err == nil || !strings.Contains(err.Error(), "weside crew service uninstall, then install it again") {
			t.Errorf("%s: Run() = %v", field, err)
		}
		if w.linesOf("collector.runs") != 0 {
			t.Errorf("%s: something was started", field)
		}
		_, err = w.Uninstall() // what it advises
		must(t, err)
		w.install("sh")
	}
}

// The address stands in the registration, the status and the carrier's arguments.
func TestAnAddressWithASignIn(t *testing.T) {
	for _, address := range []string{"https://ada:" + "pass-word" + "@weside.test", "https://ada:" + "12/pass-word" + "@weside.test"} {
		w := newWorld(t)
		o := w.options("sh")
		o.APIURL = address
		var out bytes.Buffer
		err := w.Install(context.Background(), o, &out)
		if err == nil || !strings.Contains(err.Error(), "sign-in") || strings.Contains(err.Error()+out.String(), "pass-word") {
			t.Errorf("Install() = %v, said %q", err, out.String())
		}
		if _, err := os.Stat(w.registrationFile()); err == nil {
			t.Error("it was registered")
		}
	}
}

// A system that would refuse a copied home has to know its own id first.
func TestInstallNeedsTheMachinesID(t *testing.T) {
	w := newWorld(t)
	w.id = ""
	if err := w.Install(context.Background(), w.options("sh"), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "id of this machine") {
		t.Errorf("Install() = %v", err)
	}
	if _, err := os.Stat(w.registrationFile()); err == nil {
		t.Error("it was registered")
	}
	w.manager.isBound = false
	w.install("sh")
}

// Two sentences send a copied home here first: install in another folder, and a
// status that misses the old one. The id must not outlive the registration then.
func TestUninstallOfACopiedHome(t *testing.T) {
	for _, tt := range []struct {
		name          string
		bound, copied bool
		aside         bool
	}{
		{"copied", true, true, true},
		{"the same machine", true, false, false},
		{"no manager", false, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)
			w.manager.isBound = tt.bound
			w.install("sh")
			for _, name := range []string{"document_id", "document_id.next"} {
				must(t, os.WriteFile(w.file(name), []byte("the-original\n"), 0o600))
			}
			if tt.copied {
				w.id = "machine-two"
			}
			w.folder = filepath.Join(w.Home, "another", "repo")
			must(t, os.MkdirAll(w.folder, 0o700))
			if err := w.Install(context.Background(), w.options("sh"), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "weside crew service uninstall") {
				t.Fatalf("Install() = %v", err)
			}
			_, err := w.Uninstall()
			must(t, err)
			w.install("sh")
			for _, name := range []string{"document_id", "document_id.next"} {
				if _, err := os.Stat(w.file(name)); errors.Is(err, fs.ErrNotExist) != tt.aside {
					t.Errorf("%s: %v", name, err)
				}
				if _, err := os.Stat(w.file(name + ".copied")); (err == nil) != tt.aside {
					t.Errorf("%s.copied: %v", name, err)
				}
			}
		})
	}
}

// An id that cannot be laid aside leaves the registration, which alone tells of the copy.
func TestUninstallKeepsWhatTellsOfACopy(t *testing.T) {
	w := newWorld(t)
	w.install("sh")
	must(t, os.WriteFile(w.file("document_id"), []byte("the-original\n"), 0o600))
	must(t, os.MkdirAll(w.file("document_id.copied"), 0o700)) // in the way
	w.id = "machine-two"
	if _, err := w.Uninstall(); err == nil {
		t.Error("it went on")
	}
	if _, err := os.Stat(w.registrationFile()); err != nil {
		t.Error(err)
	}
}
