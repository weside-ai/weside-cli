//go:build linux || darwin

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/weside-ai/weside-cli/internal/crew"
	"github.com/weside-ai/weside-cli/internal/filelock"
)

// Service is the one service of this person on this machine.
type Service struct {
	Home    string
	Dir     string // of its files
	Version string // of this program
	// SignedIn names the account of the login stored for an API address.
	SignedIn func(apiURL string) (string, error)

	system    system
	machine   func() string
	lingerDir string
	timing    timing
	manager   manager // nil: the machine's own
	self      process
	become    func(program string, args, env []string) error // syscall.Exec
}

// New returns the service whose files are in ~/.weside/crew.
func New(home, version string, signedIn func(apiURL string) (string, error)) *Service {
	return &Service{
		Home: home, Dir: filepath.Join(home, ".weside", "crew"), Version: version, SignedIn: signedIn,
		system: runSystem, machine: machineID, lingerDir: "/var/lib/systemd/linger", timing: usual,
		self: processOf(os.Getpid()), become: syscall.Exec,
	}
}

func (s *Service) stateFile() string { return s.file("service.state.json") }

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// managerNamed is the one a registration was written with.
func (s *Service) managerNamed(name string) manager {
	if s.manager != nil {
		return s.manager
	}
	for _, m := range s.managers() {
		if m.name() == name {
			return m
		}
	}
	return manual{s}
}

// errRuns means that another process holds the service's lock.
var errRuns = errors.New("the service already runs")

// lock holds the one service of this person. A look at it by somebody else is
// waited out.
func (s *Service) lock(wait time.Duration) (release func(), err error) {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(s.file("service.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	waitFor(wait, func() bool {
		err = filelock.TryLock(file)
		return !errors.Is(err, filelock.ErrHeld)
	})
	if err != nil {
		_ = file.Close()
		if errors.Is(err, filelock.ErrHeld) {
			return nil, errRuns
		}
		return nil, err
	}
	return func() { _ = filelock.Unlock(file); _ = file.Close() }, nil
}

// versionOf asks a program for its version, "" when it does not answer as the
// CLI does.
func (s *Service) versionOf(ctx context.Context, program string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, "version")
	cmd.Env = []string{"HOME=" + s.Home, "PATH=/usr/bin:/bin"}
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	first, _, _ := strings.Cut(string(out), "\n")
	version, ok := strings.CutPrefix(first, "weside ")
	if err != nil || !ok {
		return ""
	}
	return strings.TrimSpace(version)
}

// InstallOptions are what `install` was told.
type InstallOptions struct {
	Folder, StateDir string
	Command          []string
	KeepEnv          []string
	APIURL           string
	Program          string // this CLI, as it was called
	LookupEnv        func(string) (string, bool)
}

// Install registers a crew, writes the unit and starts the service, except
// after a `stop`. What it has to say goes to out.
func (s *Service) Install(ctx context.Context, o *InstallOptions, out io.Writer) error {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }
	before, err := s.load()
	if err != nil && !errors.Is(err, ErrNotInstalled) {
		if _, statErr := os.Stat(s.Dir); statErr != nil {
			return err
		}
		// A folder others may write is put right by save; a file is not trusted.
		_ = os.Chmod(s.Dir, 0o700) //nolint:gosec // a folder
		if before, err = s.load(); err != nil && !errors.Is(err, ErrNotInstalled) {
			return err
		}
	}
	one, notes, err := s.crewOf(o)
	if err != nil {
		return err
	}
	if before != nil && before.Crews[0].Folder != one.Folder {
		return fmt.Errorf("This machine already carries the crew in %s. A second crew on one machine is not possible yet. "+ //nolint:staticcheck // a sentence for the person
			"To use this one instead, remove the service first: weside crew service uninstall", before.Crews[0].Folder)
	}
	program, err := stableProgram(o.Program)
	if err != nil {
		return err
	}
	m := s.manager
	if m == nil {
		m = s.detect()
	}
	if m.bound() && s.machine() == "" {
		return errors.New("the system does not tell the id of this machine, so a copy of this home directory could not be told from it; nothing was installed")
	}
	r := &registration{
		SchemaVersion: schemaVersion, Machine: s.machine(), Manager: m.name(), Program: program,
		Stopped: before != nil && before.Stopped, Crews: []Crew{*one},
	}
	for _, note := range notes {
		say("%s", note)
	}
	if before != nil && s.copied(before, s.managerNamed(before.Manager)) {
		if err := s.layIDAside(); err != nil {
			return fmt.Errorf("laying the other machine's id aside: %w", err)
		}
		say("This home directory was copied from another machine, so this one gets an id of its own. It sends nothing until you give it the board: weside crew move <circle-id>")
	}
	// The registration first: a unit without one starts nothing.
	if err := s.save(r); err != nil {
		return fmt.Errorf("writing the registration: %w", err)
	}
	if err := m.install(program); err != nil {
		return fmt.Errorf("the crew is registered, but the system took no service for it; run the same command again: %w", err)
	}
	if before != nil && before.Manager != r.Manager {
		if err := s.managerNamed(before.Manager).remove(); err != nil {
			return fmt.Errorf("removing the earlier service from the system: %w", err)
		}
	}
	if r.Stopped {
		say("The new values are stored. The service is still stopped; start it with: weside crew service start")
		return nil
	}
	if err := s.halt(m); err != nil {
		return err
	}
	return s.launch(ctx, m, r)
}

