package providers_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/providertest"
)

func TestSSHOptions(t *testing.T) {
	tests := []struct {
		name   string
		target providers.Target
		want   []string
	}{
		{
			"pinned behind a proxy",
			providers.Target{
				Host: "h", Port: 22, User: "u", IdentityFile: "/k", ProxyCommand: "proxy h",
				HostKeyPolicy: providers.HostKeyPolicy{Mode: providers.HostKeyPinned, Alias: "h.alias", KnownHostsFile: "/known"},
			},
			[]string{"HostName=h", "Port=22", "User=u", `IdentityFile="/k"`, "IdentitiesOnly=yes", "ProxyCommand=proxy h", "HostKeyAlias=h.alias", `UserKnownHostsFile="/known"`, "StrictHostKeyChecking=yes"},
		},
		{
			"proxy trusted with no key of its own",
			providers.Target{Host: "h", Port: 22, User: "u", ProxyCommand: "proxy h", HostKeyPolicy: providers.HostKeyPolicy{Mode: providers.HostKeyProxyTrusted}},
			[]string{"HostName=h", "Port=22", "User=u", "ProxyCommand=proxy h", "UserKnownHostsFile=/dev/null", "StrictHostKeyChecking=no"},
		},
		{
			"direct and pinned",
			providers.Target{
				Host: "h.tailnet", Port: 2222, User: "u",
				HostKeyPolicy: providers.HostKeyPolicy{Mode: providers.HostKeyPinned, Alias: "h.alias", KnownHostsFile: "/known"},
			},
			[]string{"HostName=h.tailnet", "Port=2222", "User=u", "HostKeyAlias=h.alias", `UserKnownHostsFile="/known"`, "StrictHostKeyChecking=yes"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.target.SSHOptions(); !slices.Equal(got, tt.want) {
				t.Errorf("SSHOptions() =\n%q\nwant\n%q", got, tt.want)
			}
			parsed := providertest.OpenSSHConfig(t, tt.target)
			if parsed["hostname"] != tt.target.Host || parsed["port"] != strconv.Itoa(tt.target.Port) {
				t.Errorf("ssh -G read %s:%s", parsed["hostname"], parsed["port"])
			}
		})
	}
	defer func() {
		if recover() == nil {
			t.Error("SSHOptions with no host key mode did not panic")
		}
	}()
	providers.Target{Host: "h", Port: 22, User: "u"}.SSHOptions()
}

func TestSSHOptionsKeepSpacesAndPercentSigns(t *testing.T) {
	target := providers.Target{
		Host:         "h",
		Port:         22,
		User:         "u",
		IdentityFile: "/tmp/a b/100%/k",
		ProxyCommand: providers.ShellQuote("/tmp/100%/cc-remote", "proxy", "--", "/x y/sprite", "-W", ":22"),
		HostKeyPolicy: providers.HostKeyPolicy{
			Mode:           providers.HostKeyPinned,
			Alias:          "h.alias",
			KnownHostsFile: "/tmp/a b/known_hosts",
		},
	}
	parsed := providertest.OpenSSHConfig(t, target)
	want := map[string]string{
		"identityfile":          "/tmp/a b/100%%/k",
		"proxycommand":          "/tmp/100%%/cc-remote proxy -- '/x y/sprite' -W :22",
		"hostkeyalias":          "h.alias",
		"userknownhostsfile":    "/tmp/a b/known_hosts",
		"stricthostkeychecking": "true",
	}
	for key, value := range want {
		if parsed[key] != value {
			t.Errorf("ssh parsed %s = %q, want %q", key, parsed[key], value)
		}
	}
}

func TestShellQuote(t *testing.T) {
	tests := []struct {
		words []string
		want  string
	}{
		{[]string{"printf", "%s", "a/b.c"}, "printf %s a/b.c"},
		{[]string{"a b", "it's", ""}, `'a b' 'it'\''s' ''`},
		{[]string{"$HOME", "*", "x;y"}, `'$HOME' '*' 'x;y'`},
	}
	for _, tt := range tests {
		if got := providers.ShellQuote(tt.words...); got != tt.want {
			t.Errorf("providers.ShellQuote(%q) = %s, want %s", tt.words, got, tt.want)
		}
		out, err := exec.Command("sh", "-c", `for w in `+providers.ShellQuote(tt.words...)+`; do printf '%s\0' "$w"; done`).Output()
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"); !slices.Equal(got, tt.words) {
			t.Errorf("sh split %s into %q, want %q", providers.ShellQuote(tt.words...), got, tt.words)
		}
	}
}

func TestCheckName(t *testing.T) {
	tests := []struct {
		name string
		ok   bool
	}{
		{"alpha", true},
		{"a-1", true},
		{"a", true},
		{"abcde", true},
		{"abcdef", false},
		{"", false},
		{"Alpha", false},
		{"-a", false},
		{"a-", false},
		{"a_b", false},
		{"../a", false},
		{"a/b", false},
	}
	for _, tt := range tests {
		if err := providers.CheckName(tt.name, 5); (err == nil) != tt.ok {
			t.Errorf("providers.CheckName(%q) = %v, want ok %v", tt.name, err, tt.ok)
		}
	}
}

