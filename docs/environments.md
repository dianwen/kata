# Kata — Environment Orchestration Design

Kata is a sandbox dev-environment and agent-orchestration system. Each sandbox is a
Firecracker microVM running its own Claude coding agent plus whatever services the
work needs (app servers, databases, a browser harness for testing). An orchestrator
pulls tickets from a queue, picks a sandbox, and feeds the ticket to the agent inside it.

This document covers the foundation: a CLI and a core application (the server) with a
single capability — **create an environment instance** — designed so later capabilities
(exec, expose ports, mount directories, snapshot, destroy) slot in without rework.

## Resource model

- An **environment** is a named spec — defined client-side in a JSON config file
  (name, cpus, memory). It is a template, not a running thing.
- An **instance** is one running microVM created from an environment's spec. An
  environment can have many instances running at once (the orchestrator will spin
  up one per ticket). The instance name is supplied by the caller at create time
  (e.g. environment `demo` → instances `demo-1`, `demo-2`); the server **enforces
  uniqueness** and rejects a taken name. Instances also get server-generated IDs
  (`inst_8f3ka92j`).
- The server tracks **instances**; the environment is recorded as a label on each
  instance for grouping/filtering. Environment specs are not registered
  server-side in v0 — the CLI sends the full spec on each create. (A server-side
  environment registry can come later without breaking this model.)

---

## 1. Language: Go (decided)

**Both the CLI and the server are written in Go.** This is settled.

- **Server (`server/`)**: Go, using **`firecracker-go-sdk`** — the official SDK
  from the Firecracker team. It covers machine lifecycle (boot, drives, NICs,
  snapshots), jailer integration (chroot, cgroups, privilege drop per VM), and
  CNI networking — the bulk of the systems work this server exists to do.
  Goroutine-per-VM is the natural supervision model for hundreds of
  `firecracker` child processes.
- **CLI (`cli/`)**: Go, using **Cobra** (the framework behind `kubectl`, `gh`,
  `docker`). The CLI ships as a single static binary with no runtime dependency.
- **One Go module, separate directories**: the repo root is a single Go
  module (`github.com/dianwen/kata`); `cli/` and `server/` live in separate
  directories and build to independent binaries (`go build ./cli`,
  `go build ./server`). They share no code across the boundary: the wire
  contract is intentionally duplicated — `cli/internal/apitypes` and
  `server/apitypes` — and the JSON shapes in §5 of this doc are its source of
  truth; changes to the contract update the doc and both copies together.
- Go compiles to static binaries, which makes deployment trivial (see §6: one
  cross-compiled binary, no language runtime on the host).
- The surrounding ecosystem — Firecracker tooling, containerd,
  firecracker-containerd, Ignite — is all Go, giving us battle-tested patterns
  to borrow from.

*Alternatives considered and rejected:* **Node.js** — fine as an HTTP-client CLI,
but it has no maintained Firecracker SDK, so the server would hand-roll jailer
supervision, TAP/netlink networking, and process reaping; its strengths buy
nothing here. **Rust** — Firecracker itself is Rust, but the orchestration SDK
story is weaker and iteration slower; not worth it for the control plane.

---

## 2. Platform reality check

Firecracker requires **Linux with KVM** (`/dev/kvm`). It does not run on macOS or
Windows, and **containerizing the server does not change this** — a container
shares its host's kernel, so the Docker host must itself be Linux with KVM
available. Practical implications:

- The **server** runs as a root process (§6) on a Linux host with `/dev/kvm`:
  bare metal, an EC2 `.metal` instance, or a cloud VM with nested virtualization
  enabled. In production it runs the same way on KVM-capable nodes.
- **macOS cannot run it natively**, and Docker Desktop's Linux VM doesn't
  help — it has no `/dev/kvm` and no way to enable it. Local dev from a Mac
  runs the server inside a **Colima VM**: Apple Silicon M3+ on macOS 15+
  supports nested virtualization, and Colima's `vz` backend exposes
  `/dev/kvm`. `server/build-and-start-server.sh` automates this — see the
  [server README](../server/README.md).
