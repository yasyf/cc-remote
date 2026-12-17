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
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/frontends/orca"
	"github.com/yasyf/cc-remote/internal/images"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/state"
	"github.com/yasyf/cc-remote/internal/workspace"
	"github.com/yasyf/cc-remote/internal/workspace/workspacetest"
)

func (w *firstWorker) settleMember(pool *orcaPool, name, lane string, to memberState) {
	w.t.Helper()
	member := w.member(name)
	member.State, member.Lane = to, lane
	if err := pool.save(member); err != nil {
		w.t.Fatal(err)
	}
}

func TestReapDestroysReleasedLanesAndForgetsWorkspacesWhoseMachineIsGone(t *testing.T) {
	w := newWarmPool(t)
	pool := openPool(w.session)
	dir := w.session.Config.State()
	w.spare(pool, "pool-released")
	w.spare(pool, "pool-prepared")
	w.spare(pool, "pool-gone")
	w.settleMember(pool, "pool-released", "lane-a", memberReleased)
	w.settleMember(pool, "pool-prepared", "lane-b", memberPrepared)
	w.settleMember(pool, "pool-gone", "lane-c", memberFailed)
	if err := w.provider.Destroy(t.Context(), "pool-gone"); err != nil {
		t.Fatal(err)
	}
	w.pairedTask("pool-released", "fake", "env-released", false)
	w.pairedTask("pool-prepared", "fake", "env-prepared", false)
	w.pairedTask("pool-gone", "fake", "env-gone", false)
	w.pairedTask("lane-old", "fake", "", false)
	w.pairedTask("lane-elsewhere", "other", "", false)
	if err := state.Write(dir.Workspace("pool-dead")+".lock", nil); err != nil {
		t.Fatal(err)
	}
	environments := newSavedEnvironments(t,
		orca.Environment{ID: "env-released", Name: "pool-released"},
		orca.Environment{ID: "env-prepared", Name: "pool-prepared"},
		orca.Environment{ID: "env-gone", Name: "pool-gone"},
	)

	reaped, err := pool.reap(t.Context(), environments.client())
	if err != nil {
		t.Fatalf("reap = %v", err)
	}
	if !slices.Equal(reaped.Destroyed, []string{"pool-released"}) || !slices.Equal(reaped.Forgotten, []string{"pool-gone", "lane-old"}) || reaped.Locks != 1 {
		t.Errorf("reaped = %+v, want pool-released destroyed, pool-gone and lane-old forgotten, one lock removed", reaped)
	}
	if !slices.Equal(environments.removed, []string{"env-released", "env-gone"}) {
		t.Errorf("removed environments %q, want the released and the gone workspaces' only", environments.removed)
	}
	if _, err := w.provider.Get(t.Context(), "pool-released"); !errors.Is(err, providers.ErrNotFound) {
		t.Errorf("released machine = %v, want destroyed", err)
	}
	if _, err := w.provider.Get(t.Context(), "pool-prepared"); err != nil {
		t.Errorf("prepared machine = %v, want kept", err)
	}
	for _, name := range []string{"pool-released", "pool-gone", "lane-old"} {
		for _, path := range []string{dir.Pool(name), dir.Workspace(name), dir.Orca(name), dir.Orca(name) + ".lock", dir.OrcaKept(name)} {
			if recorded(path) {
				t.Errorf("%s stays after the reap", path)
			}
		}
	}
	for _, path := range []string{dir.Pool("pool-prepared"), dir.Workspace("pool-prepared"), dir.Orca("pool-prepared"), dir.OrcaKept("pool-prepared"), dir.Orca("lane-elsewhere")} {
		if !recorded(path) {
			t.Errorf("%s was removed, want it kept", path)
		}
	}
	if recorded(dir.Workspace("pool-dead") + ".lock") {
		t.Error("the orphaned workspace lock stays")
	}
}

