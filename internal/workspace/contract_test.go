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
	if readme, err := os.ReadFile(filepath.Join(s.ProjectRoot(), "README")); err != nil || string(readme) != "app\n" {
		t.Errorf("the first checkout wrote %q, %v", readme, err)
	}
	if status := git(t, s.ProjectRoot(), "status", "--porcelain"); status != "" {
		t.Errorf("the first checkout is not clean: %s", status)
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
	var want []string
	for _, download := range []string{"clone", "fetch", "fetch"} {
		want = append(want, download+" seconds=10", "files seconds=10", "ls-remote seconds=10", "default-fetch seconds=10")
	}
	if !slices.Equal(got, want) {
		t.Errorf("saved steps = %q, want %q", got, want)
	}
	if strings.Contains(logged.String(), "msg=step") {
		t.Errorf("the steps reached the ordinary log: %s", logged.String())
	}
}
