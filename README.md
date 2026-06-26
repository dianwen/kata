# Kata

Sandbox dev environments on Firecracker microVMs, driven by a CLI (`kata`)
talking to a core application (`kata-server`).

The repo root is a **single Go module** (`github.com/dianwen/kata`); the CLI
and server live in separate directories and build to independent binaries:

```sh
go build -o kata ./cli                          # native binary, runs anywhere
GOOS=linux go build -o kata-server ./server     # Linux-only (netlink + Firecracker)
```

See each project's README for how to build and run it:

- **[cli/](cli/README.md)** — the `kata` CLI (native binary, runs anywhere)
- **[server/](server/README.md)** — `kata-server` (root process on a Linux/KVM host; on macOS, in a Colima VM via `server/build-and-start-server.sh`)
- **[microvm-init/](microvm-init/README.md)** — builds the guest kernel + rootfs, including the in-guest `kata-agent` behind `kata exec`
- **[docs/environments.md](docs/environments.md)** — the design doc, authoritative on
  architecture decisions and the REST wire contract
