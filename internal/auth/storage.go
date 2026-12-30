// Package auth handles authentication token storage and retrieval.
package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/weside-ai/weside-cli/internal/config"
)

// refreshLeeway is how close to its exp a stored access token may get before
// GetToken refreshes it, so a caller never sends a token that expires in flight.
const refreshLeeway = 60 * time.Second

// resolveTimeout bounds the auth-config resolution before a refresh.
const resolveTimeout = 10 * time.Second

// lockTimeout bounds the wait for another process's refresh: its resolution
// plus its token request (supabaseHTTPClient.Timeout), plus slack.
var lockTimeout = resolveTimeout + supabaseHTTPClient.Timeout + 5*time.Second

// ErrLoginRequired means: there is no login, or the server took it back. Nothing but
// a new `weside auth login` helps.
var ErrLoginRequired = errors.New("login required")

// ErrRenewalFailed means: the session could not be renewed right now (network, 429,
// 5xx). The stored login is untouched and a later try can succeed.
var ErrRenewalFailed = errors.New("session not renewed")

// classified gives an error one of the classes above for errors.Is and keeps
// its text.
type classified struct {
	error
	class error
}

func classify(class, err error) error { return classified{err, class} }

func (c classified) Is(target error) bool { return target == c.class }

func (c classified) Unwrap() error { return c.error }

// Tokens holds the stored authentication tokens.
type Tokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
}

// Storage handles token persistence for one environment. Each environment
// keeps its own file, so a login to one never replaces another's session
// (pinned by TestDevLoginLeavesProdCredentialsUntouched).
type Storage struct {
	filePath string
	env      string
}

// NewStorage returns the token storage of the environment apiURL targets:
// production keeps ~/.weside/credentials.json, every other environment
// ~/.weside/credentials-<env>.json (see Environment).
func NewStorage(apiURL string) *Storage {
	home, _ := os.UserHomeDir()
	env := Environment(apiURL)
	name := "credentials.json"
	if env != EnvProd {
		name = "credentials-" + env + ".json"
	}
	return &Storage{
		filePath: filepath.Join(home, ".weside", name),
		env:      env,
	}
}

// EnvProd is the environment name of config.DefaultAPIURL.
const EnvProd = "prod"

// Environment names the environment an API base URL targets: "prod" for
// api.weside.ai, "staging" for staging.api.weside.ai, "dev" for a loopback
// backend, otherwise the URL's host (and port), reduced to [A-Za-z0-9.-_].
// An unparsable URL is never "prod".
func Environment(apiURL string) string {
	u, err := url.Parse(normalizeAPIURL(apiURL))
	if err != nil || u.Host == "" {
		return "custom"
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "api.weside.ai" && u.Port() == "":
		return EnvProd
	case host == "staging.api.weside.ai" && u.Port() == "":
		return "staging"
	case host == "localhost":
		return "dev"
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return "dev"
	}
	key := host
	if u.Port() != "" {
		key += "_" + u.Port()
	}
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, key)
}

// Env returns the environment name this storage belongs to.
func (s *Storage) Env() string {
	return s.env
}

// FilePath returns the credentials file this storage reads and writes.
func (s *Storage) FilePath() string {
	return s.filePath
}

// SetFilePath overrides the storage file path (for testing).
func (s *Storage) SetFilePath(path string) {
	s.filePath = path
}

// Save stores the tokens of a login. It waits for a renewal under way, whose
// result would else replace them.
func (s *Storage) Save(tokens *Tokens) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	return s.write(tokens)
}

// lock takes the lock every change of the credentials runs under.
func (s *Storage) lock() (func(), error) {
	if err := os.MkdirAll(filepath.Dir(s.filePath), 0o700); err != nil {
		return nil, fmt.Errorf("creating config dir: %w", err)
	}
	return lockFile(s.filePath+".lock", lockTimeout)
}

// write stores tokens to the filesystem with mode 0600. It writes a temp file in
// the same directory and renames it over the old one, so a reader never sees a
// half-written pair.
func (s *Storage) write(tokens *Tokens) error {
	data, err := json.MarshalIndent(tokens, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling tokens: %w", err)
	}

	// Rename onto the symlink's target, not the link: a dotfile setup that
	// links credentials.json keeps its link.
	target := s.filePath
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		target = resolved
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".credentials-*.tmp")
	if err != nil {
		return fmt.Errorf("writing tokens: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing tokens: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing tokens: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing tokens: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("writing tokens: %w", err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("writing tokens: %w", err)
	}
	return nil
}

// Load retrieves stored tokens.
func (s *Storage) Load() (*Tokens, error) {
	data, err := os.ReadFile(s.filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, classify(ErrLoginRequired, fmt.Errorf("not logged in to %s (run: weside auth login)", s.envLabel()))
		}
		return nil, fmt.Errorf("reading tokens: %w", err)
	}

	var tokens Tokens
	if err := json.Unmarshal(data, &tokens); err != nil {
		return nil, fmt.Errorf("parsing tokens: %w", err)
	}

	if tokens.AccessToken == "" {
		return nil, classify(ErrLoginRequired, fmt.Errorf("no access token found for %s (run: weside auth login)", s.envLabel()))
	}

	return &tokens, nil
}

func (s *Storage) envLabel() string {
	if s.env == "" {
		return "this environment"
	}
	return s.env
}

// Delete removes stored tokens. It waits for a renewal under way, which would
// else bring them back.
func (s *Storage) Delete() error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := os.Remove(s.filePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing tokens: %w", err)
	}
	return nil
}

