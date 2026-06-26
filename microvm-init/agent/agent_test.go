package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// roundTrip drives handleConn with one request line and decodes the
// response line, exactly as the server side does over vsock.
func roundTrip(t *testing.T, body []byte) execResponse {
	t.Helper()
	var out bytes.Buffer
	handleConn(struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(append(body, '\n')), &out})
	var resp execResponse
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response %q: %v", out.Bytes(), err)
	}
	return resp
}

func execJSON(t *testing.T, req execRequest) []byte {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestMain(m *testing.M) {
	workDir = "/tmp" // /root does not exist outside the guest
	m.Run()
}

func TestRunCapturesOutputAndExitCode(t *testing.T) {
	resp := roundTrip(t, execJSON(t, execRequest{Command: []string{"sh", "-c", "echo out; echo err >&2; exit 3"}}))
	if resp.ExitCode != 3 {
		t.Errorf("exit code = %d, want 3", resp.ExitCode)
	}
	if string(resp.Stdout) != "out\n" {
		t.Errorf("stdout = %q, want %q", resp.Stdout, "out\n")
	}
	if string(resp.Stderr) != "err\n" {
		t.Errorf("stderr = %q, want %q", resp.Stderr, "err\n")
	}
	if resp.Truncated {
		t.Error("truncated = true, want false")
	}
}

func TestRunInjectsEnv(t *testing.T) {
	resp := roundTrip(t, execJSON(t, execRequest{
		Command: []string{"sh", "-c", `printf '%s' "$FOO"`},
		Env:     map[string]string{"FOO": "secret-value"},
	}))
	if resp.ExitCode != 0 {
		t.Fatalf("exit code = %d, stderr: %s", resp.ExitCode, resp.Stderr)
	}
	if string(resp.Stdout) != "secret-value" {
		t.Errorf("stdout = %q, want %q", resp.Stdout, "secret-value")
	}
}

func TestRunCommandNotFound(t *testing.T) {
	resp := roundTrip(t, execJSON(t, execRequest{Command: []string{"kata-no-such-command"}}))
	if resp.ExitCode != 127 {
		t.Errorf("exit code = %d, want 127", resp.ExitCode)
	}
	if !strings.Contains(string(resp.Stderr), "kata-agent:") {
		t.Errorf("stderr = %q, want a kata-agent: message", resp.Stderr)
	}
}

func TestRunTimeout(t *testing.T) {
	resp := roundTrip(t, execJSON(t, execRequest{Command: []string{"sleep", "10"}, TimeoutSeconds: 1}))
	if resp.ExitCode != 124 {
		t.Errorf("exit code = %d, want 124", resp.ExitCode)
	}
	if !strings.Contains(string(resp.Stderr), "timed out") {
		t.Errorf("stderr = %q, want a timeout message", resp.Stderr)
	}
}

func TestRunEmptyCommand(t *testing.T) {
	resp := roundTrip(t, execJSON(t, execRequest{}))
	if resp.ExitCode != 126 {
		t.Errorf("exit code = %d, want 126", resp.ExitCode)
	}
}

func TestHandleConnBadJSON(t *testing.T) {
	resp := roundTrip(t, []byte("not json"))
	if resp.ExitCode != 126 {
		t.Errorf("exit code = %d, want 126", resp.ExitCode)
	}
	if !strings.Contains(string(resp.Stderr), "bad request") {
		t.Errorf("stderr = %q, want a bad request message", resp.Stderr)
	}
}

func TestLimitedBuffer(t *testing.T) {
	b := &limitedBuffer{max: 5}
	if n, _ := b.Write([]byte("abc")); n != 3 {
		t.Errorf("first write returned %d, want 3", n)
	}
	// Reports the full length even when capped: a short write would kill
	// the command's pipe.
	if n, _ := b.Write([]byte("defg")); n != 4 {
		t.Errorf("second write returned %d, want 4", n)
	}
	if got := b.buf.String(); got != "abcde" {
		t.Errorf("buffer = %q, want %q", got, "abcde")
	}
	if !b.truncated {
		t.Error("truncated = false, want true")
	}
}
