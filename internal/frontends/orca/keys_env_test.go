package orca_test

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/yasyf/cc-remote/internal/frontends/orca"
)

func isolatedEnv(home, path string, extra ...string) []string {
	env := make([]string, 0, 2+len(extra))
	env = append(env, "HOME="+home, "PATH="+cmp.Or(path, "/usr/bin:/bin"))
	return append(env, extra...)
}

func fixturePATH(bin string) string {
	base := cmp.Or(os.Getenv("PATH"), "/usr/bin:/bin")
	if bin == "" {
		return base
	}
	return bin + string(os.PathListSeparator) + base
}

func safeExecFailure(label string, err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return fmt.Sprintf("%s exited with status %d (output redacted)", label, exit.ExitCode())
	}
	return fmt.Sprintf("%s failed to run: %T (output redacted)", label, err)
}

func safeMismatch(label, got, want string) string {
	if got == want {
		return ""
	}
	return fmt.Sprintf("%s mismatch (got %d bytes, want %d bytes; output redacted)", label, len(got), len(want))
}

func safeFieldsMismatch(label, got, want, sep string, fields []string) string {
	if got == want {
		return ""
	}
	gotBody, gotNL := strings.CutSuffix(got, "\n")
	wantBody, wantNL := strings.CutSuffix(want, "\n")
	if gotBody == wantBody && gotNL != wantNL {
		return fmt.Sprintf("%s trailing newline mismatch (got %d bytes, want %d bytes; output redacted)", label, len(got), len(want))
	}
	gotParts := strings.Split(gotBody, sep)
	wantParts := strings.Split(wantBody, sep)
	if len(gotParts) != len(wantParts) {
		return fmt.Sprintf("%s field count mismatch (got %d fields/%d bytes, want %d fields/%d bytes; output redacted)", label, len(gotParts), len(got), len(wantParts), len(want))
	}
	var mismatched []string
	for i := range wantParts {
		if gotParts[i] != wantParts[i] {
			if i < len(fields) && fields[i] != "" {
				mismatched = append(mismatched, fmt.Sprintf("%d:%s", i, fields[i]))
			} else {
				mismatched = append(mismatched, strconv.Itoa(i))
			}
		}
	}
	return fmt.Sprintf("%s mismatch at fields [%s] (got %d bytes, want %d bytes; output redacted)", label, strings.Join(mismatched, ", "), len(got), len(want))
}

func assertShellSyntax(t *testing.T, label, script string) {
	t.Helper()
	cmd := exec.Command("sh", "-n", "-c", script)
	cmd.Env = isolatedEnv(t.TempDir(), "/usr/bin:/bin")
	if err := cmd.Run(); err != nil {
		t.Fatal(safeExecFailure(label+" syntax check", err))
	}
}

func TestKeysEnvExportsWhatALaunchWouldAndSourcesInAShell(t *testing.T) {
	env := orca.Agent{Kind: orca.AgentClaude}.KeysEnv(orca.Keys{
		Key: []byte("sk-'quoted"), TypeSafe: []byte("ts"), GitHub: []byte("gh"), Name: []byte("Ada Lovelace"),
		Email: []byte("ada@example.com"), Env: []byte("AWS_REGION=us-west-2 EXTRA=1"), GitHubApp: true, AWS: true,
	})
	fields := []string{
		"ANTHROPIC_API_KEY",
		"TYPESAFE_API_KEY",
		"GH_TOKEN",
		"OPENAI_API_KEY",
		"GIT_CONFIG_COUNT",
		"GIT_CONFIG_VALUE_0",
		"GIT_CONFIG_VALUE_2",
		"GIT_CONFIG_VALUE_3",
		"AWS_REGION",
		"EXTRA",
		"CCX_GITHUB_APP_TOKEN_FILE",
		"AWS_CONFIG_FILE",
	}
	script := string(env) + `printf '%s|' "$ANTHROPIC_API_KEY" "$TYPESAFE_API_KEY" "$GH_TOKEN" "${OPENAI_API_KEY-unset}" "$GIT_CONFIG_COUNT" "$GIT_CONFIG_VALUE_0" "$GIT_CONFIG_VALUE_2" "$GIT_CONFIG_VALUE_3" "$AWS_REGION" "$EXTRA" "$CCX_GITHUB_APP_TOKEN_FILE" "$AWS_CONFIG_FILE"`
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = isolatedEnv(t.TempDir(), "/usr/bin:/bin")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(safeExecFailure("keys env shell", err))
	}
	want := "sk-'quoted|ts|gh|unset|4|Ada Lovelace||!gh auth git-credential|us-west-2|1|" + orca.GitHubAppFile + "|/dev/shm/cc-remote/aws-config|"
	if msg := safeFieldsMismatch("sourced keys env", string(out), want, "|", fields); msg != "" {
		t.Fatal(msg)
	}
	if !strings.HasPrefix(string(env), "unset CLAUDE_CODE_OAUTH_TOKEN ANTHROPIC_AUTH_TOKEN CODEX_API_KEY\n") {
		t.Fatalf("generated keys env (%d bytes) did not clear credentials that outrank the API key first", len(env))
	}
}

