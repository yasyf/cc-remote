package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/frontends/orca"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/state"
)

func TestOnlyKeysPicksTheNamedKeysAndRefusesOneTheConfigLacks(t *testing.T) {
	keys := map[string][]string{"github": {"gh", "auth", "token"}, "aws": {"aws"}, "anthropic": {"security"}}
	got, err := onlyKeys(keys, []string{"github", "aws"})
	if err != nil || !reflect.DeepEqual(got, map[string][]string{"github": keys["github"], "aws": keys["aws"]}) {
		t.Fatalf("onlyKeys(github,aws) = %v, %v; want just github and aws", got, err)
	}
	if got, _ := onlyKeys(keys, nil); !reflect.DeepEqual(got, keys) {
		t.Fatalf("onlyKeys(nil) = %v; want every key", got)
	}
	if _, err := onlyKeys(keys, []string{"trunk"}); err == nil {
		t.Fatal("onlyKeys(trunk) succeeded; want a refusal naming the missing key")
	}
}

func TestCaptureKeysWithoutTheAgentKeyCapturesTheRest(t *testing.T) {
	got, err := captureKeys(t.Context(), state.Dir(t.TempDir()), map[string][]string{"github": {"echo", "gh-sentinel"}}, orca.Agent{Kind: orca.AgentClaude})
	if err != nil || got.key != nil || string(got.github) != "gh-sentinel" {
		t.Fatalf("captureKeys(github only) = %q, %q, %v; want no model key and the GitHub token", got.key, got.github, err)
	}
}

type keysMachine struct {
	providers.Provider
	pushed map[string]string
}

func (m *keysMachine) Exec(_ context.Context, _ string, cmd []string, stdin io.Reader) (providers.Result, error) {
	raw, err := io.ReadAll(stdin)
	m.pushed[cmd[len(cmd)-1]] = string(raw)
	return providers.Result{}, err
}

func TestPushKeysLeavesOutAFailingKeyAndNamesWhyButRefusesWithoutTheAgentKey(t *testing.T) {
	dir := t.TempDir()
	script := func(name, body string) []string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return []string{path}
	}
	failing := script("failing", "echo leaked-sentinel; echo 'cannot mint: HTTP 502' >&2; exit 1")
	keys := map[string][]string{
		config.KeyAnthropic: script("anthropic", "echo sk-anthropic"),
		config.KeyGitHub:    script("github", "echo gho-user"),
		config.KeyTrunk:     failing,
		config.KeyGitHubApp: failing,
	}
	m := &keysMachine{pushed: map[string]string{}}
	expires, missing, err := pushKeys(t.Context(), m, state.Dir(t.TempDir()), keys, firstAuthor, "bx_1")
	if err != nil || expires != nil {
		t.Fatalf("pushKeys with failing trunk and github_app = %v, %v; want a push with no expiry", expires, err)
	}
	if len(missing) != 2 || !strings.HasPrefix(missing["trunk"], "trunk key command") || !strings.HasPrefix(missing["github_app"], "github_app key command") {
		t.Fatalf("missing = %v; want trunk and github_app named", missing)
	}
	for name, why := range missing {
		if !strings.HasSuffix(why, ": exit status 1") || strings.Contains(why, "sentinel") || strings.Contains(why, "502") {
			t.Errorf("missing[%s] = %q; want the exit status and nothing the command printed", name, why)
		}
	}
	env := m.pushed[orca.KeysScript]
	if !strings.Contains(env, "GH_TOKEN=gho-user") || !strings.Contains(env, "CCX_GITHUB_APP_TOKEN_FILE=") || strings.Contains(env, "TRUNK") {
		t.Errorf("exports = %q; want the GitHub token, the app token file an earlier push wrote, and no Trunk key", env)
	}
	if _, ok := m.pushed[orca.GitHubAppScript]; ok {
		t.Error("pushKeys wrote a GitHub App token though its command failed")
	}

	keys[config.KeyGitHubApp] = script("app", `echo '{"token":"ghs-app","expires_at":"2026-12-13T14:00:00Z"}'`)
	delete(keys, config.KeyTrunk)
	expires, missing, err = pushKeys(t.Context(), m, state.Dir(t.TempDir()), keys, firstAuthor, "bx_1")
	if err != nil || missing != nil || expires == nil || !expires.Equal(time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)) {
		t.Fatalf("pushKeys with every key = %v, %v, %v; want the app token's expiry and nothing missing", expires, missing, err)
	}
	if !strings.Contains(m.pushed[orca.GitHubAppScript], "ghs-app") {
		t.Errorf("app token = %q", m.pushed[orca.GitHubAppScript])
	}

	keys[config.KeyAnthropic] = failing
	if _, _, err := pushKeys(t.Context(), m, state.Dir(t.TempDir()), keys, firstAuthor, "bx_2"); err == nil || !strings.HasPrefix(err.Error(), "key command") {
		t.Errorf("pushKeys with a failing Claude key = %v; want a refusal", err)
	}
}
