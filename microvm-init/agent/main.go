// kata-agent is the in-guest exec endpoint. It listens on AF_VSOCK port
// 1024; kata-server connects through Firecracker's hybrid-vsock Unix socket
// (server/vm/agent.go) and speaks newline-delimited JSON — one request line
// in, one response line out, per connection. The wire shapes are documented
// in docs/environments.md §5.
//
// The binary is cross-compiled by microvm-init/build.sh, installed at
// /usr/local/bin/kata-agent, and supervised by the kata-agent OpenRC
// service (rootfs/overlay/etc/init.d/kata-agent).
package main

import (
	"io"
	"log"
	"time"
)

// agentPort is the guest vsock port; server/vm/agent.go dials it.
const agentPort = 1024

// listener abstracts the vsock listener so non-Linux builds compile (the
// real implementation is listen_linux.go; everything else gets a stub).
type listener interface {
	Accept() (io.ReadWriteCloser, error)
}

func main() {
	ln, err := listenVsock(agentPort)
	if err != nil {
		log.Fatalf("kata-agent: listen on vsock port %d: %v", agentPort, err)
	}
	log.Printf("kata-agent: listening on vsock port %d", agentPort)
	for {
		conn, err := ln.Accept()
		if err != nil {
			log.Printf("kata-agent: accept: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go func() {
			defer conn.Close()
			handleConn(conn)
		}()
	}
}
