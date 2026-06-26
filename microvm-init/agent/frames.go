package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"sync"
)

// Stream-mode frame protocol: after the JSON header line, both directions
// carry frames of [1-byte type][4-byte big-endian length][payload]. The
// codec is duplicated in cli/internal/client (the server only relays bytes);
// docs/environments.md §5 is the source of truth.
const (
	frameStdin    = 0 // client → guest: stdin bytes
	frameStdout   = 1 // guest → client: stdout bytes (all output in TTY mode)
	frameStderr   = 2 // guest → client: stderr bytes (pipe mode only)
	frameResize   = 3 // client → guest: rows uint16 BE, cols uint16 BE
	frameExit     = 4 // guest → client: exit code int32 BE; final frame
	frameStdinEOF = 5 // client → guest: no more stdin (half-close)
)

// maxFramePayload bounds one frame; data senders chunk well below this.
const maxFramePayload = 1 << 20

// frameWriter serializes concurrent frame writes (stdout and stderr pumps
// interleave) onto one stream.
type frameWriter struct {
	mu sync.Mutex
	w  io.Writer
}

// write sends one frame as a single Write (the relay maps each Write to a
// WebSocket message, so a frame must never be split across writes).
func (fw *frameWriter) write(frameType byte, payload []byte) error {
	buf := make([]byte, 5+len(payload))
	buf[0] = frameType
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload)))
	copy(buf[5:], payload)

	fw.mu.Lock()
	defer fw.mu.Unlock()
	_, err := fw.w.Write(buf)
	return err
}

// data streams r as frames of the given type, chunked.
func (fw *frameWriter) data(frameType byte, r io.Reader) error {
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if werr := fw.write(frameType, buf[:n]); werr != nil {
				return werr
			}
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// readFrame reads one frame from r.
func readFrame(r io.Reader) (frameType byte, payload []byte, err error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:5])
	if n > maxFramePayload {
		return 0, nil, fmt.Errorf("frame payload %d exceeds limit", n)
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return hdr[0], payload, nil
}

// exitPayload encodes the exit-frame body.
func exitPayload(code int) []byte {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], uint32(int32(code)))
	return buf[:]
}
