package auth_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/viper"

	"github.com/weside-ai/weside-cli/internal/auth"
	"github.com/weside-ai/weside-cli/internal/config"
	"github.com/weside-ai/weside-cli/internal/filelock"
)

// fakeJWT builds an unsigned JWT whose payload carries exp — enough for
// GetToken, which reads exp without verifying the signature.
func fakeJWT(t *testing.T, exp time.Time, nonce string) string {
	t.Helper()
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload, err := json.Marshal(map[string]any{"exp": exp.Unix(), "sub": "user-1", "n": nonce})
	if err != nil {
		t.Fatal(err)
	}
	return header + "." + enc.EncodeToString(payload) + ".sig"
}

// fakeTokenServer is a Supabase OAuth token endpoint with refresh-token
// rotation and reuse detection: each refresh token is valid exactly once, a
// replayed one answers invalid_grant (what burns a chain at Supabase).
type fakeTokenServer struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	valid    string
	issued   int
	requests atomic.Int32
	delay    time.Duration
	fail     bool
}

func newFakeTokenServer(t *testing.T, validRefresh string) *fakeTokenServer {
	t.Helper()
	f := &fakeTokenServer{t: t, valid: validRefresh, delay: 300 * time.Millisecond}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTokenServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/auth/v1/oauth/token" {
		http.NotFound(w, r)
		return
	}
	f.requests.Add(1)
	time.Sleep(f.delay)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if f.fail || r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != f.valid {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Invalid Refresh Token"}`))
		return
	}
	f.issued++
	f.valid = fmt.Sprintf("rotated-refresh-%d", f.issued)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token":  fakeJWT(f.t, time.Now().Add(time.Hour), fmt.Sprint(f.issued)),
		"refresh_token": f.valid,
		"expires_in":    3600,
		"token_type":    "bearer",
	})
}

// setupHome points HOME at a temp dir, writes credentials.json there and
// routes auth-config resolution to the fake server via the override.
func setupHome(t *testing.T, supabaseURL string, tokens auth.Tokens) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("WESIDE_TOKEN", "")
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("supabase_url", supabaseURL)
	viper.Set("supabase_anon_key", "test-anon-key")
	if err := auth.NewStorage(config.DefaultAPIURL).Save(&tokens); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, ".weside", "credentials.json")
}

func readTokens(t *testing.T, path string) auth.Tokens {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var tok auth.Tokens
	if err := json.Unmarshal(data, &tok); err != nil {
		t.Fatal(err)
	}
	return tok
}

func expOf(t *testing.T, token string) time.Time {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %d parts", len(parts))
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatal(err)
	}
	return time.Unix(claims.Exp, 0)
}

func TestGetTokenRefreshesExpiredToken(t *testing.T) {
	fake := newFakeTokenServer(t, "refresh-0")
	fake.delay = 0
	expired := fakeJWT(t, time.Now().Add(-time.Minute), "old")
	path := setupHome(t, fake.srv.URL, auth.Tokens{AccessToken: expired, RefreshToken: "refresh-0"})

	token, err := auth.GetToken()
	if err != nil {
		t.Fatalf("GetToken() error: %v", err)
	}
	if token == expired || !expOf(t, token).After(time.Now()) {
		t.Fatalf("GetToken() returned a token that is not fresh")
	}
	if n := fake.requests.Load(); n != 1 {
		t.Fatalf("refresh requests = %d, want 1", n)
	}
	stored := readTokens(t, path)
	if stored.AccessToken != token || stored.RefreshToken != "rotated-refresh-1" {
		t.Fatalf("stored pair not rotated (refresh=%q)", stored.RefreshToken)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials mode = %v (err %v), want 0600", info.Mode().Perm(), err)
	}
}

