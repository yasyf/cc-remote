package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yasyf/cc-remote/internal/frontends/orca"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/workspace"
)

type scriptedRex struct {
	t       *testing.T
	replies map[string]providers.Result
	calls   []string
	onCall  func(string)
}

func (s *scriptedRex) Run(_ context.Context, cmd providers.Command) (providers.Result, error) {
	command := cmd.String()
	if s.onCall != nil {
		s.onCall(command)
	}
	s.calls = append(s.calls, command)
	reply, ok := s.replies[command]
	if !ok {
		s.t.Errorf("unexpected rex call: %s", command)
		return providers.Result{}, fmt.Errorf("unexpected rex call: %s", command)
	}
	return reply, nil
}

func TestSelectAttachSurface(t *testing.T) {
	tests := []struct {
		name    string
		via     string
		env     map[string]string
		want    attachChoice
		wantErr string
	}{
		{
			name: "default prefers rex",
			want: attachChoice{surface: attachViaRex, reason: "default"},
		},
		{
			name: "REX_BLOCK selects rex",
			env:  map[string]string{"REX_BLOCK": "block:1"},
			want: attachChoice{surface: attachViaRex, reason: "REX_BLOCK is set"},
		},
		{
			name: "ORCA_TERMINAL_HANDLE selects orca",
			env:  map[string]string{"ORCA_TERMINAL_HANDLE": "term-1"},
			want: attachChoice{surface: attachViaOrca, reason: "ORCA_TERMINAL_HANDLE is set"},
		},
		{
			name: "REX_BLOCK wins over ORCA_TERMINAL_HANDLE",
			env:  map[string]string{"REX_BLOCK": "block:1", "ORCA_TERMINAL_HANDLE": "term-1"},
			want: attachChoice{surface: attachViaRex, reason: "REX_BLOCK is set"},
		},
		{
			name: "--via rex overrides ORCA_TERMINAL_HANDLE",
			via:  "rex",
			env:  map[string]string{"ORCA_TERMINAL_HANDLE": "term-1"},
			want: attachChoice{surface: attachViaRex, reason: "--via rex"},
		},
		{
			name: "--via orca overrides REX_BLOCK",
			via:  "orca",
			env:  map[string]string{"REX_BLOCK": "block:1"},
			want: attachChoice{surface: attachViaOrca, reason: "--via orca"},
		},
		{
			name: "--via orca overrides default",
			via:  "orca",
			want: attachChoice{surface: attachViaOrca, reason: "--via orca"},
		},
		{
			name:    "invalid --via is rejected",
			via:     "tmux",
			wantErr: `--via "tmux": expected rex or orca`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := selectAttachSurface(tt.via, env(tt.env))
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("selectAttachSurface(%q) = %+v, %v; want error %q", tt.via, got, err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("selectAttachSurface(%q) = %+v, %v; want %+v", tt.via, got, err, tt.want)
			}
		})
	}
}

func TestAttachRexFailsWithoutFallbackWhenRexIsMissing(t *testing.T) {
	w := newFirstWorker(t, nil, true)
	before := len(w.provider.Calls())
	rex := rexClient{
		lookPath: func(string) (string, error) { return "", exec.ErrNotFound },
		runner:   &scriptedRex{t: t, replies: map[string]providers.Result{}},
	}
	_, err := runAttach(
		t.Context(),
		w.session,
		attachChoice{surface: attachViaRex, reason: "default"},
		"task-a",
		rex,
		silentOrca{t},
		func(*workspace.Session) (orca.Runtime, error) {
			t.Error("orca runtime loaded despite rex surface")
			return orca.Runtime{}, nil
		},
	)
	if err == nil || !strings.Contains(err.Error(), rexDownloadURL) {
		t.Fatalf("runAttach = %v, want error naming %s", err, rexDownloadURL)
	}
	if after := w.provider.Calls()[before:]; len(after) != 0 {
		t.Errorf("provider calls after missing rex = %q, want none", after)
	}
}