- The **CLI** runs anywhere (macOS dev machine included) as a native binary — it
  is *not* containerized — and talks to the server over HTTP. This client/server
  split is forced by the platform — and it's also exactly the shape the
  ticket-queue orchestrator needs later, so it's a feature.
- Default transport: HTTP on `localhost:7373` when colocated; plain HTTP/TLS to a
  remote host otherwise. Auth is out of scope for v0 (assume a trusted network /
  SSH tunnel); token auth is an early follow-up.

---

## 3. Architecture overview

```
 developer's machine                     linux host (KVM)
┌──────────────────┐    HTTP/JSON    ┌─────────────────────────────────────────┐
│  kata CLI        │ ──────────────▶ │  kata-server (root process)             │
│  (cli/)          │                 │  ┌───────────┐  ┌────────────────────┐  │
└──────────────────┘                 │  │ REST API  │─▶│ Instance           │  │
                                     │  └───────────┘  │ Manager            │  │
 later: orchestrator pulls tickets   │                 └─────┬──────────────┘  │
 and calls the same REST API         │        ┌──────────────┼─────────────┐   │
                                     │        ▼              ▼             ▼   │
                                     │  ┌──────────┐  ┌───────────┐ ┌─────────┐│
                                     │  │ Network  │  │ Image     │ │ In-mem  ││
                                     │  │ Manager  │  │ Manager   │ │ state   ││
                                     │  └──────────┘  └───────────┘ └─────────┘│
                                     │        │              │                 │
                                     │        ▼              ▼                 │
                                     │  ┌───────────────────────────────────┐  │
                                     │  │ VM Driver (firecracker-go-sdk)    │  │
                                     │  │  firecracker + jailer per microVM │  │
                                     │  └───────────────────────────────────┘  │
                                     │     │            │            │         │
                                     │   ┌────┐       ┌────┐       ┌────┐      │
                                     │   │VM 1│       │VM 2│       │VM n│      │
                                     │   └────┘       └────┘       └────┘      │
                                     └─────────────────────────────────────────┘
```

The CLI is deliberately thin: parse config → call REST API → render response. All
orchestration logic lives in the server, so the future ticket-queue orchestrator
drives instances through the **same API** the CLI uses.

---

## 4. The CLI (`cli/`)

Binary name: `kata`.

### v0 commands

```
kata create-environment <config.json> <instance-name> [flags]

Flags:
  --ssh-key path   private SSH key for instance access; its .pub is installed
                   in the guest (default "~/.ssh/kata_ed25519")

kata exec [-i] [-t] [--env NAME]... [--env-file <path>] [--timeout <dur>] <instance-name> -- <command> [args...]

kata expose <instance-name> <port> [<port>...]

kata list [--environment <env>]

kata destroy <instance-name>... | --environment <env>

Environment variables:
  KATA_SERVER   Server address (default "http://localhost:7373")
```

`kata exec` runs a command inside a running instance through the in-guest
agent (`kata-agent`, bundled in [microvm-init](microvm_init.md) images)
over **vsock** — no SSH or guest networking involved, so it works in any
deployment topology. The command is argv, exec'd directly (no shell);
stdout/stderr are relayed and its exit code becomes kata's. `--env NAME`
forwards an environment variable **by name**: the value is read from the
CLI's own environment and injected into the exec'd process tree only —
never argv (local or guest), never shell history, never the guest disk.
This is the supported way to hand credentials to a sandboxed command
(`--env ANTHROPIC_API_KEY`), and the same channel the ticket orchestrator
will use to feed prompts (with per-ticket credentials) to agents.

