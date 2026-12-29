package cmd

import (
	"bytes"
	"testing"
)

func TestVersionFlag(t *testing.T) {
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetArgs([]string{"--version"})
	t.Cleanup(func() {
		rootCmd.SetOut(nil)
		rootCmd.SetArgs(nil)
		_ = rootCmd.Flags().Set("version", "false")
	})

	if err := rootCmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if want := "weside " + version + "\n"; out.String() != want {
		t.Errorf("--version printed %q, want %q", out.String(), want)
	}
	if f := rootCmd.Flags().ShorthandLookup("v"); f != nil {
		t.Errorf("-v is taken by --%s", f.Name)
	}
}
