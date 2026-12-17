package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/images"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/providertest"
	"github.com/yasyf/cc-remote/internal/providers/sprites"
	"github.com/yasyf/cc-remote/internal/state"
	"github.com/yasyf/cc-remote/internal/tailnet"
	"github.com/yasyf/cc-remote/internal/workspace"
	"github.com/yasyf/cc-remote/internal/workspace/workspacetest"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type runnerFunc func(context.Context, providers.Command) (providers.Result, error)

func (f runnerFunc) Run(ctx context.Context, cmd providers.Command) (providers.Result, error) {
	return f(ctx, cmd)
}

type failingReuse struct {
	*providertest.Fake
	get     func(ctx context.Context, id string) (providers.Machine, error, bool)
	wakeErr func(id string) error
	wake    func(ctx context.Context, id string) (error, bool)
	destroy func(ctx context.Context, id string) (error, bool)
	execErr func(id string, cmd []string) error
	execRes func(id string, cmd []string) (providers.Result, bool)
	exec    func(ctx context.Context, id string, cmd []string, stdin io.Reader) (providers.Result, error, bool)
}

func (f *failingReuse) Get(ctx context.Context, id string) (providers.Machine, error) {
	if f.get != nil {
		if machine, err, ok := f.get(ctx, id); ok {
			return machine, err
		}
	}
	return f.Fake.Get(ctx, id)
}

func (f *failingReuse) Wake(ctx context.Context, id string) error {
	if f.wake != nil {
		if err, ok := f.wake(ctx, id); ok {
			return err
		}
	}
	if f.wakeErr != nil {
		if err := f.wakeErr(id); err != nil {
			return err
		}
	}
	return f.Fake.Wake(ctx, id)
}

func (f *failingReuse) Destroy(ctx context.Context, id string) error {
	if f.destroy != nil {
		if err, ok := f.destroy(ctx, id); ok {
			return err
		}
	}
	return f.Fake.Destroy(ctx, id)
}

func (f *failingReuse) Exec(ctx context.Context, id string, cmd []string, stdin io.Reader) (providers.Result, error) {
	if f.exec != nil {
		if result, err, ok := f.exec(ctx, id, cmd, stdin); ok {
			return result, err
		}
	}
	if f.execErr != nil {
		if err := f.execErr(id, cmd); err != nil {
			return providers.Result{}, err
		}
	}
	if f.execRes != nil {
		if result, ok := f.execRes(id, cmd); ok {
			return result, nil
		}
	}
	return f.Fake.Exec(ctx, id, cmd, stdin)
}

