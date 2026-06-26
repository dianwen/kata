package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/dianwen/kata/cli/internal/apitypes"
	"github.com/dianwen/kata/cli/internal/client"
	"github.com/dianwen/kata/cli/internal/config"
	"github.com/dianwen/kata/cli/internal/output"
	"github.com/dianwen/kata/cli/internal/sshkey"
)

const (
	pollInterval = 500 * time.Millisecond
	// createWait is generous because on an image's first use the server
	// still has to fetch (URL sources) and convert it before the VM can
	// boot; warm-cache creates finish in seconds.
	createWait = 10 * time.Minute
)

// sshKeyFlag is the private key whose .pub is sent to the server for
// injection into the guest's authorized_keys.
var sshKeyFlag string

var createEnvironmentCmd = &cobra.Command{
	Use:   "create-environment <config.json> <instance-name>",
	Short: "Create a new instance of an environment",
	Long: `Create a new microVM instance of the environment described by the JSON
config file. Each invocation creates a new, independent instance; the
instance name must be unique across the server.`,
	Args: cobra.ExactArgs(2),
	RunE: runCreateEnvironment,
}

func init() {
	createEnvironmentCmd.Flags().StringVar(&sshKeyFlag, "ssh-key", "~/.ssh/kata_ed25519",
		"private SSH key for instance access; its .pub is installed in the guest (the default is generated on first use)")
}

func runCreateEnvironment(cmd *cobra.Command, args []string) error {
	configPath, instanceName := args[0], args[1]

	spec, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if !apitypes.ValidName(instanceName) {
		return fmt.Errorf("invalid instance name %q: must be lowercase alphanumeric/hyphens, max 32 chars", instanceName)
	}

	privateKeyPath, publicKey, err := resolveSSHKey(sshKeyFlag)
	if err != nil {
		return err
	}

	c := client.New(serverAddress())

	// Local kernel/rootfs files are uploaded before the create request
	// references them; uploads are bounded by their own progress, not the
	// create timeout.
	kernelRef, err := ensureImage(cmd.Context(), c, spec.Kernel, "kernel")
	if err != nil {
		return err
	}
	rootfsRef, err := ensureImage(cmd.Context(), c, spec.Rootfs, "rootfs")
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), createWait)
	defer cancel()

	inst, err := c.CreateInstance(ctx, &apitypes.CreateInstanceRequest{
		Environment:  spec.Name,
		Name:         instanceName,
		CPUs:         spec.CPUs,
		MemoryMiB:    spec.MemoryMiB(),
		DiskMiB:      spec.DiskMiB(),
		Kernel:       kernelRef,
		Rootfs:       rootfsRef,
		SSHPublicKey: publicKey,
	})
	if err != nil {
		if client.IsConflict(err) {
			return fmt.Errorf("instance name %q is already in use: %v", instanceName, err)
		}
		return err
	}

	inst, err = waitForRunning(ctx, c, inst)
	if err != nil {
		return err
	}

	if jsonOutput {
		return output.JSON(os.Stdout, inst)
	}
	output.InstanceCreated(os.Stdout, inst, privateKeyPath, serverJumpHost())
	return nil
}

// ensureImage turns a config image source into the reference the create
// request carries: URLs pass through (the server fetches them itself); a
// local file is content-addressed (sha256) and uploaded to the server's
// blob store unless the server already has it.
func ensureImage(ctx context.Context, c *client.Client, source, kind string) (string, error) {
	if config.IsURL(source) {
		return source, nil
	}

	digest, size, err := digestFile(source)
	if err != nil {
		return "", fmt.Errorf("reading %s %s: %w", kind, source, err)
	}
	has, err := c.HasImage(ctx, digest)
	if err != nil {
		return "", err
	}
	if !has {
		f, err := os.Open(source)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if !jsonOutput {
			fmt.Printf("Uploading %s %s (%d MiB)...\n", kind, filepath.Base(source), (size+(1<<20)-1)>>20)
		}
		if err := c.UploadImage(ctx, digest, f, size); err != nil {
			return "", fmt.Errorf("uploading %s %s: %w", kind, source, err)
		}
	}
	return digest, nil
}

// digestFile returns the "sha256:<hex>" digest and size of the file at path.
func digestFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), size, nil
}

// waitForRunning polls the instance until it is running or failed, showing
// state transitions on the way.
func waitForRunning(ctx context.Context, c *client.Client, inst *apitypes.Instance) (*apitypes.Instance, error) {
	spinner := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	tick := 0
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		switch inst.State {
		case apitypes.StateRunning:
			clearLine()
			return inst, nil
		case apitypes.StateFailed:
			clearLine()
			msg := "instance failed"
			if inst.Error != nil {
				msg = *inst.Error
			}
			return nil, fmt.Errorf("instance %s failed: %s", inst.Name, msg)
		}

		if !jsonOutput {
			fmt.Printf("\r%s %s...", spinner[tick%len(spinner)], inst.State)
		}
		tick++

		select {
		case <-ctx.Done():
			clearLine()
			return nil, fmt.Errorf("timed out waiting for instance %s (last state: %s)", inst.Name, inst.State)
		case <-ticker.C:
		}

		next, err := c.GetInstance(ctx, inst.ID)
		if err != nil {
			clearLine()
			return nil, err
		}
		inst = next
	}
}

func clearLine() {
	if !jsonOutput {
		fmt.Print("\r\033[K")
	}
}

// resolveSSHKey turns the --ssh-key flag into (private key path, public key
// line). Only the default kata key is generated when missing; a missing
// user-specified key is an error, not something to silently create.
func resolveSSHKey(flagValue string) (string, string, error) {
	keyPath, err := expandHome(flagValue)
	if err != nil {
		return "", "", err
	}

	publicKey, err := sshkey.PublicKey(keyPath)
	if err == nil {
		return keyPath, publicKey, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", "", err
	}

	defaultPath, derr := sshkey.DefaultPath()
	if derr != nil {
		return "", "", derr
	}
	if keyPath != defaultPath {
		return "", "", fmt.Errorf("SSH key %s.pub not found", keyPath)
	}
	publicKey, err = sshkey.Generate(keyPath)
	if err != nil {
		return "", "", err
	}
	return keyPath, publicKey, nil
}

// expandHome resolves a leading "~/" against the user's home directory.
func expandHome(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, strings.TrimPrefix(path, "~")), nil
	}
	return path, nil
}
