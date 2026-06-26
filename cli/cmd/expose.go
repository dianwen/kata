package cmd

import (
	"context"
	"fmt"
	"os"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/dianwen/kata/cli/internal/apitypes"
	"github.com/dianwen/kata/cli/internal/client"
	"github.com/dianwen/kata/cli/internal/output"
)

var exposeCmd = &cobra.Command{
	Use:   "expose <instance-name> <port> [<port>...]",
	Short: "Open TCP ports on an instance's IP",
	Long: `Open one or more TCP ports on a running instance's IP address. Inbound
connections to an instance are blocked by default except SSH; exposed
ports become reachable at <instance-ip>:<port> from any client routed to
the guest subnet (ports keep their numbers — nothing is remapped).`,
	Args: cobra.MinimumNArgs(2),
	RunE: runExpose,
}

func runExpose(cmd *cobra.Command, args []string) error {
	instanceName := args[0]
	ports := make([]int64, 0, len(args)-1)
	for _, arg := range args[1:] {
		port, err := strconv.ParseInt(arg, 10, 64)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("invalid port %q: must be a number between 1 and 65535", arg)
		}
		ports = append(ports, port)
	}

	ctx := cmd.Context()
	c := client.New(serverAddress())

	inst, err := findInstance(ctx, c, instanceName)
	if err != nil {
		return err
	}
	for _, port := range ports {
		if inst, err = c.ExposePort(ctx, inst.ID, port); err != nil {
			return fmt.Errorf("exposing port %d: %w", port, err)
		}
	}

	if jsonOutput {
		return output.JSON(os.Stdout, inst)
	}
	output.PortsExposed(os.Stdout, inst, ports)
	return nil
}

// findInstance resolves an instance name to its record. Names are unique
// server-side, so the first match is the only match.
func findInstance(ctx context.Context, c *client.Client, name string) (*apitypes.Instance, error) {
	instances, err := c.ListInstances(ctx, "")
	if err != nil {
		return nil, err
	}
	for i := range instances {
		if instances[i].Name == name {
			return &instances[i], nil
		}
	}
	return nil, fmt.Errorf("no instance named %q", name)
}