func TestPoolClaimChecksOutTheRequestedRefOnAWarmSpareBeforeItAnswers(t *testing.T) {
	w := newWarmPool(t, "pool-a")
	standInFill(t)
	if _, err := openPool(w.session).fill(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := w.session.Suspend(t.Context(), "pool-a"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
	stale := gitOutput(t, w.root, "rev-parse", "HEAD")
	moved := moveOrigin(t, w.session.Config)
	claimed, err := claimWorkspace(t.Context(), w.session, "lane-a", "main")
	if err != nil {
		t.Fatal(err)
	}
	if claimed.Workspace != "pool-a" || claimed.Machine != "pool-a" || claimed.Allocation != allocationWarm {
		t.Errorf("claim = %+v, want warm pool-a", claimed)
	}
	if head := gitOutput(t, w.root, "rev-parse", "HEAD"); head != moved || head == stale {
		t.Errorf("checkout at %s, want the moved ref %s rather than the spare's %s", head, moved, stale)
	}
	if member := w.member("pool-a"); member.State != memberPrepared || member.Lane != "lane-a" || member.Failure != nil {
		t.Errorf("pool record = %+v, want pool-a prepared for lane-a", member)
	}
	w.free("pool-a")
	w.free("lane-a")
}

func TestPoolClaimIsIdempotentForAnAlreadyCreatedWorkspace(t *testing.T) {
	w := newWarmPool(t, "pool-a")
	standInFill(t)
	t.Setenv("REMOTE_HOME", w.local.Home("ccu-39994-0"))
	first, err := claimWorkspace(t.Context(), w.session, "ccu-39994-0", "main")
	if err != nil {
		t.Fatal(err)
	}
	if first.Workspace != "ccu-39994-0" || first.Machine != "ccu-39994-0" || first.Allocation != allocationCreated || first.Replenish == nil {
		t.Fatalf("first claim = %+v, want created ccu-39994-0", first)
	}
	if _, err := openPool(w.session).fill(t.Context()); err != nil {
		t.Fatal(err)
	}
	calls := len(w.provider.Calls())
	moved := moveOrigin(t, w.session.Config)
	second, err := claimWorkspace(t.Context(), w.session, "ccu-39994-0", "main")
	if err != nil {
		t.Fatalf("second claim = %v, want idempotent reuse of ccu-39994-0", err)
	}
	if second.Workspace != first.Workspace || second.Machine != first.Machine || second.Allocation != allocationCreated || second.Replenish == nil {
		t.Errorf("second claim = %+v, want same workspace/machine/allocation as %+v", second, first)
	}
	for _, call := range w.provider.Calls()[calls:] {
		if strings.HasPrefix(call, "create ") || strings.HasPrefix(call, "destroy ") {
			t.Errorf("idempotent claim made unexpected provider call %q", call)
		}
	}
	if member := w.member("pool-a"); member.State != memberReady || member.Lane != "" {
		t.Errorf("pool-a = %+v, want ready spare untouched by idempotent claim", member)
	}
	if head := gitOutput(t, w.root, "rev-parse", "HEAD"); head != moved {
		t.Errorf("checkout at %s, want moved ref %s", head, moved)
	}
	var out bytes.Buffer
	if err := emit(&out, second); err != nil {
		t.Fatal(err)
	}
	var decoded poolClaim
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("emitted JSON %s: %v", out.String(), err)
	}
	if decoded.Workspace != first.Workspace || decoded.Machine != first.Machine || decoded.Allocation != allocationCreated || decoded.Replenish == nil {
		t.Errorf("decoded claim = %+v, want %+v", decoded, first)
	}
	w.free("ccu-39994-0")
}

func TestPoolClaimIsIdempotentForAnAlreadyHeldWarmSpare(t *testing.T) {
	w := newWarmPool(t, "pool-a", "pool-b")
	w.oneExecAtATime()
	*w.session.Config.Orca.Pool.Ready = 2
	standInFill(t)
	pool := openPool(w.session)
	if _, err := pool.fill(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.orderIdle("pool-a", "pool-b")
	t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
	first, err := claimWorkspace(t.Context(), w.session, "ccu-40000-0", "main")
	if err != nil {
		t.Fatal(err)
	}
	if first.Workspace != "pool-a" || first.Machine != "pool-a" || first.Allocation != allocationWarm {
		t.Fatalf("first claim = %+v, want warm pool-a", first)
	}
	calls := len(w.provider.Calls())
	second, err := claimWorkspace(t.Context(), w.session, "ccu-40000-0", "main")
	if err != nil {
		t.Fatalf("second claim = %v, want idempotent reuse of pool-a", err)
	}
	if second.Workspace != first.Workspace || second.Machine != first.Machine || second.Allocation != allocationWarm || second.Replenish == nil {
		t.Errorf("second claim = %+v, want same warm pool-a as %+v", second, first)
	}
	if member := w.member("pool-b"); member.State != memberReady || member.Lane != "" {
		t.Errorf("pool-b = %+v, want second spare untouched", member)
	}
	for _, call := range w.provider.Calls()[calls:] {
		if strings.HasPrefix(call, "create ") || strings.HasPrefix(call, "destroy ") {
			t.Errorf("idempotent warm claim made unexpected provider call %q", call)
		}
	}

	interrupted := w.member("pool-a")
	interrupted.State = memberClaimed
	if err := pool.save(interrupted); err != nil {
		t.Fatal(err)
	}
	third, err := claimWorkspace(t.Context(), w.session, "ccu-40000-0", "main")
	if err != nil {
		t.Fatalf("claim after interrupted warm claim = %v, want reuse of pool-a", err)
	}
	if third.Workspace != "pool-a" || third.Machine != "pool-a" || third.Allocation != allocationWarm {
		t.Errorf("third claim = %+v, want warm pool-a", third)
	}
	if member := w.member("pool-a"); member.State != memberPrepared || member.Lane != "ccu-40000-0" || member.Failure != nil {
		t.Errorf("pool-a = %+v, want settled prepared for ccu-40000-0", member)
	}
	if member := w.member("pool-b"); member.State != memberReady || member.Lane != "" {
		t.Errorf("pool-b = %+v, want second spare still untouched", member)
	}
	w.free("pool-a")
	w.free("ccu-40000-0")
}

func TestPoolClaimGivesADifferentNameItsOwnWorkspace(t *testing.T) {
	t.Run("created workspaces stay isolated by exact name", func(t *testing.T) {
		w := newWarmPool(t)
		standInFill(t)
		first, err := claimWorkspace(t.Context(), w.session, "ccu-100-0", "main")
		if err != nil {
			t.Fatal(err)
		}
		for _, other := range []string{"ccu-100", "ccu-100-1"} {
			got, err := claimWorkspace(t.Context(), w.session, other, "main")
			if err != nil {
				t.Fatalf("claim %s = %v", other, err)
			}
			if got.Workspace != other || got.Machine == first.Machine || got.Allocation != allocationCreated {
				t.Errorf("claim %s = %+v, want its own created workspace distinct from %+v", other, got, first)
			}
		}
		w.free("ccu-100-0")
		w.free("ccu-100")
		w.free("ccu-100-1")
	})

	t.Run("warm claims stay isolated by exact name", func(t *testing.T) {
		w := newWarmPool(t, "pool-a", "pool-b")
		w.oneExecAtATime()
		*w.session.Config.Orca.Pool.Ready = 2
		standInFill(t)
		if _, err := openPool(w.session).fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.orderIdle("pool-a", "pool-b")
		first, err := claimWorkspace(t.Context(), w.session, "lane-a", "main")
		if err != nil {
			t.Fatal(err)
		}
		second, err := claimWorkspace(t.Context(), w.session, "lane-b", "main")
		if err != nil {
			t.Fatal(err)
		}
		if first.Workspace != "pool-a" || second.Workspace != "pool-b" || first.Machine == second.Machine {
			t.Errorf("claims = %+v and %+v, want distinct warm spares pool-a and pool-b", first, second)
		}
		if member := w.member("pool-a"); member.Lane != "lane-a" || member.State != memberPrepared {
			t.Errorf("pool-a = %+v, want still held by lane-a", member)
		}
		if member := w.member("pool-b"); member.Lane != "lane-b" || member.State != memberPrepared {
			t.Errorf("pool-b = %+v, want held by lane-b", member)
		}
		w.free("pool-a")
		w.free("pool-b")
		w.free("lane-a")
		w.free("lane-b")
	})
}

func TestPoolClaimReplacesABrokenLeftoverUnderTheSameName(t *testing.T) {
	t.Run("unverified created workspace with a machine", func(t *testing.T) {
		w := newWarmPool(t)
		standInFill(t)
		if _, err := w.provider.Create(t.Context(), providers.Spec{Name: "ccu-1-0", Labels: map[string]string{workspace.LabelWorkspace: "ccu-1-0"}}); err != nil {
			t.Fatal(err)
		}
		record := &workspace.Record{Name: "ccu-1-0", Provider: "fake", Profile: "lean", Source: workspace.Source{Ref: "main"}, Machine: "ccu-1-0", Unverified: true}
		if err := state.Save(w.session.Config.State().Workspace("ccu-1-0"), record); err != nil {
			t.Fatal(err)
		}
		calls := len(w.provider.Calls())
		claimed, err := claimWorkspace(t.Context(), w.session, "ccu-1-0", "main")
		if err != nil {
			t.Fatalf("claim = %v, want unverified leftover destroyed and replaced", err)
		}
		if claimed.Workspace != "ccu-1-0" || claimed.Machine != "ccu-1-0" || claimed.Allocation != allocationCreated {
			t.Errorf("claim = %+v, want fresh ccu-1-0", claimed)
		}
		after := w.provider.Calls()[calls:]
		if !slices.Contains(after, "destroy ccu-1-0") || !slices.Contains(after, "create ccu-1-0") {
			t.Errorf("provider calls = %q, want destroy then create of ccu-1-0", after)
		}
		if loaded, err := w.session.Recorded("ccu-1-0"); err != nil || loaded.Unverified || loaded.Machine != "ccu-1-0" {
			t.Errorf("record = %+v, %v; want verified ccu-1-0", loaded, err)
		}
		w.free("ccu-1-0")
	})

	t.Run("unverified created workspace without a machine ID", func(t *testing.T) {
		w := newWarmPool(t)
		standInFill(t)
		if _, err := w.provider.Create(t.Context(), providers.Spec{Name: "orphan-1", Labels: map[string]string{workspace.LabelWorkspace: "ccu-2-0"}}); err != nil {
			t.Fatal(err)
		}
		record := &workspace.Record{Name: "ccu-2-0", Provider: "fake", Profile: "lean", Source: workspace.Source{Ref: "main"}, Unverified: true}
		if err := state.Save(w.session.Config.State().Workspace("ccu-2-0"), record); err != nil {
			t.Fatal(err)
		}
		claimed, err := claimWorkspace(t.Context(), w.session, "ccu-2-0", "main")
		if err != nil {
			t.Fatalf("claim = %v, want incomplete leftover cleaned up and replaced", err)
		}
		if claimed.Workspace != "ccu-2-0" || claimed.Machine != "ccu-2-0" || claimed.Allocation != allocationCreated {
			t.Errorf("claim = %+v, want fresh ccu-2-0", claimed)
		}
		if _, err := w.provider.Get(t.Context(), "orphan-1"); !errors.Is(err, providers.ErrNotFound) {
			t.Errorf("orphan-1 lookup = %v, want destroyed", err)
		}
		if loaded, err := w.session.Recorded("ccu-2-0"); err != nil || loaded.Unverified || loaded.Machine != "ccu-2-0" {
			t.Errorf("record = %+v, %v; want verified ccu-2-0", loaded, err)
		}
		w.free("ccu-2-0")
	})

	t.Run("created workspace whose machine is gone", func(t *testing.T) {
		w := newWarmPool(t)
		standInFill(t)
		if _, err := claimWorkspace(t.Context(), w.session, "ccu-3-0", "main"); err != nil {
			t.Fatal(err)
		}
		if err := w.provider.Destroy(t.Context(), "ccu-3-0"); err != nil {
			t.Fatal(err)
		}
		calls := len(w.provider.Calls())
		claimed, err := claimWorkspace(t.Context(), w.session, "ccu-3-0", "main")
		if err != nil {
			t.Fatalf("claim = %v, want missing machine replaced", err)
		}
		if claimed.Workspace != "ccu-3-0" || claimed.Machine != "ccu-3-0" || claimed.Allocation != allocationCreated {
			t.Errorf("claim = %+v, want recreated ccu-3-0", claimed)
		}
		if !slices.Contains(w.provider.Calls()[calls:], "create ccu-3-0") {
			t.Errorf("provider calls = %q, want fresh create of ccu-3-0", w.provider.Calls()[calls:])
		}
		w.free("ccu-3-0")
	})

	t.Run("created workspace whose reuse check fails", func(t *testing.T) {
		w := newWarmPool(t)
		standInFill(t)
		if _, err := claimWorkspace(t.Context(), w.session, "ccu-4-0", "main"); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(w.local.Home("ccu-4-0")); err != nil {
			t.Fatal(err)
		}
		calls := len(w.provider.Calls())
		claimed, err := claimWorkspace(t.Context(), w.session, "ccu-4-0", "main")
		if err != nil {
			t.Fatalf("claim = %v, want broken workspace destroyed and replaced", err)
		}
		if claimed.Workspace != "ccu-4-0" || claimed.Machine != "ccu-4-0" || claimed.Allocation != allocationCreated {
			t.Errorf("claim = %+v, want recreated ccu-4-0", claimed)
		}
		after := w.provider.Calls()[calls:]
		if !slices.Contains(after, "destroy ccu-4-0") || !slices.Contains(after, "create ccu-4-0") {
			t.Errorf("provider calls = %q, want destroy then create of ccu-4-0", after)
		}
		w.free("ccu-4-0")
	})

	t.Run("held warm spare whose machine is gone", func(t *testing.T) {
		w := newWarmPool(t, "pool-a", "pool-b")
		w.oneExecAtATime()
		*w.session.Config.Orca.Pool.Ready = 2
		standInFill(t)
		pool := openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.orderIdle("pool-a", "pool-b")
		if _, err := claimWorkspace(t.Context(), w.session, "lane-a", "main"); err != nil {
			t.Fatal(err)
		}
		if err := w.provider.Destroy(t.Context(), "pool-a"); err != nil {
			t.Fatal(err)
		}
		claimed, err := claimWorkspace(t.Context(), w.session, "lane-a", "main")
		if err != nil {
			t.Fatalf("claim = %v, want gone warm spare replaced with pool-b", err)
		}
		if claimed.Workspace != "pool-b" || claimed.Machine != "pool-b" || claimed.Allocation != allocationWarm {
			t.Errorf("claim = %+v, want replacement warm pool-b", claimed)
		}
		if old, err := pool.load("pool-a"); err != nil || old != nil {
			t.Errorf("pool-a record = %+v, %v; want removed", old, err)
		}
		if member := w.member("pool-b"); member.State != memberPrepared || member.Lane != "lane-a" {
			t.Errorf("pool-b = %+v, want prepared for lane-a", member)
		}
		w.free("pool-a")
		w.free("pool-b")
		w.free("lane-a")
	})

	t.Run("held warm spare whose reuse check fails", func(t *testing.T) {
		w := newWarmPool(t, "pool-a", "pool-b")
		w.oneExecAtATime()
		*w.session.Config.Orca.Pool.Ready = 2
		standInFill(t)
		pool := openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.orderIdle("pool-a", "pool-b")
		if _, err := claimWorkspace(t.Context(), w.session, "lane-a", "main"); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(w.local.Home("pool-a")); err != nil {
			t.Fatal(err)
		}
		claimed, err := claimWorkspace(t.Context(), w.session, "lane-a", "main")
		if err != nil {
			t.Fatalf("claim = %v, want broken warm spare destroyed and replaced with pool-b", err)
		}
		if claimed.Workspace != "pool-b" || claimed.Machine != "pool-b" || claimed.Allocation != allocationWarm {
			t.Errorf("claim = %+v, want replacement warm pool-b", claimed)
		}
		if _, err := w.provider.Get(t.Context(), "pool-a"); !errors.Is(err, providers.ErrNotFound) {
			t.Errorf("pool-a lookup = %v, want destroyed", err)
		}
		if old, err := pool.load("pool-a"); err != nil || old != nil {
			t.Errorf("pool-a record = %+v, %v; want removed", old, err)
		}
		if member := w.member("pool-b"); member.State != memberPrepared || member.Lane != "lane-a" {
			t.Errorf("pool-b = %+v, want prepared for lane-a", member)
		}
		w.free("pool-a")
		w.free("pool-b")
		w.free("lane-a")
	})
}

func TestPoolClaimPreservesForeignOrcaAndUnobservedWorkspaces(t *testing.T) {
	t.Run("transient lookup failure does not destroy held workspace", func(t *testing.T) {
		w := newWarmPool(t)
		standInFill(t)
		if _, err := claimWorkspace(t.Context(), w.session, "ccu-5-0", "main"); err != nil {
			t.Fatal(err)
		}
		observed := &observing{Fake: w.provider, on: "ccu-5-0", err: errors.New("api answered 503")}
		session := w.over(observed)
		session.Token = w.session.Token
		session.Stderr = w.session.Stderr
		if _, err := claimWorkspace(t.Context(), session, "ccu-5-0", "main"); err == nil || !strings.Contains(err.Error(), "api answered 503") {
			t.Fatalf("claim = %v, want transient lookup error", err)
		}
		if _, err := w.provider.Get(t.Context(), "ccu-5-0"); err != nil {
			t.Errorf("ccu-5-0 lookup = %v, want existing machine preserved", err)
		}
		w.free("ccu-5-0")
	})

	t.Run("recorded Orca task under lane name is refused untouched", func(t *testing.T) {
		w := newWarmPool(t)
		standInFill(t)
		if _, err := claimWorkspace(t.Context(), w.session, "lane-orca", "main"); err != nil {
			t.Fatal(err)
		}
		if err := state.Save(w.session.Config.State().Orca("lane-orca"), &orcaTask{SchemaVersion: orcaTaskSchema, Workspace: "lane-orca"}); err != nil {
			t.Fatal(err)
		}
		calls := len(w.provider.Calls())
		if _, err := claimWorkspace(t.Context(), w.session, "lane-orca", "main"); err == nil || !strings.Contains(err.Error(), "already has an Orca task") {
			t.Fatalf("claim = %v, want Orca task refusal", err)
		}
		if after := w.provider.Calls()[calls:]; len(after) != 0 {
			t.Errorf("provider calls = %q, want Orca workspace untouched", after)
		}
		w.free("lane-orca")
	})

	t.Run("machine without matching ownership label is refused untouched", func(t *testing.T) {
		w := newWarmPool(t)
		standInFill(t)
		if _, err := w.provider.Create(t.Context(), providers.Spec{Name: "foreign-1", Labels: map[string]string{workspace.LabelWorkspace: "someone-else"}}); err != nil {
			t.Fatal(err)
		}
		record := &workspace.Record{Name: "ccu-6-0", Provider: "fake", Profile: "lean", Source: workspace.Source{Ref: "main"}, Machine: "foreign-1"}
		if err := state.Save(w.session.Config.State().Workspace("ccu-6-0"), record); err != nil {
			t.Fatal(err)
		}
		calls := len(w.provider.Calls())
		if _, err := claimWorkspace(t.Context(), w.session, "ccu-6-0", "main"); err == nil || !strings.Contains(err.Error(), "does not carry the ownership") {
			t.Fatalf("claim = %v, want ownership refusal", err)
		}
		if _, err := w.provider.Get(t.Context(), "foreign-1"); err != nil {
			t.Errorf("foreign-1 lookup = %v, want foreign machine preserved", err)
		}
		if after := w.provider.Calls()[calls:]; len(after) != 0 {
			t.Errorf("provider calls = %q, want foreign machine untouched", after)
		}
		w.free("ccu-6-0")
	})
}

func TestPoolClaimKeepsHealthyWorkspaceOnTransientReuseErrors(t *testing.T) {
	localExit := exec.Command("sh", "-c", "exit 1").Run()
	if localExit == nil {
		t.Fatal("sh -c 'exit 1' unexpectedly succeeded")
	}
	cases := []struct {
		name      string
		wantErr   string
		configure func(*workspace.Session, *failingReuse)
	}{
		{
			name:    "tailnet check fails",
			wantErr: "tailnet client down",
			configure: func(session *workspace.Session, _ *failingReuse) {
				session.Enroller = &tailnet.Enroller{
					Connect: func(context.Context) (*tailnet.Client, error) {
						return nil, errors.New("tailnet client down")
					},
				}
			},
		},
		{
			name:    "provider wake returns 503",
			wantErr: "boat answered 503",
			configure: func(_ *workspace.Session, fake *failingReuse) {
				fake.wakeErr = func(string) error { return errors.New("boat answered 503") }
			},
		},
		{
			name:    "provider wake times out",
			wantErr: context.DeadlineExceeded.Error(),
			configure: func(_ *workspace.Session, fake *failingReuse) {
				fake.wakeErr = func(string) error { return context.DeadlineExceeded }
			},
		},
		{
			name:    "ssh probe fails during toolsReady",
			wantErr: "ssh dial failed",
			configure: func(_ *workspace.Session, fake *failingReuse) {
				fake.execErr = func(_ string, cmd []string) error {
					if strings.Contains(strings.Join(cmd, " "), "ready") {
						return errors.New("ssh dial failed")
					}
					return nil
				}
			},
		},
		{
			name:    "git refresh times out",
			wantErr: context.DeadlineExceeded.Error(),
			configure: func(_ *workspace.Session, fake *failingReuse) {
				fake.execErr = func(_ string, cmd []string) error {
					if strings.Contains(strings.Join(cmd, " "), "git ") {
						return context.DeadlineExceeded
					}
					return nil
				}
			},
		},
		{
			name:    "git fetch exits 128 on transient remote error",
			wantErr: "exited 128",
			configure: func(_ *workspace.Session, fake *failingReuse) {
				fake.execRes = func(_ string, cmd []string) (providers.Result, bool) {
					if strings.Contains(strings.Join(cmd, " "), "git ") {
						return providers.Result{Stderr: []byte("fatal: unable to access: The requested URL returned error: 502"), ExitCode: 128}, true
					}
					return providers.Result{}, false
				}
			},
		},
		{
			name:    "local command exits non-zero during tailnet check",
			wantErr: "exit status 1",
			configure: func(session *workspace.Session, _ *failingReuse) {
				session.Enroller = &tailnet.Enroller{
					Connect: func(context.Context) (*tailnet.Client, error) {
						return nil, localExit
					},
				}
			},
		},
	}

	for _, tt := range cases {
		t.Run("created workspace/"+tt.name, func(t *testing.T) {
			w := newWarmPool(t)
			standInFill(t)
			t.Setenv("REMOTE_HOME", w.local.Home("ccu-keep-0"))
			if _, err := claimWorkspace(t.Context(), w.session, "ccu-keep-0", "main"); err != nil {
				t.Fatal(err)
			}
			calls := len(w.provider.Calls())
			flaky := &failingReuse{Fake: w.provider}
			session := w.over(flaky)
			session.Token = w.session.Token
			session.Stderr = w.session.Stderr
			tt.configure(session, flaky)
			if _, err := claimWorkspace(t.Context(), session, "ccu-keep-0", "main"); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("claim = %v, want error containing %q", err, tt.wantErr)
			}
			for _, call := range w.provider.Calls()[calls:] {
				if strings.HasPrefix(call, "destroy ") || strings.HasPrefix(call, "create ") {
					t.Errorf("transient reuse error made unexpected provider call %q", call)
				}
			}
			if _, err := w.provider.Get(t.Context(), "ccu-keep-0"); err != nil {
				t.Errorf("ccu-keep-0 lookup = %v, want healthy machine preserved", err)
			}
			if rec, err := w.session.Recorded("ccu-keep-0"); err != nil || rec.Unverified {
				t.Errorf("record = %+v, %v; want verified record preserved", rec, err)
			}
			again, err := claimWorkspace(t.Context(), w.session, "ccu-keep-0", "main")
			if err != nil {
				t.Fatalf("claim after transient error cleared = %v", err)
			}
			if again.Workspace != "ccu-keep-0" || again.Machine != "ccu-keep-0" || again.Allocation != allocationCreated {
				t.Errorf("recovered claim = %+v, want reused ccu-keep-0", again)
			}
			w.free("ccu-keep-0")
		})

		t.Run("held warm spare/"+tt.name, func(t *testing.T) {
			w := newWarmPool(t, "pool-a", "pool-b")
			w.oneExecAtATime()
			*w.session.Config.Orca.Pool.Ready = 2
			standInFill(t)
			if _, err := openPool(w.session).fill(t.Context()); err != nil {
				t.Fatal(err)
			}
			w.orderIdle("pool-a", "pool-b")
			t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
			if _, err := claimWorkspace(t.Context(), w.session, "lane-a", "main"); err != nil {
				t.Fatal(err)
			}
			calls := len(w.provider.Calls())
			flaky := &failingReuse{Fake: w.provider}
			session := w.over(flaky)
			session.Token = w.session.Token
			session.Stderr = w.session.Stderr
			tt.configure(session, flaky)
			if _, err := claimWorkspace(t.Context(), session, "lane-a", "main"); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("claim = %v, want error containing %q", err, tt.wantErr)
			}
			for _, call := range w.provider.Calls()[calls:] {
				if strings.HasPrefix(call, "destroy ") || strings.HasPrefix(call, "create ") {
					t.Errorf("transient reuse error made unexpected provider call %q", call)
				}
			}
			if _, err := w.provider.Get(t.Context(), "pool-a"); err != nil {
				t.Errorf("pool-a lookup = %v, want healthy warm spare preserved", err)
			}
			if member := w.member("pool-a"); member.State != memberPrepared || member.Lane != "lane-a" {
				t.Errorf("pool-a = %+v, want prepared for lane-a preserved", member)
			}
			if member := w.member("pool-b"); member.State != memberReady || member.Lane != "" {
				t.Errorf("pool-b = %+v, want second spare untouched", member)
			}
			again, err := claimWorkspace(t.Context(), w.session, "lane-a", "main")
			if err != nil {
				t.Fatalf("claim after transient error cleared = %v", err)
			}
			if again.Workspace != "pool-a" || again.Machine != "pool-a" || again.Allocation != allocationWarm {
				t.Errorf("recovered claim = %+v, want reused pool-a", again)
			}
			w.free("pool-a")
			w.free("pool-b")
			w.free("lane-a")
		})
	}
}

