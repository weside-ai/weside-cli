package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/weside-ai/weside-cli/internal/api"
)

// setupTestServer creates a test HTTP server with the given handler and
// returns a client pointing at it.
func setupTestServer(t *testing.T, handler http.HandlerFunc) *api.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return api.NewClient(srv.URL, "test-token")
}

// companionListResponse returns a typical companions list response body.
func companionListResponse(id, name string) string {
	return `{"companions":[{"id":` + id + `,"name":"` + name + `","personality":"test personality"}],"total":1}`
}

// companionDetailResponse returns a typical companion detail response body.
func companionDetailResponse(id, name string) string {
	return `{"id":` + id + `,"name":"` + name + `","personality":"test","system_prompt":"Hello from system","short_description":"A test companion","category":"general","tags":["a","b"],"is_published":true,"avatar":null,"banner":null}`
}

// --- resolveCompanionID ---

func TestResolveCompanionIDByNumber(t *testing.T) {
	// Numeric arg → return as-is, no API call needed
	calls := 0
	client := setupTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	})

	id, err := resolveCompanionID(client, "42")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id != "42" {
		t.Errorf("id = %q, want %q", id, "42")
	}
	if calls != 0 {
		t.Errorf("API was called %d times for numeric ID (expected 0)", calls)
	}
}

func TestResolveCompanionIDByName(t *testing.T) {
	client := setupTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/companions" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(companionListResponse("7", "Nox")))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	id, err := resolveCompanionID(client, "Nox")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if id != "7" {
		t.Errorf("id = %q, want %q", id, "7")
	}
}

func TestResolveCompanionIDNotFound(t *testing.T) {
	client := setupTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"companions":[],"total":0}`))
	})

	_, err := resolveCompanionID(client, "Unknown")
	if err == nil {
		t.Fatal("expected error for unknown companion, got nil")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error = %q, want 'not found'", err.Error())
	}
}

// --- readSystemPrompt ---

func TestReadSystemPromptInline(t *testing.T) {
	cmd := companionsUpdateCmd
	// Reset flags state
	cmd.ResetFlags()
	companionsUpdateCmd.Flags().StringVar(&compUpdateSystemPrompt, "system-prompt", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdateSystemPromptFile, "system-prompt-file", "", "")

	if err := cmd.Flags().Set("system-prompt", "hello world"); err != nil {
		t.Fatal(err)
	}

	sp, has, err := readSystemPrompt(cmd, "hello world", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !has {
		t.Error("expected has=true")
	}
	if sp != "hello world" {
		t.Errorf("sp = %q, want %q", sp, "hello world")
	}
}

func TestReadSystemPromptFromStdin(t *testing.T) {
	cmd := companionsUpdateCmd
	cmd.ResetFlags()
	companionsUpdateCmd.Flags().StringVar(&compUpdateSystemPrompt, "system-prompt", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdateSystemPromptFile, "system-prompt-file", "", "")

	if err := cmd.Flags().Set("system-prompt", "-"); err != nil {
		t.Fatal(err)
	}

	orig := stdinReader
	stdinReader = strings.NewReader("piped content\n")
	defer func() { stdinReader = orig }()

	sp, has, err := readSystemPrompt(cmd, "-", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !has {
		t.Error("expected has=true")
	}
	if sp != "piped content\n" {
		t.Errorf("sp = %q, want %q", sp, "piped content\n")
	}
}

func TestReadSystemPromptMutuallyExclusive(t *testing.T) {
	cmd := companionsUpdateCmd
	cmd.ResetFlags()
	companionsUpdateCmd.Flags().StringVar(&compUpdateSystemPrompt, "system-prompt", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdateSystemPromptFile, "system-prompt-file", "", "")

	_ = cmd.Flags().Set("system-prompt", "inline")
	_ = cmd.Flags().Set("system-prompt-file", "somefile.md")

	_, _, err := readSystemPrompt(cmd, "inline", "somefile.md")
	if err == nil {
		t.Fatal("expected error for mutually exclusive flags")
	}
	if !strings.Contains(err.Error(), "mutually exclusive") {
		t.Errorf("error = %q, want 'mutually exclusive'", err.Error())
	}
}

func TestReadSystemPromptNoFlag(t *testing.T) {
	cmd := companionsUpdateCmd
	cmd.ResetFlags()
	companionsUpdateCmd.Flags().StringVar(&compUpdateSystemPrompt, "system-prompt", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdateSystemPromptFile, "system-prompt-file", "", "")

	sp, has, err := readSystemPrompt(cmd, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if has {
		t.Error("expected has=false when no flag set")
	}
	if sp != "" {
		t.Errorf("sp = %q, want empty", sp)
	}
}

// --- update command PATCH body ---

func TestUpdateSendsPatchBody(t *testing.T) {
	var gotBody map[string]any
	var gotMethod string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/companions/5" && r.Method == http.MethodPatch {
			gotMethod = r.Method
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":5,"name":"Nox","personality":"updated"}`))
		}
	}))
	defer srv.Close()

	client := api.NewClient(srv.URL, "tok")
	var result map[string]any
	body := map[string]any{"personality": "updated"}
	if err := client.Patch(context.Background(), "/companions/5", body, &result); err != nil {
		t.Fatalf("PATCH error: %v", err)
	}
	if gotMethod != http.MethodPatch {
		t.Errorf("method = %q, want PATCH", gotMethod)
	}
	if gotBody["personality"] != "updated" {
		t.Errorf("body personality = %v, want 'updated'", gotBody["personality"])
	}
}

