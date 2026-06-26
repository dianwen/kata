package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// runStream serves one streaming exec session: the command's stdin, stdout,
// and stderr flow as live frames (frames.go) until it exits — the exit frame
// is the session's last word. The client (or relay) disappearing kills the
// command's process group: a sandboxed agent must not outlive its operator.
func runStream(conn io.ReadWriter, r *bufio.Reader, req *execRequest) {
	fw := &frameWriter{w: conn}
	fail := func(code int, note string) {
		if note != "" {
			fw.write(frameStderr, []byte(note))
		}
		fw.write(frameExit, exitPayload(code))
	}
	if len(req.Command) == 0 || req.Command[0] == "" {
		fail(126, "kata-agent: empty command\n")
		return
	}

	// Two cancellation causes share one context: the timeout (reported as
	// 124) and client disconnect (no one left to report to).
	timedOut := func() error { return nil }
	ctx := context.Background()
	if req.TimeoutSeconds > 0 {
		tctx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutSeconds)*time.Second)
		defer cancel()
		ctx = tctx
		timedOut = func() error {
			if errors.Is(tctx.Err(), context.DeadlineExceeded) {
				return tctx.Err()
			}
			return nil
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(ctx, req.Command[0], req.Command[1:]...)
	cmd.Dir = workDir
	cmd.Env = buildEnv(req.Env)
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = waitDelay

	// stdin receives stdin frames; ttyDrain waits for the PTY output pump.
	var stdin io.WriteCloser
	var master *os.File
	ttyDrain := func() {}

	if req.TTY {
		m, slave, err := openPTY()
		if err != nil {
			fail(126, "kata-agent: "+err.Error()+"\n")
			return
		}
		master = m
		defer master.Close()
		if req.Rows > 0 && req.Cols > 0 {
			resizePTY(master, req.Rows, req.Cols)
		}
		// The child gets the PTY slave as its controlling terminal; all
		// output merges onto the stdout channel, PTY-style.
		cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
		cmd.SysProcAttr = ttySysProcAttr()
		err = cmd.Start()
		slave.Close() // parent keeps only the master
		if err != nil {
			code, note := exitCodeFor(nil, err, cmd, 0)
			fail(code, note)
			return
		}
		stdin = master
		pumped := make(chan struct{})
		go func() {
			defer close(pumped)
			fw.data(frameStdout, master) // EIO when the last slave fd closes
		}()
		// A grandchild holding the slave open could pump forever; bound the
		// drain like WaitDelay bounds Wait.
		ttyDrain = func() {
			select {
			case <-pumped:
			case <-time.After(waitDelay):
			}
		}
	} else {
		// Non-file writers make os/exec pump the pipes itself, and Wait's
		// WaitDelay force-closes them if a grandchild inherits one.
		cmd.Stdout = &frameStream{fw, frameStdout}
		cmd.Stderr = &frameStream{fw, frameStderr}
		in, err := cmd.StdinPipe()
		if err != nil {
			fail(126, "kata-agent: "+err.Error()+"\n")
			return
		}
		stdin = in
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			code, note := exitCodeFor(nil, err, cmd, 0)
			fail(code, note)
			return
		}
	}

	// Incoming frames. The loop ending means the client or relay is gone —
	// cancel, killing the process group.
	go func() {
		defer cancel()
		for {
			frameType, payload, err := readFrame(r)
			if err != nil {
				return
			}
			switch frameType {
			case frameStdin:
				stdin.Write(payload) // EPIPE after exit: keep draining frames
			case frameStdinEOF:
				if !req.TTY {
					stdin.Close()
				}
			case frameResize:
				if req.TTY && len(payload) == 4 {
					resizePTY(master,
						binary.BigEndian.Uint16(payload[0:2]),
						binary.BigEndian.Uint16(payload[2:4]))
				}
			}
		}
	}()

	runErr := cmd.Wait()
	ttyDrain()
	code, note := exitCodeFor(timedOut(), runErr, cmd, req.TimeoutSeconds)
	fail(code, note)
}

// frameStream adapts a frame channel to io.Writer for os/exec's pipe pumps.
type frameStream struct {
	fw        *frameWriter
	frameType byte
}

func (s *frameStream) Write(p []byte) (int, error) {
	if err := s.fw.write(s.frameType, p); err != nil {
		return 0, err
	}
	return len(p), nil
}