func TestGetTokenRefreshesWithinLeeway(t *testing.T) {
	fake := newFakeTokenServer(t, "refresh-0")
	fake.delay = 0
	soon := fakeJWT(t, time.Now().Add(30*time.Second), "soon")
	setupHome(t, fake.srv.URL, auth.Tokens{AccessToken: soon, RefreshToken: "refresh-0"})

	token, err := auth.GetToken()
	if err != nil {
		t.Fatalf("GetToken() error: %v", err)
	}
	if token == soon || fake.requests.Load() != 1 {
		t.Fatalf("token expiring in 30 s was not refreshed (requests=%d)", fake.requests.Load())
	}
}

func TestGetTokenFreshTokenNoRefresh(t *testing.T) {
	fake := newFakeTokenServer(t, "refresh-0")
	fresh := fakeJWT(t, time.Now().Add(time.Hour), "fresh")
	setupHome(t, fake.srv.URL, auth.Tokens{AccessToken: fresh, RefreshToken: "refresh-0"})

	token, err := auth.GetToken()
	if err != nil {
		t.Fatalf("GetToken() error: %v", err)
	}
	if token != fresh || fake.requests.Load() != 0 {
		t.Fatalf("fresh token changed or refreshed (requests=%d)", fake.requests.Load())
	}
}

func TestGetTokenEnvShortCircuitsRefresh(t *testing.T) {
	const envValue = "env-value-unchanged"
	fake := newFakeTokenServer(t, "refresh-0")
	expired := fakeJWT(t, time.Now().Add(-time.Minute), "old")
	setupHome(t, fake.srv.URL, auth.Tokens{AccessToken: expired, RefreshToken: "refresh-0"})
	t.Setenv("WESIDE_TOKEN", envValue)

	token, err := auth.GetToken()
	if err != nil {
		t.Fatalf("GetToken() error: %v", err)
	}
	if token != envValue || fake.requests.Load() != 0 {
		t.Fatalf("WESIDE_TOKEN not returned unchanged (requests=%d)", fake.requests.Load())
	}
}

func TestGetTokenRefreshFailureLeavesFileUntouched(t *testing.T) {
	fake := newFakeTokenServer(t, "refresh-0")
	fake.delay = 0
	fake.fail = true
	expired := fakeJWT(t, time.Now().Add(-time.Minute), "old")
	path := setupHome(t, fake.srv.URL, auth.Tokens{AccessToken: expired, RefreshToken: "refresh-0"})
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	token, err := auth.GetToken()
	if err == nil {
		t.Fatalf("GetToken() expected an error on refresh failure, got a token")
	}
	if token != "" {
		t.Fatalf("GetToken() returned a token alongside its error")
	}
	if !strings.Contains(err.Error(), "weside auth login") {
		t.Fatalf("error does not ask for re-login: %v", err)
	}
	if strings.Contains(err.Error(), "refresh-0") || strings.Contains(err.Error(), expired) {
		t.Fatalf("error message carries a token")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("credentials file changed after a failed refresh")
	}
}

// A revoked login and a dead network are two errors: a process that runs for
// weeks gives up on the first and retries the second.
func TestRefreshFailuresAreToldApart(t *testing.T) {
	respond := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}
	tests := []struct {
		name    string
		handler http.HandlerFunc // nil: nothing listens
		want    error            // nil: neither class
	}{
		{"invalid_grant", respond(400, `{"error":"invalid_grant"}`), auth.ErrLoginRequired},
		{"an ended session by its Supabase code", respond(400, `{"error_code":"refresh_token_not_found"}`), auth.ErrLoginRequired},
		{"another refusal", respond(400, `{"error":"invalid_client"}`), nil},
		{"429", respond(429, `{}`), auth.ErrRenewalFailed},
		{"503", respond(503, `down`), auth.ErrRenewalFailed},
		{"no network", nil, auth.ErrRenewalFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(tt.handler)
			if tt.handler == nil {
				srv.Close()
			} else {
				t.Cleanup(srv.Close)
			}
			setupHome(t, srv.URL, auth.Tokens{AccessToken: fakeJWT(t, time.Now().Add(-time.Minute), "old"), RefreshToken: "refresh-0"})
			_, err := auth.GetToken()
			if err == nil {
				t.Fatal("want an error")
			}
			for _, class := range []error{auth.ErrLoginRequired, auth.ErrRenewalFailed} {
				if got := errors.Is(err, class); got != errors.Is(tt.want, class) {
					t.Errorf("errors.Is(%v, %v) = %v", err, class, got)
				}
			}
			if advised := strings.Contains(err.Error(), "weside auth login"); advised == errors.Is(tt.want, auth.ErrRenewalFailed) {
				t.Errorf("the advice to log in again is wrong in %q", err)
			}
		})
	}
	t.Run("no login at all", func(t *testing.T) {
		path := setupHome(t, "http://unused.test", auth.Tokens{AccessToken: "x"})
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if _, err := auth.GetToken(); !errors.Is(err, auth.ErrLoginRequired) {
			t.Errorf("GetToken() = %v, want ErrLoginRequired", err)
		}
	})
}