func TestUpdateTagsParsedFromCSV(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/companions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(companionListResponse("1", "Nox")))
		case "/api/v1/companions/1":
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1,"name":"Nox"}`))
		}
	}))
	defer srv.Close()

	t.Setenv("WESIDE_TOKEN", "test-token")
	viper.Set("api_url", srv.URL)
	defer viper.Set("api_url", "")

	companionsUpdateCmd.ResetFlags()
	companionsUpdateCmd.Flags().StringVar(&compUpdateName, "name", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdatePersonality, "personality", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdateSystemPrompt, "system-prompt", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdateSystemPromptFile, "system-prompt-file", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdateShortDescription, "short-description", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdateCategory, "category", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdateTags, "tags", "", "")
	companionsUpdateCmd.Flags().BoolVar(&compUpdatePublish, "publish", false, "")
	companionsUpdateCmd.Flags().BoolVar(&compUpdateUnpublish, "unpublish", false, "")

	if err := companionsUpdateCmd.Flags().Set("tags", "a, b, c"); err != nil {
		t.Fatal(err)
	}
	compUpdatePublish = false
	compUpdateUnpublish = false

	if err := companionsUpdateCmd.RunE(companionsUpdateCmd, []string{"Nox"}); err != nil {
		t.Fatalf("RunE error: %v", err)
	}

	rawTags, ok := gotBody["tags"].([]any)
	if !ok {
		t.Fatalf("tags in body is %T, want []any", gotBody["tags"])
	}
	if len(rawTags) != 3 {
		t.Errorf("tags len = %d, want 3", len(rawTags))
	}
	for i, want := range []string{"a", "b", "c"} {
		if rawTags[i] != want {
			t.Errorf("tags[%d] = %v, want %q", i, rawTags[i], want)
		}
	}
}

// TestUpdateNoFieldsProvidedError verifies the guard that rejects update calls
// with no flags set. Uses a numeric companion ID to skip the list API call and
// WESIDE_TOKEN env var to satisfy auth — no network call is made since body is
// empty before the PATCH would fire.
func TestUpdateNoFieldsProvidedError(t *testing.T) {
	t.Setenv("WESIDE_TOKEN", "test-token")

	// Reset flags so no Changed() state leaks from previous tests.
	companionsUpdateCmd.ResetFlags()
	companionsUpdateCmd.Flags().StringVar(&compUpdateName, "name", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdatePersonality, "personality", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdateSystemPrompt, "system-prompt", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdateSystemPromptFile, "system-prompt-file", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdateShortDescription, "short-description", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdateCategory, "category", "", "")
	companionsUpdateCmd.Flags().StringVar(&compUpdateTags, "tags", "", "")
	companionsUpdateCmd.Flags().BoolVar(&compUpdatePublish, "publish", false, "")
	companionsUpdateCmd.Flags().BoolVar(&compUpdateUnpublish, "unpublish", false, "")
	compUpdatePublish = false
	compUpdateUnpublish = false

	err := companionsUpdateCmd.RunE(companionsUpdateCmd, []string{"1"})
	if err == nil {
		t.Fatal("expected 'no fields provided' error, got nil")
	}
	if !strings.Contains(err.Error(), "no fields") {
		t.Errorf("error = %q, want 'no fields provided'", err.Error())
	}
}

// TestReadSystemPromptFromFile verifies that --system-prompt-file reads the
// file and returns its content.
func TestReadSystemPromptFromFile(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/identity.md"
	content := "You are a helpful assistant with lots of personality."
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := companionsUpdateCmd
	cmd.ResetFlags()
	cmd.Flags().StringVar(&compUpdateSystemPrompt, "system-prompt", "", "")
	cmd.Flags().StringVar(&compUpdateSystemPromptFile, "system-prompt-file", "", "")

	if err := cmd.Flags().Set("system-prompt-file", path); err != nil {
		t.Fatal(err)
	}

	sp, has, err := readSystemPrompt(cmd, "", path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !has {
		t.Error("expected has=true")
	}
	if sp != content {
		t.Errorf("sp = %q, want %q", sp, content)
	}
}

// TestReadSystemPromptFromFileMissing verifies that a missing file path
// returns a clear error.
func TestReadSystemPromptFromFileMissing(t *testing.T) {
	cmd := companionsUpdateCmd
	cmd.ResetFlags()
	cmd.Flags().StringVar(&compUpdateSystemPrompt, "system-prompt", "", "")
	cmd.Flags().StringVar(&compUpdateSystemPromptFile, "system-prompt-file", "", "")

	_ = cmd.Flags().Set("system-prompt-file", "/nonexistent/path/identity.md")

	_, _, err := readSystemPrompt(cmd, "", "/nonexistent/path/identity.md")
	if err == nil {
		t.Fatal("expected file-not-found error, got nil")
	}
	if !strings.Contains(err.Error(), "reading system prompt file") {
		t.Errorf("error = %q, want file read error", err.Error())
	}
}

// TestUpdateIsPublishedBodyContract verifies the publish states: --publish
// confirms the companion's current texts through PUT …/publication and never
// sends is_published=true in the PATCH (the server refuses it, WA-3724);
// --unpublish sets false in the PATCH; neither flag = key absent from body.
func TestUpdateIsPublishedBodyContract(t *testing.T) {
	cases := []struct {
		name        string
		publish     bool
		unpublish   bool
		wantPresent bool
		wantValue   any
		wantPut     bool
	}{
		{"--publish confirms through PUT", true, false, false, nil, true},
		{"--unpublish sets false", false, true, true, false, false},
		{"neither: key absent", false, false, false, nil, false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var gotBody, gotPut map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/api/v1/companions":
					_, _ = w.Write([]byte(companionListResponse("9", "TestBot")))
				case r.URL.Path == "/api/v1/companions/9" && r.Method == http.MethodGet:
					_, _ = w.Write([]byte(`{"id":9,"name":"TestBot","identity_version":4,"personality":"some personality","short_description":"A test companion"}`))
				case r.URL.Path == "/api/v1/companions/9":
					_ = json.NewDecoder(r.Body).Decode(&gotBody)
					_, _ = w.Write([]byte(`{"id":9,"name":"TestBot"}`))
				case r.URL.Path == "/api/v1/companions/9/publication" && r.Method == http.MethodPut:
					_ = json.NewDecoder(r.Body).Decode(&gotPut)
					_, _ = w.Write([]byte(`{"id":9,"name":"TestBot","is_published":true}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			t.Setenv("WESIDE_TOKEN", "test-token")
			viper.Set("api_url", srv.URL)
			defer viper.Set("api_url", "")

			compUpdatePublish = tc.publish
			compUpdateUnpublish = tc.unpublish
			compUpdatePersonality = "some personality"

			// Reset flags so Changed() reflects our manual assignments.
			companionsUpdateCmd.ResetFlags()
			companionsUpdateCmd.Flags().StringVar(&compUpdateName, "name", "", "")
			companionsUpdateCmd.Flags().StringVar(&compUpdatePersonality, "personality", "", "")
			companionsUpdateCmd.Flags().StringVar(&compUpdateSystemPrompt, "system-prompt", "", "")
			companionsUpdateCmd.Flags().StringVar(&compUpdateSystemPromptFile, "system-prompt-file", "", "")
			companionsUpdateCmd.Flags().StringVar(&compUpdateShortDescription, "short-description", "", "")
			companionsUpdateCmd.Flags().StringVar(&compUpdateCategory, "category", "", "")
			companionsUpdateCmd.Flags().StringVar(&compUpdateTags, "tags", "", "")
			companionsUpdateCmd.Flags().BoolVar(&compUpdatePublish, "publish", false, "")
			companionsUpdateCmd.Flags().BoolVar(&compUpdateUnpublish, "unpublish", false, "")

			if err := companionsUpdateCmd.Flags().Set("personality", "some personality"); err != nil {
				t.Fatal(err)
			}
			if tc.publish {
				if err := companionsUpdateCmd.Flags().Set("publish", "true"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.unpublish {
				if err := companionsUpdateCmd.Flags().Set("unpublish", "true"); err != nil {
					t.Fatal(err)
				}
			}

			err := companionsUpdateCmd.RunE(companionsUpdateCmd, []string{"TestBot"})
			if err != nil {
				t.Fatalf("RunE error: %v", err)
			}

			_, present := gotBody["is_published"]
			if tc.wantPresent && !present {
				t.Errorf("is_published missing from body, want %v", tc.wantValue)
			}
			if !tc.wantPresent && present {
				t.Errorf("is_published present in body, want absent")
			}
			if present && gotBody["is_published"] != tc.wantValue {
				t.Errorf("is_published = %v, want %v", gotBody["is_published"], tc.wantValue)
			}
			if !tc.wantPut && gotPut != nil {
				t.Errorf("unexpected PUT …/publication: %v", gotPut)
			}
			if tc.wantPut {
				want := map[string]any{"identity_version": float64(4), "personality": "some personality", "short_description": "A test companion"}
				if len(gotPut) != len(want) {
					t.Fatalf("PUT body = %v, want %v", gotPut, want)
				}
				for k, v := range want {
					if gotPut[k] != v {
						t.Errorf("PUT %s = %v, want %v", k, gotPut[k], v)
					}
				}
			}
		})
	}
}

