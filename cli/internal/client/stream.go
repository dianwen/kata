// stream.go is the CLI side of the streaming exec session. The protocol is
// end-to-end with the guest agent (the server relays bytes): one JSON header
// line, then multiplexed frames of [1-byte type][4-byte BE length][payload].
// Duplicated in microvm-init/agent, like the REST contract;
// docs/environments.md §5 is the source of truth.
package client

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/coder/websocket"
)

// Frame types.
const (
	FrameStdin    = 0 // CLI → guest: stdin bytes
	FrameStdout   = 1 // guest → CLI: stdout bytes (all output in TTY mode)
	FrameStderr   = 2 // guest → CLI: stderr bytes
	FrameResize   = 3 // CLI → guest: rows uint16 BE, cols uint16 BE
	FrameExit     = 4 // guest → CLI: exit code int32 BE; final frame
	FrameStdinEOF = 5 // CLI → guest: no more stdin
)

// maxFramePayload bounds one frame's payload.
const maxFramePayload = 1 << 20

// StreamHeader is the session's first line — the guest agent's wire
// contract, relayed opaquely by the server. Env values transit only here:
// never argv, never the guest disk, never server logs.
type StreamHeader struct {
	Command        []string          `json:"command"`
	Env            map[string]string `json:"env,omitempty"`
	TimeoutSeconds int64             `json:"timeout_seconds,omitempty"`
	Stream         bool              `json:"stream"`
	TTY            bool              `json:"tty,omitempty"`
	Rows           uint16            `json:"rows,omitempty"`
	Cols           uint16            `json:"cols,omitempty"`
}

// StreamSession is one live exec session.
type StreamSession struct {
	conn net.Conn
	r    *bufio.Reader
}

// ExecStream opens a streaming exec session on an instance. The caller must
// Close it; the session ends with a FrameExit (or an error).
func (c *Client) ExecStream(ctx context.Context, id string, header *StreamHeader) (*StreamSession, error) {
	header.Stream = true
	wsURL := strings.Replace(c.base, "http", "ws", 1) + "/v1/instances/" + id + "/exec/stream"
	ws, resp, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		// Pre-upgrade failures arrive as plain HTTP errors with the usual
		// JSON body (404 unknown, 400 not running, 502 agent unreachable).
		if resp != nil && resp.Body != nil {
			data, _ := io.ReadAll(resp.Body)
			return nil, apiError(resp, data)
		}
		return nil, fmt.Errorf("contacting kata-server at %s: %w", c.base, err)
	}
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	ws.SetReadLimit(2 << 20)

	conn := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	data, err := json.Marshal(header)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if _, err := conn.Write(append(data, '\n')); err != nil {
		conn.Close()
		return nil, fmt.Errorf("sending exec header: %w", err)
	}
	return &StreamSession{conn: conn, r: bufio.NewReader(conn)}, nil
}

// Recv returns the next frame from the guest.
func (s *StreamSession) Recv() (frameType byte, payload []byte, err error) {
	var hdr [5]byte
	if _, err := io.ReadFull(s.r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:5])
	if n > maxFramePayload {
		return 0, nil, fmt.Errorf("frame payload %d exceeds limit", n)
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(s.r, payload); err != nil {
		return 0, nil, err
	}
	return hdr[0], payload, nil
}

// send writes one frame as a single Write (one WebSocket message).
func (s *StreamSession) send(frameType byte, payload []byte) error {
	buf := make([]byte, 5+len(payload))
	buf[0] = frameType
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload)))
	copy(buf[5:], payload)
	_, err := s.conn.Write(buf)
	return err
}

// SendStdin forwards local stdin bytes to the command.
func (s *StreamSession) SendStdin(p []byte) error { return s.send(FrameStdin, p) }

// SendStdinEOF half-closes the command's stdin.
func (s *StreamSession) SendStdinEOF() error { return s.send(FrameStdinEOF, nil) }

// SendResize propagates a terminal size change (TTY sessions).
func (s *StreamSession) SendResize(rows, cols uint16) error {
	var p [4]byte
	binary.BigEndian.PutUint16(p[0:2], rows)
	binary.BigEndian.PutUint16(p[2:4], cols)
	return s.send(FrameResize, p[:])
}

// ExitCode decodes a FrameExit payload.
func ExitCode(payload []byte) int {
	if len(payload) != 4 {
		return 1
	}
	return int(int32(binary.BigEndian.Uint32(payload)))
}

// Close tears the session down (the agent kills the command's process group
// when the connection drops).
func (s *StreamSession) Close() error { return s.conn.Close() }
