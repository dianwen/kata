// Package manager owns the instance lifecycle: the in-memory registry (the
// only state store — instances die with the server, by design), the
// creating → booting → running → failed state machine, and a supervising
// goroutine per VM.
package manager

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dianwen/kata/server/apitypes"
	"github.com/dianwen/kata/server/image"
	"github.com/dianwen/kata/server/network"
	"github.com/dianwen/kata/server/vm"
)

// sshReadyTimeout allows for cold-cache boots (first instances after a host
// restart take far longer than warm ones — rootfs clone IO plus guest
// ssh-keygen); the CLI's own create timeout is the user-facing bound.
const sshReadyTimeout = 90 * time.Second

// ErrNameTaken is returned when an instance name is already in use.
var ErrNameTaken = errors.New("instance name already in use")

// ErrNoSuchInstance is returned when an instance ID does not exist.
var ErrNoSuchInstance = errors.New("no such instance")

// ErrInstanceBusy is returned when an instance can't be destroyed because
// provisioning is still in flight.
var ErrInstanceBusy = errors.New("instance is still being provisioned")

// ErrAgentUnavailable re-exports the VM driver's sentinel for the API
// layer's status mapping (502, not 400).
var ErrAgentUnavailable = vm.ErrAgentUnavailable

// instance is the manager's record of one microVM. The embedded apitypes.Instance
// is what GET returns; the rest is runtime bookkeeping.
type instance struct {
	apitypes.Instance
	tap     string
	machine *vm.Machine
	// destroyed marks a deliberate teardown so the supervisor and fail()
	// don't race Destroy over the released resources.
	destroyed bool
}

// Manager holds all instance state in memory behind mu.
type Manager struct {
	dataDir string
	net     *network.Manager
	img     *image.Manager
	driver  *vm.Driver

	mu     sync.Mutex
	byID   map[string]*instance
	byName map[string]*instance
}

// New returns a Manager and sweeps per-instance scratch left by a previous
// run (state is in-memory, so nothing owns those directories anymore).
func New(dataDir string, netMgr *network.Manager, imgMgr *image.Manager, driver *vm.Driver) (*Manager, error) {
	instancesDir := filepath.Join(dataDir, "instances")
	if err := os.RemoveAll(instancesDir); err != nil {
		return nil, fmt.Errorf("sweeping instance scratch: %w", err)
	}
	if err := os.MkdirAll(instancesDir, 0o755); err != nil {
		return nil, err
	}
	return &Manager{
		dataDir: dataDir,
		net:     netMgr,
		img:     imgMgr,
		driver:  driver,
		byID:    map[string]*instance{},
		byName:  map[string]*instance{},
	}, nil
}

// Create validates the request, atomically reserves the instance name, and
// kicks off provisioning. It returns immediately with state=creating.
func (m *Manager) Create(req *apitypes.CreateInstanceRequest) (*apitypes.Instance, error) {
	if err := m.validate(req); err != nil {
		return nil, err
	}

	id := "inst_" + randomSuffix()
	inst := &instance{Instance: apitypes.Instance{
		ID:          id,
		Environment: req.Environment,
		Name:        req.Name,
		State:       apitypes.StateCreating,
		CPUs:        req.CPUs,
		MemoryMiB:   req.MemoryMiB,
		DiskMiB:     req.DiskMiB,
		Kernel:      req.Kernel,
		Rootfs:      req.Rootfs,
		SSH:         apitypes.SSHInfo{User: "root", Port: 22},
		CreatedAt:   time.Now().UTC(),
	}}

	// Name check and reservation are one atomic operation: this is the
	// uniqueness guarantee under concurrent creates.
	m.mu.Lock()
	if _, taken := m.byName[req.Name]; taken {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %q", ErrNameTaken, req.Name)
	}
	m.byName[req.Name] = inst
	m.byID[id] = inst
	m.mu.Unlock()

	go m.provision(inst, req.SSHPublicKey)

	snap := inst.Instance
	return &snap, nil
}

// Get returns a snapshot of one instance.
func (m *Manager) Get(id string) (*apitypes.Instance, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inst, ok := m.byID[id]
	if !ok {
		return nil, false
	}
	snap := inst.Instance
	return &snap, true
}

// ExposePort opens a TCP port on a running instance's IP for routed
// clients (SSH is always open). Idempotent per port.
func (m *Manager) ExposePort(id string, port int64) (*apitypes.Instance, error) {
	if port < 1 || port > 65535 {
		return nil, errors.New("port: must be between 1 and 65535")
	}

	m.mu.Lock()
	inst, ok := m.byID[id]
	if !ok {
		m.mu.Unlock()
		return nil, ErrNoSuchInstance
	}
	if inst.State != apitypes.StateRunning {
		state := inst.State
		m.mu.Unlock()
		return nil, fmt.Errorf("instance is %s, not running", state)
	}
	ip := inst.IP
	m.mu.Unlock()

	if err := m.net.ExposePort(ip, port); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if !slices.Contains(inst.Ports, port) {
		inst.Ports = append(inst.Ports, port)
	}
	snap := inst.Instance
	return &snap, nil
}