// --- delete command ---

func TestDeleteWithoutYesFlagErrors(t *testing.T) {
	compDeleteYes = false
	err := companionsDeleteCmd.RunE(companionsDeleteCmd, []string{"Nox"})
	if err == nil {
		t.Fatal("expected 'refusing to delete' error, got nil")
	}
	if !strings.Contains(err.Error(), "refusing to delete") {
		t.Errorf("error = %q, want 'refusing to delete'", err.Error())
	}
}

func TestDeleteWithYesSendsDeleteRequest(t *testing.T) {
	var deleteCalled bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/companions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(companionListResponse("3", "TestBot")))
		case "/api/v1/companions/3":
			if r.Method == http.MethodDelete {
				deleteCalled = true
				w.WriteHeader(http.StatusNoContent)
			}
		}
	}))
	defer srv.Close()

	t.Setenv("WESIDE_TOKEN", "test-token")
	viper.Set("api_url", srv.URL)
	defer viper.Set("api_url", "")

	compDeleteYes = true
	if err := companionsDeleteCmd.RunE(companionsDeleteCmd, []string{"TestBot"}); err != nil {
		t.Fatalf("RunE error: %v", err)
	}
	if !deleteCalled {
		t.Error("expected DELETE to be called on /api/v1/companions/3")
	}
}