Plain `kata exec` buffers and returns when the command finishes. `-i`
streams local stdin live (bidirectional — e.g. claude's
`--input-format stream-json` conversation mode); `-t` runs the command on
a pseudo-terminal in the guest, with the local terminal raw and resizes
propagated — `-it` makes full-screen TUIs (`kata exec -it dev-1 -- claude`)
behave as if local. Streamed sessions ride the same vsock channel via a
WebSocket relay on the server (§5).

`kata expose` opens TCP ports on the instance's IP — the same address SSH
uses; inbound is otherwise denied except SSH (see §5). Ports keep their
numbers: exposing 8080 on two instances yields `<ip-1>:8080` and
`<ip-2>:8080`.

The default `~/.ssh/kata_ed25519` is generated on first use; a user-supplied
`--ssh-key` that doesn't exist is an error (the CLI never creates keys at
paths it doesn't own).

`kata list` renders all instances as a table grouped by environment
(`--environment` filters to one). `kata destroy` tears instances down by
name — or every instance of one environment with `--environment` — stopping
the microVM and releasing its IP, ports, disk, and name; all targets are
resolved before any is destroyed, so a typo destroys nothing. Instances
still provisioning (`creating`/`booting`) are rejected until they settle.

Both arguments are required. The environment spec comes from a **JSON config
file**, not flags; the **instance name** is given on the command line because it
is per-invocation, not part of the environment spec. Each invocation creates a
**new instance** of the named environment — run it three times with the same
config (and three different instance names) and you get three independent
microVMs.

```json
{
  "name": "demo",
  "cpus": 2,
  "memory": "2048M",
  "disk": "8G",
  "kernel": "./out/vmlinux",
  "rootfs": "https://example.com/images/rootfs.squashfs"
}
```

`name` is the **environment name** and is required. `cpus` (default 2),
`memory` (default `"2048M"`, accepts `"4G"` etc.), and `disk` (default
`"2048M"`) are optional. `disk` is the instance's rootfs size — **increase
only**: it must be at least the rootfs image's size, since the rootfs can
be grown but not shrunk. A `disk` below a local ext4 rootfs's size fails
when the config loads (with the minimum to set); for URL and squashfs
sources the size is only knowable server-side, so the server enforces the
same floor at create — synchronously when the resolved image is already
cached, otherwise during provisioning.

`kernel` and `rootfs` (both **required** — the server has no default image)
pick the guest image per environment. Each is either:

- an **HTTP(S) URL** — passed to the server, which fetches and caches it; or
- a **path on the machine running the CLI** — absolute, `~`-relative, or
  relative to the **config file's directory** (so a spec means the same
  thing from any working directory). The CLI content-addresses the file
  (`sha256:<hex>`) and uploads it to the server's blob store, skipping the
  transfer when the server already has that content.

The kernel is an uncompressed `vmlinux` matching the server's architecture;
the rootfs is an ext4 image or a squashfs (converted to ext4 server-side) —
exactly what [`microvm-init/`](../microvm-init/README.md) builds.

Instance names must be **unique across the server** — the server rejects a
create that reuses a live instance's name (`409 Conflict`), and the CLI surfaces
that as a clear error. Uniqueness is checked server-side, atomically with
creation, so concurrent creates can't race their way into a duplicate.

The server address is deliberately *not* in the config file — the same spec
should be reusable against any server. It comes from `KATA_SERVER` only.

### Behavior

1. Parse the required JSON file, apply per-key defaults, and resolve the SSH
   key (`--ssh-key`, defaulting to `~/.ssh/kata_ed25519`). If `kernel`/`rootfs`
   name local files, upload any the server doesn't already have
   (`HEAD` + `PUT /v1/images/{digest}`). Then `POST /v1/instances` with the
   spec, the instance name from the command line, and the SSH public key.
2. Poll `GET /v1/instances/{id}` until state is `running` (or `failed`),
   showing a spinner with state transitions.
3. Print access instructions:

