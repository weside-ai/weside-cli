package cmd

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

// deactivateAgainst runs `me-account deactivate --confirm` against a backend
// that answers 403 with the given problem type.
func deactivateAgainst(t *testing.T, slug string) error {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/users/me/deactivate" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"type":"https://api.weside.ai/errors/` + slug + `","status":403,"detail":"backend detail"}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WESIDE_TOKEN", "token")
	previousURL, previousConfirm := viper.GetString("api_url"), roomsConfirm
	viper.Set("api_url", srv.URL)
	roomsConfirm = true
	t.Cleanup(func() {
		viper.Set("api_url", previousURL)
		roomsConfirm = previousConfirm
	})
	return meDeactivateCmd.RunE(meDeactivateCmd, nil)
}

func TestDeactivateNamesTheWayThroughTheApp(t *testing.T) {
	err := deactivateAgainst(t, "reauth-required")
	want := "Deleting your account needs a fresh sign-in, and the CLI cannot do that. " +
		"Open the weside app, go to your account settings and choose 'Delete account'. Nothing was deleted."
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
}

func TestDeactivateKeepsTheBackendsDetailOtherwise(t *testing.T) {
	err := deactivateAgainst(t, "oauth-client-not-permitted")
	if err == nil || !strings.Contains(err.Error(), "backend detail") {
		t.Fatalf("error = %v, want the backend's detail", err)
	}
}
