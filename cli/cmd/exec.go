package cmd

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/dianwen/kata/cli/internal/apitypes"
	"github.com/dianwen/kata/cli/internal/client"
	"github.com/dianwen/kata/cli/internal/output"
)

var (
	execEnvNames    []string
	execEnvFile     string
	execTimeout     time.Duration
	execInteractive bool
	execTTY         bool
)

var execCmd = &cobra.Command{
	Use:   "exec <instance-name> -- <command> [args...]",
	Short: "Run a command inside an instance",
	Long: `Run a command inside a running instance via the guest agent over vsock —
no SSH or guest networking involved. The command is exec'd directly (no
shell); its stdout/stderr are relayed and its exit code becomes kata's.

-i streams local stdin to the command live (bidirectional); -t runs it on
a pseudo-terminal in the guest. Together (-it) they make interactive TUIs
like claude work, resize and all. Without either flag output is buffered
and returned when the command finishes.

--env NAME forwards an environment variable into the command by name: the
value is read from kata's own environment, so it never appears on a
command line, in shell history, or on the guest's disk — this is the
supported way to hand credentials (e.g. ANTHROPIC_API_KEY) to a command.
--env NAME=value is rejected on purpose. --env-file injects KEY=VALUE
lines from a file.

Flags go before the instance name. The guest image must bundle kata-agent
(microvm-init builds do).`,
	Args: cobra.MinimumNArgs(2),
	RunE: runExec,
}

func init() {
	execCmd.Flags().StringArrayVar(&execEnvNames, "env", nil,
		"forward this variable (by name) from the local environment into the command; repeatable")
	execCmd.Flags().StringVar(&execEnvFile, "env-file", "",
		"file of KEY=VALUE lines to inject into the command's environment")
	execCmd.Flags().DurationVar(&execTimeout, "timeout", 0,
		"kill the command after this long, exit code 124 (0 = no limit)")
	execCmd.Flags().BoolVarP(&execInteractive, "interactive", "i", false,
		"stream local stdin to the command (bidirectional)")
	execCmd.Flags().BoolVarP(&execTTY, "tty", "t", false,
		"run the command on a pseudo-terminal in the guest (use -it for TUIs)")
	// Stop flag parsing at the instance name so the command's own flags
	// (claude -p …) pass through untouched even without a "--".
	execCmd.Flags().SetInterspersed(false)
}

// ExitError makes kata exit with a specific code without printing anything:
// the remote command's stderr was already relayed, the code just has to
// follow it through main.
type ExitError struct{ Code int }

func (e *ExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

func runExec(cmd *cobra.Command, args []string) error {
	instanceName := args[0]
	command := args[1:]
	// pflag only strips "--" when parsing reaches it; with interspersed
	// parsing off it stops at the instance name instead, leaving the "--"
	// in the args.
	if command[0] == "--" {
		command = command[1:]
	}
	if len(command) == 0 {
		return errors.New("no command given (usage: kata exec <instance-name> -- <command> [args...])")
	}

	env := map[string]string{}
	if execEnvFile != "" {
		fileEnv, err := parseEnvFile(execEnvFile)
		if err != nil {
			return err
		}
		for k, v := range fileEnv {
			env[k] = v
		}
	}
	for _, name := range execEnvNames {
		if strings.Contains(name, "=") {
			return fmt.Errorf("--env takes a variable name, not %q — values come from the local environment, never the command line (argv leaks into shell history and process listings)", name)
		}
		value, ok := os.LookupEnv(name)
		if !ok {
			return fmt.Errorf("--env %s: not set in the local environment", name)
		}
		env[name] = value
	}

	ctx := cmd.Context()
	c := client.New(serverAddress())
	inst, err := findInstance(ctx, c, instanceName)
	if err != nil {
		return err
	}

	if execInteractive || execTTY {
		if jsonOutput {
			return errors.New("--json is incompatible with -i/-t (output streams live)")
		}
		return runExecStream(ctx, c, inst.ID, command, env)
	}

	res, err := c.Exec(ctx, inst.ID, &apitypes.ExecRequest{
		Command:        command,
		Env:            env,
		TimeoutSeconds: timeoutSeconds(execTimeout),
	})
	if err != nil {
		return err
	}

	if jsonOutput {
		err = output.JSON(os.Stdout, struct {
			ExitCode  int    `json:"exit_code"`
			Stdout    string `json:"stdout"`
			Stderr    string `json:"stderr"`
			Truncated bool   `json:"truncated"`
		}{res.ExitCode, string(res.Stdout), string(res.Stderr), res.Truncated})
		if err != nil {
			return err
		}
	} else {
		os.Stdout.Write(res.Stdout)
		os.Stderr.Write(res.Stderr)
		if res.Truncated {
			fmt.Fprintln(os.Stderr, "kata: output truncated (8 MiB per-stream cap)")
		}
	}
	if res.ExitCode != 0 {
		return &ExitError{Code: res.ExitCode}
	}
	return nil
}

// timeoutSeconds converts the --timeout duration to whole seconds, rounding
// sub-second values up so a small nonzero timeout never means "no limit".
func timeoutSeconds(d time.Duration) int64 {
	if d > 0 && d < time.Second {
		return 1
	}
	return int64(d / time.Second)
}

// parseEnvFile reads KEY=VALUE lines ('#' comments and blank lines allowed).
func parseEnvFile(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("%s:%d: not a KEY=VALUE line", path, i+1)
		}
		env[key] = value
	}
	return env, nil
}