```
$ kata create-environment demo.json demo-1
✓ Instance created

  Environment:  demo
  Instance:     demo-1
  ID:           inst_8f3ka92j
  State:        running
  vCPUs:        2
  Memory:       2048M
  Disk:         8192M
  IP:           10.121.0.5

Access it:

  ssh -i ~/.ssh/kata_ed25519 root@10.121.0.5

Manage it:

  kata list                        # all instances, grouped by env
  kata destroy demo-1              # tear down this instance
```

### Structure

```
cli/
  main.go
  cmd/
    root.go               # cobra root; resolves KATA_SERVER
    create_environment.go
  internal/
    apitypes/             # CLI's copy of the wire contract (see §5)
    config/               # JSON spec parsing + defaults
    client/               # typed HTTP client over the server API
    sshkey/               # local kata_ed25519 keypair management
    output/               # human-readable + --json rendering
```

`--json` output is supported from day one so the CLI is scriptable.

---

## 5. The server (`server/`)

Binary name: `kata-server`. A single daemon, run as root on the KVM host
(§6) with access to `/dev/kvm` (the jailer drops privileges per-VM).

### REST API (v0)

```
POST   /v1/instances                       create an instance of an environment
GET    /v1/instances/{id}                  fetch one (CLI polls this during boot)
GET    /v1/instances[?environment=demo]    list, optionally filtered by environment
DELETE /v1/instances/{id}                  destroy an instance, freeing its name
POST   /v1/instances/{id}/exec             run a command in the guest via its agent
GET    /v1/instances/{id}/exec/stream      …streaming variant (WebSocket; kata exec -i/-t)
POST   /v1/instances/{id}/ports            open a TCP port on the instance's IP
HEAD   /v1/images/{digest}                 does the blob store have this image?
PUT    /v1/images/{digest}                 upload an image blob (raw bytes)
```

`DELETE /v1/instances/{id}` stops the microVM, releases its IP, ports, and
disk, and frees the instance name for reuse. Responds `204 No Content`
(`404` unknown id; `409 Conflict` while the instance is still
`creating`/`booting` — the provisioning goroutine owns its resources until
it settles in `running` or `failed`). Destroying a `failed` instance just
removes the record (its resources were released when it failed).

`POST /v1/instances` request:

```json
{
  "environment": "demo",
  "name": "demo-1",
  "cpus": 2,
  "memory_mib": 2048,
  "disk_mib": 8192,
  "kernel": "sha256:9f86d08...",
  "rootfs": "https://example.com/images/rootfs.squashfs",
  "ssh_public_key": "ssh-ed25519 AAAA... kata"
}
```

`ssh_public_key` is how access works: the CLI sends the public half of the
keypair named by `--ssh-key` (default `~/.ssh/kata_ed25519`, generated on
first use); the server injects it into the instance's `authorized_keys`. The
private key never leaves the caller's machine.

`kernel` and `rootfs` (both **required**; a missing one is a `400`) each
carry an **HTTP(S) URL** the server fetches itself, or a **`sha256:<hex>`
digest** naming a blob previously uploaded via `PUT /v1/images/{digest}` —
local CLI paths never cross the wire; the CLI turns them into uploaded
blobs. A digest that hasn't been uploaded is a `400`. The image-blob endpoints:
`HEAD /v1/images/{digest}` answers `200`/`404` so the CLI can skip re-uploads;
`PUT /v1/images/{digest}` streams the raw bytes, verifies they hash to the
digest (`400` on mismatch or malformed digest), and responds `201`.
Content-addressing makes uploads idempotent and shared across environments.

`name` must be unique among the server's live instances; a duplicate returns
`409 Conflict` and creates nothing. Uniqueness is enforced by the Instance
Manager's mutex-guarded name registry — the check and the reservation are one
atomic operation, so it holds under concurrent requests.

Response (and `GET` shape):

