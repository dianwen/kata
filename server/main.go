// kata-server: the Kata core application. Accepts REST requests (from the
// CLI today, the ticket orchestrator later) and orchestrates Firecracker
// microVM instances. Linux + KVM only; runs inside the privileged
// kata-server container.
package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	apihttp "github.com/dianwen/kata/server/api"
	"github.com/dianwen/kata/server/image"
	"github.com/dianwen/kata/server/manager"
	"github.com/dianwen/kata/server/network"
	"github.com/dianwen/kata/server/vm"
)

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "error", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		listen      = envOr("KATA_LISTEN", ":7373")
		dataDir     = envOr("KATA_DATA_DIR", "/var/lib/kata")
		bridge      = envOr("KATA_BRIDGE", "kata0")
		gatewayCIDR = envOr("KATA_SUBNET", "10.121.0.1/16")
		fcBin       = envOr("KATA_FIRECRACKER_BIN", "/usr/local/bin/firecracker")
		jailerBin   = envOr("KATA_JAILER_BIN", "/usr/local/bin/jailer")
		jailUID     = envIntOr("KATA_JAIL_UID", 10000)
		jailGID     = envIntOr("KATA_JAIL_GID", 10000)
	)

	// Fail fast where Firecracker can never run: a privileged container
	// without /dev/kvm (Docker Desktop on macOS, say) starts fine and
	// accepts requests, but every boot fails at KVM_CREATE_VM with a
	// cryptic per-instance error. See server/README.md for KVM-capable
	// hosts.
	if _, err := os.Stat("/dev/kvm"); err != nil {
		return fmt.Errorf("/dev/kvm is not available: kata-server needs a KVM-capable Linux host — Docker Desktop on macOS won't work (see server/README.md): %w", err)
	}

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}

	img := image.New(dataDir)

	netMgr, err := network.New(bridge, gatewayCIDR, jailUID, jailGID)
	if err != nil {
		return err
	}
	if err := netMgr.Setup(); err != nil {
		return fmt.Errorf("network setup: %w", err)
	}
	netMgr.SweepStale()

	driver := &vm.Driver{
		FirecrackerBin: fcBin,
		JailerBin:      jailerBin,
		JailUID:        jailUID,
		JailGID:        jailGID,
	}

	mgr, err := manager.New(dataDir, netMgr, img, driver)
	if err != nil {
		return err
	}

	// Exit promptly on SIGTERM/SIGINT. Instances are in-memory and die with
	// the server by design (§5), so shutdown is just exiting — but the
	// firecracker SDK installs its own signal handlers once a VM has
	// launched, which would otherwise keep the process alive (and serving)
	// until systemd escalates to SIGKILL.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, os.Interrupt)
	go func() {
		s := <-sig
		slog.Info("shutting down", "signal", s)
		os.Exit(0)
	}()

	slog.Info("kata-server listening", "addr", listen, "bridge", bridge, "subnet", gatewayCIDR)
	return http.ListenAndServe(listen, apihttp.Handler(mgr))
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envIntOr(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
		slog.Warn("ignoring invalid integer env var", "key", key, "value", os.Getenv(key))
	}
	return fallback
}