func TestShellFixturesIgnoreAmbientProcessEnvironment(t *testing.T) {
	ambient := map[string]string{
		"OPENAI_API_KEY":              "synthetic-ambient-openai",
		"ANTHROPIC_API_KEY":           "synthetic-ambient-anthropic",
		"CLAUDE_CODE_OAUTH_TOKEN":     "synthetic-ambient-oauth",
		"ANTHROPIC_AUTH_TOKEN":        "synthetic-ambient-auth",
		"CODEX_API_KEY":               "synthetic-ambient-codex",
		"TYPESAFE_API_KEY":            "synthetic-ambient-typesafe",
		"GH_TOKEN":                    "synthetic-ambient-gh",
		"GITHUB_TOKEN":                "synthetic-ambient-github",
		"TRUNK_MERGE_API_KEY":         "synthetic-ambient-trunk",
		"GEMINI_API_KEY":              "synthetic-ambient-gemini",
		"AWS_REGION":                  "synthetic-ambient-region",
		"AWS_CONFIG_FILE":             "synthetic-ambient-aws-config",
		"AWS_SHARED_CREDENTIALS_FILE": "synthetic-ambient-aws-creds",
		"CCX_GITHUB_APP_TOKEN_FILE":   "synthetic-ambient-app-file",
		"DOOR_TOKEN":                  "synthetic-ambient-door",
		"EXTRA":                       "synthetic-ambient-extra",
		"DISABLE_AUTOUPDATER":         "synthetic-ambient-updater",
		"ORCA_AMBIENT_SYNTHETIC":      "synthetic-ambient-unrelated",
	}
	for name, value := range ambient {
		t.Setenv(name, value)
	}

	t.Run("isolatedEnv allowlist", func(t *testing.T) {
		home := t.TempDir()
		env := isolatedEnv(home, "/usr/bin:/bin", "SYNTHETIC_EXTRA=dummy")
		wantKeys := []string{"HOME", "PATH", "SYNTHETIC_EXTRA"}
		gotKeys := make([]string, 0, len(env))
		for _, pair := range env {
			name, _, _ := strings.Cut(pair, "=")
			gotKeys = append(gotKeys, name)
			if _, leakedAmbient := ambient[name]; leakedAmbient {
				t.Errorf("isolatedEnv included ambient key %s", name)
			}
			if strings.Contains(pair, "synthetic-ambient-") {
				t.Errorf("isolatedEnv carried an ambient synthetic value under key %s", name)
			}
		}
		if !slices.Equal(gotKeys, wantKeys) {
			t.Errorf("isolatedEnv keys = %v, want %v", gotKeys, wantKeys)
		}
	})

	t.Run("KeysEnv shell ignores ambient variables", func(t *testing.T) {
		env := orca.Agent{Kind: orca.AgentClaude}.KeysEnv(orca.Keys{
			Key:   []byte("sk-dummy-claude"),
			Name:  []byte("Ada Lovelace"),
			Email: []byte("ada@example.com"),
			Env:   []byte("AWS_REGION=us-east-1 EXTRA=2"),
		})
		fields := []string{
			"ANTHROPIC_API_KEY",
			"OPENAI_API_KEY",
			"GH_TOKEN",
			"GITHUB_TOKEN",
			"TRUNK_MERGE_API_KEY",
			"GEMINI_API_KEY",
			"DOOR_TOKEN",
			"ORCA_AMBIENT_SYNTHETIC",
			"AWS_REGION",
			"EXTRA",
		}
		script := string(env) + `printf '%s|' "$ANTHROPIC_API_KEY" "${OPENAI_API_KEY-unset}" "${GH_TOKEN-unset}" "${GITHUB_TOKEN-unset}" "${TRUNK_MERGE_API_KEY-unset}" "${GEMINI_API_KEY-unset}" "${DOOR_TOKEN-unset}" "${ORCA_AMBIENT_SYNTHETIC-unset}" "$AWS_REGION" "$EXTRA"`
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = isolatedEnv(t.TempDir(), "/usr/bin:/bin")
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(safeExecFailure("keys env ambient shell", err))
		}
		if strings.Contains(string(out), "synthetic-ambient-") {
			t.Fatal("keys env shell output contained an ambient synthetic value (output redacted)")
		}
		want := "sk-dummy-claude|unset|unset|unset|unset|unset|unset|unset|us-east-1|2|"
		if msg := safeFieldsMismatch("keys env ambient shell", string(out), want, "|", fields); msg != "" {
			t.Fatal(msg)
		}
	})

	t.Run("Agent.Command shell ignores ambient variables", func(t *testing.T) {
		agent := orca.Agent{Kind: orca.AgentClaude, Model: "m", Effort: "e"}
		bin, dir := t.TempDir(), filepath.Join(t.TempDir(), "key.abc")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(dir, "key"), 0o600); err != nil {
			t.Fatal(err)
		}
		worker := "#!/bin/sh\nprintf '%s|%s|%s|%s|%s|%s\\n' \"$ANTHROPIC_API_KEY\" \"${OPENAI_API_KEY-unset}\" \"${GH_TOKEN-unset}\" \"${DOOR_TOKEN-unset}\" \"${ORCA_AMBIENT_SYNTHETIC-unset}\" \"${DISABLE_AUTOUPDATER-unset}\"\n"
		if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(worker), 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", agent.Command(dir, orca.ShellPolicy{}))
		cmd.Env = isolatedEnv(t.TempDir(), fixturePATH(bin))
		go func() {
			fifo, err := os.OpenFile(filepath.Join(dir, "key"), os.O_WRONLY, 0)
			if err != nil {
				return
			}
			_, _ = fifo.WriteString("sk-dummy-key\n\n\n\nAda\nada@example.test\n")
			_ = fifo.Close()
		}()
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(safeExecFailure("agent command ambient shell", err))
		}
		if strings.Contains(string(out), "synthetic-ambient-") {
			t.Fatal("agent command shell output contained an ambient synthetic value (output redacted)")
		}
		want := "sk-dummy-key|unset|unset|unset|unset|1"
		fields := []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GH_TOKEN", "DOOR_TOKEN", "ORCA_AMBIENT_SYNTHETIC", "DISABLE_AUTOUPDATER"}
		if msg := safeFieldsMismatch("agent command ambient shell", strings.TrimSpace(string(out)), want, "|", fields); msg != "" {
			t.Fatal(msg)
		}
	})
}

