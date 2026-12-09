# cc-remote Development Guide

cc-remote is a repo-agnostic Go CLI for remote agent workspaces, with Boat,
Sprites, and Namespace backends and an Orca desktop frontend. The default
profile runs on Boat from a baked saved snapshot with agent tools, plugins, and
a shallow checkout of the requested commit. Project dependency installation and
platform startup belong to optional profile commands. A full platform on
Namespace over SSH requires opt-in config.

Read `docs/orca-workspaces.md` for the native composer flow and
`docs/tool-inventory.md` for tool preparation. Recipe generation and waiting
must use the same config and lifecycle binary. Preserve resource and workspace
ownership.

Existing agent sessions are protected, including Claude and Codex sessions, the
child agents and workflows a session started, Orca, terminal hosts and
pseudo-terminals, and their supervisors. A scope change, an amended brief, a
review finding, a call budget, or cleanup never authorizes stopping,
interrupting, signalling, or restarting any of them, whether by `TaskStop`,
`kill`, a process-group signal, or relaunch. Deliver new instructions
cooperatively, by messaging the running agent, queuing a follow-up stage, or
resuming the same workflow run once it has ended, so the sessions and their work
survive. A disposable child process the task itself started may be ended only
after verifying its exact identity, and never by group.

## Repository Structure

```text
cc-remote/
├── cmd/cc-remote/          # main package
├── internal/
│   ├── cli/               # Cobra commands and workspace lifecycle
│   ├── config/            # repository, profiles, and provider configuration
│   ├── frontends/orca/    # recipe generation and client verification
│   ├── images/            # tool inventory and preparation scripts
│   ├── providers/         # Boat, Sprites, and Namespace backends
│   ├── state/             # workspace records and SSH fragments
│   ├── version/           # version string, stamped by -ldflags
│   └── log/               # slog setup
├── docs/
│   ├── architecture.md    # lifecycle and ownership
│   └── orca-workspaces.md # client setup and commands
├── .github/workflows/
│   ├── ci.yml             # one Ubuntu job per PR (vet, test -race, build, darwin vet/build, lint, vulncheck, actionlint); macOS on demand (`macos` label, Run workflow) + first Monday monthly
│   ├── release.yml        # v* tags call the shared homebrew-tap release-go workflow
│   └── guides.yml         # render guides from fragments
├── .goreleaser.yaml       # signed linux/darwin binaries and the Homebrew cask
├── .claude/fragments/     # cc-guides layouts; edit fragments, never rendered files
├── AGENTS.md              # rendered development guide
├── STYLEGUIDE.md          # Go style rules
└── README.md              # project overview
```

CI renders `AGENTS.md`, `CLAUDE.md`, `.gitignore`, `.claude/settings.json`,
`.mcp.json`, and `.pre-commit-config.yaml` from `.claude/fragments/`.

Keep the repo org-agnostic: no credentials, org IDs, image IDs, hostnames, or
private paths. Site values come from a user config file.