func TestPoolClaimKeepsHealthyWorkspaceOnSpritesNeverStartedToolsCheck(t *testing.T) {
	w := newWarmPool(t)
	standInFill(t)
	t.Setenv("REMOTE_HOME", w.local.Home("ccu-keep-0"))
	if _, err := claimWorkspace(t.Context(), w.session, "ccu-keep-0", "main"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPRITE_TOKEN", "")
	t.Setenv("HOME", t.TempDir())
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spriteProvider, err := sprites.New(sprites.Config{
		Org:      "test-never-started",
		CLI:      "sprite",
		StateDir: t.TempDir(),
		Helper:   helper,
	})
	if err != nil {
		t.Fatal(err)
	}
	var execAttempts int
	spriteProvider.Runner = runnerFunc(func(_ context.Context, cmd providers.Command) (providers.Result, error) {
		switch cmd.Args[0] {
		case "exec":
			execAttempts++
			return providers.Result{Stderr: []byte("Error: failed to start sprite command: failed to connect: read tcp: operation timed out\n"), ExitCode: 1}, nil
		case "api":
			return providers.Result{Stdout: []byte(`{"name":"ccu-keep-0","status":"running","created_at":"2026-09-30T12:00:00Z"}` + "\n200")}, nil
		default:
			t.Fatalf("unexpected sprite command %q", cmd.Args)
			return providers.Result{}, nil
		}
	})
	calls := len(w.provider.Calls())
	flaky := &failingReuse{
		Fake: w.provider,
		exec: func(ctx context.Context, id string, cmd []string, stdin io.Reader) (providers.Result, error, bool) {
			if strings.Contains(strings.Join(cmd, " "), "ready") {
				res, err := spriteProvider.Exec(ctx, id, cmd, stdin)
				return res, err, true
			}
			return providers.Result{}, nil, false
		},
	}
	session := w.over(flaky)
	session.Token = w.session.Token
	session.Stderr = w.session.Stderr
	if _, err := claimWorkspace(t.Context(), session, "ccu-keep-0", "main"); err == nil || !strings.Contains(err.Error(), "failed to connect") {
		t.Fatalf("claim = %v, want sprites connect error", err)
	}
	if execAttempts != 3 {
		t.Errorf("sprite exec attempts = %d, want 3", execAttempts)
	}
	for _, call := range w.provider.Calls()[calls:] {
		if strings.HasPrefix(call, "destroy ") || strings.HasPrefix(call, "create ") {
			t.Errorf("never-started sprites failure made unexpected provider call %q", call)
		}
	}
	if _, err := w.provider.Get(t.Context(), "ccu-keep-0"); err != nil {
		t.Errorf("ccu-keep-0 lookup = %v, want healthy machine preserved", err)
	}
	if rec, err := w.session.Recorded("ccu-keep-0"); err != nil || rec.Unverified {
		t.Errorf("record = %+v, %v; want verified record preserved", rec, err)
	}
	again, err := claimWorkspace(t.Context(), w.session, "ccu-keep-0", "main")
	if err != nil {
		t.Fatalf("claim after transient error cleared = %v", err)
	}
	if again.Workspace != "ccu-keep-0" || again.Machine != "ccu-keep-0" || again.Allocation != allocationCreated {
		t.Errorf("recovered claim = %+v, want reused ccu-keep-0", again)
	}
	w.free("ccu-keep-0")
}

func TestPoolClaimReplacesWorkspaceOnUnusableReuseErrors(t *testing.T) {
	t.Run("created workspace whose wake reports ErrNotFound", func(t *testing.T) {
		w := newWarmPool(t)
		standInFill(t)
		if _, err := claimWorkspace(t.Context(), w.session, "ccu-gone-0", "main"); err != nil {
			t.Fatal(err)
		}
		once := true
		flaky := &failingReuse{
			Fake: w.provider,
			wakeErr: func(id string) error {
				if id == "ccu-gone-0" && once {
					once = false
					return providers.ErrNotFound
				}
				return nil
			},
		}
		session := w.over(flaky)
		session.Token = w.session.Token
		session.Stderr = w.session.Stderr
		calls := len(w.provider.Calls())
		claimed, err := claimWorkspace(t.Context(), session, "ccu-gone-0", "main")
		if err != nil {
			t.Fatalf("claim = %v, want ErrNotFound from Wake replaced", err)
		}
		if claimed.Workspace != "ccu-gone-0" || claimed.Machine != "ccu-gone-0" || claimed.Allocation != allocationCreated {
			t.Errorf("claim = %+v, want recreated ccu-gone-0", claimed)
		}
		after := w.provider.Calls()[calls:]
		if !slices.Contains(after, "destroy ccu-gone-0") || !slices.Contains(after, "create ccu-gone-0") {
			t.Errorf("provider calls = %q, want destroy then create of ccu-gone-0", after)
		}
		w.free("ccu-gone-0")
	})

	t.Run("held warm spare whose wake reports ErrNotFound", func(t *testing.T) {
		w := newWarmPool(t, "pool-a", "pool-b")
		w.oneExecAtATime()
		*w.session.Config.Orca.Pool.Ready = 2
		standInFill(t)
		if _, err := openPool(w.session).fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.orderIdle("pool-a", "pool-b")
		if _, err := claimWorkspace(t.Context(), w.session, "lane-a", "main"); err != nil {
			t.Fatal(err)
		}
		flaky := &failingReuse{
			Fake: w.provider,
			wakeErr: func(id string) error {
				if id == "pool-a" {
					return providers.ErrNotFound
				}
				return nil
			},
		}
		session := w.over(flaky)
		session.Token = w.session.Token
		session.Stderr = w.session.Stderr
		claimed, err := claimWorkspace(t.Context(), session, "lane-a", "main")
		if err != nil {
			t.Fatalf("claim = %v, want ErrNotFound warm spare replaced with pool-b", err)
		}
		if claimed.Workspace != "pool-b" || claimed.Machine != "pool-b" || claimed.Allocation != allocationWarm {
			t.Errorf("claim = %+v, want replacement warm pool-b", claimed)
		}
		if _, err := w.provider.Get(t.Context(), "pool-a"); !errors.Is(err, providers.ErrNotFound) {
			t.Errorf("pool-a lookup = %v, want destroyed", err)
		}
		w.free("pool-a")
		w.free("pool-b")
		w.free("lane-a")
	})

	t.Run("created workspace on a different image", func(t *testing.T) {
		w := newWarmPool(t)
		standInFill(t)
		if _, err := claimWorkspace(t.Context(), w.session, "ccu-img-0", "main"); err != nil {
			t.Fatal(err)
		}
		record, err := w.session.Recorded("ccu-img-0")
		if err != nil {
			t.Fatal(err)
		}
		record.Image = "old-image"
		if err := state.Save(w.session.Config.State().Workspace("ccu-img-0"), record); err != nil {
			t.Fatal(err)
		}
		calls := len(w.provider.Calls())
		claimed, err := claimWorkspace(t.Context(), w.session, "ccu-img-0", "main")
		if err != nil {
			t.Fatalf("claim = %v, want wrong-image workspace replaced", err)
		}
		if claimed.Workspace != "ccu-img-0" || claimed.Machine != "ccu-img-0" || claimed.Allocation != allocationCreated {
			t.Errorf("claim = %+v, want recreated ccu-img-0", claimed)
		}
		after := w.provider.Calls()[calls:]
		if !slices.Contains(after, "destroy ccu-img-0") || !slices.Contains(after, "create ccu-img-0") {
			t.Errorf("provider calls = %q, want destroy then create of ccu-img-0", after)
		}
		w.free("ccu-img-0")
	})

	t.Run("held warm spare on a different image", func(t *testing.T) {
		w := newWarmPool(t, "pool-a", "pool-b")
		w.oneExecAtATime()
		*w.session.Config.Orca.Pool.Ready = 2
		standInFill(t)
		if _, err := openPool(w.session).fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.orderIdle("pool-a", "pool-b")
		if _, err := claimWorkspace(t.Context(), w.session, "lane-a", "main"); err != nil {
			t.Fatal(err)
		}
		record, err := w.session.Recorded("pool-a")
		if err != nil {
			t.Fatal(err)
		}
		record.Image = "old-image"
		if err := state.Save(w.session.Config.State().Workspace("pool-a"), record); err != nil {
			t.Fatal(err)
		}
		claimed, err := claimWorkspace(t.Context(), w.session, "lane-a", "main")
		if err != nil {
			t.Fatalf("claim = %v, want wrong-image warm spare replaced with pool-b", err)
		}
		if claimed.Workspace != "pool-b" || claimed.Machine != "pool-b" || claimed.Allocation != allocationWarm {
			t.Errorf("claim = %+v, want replacement warm pool-b", claimed)
		}
		if _, err := w.provider.Get(t.Context(), "pool-a"); !errors.Is(err, providers.ErrNotFound) {
			t.Errorf("pool-a lookup = %v, want destroyed", err)
		}
		w.free("pool-a")
		w.free("pool-b")
		w.free("lane-a")
	})

	t.Run("created workspace with missing tools stamp", func(t *testing.T) {
		w := newWarmPool(t)
		standInFill(t)
		if _, err := claimWorkspace(t.Context(), w.session, "ccu-tools-0", "main"); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(w.local.Home("ccu-tools-0"), ".cc-remote", "ready")); err != nil {
			t.Fatal(err)
		}
		calls := len(w.provider.Calls())
		claimed, err := claimWorkspace(t.Context(), w.session, "ccu-tools-0", "main")
		if err != nil {
			t.Fatalf("claim = %v, want workspace with missing tools replaced", err)
		}
		if claimed.Workspace != "ccu-tools-0" || claimed.Machine != "ccu-tools-0" || claimed.Allocation != allocationCreated {
			t.Errorf("claim = %+v, want recreated ccu-tools-0", claimed)
		}
		after := w.provider.Calls()[calls:]
		if !slices.Contains(after, "destroy ccu-tools-0") || !slices.Contains(after, "create ccu-tools-0") {
			t.Errorf("provider calls = %q, want destroy then create of ccu-tools-0", after)
		}
		w.free("ccu-tools-0")
	})

	t.Run("held warm spare with missing tools stamp", func(t *testing.T) {
		w := newWarmPool(t, "pool-a", "pool-b")
		w.oneExecAtATime()
		*w.session.Config.Orca.Pool.Ready = 2
		standInFill(t)
		if _, err := openPool(w.session).fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.orderIdle("pool-a", "pool-b")
		if _, err := claimWorkspace(t.Context(), w.session, "lane-a", "main"); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(w.local.Home("pool-a"), ".cc-remote", "ready")); err != nil {
			t.Fatal(err)
		}
		claimed, err := claimWorkspace(t.Context(), w.session, "lane-a", "main")
		if err != nil {
			t.Fatalf("claim = %v, want warm spare with missing tools replaced with pool-b", err)
		}
		if claimed.Workspace != "pool-b" || claimed.Machine != "pool-b" || claimed.Allocation != allocationWarm {
			t.Errorf("claim = %+v, want replacement warm pool-b", claimed)
		}
		if _, err := w.provider.Get(t.Context(), "pool-a"); !errors.Is(err, providers.ErrNotFound) {
			t.Errorf("pool-a lookup = %v, want destroyed", err)
		}
		w.free("pool-a")
		w.free("pool-b")
		w.free("lane-a")
	})

	t.Run("ownedMachine separates unknown lookup errors from confirmed mismatch and accepts ErrNotFound", func(t *testing.T) {
		w := newWarmPool(t)
		if _, err := w.provider.Create(t.Context(), providers.Spec{Name: "ws-1", Labels: map[string]string{workspace.LabelWorkspace: "ws-1", workspace.LabelPool: "key-1"}}); err != nil {
			t.Fatal(err)
		}
		record := &workspace.Record{Name: "ws-1", Provider: "fake", Profile: "lean", Machine: "ws-1"}
		if owned, err := ownedMachine(t.Context(), w.provider, record, "ws-1", ""); !owned || err != nil {
			t.Errorf("ownedMachine(matching) = (%t, %v), want (true, nil)", owned, err)
		}
		if owned, err := ownedMachine(t.Context(), w.provider, record, "ws-1", "key-1"); !owned || err != nil {
			t.Errorf("ownedMachine(matching pool key) = (%t, %v), want (true, nil)", owned, err)
		}
		if owned, err := ownedMachine(t.Context(), w.provider, record, "ws-1", "key-other"); owned || err != nil {
			t.Errorf("ownedMachine(mismatched pool key) = (%t, %v), want (false, nil)", owned, err)
		}
		if owned, err := ownedMachine(t.Context(), w.provider, record, "other", ""); owned || err != nil {
			t.Errorf("ownedMachine(mismatched) = (%t, %v), want (false, nil)", owned, err)
		}
		lookupErr := errors.New("api answered 503")
		transient := &observing{Fake: w.provider, on: "ws-1", err: lookupErr}
		if owned, err := ownedMachine(t.Context(), transient, record, "ws-1", ""); owned || !errors.Is(err, lookupErr) {
			t.Errorf("ownedMachine(transient 503) = (%t, %v), want (false, %v)", owned, err, lookupErr)
		}
		missing := &observing{Fake: w.provider, on: "ws-1", err: providers.ErrNotFound}
		if owned, err := ownedMachine(t.Context(), missing, record, "ws-1", "key-1"); !owned || err != nil {
			t.Errorf("ownedMachine(ErrNotFound) = (%t, %v), want (true, nil)", owned, err)
		}
	})
}

