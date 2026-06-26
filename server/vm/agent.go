// agent.go talks to kata-agent inside a guest over the VM's vsock device:
// Firecracker's "hybrid vsock" exposes it host-side as a Unix socket in the
// jail chroot; connecting and sending "CONNECT <port>\n" forwards the stream
// to whatever listens on that guest vsock port.
package vm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// agentPort is the guest vsock port kata-agent listens on
// (microvm-init/agent).
const agentPort = 1024

// Dial retries absorb the gap between sshd answering (which marks the
// instance running) and kata-agent finishing startup — both start in the
// guest's default runlevel.
const (
	agentDialAttempts = 6
	agentDialWait     = 500 * time.Millisecond
	// handshakeTimeout bounds the CONNECT/OK exchange, which is local to
	// the VMM: it answers immediately or not at all.
	handshakeTimeout = 5 * time.Second
)

// ErrAgentUnavailable means the in-guest agent could not be reached.
var ErrAgentUnavailable = errors.New("guest agent unreachable — the guest image must bundle kata-agent (microvm-init builds do)")

// AgentExecRequest is one exec sent to kata-agent. This vsock wire contract
// is duplicated in microvm-init/agent — same convention as the REST contract
// (docs/environments.md §5 is the source of truth).
type AgentExecRequest struct {
	Command        []string          `json:"command"`
	Env            map[string]string `json:"env,omitempty"`
	TimeoutSeconds int64             `json:"timeout_seconds,omitempty"`
}

// AgentExecResult is the agent's report of one finished command.
type AgentExecResult struct {
	ExitCode  int    `json:"exit_code"`
	Stdout    []byte `json:"stdout"`
	Stderr    []byte `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

// DialStream connects to the guest agent for a streaming exec session and
// returns the raw connection (plus its read side, which may hold buffered
// bytes from the handshake). The caller owns the connection; the session
// protocol is end-to-end between CLI and agent — the server only relays.
func (m *Machine) DialStream(ctx context.Context) (net.Conn, *bufio.Reader, error) {
	return m.dialAgent(ctx)
}

// Exec runs a command inside the guest via kata-agent: one request line out,
// one response line back, on a fresh vsock connection (concurrent Execs each
// get their own).
func (m *Machine) Exec(ctx context.Context, req *AgentExecRequest) (*AgentExecResult, error) {
	conn, r, err := m.dialAgent(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	// The blocking reads below only unblock on close; wire that to ctx.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append(data, '\n')); err != nil {
		return nil, fmt.Errorf("sending exec request: %w", err)
	}
	line, err := r.ReadBytes('\n')
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("reading exec response: %w", err)
	}
	var res AgentExecResult
	if err := json.Unmarshal(line, &res); err != nil {
		return nil, fmt.Errorf("decoding exec response: %w", err)
	}
	return &res, nil
}

// dialAgent connects to the agent's vsock port, retrying briefly so an exec
// issued the moment an instance turns running doesn't lose the race with the
// agent's startup.
func (m *Machine) dialAgent(ctx context.Context) (net.Conn, *bufio.Reader, error) {
	var lastErr error
	for attempt := 0; attempt < agentDialAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-time.After(agentDialWait):
			}
		}
		conn, r, err := m.connectAgent(ctx)
		if err == nil {
			return conn, r, nil
		}
		lastErr = err
	}
	return nil, nil, fmt.Errorf("%w (last error: %v)", ErrAgentUnavailable, lastErr)
}

// connectAgent performs one hybrid-vsock handshake: Firecracker answers
// "OK <port>\n" once the guest side accepted, or closes the connection (no
// listener — agent missing or still booting).
func (m *Machine) connectAgent(ctx context.Context) (net.Conn, *bufio.Reader, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", m.vsockPath)
	if err != nil {
		return nil, nil, err
	}
	conn.SetDeadline(time.Now().Add(handshakeTimeout))
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", agentPort); err != nil {
		conn.Close()
		return nil, nil, err
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil {
		conn.Close()
		return nil, nil, fmt.Errorf("vsock handshake: %w", err)
	}
	if !strings.HasPrefix(line, "OK ") {
		conn.Close()
		return nil, nil, fmt.Errorf("vsock handshake: unexpected reply %q", strings.TrimSpace(line))
	}
	conn.SetDeadline(time.Time{})
	return conn, r, nil
}
