package commands

import (
	"github.com/spf13/cobra"
)

func check(_ *cobra.Command, _ []string) {
	checkConfigAndExit()
}

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use:     "check",
		Aliases: []string{"testconfig"},
		Short:   "Validate the current configuration.",
		Long:    `Validates the current configuration: syntax, types, unknown keys and attribute policy.`,
		Example: `  * Check the current configuration
%> snclient check
`,
		Run: check,
	})
}
