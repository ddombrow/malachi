# Commands in a microVM

All six stages are built. `-sandbox vm` (or `"sandbox": {"vm": true}`)
runs shell commands and background jobs in an Apple `container` VM of the
session's own (`sandbox/vm.go`, `sandbox/vm_darwin.go`, `coding/vm.go`).
The session works on an APFS clone of the project that the VM sees at the
project's path, with file tools mapped onto it, synced both ways when a run
starts and settles, and held changes settled with `/apply`, `/discard` and
`/review` (`coding/workspace.go`). Commits travel too, by fast-forward,
without git ever running in the clone on the host
(`coding/workspace_git.go`). The VM has no network; its way out is a
proxy in malachi (`egress/`, `coding/egress.go`), reached through a helper
in the VM (`cmd/malachi-vmnet`) over `container exec`'s standard input and
output. Build folders and the VM's home are volumes kept for the project
and image, and `vmSetup` makes an image once, by `container commit`
(`coding/vm_volumes.go`).

On Linux the same VM runs on libkrun (`sandbox/vm_linux.go`,
`sandbox/krun_linux.go`), loaded at run time with purego, so malachi still
builds without cgo. libkrun takes over the process that starts a VM, so
each VM is malachi started again as its VMM, and each command is malachi
started again as a client that sends it over a Unix socket to the VM's
vsock. The guest's init is `cmd/malachi-vmagent`, put into the root from
memory along with its configuration: it lays a tmpfs overlay on the
image's root (shared read-only by virtio-fs), mounts the shares and
volumes, chroots, and serves commands on vsock port 1000 and the way out on
port 1001 (`sandbox/vmproto`). Images are pulled with go-containerregistry
and unpacked by malachi; volumes are sparse ext4 images; `vmSetup` runs on
a copy of the image in a user namespace, so files it gives root are the
user's on the host, with libkrun's own network (TSI).

This plan runs commands in a lightweight virtual machine, one for each
session, and brings their changes back to the project through a
checked step. The Seatbelt and Landlock sandboxes stay as the fallback.

## Why

The current sandboxes confine a command and everything it starts: a nested
`malachi -no-sandbox` runs under its parent's policy and gains nothing. Two
problems are left.

- **The boundary is fragile.** Seatbelt is deprecated and does not nest. On
  Linux, Landlock rules have to be carved around hidden paths. macOS has no
  private loopback. Each of these has needed its own workaround.
- **The project is written live.** A command can write files that run later,
  as you and unconfined: git hooks and configuration, `.envrc`, editor tasks
  (`.vscode/`, `.zed/`), `Makefile`, package scripts, `.mcp.json`.
  `gitwatch.go` reports changes to what git runs, after they happen; nothing
  covers the rest.

A VM fixes the first problem with a kernel boundary. The second needs a VM
plus a step that decides what comes back to the project. That step is most
of this plan.

## What was measured

On Apple `container` 1.7.1, macOS 26.6.2, Apple silicon (2026-12-18):

| | Result |
|---|---|
| `container run --rm alpine true`, warm | about 0.6 s |
| `container exec` into a running container | about 60 ms |
| APFS clone (`cp -c`) of this repository, 425 files | 0.05 s |
| `go test ./...`: host / container, cold / warm build cache | 20.1 s / 26.9 s / 19.9 s |

Network, on a host-only network (`container network create --internal`):

- a host listener bound to the bridge address (`192.168.128.1`): reachable
- a host listener bound to `127.0.0.1`: not reachable
- the internet by address, DNS, the default container network: not reachable

Each container is its own VM with its own kernel and loopback. Nothing from
the host is mounted unless asked for.

## Design

### One VM for each session

The VM starts with the session and stops with it. `bash` runs each command
with `container exec`; background jobs and terminal commands use `exec -t`.
A new runner beside `runner_darwin.go` and `runner_linux.go` fits the
existing seam: `sandbox.Command` returns an `*exec.Cmd`, and for this backend
it is one that runs `container exec`.

### The project is an APFS clone, at the same path

When the session starts, malachi clones the project with `cp -c` into the
session's folder under malachi's home. The clone is mounted read-write into
the VM **at the project's own path**: if malachi starts in
`/Users/you/src/foo`, the VM sees the clone at `/Users/you/src/foo`. Paths in
command output, errors, session files and the model's context then match the
host, and nothing translates them.

File tools (`read`, `write`, `edit`, `grep`) run on the host against the
clone, with today's policy checks. Only commands run in the VM. Both work on
the clone.

Ignored build folders (`node_modules`, `.venv`, `target` and the like) are
not cloned: the host's copies hold macOS binaries that would not run in the
Linux guest. Each becomes a volume for the project that lives only in the VM,
persists between sessions and never comes back.

