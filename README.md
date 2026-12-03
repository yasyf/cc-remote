# ![cc-remote](docs/assets/readme-banner.webp)

**Remote agent workspaces, ready with your tools.**

[![CI](https://img.shields.io/github/actions/workflow/status/yasyf/cc-remote/ci.yml?branch=main&label=ci)](https://github.com/yasyf/cc-remote/actions/workflows/ci.yml)
[![License: PolyForm-Noncommercial-1.0.0](https://img.shields.io/badge/License-PolyForm--Noncommercial--1.0.0-blue.svg)](https://github.com/yasyf/cc-remote/blob/main/LICENSE)

cc-remote creates and manages remote workspaces where Claude Code and Codex run
against a repository checkout. Boat, Sprites, and Namespace supply the machines;
Orca is the desktop frontend. Configuration selects the tools, plugins, checkout,
provider, and optional project setup commands.

Use Boat over SSH by default for agent work (with Sprites and Namespace also
supported). Bake a Boat saved snapshot from the tool inventory, or prepare tools
and plugins in place on a Sprite, then fetch a shallow checkout at the requested
commit. Install project dependencies when the task needs them. Opt into a
separate Namespace profile for a full platform. On Boat, `cc-remote prompt` can
also send prompts directly to the sandbox's native agent server.

Tool preparation targets Linux. The Orca composer flow has source
and offline test coverage; its UI test and live personal-tailnet enrollment are
pending. Startup timings for this implementation have not been measured.

Follow [the Orca workspace guide](docs/orca-workspaces.md) to configure a
repository and generate the environment recipes.
The [architecture](docs/architecture.md) describes preparation, identity, and
client ownership.

The [tool inventory reference](docs/tool-inventory.md) lists image, tool, plugin,
and service fields and the available image commands.

[Job machines](docs/job-machines.md) keeps reusable machines ready for builds,
rebases, and test packs, with a one-line claim and release.

## Install

```bash
brew install --cask yasyf/tap/cc-remote
cc-remote version
```

Or build from source:

```bash
go install github.com/yasyf/cc-remote/cmd/cc-remote@latest
cc-remote version
```

### If the first launch hangs on macOS

Release binaries are Developer ID signed and notarized. When a freshly
installed release hangs on its first launch, check that the executable is that
signed release, remove the quarantine attribute from that one file, and run it
again:

```bash
exe="$(readlink -f "$(command -v cc-remote)")"
codesign --verify --strict --check-notarization --verbose=2 \
  -R='notarized and certificate leaf[subject.OU] = "SXKCTF23Q2"' "$exe" &&
  xattr -d com.apple.quarantine "$exe"
cc-remote version
```

`$exe` must be the release binary you installed. `codesign` exits nonzero for
any file this project did not sign and notarize, and the attribute then stays.
`xattr` prints `No such xattr` when the attribute is already gone. Remove it
from that one executable, never with `-r`, never from a directory, and never by
changing Gatekeeper's system policy. An agent that installed the release runs
this recovery itself. It repairs an installation and needs no approval.

## Attach to a workspace

Open an existing recorded workspace (from `create`, `pool claim`, or
`orca create`) for interactive work without starting a worker or sending a
prompt:

```bash
cc-remote attach <workspace> [--via rex|orca] [--config .cc-remote/config.yaml]
```

Without `--via`, surface selection follows the calling terminal:

1. `REX_BLOCK` is set -> `rex`
2. `ORCA_TERMINAL_HANDLE` is set -> `orca`
3. Otherwise -> `rex`

The command prints the chosen surface, why it was selected, and the connection
details as JSON.

- **Rex** wakes a suspended machine so its SSH fragment carries fresh connection
  details, registers `ssh://<workspace>` with `rex hosts add` when not already
  listed, and opens a session labelled `<workspace>` in the checkout directory
  unless one already exists. It requires `rex` on `PATH` (see the
  [Rex download page](https://www.superlogical.com/rex/download)) and fails
  without falling back to Orca when `rex` is missing.
- **Orca** reports an already-paired environment as attached without re-pairing;
  otherwise it starts the Orca runtime, forwards its port, pairs the environment
  under the workspace name, and adds the checkout as an Orca repo.

Licensed under [PolyForm-Noncommercial-1.0.0](LICENSE).
