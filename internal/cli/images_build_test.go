package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/images"
	"github.com/yasyf/cc-remote/internal/providers/boat"
)

const buildInventory = "version: 1\nimage:\n  name: agent-host\n  base: ubuntu:24.04@sha256:" +
	"008173c23f95b170204355c12626cb5a965d779a7e1283b09e9cffbb1bf33ca3\n  user: agent\n  workspaceDir: /workspaces\n"

func namespaceConfig(t *testing.T, platform string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "inventory.yaml"), []byte(buildInventory), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
	text := fmt.Sprintf(`repository: https://github.com/example/app
ref: main
provider: namespace
profile: lean
state_dir: %s
providers:
  namespace:
    endpoint: https://compute.example.test
    platform: %q
    exportPort: 18766
    volumeSizeGB: 125
    duration: 4h
    callTimeout: 60s
    readyTimeout: 10m
workspace_dirs:
  namespace: /workspaces
profiles:
  lean:
    machine:
      namespace: { image: agent-host-lean, size: l }
inventory: ./inventory.yaml
`, filepath.Join(dir, "state"), platform)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestImageBuildTargetsTheConfiguredPlatformNotTheHost(t *testing.T) {
	fingerprints := map[string]string{}
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		cfg, err := config.Load(namespaceConfig(t, platform))
		if err != nil {
			t.Fatal(err)
		}
		image, err := namespaceImage(cfg, "lean")
		if err != nil {
			t.Fatalf("%s: %v", platform, err)
		}
		args := image.BuildArgs("/ctx", "")
		if i := slices.Index(args, "--platform"); i < 0 || args[i+1] != platform || image.Platform != platform {
			t.Errorf("%s: build args %q", platform, args)
		}
		if !strings.Contains(string(image.Manifest), `"platform": "`+platform+`"`) {
			t.Errorf("%s: manifest %s", platform, image.Manifest)
		}
		fingerprints[platform] = image.Fingerprint()
	}
	if fingerprints["linux/amd64"] == fingerprints["linux/arm64"] {
		t.Error("amd64 and arm64 images share one identity")
	}
}

func TestImageBuildRefusesAnUnsupportedPlatformBeforeAnyProviderCall(t *testing.T) {
	for _, platform := range []string{"linux/s390x", "darwin/arm64"} {
		root := NewRootCmd()
		root.SetArgs([]string{"images", "build", "--config", namespaceConfig(t, platform), "--profile", "lean"})
		err := root.Execute()
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("image platform %q", platform)) {
			t.Errorf("%s: Execute() error = %v", platform, err)
		}
	}
}

