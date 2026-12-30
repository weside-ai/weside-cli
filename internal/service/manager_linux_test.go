package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// AC 3: the system says no to running without a sign-in.
func TestLingeringRefused(t *testing.T) {
	w := newWorld(t)
	w.lingerDir = t.TempDir()
	var called []string
	w.system = func(name string, args ...string) (string, error) {
		called = append(called, name+" "+strings.Join(args, " "))
		if name == "loginctl" {
			return "", errors.New("access denied")
		}
		return "", nil
	}
	w.Service.manager = systemd{w.Service}
	must(t, w.Service.manager.install(w.program))
	step := "sudo loginctl enable-linger " + userName()
	if b := w.Service.manager.begins(); b.When != BeginsSignedIn || b.Step != step || !strings.Contains(b.Text, "only while you are signed in") {
		t.Errorf("begins() = %+v", b)
	}
	must(t, w.save(&registration{SchemaVersion: schemaVersion, Program: w.program, Crews: []Crew{{Folder: w.folder, StateDir: w.state, APIURL: "https://weside.test", Account: w.account}}}))
	if st := w.Status(context.Background()); st.Begins.Step != step {
		t.Errorf("status says %+v", st.Begins)
	}
	must(t, os.WriteFile(filepath.Join(w.lingerDir, userName()), nil, 0o600))
	if b := w.Service.manager.begins(); b.When != BeginsBoot || b.Step != "" {
		t.Errorf("with lingering: %+v", b)
	}
	// By name: without one logind asks for the session, which not every shell has.
	if want := "loginctl --no-ask-password enable-linger " + userName(); !slices.Contains(called, want) {
		t.Errorf("not called: %q in %q", want, called)
	}
	for _, line := range called {
		if strings.HasPrefix(line, "sudo") {
			t.Errorf("called %q", line)
		}
	}
	unit, err := os.ReadFile(systemd{w.Service}.unit())
	must(t, err)
	for _, want := range []string{"Restart=on-failure", "RestartSec=10", "StartLimitIntervalSec=0", "KillMode=process", `ExecStart=:"` + w.program + `" crew service run`} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("the unit lacks %s:\n%s", want, unit)
		}
	}
}

func TestQuoteUnit(t *testing.T) {
	if got := quoteUnit(`/a b/%h/"x\`); got != `"/a b/%%h/\"x\\"` {
		t.Errorf("quoteUnit() = %s", got)
	}
}
