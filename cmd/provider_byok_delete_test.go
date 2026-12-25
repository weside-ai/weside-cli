package cmd

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

func TestProviderByokDelete(t *testing.T) {
	const refusal = `{"detail":"try again later"}`
	for _, tc := range []struct {
		name     string
		confirm  bool
		json     bool
		status   int
		wantCall string
		wantErr  string
		wantOut  string
	}{
		{"needs confirm", false, false, http.StatusNoContent, "", "--confirm", ""},
		{"deletes over its own route", true, false, http.StatusNoContent, "DELETE /api/v1/data-residency/byok-key", "", "Own key deleted"},
		{"json", true, true, http.StatusNoContent, "DELETE /api/v1/data-residency/byok-key", "", `"deleted": true`},
		{"server refuses", true, false, http.StatusServiceUnavailable, "DELETE /api/v1/data-residency/byok-key", "try again later", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.URL.Path)
				w.WriteHeader(tc.status)
				if tc.status >= 400 {
					_, _ = w.Write([]byte(refusal))
				}
			}))
			defer srv.Close()
			t.Setenv("WESIDE_TOKEN", "test-token")
			viper.Set("api_url", srv.URL)
			viper.Set("json", tc.json)
			byokDeleteConfirm = tc.confirm
			t.Cleanup(func() {
				viper.Set("api_url", "")
				viper.Set("json", false)
				byokDeleteConfirm = false
			})

			var err error
			out := captureStdout(t, func() error {
				err = providerByokDeleteCmd.RunE(providerByokDeleteCmd, nil)
				return nil
			})

			if got := strings.Join(calls, ","); got != tc.wantCall {
				t.Fatalf("calls = %q, want %q", got, tc.wantCall)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tc.wantErr)
				}
				if out != "" {
					t.Fatalf("a refused deletion printed %q", out)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, tc.wantOut) {
				t.Fatalf("out = %q, want it to contain %q", out, tc.wantOut)
			}
		})
	}
}
