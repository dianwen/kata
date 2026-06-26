// Package cmd defines the kata CLI command tree.
package cmd

import (
	"net/url"
	"os"
	"slices"

	"github.com/spf13/cobra"
)

const defaultServer = "http://localhost:7373"

// jsonOutput is the global --json flag: render machine-readable output.
var jsonOutput bool

var rootCmd = &cobra.Command{
	Use:           "kata",
	Short:         "Kata sandbox dev environments on Firecracker microVMs",
	SilenceUsage:  true,
	SilenceErrors: true,
}

func init() {
	rootCmd.PersistentFlags().BoolVar(&jsonOutput, "json", false, "render output as JSON")
	rootCmd.AddCommand(createEnvironmentCmd)
	rootCmd.AddCommand(execCmd)
	rootCmd.AddCommand(exposeCmd)
	rootCmd.AddCommand(listCmd)
	rootCmd.AddCommand(destroyCmd)
}

// serverAddress resolves the server address from KATA_SERVER, falling back to
// the default. The address is deliberately not part of the config file — the
// same spec should be reusable against any server.
func serverAddress() string {
	if addr := os.Getenv("KATA_SERVER"); addr != "" {
		return addr
	}
	return defaultServer
}

// serverJumpHost is the kata-server's hostname when it is a remote machine,
// or "" when it is local. Instance IPs are private to the server's host, so
// SSH from elsewhere jumps through it (ssh -J).
func serverJumpHost() string {
	u, err := url.Parse(serverAddress())
	if err != nil {
		return ""
	}
	host := u.Hostname()
	if slices.Contains([]string{"localhost", "127.0.0.1", "::1", ""}, host) {
		return ""
	}
	return host
}

// Execute runs the CLI.
func Execute() error {
	return rootCmd.Execute()
}
