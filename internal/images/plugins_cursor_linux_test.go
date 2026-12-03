package images

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func createGitRepo(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-q")
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		mode := os.FileMode(0o644)
		if strings.HasPrefix(rel, "bin/") || strings.Contains(rel, "/bin/") {
			mode = 0o755
		}
		writePluginTestFile(t, full, []byte(content), mode)
	}
	runGit("add", ".")
	runGit("commit", "-q", "-m", "fixture")
	return dir, runGit("rev-parse", "HEAD")
}

func installGitRepoProxy(t *testing.T, h pluginsHost, repos map[string]string, requireToken map[string]string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	var cases strings.Builder
	for gh, local := range repos {
		cases.WriteString("    " + quote("https://github.com/"+gh+".git") + ")\n")
		if want := requireToken[gh]; want != "" {
			cases.WriteString("      if [ \"${GITHUB_TOKEN:-}\" != " + quote(want) + " ]; then echo 'auth required' >&2; exit 128; fi\n")
		}
		cases.WriteString("      args+=(" + quote(local) + ")\n      ;;\n")
	}
	script := `#!/bin/bash
set -euo pipefail
echo "git $*" >> "$FAKE_LOG"
args=()
for arg in "$@"; do
  case "$arg" in
` + cases.String() + `    *) args+=("$arg") ;;
  esac
done
exec ` + quote(realGit) + ` "${args[@]}"
`
	writePluginTestFile(t, filepath.Join(h.fakes, "git"), []byte(script), 0o700)
}