func TestAttachRexRegistersHostOnceAndCreatesSessionOnlyWhenMissing(t *testing.T) {
	tests := []struct {
		name         string
		hostsJSON    string
		addResult    providers.Result
		sessionsJSON string
		newJSON      string
		wantCalls    func(root string) []string
		wantSession  string
		wantExisting bool
		wantErr      string
	}{
		{
			name:         "adds missing host and creates session",
			hostsJSON:    `{"hosts":[{"host":{"label":"other","endpoints":["ssh://other"]},"from":"home","held":false}]}`,
			sessionsJSON: `{"sessions":[{"session_id":"session:other","label":"other"}]}`,
			newJSON:      `{"session_id":"session:new-1"}`,
			wantCalls: func(root string) []string {
				return []string{
					"rex hosts list --json",
					"rex hosts add task-a ssh://task-a",
					"rex -S task-a ls --json",
					"rex -S task-a new task-a -c " + root + " --json",
				}
			},
			wantSession: "session:new-1",
		},
		{
			name:         "skips hosts add when host is already listed ignoring case",
			hostsJSON:    `{"hosts":[{"host":{"label":"Task-A","endpoints":["ssh://Task-A"]},"from":"home","held":false}]}`,
			sessionsJSON: `{"sessions":[]}`,
			newJSON:      `{"session_id":"session:new-2"}`,
			wantCalls: func(root string) []string {
				return []string{
					"rex hosts list --json",
					"rex -S task-a ls --json",
					"rex -S task-a new task-a -c " + root + " --json",
				}
			},
			wantSession: "session:new-2",
		},
		{
			name:         "reuses existing session labelled after the workspace",
			hostsJSON:    `{"hosts":[{"host":{"label":"task-a","endpoints":["ssh://task-a"]},"from":"home","held":false}]}`,
			sessionsJSON: `{"sessions":[{"session_id":"session:existing-1","label":"task-a"}]}`,
			wantCalls: func(string) []string {
				return []string{
					"rex hosts list --json",
					"rex -S task-a ls --json",
				}
			},
			wantSession:  "session:existing-1",
			wantExisting: true,
		},
		{
			name:      "propagates hosts add failure",
			hostsJSON: `{"hosts":[]}`,
			addResult: providers.Result{Stderr: []byte("permission denied\n"), ExitCode: 1},
			wantCalls: func(string) []string {
				return []string{
					"rex hosts list --json",
					"rex hosts add task-a ssh://task-a",
				}
			},
			wantErr: "add rex host task-a",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newFirstWorker(t, nil, true)
			fragment := w.session.Config.State().SSH("task-a")
			if err := os.Remove(fragment); err != nil {
				t.Fatal(err)
			}
			before := len(w.provider.Calls())
			newCmd := "rex -S task-a new task-a -c " + w.root + " --json"
			replies := map[string]providers.Result{
				"rex hosts list --json":             {Stdout: []byte(tt.hostsJSON)},
				"rex hosts add task-a ssh://task-a": tt.addResult,
				"rex -S task-a ls --json":           {Stdout: []byte(tt.sessionsJSON)},
				newCmd:                              {Stdout: []byte(tt.newJSON)},
			}
			checkedFragment := false
			fake := &scriptedRex{
				t:       t,
				replies: replies,
				onCall: func(string) {
					if checkedFragment {
						return
					}
					checkedFragment = true
					raw, err := os.ReadFile(fragment)
					if err != nil || !strings.Contains(string(raw), "Host task-a\n") {
						t.Errorf("ssh fragment before rex = %q, %v; want fresh Host task-a", raw, err)
					}
				},
			}
			rex := rexClient{
				lookPath: func(string) (string, error) { return "rex", nil },
				runner:   fake,
			}
			got, err := runAttach(
				t.Context(),
				w.session,
				attachChoice{surface: attachViaRex, reason: "default"},
				"task-a",
				rex,
				silentOrca{t},
				nil,
			)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("runAttach = %+v, %v; want error containing %q", got, err, tt.wantErr)
				}
			} else {
				if err != nil {
					t.Fatalf("runAttach = %v", err)
				}
				want := attachResult{
					Workspace:   "task-a",
					Surface:     attachViaRex,
					Reason:      "default",
					ProjectRoot: w.root,
					Address:     "ssh://task-a",
					SessionID:   tt.wantSession,
					Existing:    tt.wantExisting,
				}
				if got != want {
					t.Errorf("result = %+v, want %+v", got, want)
				}
			}
			if !slices.Equal(fake.calls, tt.wantCalls(w.root)) {
				t.Errorf("rex calls =\n%q\nwant\n%q", fake.calls, tt.wantCalls(w.root))
			}
			if !slices.Contains(w.provider.Calls()[before:], "wake task-a") {
				t.Errorf("provider calls = %q, want wake task-a", w.provider.Calls()[before:])
			}
		})
	}
}