func TestReapLeavesAWorkspaceALaunchHolds(t *testing.T) {
	w := newWarmPool(t)
	pool := openPool(w.session)
	w.spare(pool, "pool-held")
	w.settleMember(pool, "pool-held", "lane-a", memberReleased)
	unlock, err := state.Lock(w.session.Config.State().Orca("pool-held") + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	reaped, err := pool.reap(t.Context(), newSavedEnvironments(t).client())
	if err != nil || len(reaped.Destroyed) != 0 {
		t.Fatalf("reap = %+v, %v, want nothing destroyed", reaped, err)
	}
	if _, err := w.provider.Get(t.Context(), "pool-held"); err != nil {
		t.Errorf("held machine = %v, want kept", err)
	}
	if got := w.member("pool-held").State; got != memberReleased {
		t.Errorf("state = %s, want it still released for the next fill", got)
	}
}

func TestReleaseDestroysEveryWorkspaceTheLaneClaimed(t *testing.T) {
	w := newWarmPool(t)
	pool := openPool(w.session)
	dir := w.session.Config.State()
	w.spare(pool, "pool-a")
	w.spare(pool, "pool-b")
	w.spare(pool, "pool-other")
	w.settleMember(pool, "pool-a", "lane-a", memberPrepared)
	w.settleMember(pool, "pool-b", "lane-a", memberStopped)
	w.settleMember(pool, "pool-other", "lane-b", memberPrepared)
	w.pairedTask("pool-a", "fake", "env-a", false)
	environments := newSavedEnvironments(t, orca.Environment{ID: "env-a", Name: "pool-a"})

	released, err := releaseLane(t.Context(), w.session, environments.client(), "lane-a")
	if err != nil {
		t.Fatalf("release = %v", err)
	}
	if released.Lane != "lane-a" || !slices.Equal(released.Workspaces, []string{"pool-a", "pool-b"}) {
		t.Errorf("released = %+v, want pool-a and pool-b", released)
	}
	for _, name := range []string{"pool-a", "pool-b"} {
		if _, err := w.provider.Get(t.Context(), name); !errors.Is(err, providers.ErrNotFound) {
			t.Errorf("%s = %v, want destroyed", name, err)
		}
		if recorded(dir.Pool(name)) || recorded(dir.Workspace(name)) || recorded(dir.Orca(name)) {
			t.Errorf("records of %s stay after release", name)
		}
	}
	if !slices.Equal(environments.removed, []string{"env-a"}) {
		t.Errorf("removed environments %q, want env-a", environments.removed)
	}
	if got := w.member("pool-other").State; got != memberPrepared {
		t.Errorf("another lane's workspace = %s, want untouched", got)
	}
	if _, err := releaseLane(t.Context(), w.session, environments.client(), "pool-other"); err == nil {
		t.Error("release of a pool workspace's own name succeeded, want it refused")
	}
}

type listMisses struct {
	providers.Provider
	missing string
}

func (l listMisses) List(ctx context.Context, labels map[string]string) ([]providers.Machine, error) {
	machines, err := l.Provider.List(ctx, labels)
	return slices.DeleteFunc(machines, func(machine providers.Machine) bool { return machine.ID == l.missing }), err
}

func TestReapKeepsAWorkspaceTheListMissedButTheProviderStillHas(t *testing.T) {
	w := newWarmPool(t)
	w.spare(openPool(w.session), "pool-hidden")
	w.settleMember(openPool(w.session), "pool-hidden", "lane-a", memberPrepared)
	w.pairedTask("pool-hidden", "fake", "env-hidden", false)
	pool := openPool(w.over(listMisses{Provider: w.provider, missing: "pool-hidden"}))
	environments := newSavedEnvironments(t, orca.Environment{ID: "env-hidden", Name: "pool-hidden"})

	reaped, err := pool.reap(t.Context(), environments.client())
	if err != nil || len(reaped.Forgotten) != 0 || len(reaped.Destroyed) != 0 {
		t.Fatalf("reap = %+v, %v, want nothing reaped", reaped, err)
	}
	if _, err := w.provider.Get(t.Context(), "pool-hidden"); err != nil {
		t.Errorf("machine = %v, want kept", err)
	}
	dir := w.session.Config.State()
	for _, path := range []string{dir.Pool("pool-hidden"), dir.Workspace("pool-hidden"), dir.Orca("pool-hidden"), dir.OrcaKept("pool-hidden")} {
		if !recorded(path) {
			t.Errorf("%s was removed, want it kept", path)
		}
	}
	if len(environments.removed) != 0 {
		t.Errorf("removed environments %q, want none", environments.removed)
	}
}

func TestReapBoatMachinelessFailuresAndRefusals(t *testing.T) {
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

	type box struct {
		id       string
		name     string
		labels   map[string]string
		unlisted bool
	}
	boxes := []box{
		{id: "bx_named", name: "pool-named"},
		{id: "bx_labeled", name: "other-name", labels: map[string]string{workspace.LabelWorkspace: "pool-labeled"}, unlisted: true},
		{id: "bx_existing", name: "pool-existing", labels: map[string]string{workspace.LabelWorkspace: "pool-existing"}},
	}
	var deletes, getsByName atomic.Int32
	now := time.Date(2026, 12, 16, 23, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodDelete:
			deletes.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes":
			nameFilter := r.URL.Query().Get("name")
			labelFilter := r.URL.Query().Get("label")
			if nameFilter == "pool-ambiguous-503" {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "code": "unavailable", "message": "try again"})
				return
			}
			if nameFilter == "pool-ambiguous-page" {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "sandboxes": []any{}, "pageInfo": map[string]any{"hasMore": true, "nextCursor": ""}})
				return
			}
			if labelFilter == workspace.LabelWorkspace+"=pool-ambiguous-label" {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
				return
			}
			matched := make([]map[string]any, 0, len(boxes))
			for _, b := range boxes {
				if nameFilter == "" && labelFilter == "" && b.unlisted {
					continue
				}
				if nameFilter != "" && b.name != nameFilter {
					continue
				}
				if labelFilter != "" {
					k, v, _ := strings.Cut(labelFilter, "=")
					if b.labels[k] != v {
						continue
					}
				}
				matched = append(matched, map[string]any{"id": b.id, "name": b.name, "state": "ready", "labels": b.labels, "createdAt": now.Format(time.RFC3339)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "sandboxes": matched, "pageInfo": map[string]any{"hasMore": false, "nextCursor": ""}})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req["name"] {
			case "pool-refused":
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "code": "rate_limited", "window": "day", "limit": 924, "nextStartAt": now.Add(time.Hour).Format(time.RFC3339)})
			case "pool-500":
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "code": "internal", "message": "boom"})
			case "pool-allocated-429":
				_ = json.NewEncoder(w).Encode(map[string]any{"sandbox": map[string]any{"id": "bx_alloc", "name": "pool-allocated-429", "state": "init", "createdAt": now.Format(time.RFC3339)}})
			default:
				http.NotFound(w, r)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/bx_alloc":
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "code": "rate_limited", "window": "day", "nextStartAt": now.Add(time.Hour).Format(time.RFC3339)})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sandboxes/pool-"):
			getsByName.Add(1)
			w.WriteHeader(http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	provider, err := boat.New(boat.Config{TTL: boat.DefaultTTL, StateDir: filepath.Join(dir, "boat-state")})
	if err != nil {
		t.Fatal(err)
	}
	provider.Base = srv.URL
	provider.Client = srv.Client()
	provider.Token = func() (string, error) { return "boat_test", nil }
	provider.Now = func() time.Time { return now }

	var logs bytes.Buffer
	session, err := workspace.Open(cfg, provider, boat.Name, "lean", platform(provider.Traits()))
	if err != nil {
		t.Fatal(err)
	}
	session.Log = slog.New(slog.NewJSONHandler(&logs, nil))
	session.Stderr = io.Discard
	session.Token = func(context.Context) (string, error) { return workspacetest.Token, nil }
	pool := openPool(session)
	states := session.Config.State()

	nameSpares(t, "pool-refused")
	if _, err := pool.fill(t.Context()); err == nil {
		t.Fatal("fill on explicit 429 succeeded, want error")
	}
	if _, recErr := session.Recorded("pool-refused"); !errors.Is(recErr, workspace.ErrNotRecorded) {
		t.Fatalf("pool-refused Recorded = %v, want ErrNotRecorded", recErr)
	}
	if _, err := session.Create(t.Context(), "pool-500", workspace.Source{Ref: "main"}); err == nil {
		t.Fatal("Create on 500 succeeded, want error")
	}
	if rec, err := session.Recorded("pool-500"); err != nil || !rec.Unverified || rec.Machine != "" {
		t.Fatalf("pool-500 Recorded = %+v, %v; want unverified machine-less record kept on ambiguous 500", rec, err)
	}
	if _, err := session.Create(t.Context(), "pool-allocated-429", workspace.Source{Ref: "main"}); err == nil {
		t.Fatal("Create on waitReady 429 succeeded, want error")
	}
	if rec, err := session.Recorded("pool-allocated-429"); err != nil || !rec.Unverified || rec.Machine != "bx_alloc" {
		t.Fatalf("pool-allocated-429 Recorded = %+v, %v; want existing ID bx_alloc preserved", rec, err)
	}

	seed := func(name string, st memberState, lane, machine string) {
		t.Helper()
		m := &orcaMember{SchemaVersion: orcaPoolSchema, Name: name, Provider: boat.Name, Profile: "lean", Key: pool.key, State: st, Lane: lane, CreatedAt: now, UpdatedAt: now}
		if err := state.Save(states.Pool(name), m); err != nil {
			t.Fatal(err)
		}
		r := &workspace.Record{Name: name, Provider: boat.Name, Profile: "lean", Source: workspace.Source{Ref: "main"}, Machine: machine, Unverified: true, CreatedAt: now, UpdatedAt: now}
		if err := state.Save(states.Workspace(name), r); err != nil {
			t.Fatal(err)
		}
	}
	seed("pool-absent", memberFailed, "", "")
	seed("pool-named", memberFailed, "", "")
	seed("pool-labeled", memberFailed, "", "")
	seed("pool-ambiguous-503", memberFailed, "", "")
	seed("pool-ambiguous-page", memberFailed, "", "")
	seed("pool-ambiguous-label", memberFailed, "", "")
	seed("pool-existing", memberFailed, "", "bx_existing")
	seed("pool-provisioning", memberProvisioning, "", "")
	seed("pool-owned", memberFailed, "lane-a", "")
	seed("pool-orca-locked", memberFailed, "", "")
	seed("pool-ws-locked", memberFailed, "", "")
	seed("pool-has-task", memberFailed, "", "")
	if err := state.Save(states.Orca("pool-has-task"), &orcaTask{SchemaVersion: orcaTaskSchema, Workspace: "pool-has-task", Provider: boat.Name, Profile: "lean"}); err != nil {
		t.Fatal(err)
	}
	unlockOrca, err := state.Lock(states.Orca("pool-orca-locked") + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer unlockOrca()
	unlockWS, err := state.Lock(states.Workspace("pool-ws-locked") + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer unlockWS()

	reaped, err := pool.reap(t.Context(), newSavedEnvironments(t).client())
	if err != nil {
		t.Fatalf("reap = %v", err)
	}
	slices.Sort(reaped.Forgotten)
	if !slices.Equal(reaped.Forgotten, []string{"pool-absent", "pool-refused"}) || len(reaped.Destroyed) != 0 {
		t.Errorf("reaped = %+v, want Forgotten=[pool-absent pool-refused] and Destroyed=[]", reaped)
	}
	if deletes.Load() != 0 || getsByName.Load() != 0 {
		t.Errorf("deletes=%d getsByName=%d, want 0/0", deletes.Load(), getsByName.Load())
	}
	if strings.Contains(logs.String(), "whose cleanup failed") {
		t.Errorf("reap logged cleanup failure: %s", logs.String())
	}
	for _, gone := range []string{"pool-absent", "pool-refused"} {
		if recorded(states.Pool(gone)) || recorded(states.Workspace(gone)) {
			t.Errorf("%s records remain after authoritative absence", gone)
		}
	}
	for _, kept := range []string{
		"pool-named", "pool-labeled", "pool-ambiguous-503", "pool-ambiguous-page",
		"pool-ambiguous-label", "pool-existing", "pool-provisioning", "pool-owned",
		"pool-orca-locked", "pool-ws-locked", "pool-has-task",
	} {
		if !recorded(states.Pool(kept)) || !recorded(states.Workspace(kept)) {
			t.Errorf("%s records were removed, want kept", kept)
		}
	}
	for _, unadopted := range []string{"pool-named", "pool-labeled"} {
		if rec, err := session.Recorded(unadopted); err != nil || rec.Machine != "" || !rec.Unverified {
			t.Errorf("%s record = %+v, %v; want unadopted machine-less unverified record", unadopted, rec, err)
		}
	}
	if rec, err := session.Recorded("pool-existing"); err != nil || rec.Machine != "bx_existing" {
		t.Errorf("pool-existing record = %+v, %v; want existing ID preserved", rec, err)
	}
}
