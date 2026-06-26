package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"syscall"
	"time"
)

const (
	// maxRequestBytes bounds one request line.
	maxRequestBytes = 1 << 20
	// maxOutputBytes caps captured stdout and stderr, each; the response
	// reports truncation rather than failing the command.
	maxOutputBytes = 8 << 20
	// waitDelay bounds how long Wait blocks after a kill on children that
	// inherited the output pipes and never exit.
	waitDelay = 5 * time.Second
)

// workDir is where commands run; a var so tests can point it somewhere that
// exists outside the guest.
var workDir = "/root"

// execRequest is one exec request from kata-server. The vsock wire contract
// is duplicated in server/vm/agent.go (buffered mode) and
// cli/internal/client (stream mode) — the same convention as the REST
// contract (docs/environments.md §5 is the source of truth).
type execRequest struct {
	// Command is the argv to run — exec'd directly, no shell.
	Command []string `json:"command"`
	// Env is laid over the agent's base environment for this process tree
	// only: values never touch argv or the guest disk.
	Env map[string]string `json:"env,omitempty"`
	// TimeoutSeconds kills the command's process group when exceeded
	// (0 = no limit); the response then reports exit code 124.
	TimeoutSeconds int64 `json:"timeout_seconds,omitempty"`
	// Stream switches the session to the frame protocol (frames.go): live
	// stdin/stdout/stderr instead of one buffered response line.
	Stream bool `json:"stream,omitempty"`
	// TTY runs the command on a pseudo-terminal (stream mode only); output
	// merges onto the stdout channel, resize frames apply.
	TTY bool `json:"tty,omitempty"`
	// Rows/Cols set the initial TTY size.
	Rows uint16 `json:"rows,omitempty"`
	Cols uint16 `json:"cols,omitempty"`
}

// execResponse reports one finished command.
type execResponse struct {
	ExitCode int `json:"exit_code"`
	// Stdout/Stderr are the captured output (base64 over the wire), each
	// capped at maxOutputBytes.
	Stdout    []byte `json:"stdout"`
	Stderr    []byte `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

// handleConn serves one connection: read the request line, then either run
// buffered (one response line) or hand the connection to the stream session.
func handleConn(conn io.ReadWriter) {
	r := bufio.NewReaderSize(conn, 64<<10)
	line, err := r.ReadBytes('\n')
	if err != nil && (err != io.EOF || len(line) == 0) {
		writeResponse(conn, protocolError(fmt.Sprintf("reading request: %v", err)))
		return
	}
	if len(line) > maxRequestBytes {
		writeResponse(conn, protocolError("request too large"))
		return
	}
	var req execRequest
	if err := json.Unmarshal(line, &req); err != nil {
		writeResponse(conn, protocolError("bad request: "+err.Error()))
		return
	}
	if req.Stream {
		runStream(conn, r, &req)
		return
	}
	writeResponse(conn, run(&req))
}

// protocolError reports a malformed request in the one response shape the
// server knows.
func protocolError(msg string) *execResponse {
	return &execResponse{ExitCode: 126, Stderr: []byte("kata-agent: " + msg + "\n")}
}

func writeResponse(w io.Writer, resp *execResponse) {
	data, err := json.Marshal(resp)
	if err != nil {
		return // a response this broken has nothing useful to send
	}
	w.Write(append(data, '\n'))
}

// run executes one request and never fails: any problem is reported through
// the response's exit code and stderr, ssh-style (127 not found, 126 not
// startable, 124 timed out, 128+N killed by signal N).
func run(req *execRequest) *execResponse {
	if len(req.Command) == 0 || req.Command[0] == "" {
		return protocolError("empty command")
	}

	ctx := context.Background()
	if req.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSeconds)*time.Second)
		defer cancel()
	}

	stdout := &limitedBuffer{max: maxOutputBytes}
	stderr := &limitedBuffer{max: maxOutputBytes}
	cmd := exec.CommandContext(ctx, req.Command[0], req.Command[1:]...)
	cmd.Dir = workDir
	cmd.Env = buildEnv(req.Env)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// Run the command in its own process group and kill the whole group on
	// timeout: its children must not outlive it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = waitDelay

	err := cmd.Run()
	resp := &execResponse{
		Stdout:    stdout.buf.Bytes(),
		Stderr:    stderr.buf.Bytes(),
		Truncated: stdout.truncated || stderr.truncated,
	}
	var note string
	resp.ExitCode, note = exitCodeFor(ctx.Err(), err, cmd, req.TimeoutSeconds)
	resp.Stderr = append(resp.Stderr, note...)
	return resp
}

// exitCodeFor maps a finished command to its ssh-style exit code (127 not
// found, 126 not startable, 124 timed out, 128+N killed by signal N) and an
// optional agent note for stderr.
func exitCodeFor(ctxErr, runErr error, cmd *exec.Cmd, timeoutSeconds int64) (int, string) {
	switch {
	case ctxErr != nil:
		return 124, fmt.Sprintf("kata-agent: command timed out after %ds and was killed\n", timeoutSeconds)
	case runErr == nil:
		return 0, ""
	case cmd.ProcessState != nil:
		code := cmd.ProcessState.ExitCode()
		if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = 128 + int(ws.Signal())
		}
		return code, ""
	default:
		// The command never started (not found, not executable, …).
		if errors.Is(runErr, exec.ErrNotFound) {
			return 127, "kata-agent: " + runErr.Error() + "\n"
		}
		return 126, "kata-agent: " + runErr.Error() + "\n"
	}
}

// buildEnv is the exec environment: a minimal root-login shape with the
// request's env laid on top (the request wins).
func buildEnv(reqEnv map[string]string) []string {
	merged := map[string]string{
		"PATH":  "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME":  "/root",
		"USER":  "root",
		"SHELL": "/bin/sh",
	}
	for k, v := range reqEnv {
		merged[k] = v
	}
	env := make([]string, 0, len(merged))
	for k, v := range merged {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)
	return env
}

// limitedBuffer caps captured output without ever failing the write — a
// short write would kill the command's pipe mid-run.
type limitedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := b.max - b.buf.Len(); len(p) > room {
		b.truncated = true
		p = p[:room]
	}
	b.buf.Write(p)
	return n, nil
}