```json
{
  "id": "inst_8f3ka92j",
  "environment": "demo",
  "name": "demo-1",              // caller-supplied, unique
  "state": "running",            // creating | booting | running | failed
  "cpus": 2,
  "memory_mib": 2048,
  "disk_mib": 8192,
  "kernel": "sha256:9f86d08...",  // echo the request's image sources
  "rootfs": "https://...",
  "ip": "10.121.0.5",
  "ssh": { "user": "root", "port": 22 },
  "ports": [3000, 8080],         // exposed TCP ports (empty until kata expose)
  "created_at": "2026-06-05T21:14:03Z",
  "error": null
}
```

Create returns `202 Accepted` immediately with state `creating`; boot proceeds
asynchronously. This keeps the API responsive and gives the CLI (and later the
orchestrator) honest state transitions to observe.

`POST /v1/instances/{id}/ports` request: `{"port": 8080}`. The instance IP is
a real, routable address — the same one SSH uses — and inbound connections to
it are **denied by default except SSH (22)**. Exposing a port opens it at
`<instance-ip>:<port>` for any client routed to the guest subnet; ports keep
their numbers, nothing is remapped, and two instances can both expose the same
port (different IPs). Responds `200` with the updated instance (`404` unknown
id, `400` not running / invalid port). Idempotent per port. Exposed ports die
with the instance.

`POST /v1/instances/{id}/exec` request:

```json
{
  "command": ["claude", "-p", "summarize this repo"],
  "env": {"ANTHROPIC_API_KEY": "sk-ant-..."},
  "timeout_seconds": 600
}
```

Response (`200`):

```json
{
  "exit_code": 0,
  "stdout": "PGJhc2U2ND4...",
  "stderr": "",
  "truncated": false
}
```

The server forwards the request to **`kata-agent`** inside the guest over
Firecracker's hybrid vsock (a per-instance `v.sock` Unix socket in the
jailer chroot; the agent listens on guest vsock port 1024 — see
[microvm_init.md](microvm_init.md)). vsock has no network presence: it
needs no guest networking, is unreachable guest-to-guest, and exists
identically in any deployment topology. The agent-side wire shapes mirror
these (one JSON request line in, one response line out, per connection)
and are duplicated in `server/vm/agent.go` and `microvm-init/agent/` —
this section is their source of truth too.

`command` is argv, exec'd directly — there is no shell. `env` is laid over
the process environment and exists nowhere else: not on argv, not on the
guest disk, not in server logs (the server logs the program name and exit
code only). This is the supported way to pass credentials to a command.
Note that it does transit this HTTP API, which is cleartext and
unauthenticated in v0 — the same trusted-network assumption as everything
else (§2); TLS + token auth must land before the server leaves localhost.

`stdout`/`stderr` are base64, each capped at 8 MiB by the agent
(`truncated` reports a hit cap). `timeout_seconds` (0 = none) kills the
command's process group on expiry, reporting exit code 124; a not-found /
not-startable command reports 127/126, death by signal N reports 128+N —
ssh conventions throughout. Responds `404` unknown id, `400` not running
or invalid request, `502` agent unreachable (e.g. an image that doesn't
bundle kata-agent).

**Streaming exec** (`GET /v1/instances/{id}/exec/stream`, WebSocket): the
live variant behind `kata exec -i`/`-t` — stdin, stdout, and stderr flow
while the command runs; interactive TUIs work under `-t`. The server is a
**byte relay**: it validates the instance, dials the agent, upgrades, and
copies bytes both ways without parsing (pre-upgrade failures use the same
HTTP codes as the buffered endpoint). The session protocol is end-to-end
between CLI and agent — one JSON header line (the buffered request shape
plus `"stream": true`, optional `"tty"`, `"rows"`, `"cols"`), then frames
of `[1-byte type][4-byte big-endian length][payload]`:

| type | direction | payload |
|---|---|---|
| 0 stdin | client → guest | raw bytes |
| 1 stdout | guest → client | raw bytes (all output in TTY mode) |
| 2 stderr | guest → client | raw bytes |
| 3 resize | client → guest | rows uint16 BE, cols uint16 BE |
| 4 exit | guest → client | exit code int32 BE; final frame |
| 5 stdin-EOF | client → guest | empty (half-close) |

