//go:build linux || darwin

package cmd

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"

	"github.com/weside-ai/weside-cli/internal/auth"
)

// serviceHome is a machine without a service, signed in nowhere.
func serviceHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	viper.Set("api_url", "https://weside.test")
	t.Cleanup(func() {
		viper.Set("api_url", "")
		viper.Set("json", false)
		serviceCrewDir, crewStateDir, serviceKeepEnv, serviceAtBoot = "", "", nil, false
	})
	return home
}

// The plugin asks for an object, whatever state the service is in.
func TestCrewServiceStatusIsAnObject(t *testing.T) {
	home := serviceHome(t)
	viper.Set("json", true)
	for name, prepare := range map[string]func(){
		"not installed": func() {},
		"a damaged registration": func() {
			dir := filepath.Join(home, ".weside", "crew")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "service.json"), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		prepare()
		out := captureStdout(t, func() error {
			if _, err := runRootErr(t, "crew", "service", "status"); err == nil {
				t.Errorf("%s: exits with 0", name)
			}
			return nil
		})
		var st struct {
			OK     *bool `json:"ok"`
			Faults []struct{ Text string }
		}
		if err := json.Unmarshal([]byte(out), &st); err != nil || st.OK == nil || *st.OK || len(st.Faults) != 1 {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

// AC 12: the token of the shell is no sign-in to install with, and the address
// has to be a safe one.
func TestCrewServiceInstallNeedsAStoredLogin(t *testing.T) {
	home := serviceHome(t)
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"account-one"}`))
	token := "a." + claims + ".c"
	t.Setenv("WESIDE_TOKEN", token)
	args := []string{"crew", "service", "install", "--crew-dir", home, "--state-dir", filepath.Join(home, "state"), "--", "sh"}
	if _, err := runRootErr(t, args...); err == nil || !strings.Contains(err.Error(), "auth login") {
		t.Errorf("install without a stored login = %v", err)
	}
	if err := auth.NewStorage("http://weside.test").Save(&auth.Tokens{AccessToken: token}); err != nil {
		t.Fatal(err)
	}
	viper.Set("api_url", "http://weside.test")
	if _, err := runRootErr(t, args...); err == nil || !strings.Contains(err.Error(), "https://") {
		t.Errorf("install for an unsafe address = %v", err)
	}
	viper.Set("api_url", "https://ada:"+"pass-word"+"@weside.test")
	if out, err := runRootErr(t, args...); err == nil || !strings.Contains(err.Error(), "sign-in") || strings.Contains(err.Error()+out, "pass-word") {
		t.Errorf("install for an address with a sign-in = %v, said %q", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, ".weside", "crew", "service.json")); err == nil {
		t.Error("something was registered")
	}
}
