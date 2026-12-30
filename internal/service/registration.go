//go:build linux || darwin

package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/weside-ai/weside-cli/internal/crew"
)

const schemaVersion = 1

// ErrNotInstalled means that there is no registration.
var ErrNotInstalled = errors.New("the service is not installed")

// KeptNames are the only variables of the installing shell a child may get.
var KeptNames = []string{
	"WE_STATE_DIR", "CLAUDE_CONFIG_DIR", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR",
}

// registration is service.json: what `install` was told. It holds no token.
type registration struct {
	SchemaVersion int    `json:"schema_version"`
	Machine       string `json:"machine"` // a hash of the system's id, "" where it has none
	Manager       string `json:"manager"`
	Program       string `json:"program"` // the CLI, by the path an update keeps
	Stopped       bool   `json:"stopped"` // by the person; holds until `start`
	Crews         []Crew `json:"crews"`
}

// Crew is one registered crew.
type Crew struct {
	Folder   string            `json:"folder"`
	StateDir string            `json:"state_dir"`
	Command  []string          `json:"command"` // the collector; never a shell line
	APIURL   string            `json:"api_url"`
	Account  string            `json:"account"`
	Path     string            `json:"path"`
	Lang     string            `json:"lang"`
	Env      map[string]string `json:"env"`
}

func (s *Service) file(name string) string { return filepath.Join(s.Dir, name) }

func (s *Service) registrationFile() string { return s.file("service.json") }

// load reads the registration. What it names is started with the person's
// login, so a file somebody else could have written counts for nothing.
func (s *Service) load() (*registration, error) {
	path := s.registrationFile()
	for _, p := range []string{path, s.Dir} {
		info, err := os.Stat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotInstalled
		}
		if err != nil {
			return nil, fmt.Errorf("reading the service's registration: %w", err)
		}
		if owner, ok := info.Sys().(*syscall.Stat_t); !ok || int(owner.Uid) != os.Geteuid() || info.Mode().Perm()&0o022 != 0 {
			return nil, fmt.Errorf("%s belongs to someone else or others may write it, so nothing it names is started; run: weside crew service uninstall, then install it again", p)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading the service's registration: %w", err)
	}
	r := &registration{}
	if err := json.Unmarshal(data, r); err != nil || r.Program == "" || !complete(r.Crews) {
		return nil, fmt.Errorf("%s cannot be read; run: weside crew service uninstall, then install it again", path)
	}
	if r.SchemaVersion != schemaVersion {
		return nil, fmt.Errorf("%s has version %d, this CLI knows %d; update the CLI, or run: weside crew service uninstall, then install it again", path, r.SchemaVersion, schemaVersion)
	}
	return r, nil
}

// complete reports whether each crew names its account and its address: without
// them a carrier would send for whoever is signed in, and to the CLI's own address.
func complete(crews []Crew) bool {
	return len(crews) > 0 && !slices.ContainsFunc(crews, func(c Crew) bool { return c.Account == "" || c.APIURL == "" })
}

func (s *Service) save(r *registration) error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(s.Dir, 0o700); err != nil { //nolint:gosec // a folder
		return err
	}
	return writeJSON(s.registrationFile(), r)
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return crew.ReplaceFile(path, append(data, '\n'), true)
}

// environment is all a child of this crew gets.
func (c *Crew) environment(home string) []string {
	env := []string{"HOME=" + home, "PATH=" + c.Path, "LANG=" + c.Lang}
	for _, name := range KeptNames {
		if value, ok := c.Env[name]; ok {
			env = append(env, name+"="+value)
		}
	}
	return env
}

// keep picks the named variables that are set. An address with a sign-in in it
// is left out, and what is said about it does not repeat it.
func keep(names []string, lookup func(string) (string, bool)) (env map[string]string, notes []string, err error) {
	env = map[string]string{}
	for _, name := range names {
		if !slices.Contains(KeptNames, name) {
			return nil, nil, fmt.Errorf("%s is not kept for the service; possible are %s", name, strings.Join(KeptNames, ", "))
		}
		value, ok := lookup(name)
		if !ok || value == "" {
			continue
		}
		if strings.HasSuffix(name, "_PROXY") && strings.Contains(value, "@") {
			notes = append(notes, name+" holds a sign-in and is not stored, so the service goes without this proxy")
			continue
		}
		env[name] = value
	}
	return env, notes, nil
}

// cleanPath drops what depends on the folder somebody stands in.
func cleanPath(path string) string {
	var kept []string
	for _, dir := range filepath.SplitList(path) {
		if filepath.IsAbs(dir) && !slices.Contains(kept, dir) {
			kept = append(kept, dir)
		}
	}
	return strings.Join(kept, string(filepath.ListSeparator))
}
