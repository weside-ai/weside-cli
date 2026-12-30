//go:build !linux && !darwin

package cmd

import (
	"errors"
	"slices"

	"github.com/spf13/cobra"

	"github.com/weside-ai/weside-cli/internal/ui"
)

const noService = "the service runs on Linux and macOS only; here keep `weside crew serve` running yourself"

var crewServiceCmd = &cobra.Command{
	Use:                "service",
	Short:              "Keep a crew's board up to date in the background (Linux and macOS)",
	DisableFlagParsing: true,
	RunE: func(_ *cobra.Command, args []string) error {
		if slices.Contains(args, "status") {
			ui.PrintJSON(map[string]any{
				"ok": false, "supported": false, "service": "not_installed", "begins": nil, "version_running": "", "version_installed": "",
				"crews": []any{}, "faults": []any{map[string]any{"code": "unsupported", "text": noService}}, "warnings": []any{},
			})
		}
		return errors.New(noService)
	},
}

func init() { crewCmd.AddCommand(crewServiceCmd) }
