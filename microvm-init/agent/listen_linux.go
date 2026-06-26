//go:build linux

package main

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// vsockListener accepts host-initiated connections on an AF_VSOCK port. The
// net package has no vsock support, so this wraps the raw socket; accepted
// fds are served blocking, one goroutine per connection.
type vsockListener struct {
	fd int
}

func listenVsock(port uint32) (listener, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("socket: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: port}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("bind: %w", err)
	}
	if err := unix.Listen(fd, 16); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("listen: %w", err)
	}
	return &vsockListener{fd: fd}, nil
}

func (l *vsockListener) Accept() (io.ReadWriteCloser, error) {
	nfd, _, err := unix.Accept(l.fd)
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(nfd)
	// Non-blocking registers the fd with Go's poller, so Close unblocks any
	// pending Read — stream sessions rely on that to end cleanly.
	unix.SetNonblock(nfd, true)
	return os.NewFile(uintptr(nfd), "vsock-conn"), nil
}
