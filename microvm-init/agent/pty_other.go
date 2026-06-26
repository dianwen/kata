//go:build !linux

package main

import (
	"errors"
	"os"
	"syscall"
)

// PTY support only exists on Linux (the agent runs inside the guest); these
// stubs keep `go build ./...` and the pipe-mode tests working on dev
// machines.

func openPTY() (master, slave *os.File, err error) {
	return nil, nil, errors.New("tty mode requires Linux")
}

func resizePTY(master *os.File, rows, cols uint16) {}

func ttySysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