func TestUnusableReuse(t *testing.T) {
	localExit := exec.Command("sh", "-c", "exit 1").Run()
	if localExit == nil {
		t.Fatal("sh -c 'exit 1' unexpectedly succeeded")
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"not recorded", t.Context(), workspace.ErrNotRecorded, true},
		{"unverified record", t.Context(), workspace.ErrUnverified, true},
		{"stale workspace", t.Context(), workspace.ErrStale, true},
		{"machine not found", t.Context(), providers.ErrNotFound, true},
		{"remote non-zero exit", t.Context(), &workspace.ExitError{Code: 1}, false},
		{"wrapped remote exit in phase error", t.Context(), &workspace.PhaseError{Phase: "checkout", Err: &workspace.ExitError{Code: 128}}, false},
		{"local exec exit error", t.Context(), localExit, false},
		{"local CLI CommandError", t.Context(), &providers.CommandError{Command: "sprite api", Result: providers.Result{ExitCode: 1}}, false},
		{"child context deadline exceeded", t.Context(), &workspace.PhaseError{Phase: "checkout", Err: context.DeadlineExceeded}, false},
		{"child context canceled", t.Context(), context.Canceled, false},
		{"caller context canceled even with ErrStale", canceled, workspace.ErrStale, false},
		{"transient provider error", t.Context(), errors.New("api answered 503"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := unusableReuse(tt.ctx, tt.err); got != tt.want {
				t.Errorf("unusableReuse(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func countCall(calls []string, target string) int {
	n := 0
	for _, call := range calls {
		if call == target {
			n++
		}
	}
	return n
}

func TestPoolClaimFreshCancelReleasesSpareAndRetryTakesNext(t *testing.T) {
	w := newWarmPool(t, "pool-other", "pool-a", "pool-b")
	w.oneExecAtATime()
	standInFill(t)
	pool := openPool(w.session)
	if _, err := pool.fill(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REMOTE_HOME", w.local.Home("pool-other"))
	if _, err := claimWorkspace(t.Context(), w.session, "lane-other", "main"); err != nil {
		t.Fatal(err)
	}
	*w.session.Config.Orca.Pool.Ready = 2
	pool = openPool(w.session)
	if _, err := pool.fill(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.orderIdle("pool-a", "pool-b")
	if err := w.session.Suspend(t.Context(), "pool-a"); err != nil {
		t.Fatal(err)
	}

	claimCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var destroySawReleased bool
	var destroyCtxLive bool
	var destroyHadDeadline bool
	flaky := &failingReuse{
		Fake: w.provider,
		wake: func(ctx context.Context, id string) (error, bool) {
			if id != "pool-a" {
				return nil, false
			}
			if err := w.provider.Wake(ctx, id); err != nil {
				t.Errorf("wake %s: %v", id, err)
			}
			cancel()
			return ctx.Err(), true
		},
		destroy: func(ctx context.Context, id string) (error, bool) {
			if id == "pool-a" {
				destroyCtxLive = ctx.Err() == nil
				_, destroyHadDeadline = ctx.Deadline()
				loaded, err := pool.load("pool-a")
				destroySawReleased = err == nil && loaded != nil && loaded.State == memberReleased && loaded.Lane == "lane-a" && loaded.Failure != nil && loaded.Failure.Class == classCanceled
			}
			return nil, false
		},
	}
	session := w.over(flaky)
	session.Token = w.session.Token
	session.Stderr = w.session.Stderr

	t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
	calls := len(w.provider.Calls())
	if _, err := claimWorkspace(claimCtx, session, "lane-a", "main"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled claim = %v, want context.Canceled", err)
	}
	if !destroyCtxLive || !destroyHadDeadline {
		t.Errorf("destroy ctx live=%t deadline=%t, want non-canceled ctx with deadline", destroyCtxLive, destroyHadDeadline)
	}
	if !destroySawReleased {
		t.Error("pool-a was not durably marked released on disk before Provider.Destroy")
	}
	if got := countCall(w.provider.Calls()[calls:], "destroy pool-a"); got != 1 {
		t.Errorf("destroy pool-a count = %d, want 1 (calls=%q)", got, w.provider.Calls()[calls:])
	}
	if _, err := w.provider.Get(t.Context(), "pool-a"); !errors.Is(err, providers.ErrNotFound) {
		t.Errorf("pool-a lookup = %v, want destroyed", err)
	}
	if old, err := pool.load("pool-a"); err != nil || old != nil {
		t.Errorf("pool-a record = %+v, %v; want removed", old, err)
	}
	if member := w.member("pool-b"); member.State != memberReady || member.Lane != "" {
		t.Errorf("pool-b = %+v, want ready spare untouched", member)
	}
	if member := w.member("pool-other"); member.State != memberPrepared || member.Lane != "lane-other" {
		t.Errorf("pool-other = %+v, want unrelated owner untouched", member)
	}

	t.Setenv("REMOTE_HOME", w.local.Home("pool-b"))
	retry, err := claimWorkspace(t.Context(), w.session, "lane-a", "main")
	if err != nil {
		t.Fatalf("retry claim = %v, want warm pool-b", err)
	}
	if retry.Workspace != "pool-b" || retry.Machine != "pool-b" || retry.Allocation != allocationWarm {
		t.Errorf("retry claim = %+v, want warm pool-b", retry)
	}
	if member := w.member("pool-b"); member.State != memberPrepared || member.Lane != "lane-a" {
		t.Errorf("pool-b = %+v, want prepared for lane-a", member)
	}
	if member := w.member("pool-other"); member.State != memberPrepared || member.Lane != "lane-other" {
		t.Errorf("pool-other = %+v, want unrelated owner still untouched", member)
	}
	if _, err := w.provider.Get(t.Context(), "pool-other"); err != nil {
		t.Errorf("pool-other lookup = %v, want alive", err)
	}
	w.free("pool-a")
	w.free("pool-b")
	w.free("pool-other")
	w.free("lane-a")
	w.free("lane-other")
}

func TestPoolClaimRepeatedClaimCancelPreservesRetainedAndAdoptedWorkspaces(t *testing.T) {
	t.Run("retained prepared workspace survives canceled repeat claim", func(t *testing.T) {
		w := newWarmPool(t, "pool-a", "pool-b")
		w.oneExecAtATime()
		*w.session.Config.Orca.Pool.Ready = 2
		standInFill(t)
		pool := openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.orderIdle("pool-a", "pool-b")
		t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
		if _, err := claimWorkspace(t.Context(), w.session, "lane-a", "main"); err != nil {
			t.Fatal(err)
		}

		claimCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		flaky := &failingReuse{
			Fake: w.provider,
			wake: func(ctx context.Context, id string) (error, bool) {
				if id != "pool-a" {
					return nil, false
				}
				cancel()
				return ctx.Err(), true
			},
		}
		session := w.over(flaky)
		session.Token = w.session.Token
		session.Stderr = w.session.Stderr

		calls := len(w.provider.Calls())
		if _, err := claimWorkspace(claimCtx, session, "lane-a", "main"); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled repeat claim = %v, want context.Canceled", err)
		}
		for _, call := range w.provider.Calls()[calls:] {
			if strings.HasPrefix(call, "destroy ") || strings.HasPrefix(call, "create ") {
				t.Errorf("canceled repeat claim made unexpected provider call %q", call)
			}
		}
		if _, err := w.provider.Get(t.Context(), "pool-a"); err != nil {
			t.Errorf("pool-a lookup = %v, want retained machine preserved", err)
		}
		if member := w.member("pool-a"); member.State != memberPrepared || member.Lane != "lane-a" {
			t.Errorf("pool-a = %+v, want prepared for lane-a preserved", member)
		}
		if member := w.member("pool-b"); member.State != memberReady || member.Lane != "" {
			t.Errorf("pool-b = %+v, want ready spare untouched", member)
		}

		again, err := claimWorkspace(t.Context(), w.session, "lane-a", "main")
		if err != nil {
			t.Fatalf("repeat claim after cancel = %v, want reuse of pool-a", err)
		}
		if again.Workspace != "pool-a" || again.Machine != "pool-a" || again.Allocation != allocationWarm {
			t.Errorf("repeat claim = %+v, want warm pool-a", again)
		}
		w.free("pool-a")
		w.free("pool-b")
		w.free("lane-a")
	})

	t.Run("hard-killed claimed workspace is preserved on cancel and adopted on retry", func(t *testing.T) {
		w := newWarmPool(t, "pool-a", "pool-b")
		w.oneExecAtATime()
		*w.session.Config.Orca.Pool.Ready = 2
		standInFill(t)
		pool := openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		hardKilled := w.member("pool-a")
		hardKilled.State, hardKilled.Lane, hardKilled.Ref = memberClaimed, "lane-a", "main"
		if err := pool.save(hardKilled); err != nil {
			t.Fatal(err)
		}

		claimCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		flaky := &failingReuse{
			Fake: w.provider,
			wake: func(ctx context.Context, id string) (error, bool) {
				if id != "pool-a" {
					return nil, false
				}
				cancel()
				return ctx.Err(), true
			},
		}
		session := w.over(flaky)
		session.Token = w.session.Token
		session.Stderr = w.session.Stderr

		t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
		calls := len(w.provider.Calls())
		if _, err := claimWorkspace(claimCtx, session, "lane-a", "main"); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled adoption claim = %v, want context.Canceled", err)
		}
		for _, call := range w.provider.Calls()[calls:] {
			if strings.HasPrefix(call, "destroy ") || strings.HasPrefix(call, "create ") {
				t.Errorf("canceled adoption claim made unexpected provider call %q", call)
			}
		}
		if member := w.member("pool-a"); member.State != memberClaimed || member.Lane != "lane-a" {
			t.Errorf("pool-a = %+v, want claimed for lane-a preserved for adoption", member)
		}
		if member := w.member("pool-b"); member.State != memberReady || member.Lane != "" {
			t.Errorf("pool-b = %+v, want ready spare untouched", member)
		}

		adopted, err := claimWorkspace(t.Context(), w.session, "lane-a", "main")
		if err != nil {
			t.Fatalf("adoption claim = %v, want pool-a adopted", err)
		}
		if adopted.Workspace != "pool-a" || adopted.Machine != "pool-a" || adopted.Allocation != allocationWarm {
			t.Errorf("adopted claim = %+v, want warm pool-a", adopted)
		}
		if member := w.member("pool-a"); member.State != memberPrepared || member.Lane != "lane-a" || member.Failure != nil {
			t.Errorf("pool-a = %+v, want prepared for lane-a after adoption", member)
		}
		if member := w.member("pool-b"); member.State != memberReady || member.Lane != "" {
			t.Errorf("pool-b = %+v, want ready spare still untouched", member)
		}
		w.free("pool-a")
		w.free("pool-b")
		w.free("lane-a")
	})
}

func TestPoolClaimFailedOrInterruptedDestroyLeavesReleasedForNormalCleanup(t *testing.T) {
	cases := []struct {
		name       string
		destroyErr error
	}{
		{"provider destroy fails transiently", errors.New("boat answered 503")},
		{"cleanup destroy interrupted by deadline", context.DeadlineExceeded},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			w := newWarmPool(t, "pool-other", "pool-a", "pool-b")
			w.oneExecAtATime()
			standInFill(t)
			pool := openPool(w.session)
			if _, err := pool.fill(t.Context()); err != nil {
				t.Fatal(err)
			}
			t.Setenv("REMOTE_HOME", w.local.Home("pool-other"))
			if _, err := claimWorkspace(t.Context(), w.session, "lane-other", "main"); err != nil {
				t.Fatal(err)
			}
			*w.session.Config.Orca.Pool.Ready = 2
			pool = openPool(w.session)
			if _, err := pool.fill(t.Context()); err != nil {
				t.Fatal(err)
			}
			w.orderIdle("pool-a", "pool-b")

			claimCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			flaky := &failingReuse{
				Fake: w.provider,
				wake: func(ctx context.Context, id string) (error, bool) {
					if id != "pool-a" {
						return nil, false
					}
					cancel()
					return ctx.Err(), true
				},
				destroy: func(_ context.Context, id string) (error, bool) {
					if id == "pool-a" {
						return tt.destroyErr, true
					}
					return nil, false
				},
			}
			session := w.over(flaky)
			session.Token = w.session.Token
			session.Stderr = w.session.Stderr

			t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
			_, err := claimWorkspace(claimCtx, session, "lane-a", "main")
			if !errors.Is(err, context.Canceled) || !errors.Is(err, tt.destroyErr) {
				t.Fatalf("claim = %v, want both context.Canceled and %v", err, tt.destroyErr)
			}
			if member := w.member("pool-a"); member.State != memberReleased || member.Lane != "lane-a" || member.Failure == nil || member.Failure.Class != classCanceled {
				t.Errorf("pool-a = %+v, want durable released state for lane-a", member)
			}
			if _, err := w.provider.Get(t.Context(), "pool-a"); err != nil {
				t.Errorf("pool-a lookup = %v, want machine still present after failed destroy", err)
			}

			t.Setenv("REMOTE_HOME", w.local.Home("pool-b"))
			retryCalls := len(w.provider.Calls())
			retry, err := claimWorkspace(t.Context(), w.session, "lane-a", "main")
			if err != nil {
				t.Fatalf("retry claim = %v, want pool-b", err)
			}
			if retry.Workspace != "pool-b" || retry.Machine != "pool-b" || retry.Allocation != allocationWarm {
				t.Errorf("retry claim = %+v, want warm pool-b", retry)
			}
			if got := countCall(w.provider.Calls()[retryCalls:], "destroy pool-a"); got != 0 {
				t.Errorf("retry destroyed pool-a %d times, want 0 (normal cleanup owns released spare)", got)
			}

			reaped, err := pool.reap(t.Context(), newSavedEnvironments(t).client())
			if err != nil {
				t.Fatalf("reap = %v", err)
			}
			if !slices.Equal(reaped.Destroyed, []string{"pool-a"}) {
				t.Errorf("reaped.Destroyed = %q, want [pool-a]", reaped.Destroyed)
			}
			if _, err := w.provider.Get(t.Context(), "pool-a"); !errors.Is(err, providers.ErrNotFound) {
				t.Errorf("pool-a lookup after reap = %v, want destroyed", err)
			}
			if old, err := pool.load("pool-a"); err != nil || old != nil {
				t.Errorf("pool-a record after reap = %+v, %v; want removed", old, err)
			}
			if _, err := w.provider.Get(t.Context(), "pool-b"); err != nil {
				t.Errorf("pool-b lookup after reap = %v, want replacement untouched", err)
			}
			if member := w.member("pool-b"); member.State != memberPrepared || member.Lane != "lane-a" {
				t.Errorf("pool-b = %+v, want replacement prepared for lane-a", member)
			}
			if _, err := w.provider.Get(t.Context(), "pool-other"); err != nil {
				t.Errorf("pool-other lookup after reap = %v, want unrelated owner untouched", err)
			}
			if member := w.member("pool-other"); member.State != memberPrepared || member.Lane != "lane-other" {
				t.Errorf("pool-other = %+v, want unrelated owner untouched", member)
			}
			w.free("pool-a")
			w.free("pool-b")
			w.free("pool-other")
			w.free("lane-a")
			w.free("lane-other")
		})
	}
}

func TestPoolClaimFreshCancelRefusesOwnershipMismatch(t *testing.T) {
	t.Run("provider machine workspace label mismatch", func(t *testing.T) {
		w := newWarmPool(t, "pool-a", "pool-b")
		w.oneExecAtATime()
		*w.session.Config.Orca.Pool.Ready = 2
		standInFill(t)
		pool := openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.orderIdle("pool-a", "pool-b")

		claimCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		flaky := &failingReuse{
			Fake: w.provider,
			wake: func(ctx context.Context, id string) (error, bool) {
				if id != "pool-a" {
					return nil, false
				}
				if err := w.provider.Destroy(ctx, "pool-a"); err != nil {
					t.Errorf("destroy pool-a: %v", err)
				}
				if _, err := w.provider.Create(ctx, providers.Spec{
					Name:   "pool-a",
					Labels: map[string]string{workspace.LabelWorkspace: "foreign-owner", workspace.LabelPool: pool.key},
				}); err != nil {
					t.Errorf("create foreign pool-a: %v", err)
				}
				cancel()
				return ctx.Err(), true
			},
		}
		session := w.over(flaky)
		session.Token = w.session.Token
		session.Stderr = w.session.Stderr

		t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
		if _, err := claimWorkspace(claimCtx, session, "lane-a", "main"); !errors.Is(err, context.Canceled) {
			t.Fatalf("claim = %v, want context.Canceled", err)
		}
		if machine, err := w.provider.Get(t.Context(), "pool-a"); err != nil || machine.Labels[workspace.LabelWorkspace] != "foreign-owner" {
			t.Errorf("foreign machine pool-a = %+v, %v; want preserved untouched", machine, err)
		}
		if member := w.member("pool-a"); member.State != memberStopped || member.Lane != "lane-a" {
			t.Errorf("pool-a = %+v, want stopped (not released) on ownership mismatch", member)
		}
		reaped, err := pool.reap(t.Context(), newSavedEnvironments(t).client())
		if err != nil || len(reaped.Destroyed) != 0 {
			t.Fatalf("reap = %+v, %v; want foreign machine untouched", reaped, err)
		}
		if _, err := w.provider.Get(t.Context(), "pool-a"); err != nil {
			t.Errorf("foreign machine after reap = %v, want preserved", err)
		}
		t.Setenv("REMOTE_HOME", w.local.Home("pool-b"))
		retry, err := claimWorkspace(t.Context(), w.session, "lane-a", "main")
		if err != nil || retry.Workspace != "pool-b" {
			t.Fatalf("retry = %+v, %v; want pool-b", retry, err)
		}
		w.free("pool-a")
		w.free("pool-b")
		w.free("lane-a")
	})

	t.Run("provider machine pool label mismatch", func(t *testing.T) {
		w := newWarmPool(t, "pool-a", "pool-b")
		w.oneExecAtATime()
		*w.session.Config.Orca.Pool.Ready = 2
		standInFill(t)
		pool := openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.orderIdle("pool-a", "pool-b")

		claimCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		flaky := &failingReuse{
			Fake: w.provider,
			wake: func(ctx context.Context, id string) (error, bool) {
				if id != "pool-a" {
					return nil, false
				}
				if err := w.provider.Destroy(ctx, "pool-a"); err != nil {
					t.Errorf("destroy pool-a: %v", err)
				}
				if _, err := w.provider.Create(ctx, providers.Spec{
					Name:   "pool-a",
					Labels: map[string]string{workspace.LabelWorkspace: "pool-a", workspace.LabelPool: strings.Repeat("9", 64)},
				}); err != nil {
					t.Errorf("create other-pool pool-a: %v", err)
				}
				cancel()
				return ctx.Err(), true
			},
		}
		session := w.over(flaky)
		session.Token = w.session.Token
		session.Stderr = w.session.Stderr

		t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
		if _, err := claimWorkspace(claimCtx, session, "lane-a", "main"); !errors.Is(err, context.Canceled) {
			t.Fatalf("claim = %v, want context.Canceled", err)
		}
		if machine, err := w.provider.Get(t.Context(), "pool-a"); err != nil || machine.Labels[workspace.LabelPool] != strings.Repeat("9", 64) {
			t.Errorf("other-pool machine = %+v, %v; want preserved untouched", machine, err)
		}
		if member := w.member("pool-a"); member.State != memberStopped {
			t.Errorf("pool-a = %+v, want stopped (not released) on pool label mismatch", member)
		}
		reaped, err := pool.reap(t.Context(), newSavedEnvironments(t).client())
		if err != nil || len(reaped.Destroyed) != 0 {
			t.Fatalf("reap = %+v, %v; want other-pool machine untouched", reaped, err)
		}
		w.free("pool-a")
		w.free("pool-b")
		w.free("lane-a")
	})

	t.Run("pool record reassigned to another lane", func(t *testing.T) {
		w := newWarmPool(t, "pool-a", "pool-b")
		w.oneExecAtATime()
		*w.session.Config.Orca.Pool.Ready = 2
		standInFill(t)
		pool := openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.orderIdle("pool-a", "pool-b")

		claimCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		flaky := &failingReuse{
			Fake: w.provider,
			wake: func(ctx context.Context, id string) (error, bool) {
				if id != "pool-a" {
					return nil, false
				}
				reassigned := w.member("pool-a")
				reassigned.Lane, reassigned.State = "lane-other", memberPrepared
				if err := pool.save(reassigned); err != nil {
					t.Errorf("save reassigned pool-a: %v", err)
				}
				cancel()
				return ctx.Err(), true
			},
		}
		session := w.over(flaky)
		session.Token = w.session.Token
		session.Stderr = w.session.Stderr

		calls := len(w.provider.Calls())
		t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
		if _, err := claimWorkspace(claimCtx, session, "lane-a", "main"); !errors.Is(err, context.Canceled) {
			t.Fatalf("claim = %v, want context.Canceled", err)
		}
		if got := countCall(w.provider.Calls()[calls:], "destroy pool-a"); got != 0 {
			t.Errorf("destroy pool-a count = %d, want 0", got)
		}
		if _, err := w.provider.Get(t.Context(), "pool-a"); err != nil {
			t.Errorf("pool-a lookup = %v, want reassigned machine preserved", err)
		}
		if member := w.member("pool-a"); member.State != memberPrepared || member.Lane != "lane-other" {
			t.Errorf("pool-a = %+v, want lane-other prepared record untouched", member)
		}
		w.free("pool-a")
		w.free("pool-b")
		w.free("lane-a")
	})
}

func TestPoolClaimFreshCancelHasNoDuplicateRelease(t *testing.T) {
	t.Run("subsequent reap and releaseLane do not destroy canceled spare again", func(t *testing.T) {
		w := newWarmPool(t, "pool-a", "pool-b")
		w.oneExecAtATime()
		*w.session.Config.Orca.Pool.Ready = 2
		standInFill(t)
		pool := openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.orderIdle("pool-a", "pool-b")

		claimCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		flaky := &failingReuse{
			Fake: w.provider,
			wake: func(ctx context.Context, id string) (error, bool) {
				if id != "pool-a" {
					return nil, false
				}
				cancel()
				return ctx.Err(), true
			},
		}
		session := w.over(flaky)
		session.Token = w.session.Token
		session.Stderr = w.session.Stderr

		calls := len(w.provider.Calls())
		t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
		if _, err := claimWorkspace(claimCtx, session, "lane-a", "main"); !errors.Is(err, context.Canceled) {
			t.Fatalf("claim = %v, want context.Canceled", err)
		}
		t.Setenv("REMOTE_HOME", w.local.Home("pool-b"))
		if _, err := claimWorkspace(t.Context(), w.session, "lane-a", "main"); err != nil {
			t.Fatalf("retry = %v", err)
		}
		envs := newSavedEnvironments(t)
		reaped, err := pool.reap(t.Context(), envs.client())
		if err != nil || len(reaped.Destroyed) != 0 {
			t.Fatalf("reap = %+v, %v; want nothing destroyed", reaped, err)
		}
		released, err := releaseLane(t.Context(), w.session, envs.client(), "lane-a")
		if err != nil {
			t.Fatalf("releaseLane = %v", err)
		}
		if !slices.Equal(released.Workspaces, []string{"pool-b"}) {
			t.Errorf("released.Workspaces = %q, want [pool-b]", released.Workspaces)
		}
		if got := countCall(w.provider.Calls()[calls:], "destroy pool-a"); got != 1 {
			t.Errorf("destroy pool-a count = %d, want 1 (calls=%q)", got, w.provider.Calls()[calls:])
		}
		if got := countCall(w.provider.Calls()[calls:], "destroy pool-b"); got != 1 {
			t.Errorf("destroy pool-b count = %d, want 1", got)
		}
		w.free("pool-a")
		w.free("pool-b")
		w.free("lane-a")
	})

	t.Run("already released member is not double released by fresh cancel cleanup", func(t *testing.T) {
		w := newWarmPool(t, "pool-a")
		standInFill(t)
		pool := openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}

		claimCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		flaky := &failingReuse{
			Fake: w.provider,
			wake: func(ctx context.Context, id string) (error, bool) {
				if id != "pool-a" {
					return nil, false
				}
				if _, err := pool.markReleased("lane-a"); err != nil {
					t.Errorf("markReleased: %v", err)
				}
				cancel()
				return ctx.Err(), true
			},
		}
		session := w.over(flaky)
		session.Token = w.session.Token
		session.Stderr = w.session.Stderr

		calls := len(w.provider.Calls())
		t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
		if _, err := claimWorkspace(claimCtx, session, "lane-a", "main"); !errors.Is(err, context.Canceled) {
			t.Fatalf("claim = %v, want context.Canceled", err)
		}
		if got := countCall(w.provider.Calls()[calls:], "destroy pool-a"); got != 0 {
			t.Errorf("destroy pool-a count during claim = %d, want 0", got)
		}
		if member := w.member("pool-a"); member.State != memberReleased || member.Reason != releasedReason {
			t.Errorf("pool-a = %+v, want existing released reason %q preserved", member, releasedReason)
		}
		reaped, err := pool.reap(t.Context(), newSavedEnvironments(t).client())
		if err != nil || !slices.Equal(reaped.Destroyed, []string{"pool-a"}) {
			t.Fatalf("reap = %+v, %v; want pool-a destroyed once", reaped, err)
		}
		if got := countCall(w.provider.Calls()[calls:], "destroy pool-a"); got != 1 {
			t.Errorf("total destroy pool-a count = %d, want 1", got)
		}
		w.free("pool-a")
		w.free("lane-a")
	})

	t.Run("calling releaseClaimedMember twice destroys at most once", func(t *testing.T) {
		w := newWarmPool(t, "pool-a")
		standInFill(t)
		pool := openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		member, release, err := pool.claim(t.Context(), "lane-a", "main")
		if err != nil || member == nil {
			t.Fatalf("claim = %+v, %v", member, err)
		}

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		calls := len(w.provider.Calls())
		if err := pool.releaseClaimedMember(canceled, member, "lane-a", context.Canceled); err != nil {
			release()
			t.Fatalf("first releaseClaimedMember = %v", err)
		}
		if err := pool.releaseClaimedMember(canceled, member, "lane-a", context.Canceled); err != nil {
			release()
			t.Fatalf("second releaseClaimedMember = %v", err)
		}
		release()
		if got := countCall(w.provider.Calls()[calls:], "destroy pool-a"); got != 1 {
			t.Errorf("destroy pool-a count = %d, want 1", got)
		}
		w.free("pool-a")
		w.free("lane-a")
	})
}

func TestPoolClaimFreshCancelTransientLookupFailurePreservesCleanupAndRevalidatesOwnership(t *testing.T) {
	t.Run("transient 503 on ownership lookup then retry and reap cleans up without leak", func(t *testing.T) {
		w := newWarmPool(t, "pool-other", "pool-a", "pool-b")
		w.oneExecAtATime()
		standInFill(t)
		pool := openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Setenv("REMOTE_HOME", w.local.Home("pool-other"))
		if _, err := claimWorkspace(t.Context(), w.session, "lane-other", "main"); err != nil {
			t.Fatal(err)
		}
		*w.session.Config.Orca.Pool.Ready = 2
		pool = openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.orderIdle("pool-a", "pool-b")
		if err := w.session.Suspend(t.Context(), "pool-a"); err != nil {
			t.Fatal(err)
		}

		claimCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		lookupErr := errors.New("boat answered 503")
		failGet := false
		flaky := &failingReuse{
			Fake: w.provider,
			get: func(_ context.Context, id string) (providers.Machine, error, bool) {
				if id == "pool-a" && failGet {
					return providers.Machine{}, lookupErr, true
				}
				return providers.Machine{}, nil, false
			},
			wake: func(ctx context.Context, id string) (error, bool) {
				if id != "pool-a" {
					return nil, false
				}
				if err := w.provider.Wake(ctx, id); err != nil {
					t.Errorf("wake %s: %v", id, err)
				}
				failGet = true
				cancel()
				return ctx.Err(), true
			},
		}
		session := w.over(flaky)
		session.Token = w.session.Token
		session.Stderr = w.session.Stderr

		t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
		calls := len(w.provider.Calls())
		_, err := claimWorkspace(claimCtx, session, "lane-a", "main")
		if !errors.Is(err, context.Canceled) || !errors.Is(err, lookupErr) || !strings.Contains(err.Error(), "pool-a") {
			t.Fatalf("claim = %v, want context.Canceled, %v, and workspace pool-a named", err, lookupErr)
		}
		if got := countCall(w.provider.Calls()[calls:], "destroy pool-a"); got != 0 {
			t.Errorf("destroy pool-a count during uncertain ownership = %d, want 0", got)
		}
		if _, err := w.provider.Get(t.Context(), "pool-a"); err != nil {
			t.Errorf("pool-a lookup = %v, want running machine preserved while ownership uncertain", err)
		}
		if member := w.member("pool-a"); member.State != memberReleased || member.Lane != "lane-a" || member.Failure == nil || member.Failure.Class != classCanceled {
			t.Errorf("pool-a = %+v, want durable released state for lane-a (not stopped)", member)
		}

		reapedStill503, err := openPool(session).reap(t.Context(), newSavedEnvironments(t).client())
		if err != nil {
			t.Fatalf("reap during persistent 503 = %v", err)
		}
		if len(reapedStill503.Destroyed) != 0 {
			t.Errorf("reap destroyed %q while ownership lookup returned 503, want none", reapedStill503.Destroyed)
		}
		if got := countCall(w.provider.Calls()[calls:], "destroy pool-a"); got != 0 {
			t.Errorf("destroy pool-a count after 503 reap = %d, want 0", got)
		}
		if member := w.member("pool-a"); member.State != memberReleased || member.Lane != "lane-a" {
			t.Errorf("pool-a after 503 reap = %+v, want released preserved", member)
		}

		failGet = false
		t.Setenv("REMOTE_HOME", w.local.Home("pool-b"))
		retryCalls := len(w.provider.Calls())
		retry, err := claimWorkspace(t.Context(), w.session, "lane-a", "main")
		if err != nil {
			t.Fatalf("retry claim = %v, want warm pool-b", err)
		}
		if retry.Workspace != "pool-b" || retry.Machine != "pool-b" || retry.Allocation != allocationWarm {
			t.Errorf("retry claim = %+v, want warm pool-b", retry)
		}
		if got := countCall(w.provider.Calls()[retryCalls:], "destroy pool-a"); got != 0 {
			t.Errorf("retry destroyed pool-a %d times, want 0", got)
		}

		reaped, err := pool.reap(t.Context(), newSavedEnvironments(t).client())
		if err != nil {
			t.Fatalf("reap after recovery = %v", err)
		}
		if !slices.Equal(reaped.Destroyed, []string{"pool-a"}) {
			t.Errorf("reaped.Destroyed = %q, want [pool-a]", reaped.Destroyed)
		}
		if got := countCall(w.provider.Calls()[calls:], "destroy pool-a"); got != 1 {
			t.Errorf("total destroy pool-a count = %d, want 1", got)
		}
		if _, err := w.provider.Get(t.Context(), "pool-a"); !errors.Is(err, providers.ErrNotFound) {
			t.Errorf("pool-a lookup after reap = %v, want destroyed", err)
		}
		if old, err := pool.load("pool-a"); err != nil || old != nil {
			t.Errorf("pool-a record after reap = %+v, %v; want removed", old, err)
		}
		if member := w.member("pool-b"); member.State != memberPrepared || member.Lane != "lane-a" {
			t.Errorf("pool-b = %+v, want prepared for lane-a untouched", member)
		}
		if member := w.member("pool-other"); member.State != memberPrepared || member.Lane != "lane-other" {
			t.Errorf("pool-other = %+v, want unrelated owner untouched", member)
		}
		if _, err := w.provider.Get(t.Context(), "pool-other"); err != nil {
			t.Errorf("pool-other lookup = %v, want alive", err)
		}
		w.free("pool-a")
		w.free("pool-b")
		w.free("pool-other")
		w.free("lane-a")
		w.free("lane-other")
	})

	t.Run("transient 503 on ownership lookup then reap without retry cleans up without leak", func(t *testing.T) {
		w := newWarmPool(t, "pool-other", "pool-a")
		w.oneExecAtATime()
		standInFill(t)
		pool := openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Setenv("REMOTE_HOME", w.local.Home("pool-other"))
		if _, err := claimWorkspace(t.Context(), w.session, "lane-other", "main"); err != nil {
			t.Fatal(err)
		}
		pool = openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}

		claimCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		lookupErr := errors.New("boat answered 503")
		failGet := false
		flaky := &failingReuse{
			Fake: w.provider,
			get: func(_ context.Context, id string) (providers.Machine, error, bool) {
				if id == "pool-a" && failGet {
					return providers.Machine{}, lookupErr, true
				}
				return providers.Machine{}, nil, false
			},
			wake: func(ctx context.Context, id string) (error, bool) {
				if id != "pool-a" {
					return nil, false
				}
				failGet = true
				cancel()
				return ctx.Err(), true
			},
		}
		session := w.over(flaky)
		session.Token = w.session.Token
		session.Stderr = w.session.Stderr

		t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
		calls := len(w.provider.Calls())
		_, err := claimWorkspace(claimCtx, session, "lane-a", "main")
		if !errors.Is(err, context.Canceled) || !errors.Is(err, lookupErr) || !strings.Contains(err.Error(), "pool-a") {
			t.Fatalf("claim = %v, want context.Canceled, %v, and workspace pool-a named", err, lookupErr)
		}
		if got := countCall(w.provider.Calls()[calls:], "destroy pool-a"); got != 0 {
			t.Errorf("destroy pool-a count = %d, want 0", got)
		}
		if member := w.member("pool-a"); member.State != memberReleased || member.Lane != "lane-a" {
			t.Errorf("pool-a = %+v, want released for lane-a", member)
		}

		reaped, err := pool.reap(t.Context(), newSavedEnvironments(t).client())
		if err != nil {
			t.Fatalf("reap = %v", err)
		}
		if !slices.Equal(reaped.Destroyed, []string{"pool-a"}) {
			t.Errorf("reaped.Destroyed = %q, want [pool-a]", reaped.Destroyed)
		}
		if _, err := w.provider.Get(t.Context(), "pool-a"); !errors.Is(err, providers.ErrNotFound) {
			t.Errorf("pool-a lookup after reap = %v, want destroyed", err)
		}
		if old, err := pool.load("pool-a"); err != nil || old != nil {
			t.Errorf("pool-a record after reap = %+v, %v; want removed", old, err)
		}
		if _, err := w.provider.Get(t.Context(), "pool-other"); err != nil {
			t.Errorf("pool-other lookup = %v, want alive", err)
		}
		w.free("pool-a")
		w.free("pool-other")
		w.free("lane-a")
		w.free("lane-other")
	})

	mismatchCases := []struct {
		name   string
		labels func(poolKey string) map[string]string
		check  func(t *testing.T, machine providers.Machine)
	}{
		{
			name: "transient 503 then workspace label mismatch refuses destroy on reap and releaseLane",
			labels: func(poolKey string) map[string]string {
				return map[string]string{workspace.LabelWorkspace: "foreign-owner", workspace.LabelPool: poolKey}
			},
			check: func(t *testing.T, machine providers.Machine) {
				if machine.Labels[workspace.LabelWorkspace] != "foreign-owner" {
					t.Errorf("foreign machine = %+v, want workspace foreign-owner preserved", machine)
				}
			},
		},
		{
			name: "transient 503 then pool label mismatch refuses destroy on reap and releaseLane",
			labels: func(string) map[string]string {
				return map[string]string{workspace.LabelWorkspace: "pool-a", workspace.LabelPool: strings.Repeat("9", 64)}
			},
			check: func(t *testing.T, machine providers.Machine) {
				if machine.Labels[workspace.LabelPool] != strings.Repeat("9", 64) {
					t.Errorf("other-pool machine = %+v, want foreign pool key preserved", machine)
				}
			},
		},
	}

	for _, tt := range mismatchCases {
		t.Run(tt.name, func(t *testing.T) {
			w := newWarmPool(t, "pool-a", "pool-b")
			w.oneExecAtATime()
			*w.session.Config.Orca.Pool.Ready = 2
			standInFill(t)
			pool := openPool(w.session)
			if _, err := pool.fill(t.Context()); err != nil {
				t.Fatal(err)
			}
			w.orderIdle("pool-a", "pool-b")

			claimCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			lookupErr := errors.New("boat answered 503")
			failGet := false
			flaky := &failingReuse{
				Fake: w.provider,
				get: func(_ context.Context, id string) (providers.Machine, error, bool) {
					if id == "pool-a" && failGet {
						return providers.Machine{}, lookupErr, true
					}
					return providers.Machine{}, nil, false
				},
				wake: func(ctx context.Context, id string) (error, bool) {
					if id != "pool-a" {
						return nil, false
					}
					failGet = true
					cancel()
					return ctx.Err(), true
				},
			}
			session := w.over(flaky)
			session.Token = w.session.Token
			session.Stderr = w.session.Stderr

			t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
			_, err := claimWorkspace(claimCtx, session, "lane-a", "main")
			if !errors.Is(err, context.Canceled) || !errors.Is(err, lookupErr) || !strings.Contains(err.Error(), "pool-a") {
				t.Fatalf("claim = %v, want context.Canceled, %v, and workspace pool-a named", err, lookupErr)
			}
			if member := w.member("pool-a"); member.State != memberReleased || member.Lane != "lane-a" {
				t.Errorf("pool-a = %+v, want released for lane-a", member)
			}

			if err := w.provider.Destroy(t.Context(), "pool-a"); err != nil {
				t.Fatal(err)
			}
			if _, err := w.provider.Create(t.Context(), providers.Spec{Name: "pool-a", Labels: tt.labels(pool.key)}); err != nil {
				t.Fatal(err)
			}

			calls := len(w.provider.Calls())
			envs := newSavedEnvironments(t)
			reaped, err := pool.reap(t.Context(), envs.client())
			if err != nil {
				t.Fatalf("reap = %v", err)
			}
			if len(reaped.Destroyed) != 0 {
				t.Errorf("reaped.Destroyed = %q, want empty on confirmed mismatch", reaped.Destroyed)
			}
			if got := countCall(w.provider.Calls()[calls:], "destroy pool-a"); got != 0 {
				t.Errorf("destroy pool-a count during reap = %d, want 0", got)
			}
			machine, err := w.provider.Get(t.Context(), "pool-a")
			if err != nil {
				t.Fatalf("foreign machine lookup after reap = %v, want preserved", err)
			}
			tt.check(t, machine)
			if member := w.member("pool-a"); member.State != memberStopped || member.Lane != "lane-a" {
				t.Errorf("pool-a after mismatch reap = %+v, want stopped", member)
			}

			if _, err := releaseLane(t.Context(), w.session, envs.client(), "lane-a"); !errors.Is(err, errOwnershipMismatch) {
				t.Fatalf("releaseLane = %v, want errOwnershipMismatch", err)
			}
			if got := countCall(w.provider.Calls()[calls:], "destroy pool-a"); got != 0 {
				t.Errorf("destroy pool-a count after releaseLane = %d, want 0", got)
			}
			machine, err = w.provider.Get(t.Context(), "pool-a")
			if err != nil {
				t.Fatalf("foreign machine lookup after releaseLane = %v, want preserved", err)
			}
			tt.check(t, machine)
			if member := w.member("pool-a"); member.State != memberStopped {
				t.Errorf("pool-a after mismatch releaseLane = %+v, want stopped", member)
			}

			t.Setenv("REMOTE_HOME", w.local.Home("pool-b"))
			retry, err := claimWorkspace(t.Context(), w.session, "lane-a", "main")
			if err != nil || retry.Workspace != "pool-b" {
				t.Fatalf("retry = %+v, %v; want pool-b", retry, err)
			}
			w.free("pool-a")
			w.free("pool-b")
			w.free("lane-a")
		})
	}

	t.Run("transient 503 with reassigned pool record leaves new owner untouched", func(t *testing.T) {
		w := newWarmPool(t, "pool-a")
		standInFill(t)
		pool := openPool(w.session)
		if _, err := pool.fill(t.Context()); err != nil {
			t.Fatal(err)
		}

		claimCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		lookupErr := errors.New("boat answered 503")
		failGet := false
		flaky := &failingReuse{
			Fake: w.provider,
			get: func(_ context.Context, id string) (providers.Machine, error, bool) {
				if id == "pool-a" && failGet {
					reassigned := w.member("pool-a")
					reassigned.Lane, reassigned.State = "lane-other", memberPrepared
					if err := pool.save(reassigned); err != nil {
						t.Errorf("save reassigned pool-a: %v", err)
					}
					return providers.Machine{}, lookupErr, true
				}
				return providers.Machine{}, nil, false
			},
			wake: func(ctx context.Context, id string) (error, bool) {
				if id != "pool-a" {
					return nil, false
				}
				failGet = true
				cancel()
				return ctx.Err(), true
			},
		}
		session := w.over(flaky)
		session.Token = w.session.Token
		session.Stderr = w.session.Stderr

		calls := len(w.provider.Calls())
		t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
		_, err := claimWorkspace(claimCtx, session, "lane-a", "main")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("claim = %v, want context.Canceled", err)
		}
		if errors.Is(err, lookupErr) {
			t.Errorf("claim = %v, want reassigned record left untouched without reporting ownership lookup error", err)
		}
		if got := countCall(w.provider.Calls()[calls:], "destroy pool-a"); got != 0 {
			t.Errorf("destroy pool-a count = %d, want 0", got)
		}
		if _, err := w.provider.Get(t.Context(), "pool-a"); err != nil {
			t.Errorf("pool-a lookup = %v, want machine preserved", err)
		}
		if member := w.member("pool-a"); member.State != memberPrepared || member.Lane != "lane-other" {
			t.Errorf("pool-a = %+v, want lane-other prepared record untouched", member)
		}
		w.free("pool-a")
		w.free("lane-a")
	})
}

