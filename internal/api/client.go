// Package api provides the HTTP client for the weside.ai REST API.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Client is the HTTP client for the weside API.
type Client struct {
	BaseURL    string
	Token      string
	HTTPClient *http.Client
	Verbose    bool
}

// NewClient creates a new API client.
func NewClient(baseURL, token string) *Client {
	return &Client{
		BaseURL: baseURL,
		Token:   token,
		HTTPClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// Error represents an error response from the API.
type Error struct {
	StatusCode int
	Status     string
	Type       string `json:"type"`
	Detail     string `json:"detail"`
	Message    string `json:"message"`

	// Extensions are all members of the body, for the few errors whose own
	// ones a caller needs (RFC 9457 § 3.2).
	Extensions map[string]json.RawMessage `json:"-"`
	// RetryAfter is the server's Retry-After in seconds form, else 0.
	RetryAfter time.Duration `json:"-"`

	// calledURL is set for a 401 only: its message names the server.
	calledURL string
}

// errorOf reads the error a response >= 400 stands for.
func errorOf(resp *http.Response) *Error {
	e := &Error{}
	// Read whole, not decoded from the stream: it is parsed twice.
	if body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)); err == nil {
		_ = json.Unmarshal(body, e)
		_ = json.Unmarshal(body, &e.Extensions)
	}
	e.StatusCode, e.Status = resp.StatusCode, resp.Status
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
		e.RetryAfter = time.Duration(s) * time.Second
	}
	return e
}

// HasType reports whether err is an API error of one of these problem types,
// given as the last part of their URI.
func HasType(err error, slugs ...string) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	return slices.ContainsFunc(slugs, func(slug string) bool {
		return e.Type == slug || strings.HasSuffix(e.Type, "/"+slug)
	})
}

// MFASessionConfirmationSlugs are the problem-type slugs of the backend's 403
// for an aal1 OAuth session of a user with a verified factor (WA-2309). The
// backend is renaming `mfa-session-binding-required` (field `bind_url`) to
// `mfa-session-confirmation-required` (field `confirm_url`); the CLI matches
// both so it works against either backend.
var MFASessionConfirmationSlugs = []string{
	"mfa-session-confirmation-required",
	"mfa-session-binding-required",
}

// MFASessionReloginMessage is what the CLI prints for that 403. A session from
// before the two-factor login step can only be replaced, so the CLI tells the
// user to log in again and never opens or prints the backend's URL.
const MFASessionReloginMessage = "this session was signed in without your two-factor code — run `weside auth login` again"

// IsMFASessionConfirmationRequired reports whether a 403 problem type names
// the two-factor session confirmation (either slug).
func IsMFASessionConfirmationRequired(statusCode int, problemType string) bool {
	if statusCode != http.StatusForbidden {
		return false
	}
	return HasType(&Error{Type: problemType}, MFASessionConfirmationSlugs...)
}

// IsSecondFactorRefusal reports whether err is a 403 that this login can never
// get past, because the account's second factor guards the call. `mfa-required`
// is none for a CLI session: the backend answers it when it could not read the
// factor, which passes.
func IsSecondFactorRefusal(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.StatusCode == http.StatusForbidden &&
		(HasType(err, "mfa-client-unsupported") || HasType(err, MFASessionConfirmationSlugs...))
}

// IsReauthRequired reports whether err is the backend's 403 `reauth-required`:
// the action needs a sign-in the person made within the last minutes.
func IsReauthRequired(err error) bool {
	var e *Error
	if !errors.As(err, &e) || e.StatusCode != http.StatusForbidden {
		return false
	}
	return HasType(err, "reauth-required")
}

func (e *Error) Error() string {
	if e.calledURL != "" {
		return fmt.Sprintf(
			"auth failed against %s (401): wrong --api-url / config api_url, or the session expired (run: weside auth login)",
			Endpoint(e.calledURL),
		)
	}
	// Before Detail: the backend's detail tells an app user to confirm in the
	// app, which is the wrong instruction for a CLI session.
	if IsMFASessionConfirmationRequired(e.StatusCode, e.Type) {
		return MFASessionReloginMessage
	}
	if e.Detail != "" {
		return fmt.Sprintf("API error %d: %s", e.StatusCode, e.Detail)
	}
	if e.Message != "" {
		return fmt.Sprintf("API error %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("API error %d: %s", e.StatusCode, e.Status)
}

func (c *Client) do(ctx context.Context, method, path string, body, result any) error {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshaling request body: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	url := c.BaseURL + path
	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Weside-Client", "cli")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return ConnectionError(c.BaseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized {
		return UnauthorizedError(c.BaseURL)
	}

	if resp.StatusCode >= 400 {
		return errorOf(resp)
	}

	if result != nil {
		if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
			return fmt.Errorf("decoding response: %w", err)
		}
	}

	return nil
}

// Get sends a GET request.
func (c *Client) Get(ctx context.Context, path string, result any) error {
	return c.do(ctx, http.MethodGet, path, nil, result)
}

// Post sends a POST request.
func (c *Client) Post(ctx context.Context, path string, body, result any) error {
	return c.do(ctx, http.MethodPost, path, body, result)
}

