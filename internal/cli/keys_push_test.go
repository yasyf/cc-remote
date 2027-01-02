package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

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
	shm  string
	cmds [][]string
}

func (m *keysMachine) Exec(ctx context.Context, _ string, cmd []string, stdin io.Reader) (providers.Result, error) {
	m.cmds = append(m.cmds, append([]string(nil), cmd...))
	script := strings.ReplaceAll(cmd[len(cmd)-1], "/dev/shm/cc-remote", m.shm)
	run := exec.CommandContext(ctx, "sh", "-c", script)
	run.Stdin = stdin
	err := run.Run()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return providers.Result{ExitCode: exit.ExitCode()}, nil
	}
	return providers.Result{}, err
}

func (m *keysMachine) file(t *testing.T, path string) string {
	raw, err := os.ReadFile(strings.ReplaceAll(path, "/dev/shm/cc-remote", m.shm))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(raw)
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
	m := &keysMachine{shm: filepath.Join(t.TempDir(), "shm")}
	expires, missing, err := pushKeys(t.Context(), m, state.Dir(t.TempDir()), keys, firstAuthor, "bx_1", nil)
	if err != nil || expires != nil {
		t.Fatalf("pushKeys with failing trunk and github_app = %v, %v; want a push with no expiry", expires, err)
	}
	if len(missing) != 2 || !strings.HasPrefix(missing["trunk"], "trunk key command") || !strings.HasPrefix(missing["github_app"], "github_app key command") {
		t.Fatalf("missing = %v; want trunk and github_app named", missing)
	}
	for name, why := range missing {
		if !strings.HasSuffix(why, ": exit status 1") || strings.Contains(why, "sentinel") || strings.Contains(why, "HTTP 502") {
			t.Errorf("missing[%s] = %q; want the exit status and nothing the command printed", name, why)
		}
	}
	env := m.file(t, orca.KeysFile)
	if !strings.Contains(env, "GH_TOKEN=gho-user") || !strings.Contains(env, "CCX_GITHUB_APP_TOKEN_FILE=") || strings.Contains(env, "TRUNK") {
		t.Errorf("exports = %q; want the GitHub token, the app token file an earlier push wrote, and no Trunk key", env)
	}
	if app := m.file(t, orca.GitHubAppFile); app != "" {
		t.Errorf("pushKeys wrote a GitHub App token %q though its command failed", app)
	}

	keys[config.KeyGitHubApp] = script("app", `echo '{"token":"ghs-app","expires_at":"2026-12-13T14:00:00Z"}'`)
	delete(keys, config.KeyTrunk)
	expires, missing, err = pushKeys(t.Context(), m, state.Dir(t.TempDir()), keys, firstAuthor, "bx_1", nil)
	if err != nil || missing != nil || expires == nil || !expires.Equal(time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)) {
		t.Fatalf("pushKeys with every key = %v, %v, %v; want the app token's expiry and nothing missing", expires, missing, err)
	}
	if app := m.file(t, orca.GitHubAppFile); !strings.Contains(app, "ghs-app") {
		t.Errorf("app token = %q", app)
	}

	keys[config.KeyAnthropic] = failing
	if _, _, err := pushKeys(t.Context(), m, state.Dir(t.TempDir()), keys, firstAuthor, "bx_2", nil); err == nil || !strings.HasPrefix(err.Error(), "key command") {
		t.Errorf("pushKeys with a failing Claude key = %v; want a refusal", err)
	}
}