func TestPoolClaimKeepsUncertainUnverifiedRecordOnEmptyProviderRead(t *testing.T) {
	now := time.Date(2026, 12, 16, 23, 0, 0, 0, time.UTC)

	t.Run("boat timeout without machine ID and empty label result", func(t *testing.T) {
		dir := t.TempDir()
		invPath := filepath.Join(dir, "inventory.yaml")
		if err := os.WriteFile(invPath, []byte("version: 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		inv, err := images.Load(invPath)
		if err != nil {
			t.Fatal(err)
		}
		boatTraits := (&boat.Provider{}).Traits()
		scripts, err := images.Render(inv, "lean", boatTraits.ManagedSystemBins...)
		if err != nil {
			t.Fatal(err)
		}
		snapshot := images.SnapshotName("lean", scripts.Fingerprint())
		cfgPath := filepath.Join(dir, "config.yaml")
		body := "repository: https://github.com/example/app\n" +
			"ref: main\n" +
			"provider: boat\n" +
			"profile: lean\n" +
			"state_dir: " + filepath.Join(dir, "state") + "\n" +
			"providers:\n  boat:\n    ttl: 8h\n" +
			"workspace_dirs:\n  boat: /home/user\n" +
			"orca:\n  pool: { ready: 1 }\n" +
			"profiles:\n  lean:\n    checkout: shallow\n    machine:\n      boat: { image: " + snapshot + ", size: large }\n" +
			"inventory: ./inventory.yaml\n"
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Orca.Keys = nil

		var creates, destroys, labelReads atomic.Int32
		provider, err := boat.New(boat.Config{TTL: boat.DefaultTTL, StateDir: filepath.Join(dir, "boat-state")})
		if err != nil {
			t.Fatal(err)
		}
		provider.Token = func() (string, error) { return "boat_test", nil }
		provider.Now = func() time.Time { return now }

		session, err := workspace.Open(cfg, provider, boat.Name, "lean", platform(provider.Traits()))
		if err != nil {
			t.Fatal(err)
		}
		session.Log = slog.New(slog.DiscardHandler)
		session.Stderr = io.Discard
		session.Token = func(context.Context) (string, error) { return workspacetest.Token, nil }
		pool := openPool(session)
		spareKey := pool.key
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodDelete:
				destroys.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			case r.Method == http.MethodGet && r.URL.Path == "/sandboxes":
				if r.URL.Query().Get("label") == workspace.LabelWorkspace+"=ccu-step-0" {
					labelReads.Add(1)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "sandboxes": []any{}, "pageInfo": map[string]any{"hasMore": false, "nextCursor": ""}})
			case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/sb_spare":
				_ = json.NewEncoder(w).Encode(map[string]any{"sandbox": map[string]any{
					"id":        "sb_spare",
					"name":      "pool-a",
					"state":     "ready",
					"labels":    map[string]string{workspace.LabelWorkspace: "pool-a", workspace.LabelPool: spareKey},
					"createdAt": now.Format(time.RFC3339),
				}})
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		provider.Base = srv.URL
		baseTransport := srv.Client().Transport
		provider.Client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost && req.URL.Path == "/sandboxes" {
				creates.Add(1)
				return nil, context.DeadlineExceeded
			}
			return baseTransport.RoundTrip(req)
		})}
		standInFill(t)

		if _, err := claimWorkspace(t.Context(), session, "ccu-step-0", "main"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first claim = %v, want context.DeadlineExceeded", err)
		}
		rec, err := session.Recorded("ccu-step-0")
		if err != nil || !rec.Unverified || rec.Machine != "" {
			t.Fatalf("record after first claim = %+v, %v; want unverified record with empty machine", rec, err)
		}

		states := session.Config.State()
		if err := state.Save(states.Pool("pool-a"), &orcaMember{
			SchemaVersion: orcaPoolSchema,
			Name:          "pool-a",
			Provider:      boat.Name,
			Profile:       "lean",
			Key:           pool.key,
			State:         memberReady,
			CreatedAt:     now,
			UpdatedAt:     now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := state.Save(states.Workspace("pool-a"), &workspace.Record{
			Name:      "pool-a",
			Provider:  boat.Name,
			Profile:   "lean",
			Source:    workspace.Source{Ref: "main"},
			Machine:   "sb_spare",
			Image:     snapshot,
			ImageSpec: scripts.Fingerprint(),
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}

		_, err = claimWorkspace(t.Context(), session, "ccu-step-0", "main")
		if !errors.Is(err, ErrClaimUncertain) {
			t.Fatalf("second claim = %v, want ErrClaimUncertain", err)
		}
		if creates.Load() != 1 || destroys.Load() != 0 || labelReads.Load() != 1 {
			t.Errorf("creates=%d destroys=%d labelReads=%d, want 1/0/1", creates.Load(), destroys.Load(), labelReads.Load())
		}
		if rec, err := session.Recorded("ccu-step-0"); err != nil || !rec.Unverified || rec.Machine != "" {
			t.Errorf("record after second claim = %+v, %v; want unverified empty-machine record kept", rec, err)
		}
		if member, err := pool.load("pool-a"); err != nil || member == nil || member.State != memberReady || member.Lane != "" {
			t.Errorf("pool-a = %+v, %v; want ready spare untouched", member, err)
		}
	})

	t.Run("sprites timeout with Machine=name and not-found then unlabelled read", func(t *testing.T) {
		t.Setenv("SPRITE_TOKEN", "")
		t.Setenv("HOME", t.TempDir())
		dir := t.TempDir()
		invPath := filepath.Join(dir, "inventory.yaml")
		if err := os.WriteFile(invPath, []byte("version: 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(dir, "config.yaml")
		body := "repository: https://github.com/example/app\n" +
			"ref: main\n" +
			"provider: sprites\n" +
			"profile: lean\n" +
			"state_dir: " + filepath.Join(dir, "state") + "\n" +
			"providers:\n  sprites:\n    org: test-org\n" +
			"workspace_dirs:\n  sprites: /home/sprite\n" +
			"orca:\n  pool: { ready: 1 }\n" +
			"profiles:\n  lean:\n    checkout: shallow\n    machine:\n      sprites: {}\n" +
			"inventory: ./inventory.yaml\n"
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		helper, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		spriteStateDir := filepath.Join(dir, "sprites-state")
		provider, err := sprites.New(sprites.Config{
			Org:      "test-org",
			CLI:      "sprite",
			StateDir: spriteStateDir,
			Helper:   helper,
		})
		if err != nil {
			t.Fatal(err)
		}
		var creates, destroys, gets atomic.Int32
		var spriteVisible atomic.Bool
		provider.Runner = runnerFunc(func(_ context.Context, cmd providers.Command) (providers.Result, error) {
			switch cmd.Args[0] {
			case "create":
				creates.Add(1)
				return providers.Result{}, context.DeadlineExceeded
			case "destroy":
				destroys.Add(1)
				return providers.Result{}, errors.New("unexpected destroy")
			case "api":
				switch cmd.Args[3] {
				case "/v1/sprites/ccu-step-0":
					gets.Add(1)
					if spriteVisible.Load() {
						return providers.Result{Stdout: []byte(`{"name":"ccu-step-0","status":"warm","created_at":"2026-12-16T23:00:00Z"}` + "\n200")}, nil
					}
					return providers.Result{Stdout: []byte("not found\n404")}, nil
				case "/v1/sprites/pool-a":
					return providers.Result{Stdout: []byte(`{"name":"pool-a","status":"warm","created_at":"2026-12-16T23:00:00Z"}` + "\n200")}, nil
				default:
					t.Errorf("unexpected sprite api path %q", cmd.Args[3])
					return providers.Result{Stdout: []byte("not found\n404")}, nil
				}
			default:
				t.Errorf("unexpected sprite command %q", cmd.Args)
				return providers.Result{}, errors.New("unexpected command")
			}
		})

		session, err := workspace.Open(cfg, provider, sprites.Name, "lean", platform(provider.Traits()))
		if err != nil {
			t.Fatal(err)
		}
		session.Log = slog.New(slog.DiscardHandler)
		session.Stderr = io.Discard
		session.Token = func(context.Context) (string, error) { return workspacetest.Token, nil }
		standInFill(t)

		if _, err := claimWorkspace(t.Context(), session, "ccu-step-0", "main"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first claim = %v, want context.DeadlineExceeded", err)
		}
		rec, err := session.Recorded("ccu-step-0")
		if err != nil || !rec.Unverified || rec.Machine != "ccu-step-0" {
			t.Fatalf("record after first claim = %+v, %v; want unverified record with Machine=ccu-step-0", rec, err)
		}

		pool := openPool(session)
		states := session.Config.State()
		if err := state.Save(states.Pool("pool-a"), &orcaMember{
			SchemaVersion: orcaPoolSchema,
			Name:          "pool-a",
			Provider:      sprites.Name,
			Profile:       "lean",
			Key:           pool.key,
			State:         memberReady,
			CreatedAt:     now,
			UpdatedAt:     now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := state.Save(states.Workspace("pool-a"), &workspace.Record{
			Name:      "pool-a",
			Provider:  sprites.Name,
			Profile:   "lean",
			Source:    workspace.Source{Ref: "main"},
			Machine:   "pool-a",
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := (providers.Records{Dir: filepath.Join(spriteStateDir, sprites.Name, "machines")}).Save("pool-a", map[string]string{
			workspace.LabelWorkspace: "pool-a",
			workspace.LabelPool:      pool.key,
		}, now); err != nil {
			t.Fatal(err)
		}

		getsBefore := gets.Load()
		_, err = claimWorkspace(t.Context(), session, "ccu-step-0", "main")
		if !errors.Is(err, ErrClaimUncertain) {
			t.Fatalf("second claim = %v, want ErrClaimUncertain", err)
		}
		if creates.Load() != 1 || destroys.Load() != 0 || gets.Load() != getsBefore+1 {
			t.Errorf("creates=%d destroys=%d gets=%d (before=%d), want 1/0/%d", creates.Load(), destroys.Load(), gets.Load(), getsBefore, getsBefore+1)
		}
		if rec, err := session.Recorded("ccu-step-0"); err != nil || !rec.Unverified || rec.Machine != "ccu-step-0" {
			t.Errorf("record after second claim = %+v, %v; want unverified Machine=ccu-step-0 record kept", rec, err)
		}
		if member, err := pool.load("pool-a"); err != nil || member == nil || member.State != memberReady || member.Lane != "" {
			t.Errorf("pool-a = %+v, %v; want ready spare untouched", member, err)
		}

		spriteVisible.Store(true)
		getsBefore = gets.Load()
		_, err = claimWorkspace(t.Context(), session, "ccu-step-0", "main")
		if !errors.Is(err, ErrClaimUncertain) {
			t.Fatalf("third claim = %v, want ErrClaimUncertain", err)
		}
		if creates.Load() != 1 || destroys.Load() != 0 || gets.Load() != getsBefore+1 {
			t.Errorf("after 200 lookup: creates=%d destroys=%d gets=%d (before=%d), want 1/0/%d", creates.Load(), destroys.Load(), gets.Load(), getsBefore, getsBefore+1)
		}
		if rec, err := session.Recorded("ccu-step-0"); err != nil || !rec.Unverified || rec.Machine != "ccu-step-0" {
			t.Errorf("record after third claim = %+v, %v; want unverified Machine=ccu-step-0 record kept", rec, err)
		}
		if member, err := pool.load("pool-a"); err != nil || member == nil || member.State != memberReady || member.Lane != "" {
			t.Errorf("pool-a after third claim = %+v, %v; want ready spare untouched", member, err)
		}
	})
}
