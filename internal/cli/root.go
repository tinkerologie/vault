package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

// Build metadata, set by main via SetBuildInfo.
var (
	version   = "dev"
	commit    = "dev"
	buildDate = "dev"
)

var rootCmd = &cobra.Command{
	Use:   "vault",
	Short: "Vault - Unraid Backup & Restore",
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print the version, commit and build date",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		_, err := fmt.Fprint(cmd.OutOrStdout(), versionText())
		return err
	},
}

func init() {
	rootCmd.AddCommand(versionCmd)
	// `vault --version` prints the same text. The template is a function call
	// so that build metadata is never parsed as a template.
	cobra.AddTemplateFunc("vaultVersion", versionText)
	rootCmd.SetVersionTemplate("{{vaultVersion}}")
	rootCmd.Version = version
}

func versionText() string {
	return fmt.Sprintf("Version:    %s\nCommit:     %s\nBuild date: %s\n", version, commit, buildDate)
}

// SetBuildInfo sets the application version, commit and build date (called
// from main before Execute).
func SetBuildInfo(v, c, date string) {
	version, commit, buildDate = v, c, date
	rootCmd.Version = v
}

func Execute() error {
	return rootCmd.Execute()
}
