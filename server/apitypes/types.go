// Package apitypes holds the server's copy of the kata-server wire contract.
//
// The CLI and server share one Go module but are kept independent: the
// contract is duplicated rather than imported across the cli/server
// boundary. The JSON shapes in docs/environments.md §5 are the contract's
// source of truth; keep this package in sync with it (and with
// cli/internal/apitypes).
package apitypes

import "time"

// Instance states. An instance moves creating → booting → running; any
// failure lands it in failed with Error set.
const (
	StateCreating = "creating"
	StateBooting  = "booting"
	StateRunning  = "running"
	StateFailed   = "failed"
)

// CreateInstanceRequest is the body of POST /v1/instances.
type CreateInstanceRequest struct {
	// Environment is the environment name from the config file (required).
	Environment string `json:"environment"`
	// Name is the caller-supplied instance name (required, unique across
	// the server's instances).
	Name string `json:"name"`
	// CPUs is the vCPU count.
	CPUs int64 `json:"cpus"`
	// MemoryMiB is the guest RAM in MiB.
	MemoryMiB int64 `json:"memory_mib"`
	// DiskMiB is the instance's rootfs size in MiB. Increase-only: must be
	// at least the base image's size.
	DiskMiB int64 `json:"disk_mib"`
	// Kernel is the guest kernel source (required): an HTTP(S) URL the
	// server fetches, or "sha256:<hex>" naming a blob previously uploaded
	// via PUT /v1/images/{digest}.
	Kernel string `json:"kernel"`
	// Rootfs likewise is the base rootfs image source (required; ext4 or
	// squashfs — the server converts squashfs).
	Rootfs string `json:"rootfs"`
	// SSHPublicKey is the caller's public key, injected into the guest's
	// authorized_keys so the caller can SSH in.
	SSHPublicKey string `json:"ssh_public_key"`
}

// SSHInfo describes how to SSH into a running instance.
type SSHInfo struct {
	User string `json:"user"`
	Port int    `json:"port"`
}

// ExposePortRequest is the body of POST /v1/instances/{id}/ports: open one
// TCP port on the instance's IP to routed clients. Inbound is default-deny
// except SSH; ports keep their numbers (no remapping) — the instance IP is
// the address clients use for both SSH and exposed ports.
type ExposePortRequest struct {
	Port int64 `json:"port"`
}

// ExecRequest is the body of POST /v1/instances/{id}/exec: run one command
// inside the guest via its agent (vsock). Command is argv, exec'd directly —
// there is no shell.
type ExecRequest struct {
	Command []string `json:"command"`
	// Env is laid over the command's environment, and nowhere else: never
	// argv, never the guest disk, never server logs. This is the supported
	// way to hand credentials to a command.
	Env map[string]string `json:"env,omitempty"`
	// TimeoutSeconds bounds the command (0 = none); on expiry the agent
	// kills the process group and reports exit code 124.
	TimeoutSeconds int64 `json:"timeout_seconds,omitempty"`
}

// ExecResult is the exec response: the finished command's outcome.
// Stdout/Stderr are base64 in JSON, each capped guest-side at 8 MiB
// (Truncated reports a hit cap). Agent-reported exit codes follow ssh
// conventions: 127 not found, 126 not startable, 124 timed out, 128+N
// killed by signal N.
type ExecResult struct {
	ExitCode  int    `json:"exit_code"`
	Stdout    []byte `json:"stdout"`
	Stderr    []byte `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

// Instance is the response shape of POST /v1/instances and both GETs.
type Instance struct {
	ID          string `json:"id"`
	Environment string `json:"environment"`
	Name        string `json:"name"`
	State       string `json:"state"`
	CPUs        int64  `json:"cpus"`
	MemoryMiB   int64  `json:"memory_mib"`
	DiskMiB     int64  `json:"disk_mib"`
	// Kernel and Rootfs echo the create request's image sources.
	Kernel string  `json:"kernel"`
	Rootfs string  `json:"rootfs"`
	IP     string  `json:"ip"`
	SSH    SSHInfo `json:"ssh"`
	// Ports are this instance's exposed TCP ports (kata expose), reachable
	// at IP:port by routed clients; SSH (22) is always open and not listed.
	Ports     []int64   `json:"ports"`
	CreatedAt time.Time `json:"created_at"`
	Error     *string   `json:"error"`
}

// ErrorResponse is the body of any non-2xx response.
type ErrorResponse struct {
	Error string `json:"error"`
}
