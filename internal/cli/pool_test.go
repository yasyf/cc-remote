package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/state"
	"github.com/yasyf/cc-remote/internal/workspace"
)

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
