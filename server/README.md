# kata-server

The Kata core application: accepts REST requests (from the
[CLI](../cli/README.md) today, the ticket orchestrator later) and
orchestrates Firecracker microVM instances.
Design: [docs/environments.md](../docs/environments.md).

The Go module lives at the repo root and also contains the CLI; this
directory builds to an independent binary (`go build ./server` from the
root).

## Requirements

Runs as a **root process on a Linux host with KVM** (`/dev/kvm`): a Linux
box, an EC2 `.metal` instance, or a cloud VM with nested virtualization. On
an Apple Silicon Mac (M3+, macOS 15+), a Colima VM stands in for the Linux
host — that's the local dev setup below.

Besides the `kata-server` binary itself, the host needs the pinned
`firecracker`/`jailer` release binaries (v1.12.0) and the tools the server
shells out to: `nft` (NAT), `unsquashfs`/`mkfs.ext4` (image conversion),
`mount` (config injection). The deploy script installs all of this.

## Run on macOS (Colima)

Docker Desktop's VM has no `/dev/kvm` and never will, but Apple silicon
**M3+ on macOS 15+** supports nested virtualization, and
[Colima](https://github.com/abiosoft/colima)'s `vz` backend exposes it.
One-time setup:

```sh
brew install colima
colima start --vm-type vz --nested-virtualization --network-address --cpus 8 --memory 24 --root-disk 100
```

(`--network-address` gives the VM a Mac-reachable IP — that's how instance
IPs are routed from the Mac.)

Then, to deploy (and after every server code change):

```sh
./build-and-start-server.sh
```

The script cross-compiles `kata-server`, installs it into the Colima VM as
the `kata-server` systemd service (plus, on first run, firecracker/jailer
and the host tools), restarts it, and waits until the API answers. The
server survives `colima restart` — systemd brings it back up.

The CLI's default `http://localhost:7373` reaches the server (Colima
forwards the VM's listening port to the Mac). Notes:

- **An image's first use is slow**: every environment names its own
  `kernel`/`rootfs` (there is no server default), and the first create that
  uses a source fetches/uploads it and converts a squashfs to ext4. Watch
  with `colima ssh -- sudo journalctl -fu kata-server`. Images persist under
  `/var/lib/kata` in the VM, so this happens once per image.
- **Instances are in-memory only** — restarting the server kills all
  microVMs and forgets them. Intentional for dev (see design doc §5).

## Reaching instances

Each instance's IP (`10.121.0.x`) is the single address for everything:
SSH and any exposed ports live on it, with their real port numbers —
`ssh root@10.121.0.2`, `curl 10.121.0.2:8080`. Two instances exposing the
same port are just two IPs.

Inbound to a guest is **denied by default except SSH (22)**; open ports
with:

```sh
kata expose <instance-name> <port> [<port>...]
```

How clients reach the subnet:

- **The Mac (local dev)**: the deploy script routes `10.121.0.0/16` via the
  Colima VM (`sudo route add`, re-run the script if the route is lost on
  reboot) and installs a `Host 10.121.*` block in `~/.ssh/config` (jump for
  SSH, no host-key recording — instance IPs are reused across creates).
- **Other machines, SSH only**: jump through a machine that can reach the
  subnet — `ssh -J <kata-host> root@<instance-ip>`. The CLI prints this
  form automatically when `KATA_SERVER` points at a remote server.
- **Other machines, any port**: route the subnet to the kata host (static
  route / VPC route table on a Linux deployment, or a VPN subnet router
  such as Tailscale advertising `10.121.0.0/16`). The Colima VM is NAT'd
  inside the Mac, so for local dev other machines need the VPN approach.

## Run on a Linux host

The same pieces, by hand (or adapt `build-and-start-server.sh` — everything inside
its `SETUP` heredoc runs verbatim on any Debian-family host):

```sh
GOOS=linux GOARCH=amd64 go build -o kata-server ./server   # from the repo root
apt-get install nftables squashfs-tools e2fsprogs mount    # plus firecracker+jailer v1.12.0 in $PATH
sudo ./kata-server
```

Point the CLI at it with `KATA_SERVER=http://<host>:7373`.

## Configuration

Env vars (defaults in parentheses): `KATA_LISTEN` (`:7373`), `KATA_DATA_DIR`
(`/var/lib/kata`), `KATA_BRIDGE` (`kata0`), `KATA_SUBNET` (`10.121.0.1/16`),
`KATA_FIRECRACKER_BIN`, `KATA_JAILER_BIN`, `KATA_JAIL_UID`/`KATA_JAIL_GID`
(`10000`).

There is **no server-side default image**: every create request names its
guest image via the required `kernel`/`rootfs` keys in the environment
config (see the [CLI README](../cli/README.md)). URL sources are fetched
into `images/cache/`, CLI-uploaded files land content-addressed in
`images/blobs/` — both under `KATA_DATA_DIR`, persisting across server
restarts. The rootfs may be a squashfs (converted to ext4 on first use) or
a ready-made ext4 image, detected by magic bytes.

## REST API

`POST /v1/instances`, `GET /v1/instances/{id}`,
`GET /v1/instances?environment=demo`, `DELETE /v1/instances/{id}`,
`POST /v1/instances/{id}/exec`, `GET /v1/instances/{id}/exec/stream`
(WebSocket), `POST /v1/instances/{id}/ports`,
`HEAD`/`PUT /v1/images/{digest}` —
request/response shapes are in
[docs/environments.md](../docs/environments.md) §5, which is the contract's
source of truth. The Go types live in `apitypes/`, intentionally duplicated
from `cli/internal/apitypes` (one Go module, but no shared code across the
cli/server boundary) — keep both in sync with the doc.

## Development

The server only compiles for Linux (netlink + Firecracker SDK); on macOS,
cross-compile to check your work and use `./build-and-start-server.sh` to actually
run it. From the repo root:

```sh
GOOS=linux GOARCH=arm64 go build ./server/...
GOOS=linux GOARCH=arm64 go vet ./server/...
```