func (s *Service) crewOf(o *InstallOptions) (one *Crew, notes []string, err error) {
	folder, err := realFolder(o.Folder)
	if err != nil {
		return nil, nil, fmt.Errorf("the crew's folder: %w", err)
	}
	if o.StateDir == "" {
		return nil, nil, errors.New("the crew's state directory is missing: --state-dir")
	}
	stateDir, err := filepath.Abs(o.StateDir)
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("the crew's state directory: %w", err)
	}
	if len(o.Command) == 0 {
		return nil, nil, errors.New("the command that writes the crew's documents is missing; it follows after --")
	}
	command, err := exec.LookPath(o.Command[0])
	if err != nil {
		return nil, nil, fmt.Errorf("the command that writes the crew's documents: %w", err)
	}
	if command, err = filepath.Abs(command); err != nil {
		return nil, nil, err
	}
	if strings.Contains(o.APIURL, "@") { // it would stand in files and arguments; not repeated here either
		return nil, nil, errors.New("the API URL holds a sign-in; give it without the part before the @")
	}
	account, err := s.SignedIn(o.APIURL)
	if err != nil {
		return nil, nil, err
	}
	if account == "" {
		return nil, nil, errors.New("the stored login names no account; run: weside auth login")
	}
	env, notes, err := keep(o.KeepEnv, o.LookupEnv)
	if err != nil {
		return nil, nil, err
	}
	path, _ := o.LookupEnv("PATH")
	lang, _ := o.LookupEnv("LANG")
	if lang == "" {
		lang = "C.UTF-8"
	}
	return &Crew{
		Folder: folder, StateDir: stateDir, Command: append([]string{command}, o.Command[1:]...),
		APIURL: o.APIURL, Account: account, Path: cleanPath(path), Lang: lang, Env: env,
	}, notes, nil
}

