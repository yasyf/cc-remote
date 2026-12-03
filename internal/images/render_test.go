package images

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/yasyf/cc-remote/internal/remote"
)

func TestQuote(t *testing.T) {
	tests := []struct{ in, want string }{
		{"plain", "'plain'"},
		{"it's", `'it'\''s'`},
		{"$HOME `id`", "'$HOME `id`'"},
		{"", "''"},
	}
	for _, tt := range tests {
		if got := quote(tt.in); got != tt.want {
			t.Errorf("quote(%q) = %s, want %s", tt.in, got, tt.want)
		}
	}
}

func TestExpand(t *testing.T) {
	tests := []struct{ in, want string }{
		{"mcp.example.com", `"mcp.example.com"`},
		{"http://127.0.0.1:${PORT}", `"http://127.0.0.1:${PORT}"`},
		{"${A}${B}", `"${A}${B}"`},
		{`$(id) "q" \ ` + "`x`", `"\$(id) \"q\" \\ \` + "`x\\`" + `"`},
		{"$PORT ${1}", `"\$PORT \${1}"`},
	}
	for _, tt := range tests {
		if got := expand(tt.in); got != tt.want {
			t.Errorf("expand(%q) = %s, want %s", tt.in, got, tt.want)
		}
	}
}

func TestInstallCall(t *testing.T) {
	tests := []struct {
		name     string
		artifact Artifact
		want     string
	}{
		{
			"binary",
			Artifact{Name: "jq", Version: "1.8.2", URL: "https://example.com/jq", SHA256: digest, Format: Binary},
			`install_artifact 'jq' '1.8.2' 'https://example.com/jq' sha256 '` + digest + `' binary "$tool_dir/"'jq-1.8.2' "$bin_dir" 'jq' 'jq'`,
		},
		{
			"archive with dest",
			Artifact{Name: "chrome", Version: "1.0", URL: "https://example.com/c.zip", SHA256: digest, Format: Zip, Dest: ".browsers/chrome-1.0", Bins: map[string]string{"google-chrome": "linux/chrome", "chromedriver": "linux/driver"}},
			`install_artifact 'chrome' '1.0' 'https://example.com/c.zip' sha256 '` + digest + `' zip "$HOME/"'.browsers/chrome-1.0' "$bin_dir" 'chromedriver' 'linux/driver' 'google-chrome' 'linux/chrome'`,
		},
		{
			"deb",
			Artifact{Name: "orca", Version: "1.4.215", URL: "https://example.com/orca.deb", SHA512: digest + digest, Format: Deb, Bins: map[string]string{"orca": "/opt/Orca/orca-ide"}},
			`install_artifact 'orca' '1.4.215' 'https://example.com/orca.deb' sha512 '` + digest + digest + `' deb "$tool_dir/"'orca-1.4.215' "$bin_dir" 'orca' '/opt/Orca/orca-ide'`,
		},
		{
			"wrapped archive",
			Artifact{Name: "gh", Version: "2.102.0", URL: "https://example.com/gh.tar.gz", SHA256: digest, Format: TarGz, Bins: map[string]string{"gh": "bin/gh"}, Wrap: map[string]string{"gh": "gh-shim.sh"}},
			`install_artifact 'gh' '2.102.0' 'https://example.com/gh.tar.gz' sha256 '` + digest + `' tar.gz "$tool_dir/"'gh-2.102.0' "$bin_dir" 'gh.real' 'bin/gh'`,
		},
		{
			"deb dependency without bins",
			Artifact{Name: "git-man", Version: "2.56.0", URL: "https://example.com/git-man.deb", SHA256: digest, Format: Deb},
			`install_artifact 'git-man' '2.56.0' 'https://example.com/git-man.deb' sha256 '` + digest + `' deb "$tool_dir/"'git-man-2.56.0' "$bin_dir"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := installCall(tt.artifact, "tool_dir", "bin_dir"); got != tt.want {
				t.Errorf("installCall =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

func TestVerifyCalls(t *testing.T) {
	artifact := Artifact{Name: "uv", Version: "0.1.0", URL: "https://example.com/uv.tar.gz", SHA256: digest, Format: TarGz, Bins: map[string]string{"uvx": "uv/uvx", "uv": "uv/uv"}, Verify: []string{"--version"}}
	want := []string{
		`verify_pin "$system_tool_dir/"'uv-0.1.0' '` + digest + `'`,
		`verify_link "$system_bin_dir/"'uv' "$system_tool_dir/"'uv-0.1.0/uv/uv' '--version'`,
		`verify_link "$system_bin_dir/"'uvx' "$system_tool_dir/"'uv-0.1.0/uv/uvx' '--version'`,
	}
	if got := verifyCalls(artifact, "system_tool_dir", "system_bin_dir"); !slices.Equal(got, want) {
		t.Errorf("verifyCalls =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestProbedCalls(t *testing.T) {
	tests := []struct {
		name     string
		artifact Artifact
		want     []string
	}{
		{
			name:     "versioned tarball",
			artifact: Artifact{Name: "uv", Version: "0.1.0", URL: "https://example.com/uv.tar.gz", SHA256: digest, Format: TarGz, Bins: map[string]string{"uvx": "uv/uvx", "uv": "uv/uv"}, Verify: []string{"--version"}},
			want: []string{
				`verify_pin "$system_tool_dir/"'uv-0.1.0' '` + digest + `'`,
				`verify_link "$system_bin_dir/"'uv' "$system_tool_dir/"'uv-0.1.0/uv/uv'`,
				`probe "$system_bin_dir/"'uv' '--version'`,
				`verify_link "$system_bin_dir/"'uvx' "$system_tool_dir/"'uv-0.1.0/uv/uvx'`,
				`probe "$system_bin_dir/"'uvx' '--version'`,
			},
		},
		{
			name:     "wrapped tarball",
			artifact: Artifact{Name: "gh", Version: "2.102.0", URL: "https://example.com/gh.tar.gz", SHA256: digest, Format: TarGz, Bins: map[string]string{"gh": "bin/gh"}, Wrap: map[string]string{"gh": "gh-shim.sh"}, Verify: []string{"--version"}},
			want: []string{
				`verify_pin "$system_tool_dir/"'gh-2.102.0' '` + digest + `'`,
				`verify_link "$system_bin_dir/"'gh.real' "$system_tool_dir/"'gh-2.102.0/bin/gh'`,
				`probe "$system_bin_dir/"'gh.real' '--version'`,
				`verify_wrapper "$system_bin_dir/"'gh'`,
			},
		},
		{
			name:     "deb without verify arguments",
			artifact: Artifact{Name: "orca", Version: "1.4.215", URL: "https://example.com/orca.deb", SHA512: digest + digest, Format: Deb, Bins: map[string]string{"orca": "/opt/Orca/orca-ide"}},
			want: []string{
				`verify_pin "$system_tool_dir/"'orca-1.4.215' '` + digest + digest + `'`,
				`verify_link "$system_bin_dir/"'orca' '/opt/Orca/orca-ide'`,
				`probe "$system_bin_dir/"'orca'`,
			},
		},
		{
			name:     "deb dependency without bins",
			artifact: Artifact{Name: "git-man", Version: "2.56.0", URL: "https://example.com/git-man.deb", SHA256: digest, Format: Deb},
			want:     []string{`verify_pin "$system_tool_dir/"'git-man-2.56.0' '` + digest + `'`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := probedCalls(tt.artifact, "system_tool_dir", "system_bin_dir"); !slices.Equal(got, tt.want) {
				t.Errorf("probedCalls =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}

func TestRenderScopesProfileTools(t *testing.T) {
	inventory := validInventory()
	agents, err := Render(inventory, "agents")
	if err != nil {
		t.Fatalf("Render agents: %v", err)
	}
	stack, err := Render(inventory, "stack")
	if err != nil {
		t.Fatalf("Render stack: %v", err)
	}
	kind := `queue_artifact install_artifact 'kind' '0.29.0'`
	if bytes.Contains(agents.Plugins, []byte(kind)) {
		t.Errorf("agents plugins.sh installs kind")
	}
	if !bytes.Contains(stack.Plugins, []byte(kind)) {
		t.Errorf("stack plugins.sh does not install kind")
	}
	packKind := `  pack_path required "$user_home/"'.local/share/cc-remote/tools/kind-0.29.0'` + "\n"
	if bytes.Contains(agents.ProvisionScript, []byte(packKind)) {
		t.Errorf("agents provision.sh packs kind")
	}
	if !bytes.Equal(bytes.Replace(stack.ProvisionScript, []byte(packKind), nil, 1), agents.ProvisionScript) {
		t.Errorf("provision.sh differs between profiles beyond packing kind")
	}
	if agents.Fingerprint() == stack.Fingerprint() {
		t.Errorf("profiles with different tools share fingerprint %s", agents.Fingerprint())
	}
	if !slices.Equal(stack.Env, []string{"PORT"}) {
		t.Errorf("Env = %v, want [PORT]", stack.Env)
	}
}

func TestRenderInstallsCodexHooksWithoutACodexRuntime(t *testing.T) {
	inventory := validInventory()
	inventory.CodexRuntime = nil
	scripts, err := Render(inventory, "agents")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !bytes.Contains(scripts.Plugins, []byte("\n  install_codex_hooks\n")) {
		t.Error("plugins.sh skips the Codex hooks install when the inventory pins no Codex runtime")
	}
	if !bytes.Contains(scripts.ProvisionScript, []byte("\npack_codex_hooks() {")) {
		t.Error("provision.sh packs no Codex hooks when the inventory pins no Codex runtime")
	}
}

func TestRenderPluginsServicesAndEnv(t *testing.T) {
	scripts, err := Render(validInventory(), "agents")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	for _, want := range []string{
		`  require_env 'PORT'`,
		`  claude_env 'DOMAIN' "example.com"`,
		`  executable="$(plugin_path "$plugins" 'hooks@market')/"'bin/hooks'`,
		`  service 'hooks' env "URL=http://127.0.0.1:${PORT}" "$executable" 'serve'`,
		`  executable="$(command -v 'cookiesync')"`,
		`  checkout 'market' 'owner/market' '` + commit + `' public`,
		`  install_uv_launcher 'example-tool' '3.13' 'example-tool[cli] @ git+file://'"$marketplace_dir"'/market@` + commit + `'`,
		`  verify_uv_launcher 'example-tool' '3.13' 'example-tool[cli] @ git+file://'"$marketplace_dir"'/market@` + commit + `'`,
		`  install_captain_hook '1.0.0' 'https://example.com/hook.tar.gz' '` + digest + `'`,
		`  synckit_state '` + digest + `'`,
		"hooks@market 1.0.0\nPINS",
	} {
		if !bytes.Contains(scripts.Plugins, []byte(want+"\n")) {
			t.Errorf("plugins.sh lacks line %q", want)
		}
	}
	if want := "  mkdir -p ~/.example\n"; !bytes.Contains(scripts.Plugins, []byte(want)) {
		t.Errorf("plugins.sh lacks the configure step %q", want)
	}
	if want := "  (\n    cd \"$HOME\"\n    mkdir -p ~/.cache/example\n  )\n  install_codex_hooks\n  local link_check=spelling\n  verify_user\n}\n"; !bytes.Contains(scripts.Plugins, []byte(want)) {
		t.Errorf("plugins.sh lacks the prepare block %q", want)
	}
	if want := "  local stamp=\"${1:?publish needs the ready stamp}\"\n  verify_system\n  verify_user_links\n  mkdir -p \"$state_dir\"\n"; !bytes.Contains(scripts.Plugins, []byte(want)) {
		t.Errorf("plugins.sh lacks the publish checks %q", want)
	}
}

func TestRenderExposesPayloadTrees(t *testing.T) {
	inventory := validInventory()
	inventory.Claude.Marketplaces = append(inventory.Claude.Marketplaces, Marketplace{Name: "secret", GitHub: "owner/secret", Ref: commit, Private: true})
	inventory.Claude.Plugins = append(inventory.Claude.Plugins, Plugin{ID: "vault@secret", Version: "2.0.0"})
	scripts, err := Render(inventory, "agents")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	system := `  expose link required '/opt/cc-remote/tools/uv-0.1.0'
  expose link required '/opt/cc-remote/tools/claude-2.0.0'
  expose link required '/opt/cc-remote/tools/codex-0.2.0'
  expose link required '/opt/uv/tools/cc-transcript'
  expose copy required '/usr/local/bin/cc-transcript'
  expose link required '/opt/uv/python'
  drain_artifacts
}
`
	pack := `  version="$(os_version)"
  check_codex_config "$user_home/.codex/config.toml"
  pack_path required '/opt/cc-remote/tools/uv-0.1.0'
  pack_path required '/opt/cc-remote/tools/claude-2.0.0'
  pack_path required '/opt/cc-remote/tools/codex-0.2.0'
  pack_path required '/opt/uv/tools/cc-transcript'
  pack_path required '/usr/local/bin/cc-transcript'
  pack_path required '/opt/uv/python'
  pack_path required "$user_home/"'.local/share/cc-remote/tools/jq-1.8.2'
  pack_path required "$user_home/"'.local/share/cc-remote/tools/cookiesync-0.30.0'
  pack_path required "$user_home/"'.local/share/cc-remote/marketplaces/market'
  pack_path required "$user_home/"'.local/share/cc-remote/marketplaces/secret'
  pack_path required "$user_home/"'.claude/plugins/cache/market/hooks/1.0.0'
  pack_path required "$user_home/"'.claude/plugins/cache/secret/vault/2.0.0'
  pack_path required "$user_home/"'.claude/plugins/installed_plugins.json'
  pack_path required "$user_home/"'.claude/plugins/known_marketplaces.json'
  pack_path required "$user_home/"'.claude/settings.json'
  pack_path required "$user_home/"'.cache/codex-runtimes/codex-primary-runtime'
  pack_path required "$user_home/"'.codex/config.toml'
  pack_path required "$user_home/"'.codex/plugins/cache/openai-primary-runtime'
  pack_codex_hooks
  pack_path required "$user_home/"'.daemonkit/tools/capt-hook/1.0.0'
  pack_path optional "$user_home/"'.local/share/uv/python'
  pack_native "$user_home/"'.claude/plugins/cache/market/hooks/1.0.0' 'bin/hooks'
  jq -n `
	for _, want := range []string{system, pack} {
		if !bytes.Contains(scripts.ProvisionScript, []byte(want)) {
			t.Errorf("provision.sh lacks\n%s", want)
		}
	}
	home := `  if [ "$#" -gt 0 ]; then
    local payload="$1"
    expose link required "$HOME/"'.local/share/cc-remote/tools/jq-1.8.2'
    expose link required "$HOME/"'.local/share/cc-remote/tools/cookiesync-0.30.0'
    expose link required "$HOME/"'.local/share/cc-remote/marketplaces/market'
    expose link required "$HOME/"'.local/share/cc-remote/marketplaces/secret'
    expose copy required "$HOME/"'.claude/plugins/cache/market/hooks/1.0.0'
    expose copy required "$HOME/"'.claude/plugins/cache/secret/vault/2.0.0'
    expose copy required "$HOME/"'.claude/plugins/installed_plugins.json'
    expose copy required "$HOME/"'.claude/plugins/known_marketplaces.json'
    expose copy required "$HOME/"'.claude/settings.json'
    expose link required "$HOME/"'.cache/codex-runtimes/codex-primary-runtime'
    expose copy required "$HOME/"'.codex/config.toml'
    expose copy required "$HOME/"'.codex/plugins/cache/openai-primary-runtime'
    expose copy optional "$HOME/"'.codex/hooks.json'
    expose children required "$HOME/"'.daemonkit/tools/capt-hook/1.0.0'
    expose link optional "$HOME/"'.local/share/uv/python'
    native_home
    expose_native "$HOME/"'.claude/plugins/cache/market/hooks/1.0.0' 'bin/hooks'
  fi
`
	stale := `  if ! grep -qxF 'market' <<< "$added_marketplaces" && stale_marketplace "$working" 'hooks@market 1.0.0'; then
    claude plugin marketplace update 'market'
  fi
  if ! grep -qxF 'secret' <<< "$added_marketplaces" && stale_marketplace "$working" 'vault@secret 2.0.0'; then
    claude plugin marketplace update 'secret'
  fi
  install_plugin 'hooks@market' '1.0.0' "$1"
  install_plugin 'vault@secret' '2.0.0' "$1"
`
	natives := `run_natives() {
  :
  native_home
  prove_native 'hooks@market' 'bin/hooks' '` + commit + `' "$HOME/"'.claude/plugins/cache/market/hooks/1.0.0'
  prepare_native 'hooks@market' 'bin/hooks' '` + commit + `' "$HOME/"'.claude/plugins/cache/market/hooks/1.0.0'
}
`
	for _, want := range []string{home, stale, natives} {
		if !bytes.Contains(scripts.Plugins, []byte(want)) {
			t.Errorf("plugins.sh lacks\n%s", want)
		}
	}
}

func TestNativesSelectsPinnedLaunchers(t *testing.T) {
	inventory := Inventory{
		Version: SchemaVersion,
		Claude: Claude{
			Marketplaces: []Marketplace{{Name: "market", GitHub: "owner/market", Ref: commit}, {Name: "official", GitHub: "owner/official", Branch: "main"}},
			Plugins: []Plugin{
				{ID: "hooks@market", Version: "1.0.0", Bins: []string{"bin/hooks", "bin/hooks-ctl"}},
				{ID: "captain-hook@market", Version: "2.0.0", Bins: []string{"bin/capt-hook"}},
				{ID: "notes@market", Version: "3.0.0"},
				{ID: "datadog@official", Version: "0.7.17", Bins: []string{"bin/dd"}},
			},
		},
		Services: []Service{
			{Name: "hooks", Plugin: "hooks@market", Command: []string{"bin/hooks", "serve"}},
			{Name: "notes", Plugin: "notes@market", Command: []string{"bin/notesd"}},
			{Name: "cookiesync", Command: []string{"cookiesync", "supervise"}},
		},
	}
	want := []native{
		{"hooks@market", commit, ".claude/plugins/cache/market/hooks/1.0.0", "bin/hooks"},
		{"hooks@market", commit, ".claude/plugins/cache/market/hooks/1.0.0", "bin/hooks-ctl"},
		{"notes@market", commit, ".claude/plugins/cache/market/notes/3.0.0", "bin/notesd"},
	}
	if got := natives(inventory); !slices.Equal(got, want) {
		t.Errorf("natives = %v, want %v", got, want)
	}
}

func TestHomeTreesForBranchMarketplacesWithoutPlugins(t *testing.T) {
	inventory := Inventory{Claude: Claude{Marketplaces: []Marketplace{{Name: "official", GitHub: "owner/official", Branch: "main"}}}}
	want := []tree{
		{exposeCopy, required, ".claude/plugins/marketplaces/official"},
		{exposeCopy, required, ".claude/plugins/known_marketplaces.json"},
		{exposeCopy, required, ".claude/settings.json"},
	}
	if got := homeTrees(inventory, nil, nil); !slices.Equal(got, want) {
		t.Errorf("homeTrees = %v, want %v", got, want)
	}
}

func TestRenderPacksClaudeSettings(t *testing.T) {
	ref := Marketplace{Name: "market", GitHub: "owner/market", Ref: commit}
	branch := Marketplace{Name: "official", GitHub: "owner/official", Branch: "main"}
	tests := []struct {
		name         string
		marketplaces []Marketplace
		plugins      []Plugin
		want         int
	}{
		{"plugins with ref marketplaces only", []Marketplace{ref}, []Plugin{{ID: "hooks@market", Version: "1.0.0"}}, 1},
		{"plugins with a branch marketplace", []Marketplace{ref, branch}, []Plugin{{ID: "hooks@market", Version: "1.0.0"}, {ID: "docs@official", Version: "2.0.0"}}, 1},
		{"branch marketplace without plugins", []Marketplace{branch}, nil, 1},
		{"ref marketplace without plugins", []Marketplace{ref}, nil, 0},
	}
	const (
		expose    = `    expose copy required "$HOME/"'.claude/settings.json'` + "\n"
		pack      = `  pack_path required "$user_home/"'.claude/settings.json'` + "\n"
		packKnown = `  pack_path required "$user_home/"'.claude/plugins/known_marketplaces.json'` + "\n"
	)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inventory := Inventory{Version: SchemaVersion, Claude: Claude{Marketplaces: tt.marketplaces, Plugins: tt.plugins}}
			scripts, err := Render(inventory, "agents")
			if err != nil {
				t.Fatalf("Render: %v", err)
			}
			if !bytes.Contains(scripts.ProvisionScript, []byte(packKnown)) {
				t.Fatalf("provision.sh lacks %q", packKnown)
			}
			if got := bytes.Count(scripts.Plugins, []byte(expose)); got != tt.want {
				t.Errorf("plugins.sh exposes settings.json %d times, want %d", got, tt.want)
			}
			if got := bytes.Count(scripts.ProvisionScript, []byte(pack)); got != tt.want {
				t.Errorf("provision.sh packs settings.json %d times, want %d", got, tt.want)
			}
		})
	}
}

func TestUVToolDir(t *testing.T) {
	tests := []struct {
		tool PythonTool
		want string
	}{
		{PythonTool{Name: "cc-transcript"}, "cc-transcript"},
		{PythonTool{Name: "writer", Package: "writer-cli"}, "writer-cli"},
		{PythonTool{Name: "writer", Package: "writer[lab,scoring]"}, "writer"},
	}
	for _, tt := range tests {
		if got := uvToolDir(tt.tool); got != tt.want {
			t.Errorf("uvToolDir(%+v) = %q, want %q", tt.tool, got, tt.want)
		}
	}
}

func TestRenderAddsProfilePrepareSteps(t *testing.T) {
	scripts, err := Render(validInventory(), "stack")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if want := "    mkdir -p ~/.cache/example\n    kind version\n  )\n"; !bytes.Contains(scripts.Plugins, []byte(want)) {
		t.Errorf("stack plugins.sh lacks the prepare steps %q", want)
	}
}

func TestRenderProvisionWithoutOptionalSections(t *testing.T) {
	inventory := Inventory{Version: SchemaVersion}
	scripts, err := Render(inventory, "agents")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	for _, absent := range []string{"managed-settings.json", "uv\" tool install", "install_artifact '"} {
		if bytes.Contains(scripts.ProvisionScript, []byte(absent)) {
			t.Errorf("empty inventory's provision.sh contains %q", absent)
		}
	}
	if _, err := RenderImage(inventory, "agents", DefaultPlatform); err == nil || err.Error() != "inventory has no image section" {
		t.Errorf("RenderImage error = %v, want no image section", err)
	}
}

func TestFingerprintFormat(t *testing.T) {
	scripts := Scripts{ProvisionScript: []byte("A"), Plugins: []byte("BC")}
	sum := sha256.Sum256([]byte("cc-remote/tools/v1\nprovision.sh 1\nAplugins.sh 2\nBC"))
	if got, want := scripts.Fingerprint(), hex.EncodeToString(sum[:]); got != want {
		t.Errorf("Scripts.Fingerprint = %s, want %s", got, want)
	}
	context := Context{Platform: "linux/arm64", Dockerfile: []byte("D"), Provision: []byte("A"), Start: []byte("S"), Plugins: []byte("P"), Finalize: []byte("F"), Manifest: []byte("M")}
	sum = sha256.Sum256([]byte("cc-remote/image/v1\nDockerfile 1\nDprovision.sh 1\nAstart.sh 1\nSplugins.sh 1\nPfinalize.sh 1\nFbaked.json 1\nM"))
	if got, want := context.Fingerprint(), hex.EncodeToString(sum[:]); got != want {
		t.Errorf("Context.Fingerprint = %s, want %s", got, want)
	}
	sum = sha256.Sum256([]byte("cc-remote/image-inputs/v1\nDockerfile 1\nDprovision.sh 1\nAstart.sh 1\nSplugins.sh 1\nPfinalize.sh 1\nFplatform 11\nlinux/arm64"))
	if got, want := context.Inputs(), hex.EncodeToString(sum[:]); got != want {
		t.Errorf("Context.Inputs = %s, want %s", got, want)
	}
}

func TestStamp(t *testing.T) {
	scripts := Scripts{ProvisionScript: []byte("A"), Plugins: []byte("BC")}
	image := Context{Dockerfile: []byte("D"), Provision: []byte("A"), Start: []byte("S")}
	tools, img := scripts.Fingerprint(), image.Fingerprint()
	packages := strings.Repeat("cd", 32)
	tests := []struct {
		name     string
		image    *Context
		payload  string
		packages string
		framed   string
	}{
		{"tools only", nil, "", "", "tools 64\n" + tools},
		{"an image", &image, "", "", "tools 64\n" + tools + "image 64\n" + img},
		{"a payload", nil, digest, "", "tools 64\n" + tools + "payload 64\n" + digest},
		{"a payload and its packages archive", nil, digest, packages, "tools 64\n" + tools + "payload 64\n" + digest + "packages 64\n" + packages},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sum := sha256.Sum256([]byte("cc-remote/ready/v1\n" + tt.framed))
			if got, want := Stamp(scripts, tt.image, tt.payload, tt.packages), hex.EncodeToString(sum[:]); got != want {
				t.Errorf("Stamp = %s, want %s", got, want)
			}
		})
	}
}

func TestFingerprintsTrackTheirInputs(t *testing.T) {
	base := fingerprints(t, validInventory())
	if again := fingerprints(t, validInventory()); again != base {
		t.Fatalf("fingerprints are not deterministic: %v then %v", base, again)
	}
	tests := []struct {
		name               string
		mutate             func(*Inventory)
		toolsMove, imgMove bool
	}{
		{"user tool digest", func(i *Inventory) { i.Tools[0].SHA256 = strings.Repeat("3", 64) }, true, true},
		{"user tool version", func(i *Inventory) { i.Tools[0].Version = "1.8.3" }, true, true},
		{"system tool version", func(i *Inventory) { i.System[1].Version = "2.0.1" }, true, true},
		{"plugin version", func(i *Inventory) { i.Claude.Plugins[0].Version = "1.0.1" }, true, true},
		{"marketplace ref", func(i *Inventory) { i.Claude.Marketplaces[0].Ref = strings.Repeat("4", 40) }, true, true},
		{"private marketplace", func(i *Inventory) { i.Claude.Marketplaces[0].Private = true }, true, true},
		{"captain hook version", func(i *Inventory) { i.CaptainHook.Version = "1.0.1" }, true, true},
		{"image user", func(i *Inventory) { i.Image.User = "dev" }, false, true},
		{"image base", func(i *Inventory) { i.Image.Base = "ubuntu:26.04@sha256:" + strings.Repeat("5", 64) }, false, true},
		{"image name", func(i *Inventory) { i.Image.Name = "other" }, false, false},
		{"image layer", func(i *Inventory) { i.Image.Layer = append(i.Image.Layer, "RUN true") }, false, true},
		{"prepare step", func(i *Inventory) { i.Prepare = []string{"true"} }, true, true},
		{"apt payload", func(i *Inventory) { i.Apt.Payload = &AptPayload{Closure: []string{"libnss3"}} }, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inventory := validInventory()
			tt.mutate(&inventory)
			got := fingerprints(t, inventory)
			if moved := got.tools != base.tools; moved != tt.toolsMove {
				t.Errorf("tool fingerprint moved = %v, want %v", moved, tt.toolsMove)
			}
			if moved := got.image != base.image; moved != tt.imgMove {
				t.Errorf("image fingerprint moved = %v, want %v", moved, tt.imgMove)
			}
			if moved := got.stamp != base.stamp; moved != tt.toolsMove {
				t.Errorf("Sprites ready stamp moved = %v, want %v", moved, tt.toolsMove)
			}
		})
	}
}

func TestOnlyAnAptPayloadRendersTheClosure(t *testing.T) {
	plain := validInventory()
	plain.Python.System[0].Verify = []string{"--version"}
	payload := validInventory()
	payload.Python.System[0].Verify = []string{"--version"}
	payload.System = append(payload.System, Artifact{Name: "orca", Version: "1.4.215", URL: "https://example.com/orca.deb", SHA512: digest + digest, Format: Deb, Bins: map[string]string{"orca": "/opt/Orca/orca-ide"}})
	payload.Apt.Payload = &AptPayload{Resident: []string{"bubblewrap"}, Closure: []string{"libnss3"}, Bins: []string{"certutil"}, Projections: []string{"/usr/share/X11/xkb"}}
	for name, inv := range map[string]Inventory{"plain": plain, "image": payload} {
		scripts, err := Render(inv, "agents")
		if err != nil {
			t.Fatalf("Render %s: %v", name, err)
		}
		context, err := RenderImage(inv, "agents", DefaultPlatform)
		if err != nil {
			t.Fatalf("RenderImage %s: %v", name, err)
		}
		for _, rendered := range [][]byte{context.Provision, context.Dockerfile, context.Plugins} {
			if bytes.Contains(rendered, []byte("closure")) || bytes.Contains(rendered, []byte("nosuid")) {
				t.Errorf("the %s image context renders the closure", name)
			}
		}
		if name == "plain" {
			for _, rendered := range [][]byte{scripts.ProvisionScript, scripts.Plugins} {
				if bytes.Contains(rendered, []byte("closure")) || bytes.Contains(rendered, []byte("nosuid")) || bytes.Contains(rendered, []byte("loader")) {
					t.Errorf("an inventory without apt.payload renders the closure")
				}
			}
			if !bytes.Contains(scripts.ProvisionScript, []byte("mount -t squashfs -o ro,loop ")) || !bytes.Contains(scripts.ProvisionScript, []byte("  packages) provision_packages ;;\n")) {
				t.Errorf("an inventory without apt.payload changed the payload mount or the packages phase")
			}
			if !bytes.Contains(scripts.ProvisionScript, []byte("  verify_bin 'cc-transcript' '--version'\n}\n")) || !bytes.Contains(scripts.Plugins, []byte("  install_codex_hooks\n  local link_check=spelling\n  verify_user\n}\n")) || !bytes.Contains(scripts.Plugins, []byte("  verify_system\n  verify_user_links\n  mkdir -p \"$state_dir\"\n")) {
				t.Errorf("an inventory without apt.payload deferred its executable probes")
			}
			for _, rendered := range [][]byte{scripts.ProvisionScript, scripts.Plugins, context.Provision} {
				if !bytes.Contains(rendered, []byte("      deb) deb_artifacts+=(\"$download\") ;;\n")) || bytes.Contains(rendered, []byte("record_deb")) {
					t.Errorf("an inventory without apt.payload records deb packages")
				}
			}
		}
	}
	with, err := Render(payload, "agents")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"closure_packages=('libnss3')\n",
		"eatmydata_package=libeatmydata1\nman_db_auto_update=/var/lib/man-db/auto-update\n",
		"  printf '%s\\n' \"$eatmydata_package\" 'bubblewrap'\n",
		"    unpack_eatmydata \"$manifest\"\n    LD_PRELOAD=\"$eatmydata\" without_man_db_auto_update apt-get install -y -qq \"${deb_flags[@]}\" --no-install-recommends ",
		"    apt-get install -y -qq --no-install-recommends --no-upgrade \"${packages[@]}\" \"$eatmydata_package\" 'bubblewrap' > /dev/null\n",
		"    deb_seeds=\"$build_dir/seeds\"\n    resident_packages \"${packages[@]}\" > \"$deb_seeds\"\n",
		"      deb) deb_artifacts+=(\"$download\") ;;\n",
		"  if [ \"$mode\" = resident ]; then\n    without_man_db_auto_update dpkg --force-unsafe-io -i \"${deb_artifacts[@]}\" > /dev/null\n  else\n    apt-get install -y -qq \"${deb_artifacts[@]}\" > /dev/null\n  fi\n",
		"record_deb() {\n  local package\n  package=\"$(dpkg-deb -f \"$1\" Package)\" || exit\n",
		"  if [ \"$mode\" = full ]; then\n    installed_packages > \"$build_dir/packages.after\"\n  else\n    listing=\"$(installed_packages)\" || {\n",
		"  local link_check=spelling\n  verify_pin \"$tool_dir/\"'uv-0.1.0' ",
		"  verify_bin 'cc-transcript'\n}\n",
		"  expose link required '/opt/cc-remote/closure'\n  expose copy required '/usr/local/bin/certutil'\n  expose copy optional '/usr/local/share/mime'\n  expose copy optional '/usr/local/share/glib-2.0/schemas'\n  expose copy optional '/usr/local/share/icons'\n",
		"  closure_link \"$closure_root\" \"$payload$closure_root\"\n  closure_link '/usr/local/bin/certutil' \"$closure_root/\"'usr/bin/certutil'\n  if [ -d \"$closure_root/\"'usr/share/mime' ]; then\n    closure_link '/usr/local/share/mime' \"$closure_root/\"'usr/share/mime'\n  fi\n",
		"  closure_project '/usr/share/X11/xkb'\n  write_conf \"$closure_loader_conf\"",
		"mount -t squashfs -o ro,nosuid,nodev,loop \"$image\" \"$dir\"\n  fi\n  echo \"$boot\" > \"$image.boot\"\ndone\nif [ -e /var/lib/cc-remote/closure.registered ]; then\n  flock /var/lib/cc-remote/ldconfig.lock ldconfig\nfi\nSH\n",
		"  pack_path required '/opt/cc-remote/closure'\n  pack_path required '/usr/local/bin/certutil'\n  pack_path optional '/usr/local/share/mime'\n",
		"  packages) provision_packages \"${2:-}\" \"${3:-}\" ;;\n  loader) provision_loader ;;\n",
		"  payload) provision_payload \"${2:-}\" \"${3:-}\" \"${4:-}\" ;;\n",
		"debs_dir=/var/lib/cc-remote/build/resident\npackages_pack=/var/lib/cc-remote/build/packages.tar\npackages_store=/var/lib/cc-remote/packages\n",
		"  tar -C \"$debs_dir\" --numeric-owner -cf \"$packages_pack\" .\n",
	} {
		if !bytes.Contains(with.ProvisionScript, []byte(want)) {
			t.Errorf("provision.sh with apt.payload lacks\n%s", want)
		}
	}
	if installed, recorded := bytes.Index(with.ProvisionScript, []byte("--- Installing orca 1.4.215")), bytes.Index(with.ProvisionScript, []byte("\"$build_dir/packages.after\"")); installed < 0 || recorded < installed {
		t.Errorf("provision.sh with apt.payload records the transaction at %d, before the deb install at %d", recorded, installed)
	}
	for _, want := range []string{
		"  verify_closure_bin 'certutil'\n",
		"  local link_check=spelling\n  verify_user_links\n}\n",
		"  verify_system\n  verify_user\n  mkdir -p \"$state_dir\"\n",
		"  local stamp=\"${1:?publish needs the ready stamp}\"\n  local link_check=resolved\n  verify_system\n  verify_user\n",
		"    verify_link \"$system_bin_dir/$1\" \"$closure_root/usr/bin/$1\"\n    probe \"$system_bin_dir/$1\"\n    verify_loader \"$system_bin_dir/$1\"\n",
		"  progress 'python_system:cc-transcript'\n  verify_bin 'cc-transcript'\n  probe 'cc-transcript' '--version'\n",
		"  verify_link \"$system_bin_dir/\"'uv' \"$system_tool_dir/\"'uv-0.1.0/uv/uv'\n  probe \"$system_bin_dir/\"'uv'\n",
		"  verify_link \"$system_bin_dir/\"'orca' '/opt/Orca/orca-ide'\n  probe \"$system_bin_dir/\"'orca'\n",
		"  verify_link \"$bin_dir/\"'claude' \"$system_bin_dir/\"'claude'\n  probe \"$bin_dir/\"'claude'\n",
		"recorded_source() {\n  marketplace_source \"$known\" \"$1\"\n}\n",
		"'pdf'\n  local known\n  known=\"$(claude_json plugin marketplace list --json)\" || exit\n  checkout 'market' ",
		"'$1 == id && $2 \" \" $3 \" \" $4 == want { found = 1 } END { exit !found }' <<< \"$codex_plugins\"\n}\n",
	} {
		if !bytes.Contains(with.Plugins, []byte(want)) {
			t.Errorf("plugins.sh with apt.payload lacks\n%s", want)
		}
	}
	if listings := bytes.Count(with.Plugins, []byte("  local codex_plugins\n  codex_plugins=\"$(codex plugin list)\" || exit\n  for plugin in \"$@\"; do\n")); listings != 2 || bytes.Contains(with.Plugins, []byte("codex plugin list |")) {
		t.Errorf("plugins.sh with apt.payload lists the Codex plugins %d times before its loops, want once in the install and once in the verify", listings)
	}
	without, err := Render(plain, "agents")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(without.Plugins, []byte("recorded_source() {\n  local known\n  known=\"$(claude_json plugin marketplace list --json)\" || exit\n")) || bytes.Contains(without.Plugins, []byte("codex_plugins")) || !bytes.Contains(without.Plugins, []byte("  codex plugin list | awk ")) {
		t.Errorf("an inventory without apt.payload changed its marketplace or Codex plugin listings")
	}
}

func TestPayloadPluginsRecordEachVerifyProbeByName(t *testing.T) {
	payload := validInventory()
	payload.Apt.Payload = &AptPayload{Closure: []string{"libnss3"}, Bins: []string{"certutil", "fc-match"}, Fonts: []string{"Noto Sans CJK JP"}, Consumers: []string{".agent-browser/chrome", "/opt/cc-remote/tools/office/soffice.bin"}}
	scripts, err := Render(payload, "agents")
	if err != nil {
		t.Fatal(err)
	}
	if want := "progress() {\n  mkdir -p \"$state_dir\"\n  printf '%s\\n' \"$1\" > \"$state_dir/verify-progress.partial\"\n  mv -f \"$state_dir/verify-progress.partial\" \"$state_dir/verify-progress\"\n}\n"; !bytes.Contains(scripts.Plugins, []byte(want)) {
		t.Errorf("plugins.sh with apt.payload lacks\n%s", want)
	}
	want := []string{
		"system:uv", "system:claude", "system:codex", "python_system:cc-transcript",
		"closure_bin:certutil", "closure_bin:fc-match", "consumer:0", "consumer:1", "font:0",
		"tool:jq", "tool:cookiesync", "link:claude",
		"marketplaces", "marketplace:market", "plugins", "plugin:hooks@market", "python_user:example-tool", "codex_runtime", "captain_hook",
	}
	probe := regexp.MustCompile(`^  (verify_[a-z_]+ |known="\$\(claude_json |plugins="\$\(claude_json )`)
	name := regexp.MustCompile(`^[a-z][a-z_]*(:[A-Za-z0-9][A-Za-z0-9._@-]{0,127})?$`)
	lines := strings.Split(string(scripts.Plugins), "\n")
	names := make([]string, 0, len(want))
	for i, line := range lines {
		word, ok := strings.CutPrefix(line, "  progress ")
		if !ok {
			continue
		}
		recorded := strings.Trim(word, "'")
		if !name.MatchString(recorded) {
			t.Errorf("progress %q is not a probe name", word)
		}
		if !probe.MatchString(lines[i+1]) {
			t.Errorf("progress %s precedes %q, which is no probe", word, lines[i+1])
		}
		names = append(names, recorded)
	}
	if !slices.Equal(names, want) {
		t.Errorf("progress names = %q, want %q", names, want)
	}
	plain, err := Render(validInventory(), "agents")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(plain.Plugins, []byte("progress")) {
		t.Errorf("an inventory without apt.payload records verify progress")
	}
}

type fingerprintSet struct{ tools, image, stamp string }

func fingerprints(t *testing.T, inventory Inventory) fingerprintSet {
	t.Helper()
	scripts, err := Render(inventory, "agents")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	context, err := RenderImage(inventory, "agents", DefaultPlatform)
	if err != nil {
		t.Fatalf("RenderImage: %v", err)
	}
	return fingerprintSet{scripts.Fingerprint(), context.Fingerprint(), Stamp(scripts, nil, digest, "")}
}

func TestRenderImageDockerfile(t *testing.T) {
	context, err := RenderImage(validInventory(), "agents", DefaultPlatform)
	if err != nil {
		t.Fatalf("RenderImage: %v", err)
	}
	want := "FROM ubuntu:24.04@sha256:" + digest + ` AS system

RUN useradd -m -s /bin/bash agent
COPY provision.sh start.sh plugins.sh finalize.sh baked.json /tmp/cc-remote/
RUN bash /tmp/cc-remote/provision.sh packages \
    && bash /tmp/cc-remote/provision.sh tools \
    && install -m 0755 /tmp/cc-remote/start.sh /usr/local/bin/cc-remote-start \
    && rm -f /etc/ssh/ssh_host_* \
    && bash /tmp/cc-remote/finalize.sh system /
ENV LANG=C.UTF-8

FROM system AS home
RUN install -d -o agent -g agent -m 0700 /home/agent/.cc-remote \
    && install -o agent -g agent -m 0600 /tmp/cc-remote/plugins.sh /home/agent/.cc-remote/plugins.sh \
    && { echo; } | runuser -u agent -- env HOME=/home/agent bash /home/agent/.cc-remote/plugins.sh install \
    && runuser -u agent -- env HOME=/home/agent bash /home/agent/.cc-remote/plugins.sh natives \
    && bash /tmp/cc-remote/finalize.sh home /home/agent \
    && install -D -m 0644 /tmp/cc-remote/baked.json /opt/cc-remote/baked.json \
    && rm -rf /tmp/cc-remote

FROM home AS rest
RUN rm -rf /home/agent/.cache/codex-runtimes /home/agent/.local/share/cc-remote/tools

FROM system
RUN rm -rf /tmp/cc-remote
COPY --from=rest /home/agent /home/agent
COPY --from=rest /opt/cc-remote/baked.json /opt/cc-remote/baked.json
COPY --from=home --chown=agent:agent /home/agent/.cache/codex-runtimes /home/agent/.cache/codex-runtimes
COPY --from=home --chown=agent:agent /home/agent/.local/share/cc-remote/tools /home/agent/.local/share/cc-remote/tools

USER agent
ENV PATH=/home/agent/.local/bin:${PATH}
`
	if got := string(context.Dockerfile); got != want {
		t.Errorf("Dockerfile =\n%s\nwant\n%s", got, want)
	}
	inventory := validInventory()
	inventory.Claude.Marketplaces[0].Private = true
	private, err := RenderImage(inventory, "agents", DefaultPlatform)
	if err != nil {
		t.Fatalf("RenderImage: %v", err)
	}
	for _, line := range []string{
		"RUN --mount=type=secret,id=github-token,required=true install -d -o agent -g agent -m 0700 /home/agent/.cc-remote \\\n",
		"    && { cat /run/secrets/github-token; echo; } | runuser -u agent -- env HOME=/home/agent bash /home/agent/.cc-remote/plugins.sh install \\\n",
	} {
		if !strings.Contains(string(private.Dockerfile), line) {
			t.Errorf("the private Dockerfile lacks %q:\n%s", line, private.Dockerfile)
		}
	}
	if !private.Private || context.Private {
		t.Errorf("Private = %t for the private inventory and %t for the public one", private.Private, context.Private)
	}
	scripts, err := Render(validInventory(), "agents")
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	beforeHooks, hooks, found := strings.Cut(string(scripts.ProvisionScript), "captain_codex_pin() {\n")
	if !found {
		t.Fatal("the user provision script has no Codex hook capture helpers")
	}
	_, pack, found := strings.Cut(hooks, "\nprovision_pack() {\n")
	if !found {
		t.Fatal("the user provision script has no pack function after its hook helpers")
	}
	var system []string
	for line := range strings.Lines(beforeHooks + "provision_pack() {\n" + pack) {
		if line != "  pack_codex_hooks\n" && line != "  check_codex_config \"$user_home/.codex/config.toml\"\n" && ((!strings.HasPrefix(line, "  pack_path ") && !strings.HasPrefix(line, "  pack_native ")) || !strings.Contains(line, `"$user_home/"`)) {
			system = append(system, line)
		}
	}
	if got, want := string(context.Provision), strings.Join(system, ""); got != want {
		t.Errorf("the image context's provision.sh is not the rendered one without its user-home packing:\n%s", got)
	}
}

func TestNoPayloadRendersMatchPinnedTemplates(t *testing.T) {
	const serviceCreate = `measure() {
  local sum
  sum="$(sha256sum < "$1")"
  printf '%s bytes sha256 %s' "$(wc -c < "$1")" "${sum%% *}"
}

create_service() {
  local name="$1" out err status http=unknown
  shift
  out="$(mktemp "$tmp_dir/service.XXXXXX")"
  err="$(mktemp "$tmp_dir/service.XXXXXX")"
  if create_sprite_service "cc-remote-$name" --cmd "$state_dir/supervise.py" --args "$name" "$@" --duration 1ms --no-stream > "$out" 2> "$err"; then
    cat "$out"
    cat "$err" >&2
    rm -f "$out" "$err"
  else
    status=$?
    if [ "$status" -eq 22 ] && [ "$(grep -c '^curl: (22) The requested URL returned error: [0-9][0-9][0-9]$' "$err")" -eq 1 ]; then
      http="$(sed -n 's/^curl: (22) The requested URL returned error: \([0-9][0-9][0-9]\)$/\1/p' "$err")"
    fi
    printf 'cc-remote: sprite-env services create cc-remote-%s exited %s; HTTP status %s; response body %s; stderr %s; response and stderr text withheld\n' "$name" "$status" "$http" "$(measure "$out")" "$(measure "$err")" >&2
    rm -f "$out" "$err"
    return "$status"
  fi
}`
	const goCaches = `home_go_cache() {
  case "$(go env "$1")" in
    "$HOME"/*) ;;
    *) go env -w "$1=$2" ;;
  esac
}

go_caches() {
  if ! command -v go > /dev/null; then
    return
  fi
  if command -v sprite-env > /dev/null; then
    mkdir -p "$root_cache_dir" 2> /dev/null || sudo -n install -d -m 1777 "$root_cache_dir"
    mkdir -p "$root_cache_dir/go-mod" "$HOME/.cache/go-build" "$HOME/.cache/go-tmp"
    go env -w GOMODCACHE="$root_cache_dir/go-mod" GOCACHE="$HOME/.cache/go-build" GOTMPDIR="$HOME/.cache/go-tmp"
    return
  fi
  home_go_cache GOMODCACHE "$HOME/.cache/go-mod"
  home_go_cache GOCACHE "$HOME/.cache/go-build"
}

mise_data() {
  if command -v sprite-env > /dev/null && [ ! -d "$HOME/.local/share/mise" ]; then
    mkdir -p "$root_cache_dir" 2> /dev/null || sudo -n install -d -m 1777 "$root_cache_dir"
    mkdir -p "$root_cache_dir/mise" "$HOME/.local/share"
    ln -sfnT "$root_cache_dir/mise" "$HOME/.local/share/mise"
  fi
}`
	const localizePlugins = `localize_plugins() {
  local market="$1" repo="$2" access="$3" dir="$marketplace_dir/$1" manifest localized id name url path ref unpacked
  shift 3
  [ -f "$dir/.claude-plugin/marketplace.json" ] || return 0
  manifest="$(cat "$dir/.claude-plugin/marketplace.json")" || exit
  localized="$manifest"
  for id in "$@"; do
    [ "${id#*@}" = "$market" ] || continue
    name="${id%@*}"
    IFS=$'\t' read -r url path ref < <(jq -r --arg name "$name" '.plugins[] | select(.name == $name and (.source | type) == "object" and .source.source == "git-subdir") | [.source.url, .source.path, .source.ref] | @tsv' <<< "$manifest") || continue
    case "$url" in
      "https://github.com/$repo" | "https://github.com/$repo.git") ;;
      *) continue ;;
    esac
    if [ "$access" = private ]; then
      with_github_token git -C "$dir" fetch -q --depth 1 "https://github.com/$repo.git" "$ref"
    else
      git -C "$dir" fetch -q --depth 1 "https://github.com/$repo.git" "$ref"
    fi
    unpacked="$dir/.cc-remote-plugins/$name"
    rm -rf "$unpacked"
    mkdir -p "$unpacked"
    git -C "$dir" archive "FETCH_HEAD:$path" | tar -x -C "$unpacked"
    manifest="$(jq --arg name "$name" '.plugins |= map(if .name == $name then .source = "./.cc-remote-plugins/\($name)" else . end)' <<< "$manifest")"
  done
  if [ "$manifest" != "$localized" ]; then
    printf '%s\n' "$manifest" > "$dir/.claude-plugin/marketplace.json"
  fi
}`
	checkoutLine := regexp.MustCompile(`(?m)^(  checkout ('[^']*') ('[^']*') '[^']*' (public|private))$`)
	before := os.DirFS("testdata/ddfe484")
	files := []string{"artifacts.sh", "provision.sh", "plugins.sh", "supervise.py", "namespace/Dockerfile"}
	for name, inv := range map[string]Inventory{"full": validInventory(), "bare": {Version: SchemaVersion}} {
		t.Run(name, func(t *testing.T) {
			old, err := parseFrom(before, inv, files...)
			if err != nil {
				t.Fatal(err)
			}
			now, err := parse(inv)
			if err != nil {
				t.Fatal(err)
			}
			renders := []struct {
				template string
				data     any
			}{{"provision.sh", newView(inv, "agents")}, {"plugins.sh", newView(inv, "agents")}, {"provision.sh", newSystemView(inv)}}
			for _, r := range renders {
				want, err := execute(old, r.template, r.data)
				if err != nil {
					t.Fatalf("render %s from ddfe484: %v", r.template, err)
				}
				want = []byte(strings.NewReplacer(
					"prerequisites=(ca-certificates curl git jq python3 unzip xz-utils)", "prerequisites=(ca-certificates curl git jq openssl python3 unzip xz-utils)",
					"for bin in curl git jq python3 unzip xz; do", "for bin in curl git jq openssl python3 unzip xz; do",
					"\nstart_services() {\n", "\n"+serviceCreate+"\n\nstart_services() {\n",
					"      if ! sprite-env services get \"cc-remote-$name\" > /dev/null 2>&1; then\n        queue_artifact sprite-env services create \"cc-remote-$name\" --cmd \"$state_dir/supervise.py\" --args \"$name\" \"${needs[@]}\" --duration 1ms --no-stream\n      fi\n", "      queue_artifact create_service \"$name\" \"${needs[@]}\"\n",
					"  if ! sprite-env services get cc-remote-payload > /dev/null 2>&1; then\n    queue_artifact sprite-env services create cc-remote-payload --cmd sudo --args \"-n,sh,-c,/opt/cc-remote/payload-mount.sh && exec sleep infinity\" --duration 1ms --no-stream\n  fi", "  queue_artifact create_sprite_service cc-remote-payload --cmd sudo --args \"-n,sh,-c,/opt/cc-remote/payload-mount.sh && exec sleep infinity\" --duration 1ms --no-stream",
					"\nartifact_pids=()\n", "\n"+remote.CreateServiceFunc("sprite-env")+"\n\nartifact_pids=()\n",
					"    fetch \"$url\" \"$download\" \"$algorithm\" \"$digest\"\n    rm -rf \"$dir\"\n", "    if [ \"$format\" = deb ]; then\n      download=\"$tmp_dir/$name-$version.deb\"\n    fi\n    fetch \"$url\" \"$download\" \"$algorithm\" \"$digest\"\n    rm -rf \"$dir\"\n",
					"      deb) apt-get install -y -qq \"$download\" > /dev/null ;;\n", "      deb) deb_artifacts+=(\"$download\") ;;\n",
					"download=\"$tmp_dir/codex-runtime.tar.xz\" plugin\n", "download=\"$tmp_dir/codex-runtime.tar.xz\" staging=\"$tmp_dir/codex-runtime\" plugin\n",
					"    rm -rf \"$codex_runtime_root\"\n    mkdir -p \"$(dirname \"$codex_runtime_root\")\"\n    tar -xJf \"$download\" -C \"$(dirname \"$codex_runtime_root\")\"\n    rm -f \"$download\"\n", "    mkdir \"$staging\"\n    tar -xJf \"$download\" -C \"$staging\"\n    rm -rf \"$codex_runtime_root\"\n    mkdir -p \"$(dirname \"$codex_runtime_root\")\"\n    mv \"$staging/$(basename \"$codex_runtime_root\")\" \"$codex_runtime_root\"\n    rm -rf \"$staging\" \"$download\"\n",
					"system_bin_dir=/usr/local/bin\n", "system_bin_dir=/usr/local/bin\nroot_cache_dir=/var/lib/cc-remote/cache\n",
					"\nclaude_env() {\n", "\n"+goCaches+"\n\nclaude_env() {\n",
					"\nrecorded_source() {\n", "\n"+localizePlugins+"\n\nrecorded_source() {\n",
					"  mkdir -p \"$bin_dir\"\n", "  mkdir -p \"$bin_dir\"\n  go_caches\n  mise_data\n",
					`select(.id == $id) | .installPath`, `select(.id == $id and .scope == "user") | .installPath`,
					`select(.id == $id) | .version`, `select(.id == $id and .scope == "user") | .version`,
					`select((.id | IN($ARGS.positional[]))`, `select(.scope == "user" and (.id | IN($ARGS.positional[]))`,
				).Replace(string(want)))
				ids := ""
				for _, plugin := range inv.Claude.Plugins {
					ids += " " + quote(plugin.ID)
				}
				want = checkoutLine.ReplaceAll(want, []byte("${1}\n  localize_plugins ${2} ${3} ${4}"+ids))
				got, err := execute(now, r.template, r.data)
				if err != nil {
					t.Fatalf("render %s: %v", r.template, err)
				}
				if !bytes.Equal(got, want) {
					t.Errorf("%s differs from the ddfe484 render plus the OpenSSL prerequisite, the service create report, the creates that count an existing service as created, the single Debian transaction, the staged Codex runtime, the Go caches, the mise data, the user-scope plugin reads and the localized git-subdir plugins for an inventory without apt.payload at %s", r.template, firstDifference(got, want))
				}
			}
		})
	}
}

func firstDifference(got, want []byte) string {
	gotLines, wantLines := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
	for i := range max(len(gotLines), len(wantLines)) {
		g, w := "<end>", "<end>"
		if i < len(gotLines) {
			g = gotLines[i]
		}
		if i < len(wantLines) {
			w = wantLines[i]
		}
		if g != w {
			return fmt.Sprintf("line %d: got %q, want %q", i+1, g, w)
		}
	}
	return "an identical line split"
}

func dockerInstructions(dockerfile []byte) []string {
	var instructions []string
	var current strings.Builder
	for line := range strings.Lines(string(dockerfile)) {
		line = strings.TrimRight(line, "\n")
		continued := strings.HasSuffix(line, "\\")
		current.WriteString(strings.TrimSuffix(line, "\\"))
		if continued {
			continue
		}
		if instruction := strings.TrimSpace(current.String()); instruction != "" {
			instructions = append(instructions, instruction)
		}
		current.Reset()
	}
	return instructions
}

func TestAnImageWithoutHeavyHomeTreesKeepsOneStage(t *testing.T) {
	inventory := validInventory()
	inventory.CodexRuntime, inventory.Tools = nil, nil
	context, err := RenderImage(inventory, "agents", DefaultPlatform)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(context.Dockerfile), "FROM "); got != 1 || strings.Contains(string(context.Dockerfile), "COPY --from") {
		t.Errorf("Dockerfile has %d stages:\n%s\nwant one stage that builds the home in place", got, context.Dockerfile)
	}
	stack, err := RenderImage(validInventory(), "stack", DefaultPlatform)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stack.Dockerfile), "\nCOPY --from=home --chown=agent:agent /home/agent/.local/share/cc-remote/tools /home/agent/.local/share/cc-remote/tools\n") {
		t.Errorf("the stack profile's tools get no layer of their own:\n%s", stack.Dockerfile)
	}
}

func TestFirstPackageRunRemovesSSHHostKeysBeforeItsLayerCommits(t *testing.T) {
	context, err := RenderImage(validInventory(), "agents", DefaultPlatform)
	if err != nil {
		t.Fatal(err)
	}
	var runs []string
	for _, instruction := range dockerInstructions(context.Dockerfile) {
		if strings.HasPrefix(instruction, "RUN ") {
			runs = append(runs, instruction)
		}
	}
	if len(runs) < 2 || !strings.Contains(runs[1], "provision.sh packages") {
		t.Fatalf("the second RUN is not the package install: %q", runs)
	}
	first := runs[1]
	steps := []string{"provision.sh packages", "provision.sh tools", "cc-remote-start", "&& rm -f /etc/ssh/ssh_host_* ", "&& bash /tmp/cc-remote/finalize.sh system /"}
	at := -1
	for _, step := range steps {
		next := strings.Index(first, step)
		if next <= at {
			t.Fatalf("the package RUN does not run %q after the earlier steps: %s", step, first)
		}
		at = next
	}
	if !strings.HasSuffix(first, "finalize.sh system /") {
		t.Errorf("the host-key check is not the last step of the package RUN: %s", first)
	}
	for _, later := range runs[2:] {
		if strings.Contains(later, "provision.sh packages") || strings.Contains(later, "provision.sh tools") {
			t.Errorf("a later RUN installs packages after the host-key removal: %s", later)
		}
	}
}

func TestRenderInstallsWrappersOverTheirRealLinks(t *testing.T) {
	inventory, err := Load("testdata/wrap/inventory.yaml")
	if err != nil {
		t.Fatal(err)
	}
	scripts, err := Render(inventory, "agents")
	if err != nil {
		t.Fatal(err)
	}
	plugins := string(scripts.Plugins)
	for _, want := range []string{
		"\ninstall_wrapper() {\n",
		"\nverify_wrapper() {\n",
		`"$bin_dir" 'gh.real' 'gh_2.102.0_linux_amd64/bin/gh'`,
		"  drain_artifacts\n  install_wrapper \"$bin_dir/\"'gh' '#!/bin/sh\nexec \"$0.real\" \"$@\"\n'\n",
		"  verify_link \"$bin_dir/\"'gh.real' \"$tool_dir/\"'gh-2.102.0/gh_2.102.0_linux_amd64/bin/gh' '--version'\n  verify_wrapper \"$bin_dir/\"'gh'\n",
	} {
		if !strings.Contains(plugins, want) {
			t.Errorf("plugins.sh lacks %q", want)
		}
	}
	if strings.Contains(plugins, `"$bin_dir" 'gh' `) {
		t.Error("plugins.sh links the bare gh binary over its wrapper")
	}
	if strings.Contains(plugins, "'kind'") {
		t.Error("the agents profile installs the stack profile's wrapper")
	}
	bare, err := Render(validInventory(), "agents")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(bare.Plugins, []byte("wrapper")) {
		t.Error("an inventory without wraps renders the wrapper functions")
	}
}

func TestRenderBoatManagedSystemBinsExposeOnlyUnderUserBinAndLeaveSpritesUnchanged(t *testing.T) {
	inv, err := Load(filepath.Join("..", "..", "examples", "inventory.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	closureSprites, err := Render(inv, "agents")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`  ln -sfn "$system_bin_dir/"'claude' "$bin_dir/"'claude'`,
		`  ln -sfn "$system_bin_dir/"'codex' "$bin_dir/"'codex'`,
		`  verify_link "$system_bin_dir/"'claude' "$system_tool_dir/"'claude-2.1.285/claude'`,
		`  probe "$system_bin_dir/"'claude' '--version'`,
		`  verify_link "$system_bin_dir/"'codex' "$system_tool_dir/"'codex-0.159.2/codex-x86_64-unknown-linux-musl'`,
		`  probe "$system_bin_dir/"'codex' '--version'`,
		`  verify_link "$bin_dir/"'claude' "$system_bin_dir/"'claude'`,
		`  verify_link "$bin_dir/"'codex' "$system_bin_dir/"'codex'`,
	} {
		if !strings.Contains(string(closureSprites.Plugins), want) {
			t.Errorf("closure sprites plugins.sh lacks %q", want)
		}
	}

	inv.Apt.Payload = nil
	sprites, err := Render(inv, "agents")
	if err != nil {
		t.Fatal(err)
	}
	boatScripts, err := Render(inv, "agents", "claude", "codex")
	if err != nil {
		t.Fatal(err)
	}

	boatProvision := string(boatScripts.ProvisionScript)
	boatPlugins := string(boatScripts.Plugins)
	for _, forbidden := range []string{
		"/usr/local/bin/claude",
		"/usr/local/bin/codex",
		`"$system_bin_dir/"'claude'`,
		`"$system_bin_dir/"'codex'`,
	} {
		if strings.Contains(boatProvision, forbidden) {
			t.Errorf("boat provision.sh references %q", forbidden)
		}
		if strings.Contains(boatPlugins, forbidden) {
			t.Errorf("boat plugins.sh references %q", forbidden)
		}
	}
	for _, forbidden := range []string{
		`"$bin_dir" 'claude'`,
		`"$bin_dir" 'codex'`,
		`verify_link "$bin_dir/"'claude'`,
		`verify_link "$bin_dir/"'codex'`,
	} {
		if strings.Contains(boatProvision, forbidden) {
			t.Errorf("boat provision.sh links or verifies managed bin in system bin dir: %q", forbidden)
		}
	}
	for _, want := range []string{
		`"$tool_dir/"'claude-2.1.285' "$bin_dir"` + "\n",
		`"$tool_dir/"'codex-0.159.2' "$bin_dir"` + "\n",
		`  verify_pin "$tool_dir/"'claude-2.1.285' '33dad1ec615a2e08cc78b494f05c110e49916de2c79d78ec8799ebf46b233d29'`,
		`  verify_pin "$tool_dir/"'codex-0.159.2' '26586b0d246d41a799b0ef8ee1add370f0fb0721b3709340f28db612381616ea'`,
		`  verify_link "$bin_dir/"'uv' "$tool_dir/"'uv-0.12.21/uv-x86_64-unknown-linux-musl/uv' '--version'`,
	} {
		if !strings.Contains(boatProvision, want) {
			t.Errorf("boat provision.sh lacks %q", want)
		}
	}
	for _, want := range []string{
		`  ln -sfn "$system_tool_dir/"'claude-2.1.285/claude' "$bin_dir/"'claude'`,
		`  ln -sfn "$system_tool_dir/"'codex-0.159.2/codex-x86_64-unknown-linux-musl' "$bin_dir/"'codex'`,
		`  ln -sfn "$system_bin_dir/"'uv' "$bin_dir/"'uv'`,
		`  ln -sfn "$system_bin_dir/"'uvx' "$bin_dir/"'uvx'`,
		`  verify_pin "$system_tool_dir/"'claude-2.1.285' '33dad1ec615a2e08cc78b494f05c110e49916de2c79d78ec8799ebf46b233d29'`,
		`  verify_pin "$system_tool_dir/"'codex-0.159.2' '26586b0d246d41a799b0ef8ee1add370f0fb0721b3709340f28db612381616ea'`,
		`  verify_link "$system_bin_dir/"'uv' "$system_tool_dir/"'uv-0.12.21/uv-x86_64-unknown-linux-musl/uv' '--version'`,
		`  verify_link "$bin_dir/"'claude' "$system_tool_dir/"'claude-2.1.285/claude' '--version'`,
		`  verify_link "$bin_dir/"'codex' "$system_tool_dir/"'codex-0.159.2/codex-x86_64-unknown-linux-musl' '--version'`,
		`  verify_link "$bin_dir/"'uv' "$system_bin_dir/"'uv'`,
		`  verify_link "$bin_dir/"'uvx' "$system_bin_dir/"'uvx'`,
	} {
		if !strings.Contains(boatPlugins, want) {
			t.Errorf("boat plugins.sh lacks %q", want)
		}
	}

	spritesProvision := string(sprites.ProvisionScript)
	spritesPlugins := string(sprites.Plugins)
	for _, want := range []string{
		`"$tool_dir/"'claude-2.1.285' "$bin_dir" 'claude' 'claude'`,
		`"$tool_dir/"'codex-0.159.2' "$bin_dir" 'codex' 'codex-x86_64-unknown-linux-musl'`,
		`  verify_link "$bin_dir/"'claude' "$tool_dir/"'claude-2.1.285/claude' '--version'`,
		`  verify_link "$bin_dir/"'codex' "$tool_dir/"'codex-0.159.2/codex-x86_64-unknown-linux-musl' '--version'`,
	} {
		if !strings.Contains(spritesProvision, want) {
			t.Errorf("sprites provision.sh lacks %q", want)
		}
	}
	for _, want := range []string{
		`  ln -sfn "$system_bin_dir/"'claude' "$bin_dir/"'claude'`,
		`  ln -sfn "$system_bin_dir/"'codex' "$bin_dir/"'codex'`,
		`  verify_link "$system_bin_dir/"'claude' "$system_tool_dir/"'claude-2.1.285/claude' '--version'`,
		`  verify_link "$system_bin_dir/"'codex' "$system_tool_dir/"'codex-0.159.2/codex-x86_64-unknown-linux-musl' '--version'`,
		`  verify_link "$bin_dir/"'claude' "$system_bin_dir/"'claude'`,
		`  verify_link "$bin_dir/"'codex' "$system_bin_dir/"'codex'`,
	} {
		if !strings.Contains(spritesPlugins, want) {
			t.Errorf("sprites plugins.sh lacks %q", want)
		}
	}
}
