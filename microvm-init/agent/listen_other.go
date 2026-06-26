//go:build !linux

package main

import "errors"

// listenVsock only works on Linux (the agent runs inside the guest); this
// stub keeps `go build ./...` working on dev machines.
func listenVsock(port uint32) (listener, error) {
	return nil, errors.New("kata-agent requires Linux (AF_VSOCK)")
}