func TestRecords(t *testing.T) {
	records := providers.Records{Dir: filepath.Join(t.TempDir(), "machines")}
	created := time.Date(2026, 9, 30, 12, 0, 0, 231641000, time.UTC)
	labels, err := records.Labels("alpha", created)
	if err != nil || labels != nil {
		t.Fatalf("Labels of an unrecorded machine = %v, %v", labels, err)
	}
	want := map[string]string{"team": "a", "cc-remote/workspace": "w1"}
	if err := records.Save("alpha", want, created); err != nil {
		t.Fatal(err)
	}
	if got, err := records.Labels("alpha", created); err != nil || !maps.Equal(got, want) {
		t.Errorf("Labels = %v, %v; want %v", got, err, want)
	}
	if got, err := records.Labels("alpha", created.Add(time.Second)); err != nil || got != nil {
		t.Errorf("Labels of a machine created at another time = %v, %v; want none, the record is another machine's receipt", got, err)
	}
	entries, err := os.ReadDir(records.Dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "alpha.json" {
		t.Errorf("records dir holds %v, %v; want only alpha.json", entries, err)
	}
	if err := records.Remove("alpha"); err != nil {
		t.Fatal(err)
	}
	if err := records.Remove("alpha"); err != nil {
		t.Errorf("removing a missing record = %v", err)
	}
	if got, err := records.Labels("alpha", created); err != nil || got != nil {
		t.Errorf("Labels after Remove = %v, %v", got, err)
	}
	if err := records.Save("alpha", want, created); err != nil {
		t.Fatal(err)
	}
	if pid, ok, err := records.Step("alpha", "s1"); err != nil || ok || pid != "" {
		t.Errorf("Step before SaveStep = %q, %t, %v", pid, ok, err)
	}
	if err := records.SaveStep("alpha", "s1", "42"); err != nil {
		t.Fatal(err)
	}
	if pid, ok, err := records.Step("alpha", "s1"); err != nil || !ok || pid != "42" {
		t.Errorf("Step after SaveStep = %q, %t, %v; want 42, true", pid, ok, err)
	}
	if got, err := records.Labels("alpha", created); err != nil || !maps.Equal(got, want) {
		t.Errorf("Labels after SaveStep = %v, %v; want %v", got, err, want)
	}
	if err := records.RemoveStep("alpha", "s1"); err != nil {
		t.Fatal(err)
	}
	if pid, ok, err := records.Step("alpha", "s1"); err != nil || ok || pid != "" {
		t.Errorf("Step after RemoveStep = %q, %t, %v", pid, ok, err)
	}
}

func TestRecordsConcurrentSaveStep(t *testing.T) {
	records := providers.Records{Dir: filepath.Join(t.TempDir(), "machines")}
	created := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	if err := records.Save("alpha", map[string]string{"team": "a"}, created); err != nil {
		t.Fatal(err)
	}
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Go(func() {
			errs <- records.SaveStep("alpha", "s"+strconv.Itoa(i), strconv.Itoa(100+i))
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("SaveStep = %v", err)
		}
	}
	for i := range n {
		step := "s" + strconv.Itoa(i)
		want := strconv.Itoa(100 + i)
		if pid, ok, err := records.Step("alpha", step); err != nil || !ok || pid != want {
			t.Errorf("Step(%s) = %q, %t, %v; want %q, true", step, pid, ok, err, want)
		}
	}
	if err := records.Remove("alpha"); err != nil {
		t.Fatalf("Remove = %v", err)
	}
	entries, err := os.ReadDir(records.Dir)
	if err != nil || len(entries) != 0 {
		t.Errorf("records dir after Remove holds %v, %v; want empty", entries, err)
	}
}

func TestOSRunner(t *testing.T) {
	result, err := providers.OSRunner{}.Run(t.Context(), providers.Command{Name: "sh", Args: []string{"-c", "cat; echo e >&2; exit 4"}, Stdin: strings.NewReader("in")})
	if err != nil || string(result.Stdout) != "in" || string(result.Stderr) != "e\n" || result.ExitCode != 4 {
		t.Errorf("Run = %+v, %v", result, err)
	}
	if _, err := (providers.OSRunner{}).Run(t.Context(), providers.Command{Name: "cc-remote-no-such-binary"}); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("Run of a missing binary = %v, want exec.ErrNotFound", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (providers.OSRunner{}).Run(ctx, providers.Command{Name: "sleep", Args: []string{"5"}}); !errors.Is(err, context.Canceled) {
		t.Errorf("Run with a canceled context = %v, want context.Canceled", err)
	}
}

func TestOSRunnerScopesItsEnvironmentToTheChild(t *testing.T) {
	t.Setenv("CC_REMOTE_SCOPED", "ambient")
	t.Setenv("CC_REMOTE_INHERITED", "kept")
	show := providers.Command{Name: "sh", Args: []string{"-c", `printf '%s|%s' "$CC_REMOTE_SCOPED" "$CC_REMOTE_INHERITED"`}}
	for _, tt := range []struct {
		env  []string
		want string
	}{
		{nil, "ambient|kept"},
		{[]string{"CC_REMOTE_SCOPED=child"}, "child|kept"},
	} {
		show.Env = tt.env
		result, err := providers.OSRunner{}.Run(t.Context(), show)
		if err != nil || string(result.Stdout) != tt.want {
			t.Errorf("Run with env %q = %q, %v; want %q", tt.env, result.Stdout, err, tt.want)
		}
	}
	if got := os.Getenv("CC_REMOTE_SCOPED"); got != "ambient" {
		t.Errorf("the controller's own environment changed to %q", got)
	}
}

func TestOutput(t *testing.T) {
	out, err := providers.Output(t.Context(), providers.OSRunner{}, providers.Command{Name: "printf", Args: []string{"ok"}})
	if err != nil || string(out) != "ok" {
		t.Errorf("Output = %q, %v", out, err)
	}
	_, err = providers.Output(t.Context(), providers.OSRunner{}, providers.Command{Name: "sh", Args: []string{"-c", "echo boom >&2; exit 2"}})
	var failed *providers.CommandError
	if !errors.As(err, &failed) || err.Error() != "sh -c echo boom >&2; exit 2: exit 2: boom" {
		t.Errorf("Output = %v, want a providers.CommandError", err)
	}
}
