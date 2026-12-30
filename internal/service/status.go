//go:build linux || darwin

package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/weside-ai/weside-cli/internal/auth"
	"github.com/weside-ai/weside-cli/internal/crew"
)

// What the service is doing.
const (
	Running      = "running"
	Stopped      = "stopped"     // by the person
	NotRunning   = "not_running" // though it should
	NotInstalled = "not_installed"
)

// late is how old the last word to weside may be: a quiet crew sends one a minute.
const late = 3 * time.Minute

// Status is what `status` says, and its JSON form.
type Status struct {
	OK               bool         `json:"ok"` // it runs, and weside takes what it sends
	Supported        bool         `json:"supported"`
	Service          string       `json:"service"`
	Begins           *Begins      `json:"begins"`
	VersionRunning   string       `json:"version_running"`
	VersionInstalled string       `json:"version_installed"`
	Crews            []CrewStatus `json:"crews"`
	Faults           []Fault      `json:"faults"`
	Warnings         []Fault      `json:"warnings"`
}

// CrewStatus is one registered crew.
type CrewStatus struct {
	Folder   string         `json:"folder"`
	StateDir string         `json:"state_dir"`
	APIURL   string         `json:"api_url"`
	Circles  []CircleStatus `json:"circles"`
}

// CircleStatus is one document of a crew.
type CircleStatus struct {
	Circle     int        `json:"circle"`
	WrittenAt  time.Time  `json:"document_written_at"`
	AgeSeconds int        `json:"document_age_s"`
	SentAt     *time.Time `json:"sent_at"`
}

// Fault is one thing that is wrong, with what to do.
type Fault struct {
	Code   string `json:"code"`
	Text   string `json:"text"`
	Circle int    `json:"circle,omitempty"`
}

const textCopied = "This home directory was copied from another machine, so nothing is sent. To use the service here, install it anew: weside crew service install"

func (st *Status) fault(code, format string, args ...any) {
	st.Faults = append(st.Faults, Fault{Code: code, Text: fmt.Sprintf(format, args...)})
}

// Status looks at the service and changes nothing. It asks weside nothing.
func (s *Service) Status(ctx context.Context) *Status {
	st := &Status{Supported: true, Service: NotInstalled, Crews: []CrewStatus{}, Faults: []Fault{}, Warnings: []Fault{}}
	r, err := s.load()
	if errors.Is(err, ErrNotInstalled) {
		st.fault(NotInstalled, "The service is not installed. Pick a circle in /we:setup, which installs it.")
		return st
	}
	runs := s.readState()
	if err != nil {
		if st.Service = NotRunning; runs.Service.alive() {
			st.Service = Running
		}
		st.fault("registration", "%s.", err)
		return st
	}
	m := s.managerNamed(r.Manager)
	begins := m.begins()
	st.Begins = &begins
	st.VersionInstalled = s.versionOf(ctx, r.Program)
	switch {
	case runs.Service.alive():
		st.Service, st.VersionRunning = Running, runs.Version
	case r.Stopped:
		st.Service = Stopped
	default:
		st.Service = NotRunning
	}
	now := time.Now()
	documents := make([][]crew.Document, len(r.Crews))
	for i := range r.Crews {
		c := &r.Crews[i]
		documents[i], _ = crew.Documents(c.StateDir)
		one := CrewStatus{Folder: c.Folder, StateDir: c.StateDir, APIURL: c.APIURL, Circles: []CircleStatus{}}
		for _, d := range documents[i] {
			circle := CircleStatus{Circle: d.Circle, WrittenAt: d.WrittenAt.UTC(), AgeSeconds: int(now.Sub(d.WrittenAt).Seconds())}
			if at := crew.ReadReport(c.StateDir, d.Circle).SentAt; !at.IsZero() {
				circle.SentAt = &at
			}
			one.Circles = append(one.Circles, circle)
		}
		st.Crews = append(st.Crews, one)
	}

	if s.otherMachine(r) {
		if m.bound() {
			st.fault("other_machine_home", "%s", textCopied)
		} else {
			st.Warnings = append(st.Warnings, Fault{Code: "machine_changed", Text: "The system's id is another one than at install. That is normal where a container was rebuilt. If this home directory was copied from another machine, install the service anew."})
		}
	}
	if r.Stopped {
		st.fault(Stopped, "It was stopped by you. Start it with: weside crew service start")
		return st
	}
	if st.Service == NotRunning {
		st.fault(NotRunning, "It does not run. Start it with: weside crew service start")
	}
	if st.Service == Running {
		switch {
		case st.VersionInstalled == "":
			st.fault("program", "The installed CLI at %s does not answer. Install it again.", r.Program)
		case st.VersionInstalled != st.VersionRunning:
			st.fault("old_version", "Version %s runs, %s is installed. It changes over by itself within a minute; if it does not, run: weside crew service stop, then start.", orUnknown(st.VersionRunning), st.VersionInstalled)
		}
	}
	for i := range r.Crews {
		s.crewFaults(st, &r.Crews[i], documents[i], &runs, now)
	}
	st.OK = st.Service == Running && len(st.Faults) == 0
	return st
}

func orUnknown(version string) string {
	if version == "" {
		return "an unknown one"
	}
	return version
}