// --- show output includes new fields ---

func TestShowResponseContainsSystemPrompt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/companions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(companionListResponse("2", "Nox")))
		case "/companions/2":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(companionDetailResponse("2", "Nox")))
		}
	}))
	defer srv.Close()

	client := api.NewClient(srv.URL, "tok")
	var companion map[string]any
	err := client.Get(context.Background(), "/companions/2", &companion)
	if err != nil {
		t.Fatalf("GET error: %v", err)
	}

	if companion["system_prompt"] != "Hello from system" {
		t.Errorf("system_prompt = %v, want 'Hello from system'", companion["system_prompt"])
	}
	if companion["category"] != "general" {
		t.Errorf("category = %v, want 'general'", companion["category"])
	}
	if companion["is_published"] != true {
		t.Errorf("is_published = %v, want true", companion["is_published"])
	}
	tags, _ := companion["tags"].([]any)
	if len(tags) != 2 {
		t.Errorf("tags len = %d, want 2", len(tags))
	}
}

// --- image sets ---

func TestImageURLReadsTheOriginal(t *testing.T) {
	var companion map[string]any
	body := `{"avatar":{"original":{"url":"https://media.test/users/7/avatar/a.jpg?X-Amz-Signature=1","sha256":"ab"},` +
		`"thumb":{"url":"https://media.test/users/7/avatar/a.thumb.jpg?X-Amz-Signature=1","sha256":"cd"}},"banner":null}`
	if err := json.Unmarshal([]byte(body), &companion); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if got := imageURL(companion["avatar"]); got != "https://media.test/users/7/avatar/a.jpg?X-Amz-Signature=1" {
		t.Errorf("avatar = %q, want the original's signed URL", got)
	}
	if got := imageURL(companion["banner"]); got != "" {
		t.Errorf("banner = %q, want empty for a companion without one", got)
	}
	if got := imageURL(companion["missing"]); got != "" {
		t.Errorf("missing = %q, want empty", got)
	}
}