Under `"tty"` the agent runs the command as session leader on a PTY pair
(output merges onto stdout, resize frames apply); otherwise plain pipes
with distinct stdout/stderr. There are no output caps — data streams
instead of accumulating. The client (or relay) disconnecting kills the
command's process group: a sandboxed process must not outlive its
operator. Exit codes follow the buffered conventions. The codec is
implemented in `microvm-init/agent/frames.go` and
`cli/internal/client/stream.go` (duplicated, like the REST contract; this
section is the source of truth).

### Components

**API layer** — chi or stdlib `net/http` mux. JSON in/out, request validation,
maps errors to status codes. No framework needed.

**Instance Manager** — owns the lifecycle state machine and the registry of
running instances. One goroutine supervises each VM. All other components are
called from here.

**Network Manager** — owns a Linux bridge (`kata0`, e.g. `10.121.0.0/16`) created
at daemon startup. Per VM: allocate an IP from the pool, create a TAP device,
attach it to the bridge. NAT via nftables masquerade so VMs reach the internet
(agents need to clone repos and install packages). Inbound, the same nftables
table enforces the guests' access policy for routed clients: default-deny
except SSH and established flows, plus an `exposed` chain rebuilt as ports are
opened (`kata expose`). This applies to guest-to-guest traffic too — sandboxes
don't see each other's unexposed ports. IPAM is a simple in-memory
allocated-set.

**Image Manager** — manages the kernel (`vmlinux`) and rootfs images under
`/var/lib/kata/images/`. There is **no server-side default image**: every
environment names its own `kernel`/`rootfs` (the stock Firecracker
quickstart/CI artifacts work — see `environment.example.json` — as does the
custom-built image from [`microvm-init/`](../microvm-init/README.md), which
is what brings the agent toolchain, `kata` user, and browser harness into
the guest). Sources resolve through two stores: **blobs**
(`images/blobs/sha256-<hex>`, CLI-uploaded files, content-addressed) and a
**cache** (`images/cache/`, URL fetches keyed by URL hash, plus
squashfs→ext4 conversions — sized to contents + 25% + 256 MiB headroom,
floored at 2 GiB). A rootfs may be ext4 (used as-is) or squashfs (converted
once, cached). Per VM, the base image is cloned copy-on-write
(`cp --reflink` on xfs/btrfs, full copy as fallback) so VMs get writable disks
in milliseconds without sharing state; the clone is then grown to the
environment's configured `disk` size (sparse truncate + `resize2fs` before
boot — the extra space costs nothing until the guest writes to it).

**VM Driver** — wraps `firecracker-go-sdk`. Builds the machine config (kernel,
boot args — including static `ip=` for guest networking, since guest images
have no metadata-reading init — rootfs drive, one NIC bound to the TAP device),
launches `firecracker` under `jailer` (chroot + cgroups + unprivileged uid per
VM), and reports process exit back to the Instance Manager.

**State: in memory, deliberately** — there is no database. The Instance Manager
holds all state (instances, name registry, IP allocations) in memory behind a
mutex. This is the right trade for dev environments: the firecracker processes
are children of the server process, so when the server dies the VMs die with
it — persisted state would only describe instances that no longer exist. Server
restart = clean slate. On startup, the server does a best-effort sweep of
leftovers from a previous run (stale TAP devices on the bridge, orphaned
`instances/` directories). If instances ever need to outlive the server,
persistence can be added behind the same registry interface (§7).

### Create-instance sequence