// A login or logout waits for a renewal that is under way.
func TestLoginAndLogoutWaitForTheRenewal(t *testing.T) {
	old, fresh := auth.Tokens{AccessToken: "old"}, auth.Tokens{AccessToken: "new"}
	for name, change := range map[string]func(*auth.Storage) error{
		"login":  func(s *auth.Storage) error { return s.Save(&fresh) },
		"logout": func(s *auth.Storage) error { return s.Delete() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path := setupHome(t, "http://unused.test", old)
				before, _ := os.ReadFile(path)
				renewal, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = renewal.Close() }()
				if err := filelock.TryLock(renewal); err != nil {
					t.Fatal(err)
				}
				storage := auth.NewStorage("https://api.weside.ai")
				storage.SetFilePath(path)
				done := make(chan error, 1)
				go func() { done <- change(storage) }()
				time.Sleep(time.Second)
				if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
					t.Error("the file was changed during a renewal")
				}
				_ = filelock.Unlock(renewal)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if after, _ := os.ReadFile(path); bytes.Equal(before, after) {
					t.Error("nothing was changed after the renewal")
				}
			})
		})
	}
}

// A CLI from before that lock can still change the file during a renewal: the
// renewal then drops its own result, a refusal too.
func TestRenewalGivesWayToALoginOrLogout(t *testing.T) {
	newLogin := fakeJWT(t, time.Now().Add(time.Hour), "new login")
	for _, status := range []int{200, 400} {
		for _, loggedOut := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d, logged out %v", status, loggedOut), func(t *testing.T) {
				var path string
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if loggedOut {
						_ = os.Remove(path)
					} else {
						_ = os.WriteFile(path, []byte(`{"access_token":"`+newLogin+`","refresh_token":"other"}`), 0o600)
					}
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"error":"invalid_grant","access_token":"renewed","refresh_token":"r"}`))
				}))
				defer srv.Close()
				path = setupHome(t, srv.URL, auth.Tokens{AccessToken: fakeJWT(t, time.Now().Add(-time.Minute), "old"), RefreshToken: "refresh-0"})
				got, err := auth.GetToken()
				if loggedOut {
					if _, statErr := os.Stat(path); statErr == nil || !errors.Is(err, auth.ErrLoginRequired) {
						t.Errorf("the login came back (%v), GetToken: %v", statErr == nil, err)
					}
					return
				}
				if err != nil || got != newLogin || readTokens(t, path).AccessToken != newLogin {
					t.Errorf("the new login was not kept or not used: %v", err)
				}
			})
		}
	}
}

// RenewToken replaces a token the backend rejected before its exp, and spends
// no refresh token when another process has already renewed the session.
func TestRenewToken(t *testing.T) {
	fake := newFakeTokenServer(t, "refresh-0")
	fake.delay = 0
	fresh := fakeJWT(t, time.Now().Add(time.Hour), "fresh")
	setupHome(t, fake.srv.URL, auth.Tokens{AccessToken: fresh, RefreshToken: "refresh-0"})

	if got, err := auth.RenewToken("an older one"); err != nil || got != fresh || fake.requests.Load() != 0 {
		t.Fatalf("a renewed session was renewed again (%d requests, %v)", fake.requests.Load(), err)
	}
	if got, err := auth.RenewToken(fresh); err != nil || got == fresh || fake.requests.Load() != 1 {
		t.Fatalf("the rejected token was not replaced (%d requests, %v)", fake.requests.Load(), err)
	}
}

func TestGetTokenExpiredWithoutRefreshToken(t *testing.T) {
	fake := newFakeTokenServer(t, "refresh-0")
	expired := fakeJWT(t, time.Now().Add(-time.Minute), "old")
	setupHome(t, fake.srv.URL, auth.Tokens{AccessToken: expired})

	if _, err := auth.GetToken(); err == nil || !strings.Contains(err.Error(), "weside auth login") {
		t.Fatalf("GetToken() = %v, want a re-login error", err)
	}
	if fake.requests.Load() != 0 {
		t.Fatalf("refresh sent without a refresh token")
	}
}

// AC 7: concurrent callers on one credentials file send exactly one refresh.
// Without the lock both would send refresh-0; the fake answers the second with
// invalid_grant, as Supabase's reuse detection would.
func TestGetTokenConcurrentGoroutinesRefreshOnce(t *testing.T) {
	fake := newFakeTokenServer(t, "refresh-0")
	expired := fakeJWT(t, time.Now().Add(-time.Minute), "old")
	path := setupHome(t, fake.srv.URL, auth.Tokens{AccessToken: expired, RefreshToken: "refresh-0"})

	const n = 4
	var wg sync.WaitGroup
	tokens := make([]string, n)
	errs := make([]error, n)
	start := make(chan struct{})
	for i := range n {
		wg.Go(func() {
			<-start
			tokens[i], errs[i] = auth.GetToken()
		})
	}
	close(start)
	wg.Wait()

	for i := range n {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if !expOf(t, tokens[i]).After(time.Now()) {
			t.Fatalf("caller %d got a stale token", i)
		}
	}
	if got := fake.requests.Load(); got != 1 {
		t.Fatalf("refresh requests = %d, want exactly 1", got)
	}
	if stored := readTokens(t, path); stored.RefreshToken != "rotated-refresh-1" {
		t.Fatalf("stored refresh token = %q, want rotated-refresh-1", stored.RefreshToken)
	}
}

// helperEnv selects the subprocess mode of TestHelperGetTokenProcess.
const helperEnv = "WESIDE_TEST_GETTOKEN_HELPER"

// TestHelperGetTokenProcess is not a test on its own: the two-process test
// re-executes the test binary into it, so each process holds its own lock fd.
func TestHelperGetTokenProcess(t *testing.T) {
	if os.Getenv(helperEnv) != "1" {
		t.Skip("subprocess helper")
	}
	viper.Set("supabase_url", os.Getenv("HELPER_SUPABASE_URL"))
	viper.Set("supabase_anon_key", "test-anon-key")
	token, err := auth.GetToken()
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper error:", err)
		os.Exit(3)
	}
	fmt.Print("TOKEN=" + token)
	os.Exit(0)
}

func TestGetTokenTwoProcessesRefreshOnce(t *testing.T) {
	fake := newFakeTokenServer(t, "refresh-0")
	expired := fakeJWT(t, time.Now().Add(-time.Minute), "old")
	path := setupHome(t, fake.srv.URL, auth.Tokens{AccessToken: expired, RefreshToken: "refresh-0"})
	home := filepath.Dir(filepath.Dir(path))

	type result struct {
		out []byte
		err error
	}
	results := make([]result, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		cmd := exec.Command(os.Args[0], //nolint:gosec // G702: re-executes this test binary
			"-test.run=^TestHelperGetTokenProcess$", "-test.count=1")
		cmd.Env = append(os.Environ(),
			helperEnv+"=1",
			"HOME="+home,
			"USERPROFILE="+home,
			"WESIDE_TOKEN=",
			"HELPER_SUPABASE_URL="+fake.srv.URL,
		)
		wg.Go(func() {
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil {
				err = fmt.Errorf("%w: %s", err, stderr.String())
			}
			results[i] = result{out, err}
		})
	}
	wg.Wait()

	for i, r := range results {
		if r.err != nil {
			t.Fatalf("process %d: %v", i, r.err)
		}
		idx := bytes.Index(r.out, []byte("TOKEN="))
		if idx < 0 {
			t.Fatalf("process %d printed no token", i)
		}
		tok := strings.Fields(string(r.out[idx+len("TOKEN="):]))[0]
		if !expOf(t, tok).After(time.Now()) {
			t.Fatalf("process %d got a stale token", i)
		}
	}
	if got := fake.requests.Load(); got != 1 {
		t.Fatalf("refresh requests across two processes = %d, want exactly 1", got)
	}
	if stored := readTokens(t, path); stored.RefreshToken != "rotated-refresh-1" {
		t.Fatalf("stored refresh token = %q, want rotated-refresh-1", stored.RefreshToken)
	}
}

func TestGetTokenPartialOverrideRefusesRefresh(t *testing.T) {
	fake := newFakeTokenServer(t, "refresh-0")
	expired := fakeJWT(t, time.Now().Add(-time.Minute), "old")
	setupHome(t, fake.srv.URL, auth.Tokens{AccessToken: expired, RefreshToken: "refresh-0"})
	viper.Set("supabase_anon_key", "")

	if _, err := auth.GetToken(); !errors.Is(err, auth.ErrPartialOverride) {
		t.Fatalf("GetToken() = %v, want ErrPartialOverride", err)
	}
	if fake.requests.Load() != 0 {
		t.Fatalf("refresh sent against a half-overridden auth config")
	}
}

// A backend whose auth config cannot be resolved falls back to production's
// Supabase; a session of another backend must not send its refresh token
// there.
func TestGetTokenFallbackConfigRefusesRefreshForOtherBackend(t *testing.T) {
	fake := newFakeTokenServer(t, "refresh-0")
	expired := fakeJWT(t, time.Now().Add(-time.Minute), "old")
	setupHome(t, fake.srv.URL, auth.Tokens{AccessToken: expired, RefreshToken: "refresh-0"})
	viper.Set("supabase_url", "")
	viper.Set("supabase_anon_key", "")
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(down.Close)
	viper.Set("api_url", down.URL)
	// The session belongs to that backend's environment, not to prod's file.
	storage := auth.NewStorage(down.URL)
	if err := storage.Save(&auth.Tokens{AccessToken: expired, RefreshToken: "refresh-0"}); err != nil {
		t.Fatal(err)
	}
	path := storage.FilePath()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	_, err = auth.GetToken()
	if err == nil || !strings.Contains(err.Error(), "could not resolve the auth config") {
		t.Fatalf("GetToken() = %v, want an auth-config resolution error", err)
	}
	if strings.Contains(err.Error(), "refresh-0") || strings.Contains(err.Error(), expired) {
		t.Fatalf("error message carries a token")
	}
	if fake.requests.Load() != 0 {
		t.Fatalf("refresh sent while the auth config was unresolved")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("credentials file changed after a refused refresh")
	}
}

// A credentials.json that is a symlink keeps its link across a refresh; the
// rotated pair lands in the link's target.
func TestGetTokenRefreshKeepsSymlinkedCredentials(t *testing.T) {
	fake := newFakeTokenServer(t, "refresh-0")
	fake.delay = 0
	expired := fakeJWT(t, time.Now().Add(-time.Minute), "old")
	path := setupHome(t, fake.srv.URL, auth.Tokens{AccessToken: expired, RefreshToken: "refresh-0"})
	target := filepath.Join(t.TempDir(), "creds.json")
	if err := os.Rename(path, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if _, err := auth.GetToken(); err != nil {
		t.Fatalf("GetToken() error: %v", err)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("credentials.json replaced by a regular file")
	}
	if stored := readTokens(t, target); stored.RefreshToken != "rotated-refresh-1" {
		t.Fatalf("link target refresh token = %q, want rotated-refresh-1", stored.RefreshToken)
	}
}

// A refresh in one environment writes only that environment's file and takes
// only that file's lock; the prod login stays byte-identical.
func TestGetTokenRefreshWritesOnlyItsEnvironment(t *testing.T) {
	fake := newFakeTokenServer(t, "refresh-0")
	fake.delay = 0
	prodTok := fakeJWT(t, time.Now().Add(time.Hour), "prod")
	prodPath := setupHome(t, fake.srv.URL, auth.Tokens{AccessToken: prodTok, RefreshToken: "prod-refresh"})
	prodBefore, err := os.ReadFile(prodPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(prodPath + ".lock"); err != nil { // of the login above
		t.Fatal(err)
	}

	viper.Set("api_url", fake.srv.URL) // a loopback backend: the dev environment
	dev := auth.NewStorage(fake.srv.URL)
	if dev.Env() != "dev" || dev.FilePath() == prodPath {
		t.Fatalf("dev storage = %s at %s, want its own file", dev.Env(), dev.FilePath())
	}
	expired := fakeJWT(t, time.Now().Add(-time.Minute), "old")
	if err := dev.Save(&auth.Tokens{AccessToken: expired, RefreshToken: "refresh-0"}); err != nil {
		t.Fatal(err)
	}

	token, err := auth.GetToken()
	if err != nil {
		t.Fatalf("GetToken() error: %v", err)
	}
	if stored := readTokens(t, dev.FilePath()); stored.AccessToken != token || stored.RefreshToken != "rotated-refresh-1" {
		t.Fatalf("dev pair not rotated (refresh=%q)", stored.RefreshToken)
	}
	prodAfter, err := os.ReadFile(prodPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(prodBefore, prodAfter) {
		t.Fatal("prod credentials changed by a dev refresh")
	}
	if _, err := os.Stat(prodPath + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dev refresh touched prod's lock file (stat err %v)", err)
	}

	viper.Set("api_url", "")
	if got, err := auth.GetToken(); err != nil || got != prodTok {
		t.Fatalf("GetToken() for prod after a dev refresh = %v, want the prod token", err)
	}
}

// Credentials written at ~/.weside/credentials.json before per-environment
// storage stay prod's login: no re-login after the upgrade.
func TestLegacyProdCredentialsStillServeProd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("WESIDE_TOKEN", "")
	viper.Reset()
	t.Cleanup(viper.Reset)
	path := filepath.Join(home, ".weside", "credentials.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"access_token":"legacy-prod"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := auth.GetToken(); err != nil || got != "legacy-prod" {
		t.Fatalf("GetToken() = %q, %v; want legacy-prod", got, err)
	}
	viper.Set("api_url", "https://staging.api.weside.ai")
	if _, err := auth.GetToken(); err == nil || !strings.Contains(err.Error(), "not logged in to staging") {
		t.Fatalf("GetToken() for staging = %v, want not logged in to staging", err)
	}
}

func TestEnvironment(t *testing.T) {
	for in, want := range map[string]string{
		"https://api.weside.ai":         "prod",
		"https://api.weside.ai/":        "prod",
		"https://API.weside.ai":         "prod",
		"https://staging.api.weside.ai": "staging",
		"http://localhost:8000":         "dev",
		"http://127.0.0.1:8001":         "dev",
		"http://[::1]:8000":             "dev",
		"https://dev.mobile.weside.ai":  "dev.mobile.weside.ai",
		"https://api.weside.ai:8443":    "api.weside.ai_8443",
		"https://evil.example/../x":     "evil.example",
		"":                              "custom",
		"not a url":                     "custom",
	} {
		if got := auth.Environment(in); got != want {
			t.Errorf("Environment(%q) = %q, want %q", in, got, want)
		}
	}
}