// --- JSON output flag ---

func TestJSONOutputFormatting(t *testing.T) {
	data := map[string]any{"deleted": true, "id": "3"}
	buf := &bytes.Buffer{}
	enc := json.NewEncoder(buf)
	enc.SetIndent("", "  ")
	_ = enc.Encode(data)
	output := buf.String()
	if !strings.Contains(output, `"deleted"`) {
		t.Errorf("JSON output missing 'deleted' key: %s", output)
	}
	if !strings.Contains(output, `"id"`) {
		t.Errorf("JSON output missing 'id' key: %s", output)
	}
}

// --- day ring, sleep and wake (WA-2421) ---

// The arcs come before the dots on the wire; the output interleaves them by time.
const dayBody = `{"window_start":"2026-10-03T14:05:00+02:00","window_end":"2026-10-04T14:05:00+02:00",` +
	`"timezone":"Europe/Berlin","resting_since":null,` +
	`"arcs":[{"kind":"dreaming","start":"2026-10-04T03:00:00+02:00","end":"2026-10-04T03:15:00+02:00"},` +
	`{"kind":"talked","start":"2026-10-04T12:00:00+02:00","end":"2026-10-04T12:12:00+02:00","room_id":1234567}],` +
	`"dots":[{"kind":"acted","at":"2026-10-04T10:30:00+02:00","category":"notes"},` +
	`{"kind":"remembered","at":"2026-10-04T11:00:00+02:00"}]}`

// humanOutput pins the table output for one test, whatever another test left set.
func humanOutput(t *testing.T, apiURL string) {
	t.Helper()
	t.Setenv("WESIDE_TOKEN", "test-token")
	viper.Set("api_url", apiURL)
	viper.Set("json", false)
	t.Cleanup(func() {
		viper.Set("api_url", "")
		viper.Set("json", false)
	})
}

