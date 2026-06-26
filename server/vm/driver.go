// Package vm wraps firecracker-go-sdk: it builds the machine config and
// launches firecracker under jailer.
package vm

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	firecracker "github.com/firecracker-microvm/firecracker-go-sdk"
	"github.com/firecracker-microvm/firecracker-go-sdk/client/models"
	"github.com/sirupsen/logrus"
)

// Driver launches microVMs. One Driver serves all instances.
type Driver struct {
	// FirecrackerBin and JailerBin are the hypervisor binaries bundled in
	// the server image.
	FirecrackerBin string
	JailerBin      string
	// JailUID/JailGID are the unprivileged identity jailer drops each VM to.
	JailUID int
	JailGID int
}

// LaunchSpec is everything needed to boot one instance.
type LaunchSpec struct {
	ID          string // jailer ID; also names the chroot
	InstanceDir string // per-instance scratch dir (chroot base)
	KernelPath  string
	RootfsPath  string // the instance's writable clone
	TapDevice   string
	IP          net.IP
	Gateway     net.IP
	Netmask     string
	Hostname    string
	CPUs        int64
	MemoryMiB   int64
}

// guestCID is the guest's vsock context ID (0–2 are reserved; the host is
// 2). Every guest gets the same CID: vsock is per-VM, not a shared network.
const guestCID = 3

// vsockUDSName is the hybrid-vsock Unix socket Firecracker creates, relative
// to the jail root (its working directory).
const vsockUDSName = "v.sock"

// Machine is a running microVM.
type Machine struct {
	m *firecracker.Machine
	// vsockPath is the host side of the guest's vsock device: the Unix
	// socket Firecracker serves inside the jail chroot (agent.go dials it).
	vsockPath string
}

// Launch boots a microVM under jailer and returns once the VMM is running
// (the guest continues booting; readiness is probed by the caller).
func (d *Driver) Launch(ctx context.Context, spec LaunchSpec) (*Machine, error) {
	// The stock image has no metadata-reading init, so guest networking is
	// configured by the kernel itself via ip= (CONFIG_IP_PNP).
	kernelArgs := fmt.Sprintf(
		"console=ttyS0 reboot=k panic=1 pci=off ip=%s::%s:%s:%s:eth0:off",
		spec.IP, spec.Gateway, spec.Netmask, spec.Hostname,
	)

	logFile, err := os.Create(filepath.Join(spec.InstanceDir, "firecracker.log"))
	if err != nil {
		return nil, err
	}

	// Firecracker and jailer only accept [a-z0-9-] instance IDs, so the
	// API's inst_ prefix can't be passed through as-is.
	vmID := strings.ReplaceAll(spec.ID, "_", "-")

	// The rootfs clone is created by the server (root), but jailer drops
	// firecracker to the jail identity, which must open it read-write.
	if err := os.Chown(spec.RootfsPath, d.JailUID, d.JailGID); err != nil {
		return nil, fmt.Errorf("chowning rootfs to jail uid/gid: %w", err)
	}

	cfg := firecracker.Config{
		VMID:            vmID,
		KernelImagePath: spec.KernelPath,
		KernelArgs:      kernelArgs,
		Drives: []models.Drive{{
			DriveID:      firecracker.String("rootfs"),
			PathOnHost:   firecracker.String(spec.RootfsPath),
			IsRootDevice: firecracker.Bool(true),
			IsReadOnly:   firecracker.Bool(false),
		}},
		NetworkInterfaces: []firecracker.NetworkInterface{{
			StaticConfiguration: &firecracker.StaticNetworkConfiguration{
				HostDevName: spec.TapDevice,
				MacAddress:  macForIP(spec.IP),
			},
		}},
		// The vsock device carries kata-agent traffic (exec); it has no
		// network presence — guests can't reach each other's sockets.
		VsockDevices: []firecracker.VsockDevice{{
			Path: vsockUDSName,
			CID:  guestCID,
		}},
		MachineCfg: models.MachineConfiguration{
			VcpuCount:  firecracker.Int64(spec.CPUs),
			MemSizeMib: firecracker.Int64(spec.MemoryMiB),
			Smt:        firecracker.Bool(false),
		},
		JailerCfg: &firecracker.JailerConfig{
			ID:  vmID,
			UID: firecracker.Int(d.JailUID),
			GID: firecracker.Int(d.JailGID),
			// The SDK dereferences NumaNode unconditionally, so it must be
			// set — but a real node makes the SDK pass cpuset cgroup args,
			// and jailer's cgroup writes fail inside the server container
			// (a cgroup-v2 subtree without cpuset delegation). NUMA pinning
			// is pointless here anyway; a nonexistent node skips the args.
			NumaNode:       firecracker.Int(-1),
			ExecFile:       d.FirecrackerBin,
			JailerBinary:   d.JailerBin,
			ChrootBaseDir:  spec.InstanceDir,
			ChrootStrategy: firecracker.NewNaiveChrootStrategy(spec.KernelPath),
			Stdout:         logFile,
			Stderr:         logFile,
		},
	}

	logger := logrus.New()
	logger.SetOutput(logFile)
	machine, err := firecracker.NewMachine(ctx, cfg, firecracker.WithLogger(logrus.NewEntry(logger)))
	if err != nil {
		return nil, fmt.Errorf("configuring machine: %w", err)
	}
	if err := machine.Start(ctx); err != nil {
		return nil, fmt.Errorf("starting machine: %w", err)
	}
	return &Machine{
		m: machine,
		// Jailer chroots firecracker into <InstanceDir>/<binary>/<id>/root,
		// so the relative uds_path materializes there on the host.
		vsockPath: filepath.Join(spec.InstanceDir, filepath.Base(d.FirecrackerBin), vmID, "root", vsockUDSName),
	}, nil
}

// Wait blocks until the VMM process exits.
func (m *Machine) Wait(ctx context.Context) error {
	return m.m.Wait(ctx)
}

// Stop kills the VMM.
func (m *Machine) Stop(ctx context.Context) error {
	return m.m.StopVMM()
}

// macForIP derives a stable, locally-administered MAC from the guest IP so
// MACs never collide within the subnet.
func macForIP(ip net.IP) string {
	v4 := ip.To4()
	return fmt.Sprintf("06:00:%02x:%02x:%02x:%02x", v4[0], v4[1], v4[2], v4[3])
}