func TestBuildBoatSnapshotInstallsScrubsSavesAndRefusesLeftovers(t *testing.T) {
	dir := t.TempDir()
	invPath := filepath.Join(dir, "inventory.yaml")
	invYAML := `version: 1
system:
  - name: claude
    version: 2.1.1
    url: https://example.test/claude
    sha256: 0000000000000000000000000000000000000000000000000000000000000001
    format: binary
    verify: [--version]
  - name: codex
    version: 0.1.0
    url: https://example.test/codex.tar.gz
    sha256: 0000000000000000000000000000000000000000000000000000000000000002
    format: tar.gz
    bins:
      codex: codex-bin
    verify: [--version]
links: [claude, codex]
`
	if err := os.WriteFile(invPath, []byte(invYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	inv, err := images.Load(invPath)
	if err != nil {
		t.Fatal(err)
	}
	scripts, err := images.Render(inv, "lean", (&boat.Provider{}).Traits().ManagedSystemBins...)
	if err != nil {
		t.Fatal(err)
	}
	wantSnapshot := images.SnapshotName("lean", scripts.Fingerprint())

	helperFile := filepath.Join(dir, "cc-remote-linux")
	if err := os.WriteFile(helperFile, []byte("#!/bin/sh\necho helper\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := "repository: https://github.com/example/app\n" +
		"ref: main\n" +
		"provider: boat\n" +
		"profile: lean\n" +
		"state_dir: " + filepath.Join(dir, "state") + "\n" +
		"providers:\n  boat: {}\n" +
		"workspace_dirs:\n  boat: /home/user\n" +
		"profiles:\n  lean:\n    checkout: shallow\n    machine:\n      boat: { image: " + wantSnapshot + ", size: large }\n" +
		"inventory: ./inventory.yaml\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	runCase := func(t *testing.T, failScrub bool) ([]string, map[string][]byte, string, bool, bool, string, error) {
		t.Helper()
		var mu sync.Mutex
		var cmds []string
		var savedName string
		var destroyed bool
		var createFrom string
		var createHasEnv bool
		var sandboxPolls int
		var savedHydrated bool
		uploads := map[string]string{}
		uploaded := map[string][]byte{}
		exitCodes := map[int]int{}
		nextPID := 0

		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
				var raw map[string]any
				_ = json.NewDecoder(r.Body).Decode(&raw)
				from, _ := raw["from"].(string)
				_, hasEnv := raw["env"]
				mu.Lock()
				createFrom = from
				createHasEnv = hasEnv
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"sandbox": map[string]any{"id": "sb_build", "name": "build", "state": "ready", "hydrated": false},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/sb_build":
				mu.Lock()
				sandboxPolls++
				hydrated := sandboxPolls >= 3
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"sandbox": map[string]any{"id": "sb_build", "name": "build", "state": "ready", "hydrated": hydrated},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sb_build/files/upload-url":
				var body struct {
					Path string `json:"path"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				tok := fmt.Sprintf("u%d", len(uploads)+1)
				uploads[tok] = body.Path
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok":     true,
					"type":   "file.upload_url",
					"url":    srv.URL + "/uploads/" + tok,
					"method": "PUT",
					"path":   body.Path,
				})
			case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/uploads/"):
				tok := strings.TrimPrefix(r.URL.Path, "/uploads/")
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				if path, ok := uploads[tok]; ok {
					uploaded[path] = raw
				}
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sb_build/commands":
				var body struct {
					Command  string `json:"command"`
					Detached bool   `json:"detached"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				if !body.Detached {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				cmds = append(cmds, body.Command)
				exitCode := 0
				if failScrub {
					for path, raw := range uploaded {
						if strings.Contains(body.Command, path) && strings.Contains(string(raw), "/var/lib/tailscale") {
							exitCode = 1
							break
						}
					}
				}
				nextPID++
				pid := nextPID
				exitCodes[pid] = exitCode
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "processId": pid})
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sandboxes/sb_build/commands/") && strings.HasSuffix(r.URL.Path, "/stream"):
				rawPID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sandboxes/sb_build/commands/"), "/stream")
				pid, _ := strconv.Atoi(rawPID)
				mu.Lock()
				exitCode := exitCodes[pid]
				mu.Unlock()
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = fmt.Fprintf(w, "{\"type\":\"attached\",\"processId\":%d}\n{\"type\":\"exit\",\"status\":\"exited\",\"exitCode\":%d}\n", pid, exitCode)
			case r.Method == http.MethodPost && r.URL.Path == "/saved-snapshots":
				var body struct {
					SandboxID string `json:"sandboxId"`
					Name      string `json:"name"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				savedName = body.Name
				savedHydrated = sandboxPolls >= 3
				mu.Unlock()
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status":   "saving",
					"snapshot": map[string]any{"name": body.Name, "status": "saving"},
				})
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/saved-snapshots/"):
				name := strings.TrimPrefix(r.URL.Path, "/saved-snapshots/")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"snapshot": map[string]any{"name": name, "status": "ready"},
				})
			case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sb_build":
				mu.Lock()
				destroyed = true
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"operation": map[string]any{"id": "del_1", "status": "completed"}})
			case r.Method == http.MethodGet && r.URL.Path == "/deletion-operations/del_1":
				_ = json.NewEncoder(w).Encode(map[string]any{"operation": map[string]any{"id": "del_1", "status": "completed"}})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		p, err := boat.New(boat.Config{TTL: time.Hour, StateDir: filepath.Join(dir, "state")})
		if err != nil {
			t.Fatal(err)
		}
		p.Base = srv.URL
		p.Client = srv.Client()
		p.Token = func() (string, error) { return "boat_test", nil }
		p.After = func(time.Duration) <-chan time.Time {
			ch := make(chan time.Time, 1)
			ch <- time.Now()
			return ch
		}

		var out bytes.Buffer
		runErr := buildBoatSnapshot(t.Context(), cfg, p, "lean", helperFile, &out, io.Discard)
		mu.Lock()
		gotFrom, gotHasEnv, gotCmds, gotUploaded, gotSaved, gotHydrated, gotDestroyed := createFrom, createHasEnv, slices.Clone(cmds), maps.Clone(uploaded), savedName, savedHydrated, destroyed
		mu.Unlock()
		if gotFrom != "" {
			t.Errorf("CreateFresh sent from=%q, want empty", gotFrom)
		}
		if gotHasEnv {
			t.Error("CreateFresh sent env, want none")
		}
		return gotCmds, gotUploaded, gotSaved, gotHydrated, gotDestroyed, out.String(), runErr
	}

	cmds, uploaded, saved, savedHydrated, destroyed, stdout, err := runCase(t, false)
	if err != nil {
		t.Fatalf("buildBoatSnapshot = %v", err)
	}
	if saved != wantSnapshot || strings.TrimSpace(stdout) != wantSnapshot {
		t.Errorf("saved=%q stdout=%q, want %q", saved, stdout, wantSnapshot)
	}
	if !savedHydrated {
		t.Error("buildBoatSnapshot saved snapshot before sandbox hydrated")
	}
	if !destroyed {
		t.Error("build sandbox was not destroyed after saving snapshot")
	}
	joined := strings.Join(cmds, "\n")
	for _, want := range []string{
		"bash -s packages",
		"bash -s tools",
		"/usr/local/bin/cc-remote-start",
		"plugins.sh.tmp",
		"plugins.sh install",
		"plugins.sh natives",
		"$HOME/.local/bin/cc-remote.tmp",
		`bash -s home "$HOME"`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("build commands lacked %q:\n%s", want, joined)
		}
	}
	var pluginsScript string
	for _, raw := range uploaded {
		if strings.Contains(string(raw), "verify_user_links()") {
			pluginsScript = string(raw)
			break
		}
	}
	if pluginsScript == "" {
		t.Fatal("buildBoatSnapshot did not upload plugins.sh")
	}
	for _, want := range []string{
		`  ln -sfn "$system_tool_dir/"'claude-2.1.1/claude' "$bin_dir/"'claude'`,
		`  ln -sfn "$system_tool_dir/"'codex-0.1.0/codex-bin' "$bin_dir/"'codex'`,
		`  verify_link "$bin_dir/"'claude' "$system_tool_dir/"'claude-2.1.1/claude' '--version'`,
		`  verify_link "$bin_dir/"'codex' "$system_tool_dir/"'codex-0.1.0/codex-bin' '--version'`,
	} {
		if !strings.Contains(pluginsScript, want) {
			t.Errorf("uploaded plugins.sh lacked %q", want)
		}
	}
	for _, forbidden := range []string{
		"/usr/local/bin/claude",
		"/usr/local/bin/codex",
		`"$system_bin_dir/"'claude'`,
		`"$system_bin_dir/"'codex'`,
	} {
		if strings.Contains(pluginsScript, forbidden) {
			t.Errorf("uploaded plugins.sh referenced %q", forbidden)
		}
	}

	_, _, failedSaved, _, failedDestroyed, _, err := runCase(t, true)
	if err == nil || !strings.Contains(err.Error(), "scrub snapshot") {
		t.Fatalf("scrub failure = %v, want scrub error", err)
	}
	if failedSaved != "" {
		t.Errorf("scrub failure still saved snapshot %q", failedSaved)
	}
	if !failedDestroyed {
		t.Error("scrub failure did not destroy build sandbox")
	}
}
