package cmd

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/weside-ai/weside-cli/internal/ui"
)

var (
	byokTestProvider string
	byokTestKey      string
	byokTestModel    string
	byokDiscoverProv string
	byokDiscoverKey  string

	byokDeleteConfirm bool
)

// provider byok-test — POST /data-residency/byok/test
var providerByokTestCmd = &cobra.Command{
	Use:   "byok-test --provider P --model M [--key K]",
	Short: "Probe a BYOK provider key with a 1-token inference test",
	RunE: func(cmd *cobra.Command, _ []string) error {
		if byokTestProvider == "" || byokTestModel == "" {
			return fmt.Errorf("--provider and --model are required")
		}
		key, supplied, err := secretInput(cmd, "key-stdin", byokTestKey, cmd.Flags().Changed("key"))
		if err != nil {
			return err
		}
		client, err := newAuthenticatedClient()
		if err != nil {
			return err
		}

		body := map[string]any{"provider": byokTestProvider, "model_name": byokTestModel}
		if supplied {
			body["api_key"] = key
		}
		var result map[string]any
		if err := client.Post(context.Background(), "/data-residency/byok/test", body, &result); err != nil {
			return fmt.Errorf("BYOK test: %w", err)
		}

		if IsJSON() {
			ui.PrintJSON(result)
			return nil
		}
		if ok, _ := result["ok"].(bool); ok {
			ui.PrintSuccess("BYOK ok (latency %v ms, %v models).", result["latency_ms"], result["models_available_count"])
		} else {
			ui.Printf("BYOK failed: %v (%v)\n", result["error_code"], result["error_detail"])
		}
		return nil
	},
}

// provider byok-discover — POST /data-residency/byok/discover-models
var providerByokDiscoverCmd = &cobra.Command{
	Use:   "byok-discover --provider P [--key K]",
	Short: "List models available from a BYOK provider",
	RunE: func(cmd *cobra.Command, _ []string) error {
		if byokDiscoverProv == "" {
			return fmt.Errorf("--provider is required")
		}
		key, supplied, err := secretInput(cmd, "key-stdin", byokDiscoverKey, cmd.Flags().Changed("key"))
		if err != nil {
			return err
		}
		client, err := newAuthenticatedClient()
		if err != nil {
			return err
		}

		body := map[string]any{"provider": byokDiscoverProv}
		if supplied {
			body["api_key"] = key
		}
		var result map[string]any
		if err := client.Post(context.Background(), "/data-residency/byok/discover-models", body, &result); err != nil {
			return fmt.Errorf("discovering models: %w", err)
		}

		if IsJSON() {
			ui.PrintJSON(result)
			return nil
		}
		models, _ := result["models"].([]any)
		headers := []string{"ID", "NAME", "CHAT", "DEFAULT"}
		var rows [][]string
		for _, item := range models {
			m, _ := item.(map[string]any)
			rows = append(rows, []string{
				fmt.Sprintf("%v", m["id"]),
				truncate(fmt.Sprintf("%v", m["display_name"]), 40),
				fmt.Sprintf("%v", m["recommended_for_chat"]),
				fmt.Sprintf("%v", m["is_default_pick"]),
			})
		}
		ui.PrintTable(headers, rows)
		return nil
	},
}

// provider byok-delete — DELETE /data-residency/byok-key
var providerByokDeleteCmd = &cobra.Command{
	Use:   "byok-delete --confirm",
	Short: "Delete your own provider key and its settings",
	Long: `Delete the stored own key together with its provider, URL and models.

If the key is in use, the account moves back to the standard model of its plan
in the same step. If the key is only stored and another provider is selected,
that selection stays. The key cannot be restored; 'weside provider byok' adds
a new one.`,
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(_ *cobra.Command, _ []string) error {
		if !byokDeleteConfirm {
			return fmt.Errorf("this deletes your own provider key for good — pass --confirm to proceed")
		}
		client, err := newAuthenticatedClient()
		if err != nil {
			return err
		}

		if err := client.Delete(context.Background(), "/data-residency/byok-key", nil); err != nil {
			return fmt.Errorf("deleting the own key: %w", err)
		}

		if IsJSON() {
			ui.PrintJSON(map[string]any{"deleted": true})
			return nil
		}
		ui.PrintSuccess("Own key deleted. 'weside provider show' prints the model in use now.")
		return nil
	},
}

// config system — read public system-config flags
var configSystemCmd = &cobra.Command{
	Use:   "system [key]",
	Short: "List public system config, or show one key",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(_ *cobra.Command, args []string) error {
		client, err := newAuthenticatedClient()
		if err != nil {
			return err
		}

		if len(args) == 1 {
			var result map[string]any
			if err := client.Get(context.Background(), "/system-config/"+args[0], &result); err != nil {
				return fmt.Errorf("reading system config: %w", err)
			}
			if IsJSON() {
				ui.PrintJSON(result)
				return nil
			}
			ui.Printf("%v\n", result["value"])
			if desc, _ := result["description"].(string); desc != "" {
				ui.Printf("(%s)\n", desc)
			}
			return nil
		}

		var result map[string]any
		if err := client.Get(context.Background(), "/system-config", &result); err != nil {
			return fmt.Errorf("listing system config: %w", err)
		}
		if IsJSON() {
			ui.PrintJSON(result)
			return nil
		}
		configs, _ := result["configs"].([]any)
		headers := []string{"KEY", "VALUE", "DESCRIPTION"}
		var rows [][]string
		for _, item := range configs {
			c, _ := item.(map[string]any)
			rows = append(rows, []string{
				fmt.Sprintf("%v", c["key"]),
				truncate(fmt.Sprintf("%v", c["value"]), 30),
				truncate(fmt.Sprintf("%v", c["description"]), 40),
			})
		}
		ui.PrintTable(headers, rows)
		return nil
	},
}

func init() {
	addSecretStdinFlag(providerByokTestCmd, "key-stdin")
	addSecretStdinFlag(providerByokDiscoverCmd, "key-stdin")
	providerByokTestCmd.Flags().StringVar(&byokTestProvider, "provider", "", "BYOK provider slug")
	providerByokTestCmd.Flags().StringVar(&byokTestKey, "key", "", "API key (omit to reuse stored key)")
	providerByokTestCmd.Flags().StringVar(&byokTestModel, "model", "", "model name to probe")
	providerByokDiscoverCmd.Flags().StringVar(&byokDiscoverProv, "provider", "", "BYOK provider slug")
	providerByokDiscoverCmd.Flags().StringVar(&byokDiscoverKey, "key", "", "API key (omit to reuse stored key)")

	providerByokDeleteCmd.Flags().BoolVar(&byokDeleteConfirm, "confirm", false, "confirm the deletion")

	providerCmd.AddCommand(providerByokDeleteCmd)
	providerCmd.AddCommand(providerByokTestCmd)
	providerCmd.AddCommand(providerByokDiscoverCmd)
	configCmd.AddCommand(configSystemCmd)
}
