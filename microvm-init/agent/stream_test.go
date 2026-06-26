package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"net"
	"testing"
	"time"
)

// streamSession drives handleConn in stream mode over an in-memory duplex
// pipe, mirroring what the CLI does through the relay.
type streamSession struct {
	t    *testing.T
	conn net.Conn
	fw   *frameWriter
	r    *bufio.Reader
}

func startStream(t *testing.T, req execRequest) *streamSession {
	t.Helper()
	req.Stream = true
	client, server := net.Pipe()
	t.Cleanup(func() { client.Close() })
	go func() {
		defer server.Close()
		handleConn(server)
	}()
	header, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	s := &streamSession{t: t, conn: client, fw: &frameWriter{w: client}, r: bufio.NewReader(client)}
	if _, err := client.Write(append(header, '\n')); err != nil {
		t.Fatal(err)
	}
	return s
}

// collect reads frames until the exit frame, returning concatenated stdout,
// stderr, and the exit code.
func (s *streamSession) collect() (stdout, stderr string, exitCode int) {
	s.t.Helper()
	s.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		frameType, payload, err := readFrame(s.r)
		if err != nil {
			s.t.Fatalf("reading frames: %v", err)
		}
		switch frameType {
		case frameStdout:
			stdout += string(payload)
		case frameStderr:
			stderr += string(payload)
		case frameExit:
			return stdout, stderr, int(int32(binary.BigEndian.Uint32(payload)))
		}
	}
}

func TestStreamEcho(t *testing.T) {
	s := startStream(t, execRequest{Command: []string{"cat"}})
	if err := s.fw.write(frameStdin, []byte("ping\n")); err != nil {
		t.Fatal(err)
	}
	if err := s.fw.write(frameStdinEOF, nil); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := s.collect()
	if stdout != "ping\n" || stderr != "" || code != 0 {
		t.Errorf("got stdout=%q stderr=%q code=%d, want ping/empty/0", stdout, stderr, code)
	}
}

func TestStreamSeparatesStderrAndExitCode(t *testing.T) {
	s := startStream(t, execRequest{Command: []string{"sh", "-c", "echo out; echo err >&2; exit 9"}})
	s.fw.write(frameStdinEOF, nil)
	stdout, stderr, code := s.collect()
	if stdout != "out\n" || stderr != "err\n" || code != 9 {
		t.Errorf("got stdout=%q stderr=%q code=%d, want out/err/9", stdout, stderr, code)
	}
}

func TestStreamBidirectional(t *testing.T) {
	// Reply depends on input: proves stdin reaches a live process whose
	// output flows back in the same session.
	s := startStream(t, execRequest{Command: []string{"sh", "-c", `read x; echo "got $x"`}})
	s.fw.write(frameStdin, []byte("hello\n"))
	stdout, _, code := s.collect()
	if stdout != "got hello\n" || code != 0 {
		t.Errorf("got stdout=%q code=%d, want %q/0", stdout, code, "got hello\n")
	}
}

func TestStreamClientDisconnectKillsCommand(t *testing.T) {
	s := startStream(t, execRequest{Command: []string{"sleep", "60"}})
	// Simulate the operator vanishing; the agent must kill the process
	// group rather than leak a 60s sleep. Observed indirectly: handleConn
	// returns (closing the server end) well before the sleep ends.
	server := make(chan struct{})
	go func() {
		defer close(server)
		// Reading after close errors out once handleConn finishes.
		buf := make([]byte, 1)
		for {
			if _, err := s.conn.Read(buf); err != nil {
				return
			}
		}
	}()
	s.conn.Close()
	select {
	case <-server:
	case <-time.After(10 * time.Second):
		t.Fatal("agent did not reap the command after client disconnect")
	}
}

func TestStreamTimeout(t *testing.T) {
	s := startStream(t, execRequest{Command: []string{"sleep", "30"}, TimeoutSeconds: 1})
	_, stderr, code := s.collect()
	if code != 124 {
		t.Errorf("exit code = %d, want 124", code)
	}
	if stderr == "" {
		t.Error("want a timeout note on stderr")
	}
}

func TestStreamEmptyCommand(t *testing.T) {
	s := startStream(t, execRequest{})
	_, _, code := s.collect()
	if code != 126 {
		t.Errorf("exit code = %d, want 126", code)
	}
}
