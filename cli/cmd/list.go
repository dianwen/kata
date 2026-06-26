package cmd

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/dianwen/kata/cli/internal/client"
	"github.com/dianwen/kata/cli/internal/output"
)

// listEnvironment filters the listing to one environment.
var listEnvironment string

var listCmd = &cobra.Command{
	Use:   "list",
	Short: "List instances, grouped by environment",
	Long: `List the server's instances as a table, grouped by environment (newest
first within a group). Filter to one environment with --environment.`,
	Args: cobra.NoArgs,
	RunE: runList,
}

func init() {
	listCmd.Flags().StringVar(&listEnvironment, "environment", "", "only list instances of this environment")
}

func runList(cmd *cobra.Command, args []string) error {
	c := client.New(serverAddress())
	instances, err := c.ListInstances(cmd.Context(), listEnvironment)
	if err != nil {
		return err
	}

	if jsonOutput {
		return output.JSON(os.Stdout, instances)
	}
	output.InstanceList(os.Stdout, instances)
	return nil
}