// crewFaults names the causes from the ground up: what a cause explains is not
// said again as a fault of its own.
func (s *Service) crewFaults(st *Status, c *Crew, documents []crew.Document, runs *state, now time.Time) {
	account, err := s.SignedIn(c.APIURL)
	signedIn := false
	switch {
	case errors.Is(err, auth.ErrLoginRequired):
		st.fault("signed_out", "You are signed out, so nothing is sent. Run: weside --api-url %s auth login", c.APIURL)
	case err != nil:
		st.fault("signed_out", "The stored sign-in cannot be read, so nothing is sent. Run: weside --api-url %s auth login", c.APIURL)
	case account != c.Account:
		st.fault(crew.ReasonOtherAccount, "Another account is signed in than at install, so nothing is sent. To send for this one, run install again; to go back, sign in as the other one.")
	default:
		signedIn = true
	}

	collectorFault := true
	collector := collectorOf(runs, c)
	switch {
	case missing(c.Folder):
		st.fault("folder_gone", "The crew's folder %s is gone. Put it back, or remove the service: weside crew service uninstall", c.Folder)
	case missing(c.StateDir):
		st.fault("state_dir_gone", "The crew's state directory %s is gone. If it was moved, run install again.", c.StateDir)
	case st.Service != Running:
	case collector != nil && collector.Code == ExitUnusable && collector.Fails > 0 && collector.Process.PID == 0:
		st.fault("plugin", "The plugin that writes the crew's document is missing or too old, so nothing is sent. Update the plugin.")
	case collector != nil && collector.Fails > 0 && collector.Process.PID == 0:
		st.fault("collector", "The program that writes the crew's document keeps ending: %s, last at %s. What it said is in: weside crew service log", times(collector.Fails), stamp(collector.EndedAt))
	default:
		collectorFault = false
	}
	if st.Service != Running {
		return
	}
	if len(documents) == 0 && !collectorFault {
		st.fault("no_document", "There is no document of the crew yet. It comes within a minute once the crew's repo names a circle; if it does not, look at: weside crew service log")
	}
	for _, d := range documents {
		text, code := circleFault(c, d, childOf(runs, c, d.Circle), now, collectorFault, signedIn)
		if text != "" {
			st.Faults = append(st.Faults, Fault{Code: code, Text: fmt.Sprintf("Circle %d: %s", d.Circle, text), Circle: d.Circle})
		}
	}
}

func circleFault(c *Crew, d crew.Document, carrier *childState, now time.Time, explained, signedIn bool) (text, code string) {
	if now.Sub(d.WrittenAt).Abs() >= usual.fresh {
		if explained {
			return "", ""
		}
		return fmt.Sprintf("its document has not been written since %s, so nothing is sent. If the crew's state directory changed, run install again, else look at: weside crew service log", stamp(d.WrittenAt)), "document_old"
	}
	if !signedIn {
		return "", ""
	}
	report := crew.ReadReport(c.StateDir, d.Circle)
	quiet := now.Sub(report.SentAt) > late
	since := "nothing was sent yet"
	if !report.SentAt.IsZero() {
		since = "nothing was sent since " + stamp(report.SentAt)
	}
	reason := ""
	if report.Reason != nil {
		reason = report.Reason.Code
	}
	if carrier == nil || carrier.Process.PID == 0 { // what it said last is not of now
		reason = ""
		if carrier != nil && carrier.Fails > 0 {
			return fmt.Sprintf("the program that sends it keeps ending: %s, last at %s. What it said is in: weside crew service log", times(carrier.Fails), stamp(carrier.EndedAt)), "carrier"
		}
	}
	switch reason {
	case crew.ReasonLogin:
		return "the sign-in was revoked, so nothing is sent. Run: weside --api-url " + c.APIURL + " auth login", reason
	case crew.ReasonSecondFactor:
		return "the account has a second factor, which weside does not take from this CLI. Signing in again does not help", reason
	case crew.ReasonOtherAccount:
		return "another account is signed in than at install, so nothing is sent. To send for this one, run install again", reason
	case crew.ReasonOtherMachine:
		return fmt.Sprintf("its board is on another machine. To bring it here, run: weside crew move %d", d.Circle), reason
	case crew.ReasonNoCircle:
		return "this circle is gone or takes no board. Pick another one in /we:setup", reason
	case crew.ReasonRefused:
		return "weside refuses the document for its content, so the board stands still. Update the CLI and the plugin; if it stays so, look at: weside crew service log", reason
	case crew.ReasonVersion:
		return report.Reason.Text, reason
	case crew.ReasonNetwork, crew.ReasonNoAnswer, crew.ReasonServer:
		if quiet { // a moment without an answer is no fault
			return fmt.Sprintf("weside cannot be reached or does not answer; %s. It goes on by itself; look at this machine's network if it lasts", since), reason
		}
		return "", ""
	}
	if quiet {
		return since + ". Right after a start wait a minute, else look at: weside crew service log", "silent"
	}
	return "", ""
}

func collectorOf(runs *state, c *Crew) *childState { return childOf(runs, c, 0) }

func childOf(runs *state, c *Crew, circle int) *childState {
	for i := range runs.Children {
		if one := &runs.Children[i]; one.Folder == c.Folder && one.Circle == circle {
			return one
		}
	}
	return nil
}

func missing(folder string) bool {
	_, err := os.Stat(folder)
	return err != nil
}

func times(n int) string {
	if n == 1 {
		return "once"
	}
	return fmt.Sprintf("%d times", n)
}

func stamp(at time.Time) string { return at.UTC().Format("2006-01-02 15:04 UTC") }