func TestPushKeysWithAFailingKeyLeavesTheExportsAnEarlierPushForTheSameKeysWrote(t *testing.T) {
	dir := t.TempDir()
	script := func(name, body string) []string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return []string{path}
	}
	failing := script("failing", "echo leaked-sentinel; exit 1")
	app := script("app", `echo '{"token":"ghs-first","expires_at":"2026-12-13T14:00:00Z"}'`)
	keys := map[string][]string{
		config.KeyAnthropic: script("anthropic", "echo sk-anthropic"),
		config.KeyGitHub:    script("github", "echo gho-first"),
		config.KeyGitHubApp: app,
	}
	m := &keysMachine{shm: filepath.Join(t.TempDir(), "shm")}
	push := func() map[string]string {
		t.Helper()
		_, missing, err := pushKeys(t.Context(), m, state.Dir(t.TempDir()), keys, firstAuthor, "bx_1", nil)
		if err != nil {
			t.Fatalf("pushKeys = %v", err)
		}
		return missing
	}
	if missing := push(); missing != nil {
		t.Fatalf("first push missing = %v; want every key", missing)
	}
	first := m.file(t, orca.KeysFile)
	if !strings.HasPrefix(first, orca.KeysHeader([]string{"anthropic", "github", "github_app"})+"\n") || !strings.Contains(first, "GH_TOKEN=gho-first") {
		t.Fatalf("first exports = %q; want the key names first and the GitHub token", first)
	}

	keys[config.KeyGitHub], keys[config.KeyGitHubApp] = failing, failing
	if missing := push(); len(missing) != 2 {
		t.Fatalf("renewal missing = %v; want github and github_app", missing)
	}
	if got := m.file(t, orca.KeysFile); got != first {
		t.Errorf("renewal with a failing github key rewrote the exports to %q; want the earlier %q", got, first)
	}
	if got := m.file(t, orca.GitHubAppFile); !strings.Contains(got, "ghs-first") {
		t.Errorf("renewal with a failing github_app key left app token %q; want the earlier one", got)
	}

	keys[config.KeyGitHub] = script("github2", "echo gho-second")
	keys[config.KeyGitHubApp] = app
	if missing := push(); missing != nil {
		t.Fatalf("recovered push missing = %v", missing)
	}
	if got := m.file(t, orca.KeysFile); !strings.Contains(got, "GH_TOKEN=gho-second") {
		t.Errorf("a push where every key succeeds left exports %q; want the new GitHub token", got)
	}

	delete(keys, config.KeyAnthropic)
	keys[config.KeyGitHubApp] = failing
	if missing := push(); len(missing) != 1 {
		t.Fatalf("narrower push missing = %v; want github_app", missing)
	}
	if got := m.file(t, orca.KeysFile); strings.Contains(got, "sk-anthropic") || !strings.HasPrefix(got, orca.KeysHeader([]string{"github", "github_app"})+"\n") {
		t.Errorf("a push for fewer keys with one failing kept exports %q; want only the keys it was asked for", got)
	}
}

