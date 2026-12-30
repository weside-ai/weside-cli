package service

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/weside-ai/weside-cli/internal/crew"
)

const unitName = "weside-crew.service"

func (s *Service) managers() []manager { return []manager{systemd{s}, manual{s}} }

// detect picks the manager of this machine.
func (s *Service) detect() manager {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return manual{s}
	}
	m := systemd{s}
	m.linger() // it may start the person's own systemd, which the next question needs
	if !waitFor(5*time.Second, func() bool { _, err := s.system("systemctl", "--user", "show-environment"); return err == nil }) {
		return manual{s}
	}
	return m
}

type systemd struct{ service *Service }

func (m systemd) name() string { return "systemd" }
func (m systemd) bound() bool  { return true }

func (m systemd) unit() string {
	return filepath.Join(m.service.Home, ".config", "systemd", "user", unitName)
}

// linger lets the person's services run without a sign-in, where the system
// allows it without asking. The name is given because without one logind takes
// the owner of the caller's session, and a shell need not have one.
func (m systemd) linger() {
	if !m.lingers() {
		_, _ = m.service.system("loginctl", "--no-ask-password", "enable-linger", userName())
	}
}

func (m systemd) lingers() bool {
	_, err := os.Stat(filepath.Join(m.service.lingerDir, userName()))
	return err == nil
}

func userName() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}

func (m systemd) install(program string) error {
	m.linger()
	if err := os.MkdirAll(filepath.Dir(m.unit()), 0o755); err != nil { //nolint:gosec // systemd's own folder
		return err
	}
	if err := crew.ReplaceFile(m.unit(), []byte(unitText(program)), true); err != nil {
		return err
	}
	if _, err := m.service.system("systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	_, err := m.service.system("systemctl", "--user", "enable", unitName)
	return err
}

func unitText(program string) string {
	return `[Unit]
Description=weside crew board
StartLimitIntervalSec=0

[Service]
ExecStart=:` + quoteUnit(program) + ` crew service run
Restart=on-failure
RestartSec=10
KillMode=process
TimeoutStopSec=60
StandardOutput=null
StandardError=null

[Install]
WantedBy=default.target
`
}

// quoteUnit writes a path as one word of a unit file, which has escapes and
// specifiers of its own.
func quoteUnit(path string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, "\n", `\n`).Replace(path) + `"`
}

func (m systemd) start(*registration) error {
	_, _ = m.service.system("systemctl", "--user", "reset-failed", unitName)
	_, err := m.service.system("systemctl", "--user", "start", unitName)
	return err
}

func (m systemd) stop() {
	if _, err := os.Stat(m.unit()); err == nil {
		_, _ = m.service.system("systemctl", "--user", "stop", unitName)
	}
}

func (m systemd) remove() error {
	if _, err := os.Stat(m.unit()); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	_, disabled := m.service.system("systemctl", "--user", "disable", unitName)
	if err := os.Remove(m.unit()); err != nil {
		return err
	}
	// Without the person's systemd there is nothing loaded; the link disable
	// takes away is of no effect without its file, but it is ours.
	if disabled != nil {
		_ = os.Remove(filepath.Join(filepath.Dir(m.unit()), "default.target.wants", unitName))
	}
	_, _ = m.service.system("systemctl", "--user", "daemon-reload")
	return nil
}

func (m systemd) begins() Begins {
	if m.lingers() {
		return Begins{When: BeginsBoot, Text: "It starts with this computer."}
	}
	step := "sudo loginctl enable-linger " + userName()
	return Begins{
		BeginsSignedIn, "It runs only while you are signed in to this computer. To change that, run: " + step, step,
	}
}

// lingerNote says how to take back what install turned on.
func (s *Service) lingerNote() string {
	if (systemd{s}).lingers() {
		return fmt.Sprintf("Your services may still run without a sign-in, which others may need. To end that: loginctl disable-linger %s", userName())
	}
	return ""
}
