package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/weside-ai/weside-cli/internal/crew"
)

const agentLabel = "ai.weside.crew"

func (s *Service) managers() []manager { return []manager{launchd{s}, manual{s}} }

func (s *Service) detect() manager { return launchd{s} }

func (s *Service) lingerNote() string { return "" }

type launchd struct{ service *Service }

func (m launchd) name() string { return "launchd" }
func (m launchd) bound() bool  { return true }

func (m launchd) agent() string {
	return filepath.Join(m.service.Home, "Library", "LaunchAgents", agentLabel+".plist")
}

func domain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

func (m launchd) install(program string) error {
	if err := os.MkdirAll(filepath.Dir(m.agent()), 0o755); err != nil { //nolint:gosec // launchd's own folder
		return err
	}
	return crew.ReplaceFile(m.agent(), []byte(agentText(program)), true)
}

func agentText(program string) string {
	var path bytes.Buffer
	_ = xml.EscapeText(&path, []byte(program))
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + agentLabel + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + path.String() + `</string>
		<string>crew</string>
		<string>service</string>
		<string>run</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>AbandonProcessGroup</key>
	<true/>
	<key>ExitTimeOut</key>
	<integer>60</integer>
</dict>
</plist>
`
}

// start loads the agent anew, which starts it. launchd refuses while the one
// before is still being unloaded.
func (m launchd) start(*registration) error {
	m.unload()
	_, _ = m.service.system("launchctl", "enable", domain()+"/"+agentLabel)
	var err error
	waitFor(15*time.Second, func() bool {
		if _, err = m.service.system("launchctl", "bootstrap", domain(), m.agent()); err != nil {
			time.Sleep(500 * time.Millisecond)
		}
		return err == nil
	})
	return err
}

func (m launchd) unload() {
	_, _ = m.service.system("launchctl", "bootout", domain()+"/"+agentLabel)
}

func (m launchd) stop() {
	if _, err := os.Stat(m.agent()); err == nil {
		m.unload()
	}
}

func (m launchd) remove() error {
	if _, err := os.Stat(m.agent()); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	m.unload()
	return os.Remove(m.agent())
}

func (m launchd) begins() Begins {
	return Begins{When: BeginsLogin, Text: "It starts when you sign in to this computer."}
}
