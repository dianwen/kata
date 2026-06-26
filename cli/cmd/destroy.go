package cmd

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/dianwen/kata/cli/internal/apitypes"
	"github.com/dianwen/kata/cli/internal/client"
	"github.com/dianwen/kata/cli/internal/output"
)

// destroyEnvironment selects every instance of one environment instead of
// naming instances individually.
var destroyEnvironment string

var destroyCmd = &cobra.Command{
	Use:   "destroy <instance-name>... | --environment <env>",
	Short: "Tear down instances",
	Long: `Tear down instances by name, or every instance of one environment with
--environment. The microVM is stopped, its IP, ports, and disk are
released, and the instance name becomes reusable. Instances still
provisioning can't be destroyed — wait for them to reach running (or
failed) first.`,
	Args: cobra.ArbitraryArgs,
	RunE: runDestroy,
}

func init() {
	destroyCmd.Flags().StringVar(&destroyEnvironment, "environment", "", "destroy all instances of this environment")
}

func runDestroy(cmd *cobra.Command, args []string) error {
	if (len(args) == 0) == (destroyEnvironment == "") {
		return errors.New("name the instances to destroy, or pass --environment to destroy all of one environment (not both)")
	}

	ctx := cmd.Context()
	c := client.New(serverAddress())

	// Resolve every target before destroying anything, so a typo in one
	// name doesn't leave the request half-done.
	var targets []apitypes.Instance
	if destroyEnvironment != "" {
		instances, err := c.ListInstances(ctx, destroyEnvironment)
		if err != nil {
			return err
		}
		if len(instances) == 0 {
			return fmt.Errorf("no instances in environment %q", destroyEnvironment)
		}
		targets = instances
	} else {
		instances, err := c.ListInstances(ctx, "")
		if err != nil {
			return err
		}
		byName := make(map[string]apitypes.Instance, len(instances))
		for _, inst := range instances {
			byName[inst.Name] = inst
		}
		for _, name := range args {
			inst, ok := byName[name]
			if !ok {
				return fmt.Errorf("no instance named %q", name)
			}
			targets = append(targets, inst)
		}
	}

	for _, inst := range targets {
		if err := c.DestroyInstance(ctx, inst.ID); err != nil {
			return fmt.Errorf("destroying %s: %w", inst.Name, err)
		}
	}

	if jsonOutput {
		return output.JSON(os.Stdout, targets)
	}
	output.InstancesDestroyed(os.Stdout, targets)
	return nil
}
