//go:build linux || darwin

package service

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// manager is what starts the service with the machine and again when it was
// killed. The supervisor knows none of them.
type manager interface {
	name() string
	// install writes the unit for a program and turns it on, without starting it.
	install(program string) error
	// start starts the service; the manager may need a moment.
	start(r *registration) error
	// stop keeps the manager from starting it again by itself.
	stop()
	// remove takes the unit away; without one it does nothing.
	remove() error
	// begins says when the service starts by itself.
	begins() Begins
	// bound reports whether the unit belongs to one machine, so that a copy of
	// it on another one means a copied home directory.
	bound() bool
}

// Begins says when the service starts by itself, and the one step that is missing.
type Begins struct {
	When string `json:"when"` // BeginsBoot, BeginsLogin, BeginsSignedIn, BeginsManual
	Text string `json:"text"`
	Step string `json:"step,omitempty"`
}

// When a service starts by itself.
const (
	BeginsBoot     = "machine"   // with the machine, nobody has to sign in
	BeginsLogin    = "login"     // when the person signs in to the computer
	BeginsSignedIn = "signed_in" // only while the person is signed in
	BeginsManual   = "manual"
)

// system runs the managers' own commands.
type system func(name string, args ...string) (output string, err error)

func runSystem(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = os.Environ()
	if os.Getenv("XDG_RUNTIME_DIR") == "" { // a shell without a session of its own
		cmd.Env = append(cmd.Env, fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%d", os.Getuid()))
	}
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return text, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, text)
	}
	return text, nil
}

// manual is a machine without a manager: containers, for one.
type manual struct{ service *Service }

func (m manual) name() string         { return "none" }
func (m manual) install(string) error { return nil }
func (m manual) stop()                {}
func (m manual) remove() error        { return nil }
func (m manual) bound() bool          { return false }

// start detaches the service from the terminal.
func (m manual) start(r *registration) error {
	cmd := exec.Command(r.Program, "crew", "service", "run")
	cmd.Env = r.Crews[0].environment(m.service.Home)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func (m manual) begins() Begins {
	return Begins{
		BeginsManual, "It does not start by itself here. Add this to what runs at startup: " + atBoot, atBoot,
	}
}

const atBoot = "weside crew service start --at-boot"