func TestPushKeysWithGrantSkipsLocalAWSAndGitHubMintingAndClearsStaleFiles(t *testing.T) {
	dir := t.TempDir()
	script := func(name, body string) []string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return []string{path}
	}
	ranMarker := filepath.Join(dir, "ran")
	forbidden := script("forbidden", "echo called >> "+ranMarker+"; exit 99")
	keys := map[string][]string{
		config.KeyAnthropic: script("anthropic", "echo sk-anthropic"),
		config.KeyTrunk:     script("trunk", "echo trunk-key"),
		config.KeyAWS:       forbidden,
		config.KeyGitHub:    forbidden,
		config.KeyGitHubApp: forbidden,
	}

	shm := filepath.Join(t.TempDir(), "shm")
	if err := os.MkdirAll(shm, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []string{"aws.json", "aws-credentials", "github-app.json"} {
		if err := os.WriteFile(filepath.Join(shm, stale), []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	nonGrantHeader := orca.KeysHeader([]string{"anthropic", "trunk"})
	if err := os.WriteFile(filepath.Join(shm, "keys.env"), []byte(nonGrantHeader+"\nexport GH_TOKEN=old\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	m := &keysMachine{shm: shm}
	grant := &grantSpec{
		URL:   "https://creds.example.test",
		Grant: []byte("grant-sentinel-9182"),
		Repo:  "acme/widget",
	}
	expires, missing, err := pushKeys(t.Context(), m, state.Dir(t.TempDir()), keys, firstAuthor, "bx_1", grant)
	if err != nil || expires != nil || missing != nil {
		t.Fatalf("pushKeys with grant = %v, %v, %v; want no expiry, nothing missing, nil err", expires, missing, err)
	}
	if _, err := os.Stat(ranMarker); !os.IsNotExist(err) {
		t.Fatalf("caller ran a local AWS or GitHub key command despite grant")
	}
	for _, argv := range m.cmds {
		for _, arg := range argv {
			if strings.Contains(arg, "grant-sentinel-9182") {
				t.Errorf("remote exec argv carried the grant secret")
			}
		}
	}
	for _, stale := range []string{"aws.json", "aws-credentials", "github-app.json"} {
		if _, err := os.Stat(filepath.Join(shm, stale)); !os.IsNotExist(err) {
			t.Errorf("stale %s survived grant push", stale)
		}
	}

	var stored struct {
		URL   string `json:"url"`
		Grant string `json:"grant"`
		Repo  string `json:"repo"`
	}
	if err := json.Unmarshal([]byte(m.file(t, orca.GrantFile)), &stored); err != nil {
		t.Fatalf("decode credentials.json: %v", err)
	}
	if stored.URL != grant.URL || stored.Grant != string(grant.Grant) || stored.Repo != grant.Repo {
		t.Errorf("credentials.json = %+v; want %s / %s", stored, grant.URL, grant.Repo)
	}
	env := m.file(t, orca.KeysFile)
	if !strings.Contains(env, "ANTHROPIC_API_KEY=sk-anthropic") || !strings.Contains(env, "TRUNK_MERGE_API_KEY=trunk-key") {
		t.Errorf("grant push dropped non-AWS/GitHub keys: %q", env)
	}
	if strings.Contains(env, "export GH_TOKEN=") || strings.Contains(env, "export AWS_SHARED_CREDENTIALS_FILE=") || strings.Contains(env, "export CCX_GITHUB_APP_TOKEN_FILE=") {
		t.Errorf("grant keys.env exported static AWS or GitHub vars: %q", env)
	}

	keys[config.KeyTrunk] = script("failing-trunk", "exit 1")
	if _, missing, err := pushKeys(t.Context(), m, state.Dir(t.TempDir()), keys, firstAuthor, "bx_1", grant); err != nil || len(missing) != 1 {
		t.Fatalf("repeat grant push with failing trunk = %v, %v; want missing trunk", missing, err)
	}
	if got := m.file(t, orca.KeysFile); got != env {
		t.Errorf("repeat grant push with failing trunk overwrote earlier grant exports")
	}

	if err := os.WriteFile(filepath.Join(shm, "keys.env"), []byte(nonGrantHeader+"\nexport GH_TOKEN=old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, missing, err := pushKeys(t.Context(), m, state.Dir(t.TempDir()), keys, firstAuthor, "bx_1", grant); err != nil || len(missing) != 1 {
		t.Fatalf("transition grant push with failing trunk = %v, %v; want missing trunk", missing, err)
	}
	if got := m.file(t, orca.KeysFile); strings.Contains(got, "GH_TOKEN=old") || !strings.Contains(got, "credential-service") {
		t.Errorf("grant push with a failing optional key kept stale non-grant exports: %q", got)
	}
}

func TestReadGrantRejectsInvalidInputs(t *testing.T) {
	dir := t.TempDir()
	writeFile := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	validFile := writeFile("valid", "grant-abc123\n")
	emptyFile := writeFile("empty", "   \n")
	multilineFile := writeFile("multiline", "grant-secret-part1\ngrant-secret-part2\n")

	for _, tt := range []struct {
		name     string
		rawURL   string
		path     string
		wantText string
	}{
		{"url without grant file", "https://creds.example.test", "", "passed together"},
		{"grant file without url", "", validFile, "passed together"},
		{"http url", "http://creds.example.test", validFile, "https URL"},
		{"url with userinfo", "https://user@creds.example.test", validFile, "https URL"},
		{"url with query", "https://creds.example.test?a=1", validFile, "https URL"},
		{"url with fragment", "https://creds.example.test#frag", validFile, "https URL"},
		{"empty grant", "https://creds.example.test", emptyFile, "empty"},
		{"multiline grant", "https://creds.example.test", multilineFile, "single bearer token"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			_, err := readGrant(cmd, tt.rawURL, tt.path)
			if err == nil || !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("readGrant(%q, %q) = %v; want %q", tt.rawURL, tt.path, err, tt.wantText)
			}
			if strings.Contains(err.Error(), "grant-secret-part1") {
				t.Errorf("readGrant error disclosed grant bytes: %v", err)
			}
		})
	}

	cmd := &cobra.Command{}
	cmd.SetIn(strings.NewReader("  grant-from-stdin \n"))
	got, err := readGrant(cmd, "https://creds.example.test/prefix///", "-")
	if err != nil {
		t.Fatalf("readGrant(stdin) = %v", err)
	}
	if got.URL != "https://creds.example.test/prefix" || !bytes.Equal(got.Grant, []byte("grant-from-stdin")) {
		t.Errorf("readGrant(stdin) = %q / %q; want normalized URL and trimmed grant", got.URL, got.Grant)
	}
}
