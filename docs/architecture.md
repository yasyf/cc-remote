# Independent agent environments

An Orca workspace can use a small remote environment for editing code, then select
a different profile when its task needs a complete platform. The repository's
setup commands belong to that profile; the environment manager supplies the
host, checkout, tools, and lifecycle.

cc-remote implements this separation with Boat, Sprites, and Namespace backends,
image, payload, and tool preparation, workspace lifecycle, and an Orca
adapter. The [workspace guide](orca-workspaces.md) describes the client setup.
The Orca composer flow and live personal-tailnet enrollment still need live
verification; startup timings for this implementation have not been measured.

## Separate the client from the host

A frontend translates a client's workspace request into a core request. A
backend performs the provider operations. The core coordinates the lifecycle
between them.

```mermaid
flowchart LR
    Orca[Orca frontend] --> Core[cc-remote core]
    Config[Repository and tool configuration] --> Core
    Core --> Boat[Boat backend]
    Core --> Sprites[Sprites backend]
    Core --> Namespace[Namespace backend]
    Boat --> AgentHost[Assigned agent environment]
    Sprites --> AgentHost
    Namespace --> AgentHost
```

Orca is the current frontend. Boat, Sprites, and Namespace are the current backends.
Claude Code and Codex run inside an assigned environment; their choice does not
change the provider lifecycle.

| Layer | Responsibility |
| --- | --- |
| Core | Lifecycle, checkout, tool readiness, identity, and ownership |
| Backend | Provider creation, execution, transport, wake, suspension or idle behavior, and deletion |
| Frontend | Client request mapping, result rendering, workspace registration, and client lifecycle events |
| Configuration | Repository settings, tool inventory, provider choices, and optional setup commands |

Client environment variables and result schemas belong to the frontend. Provider
commands and image choices belong to the backend. The core receives explicit
configuration and has no dependency on a particular repository or its build
infrastructure.

## Prepare tools and checkout

The lean profile selects Boat over SSH by default (from a baked saved snapshot
named `cc-remote-<profile>-<inventory hash>`), with Sprites and Namespace also
supported, and fetches a shallow checkout of the requested ref. Project
dependency installation and platform startup are task-specific actions. A
profile can supply those commands when needed, including a full-stack Boat or
Namespace environment.

On Boat, long-lived services (`tailscaled`, `cc-remote-orca`, memory limits via a
`user.slice.d` drop-in, and non-API step runners) run as enabled `systemd` units
so they come back after a stop and resume. `cc-remote step` uses Boat's native
detached-command API (`Detacher`) and extends the sandbox's wall-clock TTL
before launch; SSH access and tunnels fetch fresh host keys and endpoints from
`/sshkey` on every call because a resume can land on a different host. Boat
workspace and warm-pool spare creates pass `ANTHROPIC_API_KEY` and
`OPENAI_API_KEY` from `orca.keys` in the sandbox's create `env` while keeping
`noEnv: true` so account secrets stay out; snapshot builder sandboxes created
by `images build` (`CreateFresh`) receive no `env` and carry no credentials.
`cc-remote prompt` wraps `POST /sandboxes/{id}/prompt` and streams
`/events/stream` from the sandbox's native agent server using those keys.

