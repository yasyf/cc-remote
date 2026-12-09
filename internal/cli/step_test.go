package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/sprites"
)

func TestStepRedialsThroughSpritesConnectFailures(t *testing.T) {
	redial := stepRedial
	stepRedial = time.Millisecond
	t.Cleanup(func() { stepRedial = redial })
	t.Setenv("SPRITE_TOKEN", "")
	t.Setenv("HOME", t.TempDir())
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p, err := sprites.New(sprites.Config{
		Org:      "test-step-redial",
		CLI:      "sprite",
		StateDir: t.TempDir(),
		Helper:   helper,
	})
	if err != nil {
		t.Fatal(err)
	}
	var execs int
	p.Runner = runnerFunc(func(_ context.Context, cmd providers.Command) (providers.Result, error) {
		switch cmd.Args[0] {
		case "exec":
			execs++
			switch execs {
			case 1:
				_, _ = io.WriteString(cmd.Stdout, "part1")
				return providers.Result{ExitCode: 1}, nil
			case 2, 3, 4:
				return providers.Result{Stderr: []byte("Error: failed to start sprite command: failed to connect: read tcp: operation timed out\n"), ExitCode: 1}, nil
			default:
				_, _ = io.WriteString(cmd.Stdout, "part2")
				return providers.Result{Stderr: []byte(stepTrailer + " ended 10 0\n")}, nil
			}
		case "api":
			return providers.Result{Stdout: []byte(`{"name":"s1","status":"running","created_at":"2026-09-30T12:00:00Z"}` + "\n200")}, nil
		default:
			t.Fatalf("unexpected sprite command %q", cmd.Args)
			return providers.Result{}, nil
		}
	})
	var out bytes.Buffer
	if err := runStep(t.Context(), p, "s1", "step-1", 0, []string{"echo", "ok"}, nil, &out, io.Discard); err != nil {
		t.Fatalf("runStep = %v, want nil", err)
	}
	if out.String() != "part1part2" {
		t.Errorf("output = %q, want %q", out.String(), "part1part2")
	}
	if execs != 5 {
		t.Errorf("execs = %d, want 5", execs)
	}
}