// Exec runs a command inside a running instance via its guest agent
// (vsock). The request's env may carry credentials: it is held in memory
// for the duration of the call and never logged or persisted.
func (m *Manager) Exec(ctx context.Context, id string, req *apitypes.ExecRequest) (*apitypes.ExecResult, error) {
	if len(req.Command) == 0 || strings.TrimSpace(req.Command[0]) == "" {
		return nil, errors.New("command: required")
	}
	for k := range req.Env {
		if k == "" || strings.Contains(k, "=") {
			return nil, fmt.Errorf("env: invalid variable name %q", k)
		}
	}
	if req.TimeoutSeconds < 0 || req.TimeoutSeconds > 86400 {
		return nil, errors.New("timeout_seconds: must be between 0 and 86400")
	}

	m.mu.Lock()
	inst, ok := m.byID[id]
	if !ok {
		m.mu.Unlock()
		return nil, ErrNoSuchInstance
	}
	if inst.State != apitypes.StateRunning || inst.machine == nil {
		state := inst.State
		m.mu.Unlock()
		return nil, fmt.Errorf("instance is %s, not running", state)
	}
	machine := inst.machine
	name := inst.Name
	m.mu.Unlock()

	// The agent enforces the real timeout (and reports 124); this guard
	// only keeps a dead guest from holding the request open forever.
	if req.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSeconds)*time.Second+30*time.Second)
		defer cancel()
	}

	res, err := machine.Exec(ctx, &vm.AgentExecRequest{
		Command:        req.Command,
		Env:            req.Env,
		TimeoutSeconds: req.TimeoutSeconds,
	})
	if err != nil {
		return nil, err
	}
	// Log the program, never its env or output.
	slog.Info("exec finished", "instance", name, "id", id, "command", req.Command[0], "exit_code", res.ExitCode)
	return &apitypes.ExecResult{
		ExitCode:  res.ExitCode,
		Stdout:    res.Stdout,
		Stderr:    res.Stderr,
		Truncated: res.Truncated,
	}, nil
}

// ExecStream opens a connected agent stream on a running instance for a
// relayed streaming exec session; the caller owns the connection. The
// manager never parses session bytes — the header may carry credentials.
func (m *Manager) ExecStream(ctx context.Context, id string) (net.Conn, io.Reader, error) {
	m.mu.Lock()
	inst, ok := m.byID[id]
	if !ok {
		m.mu.Unlock()
		return nil, nil, ErrNoSuchInstance
	}
	if inst.State != apitypes.StateRunning || inst.machine == nil {
		state := inst.State
		m.mu.Unlock()
		return nil, nil, fmt.Errorf("instance is %s, not running", state)
	}
	machine := inst.machine
	name := inst.Name
	m.mu.Unlock()

	conn, r, err := machine.DialStream(ctx)
	if err != nil {
		return nil, nil, err
	}
	slog.Info("exec stream opened", "instance", name, "id", id)
	return conn, r, nil
}

// Destroy tears down an instance and frees its name. Instances still
// provisioning are rejected (ErrInstanceBusy): provision's goroutine owns
// their resources until they settle in running or failed.
func (m *Manager) Destroy(id string) error {
	m.mu.Lock()
	inst, ok := m.byID[id]
	if !ok {
		m.mu.Unlock()
		return ErrNoSuchInstance
	}
	if inst.State == apitypes.StateCreating || inst.State == apitypes.StateBooting {
		state := inst.State
		m.mu.Unlock()
		return fmt.Errorf("%w (state: %s); retry once it is running or failed", ErrInstanceBusy, state)
	}
	wasFailed := inst.State == apitypes.StateFailed // fail() already released its resources
	inst.destroyed = true
	delete(m.byID, id)
	delete(m.byName, inst.Name)
	machine := inst.machine
	tap := inst.tap
	ip := inst.IP
	m.mu.Unlock()

	if machine != nil {
		machine.Stop(context.Background())
	}
	if !wasFailed {
		if tap != "" {
			m.net.DeleteTap(tap)
		}
		if ip != "" {
			m.net.ReleasePorts(ip)
			m.net.ReleaseIP(net.ParseIP(ip))
		}
		os.RemoveAll(m.instanceDir(id))
	}
	slog.Info("instance destroyed", "instance", inst.Name, "id", id)
	return nil
}