Each create request provisions a fresh provider machine named for the workspace.
The selected image or [machine payload](tool-inventory.md#machine-payloads) can
supply tools; cc-remote reconciles them with the inventory and materializes the
requested checkout at the pinned source commit. The default payload source is a
local file selected by `path` and `sha256`, owned by the current user with no
group or other permissions. The opt-in direct source uses `url_command`,
`sha256`, and `size` to supply a private HTTPS URL and pin the image's digest and
byte count. Both sources require an in-place machine with `sprite-env` and cannot
be combined with `image`.

For a direct source, create acquires the URL after the name and tailnet checks
and the workspace record's save, while the provider creates the machine. The
payload and packages archive URLs are acquired side by side. A failed URL
command fails create once the machine exists and destroys it, the same as a
failed provision; a failed machine create cancels the URL commands. The URL
stays in memory and reaches the machine only on the remote fetch command's stdin
as a curl configuration. It never appears in process arguments or environment,
logs, state, result JSON, or errors.

The mount lane fetches the direct payload while the checkout lane runs. The
download writes the file and computes its SHA-256 in one pass; matching size
and digest admit it as `<sha256>.sqfs.admitted` under the store lock. The
payload phase renames it to `<sha256>.sqfs` and mounts it without a second hash.

For the default `path` source, create sends the local file through the provider's
exec stdin. The Sprite writes and hashes it in one pass, then admits it as
`<sha256>.sqfs.admitted` under the same store lock after the digest matches.
The payload phase renames and mounts it without a second hash.

Both sources use `mktemp` to create a staging file with mode `0600`, named
`<sha256>.sqfs.<8 random chars>.partial` in the store for each invocation. A
canceled transfer that is still running cannot overwrite another transfer's
bytes. Their `EXIT` traps remove staging files on failure. The payload phase
never reads `.partial` files; it accepts admitted files or hashes a cached
`<sha256>.sqfs` before mounting, and fails if neither exists.

Both sources check any existing mount's loop device against its SHA-256 and check
the manifest against the tools fingerprint, home directory, architecture, and OS
version before exposing the mounted trees. Any missing required tree fails
creation.
Artifact directories and pinned marketplaces use links into the read-only mount;
plugin caches and configuration use writable copies. Before installing plugins
on create or resume with a payload, cc-remote merges the payload's `enabledPlugins`
into existing Claude settings, preserving every other user setting.
The `cc-remote-payload`
service checks stored payloads, or the loop devices behind existing mounts,
against their digests and remounts the files at boot, before dependent inventory
services. With `apt.payload`, it skips the loop-device check for a mount that
the payload phase admitted during the current boot.

A provider whose home sits on a slower disk than one attached to the machine
names that disk as its `LocalDisk` trait. On Sprites the home and every other
path under the root filesystem are on `nbd0`, a network disk, and `/tmp` is the
local `vdb`. The provider's own storage also lives on that local disk and needs
room there, so the provider names that need as its `LocalDiskReserve` trait. On
Sprites it is 6.5 GiB: the block device daemon behind `nbd0` keeps a cache of up
to 5 GiB on `vdb`, holds every `nbd0` write once `vdb` has less than 512 MiB
free for 90 seconds, then fails it, and the platform then remounts the root
filesystem and restarts every process; the last gigabyte covers its database,
logs and checkpoint state. Before anything else runs, create makes a sparse ext4
volume file on the local disk as large as the disk's usable space less that
reserve, and mounts it over the disk's mount point with `discard`, so a deleted
file returns its space to the disk. Every file written under `/tmp` lands in the
volume, and a full volume fails that write with `ENOSPC` while the root
filesystem keeps working. Create then copies the home into the volume, binds the
copy over the home, and links `/var/lib/cc-remote`, which holds the payload and
packages archives, to the volume. The copy leaves out each path the provider
names as its `LocalDiskSkip` trait. On Sprites that is every agent CLI the
Sprite image installs in the home except Gemini's. The payload's Claude Code
and Codex replace the image's own installs, and no lane runs Cursor's agent,
Copilot, Antigravity, Muse, Grok or Pi. They took 2.5 GiB of a
12 GiB volume. Gemini's CLI stays, since `orca.keys.gemini` hands workers a key
for it. Every install, checkout, cache and database
then lands there at its usual path, with no tool configured for it.
The `cc-remote-local-disk` service mounts the volume and binds the copy again after every boot, and a resume or reuse does both itself before it reads the tools, since a suspend stops that service. When the volume is neither mounted nor on the disk, it fails rather than bind the home onto the bare disk. A bind
keeps the home's path canonical, which `capt-hookd` and the payload's manifest
require and a symlink would not. A home is bound only on a machine created this
way: moving a used one in place would split the databases its daemons hold open.

A provider whose machine shares its memory with the daemon behind its disk names
a cap for its own container as its `MemoryMax` trait and a lower throttle level
as `MemoryHigh`. On Sprites they are 8 GiB and 7.5 GiB, the container size the
platform itself applies after it restarts a container. Until such a restart a
Sprite's container has no limit, and waking a suspended one lifts the limit its
idle step set, so a build could take all 16 GB and starve the block device
daemon behind `nbd0`. Its writes then time out, `nbd0` returns I/O errors, and
the platform restarts every process. Right after the local disk move, create
writes both values to the container's own cgroup, `/sys/fs/cgroup`, and creates
the `cc-remote-memory` service, which writes them again at every boot. A resume
or reuse writes them and creates that service again, since a suspend stops it,
and a machine created before the limit existed gets it there too. The platform's
idle step caps and releases the parent cgroup, so the container's own values
stay. A workload past the throttle level is slowed inside the container while
the daemon keeps its memory. The throttle level is what keeps the machine up: on
a scratch Sprite a 10 GiB allocation crawled at 7.5 GiB for five minutes and the
machine kept running, and the same allocation under the cap alone restarted it.
The provider also names `GoBuildJobs`, `CargoBuildJobs` and `GoMemoryLimit`, 3,
2 and 1.5 GiB on Sprites, which the Orca runtime exports as `GOFLAGS=-p=3`,
`CARGO_BUILD_JOBS=2` and `GOMEMLIMIT` to every lane, so a Go build or test runs
three jobs at a time, a cargo build two, the C and C++ its build scripts compile
included, and each Go process collects its garbage before it passes 1.5 GiB. A
cold `go build ./...` of this repository took 28.3 s at `-p=2` and 23.9 s at
`-p=3` on a pool Sprite, with no `memory.high` events. A cargo build of bundled
DuckDB ran each `cc1plus` at 0.4 to 1.4 GB, and as many at once as the Sprite had
CPUs held three Sprites at the 7.5 GiB throttle until ssh stopped answering.

Go's module cache and mise's data directory are the exceptions to the
volume on a Sprite. The tool install points `GOMODCACHE` at
`/var/lib/cc-remote/cache/go-mod` with `go env -w`, and links `~/.local/share/mise` to `/var/lib/cc-remote/cache/mise`, since `/var/lib/cc-remote/cache`
is on the root filesystem (and is preserved by Boat saved snapshots, unlike `/var/tmp`). A machine whose home already has a mise data
directory keeps it. A bare `mise install` in a repository pinning 43 tools
wrote 3.9 GiB there; the volume took 328 MiB, mise's npm cache in
`~/.cache/aube`. The volume holds the home, `/tmp`, and
every log and state file the Orca runtime writes, so a full volume stops the
runtime. On a pool Sprite the volume is 12 GiB and the module cache alone had
grown to 2.6 GiB, while the root filesystem had 90 GiB free. The build cache and
temporary build directory stay on the volume, at `~/.cache/go-build` and
`~/.cache/go-tmp`: the root filesystem's writable layer is a network block
device whose writes average about 200 ms, and heavy build writes there time it
out and wedge the machine. The Orca runtime's launcher checks the volume every
minute; under 3 GiB free it removes cargo's `target/*/incremental` directories
first and runs `go clean -cache` only if the volume is still under 3 GiB.  Elsewhere Go keeps
its caches in the home, and the install moves a cache that sits outside it to
`$HOME/.cache/go-mod` or `$HOME/.cache/go-build`.

Startup then runs `provision.sh prerequisites` on machines provisioned in place,
and these lanes concurrently:

| Lane | Order |
| --- | --- |
| Mount | Stream or fetch the payload when one is configured, admit it, and mount it. |
| Prefetch | Once the mount succeeds, read the mounted image once, sequentially in 32 MiB blocks, so the page cache holds it before the tools, configuration, tailnet enrollment, and the Orca runtime page code in from the squashfs. Nothing waits for it until create joins every lane before publishing, and a failed read fails the create like any other lane. |
| Packages | Run the remaining `apt-get` work and verify Debian artifacts on machines provisioned in place. With `apt.payload`, stream or fetch the pinned resident packages archive through the same admission as the payload, extract it once its sha256 matches, and install its captured packages offline without waiting for the mount, with the captured `libeatmydata.so` preloaded so dpkg skips its syncs and with man-db's `auto-update` flag set aside so its trigger skips updating the manual-page index. |
| Checkout | Check out the pinned source commit, then run nonempty profile preparation after package and tool installation succeed. |
| Tools | Wait for the mount, provision system tools in place, install user tools and plugins, then wait for the packages lane before configuring and enrolling in the tailnet. The mount fails when the payload's manifest names a packages archive other than the pinned one. |

Checkout overlaps installation; profile preparation and configuration start only
after both installs succeed. Create publishes the
[readiness stamp](tool-inventory.md#fingerprints-and-readiness) only after every
lane succeeds, then connects. Installation clears the stamp; the separate
`publish` phase writes it. Resume uses the stamp to check for changed tools,
images, or payloads. When a changed stamp requires reinstallation from a direct
source, resume runs the URL command again immediately before the reinstall.

| Part of the lean profile | Task-specific setup |
| --- | --- |
| Agent tools and plugins from the inventory | Repository dependency installation |
| Shallow checkout at the requested commit | Code generation and test workloads |
| SSH transport and client connection | Platform services and orchestration |

Installing an agent CLI prepares tools. A profile
that installs the repository's packages performs additional setup, even when the
repository is small. Calling both actions “bootstrap” obscures their different
costs and lifetimes.

## Give each environment its own identity

Images contain tool payloads, with no authenticated agent session, tailnet state,
or retained checkout credential. Each fresh workspace has its own host identity
and joins the configured tailnet.

`cc-remote payload build` installs the full inventory on a fresh build Sprite,
including private marketplaces. Its GitHub token reaches only the install phase's
stdin. Packing uses an explicit allowlist of installed tool trees and metadata;
owner sessions, credentials, plugin data, and SSH/tailnet state stay outside the
payload. The build streams the private file back, destroys the build Sprite, and
confirms its absence. It creates no workspace owner record or tailnet enrollment.

Cleanup uses the exact provider resource and recorded tailnet node. A retry
distinguishes a node it enrolled from one it reattached. A failed retry preserves
the existing node, and the resource lock covers reattachment, result delivery,
and any enrollment cleanup.

State belongs to `cc-remote` and records one workspace owner for each machine.
Create rejects a name that already has a workspace record; resume reconnects the
recorded workspace. Cleanup checks the provider's workspace ownership label
before deleting the machine. Agent environments use their own images,
independent of build infrastructure.

A config may name an `overflow` provider. When the default provider refuses a
`pool claim` create because its start window is full, claim creates the
workspace on the overflow provider instead, starts no warm pool fill there, and
returns both refusals if that create fails too, after removing what it left.
Any other refusal fails as before, and leaving `overflow` out turns it off. A
command given a workspace name or machine ID without `--provider` acts on the
provider that recorded it, so steps, suspend, resume, and destroy reach an
overflow workspace after `overflow` is removed. Without `--provider`, `status`
lists the workspaces of every provider the config lists. To turn overflow off,
remove `overflow` but keep that provider under `providers` until `status` lists
none of its workspaces.

## Measure the complete startup path

Fresh provider creation, tool readiness, checkout readiness, SSH readiness, and
client registration are separate timestamps. Measure resume separately. A
completed test workload measures useful work after startup.

An SSH connection does not establish that the tools and checkout are ready.
Keeping those results separate makes the cost of each layer visible and prevents
installation or test time from being reported as provider startup.
