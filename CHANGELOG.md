# Changelog

All notable changes to this project are documented here.
The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- **A config's optional `overflow` names a second provider that `cc-remote pool claim` creates on when the default provider refuses the create because its start window is full.** The claim starts no warm pool fill on that provider, and when its create fails too the claim removes what it left and returns both refusals, so a caller that holds work until the default provider's `freesAt` still reads it. Any other refusal fails as before, and leaving `overflow` out keeps today's behavior.
- **Commands given a workspace name or machine ID without `--provider`, such as `step`, `keys push`, `suspend`, `resume` and `destroy`, act on the provider that recorded it, and `step watch` follows each machine on its own provider.** Without `--provider`, `status` lists the workspaces of every provider the config lists, so an overflow workspace stays listed after `overflow` is removed until it is destroyed.
- **`cc-remote keys push --only github,aws` pushes just the named `orca.keys`, so a machine that runs one build or test gets only the keys the build reads, not every key a worker gets.**
- **Every create, resume and reuse now saves its phase times to `phases/<workspace>.log` in the state directory, with how many times Boat answered that the box was restoring during each phase.** They went only to stderr before, which a caller such as ccu drops when the start succeeds.

### Fixed
- **`cc-remote keys push` pushes every key whose command succeeds and names each one that failed under `missing` in its JSON, with why, instead of exiting 1 on the first failure.** One failing command, such as a GitHub App mint that fails for five minutes or an SSM read, kept every machine a caller launched from starting; only the agent's own Claude key still refuses the push. A missing AWS session or GitHub App token leaves the one an earlier push wrote, so a failed renewal keeps the machine on it until it expires. A push with any key missing writes the exports only to a machine that has none yet for the same keys, which `keys.env` now names on its first line, so a renewal whose `github`, `env` or other command fails leaves a running machine on its earlier exports instead of dropping that key, and never keeps exports an earlier push for other keys wrote. Callers should install a ccu that reads `missing` before this release; an older ccu treats a reply with no `expires` as never needing a renewal.
- **A Boat box still restoring is waited for until the step's own deadline (2 minutes for `memory.limit`) instead of failing the create after about 15 s.** A call with no deadline still stops after 12 retries.
- **Boat workspaces wait for hydration before `configure` starts services.** Starting services while Boat's lazyfs FUSE view was still mounted on `/home/user` left `capt-hookd`, `cc-orchestrate`, and `codex-ask` bound to sockets under the retired tree once the real home swapped in, causing `ECONNREFUSED` for later sessions. `configure` now waits on `WaitHydrated` for providers that report hydration, while Boat creates and wakes that do not configure and providers without hydration are not delayed.
- **`cc-remote destroy` of a Boat box succeeds once Boat accepts the delete, since the box is gone from Boat at that moment and only its stored data is erased later. It no longer waits on that erasure, which Boat marks `blocked` while a newer snapshot or fork still reads the data, so a destroy that removed its box no longer exits 1.**
- **A step on a Boat box rides through an error the Boat API sends mid-attach, such as `box_unresponsive` or a database pool timeout: it waits 5 s and follows again from the byte it holds, and gives up after 120 errors in a row with no new output (how long that takes varies with how fast each error arrives), so a short outage no longer ends the step with exit 1 while its command keeps running.**
- **`cc-remote pool claim <lane>` is idempotent: when a healthy workspace is already held under that exact claim name (either as a claimed warm spare or created under the lane's name), a repeated claim reuses and returns it with the same JSON output and exit 0, destroys and replaces leftovers only on clear evidence they are unusable, and keeps the box on transient reuse failures (including Sprites `exec` connect failures that never start the command).**
- **`cc-remote attach` finds a host Rex already lists, reading its label from each entry's `host` object, so a second attach to the same workspace reuses it instead of failing on `rex hosts add`.**
- **Sprite downloads read in 64 MiB ranges, since the Sprites `fs/read` endpoint now answers 502 to a larger response and every payload build failed fetching its archive.**

### Added
- **`cc-remote attach <workspace> [--via rex|orca]` opens a recorded workspace
  interactively with no worker or prompt.** Without `--via`, surface selection
  follows the calling terminal (`REX_BLOCK` -> `rex`, `ORCA_TERMINAL_HANDLE` ->
  `orca`, otherwise `rex`) and prints the surface and reason in JSON. On Rex,
  `attach` wakes the machine so its SSH fragment is fresh, registers the host
  with `rex hosts add` when missing, and opens a session labelled after the
  workspace in its checkout directory unless one already exists. On Orca,
  `attach` reports an already-paired environment as attached or reuses the
  runtime, forward, pairing, and repo setup without starting a worker.
- **Boat (`boat.dev`) machine provider, made the default in `examples/config.yaml`.**
  Provision Ubuntu 24.04 sandboxes directly over the Boat v1 HTTP API using
  `BOAT_API_KEY` or the macOS Keychain item `cc-remote-boat-api-key` (account
  `boat`). Supports saved snapshots (`--from`), `failFast` retry on 503,
  `Retry-After` handling on 429, kernel-mode Tailscale, per-call OpenSSH host-key
  pinning and tunneling via `/sshkey`, wall-clock TTL extension via `PATCH`,
  detached commands via the new `Detacher` interface, and the `systemd`
  supervisor for `tailscaled`, the Orca runtime, memory limits (`user.slice`
  drop-in), and non-API step runners.
- **`cc-remote images build --provider boat --profile <profile>`** builds a
  Boat saved snapshot on a fresh sandbox, installs the rendered inventory
  packages, tools, plugins, `cc-remote` helper, and pinned `claude` under
  `~/.local/bin`, removes `/var/lib/tailscale` and credentials (refusing to save
  if any remain), and saves `cc-remote-<profile>-<inventory hash>`. Boat creates
  refuse snapshots whose hash does not match the current inventory.
- **`cc-remote prompt <machine> [--agent claude|codex] [--model] [--effort] [--resume <conversation>] [--json] -- <prompt>`**
  sends prompts to a Boat sandbox's native agent server via `POST /prompt` and
  streams text deltas (or raw NDJSON frames with `--json`) from `/events/stream`,
  resuming from the last `cursor` on stream drops.
- **`cc-remote orca keep` extends finite-TTL workspaces.** Kept workspaces on
  providers implementing `Extender` with a configured TTL (such as Boat and
  Namespace) automatically renew through `Session.Extend` before their deadline
  expires.
- **Boat warm pool support.** `cc-remote orca pool` admits Boat workspaces
  alongside Sprites; each Boat spare is created from the snapshot and then
  stopped until claimed.
- **`cc-remote step` streams, and a dropped caller can attach again.** Step
  prints its id to stderr first, takes `--id` so a caller can choose it, and
  streams the command's output as it is written instead of replaying it once the
  command ends. `cc-remote step attach <machine> <id> --offset <bytes>` follows a
  step that already started from the bytes the caller holds, and a step with the
  id of one that already started follows it instead of starting another. A
  Sprite stays awake for as long as the command runs, through a task it renews
  every 30 minutes, so a caller that drops for longer than the idle window no
  longer lets the Sprite suspend and kill the command.
- **`cc-remote keys push <machine>` hands a machine its keys with no Orca task.**
  It captures each `orca.keys` key as a launch does and writes them to the
  machine's `/dev/shm/cc-remote`: the exports every step sources before its
  command, the AWS session and the GitHub App token. It prints the earliest
  expiry, and pushing again refreshes them, so a caller renews tokens without
  `orca keep`.
- **`cc-remote pool claim <lane>` claims a warm workspace with no Orca task.**
  It takes an unused warm workspace, or creates one under the lane's name when
  none is ready, starts a fill, and prints the workspace and its machine.

### Changed
- **Root cache directory moved from `/var/tmp/cc-remote` to `/var/lib/cc-remote/cache`.**
  Boat saved snapshots preserve `/var/lib/...` and exclude `/var/tmp`, while
  `/var/lib/cc-remote/cache` remains on the root filesystem on Sprites as well.
- **`cc-remote step --stdin` keeps the forwarded stdin off the machine's disk.**
  It is held in `/dev/shm` until the command opens it, then removed.

### Fixed
- **Boat workspace and warm-pool spare creates pass `ANTHROPIC_API_KEY` and `OPENAI_API_KEY` from `orca.keys` in `env` (with `noEnv: true`) so `cc-remote prompt` works out of the box, while `CreateFresh` sends no keys and `cc-remote prompt` tells older workspaces to recreate.**
- **Boat creates and wakes return as soon as the sandbox is ready or idle, while suspend and snapshot save wait for hydration.**
- **Boat exposes pinned `claude` and `codex` only through `~/.local/bin`, without writing or verifying `/usr/local/bin/{claude,codex}`.**
- **`cc-remote step` says when a suspend stopped its command.** Suspending a
  Sprite stops every service, the step's included, and a client that lost its
  connection for long enough let the Sprite suspend, so the command died before
  it recorded an exit status and step reported only that it "ended without an
  exit status". Step now names the suspend and tells the caller to run the step
  again.
- **A Sprite's home volume no longer stalls under memory pressure.** Its loop
  device is attached with direct I/O, so home writes skip the second page cache
  of the image file under it. Buffered, a VM short of memory left the loop
  device holding requests in flight for minutes, and every exec on the Sprite,
  `cc-remote step` included, gave no answer.
- **Each pinned plugin from a `ref` marketplace installs at its own ref.** Claude
  Code reuses one clone for every `git-subdir` plugin of a repository, so a
  Sprite payload installed `orca@skills` 0.1.85 from long-running's tag commit
  and reported `0.1.85-fd385d71b5c5`, and which commit it got changed from build
  to build. cc-remote now fetches each such plugin at its own `ref`, unpacks it
  into the marketplace checkout and points the manifest entry at that
  directory.

### Changed
- **The Orca keeper runs the newest installed cc-remote, not the pin of the
  repository that launched it.** A launch from a checkout pinned to 0.27.57 kept
  the keeper on 0.27.57 after 0.27.68 was installed globally, so its fixes never
  ran. A launch now starts the newest release among itself and every
  `cc-remote` on `PATH`, asking each for its version from the state directory so
  a version manager's shim answers with its global pin, and the keeper hands
  over to a newer one it finds every 10 minutes.
- **The Orca keeper stops dialing Sprites that cannot answer.** In the 24 hours
  before this change the keeper logged 406 failed forward dials and 528 failed
  reopens across 54 workspaces: 391 Sprites API timeouts, 284 Sprites that
  answered nothing (one workspace 149 times), and 100 API 502s and 503s. A
  timeout or API error now waits 5 seconds, doubling to 5 minutes, before the
  next dial. A forward whose Sprite is suspended or gone parks at once, and one
  whose Sprite answers nothing parks after 3 dials in a row. A parked forward
  refuses connections without dialing, logs once, and gets no key writes until
  its Sprite is seen running again after it was not.
- **`cc-remote step` forwards stdin only with `--stdin`.** It read any stdin
  that was not a terminal to its end before starting the command, so a caller
  whose stdin was an open pipe that never closed, such as a background shell,
  waited forever and started nothing. A caller that pipes input, such as a
  token, now passes `--stdin`.

### Fixed
- **A Sprite lane's cargo builds run two jobs at a time.** The Orca runtime
  exports `CARGO_BUILD_JOBS=2` on Sprites, from a new `CargoBuildJobs` trait
  beside `GoBuildJobs`. Cargo ran as many jobs as the Sprite had CPUs, and a
  build of bundled DuckDB ran each `cc1plus` at 0.4 to 1.4 GB, so three Sprites
  sat at the 7.5 GiB `memory.high` throttle until ssh stopped answering. A
  runtime already running keeps its environment until it restarts.
- **Prepare on a kept Sprite replaces a service whose definition changed, and
  starts one that stopped.** Creating a service that already exists answers
  "Service already running with that command" even when its command, arguments
  or needs differ, or when it has stopped, so a kept Sprite ran the old command
  or none. When a create finds the service, `create_sprite_service` now reads it
  back and deletes and creates it again unless its command, arguments and needs
  match and it is running or starting.
- **ssh to a suspended Sprite starts its sshd again.** Suspending a Sprite stops
  every service, sshd included, so the machine can pause. The next ssh woke it,
  but `sprite proxy` answered `failed to connect to localhost:22`, and ssh
  reported only `Connection closed by UNKNOWN port 65535`, the port it names for
  any ProxyCommand connection. `cc-remote proxy` now holds what ssh sent until
  the Sprite answers. On that error it runs `sprite-env services start sshd`
  through `sprite exec`, retries up to three times a second apart, and replays
  ssh's bytes to the new connection.

### Changed
- **Go's build cache moves back to a Sprite's home volume, and builds run three
  jobs.** A Sprite's root filesystem writes to a network block device that
  averages about 200 ms a write, and heavy build writes there time it out and
  wedge the machine. `GOCACHE` and `GOTMPDIR` now live at `~/.cache/go-build`
  and `~/.cache/go-tmp` on the local volume, while `GOMODCACHE` stays under
  `/var/tmp/cc-remote`. The Orca runtime's launcher checks the volume every minute;
  under 3 GiB free it first removes each `target/*/incremental` directory,
  which cargo rebuilds cheaply, and runs `go clean -cache` only if that left
  less than 3 GiB, so a reused machine keeps the rest of its warm `rust/target`.
  The Orca runtime exports `GOFLAGS=-p=3` and a 1.5 GiB `GOMEMLIMIT` on Sprites,
  up from `-p=2` and 2 GiB: a cold build of this repository went from 28.3 s to
  23.9 s on a pool Sprite with no `memory.high` events.

### Added
- **A worker's AWS session also lands in a shared credentials file.** Next to
  `/dev/shm/cc-remote/aws.json`, the worker's terminal and each `orca keep`
  renewal write `/dev/shm/cc-remote/aws-credentials`, holding the session as
  static key lines, and the worker exports `AWS_SHARED_CREDENTIALS_FILE`
  naming it. sccache 0.18's S3 backend refuses `credential_process` ("no
  command executor configured"), so before this a lane's sccache could not
  reach a shared cache bucket.
- **`orca prepare --resume-transcript <session-id>.jsonl` resumes a Claude
  session on a fresh machine.** A drive lane whose Sprite was lost or
  destroyed was relaunched from scratch on a new one, losing its whole
  conversation. Prepare now writes the given transcript where Claude reads it
  for the checkout before the worker starts, and the worker runs
  `claude --resume <session-id>`. The flag refuses `--existing`, `--resume`, codex,
  and a file whose name is not a session id.
- **`cc-remote orca release <lane>` destroys what an ended lane ran on.** It
  records each warm pool workspace the lane claimed as `released`, then closes
  its forward, removes its Orca environment, destroys its machine, and removes
  its workspace, task, and pool records, and does the same for the workspace
  `prepare` created under the lane's name. A launcher calls it once a lane is
  done for good; `orca stop` stays the call for a lane that may continue.
- **`orca pool fill` reaps.** Once its creates have all succeeded it destroys up to 10 `released`
  workspaces still running, and removes the pool, workspace, and task records
  whose machine the provider confirms is gone, plus lock files left for names
  with no record. Only a `released` machine is destroyed, and one a launch
  holds waits for a later fill.
- **`orca prepare --existing --resume <session-id>` resumes a Claude worker's
  own session.** A worker whose Sprite restarted under it was restarted fresh
  on its checkout and lost its conversation. With `--resume`, the continued
  worker runs `claude --resume <session-id>` from the transcript on the
  machine, the startup answers Claude's resume-from-summary prompt with the
  full session, and it takes the `bypass permissions on` status line as ready
  when the banner has scrolled away. `--resume` takes a session id and refuses
  codex and a prepare without `--existing`.
- **`orca.keys.aws` keeps a worker's AWS session fresh for as long as the
  worker runs.** An AWS session that `orca.keys.env` exports lasts as long as
  the session the launch minted, four hours for a typical role, and a worker
  waiting longer loses its AWS access until it is relaunched. When the config
  names a command for `aws`, such as
  `[aws, configure, export-credentials, --profile, <name>, --format, process]`,
  cc-remote checks it prints process credentials with an `Expiration`, sends
  them down the key pipe as one line, and the worker's terminal writes them to
  `/dev/shm/cc-remote/aws.json` and points `AWS_CONFIG_FILE` at a profile that
  reads that file through `credential_process`. `cc-remote orca keep` runs the
  command again once the session it last sent has under an hour left and writes
  the new one into every kept worker's file, so the AWS CLI and SDKs on the
  worker pick it up when the one they hold expires. Leaving it unconfigured
  changes nothing.
- **`orca prepare --existing` continues a workspace whose Orca task is
  recorded.** A lane that died with commits or uncommitted changes on its
  Sprite could only be relaunched onto a fresh warm Sprite, which holds none of
  them, because `--existing` refused any recorded task and any earlier runtime
  state, and the brief copy refused the task directory the first brief left.
  `--existing` now continues such a workspace: it closes the earlier task's
  forward, removes its Orca environment, restarts the `cc-remote-orca` service,
  which ends any worker the earlier task left running, and starts the new
  worker on the same checkout, replacing the task record and the brief. A
  workspace with no task record still gets a first worker and still refuses
  earlier runtime state, and a machine whose runtime is not a sprite-env
  service is refused.
- **`orca.keys.github_app` moves a worker's GitHub reads onto a GitHub App.**
  A worker's ccx read GitHub on `GH_TOKEN`, the launcher's own token, outside
  ccx's cache and on the launcher's rate limit, because the worker has no app
  key to mint an installation token from. When the config names a command for
  `github_app`, such as `[ccx, vcs, auth, token, --json, owner/name]`,
  cc-remote runs it on the Mac, sends the token line down the key pipe, and
  the worker's terminal writes it to `/dev/shm/cc-remote/github-app.json` and
  exports `CCX_GITHUB_APP_TOKEN_FILE`, so ccx reads that account's
  repositories on the installation while git and gh keep writing with
  `GH_TOKEN`. `cc-remote orca keep` renews the file on every kept worker
  whenever the Mac mints a new token, and the private key never leaves the
  Mac. Leaving it unconfigured changes nothing.
- **`orca.keys.env` exports a command's `NAME=value` lines on the worker.**
  Each key command delivers one value to one fixed variable, so a credential
  that comes as several variables from one sign-in, such as an AWS session,
  had no way onto a worker. When the config names a command for `env`,
  cc-remote runs it beside the key commands, checks each line is an uppercase
  name and a value free of spaces, quotes and shell characters, refuses a name
  another key command or the launcher's git identity sets, and sends the
  assignments down the key pipe as one line, which the worker's terminal
  exports before the agent starts. Leaving it unconfigured changes nothing.
- **`orca.keys.github_login` saves the launcher's GitHub login on the worker.**
  A worker signed in only through `GH_TOKEN` had no saved login, so
  `gh config get -h github.com user` failed there, and a tool that reads the
  login that way without calling GitHub, such as a merge guard deciding
  whether you own a repository, treated every repository as someone else's.
  When the config names a command for `github_login`, cc-remote runs it beside
  the key commands, sends the one line down the same key pipe, and the
  worker's terminal saves it with `gh config set -h github.com user` before
  the agent starts. Only the login is written, never the token, and leaving it
  unconfigured changes nothing.
- **`cc-remote orca stop <lane>` stops the workspace a lane runs on.** It finds
  the workspace `prepare` created under the lane's name or the warm pool
  workspace the lane claimed, closes the task's SSH forward, and suspends the
  machine, keeping its disk and records. It refuses a warm pool workspace's own
  name, so it stops only a workspace a lane claimed.
- **`cc-remote suspend` stops a Sprite.** Sprites has no stop verb, so suspend
  stops every service on the Sprite and waits up to two minutes for it to
  pause, failing with the error when something still holds it.
- **A system `.deb` can be a dependency with no `bins`.** It links nothing, so
  an inventory can pin a backported `git` together with the matching `git-man`
  its `Depends` names.

### Changed
- **A launch no longer waits on, or fails at, the GitHub App token.** A
  launch ran `orca.keys.github_app` on the Mac before it started the worker,
  so one failed mint failed the launch, and a warm claim destroyed the Sprite
  it had already claimed and claimed another. ccx refuses every mint for five
  minutes after one fails, its own 10-second deadline killing a stalled
  private key command included, so a failure on a busy Mac failed every launch
  in those five minutes. A launch now never runs the command, and
  `cc-remote orca keep`, which already wrote each renewed token to every kept
  worker, writes the first one too, at its first pass after the launch. The
  launch only tells a worker whose config names the command to export
  `CCX_GITHUB_APP_TOKEN_FILE` naming `/dev/shm/cc-remote/github-app.json`, and
  the worker's ccx reads on `GH_TOKEN` until that file appears.
- **A blobless checkout is an opt-in profile value.** A profile's `checkout`
  stays `shallow` by default, a depth-1 clone of the requested ref.
  `checkout: blobless` opts into a clone with the whole history and no file
  contents until a checkout or diff needs them, so a rebase onto an older base
  finds its merge base. A blobless profile can keep a warm pool too.

### Security
- **Builds use Go 1.26.12.** Go 1.26.11's `net/http` carries three advisories, among them
  [GO-2026-7049](https://pkg.go.dev/vuln/GO-2026-7049), which the Sprite provider,
  the tailnet client and the AWS key store reach, and 1.26.12 fixes them. `golang.org/x/net` moves to
  v0.64.0 for [GO-2026-7052](https://pkg.go.dev/vuln/GO-2026-7052), which the payload URL server reaches.
- **Builds use Go 1.26.11.** Go 1.26.10's `net/http` carries
  [GO-2026-6859](https://pkg.go.dev/vuln/GO-2026-6859), which the Sprite and
  Namespace providers, the tailnet client and the image host all reach, and
  1.26.11 fixes it.

### Fixed
- **The launch steps left to the 30-minute ceiling get their own deadlines.**
  A `--before-worker-file` script gets 20 minutes, the worker's guest
  bootstrap its 3-minute poll plus 2, and the key directory read 2. `orca
  collect` stops after 10 minutes and `orca reconnect` after 5. In `jobs`, the
  GitHub credential store gets a minute and the configured reset 10.
- **A stuck `sprite exec` no longer holds a launch forever.** Each create
  phase, the home-volume bind, the wake, the Codex hook probe and trust grant,
  the bootstrap helper steps, the checkout checks, the Orca runtime start, and
  the brief and report transfers now run under a deadline sized to that step,
  so a payload upload whose connection stalls fails its phase. A whole
  `orca create` or `orca prepare` stops after 30 minutes, and one whose
  launcher exited stops within 5 seconds instead of lingering as an orphan
  that keeps Orca's database guard deferring every prune.
- **A new worker gets its first GitHub App token within a minute however many
  kept machines answer nothing.** `cc-remote orca keep` walked every kept task
  one after another on one 30-second loop, and each write to a machine that
  answered nothing waited out its one-minute deadline before the next task's
  turn, so eight such Sprites stretched each walk to about 18 minutes and a
  fresh worker read GitHub on `GH_TOKEN` for 4 to 25 minutes before its first
  token landed. Each kept task now gets its own 30-second tick, which checks
  its forward, counts down its release and writes its `orca.keys.github_app`
  and `orca.keys.aws` lines, while the shared pass still mints each command
  once for every task that names it. A task kept after keep starts takes its
  first tick at the next pass, and the tasks kept when keep starts spread
  their first ticks over its first 30 seconds, so a keep holding hundreds of
  tasks writes to a few machines at a time.
- **A warm pool claim destroys a spare whose block device already failed.**
  A claim read only the pool's records and the provider's labels, so a spare
  whose kernel had logged `block nbd0: Send data failed (result -11)` was
  handed to a lane, which lost its disk mid-run. After the clean checkout
  check, a claim now runs `dmesg -r` on the spare. A spare whose kernel logged
  an error-level line naming an `nbd` device fails the claim, so the lane
  destroys it and takes the next spare, as it does for any failed claim.
- **Preparing a Sprite whose services already exist succeeds.** A create of a
  service the Sprite already runs answers HTTP 409 `service already exists:
  <name>`, and the prepare failed on it, so a warm pool spare that already ran
  its services never started its builder; the `sprite-env services get` in
  front of most creates did not prevent it. The plugin
  services, `cc-remote-payload`, `cc-remote-orca`, `sshd`, `tailscaled`,
  `cc-remote-local-disk` and `cc-remote-memory` are now created without the
  get, and a 409 whose body is exactly `service already exists: <name>` counts
  as created; any other failure still fails. `cc-remote-memory` and a continued
  Orca runtime are restarted after their create, as the get used to decide.
- **A restarted Sprite's Orca runtime waits for the payload instead of failing
  on it.** The `cc-remote-orca` service starts beside `cc-remote-payload`,
  whose `--needs` orders only the start, so after a restart or a wake the
  launcher ran `xvfb-run` and the runtime before the payload holding them was
  mounted: `serve.log` filled with `xvfb-run: not found` and `exited 127`
  until the mount landed 17 to 49 seconds later, and the doubling backoff
  between those tries kept the runtime down for up to 30 seconds after it.
  Before its first start the launcher now runs
  `/opt/cc-remote/payload-mount.sh` under `sudo -n` when the machine has one,
  which waits on the mount's lock and returns at once when this boot's mount
  is done. A failed mount writes its reason to `serve.log`, and the launcher
  goes on to start the runtime as before.
- **A Claude worker's codex is signed in.** A Claude worker received the
  `openai` key only as `OPENAI_API_KEY`, which codex never reads, so on a fresh
  machine `codex login status` printed `Not logged in` and every `codex exec`
  and `codex-ask` call failed with `401 Unauthorized: Missing bearer or basic
  authentication in header` until someone ran `codex login` by hand. The
  worker's terminal now pipes that key into `codex login --with-api-key` before
  Claude starts, on every launch, so a reused machine signs in with the current
  key. A machine with no `codex` skips the sign-in.
- **A payload download whose staging write stops fails instead of hanging.**
  Each ranged fetch inherited the read end of every other range's FIFO. Once
  the staging write stopped reading, the range being copied had no reader
  left that would ever drain it, yet its writer never got `SIGPIPE`, and the
  fetch waited on it forever. A re-prepare of a Sprite sat there for more than
  30 minutes holding the machine's Orca task. Each range's `curl` and `dd`
  now close the FIFO ends of the other ranges, so the fetch exits with the
  failed download's report.
- **A machine whose project also installed a pinned plugin prepares again.**
  Claude Code installs the plugins a project's `.claude/settings.json` enables
  at project scope, so a Sprite that ran a lane in such a project lists a
  pinned plugin twice in `claude plugin list --json`. The pin check compared
  both entries to the one pinned line and failed every `orca prepare
  --existing` whose payload changed. The plugin step now reads and checks only
  the user-scope install it manages.
- **A Sprite's home volume leaves out the image's unused agent CLIs and mise's
  installs.** The copy of the home onto the 12 GiB volume carried every agent
  CLI the Sprite image installs, 2.5 GiB. Lanes run the payload's Claude Code
  and Codex, and none runs Cursor's agent, Copilot, Antigravity, Muse, Grok or
  Pi. The copy now leaves those out and keeps Gemini's CLI. On a Sprite the
  tool install also links `~/.local/share/mise` to `/var/tmp/cc-remote/mise` on
  the root filesystem, where a bare `mise install` in a repository pinning 43
  tools wrote 3.9 GiB. A machine whose home already has a mise data directory
  keeps it.
- **`cc-remote orca keep` renews each worker with the keys of the config that
  launched it.** One keep runs per state directory, and it read
  `orca.keys.github_app` and `orca.keys.aws` once, from the config of the launch
  that started it. Lanes launched from other configs got only that config's
  keys, and a key added to a config reached no worker until a newer release
  took the keep over. A keep started from a config without `orca.keys.aws`
  never renewed any worker's AWS session. Each kept task now records the config its
  `create`, `prepare` or `reconnect` named, and every pass loads that config
  again and renews the task with the commands it names. Workers whose configs
  name the same command share one run of it.
- **A launch from a newer release takes `cc-remote orca keep` over.** One keep
  runs per state directory, and a newer keep that found an older one running
  exited, so a keep started before a pin change ran the old release's code
  until no task was kept, which on a busy Mac is never: a keep from 0.27.29 ran
  for days past the 0.27.32 pin, and no worker's GitHub App token was ever
  renewed. A keep that finds another running now records itself as the
  successor, and the running keep execs a newer release's keep at its next
  pass. A keep of the same or an older release changes nothing.
- **A resume of a cold-booted Sprite waits for the payload that holds its
  tools.** A Sprite that slept boots again when a resume first reaches it, and
  it answers commands before its `cc-remote-payload` service has mounted the
  payload, so the resume's plugin configuration found no `claude` and failed.
  The resume and a warm-pool claim now run that service's mount script
  themselves right after the wake, waiting up to three minutes, and log the
  wait as the `payload.boot` phase.
- **`orca reconnect` and `resume --connection server` adopt the runtime a cold
  boot starts.** A Sprite's boot starts a new Orca runtime with a new runtime
  id. Both commands refused any runtime but the saved one, so a lane on a
  rebooted Sprite could not be reached again. Both now read the ready line of
  the runtime the machine runs, `reconnect` waiting up to two minutes for it,
  and record its id; `reconnect` still confirms the environment answers from
  it.
- **`orca keep` gives a forward's reopen two minutes.** Reopening the forward
  of a cold Sprite waits for its boot, which took about 67 seconds to its Orca
  runtime, so the one-minute deadline killed the reopen first.
- **A spare that slept in the warm pool is claimed again.** A Sprite keeps its
  home on a volume of its local disk, which a boot mounts again through a
  service. A spare left unclaimed long enough to sleep boots when the claim
  first reaches it, and the claim checked its checkout before that mount was
  back, so it found no checkout, failed with "the configured project root is
  not the top level of a git checkout", and stayed running as failed. The claim now binds the home
  first, the step a resume already runs, and checks the checkout after it. A
  spare whose home cannot be bound stays running as failed, the same as one
  whose check fails.
- **An Orca runtime that exits starts again.** The launcher ran the runtime in
  place of itself as the `cc-remote-orca` service, and a Sprite counts a service
  as running while any process it started is left. When a Sprite's home volume
  filled and the runtime died on `ENOSPC`, its session daemon and agents stayed,
  so nothing started the runtime again. The launcher now stays and runs the
  runtime in a loop, waiting 1 second before the first restart and doubling up
  to 30 seconds. Before each restart it writes the exit status to `serve.log`,
  and it names the disk and its free MiB when that disk is full. A restarted
  runtime has a new runtime id, which `reconnect` and `status` do not adopt yet.
- **Go's caches leave a Sprite's home volume.** On a Sprite the tool install
  sets `GOMODCACHE`, `GOCACHE` and `GOTMPDIR` under `/var/tmp/cc-remote` on the
  root filesystem. A growing module cache can no longer fill the 12 GiB volume
  the home, `/tmp` and the Orca runtime share. A machine keeps its home caches
  until its tool install runs again.
- **A lane's build can no longer take its Sprite down.** A Sprite's container
  had no memory limit until the platform restarted it, so a Go compile and test
  that reached 7 GB starved the block device daemon behind the root disk; its
  writes timed out, the disk returned I/O errors, and the platform restarted
  every process, which ended the lane. Create, resume and reuse now cap the
  container at 8 GiB with a throttle at 7.5 GiB, and a boot service sets both
  again after every restart, so a build past 7.5 GiB slows down in its own
  container and the disk daemon keeps its memory. Sprite lanes also build Go
  with two jobs and a 2 GiB `GOMEMLIMIT`.
- **One dead machine no longer stalls `orca keep`.** Each forward reopen gets
  one minute, and a forward whose machine still reports its storage gone 10
  minutes after its first failed reopen is released and logged once, so keep
  stops paying about 30 seconds a pass for each machine that will never answer.
- **A full local disk no longer takes a Sprite's root filesystem down.** The
  Sprite's block device daemon keeps its cache on the same 20 GB local disk as
  `/tmp`, and fails every root filesystem write once that disk has less than
  512 MiB free; the platform then remounts the root filesystem and restarts
  every process, and answers `Storage not ready` until space returns. Create
  now mounts a fixed-size volume over the local disk, sized to leave the
  provider 6.5 GiB, so a lane that fills `/tmp` or its home gets `ENOSPC` in its
  own files and the Sprite keeps running.
- **A Codex 0.167 worker gets past its folder-trust screen.** Codex 0.167
  ends that screen with `esc back` and offers "Back to Agent Command Center"
  in place of "Quit", so the startup gate matched nothing and `prepare` timed
  out with "matched no known startup state". The gate now accepts either
  footer and still enters only "1. Trust and continue".
- **A Codex 0.167 worker's hook review reaches the last row.** Codex 0.167
  lists `PreModelRequest` and `PostModelRequest` after `Interrupt` in its
  hooks browser, so the review stopped with "the hooks browser selection moved
  from PreToolUse to PostModelRequest, not its other edge". The review now
  expects those two rows, empty, at the end of the list.
- **A fresh Sprite on Codex 0.159 passes its hook review again.** Since
  0.27.25 the review expected the two model request rows from every worker, so
  a cold launch on an inventory that pins Codex 0.159.2 stopped with "the hooks
  browser selection moved from PreToolUse to Interrupt, not its other edge". A
  warm claim is pregranted and skips the review, so only cold launches failed.
  The review now expects the rows of the Codex release the inventory pins:
  `PreModelRequest` and `PostModelRequest` from 0.164.0 on, when Codex added
  them.
- **A failed warm claim no longer leaves its machine running.** A claim that
  failed before its worker started stayed `failed` with its Sprite running, and
  those Sprites filled the organization's Sprite limit. The claim now checks
  that no agent process runs on the machine, removes its Orca environment,
  suspends it, and records it `stopped`. A machine where an agent runs, one
  that does not answer the check, or one the claim never confirmed unused stays
  running.
- **A warm claim moves past a spare the provider cannot answer for.** One
  ready Sprite whose lookup answered 503 ended the whole `prepare --warm`, even
  with other spares ready. That spare now stays ready and the claim takes the
  next one. The claim fails only when no ready spare could be observed.
- **A lane whose own workspace stopped can be relaunched.** A lane that made
  its own workspace on an empty pool was refused on every relaunch, because its
  task record stayed under the lane's name. `orca stop` now records that task
  as stopped. A relaunch is admitted when the task is stopped or never started
  a worker, and it claims a warm workspace. With none ready, the refusal names
  the cause and says to wait for a pool fill.
- **A lane can be relaunched after a failed launch or a stop.**
  `prepare --warm` refused any lane that had ever claimed a pool workspace. That
  included a claim whose preparation failed before its worker's terminal
  started, and a lane that `cc-remote orca stop` had already stopped, so neither
  could be relaunched. Neither claim holds the lane now: `orca stop` records the
  claim `stopped`, and the relaunch claims the next unused workspace. A lane
  whose worker still runs is refused, and the refusal names the stop that
  frees it.
- **`cc-remote orca stop` succeeds on a Sprite whose storage is gone.** A
  Sprite the provider answers 503 `Storage not ready` for never runs again, and
  stop failed on it every time, so the supervisor kept a stop blocker open. stop
  now names the answer under `found` and exits zero, destroying nothing.
- **`cc-remote orca stop <lane>` reaches the workspace the worker runs on.** A
  lane that moved past a warm workspace that failed during launch holds two pool
  records, and stop read the older one, so it suspended the failed workspace and
  left the worker's running.
- **`cc-remote orca stop` succeeds on a lane that is already gone.** A lane
  with no Orca task record failed with "no Orca task is recorded", and a lane
  whose Sprite no longer existed failed on the suspend. A missing task record
  now only means there is no forward to close. A lane with no workspace record,
  or whose machine the provider no longer has, counts as stopped: stop removes
  its leftover records, names what it found, and exits zero. A machine that
  refuses to suspend still fails the stop.
- **Concurrent fills stop at the ready target.** A fill counted a spare
  another fill finished between its census and its locked recount as neither
  ready nor in flight, so two fills could leave one spare past
  `orca.pool.ready`. A failed create is no longer tried again under a new
  name: the next claim's fill already counts the shortfall and replaces it.
- **A burst of warm claims refills the pool in one create's time.** Every
  `prepare --warm` starts a fill, but fills used to coalesce into one that
  created workspaces one after another, so a burst ran the pool dry for
  minutes and later launches created their workspace cold. Fills now run side
  by side: each counts the workspaces other fills are still creating, reserves
  the shortfall, and creates it at once. A failed create no longer ends the
  fill, and the detached fill's output goes to `pool/fill-<key>.log` instead
  of `/dev/null`.
- **A warm claim that fails before its worker starts moves to the next
  workspace.** A spare whose helper check, Orca pairing, or checkout refresh
  failed stayed claimed as failed and ended the launch. The launch now leaves
  it failed, claims the next unused spare, and creates the lane's own workspace
  once none is left.
- **`cc-remote suspend` passes over a Sprite service that already exited.** The
  Sprites API answers 409 to stopping a service that is not running, which
  ended the suspend and every `cc-remote orca stop` on such a Sprite.
- **Go's caches stay in the home.** A Sprite's Go puts its module cache under
  `/.sprite/languages/go/workspace/pkg/mod`, outside the home volume, and that
  cache served empty files. Builds failed with `expected 'package', found
  'EOF'` and `go.sum` checksum mismatches, even after `go clean -modcache`. The
  tool install now moves a `GOMODCACHE` or `GOCACHE` outside `$HOME` to
  `$HOME/.cache/go-mod` or `$HOME/.cache/go-build` with `go env -w`. A runtime
  the Sprite image ships in `/.sprite/bin`, such as `bun`, is pinned as an
  inventory `tools` entry, since `$HOME/.local/bin` comes first on `PATH`.
- **The Codex runtime extracts outside the home, then moves into place.** On a
  Sprite the home is an overlay filesystem. Under concurrent extraction it
  reported a new inode for the runtime's `share/man/man1` directory, and GNU tar
  failed the payload build with `Directory renamed before its status could be
  extracted`. That directory holds an absolute symlink, so tar sets its status
  last. On a fresh Sprite, four concurrent extractions into the home failed 7
  times in 8, and the same runs into `/tmp`, an ext4 disk, never failed. The
  archive now extracts under the install's temporary directory, and the
  runtime directory is moved into the home.
- **A Namespace create is ready once its container answers ssh.** Create waited
  with `WaitInstanceSync` on the container, and Namespace leaves that status at
  `pulled` when it retries an image pull it cancelled at two minutes. On a 3 GiB
  image every create then failed at 300 s, though the container was running
  from 2:46. Create now waits on the instance alone, which returns as soon as it
  boots, and retries the ownership setup's first container exec until the
  container answers, within `readyTimeout`.
- **A build fails when installing the pinned `.deb` artifacts removes an
  installed package.** `provision.sh packages` lists the installed packages
  before and after the deb transaction and names every one that went missing.
  An image build had no check after the install, so a Namespace image could
  ship without `git-lfs`.
- **A fresh machine installs its pinned `.deb` artifacts with `dpkg -i`.**
  `apt-get install --no-download` on local `.deb` files fails with `Internal
  Error, Pathname to install is not absolute`, so a payload that pins a system
  `.deb` could not create a machine. The resident install's packages are
  already in place, so `dpkg` installs the pinned debs offline in one call.
- **Every system `.deb` installs in one apt transaction.** Installing them one
  at a time let apt resolve a `git-man` upgrade by removing the installed
  `git`, and with it `git-lfs`, before the pinned `git` arrived.

### Changed
- **A Namespace image carries its home in several layers.** The home used to
  be one 1.9 GiB compressed layer, 4.6 GiB unpacked. Namespace's first image
  pull ran past its two-minute cancel partway through unpacking it. The Codex
  runtime and the user tools now each get their own layer, copied from a build
  stage, so each layer unpacks while the next downloads.
- **A create reads the mounted payload into the page cache beside the tools.**
  The payload download writes its staging file with `dd oflag=direct`, so the
  2.15 GB image never enters the page cache and every read of the mounted
  squashfs goes to the Sprite's disk. About one read in ten lands on a slow
  tier. On a fresh Sprite, 400 random 128 KiB direct reads of the payload file
  had a p50 of 0.66 ms, a p90 of 709 ms, and a p99 of 1.5 s. The tool install,
  `plugins.sh configure`, tailscaled, and the Orca runtime all page code in from
  the squashfs at startup, so they stalled together. On v0.26.12 and v0.26.13
  fresh creates `tailnet.enroll` took 31.9 s and 38.3 s and `configure` took
  32.1 s and 40.0 s, against 5.0 s and 4.4 s on v0.26.11, whose buffered write
  left the image cached. Once `payload.mount` succeeds, a new
  `payload.prefetch` phase on its own `prefetch` lane reads the image once with
  `dd bs=32M of=/dev/null` beside the tools lane, and the create joins it with
  the other lanes before publishing. A cold sequential read of the whole image
  took 16.1 s, about 134 MB/s, and a warm re-read took 0.8 s. A failed read
  fails the create the way any failed lane does. The warm pool fills through
  the same create; a warm claim and a resume's reinstall do not prefetch. The
  fetch keeps `oflag=direct`, and the tools fingerprint covers only
  `provision.sh` and `plugins.sh`, so existing payloads stay valid.
- **The resident package install skips man-db's index update.** After the
  offline install, dpkg runs man-db's trigger, which updates the manual-page
  index that only `apropos` and `whatis` read. The trigger took under 1 s on
  v0.26.10 creates, 31 s on a v0.26.11 fresh create, and 53 s on a v0.26.12
  warm spare whose payload had finished writing to disk 2 s before the trigger
  started. The packages lane sits on a fresh create's critical path. man-db's
  trigger returns without touching the index when `/var/lib/man-db/auto-update`
  is absent, so resident mode now moves that flag aside before the install and
  puts it back once apt returns, whether the install succeeded or failed. The
  workload's later apt runs update the index as the base does, and `man <page>`
  still finds every page. Full mode and the payload build are unchanged. The
  change moves the tools fingerprint, so every payload is rebuilt for this
  release.
- **A payload download writes to disk as it arrives.** The fetch and stage
  scripts wrote the staging file through `tee`, which left the whole download
  dirty in the page cache. A fresh Sprite has 16 GB of memory and a 20%
  `vm.dirty_ratio`, so nothing throttled the writer. On a fresh create the
  2.15 GB payload was in memory 22 s into `payload.fetch`, yet the phase took
  57 s. The admit's `mv` waited on an ext4 journal commit that first had to
  write the payload back. The packages lane's man-db and ldconfig triggers
  stalled for 31 s and 8 s behind the same write-back. The scripts now write
  the staging file with `dd oflag=direct` in 32 MiB blocks and hash a `tee`
  copy in a process substitution whose exit status they wait for. Direct writes
  on that Sprite ran at about 130 MB/s, faster than the download, so the
  write-back overlaps the transfer and `payload.fetch` should end close to its
  last byte. A transfer error now names `dd`'s exit status beside `tee`'s and
  `openssl`'s. The tools fingerprint covers only `provision.sh` and
  `plugins.sh`, so existing payloads stay valid.
- **A create runs its `url_command`s while the machine is being created.** A
  direct payload's `url_command` and its packages archive's `url_command` used
  to run one after the other before `machine.create`, which put 2 to 4 s of
  presigning in front of every fresh Sprite. They now run side by side and
  beside the machine create, and keep their `payload.url`, `packages.url`, and
  `machine.create` phases on the main lane. A failed command now fails the
  create after the machine exists, and the machine is destroyed the same way a
  failed provision destroys it. A failed machine create cancels both commands.
- **The resident package install no longer waits on dpkg's syncs.** The
  offline install of a payload's resident debs took 59 s for 54 packages on a
  fresh Sprite. dpkg went quiet for 19 to 36 s at a time while the payload
  download or the tool install wrote heavily beside it. `--force-unsafe-io`
  skips the sync after each unpacked file but not the roughly 300 that dpkg
  makes after each status change. `libeatmydata1` is now always a resident
  package, so `packages full` installs it and the packages archive captures its
  deb. Resident mode extracts that deb into its scratch directory and runs the
  offline `apt-get install` with `LD_PRELOAD` pointing at the extracted
  `libeatmydata.so`, so dpkg and the maintainer scripts skip every `fsync`.
  The change moves the tools fingerprint, so every payload is rebuilt for this
  release anyway. A packages archive without a `libeatmydata1` deb fails the
  install and names the package.
- **A Claude worker's Orca runtime starts beside the create or the warm claim.**
  `orca create` and `orca prepare` used to start the runtime after the whole
  workspace was ready. They now start it once the machine's tools are
  installed, or once a claimed warm workspace passes its tools check, while the
  configure, checkout refresh, and tailnet steps run. A runtime that fails to
  start still fails the command after the workspace is ready, and the workspace
  is kept. Codex workers and `--existing` keep the old order.
- **`orca create` and `orca prepare` start the runtime through Orca's own CLI.**
  `orca.entry` now names the runtime tool's `orca` CLI and defaults to
  `squashfs-root/resources/bin/orca-ide`. The launcher runs `<entry> serve`
  and the guest bootstrap helper drives the same entry. The old default,
  `squashfs-root/AppRun serve`, stays inside the Electron process and never
  asks Orca which server to use, so a machine launched that way cannot reach
  the managed server Orca 1.4.224 added. A config that sets `orca.entry`
  explicitly keeps its value.
- **The task record names the managed server.** When the runtime's ready event
  carries `health`, the record stores its build as `managedServer` and
  `orca create`, `prepare`, and `status` print it. The field is absent when
  Orca serves on Electron.
- **An Orca worker commits as the person who launches it.** `orca create` and
  `orca prepare` read `user.name` and `user.email` from the launching machine's
  `git config` and send them down the one-use key pipe. The worker's terminal
  sets them through `GIT_CONFIG_*` variables on both providers. A Namespace
  worker used to have no author at all, so `git commit` failed there. A Sprites
  worker used to commit as the placeholder its base image ships, `Sprite
  <noreply@sprites.dev>`, which the variables now outrank. A launch refuses
  before any provider call when either key is unset and names the missing key.
  The identity reaches no task record, workspace record, receipt, log, or file
  on the machine. The credential helper entries that `orca.keys.github` adds
  move from `GIT_CONFIG_KEY_0` and `_1` to `_2` and `_3`.
- **A Claude worker's CLI no longer updates itself.** The worker's terminal
  exports `DISABLE_AUTOUPDATER=1` before it starts Claude, so the CLI stays at
  the version the machine was built with. A worker left running used to
  install a newer release in the background and ask for a restart. The
  variable is Claude Code's own switch for background updates, and a manual
  `claude update` still works. Codex workers are unchanged.
- **A failed warm pool fill records where it failed and how.** The pool record
  of a failed create named a step only when the Sprite create itself failed. A
  command that failed on the machine left no exit code. A fill that died while
  mounting the payload therefore left a length and a hash. The `step` field now
  also names the create phase, such as `payload.mount` or `checkout`. `exit`
  holds the exit code of the command that phase ran. A new `class` says whether
  the error was an exit, an HTTP status, the deadline, a cancel, or something
  else. The error's text is still never stored.

### Added
- **`orca.keys.github` lets an Orca worker push its branch and open its PR.**
  When the config names a command for `github`, cc-remote runs it beside the
  other key commands and sends its output down the same one-use key pipe. The
  worker's terminal exports it as `GH_TOKEN` and points git's credential helper
  for `https://github.com` at `gh auth git-credential` through `GIT_CONFIG_*`
  variables, so `git push` and `gh pr create` work without writing a token or a
  config file on the machine. Codex keeps the token in its shell tools, since
  pushing is the point; the model keys stay excluded. A failing command stops
  the launch, and leaving it unconfigured changes nothing.
- **`orca.keys.typesafe` hands every Orca worker a TypeSafe key.** When the
  config names a command for `typesafe`, cc-remote runs it beside the agent
  and judge key commands, sends its output down the same one-use key pipe,
  and the worker's terminal exports it as `TYPESAFE_API_KEY` before it starts
  Claude or Codex. That is the variable capt-hook's `evt.decide` reads on an
  API actor. The key joins the credential set that Codex's shell policy
  excludes and that the pool fill and grant probes strip. A failing command
  stops the launch, the same as a failing judge key, and leaving it
  unconfigured changes nothing.

### Fixed
- **`cc-remote destroy` removes the warm pool record of the name it destroys.**
  Destroy deleted the workspace record and left `pool/<name>.json` behind, so
  `orca pool status` went on listing machines that were long gone; one state
  directory listed 17 of them. Destroy now removes the pool record together
  with the workspace record. For a name that has only a pool record, destroy
  used to refuse. It now removes the pool record, logs that it touched no
  machine, and still revokes a tailnet node an earlier attempt left bound.
  Nothing prunes pool records on its own.
- **`orca prepare --warm` no longer spends a warm workspace on a helper pin it
  cannot use.** A CLI whose release differed from `orca.bootstrap_helper`
  claimed a ready workspace first and compared the pin afterwards, so the
  mismatch left that workspace `claimed` and `failed` for good. A create
  already refused before it made anything. `--warm` now makes the same
  comparison before it claims, and the pool is untouched.
- **A Codex worker prepares on Orca's managed server again.** The Codex hook
  check accepted one set of thirteen definitions, Orca's eight handlers plus
  Captain Hook's five. Orca's managed server installs no agent hooks, because
  only its Electron main process writes them. A Codex worker on a fresh Orca
  1.4.224 machine therefore failed its bootstrap with
  `missing at SessionStart record 0`. The check now takes its accepted set
  from the server Orca reports in its ready event. On a managed server the set
  is exactly Captain Hook's five, and an Orca handler there is a refusal. On
  Electron it is the same thirteen as before. A pregranted worker on a managed
  server must still hold exactly the hooks its pregrant claimed.
- **`cc-remote destroy` no longer needs the machine's tailnet daemon.** Destroy
  used to ask the guest's `tailscaled` which node it held before removing
  anything, so a machine whose daemon never opened its socket could not be
  destroyed at all. Leaving the tailnet now reads only the workspace's binding
  and the tailnet API. A bound node is deleted through the API after the same
  ownership check as before, and a workspace whose enrollment never registered
  a node has nothing to remove, so destroy goes on to the machine. The
  provider's ownership label check is unchanged.