// GetToken returns a usable access token for the configured API URL.
// WESIDE_TOKEN is returned as is. Otherwise that environment's stored access
// token is returned, refreshed first when its exp lies within refreshLeeway —
// see Storage.freshAccessToken.
func GetToken() (string, error) {
	// Check env var first (CI/headless)
	if token := os.Getenv("WESIDE_TOKEN"); token != "" {
		return token, nil
	}
	apiURL := config.APIURL()
	return NewStorage(apiURL).freshAccessToken(apiURL, "")
}

// RenewToken returns a token other than rejected, one the backend answered 401
// for before its exp: the stored one when another process has renewed the
// session meanwhile, else a refreshed one. Of a revoked login only the token
// endpoint can tell, so this is what turns such a 401 into ErrLoginRequired.
// WESIDE_TOKEN cannot be renewed and is returned as is.
func RenewToken(rejected string) (string, error) {
	if token := os.Getenv("WESIDE_TOKEN"); token != "" {
		return token, nil
	}
	apiURL := config.APIURL()
	return NewStorage(apiURL).freshAccessToken(apiURL, rejected)
}

// freshAccessToken returns the stored access token, refreshing it when it
// expires within refreshLeeway. Supabase rotates the refresh token on every
// use and a replayed one can revoke the session, so the refresh runs under an
// exclusive lock on <credentials>.lock and re-reads the file after acquiring
// it: a concurrent process that refreshed first leaves a fresh pair behind,
// and this call returns that instead of spending the old refresh token again
// (pinned by TestGetTokenConcurrentGoroutinesRefreshOnce and
// TestGetTokenTwoProcessesRefreshOnce). On a failed refresh the file is left
// as it was. A stored token equal to rejected (RenewToken) counts as expired.
func (s *Storage) freshAccessToken(apiURL, rejected string) (string, error) {
	stale := func(token string) bool { return token == rejected || needsRefresh(token) }
	tokens, err := s.Load()
	if err != nil {
		return "", err
	}
	if !stale(tokens.AccessToken) {
		return tokens.AccessToken, nil
	}

	unlock, err := s.lock()
	if err != nil {
		return "", err
	}
	defer unlock()

	tokens, err = s.Load()
	if err != nil {
		return "", err
	}
	if !stale(tokens.AccessToken) {
		return tokens.AccessToken, nil
	}
	if tokens.RefreshToken == "" {
		return "", classify(ErrLoginRequired, errors.New("session expired and no refresh token stored — please re-login with: weside auth login"))
	}

	ctx, cancel := context.WithTimeout(context.Background(), resolveTimeout)
	defer cancel()
	resolved := Resolve(ctx, apiURL)
	if errors.Is(resolved.FetchError, ErrPartialOverride) {
		return "", resolved.FetchError
	}
	if resolved.Source == SourceFallback && normalizeAPIURL(apiURL) != normalizeAPIURL(config.DefaultAPIURL) {
		// The hardcoded fallback is production's Supabase. A session issued
		// for another backend must not send its refresh token there
		// (pinned by TestGetTokenFallbackConfigRefusesRefreshForOtherBackend).
		return "", classify(ErrRenewalFailed, fmt.Errorf("could not resolve the auth config of %s (%w) — session not refreshed; retry, or run: weside config refresh-auth", apiURL, resolved.FetchError))
	}
	cfg := resolved.Config
	result, err := RefreshAccessToken(cfg.SupabaseURL, cfg.SupabaseAnonKey, cfg.OAuthClientID, tokens.RefreshToken)
	// A CLI from before the lock covered login and logout may have changed the
	// file meanwhile. Then this result, a refusal too, is of a login that is gone.
	if stored, loadErr := s.Load(); loadErr != nil {
		return "", loadErr
	} else if *stored != *tokens {
		return stored.AccessToken, nil
	}
	if err != nil {
		return "", err
	}
	if result.AccessToken == "" {
		return "", errors.New("token refresh returned no access token — please re-login with: weside auth login")
	}
	rotated := &Tokens{AccessToken: result.AccessToken, RefreshToken: result.RefreshToken}
	if rotated.RefreshToken == "" {
		// The server may keep the refresh token unrotated (RFC 6749 § 6).
		rotated.RefreshToken = tokens.RefreshToken
	}
	if err := s.write(rotated); err != nil {
		return "", fmt.Errorf("saving refreshed session: %w", err)
	}
	return rotated.AccessToken, nil
}

// needsRefresh reports whether a JWT's exp lies within refreshLeeway. A token
// without a readable exp (not a JWT) is used as stored: only the backend can
// judge it.
func needsRefresh(token string) bool {
	exp, ok := jwtExpiry(token)
	if !ok {
		return false
	}
	return time.Until(exp) < refreshLeeway
}

// jwtExpiry reads the exp claim of a JWT without verifying its signature.
func jwtExpiry(token string) (time.Time, bool) {
	var claims struct {
		Exp *float64 `json:"exp"`
	}
	if !readClaims(token, &claims) || claims.Exp == nil {
		return time.Time{}, false
	}
	return time.Unix(int64(*claims.Exp), 0), true
}

// Account names whom an access token is for: its sub claim, "" where it has none.
// The signature is not verified; it tells two logins apart and grants nothing.
func Account(token string) string {
	var claims struct {
		Sub string `json:"sub"`
	}
	readClaims(token, &claims)
	return claims.Sub
}

func readClaims(token string, claims any) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	return err == nil && json.Unmarshal(payload, claims) == nil
}

// Account names the account of the stored login, without a request.
func (s *Storage) Account() (string, error) {
	tokens, err := s.Load()
	if err != nil {
		return "", err
	}
	return Account(tokens.AccessToken), nil
}

// SignedInAccount names the account GetToken would answer for, without a request.
func SignedInAccount() (string, error) {
	if token := os.Getenv("WESIDE_TOKEN"); token != "" {
		return Account(token), nil
	}
	return NewStorage(config.APIURL()).Account()
}
