package images

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func cursorAgentFixture() *CursorAgent {
	return &CursorAgent{
		Version: "2026.11.19",
		URL:     "https://downloads.cursor.com/lab/2026.11.19/linux/x64/agent-cli-package.tar.gz",
		SHA256:  digest,
		Format:  TarGz,
		Bins:    map[string]string{"cursor-agent": "dist-package/cursor-agent"},
		Verify:  []string{"--version"},
	}
}

func cursorInventory() Inventory {
	inv := validInventory()
	inv.Configure.Env = append(inv.Configure.Env, "CURSOR_API_KEY")
	inv.Cursor = &Cursor{
		Agent: cursorAgentFixture(),
		Plugins: []CursorPlugin{
			{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit, Version: "1.2.3", Bins: []string{"bin/slop-cop"}},
			{Name: "codex", GitHub: "yasyf/cc-skills", Ref: commit, Path: "plugins/codex"},
		},
		Worker: &CursorWorker{
			Pool: "eng-workers",
			Args: []string{"--label", "linux"},
			Env:  map[string]string{"CURSOR_API_KEY": "${CURSOR_API_KEY}"},
		},
	}
	return inv
}

func TestValidateCursorAccepts(t *testing.T) {
	tests := []struct {
		name string
		inv  func() Inventory
	}{
		{
			name: "top-level cursor with agent, plugins, and worker",
			inv:  cursorInventory,
		},
		{
			name: "binary cursor-agent without explicit bins",
			inv: func() Inventory {
				inv := validInventory()
				inv.Cursor = &Cursor{
					Agent: &CursorAgent{
						Version: "2026.11.19",
						URL:     "https://downloads.cursor.com/cursor-agent",
						SHA256:  digest,
						Format:  Binary,
					},
				}
				return inv
			},
		},
		{
			name: "cursor-agent provided by system artifact",
			inv: func() Inventory {
				inv := validInventory()
				inv.System = append(inv.System, Artifact{
					Name: "cursor-agent", Version: "2026.11.19", URL: "https://downloads.cursor.com/cursor-agent", SHA256: digest, Format: Binary,
				})
				inv.Cursor = &Cursor{
					Plugins: []CursorPlugin{{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit}},
					Worker:  &CursorWorker{Pool: "sys-pool"},
				}
				return inv
			},
		},
		{
			name: "cursor-agent provided by tools artifact",
			inv: func() Inventory {
				inv := validInventory()
				inv.Tools = append(inv.Tools, Artifact{
					Name: "cursor-agent", Version: "2026.11.19", URL: "https://downloads.cursor.com/cursor-agent", SHA256: digest, Format: Binary,
				})
				inv.Cursor = &Cursor{
					Worker: &CursorWorker{Name: "my-worker", Pool: "tools-pool", Ready: ".cursor/worker.sock"},
				}
				return inv
			},
		},
		{
			name: "profile-scoped opt-in cursor worker on Claude-only base",
			inv: func() Inventory {
				inv := validInventory()
				inv.Profiles["cursor-worker"] = Profile{
					Cursor: &Cursor{
						Agent:   cursorAgentFixture(),
						Plugins: []CursorPlugin{{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit}},
						Worker:  &CursorWorker{Pool: "opt-in-pool"},
					},
				}
				return inv
			},
		},
		{
			name: "profile-scoped cursor using profile tools cursor-agent",
			inv: func() Inventory {
				inv := validInventory()
				inv.Profiles["cursor-worker"] = Profile{
					Tools: []Artifact{{
						Name: "cursor-agent", Version: "2026.11.19", URL: "https://downloads.cursor.com/cursor-agent", SHA256: digest, Format: Binary,
					}},
					Cursor: &Cursor{Worker: &CursorWorker{Pool: "profile-tools-pool"}},
				}
				return inv
			},
		},
		{
			name: "base cursor extended by profile worker and plugin",
			inv: func() Inventory {
				inv := validInventory()
				inv.Cursor = &Cursor{
					Agent:   cursorAgentFixture(),
					Plugins: []CursorPlugin{{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit}},
				}
				inv.Profiles["gpu-worker"] = Profile{
					Cursor: &Cursor{
						Plugins: []CursorPlugin{{Name: "codex", GitHub: "yasyf/cc-skills", Ref: commit, Path: "plugins/codex"}},
						Worker:  &CursorWorker{Pool: "gpu-pool"},
					},
				}
				return inv
			},
		},
		{
			name: "pure Cursor inventory without Claude",
			inv: func() Inventory {
				return Inventory{
					Version: SchemaVersion,
					Cursor: &Cursor{
						Agent:   cursorAgentFixture(),
						Plugins: []CursorPlugin{{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit}},
						Worker:  &CursorWorker{Pool: "pure-cursor"},
					},
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.inv().Validate(); err != nil {
				t.Fatalf("Validate() = %v", err)
			}
		})
	}
}

func TestValidateCursorRejects(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Inventory)
		want   string
	}{
		{
			name:   "empty base cursor block",
			mutate: func(i *Inventory) { i.Cursor = &Cursor{} },
			want:   "cursor: set at least one of agent, plugins, or worker",
		},
		{
			name:   "empty profile cursor block",
			mutate: func(i *Inventory) { i.Profiles["cursor-worker"] = Profile{Cursor: &Cursor{}} },
			want:   "profiles.cursor-worker.cursor: set at least one of agent, plugins, or worker",
		},
		{
			name: "cursor plugins without cursor-agent provider",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{Plugins: []CursorPlugin{{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit}}}
			},
			want: "cursor: no cursor.agent, system, or tools artifact provides the cursor-agent bin",
		},
		{
			name:   "cursor worker without cursor-agent provider",
			mutate: func(i *Inventory) { i.Cursor = &Cursor{Worker: &CursorWorker{Pool: "eng"}} },
			want:   "cursor: no cursor.agent, system, or tools artifact provides the cursor-agent bin",
		},
		{
			name: "profile cursor worker without cursor-agent provider",
			mutate: func(i *Inventory) {
				i.Profiles["cursor-worker"] = Profile{Cursor: &Cursor{Worker: &CursorWorker{Pool: "eng"}}}
			},
			want: "profiles.cursor-worker.cursor: no cursor.agent, system, or tools artifact provides the cursor-agent bin",
		},
		{
			name: "cursor.agent deb format",
			mutate: func(i *Inventory) {
				agent := cursorAgentFixture()
				agent.Format = Deb
				i.Cursor = &Cursor{Agent: agent}
			},
			want: "cursor.agent[cursor-agent]: a deb installs system-wide, so it belongs under system",
		},
		{
			name: "cursor.agent archive missing cursor-agent bin",
			mutate: func(i *Inventory) {
				agent := cursorAgentFixture()
				agent.Bins = map[string]string{"agent": "dist-package/agent"}
				i.Cursor = &Cursor{Agent: agent}
			},
			want: `cursor.agent: bins must include "cursor-agent"`,
		},
		{
			name: "cursor.agent duplicates tools cursor-agent",
			mutate: func(i *Inventory) {
				i.Tools = append(i.Tools, Artifact{Name: "cursor-agent", Version: "1.0.0", URL: "https://example.com/ca", SHA256: digest, Format: Binary})
				i.Cursor = &Cursor{Agent: cursorAgentFixture()}
			},
			want: `cursor.agent: bin "cursor-agent" is already installed by tools[cursor-agent]`,
		},
		{
			name: "cursor.agent duplicates system cursor-agent",
			mutate: func(i *Inventory) {
				i.System = append(i.System, Artifact{Name: "cursor-agent", Version: "1.0.0", URL: "https://example.com/ca", SHA256: digest, Format: Binary})
				i.Cursor = &Cursor{Agent: cursorAgentFixture()}
			},
			want: `cursor.agent: bin "cursor-agent" is already installed by system`,
		},
		{
			name: "profile cursor.agent overrides base cursor.agent",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{Agent: cursorAgentFixture()}
				i.Profiles["cursor-worker"] = Profile{Cursor: &Cursor{Agent: cursorAgentFixture()}}
			},
			want: "profiles.cursor-worker.cursor.agent: base cursor.agent is already configured",
		},
		{
			name: "tool dest overlaps cursor local plugins",
			mutate: func(i *Inventory) {
				i.Tools[0].Dest = ".cursor/plugins/local/jq"
				i.Cursor = &Cursor{
					Agent:   cursorAgentFixture(),
					Plugins: []CursorPlugin{{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit}},
				}
			},
			want: "cursor.plugins: installs into $HOME/.cursor/plugins/local, which overlaps $HOME/.cursor/plugins/local/jq owned by tools[jq]",
		},
		{
			name: "plugin bad name",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{
					Agent:   cursorAgentFixture(),
					Plugins: []CursorPlugin{{Name: "../bad", GitHub: "yasyf/slop-cop", Ref: commit}},
				}
			},
			want: "cursor.plugins[../bad]: name is not a plugin name",
		},
		{
			name: "duplicate plugin in base",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{
					Agent: cursorAgentFixture(),
					Plugins: []CursorPlugin{
						{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit},
						{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit},
					},
				}
			},
			want: "cursor.plugins[slop-cop]: duplicate plugin",
		},
		{
			name: "duplicate plugin across base and profile",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{
					Agent:   cursorAgentFixture(),
					Plugins: []CursorPlugin{{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit}},
				}
				i.Profiles["cursor-worker"] = Profile{
					Cursor: &Cursor{Plugins: []CursorPlugin{{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit}}},
				}
			},
			want: "profiles.cursor-worker.cursor.plugins[slop-cop]: duplicate plugin",
		},
		{
			name: "plugin bad github",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{
					Agent:   cursorAgentFixture(),
					Plugins: []CursorPlugin{{Name: "slop-cop", GitHub: "not-a-repo", Ref: commit}},
				}
			},
			want: `cursor.plugins[slop-cop]: github "not-a-repo" is not owner/repo`,
		},
		{
			name: "plugin unpinned ref",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{
					Agent:   cursorAgentFixture(),
					Plugins: []CursorPlugin{{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: "main"}},
				}
			},
			want: `cursor.plugins[slop-cop]: ref "main" is not a 40-digit commit`,
		},
		{
			name: "plugin escaping path",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{
					Agent:   cursorAgentFixture(),
					Plugins: []CursorPlugin{{Name: "codex", GitHub: "yasyf/cc-skills", Ref: commit, Path: "../codex"}},
				}
			},
			want: `cursor.plugins[codex]: path "../codex" is not a clean relative path`,
		},
		{
			name: "plugin bad version",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{
					Agent:   cursorAgentFixture(),
					Plugins: []CursorPlugin{{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit, Version: "v1 2"}},
				}
			},
			want: `cursor.plugins[slop-cop]: version "v1 2" is not a version`,
		},
		{
			name: "plugin escaping bin",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{
					Agent:   cursorAgentFixture(),
					Plugins: []CursorPlugin{{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit, Bins: []string{"/bin/sh"}}},
				}
			},
			want: `cursor.plugins[slop-cop]: bin "/bin/sh" is not a clean path relative to the plugin root`,
		},
		{
			name: "worker missing pool",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{Agent: cursorAgentFixture(), Worker: &CursorWorker{}}
			},
			want: `cursor.worker: pool "" is not a pool name`,
		},
		{
			name: "worker bad service name",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{Agent: cursorAgentFixture(), Worker: &CursorWorker{Name: "bad name", Pool: "eng"}}
			},
			want: `cursor.worker: name "bad name" is not a service name`,
		},
		{
			name: "worker collides with services",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{Agent: cursorAgentFixture(), Worker: &CursorWorker{Name: "cookiesync", Pool: "eng"}}
			},
			want: `cursor.worker: service "cookiesync" is already defined under services`,
		},
		{
			name: "worker empty arg",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{Agent: cursorAgentFixture(), Worker: &CursorWorker{Pool: "eng", Args: []string{" "}}}
			},
			want: "cursor.worker: args contains an empty argument",
		},
		{
			name: "worker absolute ready",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{Agent: cursorAgentFixture(), Worker: &CursorWorker{Pool: "eng", Ready: "/run/worker.sock"}}
			},
			want: `cursor.worker: ready "/run/worker.sock" is not a clean socket path relative to the home directory`,
		},
		{
			name: "worker undeclared env reference",
			mutate: func(i *Inventory) {
				i.Cursor = &Cursor{
					Agent:  cursorAgentFixture(),
					Worker: &CursorWorker{Pool: "eng", Env: map[string]string{"CURSOR_API_KEY": "${CURSOR_API_KEY}"}},
				}
			},
			want: "cursor.worker.env: CURSOR_API_KEY references ${CURSOR_API_KEY}, which configure.env does not declare",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := validInventory()
			tt.mutate(&inv)
			err := inv.Validate()
			if err == nil || err.Error() != tt.want {
				t.Fatalf("Validate() = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestCursorOptInPreservesClaudeOnlyParity(t *testing.T) {
	plain := validInventory()
	withProfile := validInventory()
	withProfile.Profiles["cursor-worker"] = Profile{
		Cursor: &Cursor{
			Agent: cursorAgentFixture(),
			Plugins: []CursorPlugin{
				{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit, Private: true},
			},
			Worker: &CursorWorker{Pool: "opt-in-pool"},
		},
	}
	for _, profile := range []string{"agents", "stack"} {
		plainScripts, err := Render(plain, profile)
		if err != nil {
			t.Fatalf("Render plain %s: %v", profile, err)
		}
		optScripts, err := Render(withProfile, profile)
		if err != nil {
			t.Fatalf("Render withProfile %s: %v", profile, err)
		}
		if !bytes.Equal(plainScripts.ProvisionScript, optScripts.ProvisionScript) {
			t.Errorf("%s provision.sh changed when another profile added cursor", profile)
		}
		if !bytes.Equal(plainScripts.Plugins, optScripts.Plugins) {
			t.Errorf("%s plugins.sh changed when another profile added cursor", profile)
		}
		if plainScripts.Fingerprint() != optScripts.Fingerprint() {
			t.Errorf("%s tool fingerprint moved when another profile added cursor", profile)
		}
		plainImg, err := RenderImage(plain, profile, DefaultPlatform)
		if err != nil {
			t.Fatalf("RenderImage plain %s: %v", profile, err)
		}
		optImg, err := RenderImage(withProfile, profile, DefaultPlatform)
		if err != nil {
			t.Fatalf("RenderImage withProfile %s: %v", profile, err)
		}
		if plainImg.Fingerprint() != optImg.Fingerprint() || !bytes.Equal(plainImg.Manifest, optImg.Manifest) || !bytes.Equal(plainImg.Dockerfile, optImg.Dockerfile) {
			t.Errorf("%s image context changed when another profile added cursor", profile)
		}
		if bytes.Contains(optScripts.Plugins, []byte("cursor")) || bytes.Contains(optScripts.ProvisionScript, []byte("cursor")) {
			t.Errorf("%s rendered Cursor snippets despite having no cursor block", profile)
		}
		if withProfile.PrivateSources(profile) {
			t.Errorf("PrivateSources(%q) = true, want false when only cursor-worker has a private plugin", profile)
		}
	}
	if !withProfile.PrivateSources("cursor-worker") {
		t.Error("PrivateSources(cursor-worker) = false, want true for private Cursor plugin")
	}
	workerImg, err := RenderImage(withProfile, "cursor-worker", DefaultPlatform)
	if err != nil {
		t.Fatalf("RenderImage cursor-worker: %v", err)
	}
	if !workerImg.Private || !strings.Contains(string(workerImg.Dockerfile), "--mount=type=secret,id=github-token,required=true") {
		t.Errorf("cursor-worker Dockerfile did not mount github-token secret for private Cursor plugin:\n%s", workerImg.Dockerfile)
	}
}

func TestRenderCursorAgentPluginsAndWorker(t *testing.T) {
	inv := cursorInventory()
	scripts, err := Render(inv, "agents")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	for _, want := range []string{
		`queue_artifact install_artifact 'cursor-agent' '2026.11.19' 'https://downloads.cursor.com/lab/2026.11.19/linux/x64/agent-cli-package.tar.gz' sha256 '` + digest + `' tar.gz "$tool_dir/"'cursor-agent-2026.11.19' "$bin_dir" 'cursor-agent' 'dist-package/cursor-agent'`,
		`install_cursor_plugin 'slop-cop' 'yasyf/slop-cop' '` + commit + `' '' public '1.2.3'`,
		`install_cursor_plugin 'codex' 'yasyf/cc-skills' '` + commit + `' 'plugins/codex' public ''`,
		`verify_cursor_plugin 'slop-cop' 'yasyf/slop-cop' '` + commit + `' '' '1.2.3' 'bin/slop-cop'`,
		`verify_cursor_plugin 'codex' 'yasyf/cc-skills' '` + commit + `' 'plugins/codex' ''`,
		`write_supervisor 'hooks' 'cookiesync' 'cursor-agent-worker'`,
		`executable="$(command -v 'cursor-agent')"`,
		`service 'cursor-agent-worker' env "CURSOR_API_KEY=${CURSOR_API_KEY}" "$executable" 'worker' '--pool' 'eng-workers' 'start' '--label' 'linux'`,
		`start_services 'hooks' 'cookiesync' 'cursor-agent-worker'`,
		`await_services 30 'hooks' "$HOME/"'.daemonkit/a/com.example.hooks/sv.sock' 'cookiesync' "$HOME/"'.daemonkit/a/com.example.cookiesync/sv.sock'`,
		`await_running_services 30 'cursor-agent-worker'`,
		`expose link required "$HOME/"'.local/share/cc-remote/tools/cursor-agent-2026.11.19'`,
		`expose copy required "$HOME/"'.cursor/plugins/local/slop-cop'`,
		`expose copy required "$HOME/"'.cursor/plugins/local/codex'`,
	} {
		if !bytes.Contains(scripts.Plugins, []byte(want+"\n")) {
			t.Errorf("plugins.sh lacks line:\n%s", want)
		}
	}
	for _, want := range []string{
		`  pack_path required "$user_home/"'.local/share/cc-remote/tools/cursor-agent-2026.11.19'`,
		`  pack_path required "$user_home/"'.cursor/plugins/local/slop-cop'`,
		`  pack_path required "$user_home/"'.cursor/plugins/local/codex'`,
	} {
		if !bytes.Contains(scripts.ProvisionScript, []byte(want+"\n")) {
			t.Errorf("provision.sh lacks line:\n%s", want)
		}
	}
	dir, err := inv.ToolDir("agents", "cursor-agent")
	if err != nil || dir != ".local/share/cc-remote/tools/cursor-agent-2026.11.19" {
		t.Errorf("ToolDir(agents, cursor-agent) = %q, %v", dir, err)
	}

	image, err := RenderImage(inv, "agents", DefaultPlatform)
	if err != nil {
		t.Fatalf("RenderImage: %v", err)
	}
	var baked Baked
	if err := json.Unmarshal(image.Manifest, &baked); err != nil {
		t.Fatalf("unmarshal baked.json: %v", err)
	}
	if !slices.Contains(baked.Artifacts, "cursor-agent 2026.11.19 sha256:"+digest) {
		t.Errorf("baked.json artifacts = %v, want cursor-agent pin", baked.Artifacts)
	}
	for _, want := range []string{
		"cursor:slop-cop yasyf/slop-cop ref:" + commit + " 1.2.3",
		"cursor:codex yasyf/cc-skills ref:" + commit + " path:plugins/codex",
	} {
		if !slices.Contains(baked.Plugins, want) {
			t.Errorf("baked.json plugins = %v, want %q", baked.Plugins, want)
		}
	}
}

func TestRenderCursorOnlyInventoryAvoidsClaude(t *testing.T) {
	inv := Inventory{
		Version: SchemaVersion,
		Cursor: &Cursor{
			Agent:   cursorAgentFixture(),
			Plugins: []CursorPlugin{{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: commit}},
			Worker:  &CursorWorker{Pool: "solo-pool"},
		},
	}
	scripts, err := Render(inv, "cursor-worker")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	plugins := string(scripts.Plugins)
	runInstallStart := strings.Index(plugins, "\nrun_install() {\n")
	if runInstallStart < 0 {
		t.Fatal("missing run_install in plugins.sh")
	}
	runInstall := plugins[runInstallStart+1:]
	runInstall = runInstall[:strings.Index(runInstall, "\n}\n")]
	for _, absent := range []string{"claude_json", "install_plugins", "pin_ref_marketplace", "pin_branch_marketplace"} {
		if strings.Contains(runInstall, absent) {
			t.Errorf("pure Cursor run_install contains %q", absent)
		}
	}
	verifyUserStart := strings.Index(plugins, "\nverify_user() {\n")
	if verifyUserStart < 0 {
		t.Fatal("missing verify_user in plugins.sh")
	}
	verifyUser := plugins[verifyUserStart+1:]
	verifyUser = verifyUser[:strings.Index(verifyUser, "\n}\n")]
	for _, absent := range []string{"claude_json", "verify_plugins", "verify_ref_marketplace", "verify_branch_marketplace"} {
		if strings.Contains(verifyUser, absent) {
			t.Errorf("pure Cursor verify_user contains %q", absent)
		}
	}
	if bytes.Contains(scripts.Plugins, []byte("await_services 30")) {
		t.Error("pure Cursor plugins.sh contains await_services 30")
	}
	if !bytes.Contains(scripts.Plugins, []byte("  await_running_services 30 'cursor-agent-worker'\n")) {
		t.Error("pure Cursor plugins.sh lacks await_running_services")
	}
	for name, script := range map[string][]byte{"plugins.sh": scripts.Plugins, "provision.sh": scripts.ProvisionScript} {
		cmd := exec.Command("bash", "-n")
		cmd.Stdin = bytes.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("bash -n %s failed: %v\n%s", name, err, out)
		}
	}
}

func TestRenderCursorWorkerWithReadySocketUsesAwaitServices(t *testing.T) {
	inv := Inventory{
		Version: SchemaVersion,
		Cursor: &Cursor{
			Agent:  cursorAgentFixture(),
			Worker: &CursorWorker{Pool: "sock-pool", Ready: ".cursor/worker.sock"},
		},
	}
	scripts, err := Render(inv, "agents")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if bytes.Contains(scripts.Plugins, []byte("await_running_services")) {
		t.Error("worker with explicit ready socket rendered await_running_services")
	}
	want := `  await_services 30 'cursor-agent-worker' "$HOME/"'.cursor/worker.sock'` + "\n"
	if !bytes.Contains(scripts.Plugins, []byte(want)) {
		t.Errorf("plugins.sh lacks %q", want)
	}
}

func TestCursorClosureRecordsVerifyProbes(t *testing.T) {
	inv := cursorInventory()
	inv.Apt.Payload = &AptPayload{Closure: []string{"libnss3"}}
	scripts, err := Render(inv, "agents")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	for _, want := range []string{
		"  progress 'tool:cursor-agent'\n",
		"  progress 'cursor_plugin:slop-cop'\n  verify_cursor_plugin 'slop-cop'",
		"  progress 'cursor_plugin:codex'\n  verify_cursor_plugin 'codex'",
	} {
		if !bytes.Contains(scripts.Plugins, []byte(want)) {
			t.Errorf("closure plugins.sh lacks %q", want)
		}
	}
}

func TestCursorFingerprintsTrackCursorInputs(t *testing.T) {
	base := fingerprints(t, cursorInventory())
	tests := []struct {
		name   string
		mutate func(*Inventory)
	}{
		{"agent version", func(i *Inventory) { i.Cursor.Agent.Version = "2026.12.01" }},
		{"agent digest", func(i *Inventory) { i.Cursor.Agent.SHA256 = strings.Repeat("9", 64) }},
		{"plugin ref", func(i *Inventory) { i.Cursor.Plugins[0].Ref = strings.Repeat("a", 40) }},
		{"plugin path", func(i *Inventory) { i.Cursor.Plugins[1].Path = "plugins/open-pr" }},
		{"plugin version", func(i *Inventory) { i.Cursor.Plugins[0].Version = "1.2.4" }},
		{"plugin private", func(i *Inventory) { i.Cursor.Plugins[0].Private = true }},
		{"worker pool", func(i *Inventory) { i.Cursor.Worker.Pool = "other-pool" }},
		{"worker args", func(i *Inventory) { i.Cursor.Worker.Args = append(i.Cursor.Worker.Args, "--max-concurrency=2") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := cursorInventory()
			tt.mutate(&inv)
			got := fingerprints(t, inv)
			if got.tools == base.tools {
				t.Errorf("%s left tool fingerprint unchanged", tt.name)
			}
			if got.image == base.image {
				t.Errorf("%s left image fingerprint unchanged", tt.name)
			}
		})
	}
}

func TestExampleInventoryCursorWorkerProfile(t *testing.T) {
	inv, err := Load("../../examples/inventory.yaml")
	if err != nil {
		t.Fatalf("Load example: %v", err)
	}
	if inv.Cursor != nil {
		t.Fatal("examples/inventory.yaml enabled top-level cursor; cursor must stay strictly opt-in")
	}
	agents, err := Render(inv, "agents")
	if err != nil {
		t.Fatalf("Render agents: %v", err)
	}
	if bytes.Contains(agents.Plugins, []byte("cursor-agent")) || bytes.Contains(agents.Plugins, []byte("install_cursor_plugin")) {
		t.Error("example agents profile includes Cursor provisioning")
	}
	worker, err := Render(inv, "cursor-worker")
	if err != nil {
		t.Fatalf("Render cursor-worker: %v", err)
	}
	for _, want := range []string{
		`install_artifact 'cursor-agent'`,
		`install_cursor_plugin 'example-cursor-plugin'`,
		`service 'cursor-agent-worker' "$executable" 'worker' '--pool' 'example-pool' 'start'`,
	} {
		if !bytes.Contains(worker.Plugins, []byte(want)) {
			t.Errorf("example cursor-worker plugins.sh lacks %q", want)
		}
	}
	for name, script := range map[string][]byte{"plugins.sh": worker.Plugins, "provision.sh": worker.ProvisionScript} {
		cmd := exec.Command("bash", "-n")
		cmd.Stdin = bytes.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("bash -n example cursor-worker %s failed: %v\n%s", name, err, out)
		}
	}
}