```
POST /v1/instances
  1. validate spec, allocate ID; reserve the caller's instance name in the
     registry (atomic; duplicate → 409)          → state=creating
     (disk_mib below an already-knowable rootfs size — uploaded ext4 blob
     or cached conversion — fails here with 400)
  2. resolve the kernel/rootfs sources to host paths (cache hit is instant;
     first use of a URL downloads, a squashfs converts to ext4)
  3. allocate IP, create TAP, attach to bridge
  4. clone rootfs from base image; grow the clone to the configured disk size
     (truncate the file, then offline resize2fs) so the guest boots with the
     full size — a disk_mib whose floor wasn't knowable at step 1 (first
     use of a URL or unconverted squashfs) fails right after 2 instead
  5. mount the clone, inject per-instance config (root SSH key, hostname);
     guest IP/gateway passed via ip= kernel boot args
  6. launch firecracker via jailer (SDK)        → state=booting
  7. wait for guest readiness (TCP probe on :22, timeout 30s)
                                                → state=running
  any failure → state=failed (+ error message), resources released
```

Target cold-boot: **under ~3 seconds** (Firecracker boots minimal kernels in
~125ms; sshd readiness dominates). Later, snapshot/restore can cut warm starts
to near-instant — important when the orchestrator wants a fresh sandbox per
ticket.

### Filesystem layout

Disk under `/var/lib/kata` on the host holds two very different things:
guest **images**, which are expensive to build and persist across server
restarts, and per-instance **scratch** (rootfs clones, jailer chroots), which
is ephemeral —
it dies with its instance and is swept on server startup:

```
/var/lib/kata/
  images/                    # persistent: kernels + rootfs, costly to refetch
    blobs/sha256-<hex>       # CLI-uploaded image files, content-addressed
    cache/kernel-<key>       # URL-fetched kernels, keyed by URL hash
    cache/rootfs-<key>.ext4  # URL-fetched and/or squashfs-converted rootfs
  instances/                 # ephemeral scratch, swept on startup
    inst_8f3ka92j/           # jailer chroot: cloned rootfs, sockets, logs
```

### Repo structure

The repo root is a single Go module (`go.mod` at the root); `cli/` and
`server/` are separate directories within it, each a `main` package building
to an independent binary, each with its own README.

```
kata/
  go.mod          # single module: github.com/dianwen/kata
  cli/            # kata CLI (cobra) — native binary
  server/         # kata-server daemon — Linux-only binary
    build-and-start-server.sh   # local dev deployment: build + install into the Colima VM
    apitypes/     # server's copy of the wire contract (see §5)
    api/          # HTTP handlers
    manager/      # instance lifecycle
    network/      # bridge, TAP, IPAM, NAT
    image/        # kernel/rootfs management
    vm/           # firecracker-go-sdk wrapper
  microvm-init/   # guest kernel + rootfs build pipeline (shell, runs in Docker)
  docs/
```

Deployment files live in `server/` — they exist to run the server, so they
ship with it rather than in a separate `deploy/` directory.

---

## 6. Packaging & deployment (decided)

**The server deploys as a static binary running as root on the KVM host**,
managed by systemd. The CLI remains a native binary on the developer's
machine.

> Originally the server was packaged as a privileged Docker container
> (`network_mode: host` + a socat published-port relay). That was dropped:
> the container added an indirection layer (Docker-in-VM on macOS, port
> relays, volume plumbing) without isolating anything — it had to run
> privileged with host networking anyway, and every host that can run the
> container can run the binary. Container packaging can return as a thin
> wrapper if/when Kubernetes deployment lands.

### What the host provides

The server does privileged, host-level work — creating TAP devices, jailer
chroots/cgroups, and KVM VMs — so it needs:

| Requirement | Why |
|---|---|
| `/dev/kvm` | Firecracker's hypervisor access |
| `/dev/net/tun` | TAP device creation |
| root | bridge/TAP setup, nftables NAT, jailer chroot + privilege drop |
| `firecracker`/`jailer` binaries | pinned release version (see `server/build-and-start-server.sh`) |
| `nft`, `unsquashfs`, `mkfs.ext4`, `mount` | NAT rules, image conversion, config injection |
| `/var/lib/kata` | guest images persist across server restarts (instance scratch under it is ephemeral) |