When the session starts, malachi also records what the clone holds (a
manifest of each file's size and hash, or a second clone). The sync below
compares against that record.

### Changes come back when a run settles

When a run settles, malachi compares three versions of each file: the
record, the clone and the real project.

- Changed in the clone and not in the project: copied to the project.
- Changed in both: a conflict, shown as a diff and never overwritten.
- Deleted in the clone: deleted in the project, by the same rule.
- A risky path, whatever happened to it, always waits for you: `.envrc`,
  `Makefile`, `.vscode/`, `.zed/`, `.mcp.json`, CI configuration, package
  manifests' script sections. The list is the user's to extend in settings.

Changes that can come back do, even when others wait. What waits is reported
as a session event, like `GitHooksChangedEvent`, that every frontend shows
and answers. The rule belongs to `coding.Session`, so `rpc` and `acp` get it
too.

Before each run, the same comparison goes the other way: what you changed in
the project since the last sync is applied to the clone, so the VM sees your
edits in Zed. An edit you make while a command is running is not seen until
the next run. That is the price of a step between the VM and the project.

### Git comes back by fetch

The clone has its own `.git`, so the model can commit, branch and read the
log as now. Its commits reach the real repository by `git fetch` from the
clone, which brings over commits and refs and nothing else. Hooks and
configuration written into the clone's `.git` are never copied, and the hook
escape is gone instead of being reported after the fact.

`.git` is excluded from the file sync. In a directory that is not a git
repository there is nothing to fetch, and the file sync alone applies.

### Review

By default, changes come back automatically, as above. With review on,
nothing comes back until you approve a diff. Review is set in settings or by
flag, and switched for one session with `/review`. Like the sandbox policy,
the model cannot change it: it decides what leaves the VM.

### Network

The VM has no network (`--network none`). Its one way out is a proxy malachi
runs on the host. A host-only network was the first idea, but anything on
the Mac listening on all interfaces is reachable from one, and closing that
takes a `pf` rule, so root. Instead a static helper in the VM listens on
`127.0.0.1:3128` and multiplexes connections (yamux) over the standard
input and output of a `container exec`, which measured about 400 MB/s. It
runs as nobody, so commands cannot stop it.

The proxy applies the network toggle at once, the `sandbox.fetchHosts`
allowlist (with presets), ports 80 and 443, and public addresses only,
checked after DNS. It adds credentials itself, scoped to methods (GET and
HEAD by default) and path prefixes, so a command can make an authenticated
call without the key being anywhere in the VM. For that it reads the
requests to those hosts only, with a certificate from a per-session
authority the VM trusts; other HTTPS passes through as a tunnel.

## Open questions

- **Never use `container`'s `[machine]` mode.** It is set here with
  `homeMount = "rw"`; separate containers with explicit mounts are what this
  plan assumes.
- **The default kernel** is Kata's 6.18 debug build. Pick and pin one.
- **Images** are pulled for `linux/arm64` only. A project's toolchains are
  a base image plus setup commands (`vmSetup`, `vmProjects`), run once and
  committed; setup runs with the network, outside the proxy, as the user
  wrote it. A project file cannot name them: the model writes those.
- **Volumes attach to one VM at a time.** A second session on a project
  gets empty folders instead. Sharing would need a file server in front of
  the volume, or one VM per project that sessions share.
- **Running as root in the guest.** Tests that expect permission errors
  passed as root and so failed. Commands should run as an ordinary user
  matching the host's uid.
- **Large repositories.** Cloning costs about one metadata operation per file.
  Measure on a repository with 100 000 files before relying on it.
- **macOS-only work.** `xcodebuild`, `swift build` for Apple platforms and
  Metal need macOS. Those projects stay on Seatbelt; how a session picks a
  backend (setting, flag, per project) is to be decided.

## Linux

libkrun won over Firecracker and Cloud Hypervisor. It has virtio-fs built
in, so the clone is mounted as on macOS and the design carries over
unchanged; it needs no separate binaries; and loading it with purego keeps
malachi free of cgo. Firecracker has no virtio-fs. Cloud Hypervisor needs
`virtiofsd` beside it.

Open on Linux:

- **Packaging.** libkrun and libkrunfw are packaged by some distributions
  only (Fedora, Arch; not Debian or Ubuntu). Shipping them with malachi
  would end that, at the cost of a large download (libkrunfw holds the
  kernel).
- **The kernel** is libkrunfw's, whatever version is installed.
- **Clones** are full copies on file systems without reflinks (ext4).

## Stages

1. **Runner.** A `container` backend behind a flag: session VM, commands by
   `container exec`, project mounted directly (no clone yet). Shows that
   commands, background jobs and terminals work.
2. **Clone and sync back.** Clone, record, sync when a run settles, sync in
   before each run, risky paths and conflicts held as events, git by fetch.
3. **`/review`** and its setting.
4. **Network proxy**, with credentials added on the host.
5. **Build-folder volumes and images.**
6. **Linux backend.**