// List returns snapshots of all instances, optionally filtered by
// environment, newest first.
func (m *Manager) List(environment string) []apitypes.Instance {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]apitypes.Instance, 0, len(m.byID))
	for _, inst := range m.byID {
		if environment == "" || inst.Environment == environment {
			out = append(out, inst.Instance)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// provision runs the create-instance sequence for one VM. Any failure lands
// the instance in failed with its resources released.
func (m *Manager) provision(inst *instance, sshPublicKey string) {
	ctx := context.Background()
	log := slog.With("instance", inst.Name, "id", inst.ID)

	// Resolve image sources first (before holding network resources):
	// first use of a URL source downloads, and a squashfs converts.
	kernelPath, err := m.img.ResolveKernel(ctx, inst.Kernel)
	if err != nil {
		m.fail(inst, fmt.Errorf("resolving kernel: %w", err))
		return
	}
	baseRootfs, err := m.img.ResolveRootfs(ctx, inst.Rootfs)
	if err != nil {
		m.fail(inst, fmt.Errorf("resolving rootfs: %w", err))
		return
	}
	// The disk floor is only knowable now that the rootfs source is
	// resolved (validate only bounds-checked disk_mib synchronously).
	baseMiB, err := image.SizeMiB(baseRootfs)
	if err != nil {
		m.fail(inst, err)
		return
	}
	if inst.DiskMiB < baseMiB {
		m.fail(inst, errDiskBelowRootfs(inst.DiskMiB, baseMiB))
		return
	}

	ip, err := m.net.AllocateIP()
	if err != nil {
		m.fail(inst, fmt.Errorf("allocating IP: %w", err))
		return
	}
	m.setIP(inst, ip)

	tap, err := m.net.CreateTap(strings.TrimPrefix(inst.ID, "inst_"))
	if err != nil {
		m.fail(inst, err)
		return
	}
	m.setTap(inst, tap)

	dir := m.instanceDir(inst.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		m.fail(inst, err)
		return
	}
	rootfs := filepath.Join(dir, "rootfs.ext4")
	if err := m.img.Clone(ctx, baseRootfs, rootfs); err != nil {
		m.fail(inst, fmt.Errorf("cloning rootfs: %w", err))
		return
	}
	if err := m.img.Resize(ctx, rootfs, inst.DiskMiB); err != nil {
		m.fail(inst, fmt.Errorf("resizing rootfs to %dMiB: %w", inst.DiskMiB, err))
		return
	}
	if err := m.img.InjectConfig(ctx, rootfs, inst.Name, sshPublicKey); err != nil {
		m.fail(inst, fmt.Errorf("injecting instance config: %w", err))
		return
	}

	m.setState(inst, apitypes.StateBooting)
	log.Info("booting", "ip", ip)

	machine, err := m.driver.Launch(ctx, vm.LaunchSpec{
		ID:          inst.ID,
		InstanceDir: dir,
		KernelPath:  kernelPath,
		RootfsPath:  rootfs,
		TapDevice:   tap,
		IP:          ip,
		Gateway:     m.net.Gateway(),
		Netmask:     m.net.Netmask(),
		Hostname:    inst.Name,
		CPUs:        inst.CPUs,
		MemoryMiB:   inst.MemoryMiB,
	})
	if err != nil {
		m.fail(inst, err)
		return
	}
	m.setMachine(inst, machine)

	if err := waitForSSH(ctx, ip); err != nil {
		machine.Stop(ctx)
		m.fail(inst, err)
		return
	}

	m.setState(inst, apitypes.StateRunning)
	log.Info("running", "ip", ip)
	go m.supervise(inst, machine)
}

// supervise marks the instance failed if its VMM exits underneath us, and
// releases its resources.
func (m *Manager) supervise(inst *instance, machine *vm.Machine) {
	err := machine.Wait(context.Background())

	m.mu.Lock()
	handled := inst.State == apitypes.StateFailed || inst.destroyed
	m.mu.Unlock()
	if handled {
		return // fail() or Destroy already cleaned up
	}
	if err == nil {
		err = errors.New("vm exited")
	}
	m.fail(inst, fmt.Errorf("vm exited unexpectedly: %w", err))
}

// fail moves an instance to failed and releases what it held. The record
// (and its name reservation) stays for inspection until destroyed.
func (m *Manager) fail(inst *instance, cause error) {
	slog.Error("instance failed", "instance", inst.Name, "id", inst.ID, "error", cause)

	m.mu.Lock()
	if inst.destroyed {
		m.mu.Unlock()
		return // Destroy already released everything
	}
	inst.State = apitypes.StateFailed
	msg := cause.Error()
	inst.Error = &msg
	tap := inst.tap
	ip := inst.IP
	m.mu.Unlock()

	if tap != "" {
		m.net.DeleteTap(tap)
	}
	if ip != "" {
		m.net.ReleasePorts(ip)
		m.net.ReleaseIP(net.ParseIP(ip))
	}
	os.RemoveAll(m.instanceDir(inst.ID))
}

func (m *Manager) instanceDir(id string) string {
	return filepath.Join(m.dataDir, "instances", id)
}

func (m *Manager) setState(inst *instance, state string) {
	m.mu.Lock()
	inst.State = state
	m.mu.Unlock()
}

func (m *Manager) setIP(inst *instance, ip net.IP) {
	m.mu.Lock()
	inst.IP = ip.String()
	m.mu.Unlock()
}

func (m *Manager) setTap(inst *instance, tap string) {
	m.mu.Lock()
	inst.tap = tap
	m.mu.Unlock()
}

func (m *Manager) setMachine(inst *instance, machine *vm.Machine) {
	m.mu.Lock()
	inst.machine = machine
	m.mu.Unlock()
}

// waitForSSH probes the guest's sshd; its readiness is our running signal.
func waitForSSH(ctx context.Context, ip net.IP) error {
	deadline := time.Now().Add(sshReadyTimeout)
	addr := net.JoinHostPort(ip.String(), "22")
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			conn.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("guest sshd not reachable at %s after %s", addr, sshReadyTimeout)
}

func (m *Manager) validate(req *apitypes.CreateInstanceRequest) error {
	switch {
	case !apitypes.ValidName(req.Environment):
		return errors.New("environment: must be lowercase alphanumeric/hyphens, max 32 chars")
	case !apitypes.ValidName(req.Name):
		return errors.New("name: must be lowercase alphanumeric/hyphens, max 32 chars")
	case req.CPUs < 1 || req.CPUs > 32:
		return errors.New("cpus: must be between 1 and 32")
	case req.MemoryMiB < 128 || req.MemoryMiB > 65536:
		return errors.New("memory_mib: must be between 128 and 65536")
	case strings.TrimSpace(req.SSHPublicKey) == "" || strings.Contains(req.SSHPublicKey, "\n"):
		return errors.New("ssh_public_key: a single authorized_keys line is required")
	}

	// Image sources are required: an HTTP(S) URL the server fetches itself,
	// or the digest of a blob the caller must have uploaded already.
	for kind, src := range map[string]string{"kernel": req.Kernel, "rootfs": req.Rootfs} {
		switch {
		case src == "":
			return fmt.Errorf("%s: required — an HTTP(S) URL or a sha256:<hex> digest of an uploaded blob", kind)
		case image.IsURL(src):
			continue
		case !image.ValidDigest(src):
			return fmt.Errorf("%s: must be an HTTP(S) URL or a sha256:<hex> digest of an uploaded blob", kind)
		case !m.img.HasBlob(src):
			return fmt.Errorf("%s: blob %s has not been uploaded (PUT /v1/images/{digest} first)", kind, src)
		}
	}

	// Disk is increase-only: the rootfs clone can be grown but never shrunk
	// below the base image it was cloned from.
	if req.DiskMiB < 1 || req.DiskMiB > 262144 {
		return errors.New("disk_mib: must be between 1 and 262144")
	}
	// When the rootfs's size is already knowable (an uploaded ext4 blob, or
	// a source fetched/converted before), enforce the floor here so the
	// create request itself fails; otherwise provision enforces it once the
	// source resolves and the instance lands in failed.
	if floor, ok := m.img.RootfsFloorMiB(req.Rootfs); ok && req.DiskMiB < floor {
		return errDiskBelowRootfs(req.DiskMiB, floor)
	}
	return nil
}

// errDiskBelowRootfs explains an undersized disk: the floor, where it comes
// from, and the fix in both API and environment-config terms.
func errDiskBelowRootfs(diskMiB, baseMiB int64) error {
	return fmt.Errorf("disk_mib: %d MiB is smaller than the rootfs image (%d MiB) and disk is increase-only — request disk_mib >= %d (in an environment config, set \"disk\" to at least \"%dM\")",
		diskMiB, baseMiB, baseMiB, baseMiB)
}

// HasImage reports whether the image blob named by digest has been uploaded.
func (m *Manager) HasImage(digest string) bool {
	return m.img.HasBlob(digest)
}

// PutImage stores an uploaded image blob, verifying its digest.
func (m *Manager) PutImage(digest string, r io.Reader) error {
	return m.img.PutBlob(digest, r)
}

func randomSuffix() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}