func TestShellFixtureFailureMessagesAreNonDisclosing(t *testing.T) {
	const (
		gotSentinel     = "synthetic-got-secret-sentinel-9182"
		wantSentinel    = "synthetic-want-secret-sentinel-4731"
		stderrSentinel  = "synthetic-stderr-secret-sentinel-6049"
		ambientSentinel = "synthetic-ambient-secret-sentinel-2857"
	)
	t.Setenv("OPENAI_API_KEY", ambientSentinel)
	disallowed := []string{gotSentinel, wantSentinel, stderrSentinel, ambientSentinel, "OPENAI_API_KEY="}

	if msg := safeMismatch("exact", wantSentinel, wantSentinel); msg != "" {
		t.Fatalf("safeMismatch reported a failure for equal strings (%d bytes)", len(msg))
	}
	if msg := safeFieldsMismatch("exact", "a|b|", "a|b|", "|", []string{"A", "B"}); msg != "" {
		t.Fatalf("safeFieldsMismatch reported a failure for equal strings (%d bytes)", len(msg))
	}

	failCmd := exec.Command("sh", "-c", "printf '%s' \"$SENTINEL\" >&2; printf '%s' \"$SENTINEL\"; exit 7")
	failCmd.Env = isolatedEnv(t.TempDir(), "/usr/bin:/bin", "SENTINEL="+stderrSentinel)
	_, exitErr := failCmd.Output()
	if exitErr == nil {
		t.Fatal("expected synthetic failing shell command to exit non-zero")
	}

	tests := []struct {
		name     string
		msg      string
		wantText string
	}{
		{
			name:     "safeMismatch redacts both got and want",
			msg:      safeMismatch("worker output", gotSentinel, wantSentinel),
			wantText: "output redacted",
		},
		{
			name:     "safeFieldsMismatch identifies field index without values",
			msg:      safeFieldsMismatch("sourced keys env", "ok|ok|ok|"+gotSentinel+"|", "ok|ok|ok|"+wantSentinel+"|", "|", []string{"ANTHROPIC_API_KEY", "TYPESAFE_API_KEY", "GH_TOKEN", "OPENAI_API_KEY"}),
			wantText: "3:OPENAI_API_KEY",
		},
		{
			name:     "safeFieldsMismatch field count redacts values",
			msg:      safeFieldsMismatch("sourced keys env", gotSentinel, wantSentinel+"|extra", "|", []string{"A", "B"}),
			wantText: "field count mismatch",
		},
		{
			name:     "safeFieldsMismatch trailing newline redacts values",
			msg:      safeFieldsMismatch("sourced keys env", gotSentinel+"\n", gotSentinel, "|", []string{"A"}),
			wantText: "trailing newline mismatch",
		},
		{
			name:     "safeExecFailure redacts ExitError stderr",
			msg:      safeExecFailure("fixture shell", exitErr),
			wantText: "exited with status 7 (output redacted)",
		},
		{
			name:     "safeExecFailure redacts raw error message",
			msg:      safeExecFailure("fixture shell", errors.New("OPENAI_API_KEY="+stderrSentinel)),
			wantText: "failed to run:",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.msg == "" {
				t.Fatal("expected a non-empty failure message")
			}
			for i, secret := range disallowed {
				if strings.Contains(tt.msg, secret) {
					t.Errorf("failure message disclosed forbidden synthetic sentinel %d", i)
				}
			}
			if !strings.Contains(tt.msg, tt.wantText) {
				t.Errorf("failure message (%d bytes) did not contain %q", len(tt.msg), tt.wantText)
			}
		})
	}
}