func TestPluginsInstallAndVerifyCursorPlugins(t *testing.T) {
	rootRepo, rootCommit := createGitRepo(t, map[string]string{
		".cursor-plugin/plugin.json": `{"name":"slop-cop","version":"1.2.3"}`,
		"skills/prose/SKILL.md":      "# slop-cop\n",
		"bin/slop-cop":               "#!/bin/sh\necho 1.2.3\n",
	})
	subRepo, subCommit := createGitRepo(t, map[string]string{
		"plugins/codex/.cursor-plugin/plugin.json": `{"name":"codex","version":"0.4.0"}`,
		"plugins/codex/skills/codex/SKILL.md":      "# codex\n",
	})
	privRepo, privCommit := createGitRepo(t, map[string]string{
		".cursor-plugin/plugin.json": `{"name":"secret-plugin","version":"0.1.0"}`,
	})

	agentArchive, agentSum := writeArchive(t, "dist-package/cursor-agent", "#!/bin/sh\necho 2026.11.19\n")
	inv := Inventory{
		Version: SchemaVersion,
		Cursor: &Cursor{
			Agent: &CursorAgent{
				Version: "2026.11.19",
				URL:     "file://" + agentArchive,
				SHA256:  agentSum,
				Format:  TarGz,
				Bins:    map[string]string{"cursor-agent": "dist-package/cursor-agent"},
				Verify:  []string{"--version"},
			},
			Plugins: []CursorPlugin{
				{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: rootCommit, Version: "1.2.3", Bins: []string{"bin/slop-cop"}},
				{Name: "codex", GitHub: "yasyf/cc-skills", Ref: subCommit, Path: "plugins/codex"},
				{Name: "secret-plugin", GitHub: "example/secret", Ref: privCommit, Private: true},
			},
		},
	}

	h := newPluginsHost(t, inv, nil, fakeState{}, nil)
	installGitRepoProxy(t, h, map[string]string{
		"yasyf/slop-cop":  rootRepo,
		"yasyf/cc-skills": subRepo,
		"example/secret":  privRepo,
	}, map[string]string{
		"example/secret": "synthetic-secret",
	})

	cmd := h.command("bash", filepath.Join(h.fakes, "plugins.sh"), "install")
	cmd.Stdin = strings.NewReader("\n")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "needs the GitHub token on stdin") {
		t.Fatalf("install without token = %v\n%s, want token error", err, out)
	}

	cmd = h.command("bash", filepath.Join(h.fakes, "plugins.sh"), "install")
	cmd.Stdin = strings.NewReader("synthetic-secret\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}

	for _, rel := range []string{
		".local/bin/cursor-agent",
		".cursor/plugins/local/slop-cop/.cursor-plugin/plugin.json",
		".cursor/plugins/local/slop-cop/bin/slop-cop",
		".cursor/plugins/local/codex/.cursor-plugin/plugin.json",
		".cursor/plugins/local/codex/skills/codex/SKILL.md",
		".cursor/plugins/local/secret-plugin/.cursor-plugin/plugin.json",
	} {
		if _, err := os.Stat(filepath.Join(h.home, rel)); err != nil {
			t.Errorf("installed home lacks %s: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(h.home, ".cursor/plugins/local/slop-cop/.git")); !os.IsNotExist(err) {
		t.Errorf("installed cursor plugin retained .git metadata: %v", err)
	}

	fetchesBefore := countCall(h.calls(), "git -C")
	cmd = h.command("bash", filepath.Join(h.fakes, "plugins.sh"), "install")
	cmd.Stdin = strings.NewReader("synthetic-secret\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("repeat install: %v\n%s", err, out)
	}
	if fetchesAfter := countCall(h.calls(), "git -C"); fetchesAfter != fetchesBefore {
		t.Errorf("repeat install re-fetched pinned cursor plugins: %d -> %d git calls", fetchesBefore, fetchesAfter)
	}

	if out, err := h.plugins("verify"); err != nil {
		t.Fatalf("verify: %v\n%s", err, out)
	}

	pinPath := filepath.Join(h.home, ".cursor/plugins/local/slop-cop/.cc-remote-pin")
	origPin, err := os.ReadFile(pinPath)
	if err != nil {
		t.Fatal(err)
	}
	writePluginTestFile(t, pinPath, []byte("tampered\n"), 0o600)
	if out, err := h.plugins("verify"); err == nil || !strings.Contains(out, "Cursor plugin slop-cop is not installed") {
		t.Fatalf("verify accepted tampered pin: %v\n%s", err, out)
	}
	writePluginTestFile(t, pinPath, origPin, 0o600)

	if err := os.Chmod(filepath.Join(h.home, ".cursor/plugins/local/slop-cop/bin/slop-cop"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := h.plugins("verify"); err == nil || !strings.Contains(out, "has no executable bin/slop-cop") {
		t.Fatalf("verify accepted non-executable plugin bin: %v\n%s", err, out)
	}
}

func TestPluginsRejectsCursorPluginMissingManifestOrWrongVersion(t *testing.T) {
	noManifestRepo, noManifestCommit := createGitRepo(t, map[string]string{
		"README.md": "not a cursor plugin\n",
	})
	wrongVerRepo, wrongVerCommit := createGitRepo(t, map[string]string{
		".cursor-plugin/plugin.json": `{"name":"slop-cop","version":"9.9.9"}`,
	})
	agentArchive, agentSum := writeArchive(t, "cursor-agent", "#!/bin/sh\necho 1\n")

	tests := []struct {
		name   string
		repo   string
		plugin CursorPlugin
		want   string
	}{
		{
			name:   "missing manifest",
			repo:   noManifestRepo,
			plugin: CursorPlugin{Name: "broken", GitHub: "example/broken", Ref: noManifestCommit},
			want:   "lacks .cursor-plugin/plugin.json",
		},
		{
			name:   "wrong version pin",
			repo:   wrongVerRepo,
			plugin: CursorPlugin{Name: "slop-cop", GitHub: "yasyf/slop-cop", Ref: wrongVerCommit, Version: "1.2.3"},
			want:   "is not at version 1.2.3",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := Inventory{
				Version: SchemaVersion,
				Cursor: &Cursor{
					Agent: &CursorAgent{
						Version: "1.0.0",
						URL:     "file://" + agentArchive,
						SHA256:  agentSum,
						Format:  TarGz,
						Bins:    map[string]string{"cursor-agent": "cursor-agent"},
					},
					Plugins: []CursorPlugin{tt.plugin},
				},
			}
			h := newPluginsHost(t, inv, nil, fakeState{}, nil)
			installGitRepoProxy(t, h, map[string]string{tt.plugin.GitHub: tt.repo}, nil)
			if out, err := h.plugins("install"); err == nil || !strings.Contains(out, tt.want) {
				t.Fatalf("install = %v\n%s, want %q", err, out, tt.want)
			}
		})
	}
}

func TestPluginsConfigureCursorWorkerService(t *testing.T) {
	inv := Inventory{
		Version:   SchemaVersion,
		Configure: Configure{Env: []string{"CURSOR_API_KEY"}},
		Cursor: &Cursor{
			Agent: cursorAgentFixture(),
			Worker: &CursorWorker{
				Pool: "eng-pool",
				Args: []string{"--label", "gpu"},
				Env:  map[string]string{"CURSOR_API_KEY": "${CURSOR_API_KEY}"},
			},
		},
	}

	t.Run("sprite-env supervised worker", func(t *testing.T) {
		readyTimeout = 2 * time.Second
		t.Cleanup(func() { readyTimeout = 30 * time.Second })

		h := newPluginsHost(t, inv, nil, fakeState{}, nil)
		writePluginTestFile(t, filepath.Join(h.fakes, "cursor-agent"), []byte("#!/bin/sh\nexit 0\n"), 0o700)
		writePluginTestFile(t, filepath.Join(h.fakes, "service-status"), []byte("running\n"), 0o600)

		cmd := h.command("bash", filepath.Join(h.fakes, "plugins.sh"), "configure")
		cmd.Env = append(cmd.Env, "CURSOR_API_KEY=secret-worker-key")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("configure: %v\n%s", err, out)
		}
		recipe, err := os.ReadFile(filepath.Join(h.home, ".cc-remote/services/cursor-agent-worker"))
		if err != nil {
			t.Fatal(err)
		}
		want := `exec 'env' 'CURSOR_API_KEY=secret-worker-key' ` + quote(filepath.Join(h.fakes, "cursor-agent")) + ` 'worker' '--pool' 'eng-pool' 'start' '--label' 'gpu'` + "\n"
		if string(recipe) != want {
			t.Errorf("recipe = %q, want %q", string(recipe), want)
		}
		wantCreate := "sprite-env services create cc-remote-cursor-agent-worker --cmd HOME/.cc-remote/supervise.py --args cursor-agent-worker --duration 1ms --no-stream state=missing"
		if got := countCall(h.calls(), wantCreate); got != 1 {
			t.Errorf("sprite-env creates = %d, want 1\ncalls:\n%s", got, strings.Join(h.calls(), "\n"))
		}

		writePluginTestFile(t, filepath.Join(h.fakes, "service-status"), []byte("stopped\n"), 0o600)
		readyTimeout = time.Second
		cmd = h.command("bash", filepath.Join(h.fakes, "plugins.sh"), "configure")
		cmd.Env = append(cmd.Env, "CURSOR_API_KEY=secret-worker-key")
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "service cursor-agent-worker did not start") {
			t.Fatalf("configure with stopped worker = %v\n%s, want timeout error", err, out)
		}
	})

	t.Run("local supervisor starts worker and awaits lock", func(t *testing.T) {
		readyTimeout = 5 * time.Second
		t.Cleanup(func() { readyTimeout = 30 * time.Second })

		h := newPluginsHost(t, inv, nil, fakeState{}, nil)
		if err := os.Remove(filepath.Join(h.fakes, "sprite-env")); err != nil {
			t.Fatal(err)
		}
		pidFile := filepath.Join(h.home, "worker.pid")
		argsFile := filepath.Join(h.home, "worker.args")
		fakeWorker := `#!/bin/sh
echo "$$" > ` + quote(pidFile) + `
printf '%s|%s\n' "${CURSOR_API_KEY:-}" "$*" > ` + quote(argsFile) + `
exec sleep 60
`
		writePluginTestFile(t, filepath.Join(h.home, ".local/bin/cursor-agent"), []byte(fakeWorker), 0o700)

		t.Cleanup(func() {
			lockPath := filepath.Join(h.home, ".cc-remote/services/cursor-agent-worker.lock")
			if st, err := os.Stat(lockPath); err == nil {
				if stat, ok := st.Sys().(*syscall.Stat_t); ok {
					if locks, err := os.ReadFile("/proc/locks"); err == nil {
						for line := range strings.Lines(string(locks)) {
							fields := strings.Fields(line)
							if len(fields) < 6 || fields[1] != "FLOCK" || fields[3] != "WRITE" {
								continue
							}
							parts := strings.Split(fields[5], ":")
							if len(parts) != 3 {
								continue
							}
							inode, err := strconv.ParseUint(parts[2], 10, 64)
							if err == nil && inode == stat.Ino {
								if pid, err := strconv.Atoi(fields[4]); err == nil && pid > 0 {
									_ = syscall.Kill(pid, syscall.SIGTERM)
								}
							}
						}
					}
				}
			}
			if raw, err := os.ReadFile(pidFile); err == nil {
				if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
					_ = syscall.Kill(pid, syscall.SIGTERM)
				}
			}
		})

		cmd := h.command("bash", filepath.Join(h.fakes, "plugins.sh"), "configure")
		cmd.Env = append(cmd.Env, "CURSOR_API_KEY=local-worker-key")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("configure: %v\n%s", err, out)
		}

		deadline := time.Now().Add(3 * time.Second)
		for {
			raw, err := os.ReadFile(argsFile)
			if err == nil {
				if got, want := strings.TrimSpace(string(raw)), "local-worker-key|worker --pool eng-pool start --label gpu"; got != want {
					t.Errorf("worker saw %q, want %q", got, want)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("worker did not write args file: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
}