func TestAttachRexRefusesWorkspaceWithoutSSH(t *testing.T) {
	w := newFirstWorker(t, &providers.ComputeInstance{
		Container:     "agent",
		Endpoint:      "https://compute.test",
		ContainerPort: 18766,
		ExportedPort:  30000,
		IngressDomain: "us.test.nscluster.cloud",
	}, true)
	fake := &scriptedRex{t: t, replies: map[string]providers.Result{}}
	rex := rexClient{
		lookPath: func(string) (string, error) { return "rex", nil },
		runner:   fake,
	}
	_, err := runAttach(
		t.Context(),
		w.session,
		attachChoice{surface: attachViaRex, reason: "--via rex"},
		"task-a",
		rex,
		silentOrca{t},
		nil,
	)
	if err == nil || !strings.Contains(err.Error(), "no SSH access for rex") {
		t.Fatalf("runAttach = %v, want no SSH access error", err)
	}
	if len(fake.calls) != 0 {
		t.Errorf("rex calls = %q, want none", fake.calls)
	}
}

func TestAttachOrcaPairsAndAddsRepoWithoutStartingAWorker(t *testing.T) {
	w := newFirstWorker(t, nil, true)
	envelope := func(runtimeID, result string) string {
		return `{"ok":true,"result":` + result + `,"_meta":{"runtimeId":"` + runtimeID + `"}}`
	}
	scope := " --environment task-a --json"
	commands := []string{
		"environment add --name task-a --pairing-code orca://pair?code=private --json",
		"status" + scope,
		"repo add --path " + w.root + scope,
	}
	fake := &scriptedOrca{t: t, replies: map[string]string{
		commands[0]: envelope("local", `{"environment":{"id":"env-1","name":"task-a"}}`),
		commands[1]: envelope("rt-1", `{"runtime":{"state":"ready","reachable":true,"runtimeId":"rt-1"}}`),
		commands[2]: envelope("rt-1", `{"repo":{"id":"repo-1","path":"`+w.root+`"}}`),
	}}
	loadRuntime := func(*workspace.Session) (orca.Runtime, error) {
		return orca.Runtime{Entry: "tools/orca/AppRun"}, nil
	}
	got, err := runAttach(
		t.Context(),
		w.session,
		attachChoice{surface: attachViaOrca, reason: "ORCA_TERMINAL_HANDLE is set"},
		"task-a",
		rexClient{},
		fake,
		loadRuntime,
	)
	if err != nil {
		t.Fatalf("first runAttach = %v", err)
	}
	loaded, err := loadTask(w.session.Config.State(), "task-a")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Forward != nil {
		t.Cleanup(func() { _ = os.Remove(filepath.Dir(loaded.Forward.Control)) })
	}
	want := attachResult{
		Workspace:     "task-a",
		Surface:       attachViaOrca,
		Reason:        "ORCA_TERMINAL_HANDLE is set",
		ProjectRoot:   w.root,
		Environment:   "task-a",
		EnvironmentID: "env-1",
		RuntimeID:     "rt-1",
		RepoID:        "repo-1",
	}
	if got != want {
		t.Errorf("first result = %+v, want %+v", got, want)
	}
	if !slices.Equal(fake.calls, commands) {
		t.Errorf("orca calls =\n%q\nwant\n%q", fake.calls, commands)
	}
	if loaded.Terminal != "" || loaded.WorktreeID != "" || loaded.Brief != nil || len(loaded.Receipts) != 0 {
		t.Errorf("task recorded worker state: %+v", loaded)
	}
	if _, err := os.Stat(w.keys); !os.IsNotExist(err) {
		t.Errorf("attach read worker keys: %v", err)
	}
	if _, err := os.Stat(w.session.Config.State().OrcaKept("task-a")); err != nil {
		t.Errorf("attach did not mark task kept: %v", err)
	}
	w.free("task-a")

	beforeSecond := len(w.provider.Calls())
	listed := &scriptedOrca{t: t, replies: map[string]string{
		"environment list --json": envelope("local", `{"environments":[{"id":"env-1","name":"task-a"}]}`),
	}}
	second, err := runAttach(
		t.Context(),
		w.session,
		attachChoice{surface: attachViaOrca, reason: "--via orca"},
		"task-a",
		rexClient{},
		listed,
		func(*workspace.Session) (orca.Runtime, error) {
			t.Error("already-paired workspace loaded runtime to re-pair")
			return orca.Runtime{}, nil
		},
	)
	if err != nil {
		t.Fatalf("second runAttach = %v", err)
	}
	wantSecond := want
	wantSecond.Reason = "--via orca"
	wantSecond.AlreadyPaired = true
	if second != wantSecond {
		t.Errorf("second result = %+v, want %+v", second, wantSecond)
	}
	if !slices.Equal(listed.calls, []string{"environment list --json"}) {
		t.Errorf("second orca calls = %q, want only environment list", listed.calls)
	}
	if after := w.provider.Calls()[beforeSecond:]; len(after) != 0 {
		t.Errorf("already-paired attach touched provider: %q", after)
	}
	w.free("task-a")

	repaired := &scriptedOrca{t: t, replies: map[string]string{
		"environment list --json": envelope("local", `{"environments":[]}`),
		commands[0]:               envelope("local", `{"environment":{"id":"env-2","name":"task-a"}}`),
		commands[1]:               envelope("rt-1", `{"runtime":{"state":"ready","reachable":true,"runtimeId":"rt-1"}}`),
		commands[2]:               envelope("rt-1", `{"repo":{"id":"repo-2","path":"`+w.root+`"}}`),
	}}
	third, err := runAttach(
		t.Context(),
		w.session,
		attachChoice{surface: attachViaOrca, reason: "--via orca"},
		"task-a",
		rexClient{},
		repaired,
		func(*workspace.Session) (orca.Runtime, error) {
			return orca.Runtime{Entry: "tools/orca/AppRun", Supervised: true}, nil
		},
	)
	if err != nil {
		t.Fatalf("third runAttach = %v", err)
	}
	reloaded, err := loadTask(w.session.Config.State(), "task-a")
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Forward != nil {
		t.Cleanup(func() { _ = os.Remove(filepath.Dir(reloaded.Forward.Control)) })
	}
	wantThird := want
	wantThird.Reason = "--via orca"
	wantThird.EnvironmentID = "env-2"
	wantThird.RepoID = "repo-2"
	if third != wantThird {
		t.Errorf("third result = %+v, want %+v", third, wantThird)
	}
	wantRepairedCalls := append([]string{"environment list --json", "environment list --json"}, commands...)
	if !slices.Equal(repaired.calls, wantRepairedCalls) {
		t.Errorf("repaired orca calls =\n%q\nwant\n%q", repaired.calls, wantRepairedCalls)
	}
	if reloaded.Terminal != "" || reloaded.WorktreeID != "" || reloaded.Brief != nil || len(reloaded.Receipts) != 0 {
		t.Errorf("repaired task recorded worker state: %+v", reloaded)
	}
	if _, err := os.Stat(w.keys); !os.IsNotExist(err) {
		t.Errorf("repaired attach read worker keys: %v", err)
	}
	w.free("task-a")
}
