package workspace_test

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yasyf/cc-remote/internal/providers/providertest"
	"github.com/yasyf/cc-remote/internal/tailnet"
	"github.com/yasyf/cc-remote/internal/workspace"
	"github.com/yasyf/cc-remote/internal/workspace/workspacetest"
)

func TestFakeProviderSatisfiesTheLifecycleContract(t *testing.T) {
	workspacetest.Run(t, func(t *testing.T) workspacetest.Harness {
		local := workspacetest.NewLocalExec(t)
		return workspacetest.Harness{
			Provider: &providertest.Fake{Handle: local.Handle},
			Kind:     "fake",
			Platform: workspace.Platform{Daemon: tailnet.Daemon{Mode: tailnet.Userspace, Supervisor: tailnet.Setsid}},
			Root:     local.Root + "/machines",
		}
	})
}

func TestCheckoutSavesHowLongEachGitStepTook(t *testing.T) {
	local := workspacetest.NewLocalExec(t)
	bin := t.TempDir()
	clock := "#!/bin/sh\nnow=$(($(cat \"$HOME/clock\" 2> /dev/null || echo 0) + 10))\necho $now > \"$HOME/clock\"\necho $now\n"
	if err := os.WriteFile(filepath.Join(bin, "date"), []byte(clock), 0o700); err != nil {
		t.Fatal(err)
	}
	local.Path = bin + ":" + local.Path
	home := local.Home("ws-1")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"attributes": "README filter=writing\n",
		".gitconfig": "[core]\n\tattributesFile = ~/attributes\n[filter \"writing\"]\n\tsmudge = touch ~/writing && cat\n",
	} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := workspacetest.Open(t, workspacetest.Harness{
		Provider: &providertest.Fake{Handle: local.Handle},
		Kind:     "fake",
		Platform: workspace.Platform{Daemon: tailnet.Daemon{Mode: tailnet.Userspace, Supervisor: tailnet.Setsid}},
		Root:     local.Root + "/machines",
	})
	var logged strings.Builder
	s.Log = slog.New(slog.NewTextHandler(&logged, nil))
	if _, err := s.Create(t.Context(), "ws-1", workspace.Source{Ref: "main"}); err != nil {
		t.Fatal(err)
	}
	cloned, err := os.Stat(filepath.Join(s.ProjectRoot(), ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	writing, err := os.Stat(filepath.Join(home, "writing"))
	if err != nil {
		t.Fatal(err)
	}
	if cloned.ModTime().After(writing.ModTime()) {
		t.Errorf("git wrote HEAD at %s, after it began writing files at %s", cloned.ModTime(), writing.ModTime())
	}
	head := git(t, s.ProjectRoot(), "rev-parse", "HEAD")
	for _, source := range []workspace.Source{{Ref: "feature"}, {Ref: "main", Head: head, Branch: "pinned"}} {
		if _, err := s.Reuse(t.Context(), "ws-1", source); err != nil {
			t.Fatal(err)
		}
	}
	saved, err := os.ReadFile(s.State.PhaseLog("ws-1"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for line := range strings.Lines(string(saved)) {
		if _, step, found := strings.Cut(line, " msg=step phase=checkout machine=ws-1 step="); found {
			got = append(got, strings.TrimSpace(step))
		}
	}
	want := []string{
		"clone seconds=10", "files seconds=10", "ls-remote seconds=10", "default-fetch seconds=10",
		"fetch seconds=10", "files seconds=10", "ls-remote seconds=10", "default-fetch seconds=10",
		"fetch seconds=10", "files seconds=10", "ls-remote seconds=10", "default-fetch seconds=10",
	}
	if !slices.Equal(got, want) {
		t.Errorf("saved steps = %q, want %q", got, want)
	}
	if strings.Contains(logged.String(), "msg=step") {
		t.Errorf("the steps reached the ordinary log: %s", logged.String())
	}
}