// TestCompanionsDayReadsTheRingAndPrintsOneTimeline drives `companions day` by
// name: the name resolves through the list, the ring is read from
// /companions/{id}/day, and every arc and dot is one row, in time order.
func TestCompanionsDayReadsTheRingAndPrintsOneTimeline(t *testing.T) {
	var gotPath, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/companions":
			_, _ = w.Write([]byte(companionListResponse("7", "Nox")))
		case "/api/v1/companions/7/day":
			gotPath, gotMethod = r.URL.Path, r.Method
			_, _ = w.Write([]byte(dayBody))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	humanOutput(t, srv.URL)

	out := captureStdout(t, func() error {
		return companionsDayCmd.RunE(companionsDayCmd, []string{"Nox"})
	})

	if gotPath != "/api/v1/companions/7/day" || gotMethod != http.MethodGet {
		t.Fatalf("request = %s %s, want GET /api/v1/companions/7/day", gotMethod, gotPath)
	}
	order := []string{
		"2026-10-04 03:00 +02:00 – 2026-10-04 03:15 +02:00",
		"2026-10-04 10:30 +02:00",
		"2026-10-04 11:00 +02:00",
		"2026-10-04 12:00 +02:00 – 2026-10-04 12:12 +02:00",
	}
	last := -1
	for _, want := range order {
		at := strings.Index(out, want)
		if at < 0 {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
		if at < last {
			t.Errorf("%q is out of time order:\n%s", want, out)
		}
		last = at
	}
	for _, want := range []string{"Europe/Berlin", "room 1234567", "notes", "remembered"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Resting since") {
		t.Errorf("an awake companion printed a resting line:\n%s", out)
	}
}

// TestCompanionsDayResting prints the resting line and no marks.
func TestCompanionsDayResting(t *testing.T) {
	humanOutput(t, "")
	out := captureStdout(t, func() error {
		printCompanionDay(map[string]any{
			"window_start":  "2026-10-03T14:05:00+02:00",
			"window_end":    "2026-10-04T14:05:00+02:00",
			"timezone":      "Europe/Berlin",
			"resting_since": "2026-10-02T22:10:00+02:00",
			"arcs":          []any{},
			"dots":          []any{},
		})
		return nil
	})

	if !strings.Contains(out, "Resting since 2026-10-02 22:10 +02:00") {
		t.Errorf("output lacks the resting line:\n%s", out)
	}
	if !strings.Contains(out, "(no results)") {
		t.Errorf("a resting companion printed marks:\n%s", out)
	}
}

// TestClockTimeKeepsTheOffsetOfARepeatedHour: on the fall-back night 02:30
// happens twice, and the two marks must not print alike.
func TestClockTimeKeepsTheOffsetOfARepeatedHour(t *testing.T) {
	first := clockTime("2026-10-25T02:30:00+02:00")
	second := clockTime("2026-10-25T02:30:00+01:00")

	if first == second {
		t.Fatalf("both print %q", first)
	}
	if got := clockTime("not a time"); got != "not a time" {
		t.Errorf("clockTime(garbage) = %q, want it unchanged", got)
	}
}

// TestNumberTextNeverPrintsAnExponent: a decoded JSON number is a float64.
func TestNumberTextNeverPrintsAnExponent(t *testing.T) {
	if got := numberText(float64(1234567)); got != "1234567" {
		t.Errorf("numberText(1234567) = %q", got)
	}
	if got := numberText(float64(1000000)); got != "1000000" {
		t.Errorf("numberText(1e6) = %q", got)
	}
}

// TestCompanionsDayNotFoundIsAnError surfaces the owner-only 404 as an error.
func TestCompanionsDayNotFoundIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"detail":"Companion with ID 9 not found."}`))
	}))
	defer srv.Close()
	humanOutput(t, srv.URL)

	err := companionsDayCmd.RunE(companionsDayCmd, []string{"9"})

	if err == nil || !strings.Contains(err.Error(), "reading companion day") {
		t.Fatalf("err = %v, want a wrapped 404", err)
	}
}

// TestPresenceVerbsPostToTheirEndpoints checks the verb, the path and the
// success line of `companions sleep --confirm` and `companions wake`.
func TestPresenceVerbsPostToTheirEndpoints(t *testing.T) {
	var gotPath, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"companion_id":7}`))
	}))
	defer srv.Close()
	humanOutput(t, srv.URL)
	compSleepConfirm = true
	t.Cleanup(func() { compSleepConfirm = false })

	cases := []struct {
		cmd      *cobra.Command
		wantPath string
		wantLine string
	}{
		{companionsSleepCmd, "/api/v1/companions/7/presence/sleep", "Companion 7 is asleep."},
		{companionsWakeCmd, "/api/v1/companions/7/presence/wake", "Companion 7 is awake."},
	}
	for _, tc := range cases {
		out := captureStdout(t, func() error { return tc.cmd.RunE(tc.cmd, []string{"7"}) })

		if gotPath != tc.wantPath || gotMethod != http.MethodPost {
			t.Errorf("request = %s %s, want POST %s", gotMethod, gotPath, tc.wantPath)
		}
		if !strings.Contains(out, tc.wantLine) {
			t.Errorf("output lacks %q:\n%s", tc.wantLine, out)
		}
	}
}

// TestCompanionsSleepNeedsConfirm sends nothing without --confirm.
func TestCompanionsSleepNeedsConfirm(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	humanOutput(t, srv.URL)
	compSleepConfirm = false

	err := companionsSleepCmd.RunE(companionsSleepCmd, []string{"7"})

	if err == nil || !strings.Contains(err.Error(), "--confirm") {
		t.Fatalf("err = %v, want the --confirm refusal", err)
	}
	if called {
		t.Error("sleep reached the server without --confirm")
	}
}