Kernel (`vmlinux`) and rootfs images are **not** part of the deployment —
they're data, managed by the Image Manager under `/var/lib/kata/images`.
Guest images churn (Claude Code updates) without redeploying the server.

### Local dev

From a Mac: `server/build-and-start-server.sh` builds the binary, installs it (plus
firecracker/jailer and the host tools) into a nested-virtualization Colima
VM as the `kata-server` systemd service, and restarts it. The CLI reaches
it on `localhost:7373` via Colima's port forwarding. On a Linux box: run
the same binary as root (the script's `SETUP` section documents the exact
host prep) and point the CLI at it with `KATA_SERVER=http://<host>:7373`.

### Production

Same binary on a pool of KVM-capable nodes (metal or nested-virt), one
server per node, managed by systemd — or repackaged into a privileged
container if Kubernetes is the fleet manager by then. Nothing in the server
changes between local and production — same binary, same flags, same API.

---

## 7. How this grows

Nothing in v0 needs reworking for the roadmap:

| Future capability | How it lands |
|---|---|
| ~~`kata destroy / list`~~ | done: list/destroy by instance name, with `--environment` bulk filters (`DELETE /v1/instances/{id}`; see §4/§5) |
| `kata ssh` | new CLI command wrapping the printed ssh invocation (key, jump host, instance IP) |
| ~~`kata exec <instance> -- <cmd>`~~ | done: `kata-agent` in the guest (vsock port 1024, no network dependency), `POST /v1/instances/{id}/exec`, env injection for credentials (see §4/§5); the orchestrator feeds ticket prompts to Claude Code through this same channel |
| Server-side environment registry | register specs by name so callers create instances by environment name alone (`POST /v1/instances {"environment": "demo"}` with no spec) |
| Custom guest image | built by the in-repo [`microvm-init/`](../microvm-init/README.md) project (Alpine + OpenRC with Docker, git, sshd, Claude Code; see [microvm_init.md](microvm_init.md)) — prerequisite for the orchestrator feeding tickets to agents. Plumbing is done: an environment's `kernel`/`rootfs` config keys (required) point at its artifacts (URL or local path; see §4) |
| Durable state | if instances ever need to outlive the server (prod, long-lived sandboxes), add SQLite behind the Instance Manager's registry interface — nothing above it changes |
| ~~Expose ports~~ | done: `kata expose` opens guest ports on the instance's routable IP (nftables forward-filter chain, default-deny inbound except SSH; see §5) |
| Mount directories | virtio-fs / virtio-blk attach at create time |
| Snapshot / restore | Firecracker's native snapshot API via the SDK — pre-warmed sandbox pools |
| Ticket orchestrator | a new service that consumes the queue and drives this same REST API |
| Browser harness | preinstalled headless Chromium in the rootfs image; exposed via port forwarding |

## 8. Open questions

1. ~~**KVM host provisioning** — which KVM-capable Linux host runs the dev
   server first?~~ Resolved: local dev runs in a nested-virtualization Colima
   VM on the dev Mac (`server/build-and-start-server.sh`); a Linux box / EC2 `.metal`
   remains the shape for shared or production hosts.
2. ~~**Custom image adoption**~~ Resolved by dropping the server-side
   default image: every environment names its `kernel`/`rootfs` explicitly
   (no artifact hosting needed — the CLI uploads local files), so adopting
   the custom `microvm-init/` image is just pointing a config at its
   artifacts. Ticket work still needs that image (Claude Code in the guest).
3. **Auth** — when the server leaves localhost, simplest viable option is a static
   bearer token; revisit before multi-user.
4. ~~**Guest agent**~~ Resolved: `kata-agent` ships in microvm-init images
   (vsock exec endpoint, supervised by OpenRC) and backs `kata exec`; the
   orchestrator drives the same endpoint for agent prompting. SSH remains
   the human-access path.