// Put sends a PUT request.
func (c *Client) Put(ctx context.Context, path string, body, result any) error {
	return c.do(ctx, http.MethodPut, path, body, result)
}

// Patch sends a PATCH request.
func (c *Client) Patch(ctx context.Context, path string, body, result any) error {
	return c.do(ctx, http.MethodPatch, path, body, result)
}

// Delete sends a DELETE request.
func (c *Client) Delete(ctx context.Context, path string, result any) error {
	return c.do(ctx, http.MethodDelete, path, nil, result)
}

// Subscribe opens a long-lived Server-Sent-Events stream (GET) and returns the
// raw response for the caller to read. Unlike DoRaw, it uses an http.Client
// without a timeout — an SSE subscription outlives the 30 s request timeout
// of c.HTTPClient, and the connection stays open until the server closes the
// stream or the caller cancels ctx. A connection that died without a word is
// never noticed here: a long-lived caller needs a watchdog of its own.
func (c *Client) Subscribe(ctx context.Context, path string) (*http.Response, error) {
	url := c.BaseURL + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("X-Weside-Client", "cli")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := (&http.Client{Transport: c.HTTPClient.Transport}).Do(req)
	if err != nil {
		return nil, ConnectionError(c.BaseURL, err)
	}

	if resp.StatusCode >= 400 {
		defer func() { _ = resp.Body.Close() }()
		return nil, errorOf(resp)
	}

	return resp, nil
}

// DoRaw sends a request and returns the raw response (for streaming).
func (c *Client) DoRaw(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshaling request body: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	url := c.BaseURL + path
	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Weside-Client", "cli")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, ConnectionError(c.BaseURL, err)
	}

	if resp.StatusCode >= 400 {
		defer func() { _ = resp.Body.Close() }()
		return nil, errorOf(resp)
	}

	return resp, nil
}

// DoRawNoTimeout is like DoRaw but uses an http.Client without a timeout —
// for the `api` passthrough where the caller may need to read large or
// slow responses that exceed the default 30 s request timeout.
func (c *Client) DoRawNoTimeout(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshaling request body: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	url := c.BaseURL + path
	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Weside-Client", "cli")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return nil, ConnectionError(c.BaseURL, err)
	}

	if resp.StatusCode >= 400 {
		defer func() { _ = resp.Body.Close() }()
		return nil, errorOf(resp)
	}

	return resp, nil
}

// PostStream sends a raw request body from an io.Reader — no JSON marshalling,
// no multipart envelope. The file-upload endpoints stream the request body
// straight to storage, so anything wrapped around the bytes (a multipart
// boundary, for instance) ends up INSIDE the stored file.
//
// The caller owns `body`; PostStream streams it and does not close it.
func (c *Client) PostStream(ctx context.Context, path string, body io.Reader, result any) error {
	return c.stream(ctx, http.MethodPost, path, body, result)
}

// PutStream is PostStream for PUT.
func (c *Client) PutStream(ctx context.Context, path string, body io.Reader, result any) error {
	return c.stream(ctx, http.MethodPut, path, body, result)
}

func (c *Client) stream(ctx context.Context, method, path string, body io.Reader, result any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Weside-Client", "cli")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return ConnectionError(c.BaseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized {
		return UnauthorizedError(c.BaseURL)
	}
	if resp.StatusCode >= 400 {
		return errorOf(resp)
	}
	if result != nil {
		if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
			return fmt.Errorf("decoding response: %w", err)
		}
	}
	return nil
}

// PostMultipart sends a `multipart/form-data` POST: one file part named
// `file`, plus zero or more plain text fields.
//
// This is NOT PostStream. The plain-storage upload endpoints take the raw body
// (a multipart boundary would land inside the stored file), but the sticker
// pack upload is a real multipart form — the `.wsp` bytes AND a
// `rights_confirmed` field arrive in one request.
//
// The whole part is buffered in memory before the request is sent, which is
// what `mime/multipart` over a `bytes.Buffer` costs. That is acceptable here
// and only here: the pack cap is 32 MiB. Do not reach for this function for
// media of unbounded size.
func (c *Client) PostMultipart(
	ctx context.Context,
	path, fileName string,
	fileData []byte,
	fields map[string]string,
	result any,
) error {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", fileName)
	if err != nil {
		return fmt.Errorf("building the multipart file part: %w", err)
	}
	if _, err := part.Write(fileData); err != nil {
		return fmt.Errorf("writing the multipart file part: %w", err)
	}
	for name, value := range fields {
		if err := writer.WriteField(name, value); err != nil {
			return fmt.Errorf("writing the %q field: %w", name, err)
		}
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("closing the multipart writer: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, &body)
	if err != nil {
		return fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Weside-Client", "cli")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return ConnectionError(c.BaseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized {
		return UnauthorizedError(c.BaseURL)
	}
	if resp.StatusCode >= 400 {
		return errorOf(resp)
	}
	if result != nil {
		if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
			return fmt.Errorf("decoding response: %w", err)
		}
	}
	return nil
}
