package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/term"

	"github.com/dianwen/kata/cli/internal/client"
)

// runExecStream drives a live exec session (-i and/or -t): stdin, stdout,
// and stderr flow as frames while the command runs; its exit code becomes
// kata's. With -t the local terminal goes raw and resizes propagate, so
// full-screen TUIs (claude) behave as if local.
func runExecStream(ctx context.Context, c *client.Client, instanceID string, command []string, env map[string]string) error {
	stdinFd := int(os.Stdin.Fd())
	stdoutFd := int(os.Stdout.Fd())

	rows, cols := uint16(24), uint16(80)
	if execTTY && term.IsTerminal(stdoutFd) {
		// Some ptys report 0x0 (script(1) detached from a terminal, CI);
		// keep the default rather than starting the guest TTY sizeless.
		if w, h, err := term.GetSize(stdoutFd); err == nil && w > 0 && h > 0 {
			cols, rows = uint16(w), uint16(h)
		}
	}

	sess, err := c.ExecStream(ctx, instanceID, &client.StreamHeader{
		Command:        command,
		Env:            env,
		TimeoutSeconds: timeoutSeconds(execTimeout),
		TTY:            execTTY,
		Rows:           rows,
		Cols:           cols,
	})
	if err != nil {
		return err
	}
	defer sess.Close()

	// Raw mode so keystrokes (including ctrl-C) go to the guest TTY, not
	// the local line discipline; restored before any error is printed.
	if execTTY && term.IsTerminal(stdinFd) {
		oldState, err := term.MakeRaw(stdinFd)
		if err != nil {
			return fmt.Errorf("setting raw terminal: %w", err)
		}
		defer term.Restore(stdinFd, oldState)

		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
		go func() {
			for range winch {
				if w, h, err := term.GetSize(stdoutFd); err == nil {
					sess.SendResize(uint16(h), uint16(w))
				}
			}
		}()
	}

	if execInteractive {
		go func() {
			buf := make([]byte, 16<<10)
			for {
				n, err := os.Stdin.Read(buf)
				if n > 0 {
					if sess.SendStdin(buf[:n]) != nil {
						return // session gone; the recv loop reports it
					}
				}
				if err != nil {
					sess.SendStdinEOF()
					return
				}
			}
		}()
	} else {
		// No stdin to stream: half-close right away so `wc -l`-style
		// commands don't wait on input that never comes.
		sess.SendStdinEOF()
	}

	for {
		frameType, payload, err := sess.Recv()
		if err != nil {
			return fmt.Errorf("exec stream closed unexpectedly: %v", err)
		}
		switch frameType {
		case client.FrameStdout:
			os.Stdout.Write(payload)
		case client.FrameStderr:
			os.Stderr.Write(payload)
		case client.FrameExit:
			if code := client.ExitCode(payload); code != 0 {
				return &ExitError{Code: code}
			}
			return nil
		}
	}
}
