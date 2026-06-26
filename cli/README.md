# kata CLI

The `kata` command-line client. A native Go binary that runs anywhere (macOS
included) and talks to a [kata-server](../server/README.md) over HTTP.
Design: [docs/environments.md](../docs/environments.md).

The Go module lives at the repo root and also contains the server; this
directory builds to an independent binary.

## Build

Requires Go 1.25+. From the repo root:

```sh
go build -o kata ./
```

Optionally put it on your PATH:

```sh
install kata /usr/local/bin/kata
```

Cross-compiling (e.g. building on macOS for a Linux box):
`GOOS=linux GOARCH=amd64 go build -o kata ./cli`

## Use

Point the CLI at a running server (see [../server/README.md](../server/README.md)
for how to run one):

```sh
export KATA_SERVER=http://<linux-host>:7373   # omit if local; defaults to localhost:7373
```

Write an environment config (same as claude-dev-environment.example.json):

```json
{
  "name": "dev",
  "cpus": 2,
  "memory": "1024M",
  "disk": "2048M",
  "kernel": "../microvm-init/out/aarch64/vmlinux",
  "rootfs": "../microvm-init/out/aarch64/rootfs.ext4"
}
```

`name`, `kernel`, and `rootfs` are required; the sizing keys are optional:
`cpus` (2), `memory` (`"2048M"`), and `disk` (`"2048M"`, increase-only — at
least the rootfs image's size).

`kernel` and `rootfs` pick the guest image per environment (there is no
server-side default — every environment names its image). Each is an
HTTP(S) URL (fetched and cached by the server) or a file on **this**
machine — absolute, `~`-relative, or relative to the config file's
directory. Local files are uploaded once: the CLI content-addresses them and
skips the transfer when the server already has the bytes. The kernel is an
uncompressed `vmlinux` matching the server's architecture; the rootfs is an
ext4 or squashfs image (squashfs is converted server-side) — exactly what
[`microvm-init/`](../microvm-init/README.md) builds.

Create an instance (the second argument is the instance name, unique per
server; each invocation creates a new microVM):

```sh
kata create-environment claude-dev-environment.example.json demo-1
```

The CLI waits for boot, then prints SSH instructions. Access uses the keypair
named by `--ssh-key` (default `~/.ssh/kata_ed25519`, generated on first run;
a custom `--ssh-key` must already exist):

```sh
kata create-environment --ssh-key ~/.ssh/id_ed25519 demo.json demo-2   # use your own key
ssh -i ~/.ssh/kata_ed25519 root@<instance-ip>
```

When `KATA_SERVER` points at a remote machine, the printed command jumps
through it (`ssh -J <kata-host> root@<instance-ip>`) — instance IPs are
private to the server's host.

Expose TCP ports on the instance's IP (inbound is otherwise denied except
SSH; ports keep their numbers — the IP you SSH to is the IP you curl):

```sh
kata expose demo-1 3000 8080
curl http://<instance-ip>:8080      # from any client routed to the guest subnet
```

See [Reaching instances](../server/README.md#reaching-instances) for how
clients get routed to the subnet.

Run commands inside an instance through the guest agent — vsock, not SSH,
so it works regardless of network topology (the guest image must bundle
`kata-agent`; [microvm-init](../microvm-init/README.md) builds do).
Everything after `--` is exec'd as-is (no shell), stdout/stderr are
relayed, and the command's exit code becomes kata's:

```sh
kata exec dev-1 -- claude --version
```

To pass a secret, forward it as an environment variable **by name** with
`--env`: the value is read from kata's own environment and lands only in
the exec'd process's environment in the guest — never on a command line
(yours or the guest's), never in shell history, never on the guest's disk:

```sh
ANTHROPIC_API_KEY=$(op read op://dev/anthropic/api-key) \
  kata exec --env ANTHROPIC_API_KEY dev-1 -- claude -p "summarize this repo"
```

(Source the value however you like — a secret manager as above, or an
`export` already in your shell. `--env NAME=value` is rejected on purpose:
values on the command line leak into shell history and process listings.)

Programs read injected variables natively (claude finds
`ANTHROPIC_API_KEY` like anywhere else). But there is no shell in the exec
path — the command is argv, exec'd directly — so when *testing* with
`$VAR` syntax, single-quote it through a guest shell, or your local shell
expands it first (to empty) and the guest just runs `echo`:

```sh
HI=hello kata exec --env HI dev-1 -- echo $HI            # wrong: prints nothing
HI=hello kata exec --env HI dev-1 -- sh -c 'echo $HI'    # right: prints hello
```

`--env-file <path>` injects a file of KEY=VALUE lines, `--timeout 10m`
kills the command if it runs long (exit code 124). Flags go before the
instance name.

Add `-i` to stream stdin live (bidirectional), `-t` for a pseudo-terminal
in the guest — together they make interactive TUIs work, resize and all:

```sh
ANTHROPIC_API_KEY=$(op read op://dev/anthropic/api-key) \
  kata exec -it --env ANTHROPIC_API_KEY dev-1 -- claude     # full interactive claude

printf 'hello\nworld\n' | kata exec -i dev-1 -- wc -l       # pipe through the guest

kata exec -i --env ANTHROPIC_API_KEY dev-1 -- \
  claude -p --input-format stream-json --output-format stream-json
                                       # drive claude programmatically over stdin/stdout
```

Closing the session (or the connection dropping) kills the remote command —
nothing keeps running unattended in the sandbox.

List instances (a table grouped by environment; `--environment` filters to
one):

```sh
kata list
kata list --environment demo
```

Destroy instances by name, or a whole environment's worth with
`--environment` — the microVM stops, its IP/ports/disk are released, and
the name becomes reusable. Instances still `creating`/`booting` are
rejected until they settle:

```sh
kata destroy demo-1 demo-2
kata destroy --environment demo
```

Add `--json` to any command for machine-readable output.

## Development

From the repo root:

```sh
go test ./cli/...
go vet ./cli/...
```

The server wire types are duplicated in `internal/apitypes` (the CLI and
server share one Go module but no code — the contract is duplicated across
the boundary on purpose). The JSON shapes in
[docs/environments.md](../docs/environments.md) §5 are the contract's source
of truth — keep `internal/apitypes` in sync with it and with
`server/apitypes`.