func realFolder(path string) (string, error) {
	if path == "" {
		return "", errors.New("it is missing: --crew-dir")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	realPath, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(realPath); err != nil || !info.IsDir() {
		return "", fmt.Errorf("%s is no folder", realPath)
	}
	return realPath, nil
}

// stableProgram is the path an update leaves in place. A package manager may
// have been passed by: then its link on the PATH is taken for the same file.
func stableProgram(program string) (string, error) {
	if strings.Contains(program, "/_npx/") {
		return "", errors.New("this CLI runs from the cache of npx, which is cleared at any time; install it first: npm install -g weside-cli")
	}
	if strings.Contains(program, "/Caskroom/") || strings.Contains(program, "/Cellar/") {
		if link, err := exec.LookPath("weside"); err == nil && filepath.IsAbs(link) && sameFile(link, program) {
			return link, nil
		}
	}
	return program, nil
}

func sameFile(a, b string) bool {
	one, err := os.Stat(a)
	if err != nil {
		return false
	}
	other, err := os.Stat(b)
	return err == nil && os.SameFile(one, other)
}

// ErrNotStarted means that everything is installed and the service does not run
// yet. Where a manager looks after it, it is tried again by itself.
var ErrNotStarted = errors.New("the service does not run yet; look again with: weside crew service status")

// launch starts the service and waits until it runs.
func (s *Service) launch(ctx context.Context, m manager, r *registration) error {
	if err := m.start(r); err != nil {
		return fmt.Errorf("%w (%w)", ErrNotStarted, err)
	}
	for range 100 {
		if s.readState().Service.alive() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return ErrNotStarted
}

// halt ends the service that runs, whoever started it, and what a killed one
// left behind. It returns once all of it is gone.
func (s *Service) halt(m manager) error {
	m.stop()
	running := s.readState().Service
	if running.alive() {
		_ = syscall.Kill(running.PID, syscall.SIGTERM)
	}
	release, err := s.lock(4 * s.timing.grace)
	if errors.Is(err, errRuns) && running.alive() { // it does not answer
		_ = syscall.Kill(running.PID, syscall.SIGKILL)
		release, err = s.lock(s.timing.grace)
	}
	if err != nil {
		return fmt.Errorf("the service did not end: %w", err)
	}
	defer release()
	s.clear()
	return nil
}

// clear ends children no service looks after. Whoever calls it holds the lock.
func (s *Service) clear() (ended int) {
	st := s.readState()
	left := make([]process, 0, len(st.Children))
	for i := range st.Children {
		left = append(left, st.Children[i].Process)
		st.Children[i].Process = process{}
	}
	ended = endLeftovers(left, s.timing.grace)
	if st.SchemaVersion != 0 {
		st.Service = process{}
		_ = writeJSON(s.stateFile(), st)
	}
	return ended
}

// Start starts an installed service and takes an earlier `stop` back. At boot
// it does neither without a registration or after a stop, and says nothing.
func (s *Service) Start(ctx context.Context, atBoot bool) error {
	r, err := s.load()
	if atBoot && (errors.Is(err, ErrNotInstalled) || err == nil && r.Stopped) {
		return nil
	}
	if err != nil {
		return err
	}
	m := s.managerNamed(r.Manager)
	if s.copied(r, m) {
		return errors.New(textCopied) //nolint:staticcheck // a sentence for the person
	}
	if r.Stopped {
		r.Stopped = false
		if err := s.save(r); err != nil {
			return err
		}
	}
	if s.readState().Service.alive() {
		return nil
	}
	return s.launch(ctx, m, r)
}

// Stop ends the service and keeps it from starting until Start.
func (s *Service) Stop() error {
	r, err := s.load()
	if err != nil {
		return err
	}
	if !r.Stopped {
		r.Stopped = true
		if err := s.save(r); err != nil {
			return err
		}
	}
	return s.halt(s.managerNamed(r.Manager))
}

// Uninstall ends the service and removes its unit and files. It works on what
// is there, so a second one finishes what a first could not.
func (s *Service) Uninstall() (note string, err error) {
	if r, err := s.load(); err == nil {
		if s.copied(r, s.managerNamed(r.Manager)) { // an install after this one would not know
			if err := s.layIDAside(); err != nil {
				return "", fmt.Errorf("laying the other machine's id aside: %w", err)
			}
		}
		if !r.Stopped {
			r.Stopped = true
			_ = s.save(r)
		}
	}
	managers := s.managers()
	if s.manager != nil {
		managers = []manager{s.manager}
	}
	for _, m := range managers {
		if err := s.halt(m); err != nil {
			return "", err
		}
		if err := m.remove(); err != nil {
			return "", fmt.Errorf("removing the service from the system: %w", err)
		}
	}
	l := s.logFile()
	for _, path := range []string{s.registrationFile(), s.stateFile(), l.path, l.older(), s.file("service.lock")} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return s.lingerNote(), nil
}

// copied reports a registration from another machine: then the folders, the
// account and the machine's own id came with it, and two would send as one.
func (s *Service) copied(r *registration, m manager) bool {
	return m.bound() && s.otherMachine(r)
}

// layIDAside makes room for an id of this machine's own, which the collector
// makes where none is. weside takes a board from one id only, so this machine is
// then refused until the person moves the board. Only for a copied home, and
// before the registration names this machine or goes: after that nothing tells any more.
func (s *Service) layIDAside() error {
	for _, name := range []string{"document_id", "document_id.next"} {
		if err := os.Rename(s.file(name), s.file(name+".copied")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (s *Service) otherMachine(r *registration) bool {
	now := s.machine()
	return r.Machine != "" && now != "" && r.Machine != now
}

// Run is the service itself. It returns when ctx ends or the person stopped it;
// for a new version of the CLI it does not return but becomes that one. why says
// what kept it from running at all.
func (s *Service) Run(ctx context.Context, echo io.Writer) (why string, err error) {
	r, err := s.load()
	if errors.Is(err, ErrNotInstalled) {
		return "the service is not installed", nil
	}
	if err != nil {
		return "", err
	}
	log := s.logFile()
	log.echo = echo
	defer log.close()
	switch {
	case r.Stopped:
		return "the service was stopped by you; start it with: weside crew service start", nil
	case s.copied(r, s.managerNamed(r.Manager)):
		log.line("service", textCopied)
		return textCopied, nil
	}
	release, err := s.lock(2 * time.Second)
	if err != nil {
		return "", err
	}
	defer release()
	if n := s.clear(); n > 0 {
		log.line("service", fmt.Sprintf("ended %d programs an earlier service left", n))
	}
	// Waiting and clearing took their time: what the person said meanwhile holds.
	watch := crew.Watch(s.registrationFile())
	if r, err = s.load(); errors.Is(err, ErrNotInstalled) || err == nil && r.Stopped {
		return "the service was stopped or removed while it started", nil
	} else if err != nil {
		return "", err
	}
	log.line("service", "started, version "+s.Version)
	if !newSupervisor(s, r, watch, log).run(ctx) {
		return "", nil
	}
	if ctx.Err() != nil { // it came while the children ended; the new program would not know
		log.line("service", "ending")
		return "", nil
	}
	log.close()
	err = s.become(r.Program, []string{r.Program, "crew", "service", "run"}, os.Environ())
	err = fmt.Errorf("going on with the new version: %w", err)
	log.line("service", err.Error())
	return "", err
}
