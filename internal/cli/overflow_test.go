package cli

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/providertest"
	"github.com/yasyf/cc-remote/internal/providers/sprites"
	"github.com/yasyf/cc-remote/internal/state"
	"github.com/yasyf/cc-remote/internal/workspace"
)

type refusedCreate struct {
	*providertest.Fake
	err error
}

func (r refusedCreate) Create(context.Context, providers.Spec) (providers.Machine, error) {
	return providers.Machine{}, r.err
}

func fullStartWindow() error {
	return &boat.StatusError{Status: http.StatusTooManyRequests, Window: "hour", Limit: 1000, FreesAt: time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)}
}

func overflowTo(t *testing.T, session *workspace.Session) *int {
	t.Helper()
	opened := new(int)
	original := openOverflow
	openOverflow = func(*workspace.Session) (*workspace.Session, error) {
		*opened++
		return session, nil
	}
	t.Cleanup(func() { openOverflow = original })
	return opened
}

func TestPoolClaimOverflowsOnlyAFullStartWindowAndOnlyWhenConfigured(t *testing.T) {
	w := newWarmPool(t)
	fills := standInFill(t)
	t.Setenv("REMOTE_HOME", w.local.Home("ccu-lane-a"))
	full := w.over(refusedCreate{Fake: &providertest.Fake{}, err: fullStartWindow()})
	opened := overflowTo(t, w.session)

	if _, err := claimWorkspace(t.Context(), full, "ccu-lane-a", "main"); err == nil || failureOf(err).Reason != reasonStartWindowExhausted || *opened != 0 {
		t.Fatalf("claim with overflow off = %v after %d overflow opens, want the start window refusal and none", err, *opened)
	}
	other := w.over(refusedCreate{Fake: &providertest.Fake{}, err: errors.New("boat api HTTP 503: unavailable")})
	full.Config.Overflow = "spill"
	if _, err := claimWorkspace(t.Context(), other, "ccu-lane-other", "main"); err == nil || *opened != 0 {
		t.Fatalf("claim refused for another reason = %v after %d overflow opens, want the refusal and none", err, *opened)
	}

	claimed, err := claimWorkspace(t.Context(), full, "ccu-lane-a", "main")
	if err != nil {
		t.Fatal(err)
	}
	if claimed.Workspace != "ccu-lane-a" || claimed.Machine != "ccu-lane-a" || claimed.Allocation != allocationCreated || claimed.Replenish != nil || *opened != 1 {
		t.Errorf("overflow claim = %+v after %d opens, want ccu-lane-a created once on the overflow provider with no fill", claimed, *opened)
	}
	if creates := countCall(w.provider.Calls(), "create ccu-lane-a"); creates != 1 || fills.Load() != 0 {
		t.Errorf("overflow provider saw %d creates and %d fills started, want 1 and 0", creates, fills.Load())
	}
	w.free("ccu-lane-a")
}

func TestPoolClaimNamesBothRefusalsAndCleansUpWhenTheOverflowProviderIsFullToo(t *testing.T) {
	w := newWarmPool(t)
	standInFill(t)
	full := w.over(refusedCreate{Fake: &providertest.Fake{}, err: fullStartWindow()})
	overflowTo(t, w.over(refusedCreate{Fake: w.provider, err: errors.New("sprite create: running limit reached")}))
	full.Config.Overflow = "spill"

	_, err := claimWorkspace(t.Context(), full, "ccu-lane-b", "main")
	if err == nil || !strings.Contains(err.Error(), "start_window_exhausted") || !strings.Contains(err.Error(), "freesAt 2027-01-02T09:00:00Z") || !strings.Contains(err.Error(), "running limit reached") {
		t.Fatalf("claim = %v, want the start window refusal with its freesAt and the overflow refusal", err)
	}
	if found, loadErr := state.Load(full.Config.State().Workspace("ccu-lane-b"), &workspace.Record{}); found || loadErr != nil {
		t.Errorf("workspace record left = %t, %v, want the refused overflow create removed", found, loadErr)
	}
	w.free("ccu-lane-b")
}

func TestMachineCommandsRouteToTheProviderThatRecordedTheMachine(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "inventory.yaml"), []byte("version: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	body := "repository: https://github.com/example/app\nref: main\nprovider: boat\noverflow: sprites\nprofile: lean\n" +
		"state_dir: " + filepath.Join(dir, "state") + "\n" +
		"providers:\n  boat: {}\n  sprites: { org: example }\n" +
		"workspace_dirs:\n  boat: /home/user\n  sprites: /home/sprite\n" +
		"profiles:\n  lean:\n    checkout: shallow\n" +
		"inventory: ./inventory.yaml\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	spilled := providers.Records{Dir: filepath.Join(dir, "state", sprites.Name, "machines")}
	if err := spilled.Save("ccu-lane-c", map[string]string{workspace.LabelWorkspace: "ccu-lane-c"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, provider, machine string
		want                    any
	}{
		{"recorded on the overflow provider", "", "ccu-lane-c", &sprites.Provider{}},
		{"recorded nowhere", "", "bx_0123456789abcdef", &boat.Provider{}},
		{"named explicitly", boat.Name, "ccu-lane-c", &boat.Provider{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flags := selection{config: cfgPath, provider: tt.provider}
			provider, records, err := flags.machines(tt.machine)
			if err != nil {
				t.Fatal(err)
			}
			_, wantSprites := tt.want.(*sprites.Provider)
			_, gotSprites := provider.(*sprites.Provider)
			if gotSprites != wantSprites || records.Has(tt.machine) != wantSprites {
				t.Errorf("machines(%s) = %T with records %s, want %T", tt.machine, provider, records.Dir, tt.want)
			}
		})
	}
}
