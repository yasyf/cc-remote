package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/frontends/orca"
	"github.com/yasyf/cc-remote/internal/images"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/providertest"
	"github.com/yasyf/cc-remote/internal/providers/sprites"
	"github.com/yasyf/cc-remote/internal/state"
	"github.com/yasyf/cc-remote/internal/workspace"
	"github.com/yasyf/cc-remote/internal/workspace/workspacetest"
)

const spriteFails = "echo 'fatal: sk-leakedsecret answered by the synthetic provider' >&2\nexit 1\n"

type observing struct {
	*providertest.Fake
	paused *gate
	on     string
	err    error
}

type rejecting struct {
	*providertest.Fake
	name    string
	creates atomic.Int32
}

func (o *observing) Get(ctx context.Context, id string) (providers.Machine, error) {
	if id == o.on && o.paused != nil {
		o.paused.hold()
	}
	if id == o.on && o.err != nil {
		return providers.Machine{}, o.err
	}
	return o.Fake.Get(ctx, id)
}

func (r *rejecting) Create(ctx context.Context, spec providers.Spec) (providers.Machine, error) {
	if spec.Name != r.name {
		return r.Fake.Create(ctx, spec)
	}
	r.creates.Add(1)
	rejected := &providers.CommandError{Command: "sprite create -o test --skip-console " + spec.Name, Result: providers.Result{ExitCode: 1, Stderr: []byte("fatal: sk-leakedsecret rejected https://api.sprites.dev/v1/sprites?token=sk-leakedsecret")}}
	return providers.Machine{}, &sprites.CreateError{Step: sprites.StepCommand, Err: fmt.Errorf("sprite %s: whether the create allocated it is unknown: %w", spec.Name, rejected)}
}

func newWarmPool(t *testing.T, names ...string) *firstWorker {
	t.Helper()
	w := newFirstWorker(t, nil, false)
	lean := w.session.Config.Profiles["lean"]
	lean.Prepare = nil
	w.session.Config.Profiles["lean"] = lean
	w.session = w.over(w.provider)
	w.session.Token = func(context.Context) (string, error) { return workspacetest.Token, nil }
	w.session.Stderr = io.Discard
	if err := w.session.Poolable(); err != nil {
		t.Fatal(err)
	}
	nameSpares(t, names...)
	return w
}

func nameSpares(t *testing.T, names ...string) {
	t.Helper()
	next := &atomic.Int32{}
	original := spareName
	spareName = func() string {
		taken := int(next.Add(1))
		if taken > len(names) {
			t.Errorf("a fill made more spares than %q", names)
			return fmt.Sprintf("pool-extra-%d", taken)
		}
		return names[taken-1]
	}
	t.Cleanup(func() { spareName = original })
}

func (w *firstWorker) oneExecAtATime() {
	var running sync.Mutex
	handle := w.provider.Handle
	w.provider.Handle = func(id string, cmd []string, stdin []byte) providers.Result {
		running.Lock()
		defer running.Unlock()
		return handle(id, cmd, stdin)
	}
}

func standInFill(t *testing.T) *atomic.Int32 {
	t.Helper()
	starts := &atomic.Int32{}
	original := fillCommand
	fillCommand = func(string, string, string) (*exec.Cmd, error) {
		starts.Add(1)
		return exec.Command("true"), nil
	}
	t.Cleanup(func() { fillCommand = original })
	return starts
}

func moveOrigin(t *testing.T, cfg *config.Config) string {
	t.Helper()
	origin := strings.TrimPrefix(cfg.Repository, "file://")
	gitOutput(t, origin, "commit", "-q", "--allow-empty", "-m", "moved")
	return gitOutput(t, origin, "rev-parse", "HEAD")
}

func (w *firstWorker) over(provider providers.Provider) *workspace.Session {
	w.t.Helper()
	session, err := workspace.Open(w.session.Config, provider, "fake", "lean", w.platform)
	if err != nil {
		w.t.Fatal(err)
	}
	session.Log = slog.New(slog.DiscardHandler)
	return session
}

func (w *firstWorker) warm(ctx context.Context, session *workspace.Session, runner orca.Runner, out io.Writer, lane, ref string) error {
	launch := orcaLaunch{agent: firstAgent, warm: true, ref: ref}
	return launch.allocate(ctx, out, session, runner, orca.Runtime{Entry: "tools/orca/AppRun"}, lane, func(ctx context.Context, driver orcaDriver, task *orcaTask) error {
		return driver.publish(ctx, task, []byte("Read every line.\n"))
	})
}

func (w *firstWorker) spare(pool *orcaPool, name string) {
	w.t.Helper()
	if _, err := w.provider.Create(w.t.Context(), providers.Spec{Name: name, Labels: map[string]string{workspace.LabelWorkspace: name, workspace.LabelPool: pool.key}}); err != nil {
		w.t.Fatal(err)
	}
	record := &workspace.Record{Name: name, Provider: "fake", Profile: "lean", Source: workspace.Source{Ref: "main"}, Machine: name}
	if err := state.Save(w.session.Config.State().Workspace(name), record); err != nil {
		w.t.Fatal(err)
	}
	member := &orcaMember{SchemaVersion: orcaPoolSchema, Name: name, Provider: "fake", Profile: "lean", Key: pool.key, State: memberReady, CreatedAt: time.Now().UTC()}
	if err := pool.save(member); err != nil {
		w.t.Fatal(err)
	}
}

func (w *firstWorker) member(name string) *orcaMember {
	w.t.Helper()
	member, err := openPool(w.session).load(name)
	if err != nil || member == nil {
		w.t.Fatalf("pool record %s = %+v, %v", name, member, err)
	}
	return member
}

func (w *firstWorker) orderIdle(names ...string) {
	w.t.Helper()
	base := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)
	for i, name := range names {
		member := w.member(name)
		member.UpdatedAt = base.Add(time.Duration(len(names)-i) * time.Minute)
		if err := state.Save(w.session.Config.State().Pool(name), member); err != nil {
			w.t.Fatal(err)
		}
	}
}

func (w *firstWorker) allocation(out []byte) orcaAllocation {
	w.t.Helper()
	var allocation orcaAllocation
	if err := json.Unmarshal(out, &allocation); err != nil {
		w.t.Fatalf("allocation %s: %v", out, err)
	}
	if allocation.Task != nil && allocation.Task.Forward != nil {
		w.t.Cleanup(func() { _ = os.Remove(filepath.Dir(allocation.Task.Forward.Control)) })
	}
	if bytes.Contains(out, []byte("sk-test-key")) {
		w.t.Errorf("the key reached the allocation: %s", out)
	}
	return allocation
}

func TestWarmPrepareClaimsAnUnusedSpareRefreshedToTheMovedRef(t *testing.T) {
	w := newWarmPool(t, "pool-a")
	fills := standInFill(t)
	if fill, err := openPool(w.session).fill(t.Context()); err != nil || !slices.Equal(fill.Created, []string{"pool-a"}) || !slices.Equal(fill.Ready, []string{"pool-a"}) {
		t.Fatalf("fill = %+v, %v", fill, err)
	}
	if err := w.session.Suspend(t.Context(), "pool-a"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
	stale := gitOutput(t, w.root, "rev-parse", "HEAD")
	gitOutput(t, w.root, "config", "cc-remote.kept", "existing")
	moved := moveOrigin(t, w.session.Config)
	calls, scripts := len(w.provider.Calls()), len(w.local.Scripts("pool-a"))
	native, commands := w.nativeAs("pool-a")
	var out bytes.Buffer
	if err := w.warm(t.Context(), w.session, native, &out, "lane-a", ""); err != nil {
		t.Fatal(err)
	}
	allocation := w.allocation(out.Bytes())
	if allocation.SchemaVersion != 1 || allocation.Lane != "lane-a" || allocation.Workspace != "pool-a" || allocation.Allocation != allocationWarm || allocation.Ref != "main" || allocation.Head != moved || stale == moved {
		t.Errorf("allocation = %+v, want lane-a on pool-a at %s rather than %s", allocation, moved, stale)
	}
	home, err := filepath.EvalSymlinks(w.local.Home("pool-a"))
	if err != nil {
		t.Fatal(err)
	}
	brief := artifactOf(home+"/.cc-remote/orca/tasks/pool-a/brief.md", []byte("Read every line.\n"))
	task := allocation.Task
	if task == nil || task.Workspace != "pool-a" || task.Environment != "pool-a" || task.Machine != "pool-a" || task.BaseCommit != moved || !task.Prepared || task.Terminal != "term-1" || task.Brief == nil || *task.Brief != brief {
		t.Errorf("task = %+v, want pool-a prepared at %s with %+v", task, moved, brief)
	}
	if loaded, err := loadTask(w.session.Config.State(), "pool-a"); err != nil || loaded.BaseCommit != moved || !loaded.Prepared {
		t.Errorf("stored task = %+v, %v", loaded, err)
	}
	if found, err := state.Load(w.session.Config.State().Orca("lane-a"), &orcaTask{}); err != nil || found {
		t.Errorf("a task was recorded under the lane label: %t, %v", found, err)
	}
	if replenish := allocation.Replenish; replenish == nil || replenish.Target != 1 || replenish.PID == 0 || replenish.Failure != nil || fills.Load() != 1 {
		t.Errorf("replenish = %+v after %d fills, want one started", replenish, fills.Load())
	}
	if !slices.Equal(native.calls, commands) {
		t.Errorf("orca calls =\n%q\nwant\n%q", native.calls, commands)
	}
	for _, check := range []struct {
		args []string
		want string
	}{
		{[]string{"rev-parse", "HEAD"}, moved},
		{[]string{"rev-parse", "--is-shallow-repository"}, "true"},
		{[]string{"rev-list", "--count", "HEAD"}, "1"},
		{[]string{"status", "--porcelain", "--untracked-files=all"}, ""},
		{[]string{"config", "--get", "cc-remote.kept"}, "existing"},
	} {
		if got := gitOutput(t, w.root, check.args...); got != check.want {
			t.Errorf("git %v = %q, want %q", check.args, got, check.want)
		}
	}
	lifecycle := w.provider.Calls()[calls:]
	if !slices.Contains(lifecycle, "wake pool-a") || slices.ContainsFunc(lifecycle, func(call string) bool {
		return strings.HasPrefix(call, "create ") || strings.HasPrefix(call, "destroy ")
	}) {
		t.Errorf("provider calls = %q, want pool-a woken and nothing created or destroyed", lifecycle)
	}
	refreshed := w.local.Scripts("pool-a")[scripts:]
	if !slices.ContainsFunc(refreshed, func(script string) bool { return strings.Contains(script, "fetch --quiet --prune --depth 1 origin") }) {
		t.Errorf("no shallow fetch refreshed the checkout: %q", refreshed)
	}
	for _, script := range refreshed {
		if strings.Contains(script, "plugins.sh install") || strings.Contains(script, "plugins.sh publish") {
			t.Errorf("the claimed spare was provisioned again: %q", script)
		}
	}
	if keys, err := os.ReadFile(w.keys); err != nil || string(keys) != "read\n" {
		t.Errorf("key reads = %q, %v; want one", keys, err)
	}
	if member := w.member("pool-a"); member.State != memberPrepared || member.Lane != "lane-a" || member.Ref != "main" || member.Head != moved || member.Failure != nil || member.Reason != "" {
		t.Errorf("pool record = %+v", member)
	}
	stored, err := os.ReadFile(w.session.Config.State().Orca("pool-a"))
	if err != nil || bytes.Contains(stored, []byte("sk-test-key")) {
		t.Errorf("the key reached the task record: %s, %v", stored, err)
	}
	w.free("pool-a")
	w.free("lane-a")
}

func TestWarmPrepareCreatesTheLaneWorkspaceWhenThePoolIsEmpty(t *testing.T) {
	w := newWarmPool(t)
	fills := standInFill(t)
	t.Setenv("REMOTE_HOME", w.local.Home("lane-a"))
	native, commands := w.nativeAs("lane-a")
	var out bytes.Buffer
	if err := w.warm(t.Context(), w.session, native, &out, "lane-a", "feature"); err != nil {
		t.Fatal(err)
	}
	allocation := w.allocation(out.Bytes())
	head := gitOutput(t, w.root, "rev-parse", "HEAD")
	if allocation.Allocation != allocationCreated || allocation.Lane != "lane-a" || allocation.Workspace != "lane-a" || allocation.Ref != "feature" || allocation.Head != head {
		t.Errorf("allocation = %+v, want lane-a created at %s", allocation, head)
	}
	if task := allocation.Task; task == nil || task.Workspace != "lane-a" || !task.Prepared || task.BaseCommit != head {
		t.Errorf("task = %+v", task)
	}
	if branch := gitOutput(t, w.root, "rev-parse", "--abbrev-ref", "HEAD"); branch != "feature" {
		t.Errorf("checked out %q, want feature", branch)
	}
	creates := 0
	for _, call := range w.provider.Calls() {
		switch {
		case call == "create lane-a":
			creates++
		case strings.HasPrefix(call, "create "), strings.HasPrefix(call, "wake "):
			t.Errorf("an empty pool made %q", call)
		}
	}
	if creates != 1 || !slices.Equal(native.calls, commands) {
		t.Errorf("creates = %d, orca calls =\n%q\nwant one create and\n%q", creates, native.calls, commands)
	}
	if replenish := allocation.Replenish; replenish == nil || replenish.PID == 0 || fills.Load() != 1 {
		t.Errorf("replenish = %+v after %d fills, want one started for the empty pool", replenish, fills.Load())
	}
	if members, err := openPool(w.session).members(); err != nil || len(members) != 0 {
		t.Errorf("pool records = %+v, %v; the lane's own workspace is not a pool member", members, err)
	}
	w.free("lane-a")
	later := w.contender()
	w.refusedWithoutEffects(func(runner orca.Runner) error {
		return w.warm(t.Context(), later, runner, io.Discard, "lane-a", "")
	}, "lane-a already has an Orca task")
	if fills.Load() != 1 {
		t.Errorf("a refused request started a fill: %d", fills.Load())
	}
}

func TestALaneWhoseOwnWorkspaceStoppedRelaunchesOnAWarmSpare(t *testing.T) {
	w := newWarmPool(t, "pool-a")
	standInFill(t)
	t.Setenv("REMOTE_HOME", w.local.Home("lane-a"))
	created, _ := w.nativeAs("lane-a")
	if err := w.warm(t.Context(), w.session, created, io.Discard, "lane-a", ""); err != nil {
		t.Fatal(err)
	}
	w.free("lane-a")
	w.refusedWithoutEffects(func(runner orca.Runner) error {
		return w.warm(t.Context(), w.contender(), runner, io.Discard, "lane-a", "")
	}, "lane-a already has an Orca task under "+string(w.session.Config.State())+" whose worker started; a lane gets one first worker until cc-remote orca stop lane-a stops it")

	dir := w.session.Config.State()
	task, err := loadTask(dir, "lane-a")
	if err != nil {
		t.Fatal(err)
	}
	task.Stopped = true
	if err := state.Save(dir.Orca("lane-a"), task); err != nil {
		t.Fatal(err)
	}
	w.refusedWithoutEffects(func(runner orca.Runner) error {
		return w.warm(t.Context(), w.contender(), runner, io.Discard, "lane-a", "")
	}, "lane lane-a's own workspace lane-a keeps its earlier Orca task, so with no warm workspace ready the relaunch cannot create one under the lane's name")

	pool := openPool(w.session)
	if fill, err := pool.fill(t.Context()); err != nil || !slices.Equal(fill.Created, []string{"pool-a"}) {
		t.Fatalf("fill = %+v, %v", fill, err)
	}
	t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
	native, commands := w.nativeAs("pool-a")
	var out bytes.Buffer
	if err := w.warm(t.Context(), w.session, native, &out, "lane-a", ""); err != nil {
		t.Fatalf("relaunch = %v, want lane-a prepared on pool-a after its own workspace stopped", err)
	}
	if allocation := w.allocation(out.Bytes()); allocation.Lane != "lane-a" || allocation.Workspace != "pool-a" || allocation.Allocation != allocationWarm || allocation.Task == nil || allocation.Task.Terminal != "term-1" {
		t.Errorf("allocation = %+v, want lane-a started on pool-a", allocation)
	}
	if !slices.Equal(native.calls, commands) {
		t.Errorf("orca calls =\n%q\nwant one worker's\n%q", native.calls, commands)
	}
	if workspace, err := pool.workspaceOf("lane-a"); err != nil || workspace != "pool-a" {
		t.Errorf("lane-a runs on %q, %v; want pool-a, not its stopped own workspace", workspace, err)
	}
	w.free("pool-a")
	w.free("lane-a")
}

func TestSimultaneousWarmClaimsTakeDistinctSpares(t *testing.T) {
	w := newWarmPool(t)
	pool := openPool(w.session)
	w.spare(pool, "pool-a")
	w.spare(pool, "pool-b")
	w.orderIdle("pool-a", "pool-b")
	observed := &observing{Fake: w.provider, paused: newGate(), on: "pool-a"}
	calls := len(w.provider.Calls())
	type claimed struct {
		member  *orcaMember
		release func()
		err     error
	}
	done := make(chan claimed, 1)
	first := openPool(w.over(observed))
	go func() {
		member, release, err := first.claim(t.Context(), "lane-a", "main")
		done <- claimed{member, release, err}
	}()
	select {
	case <-observed.paused.reached:
	case got := <-done:
		t.Fatalf("the first claim returned %+v, %v before it observed pool-a", got.member, got.err)
	}
	second, release, err := openPool(w.contender()).claim(t.Context(), "lane-b", "main")
	if err != nil || second == nil || second.Name != "pool-b" || second.Lane != "lane-b" || second.State != memberClaimed {
		t.Fatalf("second claim = %+v, %v; want pool-b while pool-a is under observation", second, err)
	}
	release()
	if third, _, err := openPool(w.contender()).claim(t.Context(), "lane-c", "main"); err != nil || third != nil {
		t.Errorf("third claim = %+v, %v; want none while pool-a is held and pool-b is claimed", third, err)
	}
	close(observed.paused.release)
	got := <-done
	if got.err != nil || got.member == nil || got.member.Name != "pool-a" || got.member.Lane != "lane-a" {
		t.Fatalf("first claim = %+v, %v; want pool-a", got.member, got.err)
	}
	got.release()
	for name, lane := range map[string]string{"pool-a": "lane-a", "pool-b": "lane-b"} {
		if member := w.member(name); member.State != memberClaimed || member.Lane != lane || member.Ref != "main" {
			t.Errorf("%s = %+v, want it claimed by %s", name, member, lane)
		}
	}
	if after := w.provider.Calls()[calls:]; len(after) != 0 {
		t.Errorf("the claims touched the spares: %q", after)
	}
	if _, err := os.Stat(w.keys); !os.IsNotExist(err) {
		t.Errorf("a claim read the key: %v", err)
	}
	if again, _, err := openPool(w.contender()).claim(t.Context(), "lane-d", "main"); err != nil || again != nil {
		t.Errorf("a claim after both were taken = %+v, %v", again, err)
	}
	w.free("pool-a")
	w.free("pool-b")
}

func TestWarmClaimSelectsNewestEligibleIdleSpareFirst(t *testing.T) {
	w := newWarmPool(t)
	pool := openPool(w.session)
	base := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)
	stamp := func(name string, createdOffset, idleOffset time.Duration, edit func(*orcaMember)) {
		w.spare(pool, name)
		member := w.member(name)
		member.CreatedAt = base.Add(createdOffset)
		member.UpdatedAt = base.Add(idleOffset)
		if edit != nil {
			edit(member)
		}
		if err := state.Save(w.session.Config.State().Pool(name), member); err != nil {
			t.Fatal(err)
		}
	}

	stamp("pool-a-oldest-idle", 2*time.Minute, 2*time.Minute, nil)
	stamp("pool-b-newer-created", 4*time.Minute, 4*time.Minute, nil)
	stamp("pool-c-newest-idle", 1*time.Minute, 6*time.Minute, nil)
	stamp("pool-d-bad-owner", 5*time.Minute, 7*time.Minute, nil)
	if err := w.provider.Destroy(t.Context(), "pool-d-bad-owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.provider.Create(t.Context(), providers.Spec{Name: "pool-d-bad-owner", Labels: map[string]string{workspace.LabelWorkspace: "pool-d-bad-owner"}}); err != nil {
		t.Fatal(err)
	}
	stamp("pool-e-missing", 5*time.Minute, 8*time.Minute, nil)
	if err := w.provider.Destroy(t.Context(), "pool-e-missing"); err != nil {
		t.Fatal(err)
	}
	stamp("pool-f-claimed", 5*time.Minute, 9*time.Minute, func(m *orcaMember) {
		m.State = memberClaimed
		m.Lane = "lane-existing"
	})
	stamp("pool-g-other-key", 5*time.Minute, 10*time.Minute, func(m *orcaMember) {
		m.Key = strings.Repeat("0", 64)
	})

	members, err := pool.members()
	if err != nil {
		t.Fatal(err)
	}
	listed := make([]string, len(members))
	for i, m := range members {
		listed[i] = m.Name
	}
	wantListed := []string{
		"pool-c-newest-idle",
		"pool-a-oldest-idle",
		"pool-b-newer-created",
		"pool-d-bad-owner",
		"pool-e-missing",
		"pool-f-claimed",
		"pool-g-other-key",
	}
	if !slices.Equal(listed, wantListed) {
		t.Fatalf("members() order = %q, want %q unchanged by claim order", listed, wantListed)
	}

	calls := len(w.provider.Calls())
	for i, want := range []string{"pool-c-newest-idle", "pool-b-newer-created", "pool-a-oldest-idle"} {
		lane := fmt.Sprintf("lane-%d", i+1)
		claimed, release, err := pool.claim(t.Context(), lane, "main")
		if err != nil || claimed == nil || claimed.Name != want || claimed.Lane != lane || claimed.State != memberClaimed {
			t.Fatalf("claim %d (%s) = %+v, %v; want %s claimed", i+1, lane, claimed, err, want)
		}
		release()
	}
	if none, release, err := pool.claim(t.Context(), "lane-4", "main"); err != nil || none != nil || release != nil {
		t.Fatalf("claim after all eligible spares taken = %+v, %v; want nil", none, err)
	}
	if got := w.member("pool-d-bad-owner"); got.State != memberRefused || !strings.Contains(got.Reason, "does not carry the ownership labels") {
		t.Errorf("pool-d-bad-owner = %+v, want refused for ownership", got)
	}
	if _, err := w.provider.Get(t.Context(), "pool-d-bad-owner"); err != nil {
		t.Errorf("pool-d-bad-owner lookup = %v, want foreign machine preserved", err)
	}
	if got := w.member("pool-e-missing"); got.State != memberRefused || !strings.Contains(got.Reason, "is gone") {
		t.Errorf("pool-e-missing = %+v, want refused for missing machine", got)
	}
	if got := w.member("pool-f-claimed"); got.State != memberClaimed || got.Lane != "lane-existing" {
		t.Errorf("pool-f-claimed = %+v, want still claimed by lane-existing", got)
	}
	if got := w.member("pool-g-other-key"); got.State != memberReady || got.Lane != "" {
		t.Errorf("pool-g-other-key = %+v, want left ready under its own key", got)
	}
	if after := w.provider.Calls()[calls:]; len(after) != 0 {
		t.Errorf("claims made unexpected provider calls: %q", after)
	}
	for _, name := range wantListed {
		w.free(name)
	}
}

func TestCompetingRequestsAreRefusedBeforeTheClaimedSpareIsTouched(t *testing.T) {
	w := newWarmPool(t, "pool-a")
	standInFill(t)
	if _, err := openPool(w.session).fill(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
	native, commands := w.nativeAs("pool-a")
	checking := newGate()
	w.paused = checking
	done := make(chan error, 1)
	var out bytes.Buffer
	go func() { done <- w.warm(t.Context(), w.session, native, &out, "lane-a", "") }()
	w.reach(checking, done)
	if member := w.member("pool-a"); member.State != memberClaimed || member.Lane != "lane-a" {
		t.Fatalf("pool-a = %+v before its first check, want it claimed", member)
	}
	w.refusedWithoutEffects(func(runner orca.Runner) error {
		return w.warm(t.Context(), w.contender(), runner, io.Discard, "lane-a", "")
	}, "another cc-remote command holds the Orca task for lane-a")
	w.refusedWithoutEffects(func(runner orca.Runner) error {
		return w.prepare(t.Context(), w.contender(), runner, io.Discard, "pool-a", true)
	}, "another cc-remote command holds the Orca task for pool-a")
	before := w.effects()
	if member, _, err := openPool(w.contender()).claim(t.Context(), "lane-b", "main"); err != nil || member != nil {
		t.Errorf("a claim for another lane = %+v, %v; want none", member, err)
	}
	if after := w.effects(); after != before {
		t.Errorf("a competing claim changed %+v into %+v", before, after)
	}
	if _, err := os.Stat(w.keys); !os.IsNotExist(err) {
		t.Errorf("the key was read before the claimed spare passed its checks: %v", err)
	}
	close(checking.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if allocation := w.allocation(out.Bytes()); allocation.Workspace != "pool-a" || allocation.Allocation != allocationWarm {
		t.Errorf("allocation = %+v", allocation)
	}
	if !slices.Equal(native.calls, commands) {
		t.Errorf("orca calls =\n%q\nwant one worker's\n%q", native.calls, commands)
	}
	if keys, err := os.ReadFile(w.keys); err != nil || string(keys) != "read\n" {
		t.Errorf("key reads = %q, %v; want only the claimant's", keys, err)
	}
	w.free("pool-a")
	w.free("lane-a")
}

func TestAFailedClaimIsDestroyedAndTheLaneTakesTheNextSpare(t *testing.T) {
	w := newWarmPool(t, "pool-a", "pool-b")
	w.oneExecAtATime()
	*w.session.Config.Orca.Pool.Ready = 2
	fills := standInFill(t)
	pool := openPool(w.session)
	if fill, err := pool.fill(t.Context()); err != nil || !slices.Equal(fill.Created, []string{"pool-a", "pool-b"}) {
		t.Fatalf("fill = %+v, %v", fill, err)
	}
	w.orderIdle("pool-a", "pool-b")
	handle := w.provider.Handle
	w.provider.Handle = func(id string, cmd []string, stdin []byte) providers.Result {
		if id == "pool-a" && strings.Contains(cmd[len(cmd)-1], "fetch --quiet --prune --depth 1 origin") {
			return providers.Result{ExitCode: 1, Stderr: []byte("fatal: sk-leakedsecret failed to connect\n")}
		}
		return handle(id, cmd, stdin)
	}
	t.Setenv("REMOTE_HOME", w.local.Home("pool-b"))
	calls := len(w.provider.Calls())
	native, commands := w.nativeAs("pool-b")
	var out bytes.Buffer
	if err := w.warm(t.Context(), w.session, native, &out, "lane-a", ""); err != nil {
		t.Fatal(err)
	}
	if allocation := w.allocation(out.Bytes()); allocation.Lane != "lane-a" || allocation.Workspace != "pool-b" || allocation.Allocation != allocationWarm || allocation.Task == nil || allocation.Task.Terminal != "term-1" {
		t.Errorf("allocation = %+v, want lane-a started on pool-b", allocation)
	}
	if !slices.Equal(native.calls, commands) {
		t.Errorf("orca calls =\n%q\nwant\n%q", native.calls, commands)
	}
	if member := w.member("pool-a"); member.State != memberStopped || member.Lane != "lane-a" || member.Failure == nil || member.Failure.Bytes == 0 || len(member.Failure.SHA256) != 64 {
		t.Errorf("pool-a = %+v, want it stopped for lane-a with its failure's metadata", member)
	}
	if machine, err := w.provider.Get(t.Context(), "pool-a"); !errors.Is(err, providers.ErrNotFound) {
		t.Errorf("pool-a's machine after its failed claim = %+v, %v; want it destroyed", machine, err)
	}
	if stored, err := os.ReadFile(w.session.Config.State().Pool("pool-a")); err != nil || bytes.Contains(stored, []byte("sk-leakedsecret")) || bytes.Contains(stored, []byte("failed to connect")) {
		t.Errorf("the pool record kept error text: %s, %v", stored, err)
	}
	if member := w.member("pool-b"); member.State != memberPrepared || member.Lane != "lane-a" {
		t.Errorf("pool-b = %+v, want it prepared for lane-a", member)
	}
	for _, call := range w.provider.Calls()[calls:] {
		if strings.HasPrefix(call, "create ") || strings.HasPrefix(call, "destroy ") && call != "destroy pool-a" {
			t.Errorf("the lane created a workspace, or destroyed one other than its failed claim, while a spare was ready: %q", call)
		}
	}
	if fills.Load() != 2 {
		t.Errorf("fills = %d, want one started after each claim", fills.Load())
	}
	w.free("pool-a")
	w.free("pool-b")
	w.free("lane-a")
	w.refusedWithoutEffects(func(runner orca.Runner) error {
		return w.warm(t.Context(), w.contender(), runner, io.Discard, "lane-a", "")
	}, "lane lane-a already claimed warm workspace pool-b, now prepared")
	w.refusedWithoutEffects(func(runner orca.Runner) error {
		return w.warm(t.Context(), w.contender(), runner, io.Discard, "pool-b", "")
	}, "pool-b already has an Orca task")
}

func TestAClaimWhoseKernelLoggedABlockDeviceErrorIsDestroyedAndTheLaneTakesTheNextSpare(t *testing.T) {
	w := newWarmPool(t, "pool-a", "pool-b")
	w.oneExecAtATime()
	*w.session.Config.Orca.Pool.Ready = 2
	standInFill(t)
	if fill, err := openPool(w.session).fill(t.Context()); err != nil || !slices.Equal(fill.Created, []string{"pool-a", "pool-b"}) {
		t.Fatalf("fill = %+v, %v", fill, err)
	}
	w.orderIdle("pool-a", "pool-b")
	handle := w.provider.Handle
	w.provider.Handle = func(id string, cmd []string, stdin []byte) providers.Result {
		if id == "pool-a" && cmd[len(cmd)-1] == blockDeviceErrors {
			return providers.Result{ExitCode: exitBlockDevice}
		}
		return handle(id, cmd, stdin)
	}
	t.Setenv("REMOTE_HOME", w.local.Home("pool-b"))
	native, _ := w.nativeAs("pool-b")
	var out bytes.Buffer
	if err := w.warm(t.Context(), w.session, native, &out, "lane-a", ""); err != nil {
		t.Fatal(err)
	}
	if allocation := w.allocation(out.Bytes()); allocation.Workspace != "pool-b" || allocation.Allocation != allocationWarm {
		t.Errorf("allocation = %+v, want lane-a started on pool-b", allocation)
	}
	if member := w.member("pool-a"); member.State != memberStopped || member.Lane != "lane-a" || member.Failure == nil || member.Failure.Bytes == 0 {
		t.Errorf("pool-a = %+v, want it stopped for lane-a with its failure's metadata", member)
	}
	if machine, err := w.provider.Get(t.Context(), "pool-a"); !errors.Is(err, providers.ErrNotFound) {
		t.Errorf("pool-a's machine = %+v, %v; want it destroyed", machine, err)
	}
	w.free("pool-a")
	w.free("pool-b")
	w.free("lane-a")
}

func TestAFailedClaimWhereAnAgentRunsStaysRunning(t *testing.T) {
	w := newWarmPool(t, "pool-a", "pool-b")
	w.oneExecAtATime()
	*w.session.Config.Orca.Pool.Ready = 2
	standInFill(t)
	if fill, err := openPool(w.session).fill(t.Context()); err != nil || !slices.Equal(fill.Created, []string{"pool-a", "pool-b"}) {
		t.Fatalf("fill = %+v, %v", fill, err)
	}
	w.orderIdle("pool-a", "pool-b")
	handle := w.provider.Handle
	w.provider.Handle = func(id string, cmd []string, stdin []byte) providers.Result {
		if id == "pool-a" && cmd[len(cmd)-1] == agentProcesses {
			return providers.Result{ExitCode: exitAgentRunning}
		}
		return handle(id, cmd, stdin)
	}
	t.Setenv("REMOTE_HOME", w.local.Home("pool-b"))
	calls := len(w.provider.Calls())
	native, commands := w.nativeAs("pool-b")
	pairing := taskOrcaRunner(func(ctx context.Context, args ...string) ([]byte, error) {
		if strings.Join(args, " ") == "environment add --name pool-a --pairing-code orca://pair?code=private --json" {
			return nil, errors.New("pool-a's runtime never paired")
		}
		return native.Run(ctx, args...)
	})
	var out bytes.Buffer
	if err := w.warm(t.Context(), w.session, pairing, &out, "lane-a", ""); err != nil {
		t.Fatal(err)
	}
	if allocation := w.allocation(out.Bytes()); allocation.Workspace != "pool-b" || allocation.Task == nil || allocation.Task.Terminal != "term-1" {
		t.Errorf("allocation = %+v, want lane-a started on pool-b", allocation)
	}
	if !slices.Equal(native.calls, commands) {
		t.Errorf("orca calls =\n%q\nwant pool-a's environment kept and\n%q", native.calls, commands)
	}
	if member := w.member("pool-a"); member.State != memberFailed || member.Lane != "lane-a" {
		t.Errorf("pool-a = %+v, want it left failed for lane-a", member)
	}
	if machine, err := w.provider.Get(t.Context(), "pool-a"); err != nil || machine.State != providers.StateRunning {
		t.Errorf("pool-a's machine = %+v, %v; want it left running while an agent runs there", machine, err)
	}
	for _, call := range w.provider.Calls()[calls:] {
		if call == "suspend pool-a" || strings.HasPrefix(call, "destroy ") {
			t.Errorf("a machine with a running agent was stopped: %q", call)
		}
	}
	w.free("pool-a")
	w.free("pool-b")
	w.free("lane-a")
}

func TestTheAgentCheckRefusesOnlyARunningAgent(t *testing.T) {
	tests := []struct {
		name string
		ps   string
		want int
	}{
		{"daemons beside the runtime", "printf 'tini\\norca-ide\\ncodex-ask\\ncapt-hookd\\nsshd-session\\n'", 0},
		{"a Codex worker", "printf 'orca-ide\\ncodex\\n'", exitAgentRunning},
		{"a Claude worker", "printf 'claude\\n'", exitAgentRunning},
		{"no process table", "exit 1", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "ps"), []byte("#!/bin/sh\n"+tt.ps+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			run := exec.Command("/bin/sh", "-c", agentProcesses)
			run.Env = []string{"PATH=" + bin}
			err := run.Run()
			var exit *exec.ExitError
			switch {
			case tt.want == 0 && err != nil:
				t.Fatalf("check = %v, want no agent found", err)
			case tt.want != 0 && (!errors.As(err, &exit) || exit.ExitCode() != tt.want):
				t.Fatalf("check = %v, want exit %d", err, tt.want)
			}
		})
	}
}

func TestTheBlockDeviceCheckRefusesOnlyAnErrorOnAnNbdDevice(t *testing.T) {
	tests := []struct {
		name  string
		dmesg string
		want  int
	}{
		{"a healthy boot", `printf '<3>[    0.267400] PCI: Fatal: No config space access function found\n<6>[    7.142340] nbd0: detected capacity change from 0 to 209715200\n'`, 0},
		{"a send the device stopped reading", `printf '<6>[    7.142340] nbd0: detected capacity change from 0 to 209715200\n<3>[ 4021.501223] block nbd0: Send data failed (result -11)\n'`, exitBlockDevice},
		{"a device that closed its socket", `printf '<3>[ 4140.022871] block nbd0: Send disconnect failed -32\n'`, exitBlockDevice},
		{"no kernel log", "exit 1", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "dmesg"), []byte("#!/bin/sh\n"+tt.dmesg+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			run := exec.Command("/bin/sh", "-c", blockDeviceErrors)
			run.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
			err := run.Run()
			var exit *exec.ExitError
			switch {
			case tt.want == 0 && err != nil:
				t.Fatalf("check = %v, want no block device error found", err)
			case tt.want != 0 && (!errors.As(err, &exit) || exit.ExitCode() != tt.want):
				t.Fatalf("check = %v, want exit %d", err, tt.want)
			}
		})
	}
}

type unanswering struct {
	*providertest.Fake
	on string
}

func (u *unanswering) Exec(ctx context.Context, id string, cmd []string, stdin io.Reader) (providers.Result, error) {
	if id != u.on {
		return u.Fake.Exec(ctx, id, cmd, stdin)
	}
	<-ctx.Done()
	return providers.Result{}, fmt.Errorf("sprite: %w", ctx.Err())
}

func TestASpareThatDoesNotAnswerLosesTheLaneOnlyItsDeadline(t *testing.T) {
	waited := spareAnswersWithin
	spareAnswersWithin = 50 * time.Millisecond
	t.Cleanup(func() { spareAnswersWithin = waited })
	w := newWarmPool(t, "pool-a", "pool-b")
	w.oneExecAtATime()
	*w.session.Config.Orca.Pool.Ready = 2
	standInFill(t)
	if fill, err := openPool(w.session).fill(t.Context()); err != nil || !slices.Equal(fill.Created, []string{"pool-a", "pool-b"}) {
		t.Fatalf("fill = %+v, %v", fill, err)
	}
	w.orderIdle("pool-a", "pool-b")
	t.Setenv("REMOTE_HOME", w.local.Home("pool-b"))
	session := w.over(&unanswering{Fake: w.provider, on: "pool-a"})
	session.Token = w.session.Token
	session.Stderr = io.Discard
	if err := session.Poolable(); err != nil {
		t.Fatal(err)
	}
	native, _ := w.nativeAs("pool-b")
	var out bytes.Buffer
	if err := w.warm(t.Context(), session, native, &out, "lane-a", ""); err != nil {
		t.Fatal(err)
	}
	if allocation := w.allocation(out.Bytes()); allocation.Workspace != "pool-b" {
		t.Errorf("allocation = %+v, want the lane started on pool-b", allocation)
	}
	if member := w.member("pool-a"); member.State != memberFailed || member.Failure == nil || member.Failure.Class != classDeadline {
		t.Errorf("pool-a = %+v, want it failed on the deadline", member)
	}
	w.free("pool-a")
	w.free("pool-b")
	w.free("lane-a")
}

func TestAClaimedSpareWhoseCheckoutCannotBeReadIsNotTreatedAsClean(t *testing.T) {
	w := newWarmPool(t, "pool-a")
	standInFill(t)
	if _, err := openPool(w.session).fill(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.root, ".git", "index"), []byte("not an index"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
	calls, scripts := len(w.provider.Calls()), len(w.local.Scripts("pool-a"))
	runner := taskOrcaRunner(func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("the lane's own workspace reached the Orca CLI")
	})
	err := w.warm(t.Context(), w.session, runner, io.Discard, "lane-a", "")
	if err == nil || !strings.Contains(err.Error(), "check the unused checkout on pool-a exited 128: its remote output is withheld") {
		t.Fatalf("warm = %v, want the failed git status reported without its output", err)
	}
	lifecycle := w.provider.Calls()[calls:]
	if slices.Contains(lifecycle, "wake pool-a") || !slices.Contains(lifecycle, "create lane-a") {
		t.Errorf("provider calls = %q, want pool-a left asleep and the lane's own workspace created", lifecycle)
	}
	for _, script := range w.local.Scripts("pool-a")[scripts:] {
		if strings.Contains(script, "fetch --quiet") || strings.Contains(script, "checkout --quiet --force") {
			t.Errorf("the failed check went on to refresh the checkout: %q", script)
		}
	}
	if _, err := os.Lstat(w.session.Config.State().Orca("pool-a")); !os.IsNotExist(err) {
		t.Errorf("the failed check left Orca task state for pool-a: %v", err)
	}
	if member := w.member("pool-a"); member.State != memberFailed || member.Lane != "lane-a" || member.Failure == nil {
		t.Errorf("pool-a = %+v, want it failed for lane-a", member)
	}
	if slices.Contains(lifecycle, "suspend pool-a") {
		t.Errorf("provider calls = %q, want a spare its claim never confirmed unused left as it is", lifecycle)
	}
	w.free("pool-a")
	w.free("lane-a")
}

func TestAClaimBindsTheSparesHomeOnItsLocalDiskBeforeItChecksTheCheckout(t *testing.T) {
	w := newWarmPool(t, "pool-a")
	standInFill(t)
	if _, err := openPool(w.session).fill(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.provider.Facts.LocalDisk = "/fast"
	t.Setenv("REMOTE_HOME", w.local.Home("pool-a"))
	from := len(w.local.Scripts("pool-a"))
	runner := taskOrcaRunner(func(context.Context, ...string) ([]byte, error) {
		return nil, errors.New("stop after the claim")
	})
	_ = w.warm(t.Context(), w.session, runner, io.Discard, "lane-a", "")
	binds, checks := -1, -1
	for i, script := range w.local.Scripts("pool-a")[from:] {
		switch {
		case binds < 0 && strings.Contains(script, images.LocalDiskService):
			binds = i
		case checks < 0 && strings.Contains(script, "rev-parse --show-toplevel"):
			checks = i
		}
	}
	if binds < 0 || checks < 0 || binds > checks {
		t.Errorf("the home was bound at script %d and the checkout checked at %d, want the bind first: %q", binds, checks, w.local.Scripts("pool-a")[from:])
	}
	w.free("pool-a")
	w.free("lane-a")
}

func TestThePublicFillWithholdsAnUnansweredLookupOfAReadySpare(t *testing.T) {
	dir := t.TempDir()
	path, calls := spritesConfig(t, dir, spriteFails)
	session, err := (&selection{config: path}).open()
	if err != nil {
		t.Fatal(err)
	}
	pool := openPool(session)
	record := &workspace.Record{Name: "pool-a", Provider: "sprites", Profile: "lean", Source: workspace.Source{Ref: "main"}, Machine: "pool-a"}
	if err := state.Save(session.Config.State().Workspace("pool-a"), record); err != nil {
		t.Fatal(err)
	}
	if err := pool.save(&orcaMember{SchemaVersion: orcaPoolSchema, Name: "pool-a", Provider: "sprites", Profile: "lean", Key: pool.key, State: memberReady, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	nameSpares(t)
	stdout, err := runPublicFill(t, path)
	if !strings.Contains(err.Error(), "the warm pool fill failed with exit 1 and HTTP status unknown") || !strings.Contains(err.Error(), "its text is withheld") {
		t.Fatalf("fill = %v, want the unanswered lookup reported as metadata", err)
	}
	var fill orcaFill
	if jsonErr := json.Unmarshal([]byte(stdout), &fill); jsonErr != nil || fill.Key != pool.key || len(fill.Created) != 0 || len(fill.Refused) != 0 {
		t.Errorf("fill output = %s, %v; want nothing created or refused", stdout, jsonErr)
	}
	invoked, readErr := os.ReadFile(calls)
	if readErr != nil || len(invoked) == 0 || strings.Trim(strings.ReplaceAll(string(invoked), "api\n", ""), "\n") != "" {
		t.Errorf("provider CLI calls = %q, %v; want only read-only api lookups", invoked, readErr)
	}
	if got, err := pool.load("pool-a"); err != nil || got.State != memberReady || got.Lane != "" || got.Reason != "" || got.Failure != nil {
		t.Errorf("pool-a = %+v, %v; want it left ready and unclaimed", got, err)
	}
	if members, err := pool.records(); err != nil || len(members) != 1 {
		t.Errorf("pool records = %+v, %v; want no new spare", members, err)
	}
	if _, err := os.Lstat(session.Config.State().Orca("pool-a")); !os.IsNotExist(err) {
		t.Errorf("the fill left Orca task state: %v", err)
	}
}

func TestWarmClaimRefusesUnverifiedOrIncompatibleSparesWithoutTouchingThem(t *testing.T) {
	record := func(w *firstWorker, edit func(*workspace.Record)) {
		w.t.Helper()
		loaded := &workspace.Record{}
		if _, err := state.Load(w.session.Config.State().Workspace("pool-a"), loaded); err != nil {
			w.t.Fatal(err)
		}
		edit(loaded)
		if err := state.Save(w.session.Config.State().Workspace("pool-a"), loaded); err != nil {
			w.t.Fatal(err)
		}
	}
	replace := func(w *firstWorker, labels map[string]string) {
		w.t.Helper()
		if err := w.provider.Destroy(w.t.Context(), "pool-a"); err != nil {
			w.t.Fatal(err)
		}
		if _, err := w.provider.Create(w.t.Context(), providers.Spec{Name: "pool-a", Labels: labels}); err != nil {
			w.t.Fatal(err)
		}
	}
	tests := []struct {
		name  string
		edit  func(*firstWorker, *orcaPool)
		state memberState
		want  string
	}{
		{"another compatibility key", func(w *firstWorker, pool *orcaPool) {
			member := w.member("pool-a")
			member.Key = strings.Repeat("0", 64)
			if err := pool.save(member); err != nil {
				w.t.Fatal(err)
			}
		}, memberReady, ""},
		{"a recorded Orca task", func(w *firstWorker, _ *orcaPool) {
			if err := state.Save(w.session.Config.State().Orca("pool-a"), &orcaTask{SchemaVersion: orcaTaskSchema, Workspace: "pool-a"}); err != nil {
				w.t.Fatal(err)
			}
		}, memberRefused, "an Orca task is already recorded"},
		{"no workspace record", func(w *firstWorker, _ *orcaPool) {
			if err := os.Remove(w.session.Config.State().Workspace("pool-a")); err != nil {
				w.t.Fatal(err)
			}
		}, memberRefused, "its workspace record is missing, unreadable, or another provider's or profile's"},
		{"an unverified create", func(w *firstWorker, _ *orcaPool) {
			record(w, func(r *workspace.Record) { r.Unverified = true })
		}, memberRefused, "never confirmed a machine"},
		{"a record of another name", func(w *firstWorker, _ *orcaPool) {
			record(w, func(r *workspace.Record) { r.Name = "pool-b" })
		}, memberRefused, "its workspace record names pool-b, not pool-a"},
		{"a record of another profile", func(w *firstWorker, _ *orcaPool) {
			record(w, func(r *workspace.Record) { r.Profile = "other" })
		}, memberRefused, "its workspace record is missing, unreadable, or another provider's or profile's"},
		{"a missing machine", func(w *firstWorker, _ *orcaPool) {
			if err := w.provider.Destroy(w.t.Context(), "pool-a"); err != nil {
				w.t.Fatal(err)
			}
		}, memberRefused, "fake machine pool-a is gone"},
		{"a same-name machine without the pool label", func(w *firstWorker, _ *orcaPool) {
			replace(w, map[string]string{workspace.LabelWorkspace: "pool-a"})
		}, memberRefused, "does not carry the ownership labels of warm workspace pool-a"},
		{"a machine of another pool", func(w *firstWorker, _ *orcaPool) {
			replace(w, map[string]string{workspace.LabelWorkspace: "pool-a", workspace.LabelPool: strings.Repeat("1", 64)})
		}, memberRefused, "does not carry the ownership labels of warm workspace pool-a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWarmPool(t)
			pool := openPool(w.session)
			w.spare(pool, "pool-a")
			tt.edit(w, pool)
			calls := len(w.provider.Calls())
			if member, release, err := pool.claim(t.Context(), "lane-a", "main"); err != nil || member != nil || release != nil {
				t.Fatalf("claim = %+v, %v; want no spare", member, err)
			}
			if got := w.member("pool-a"); got.State != tt.state || !strings.Contains(got.Reason, tt.want) || got.Lane != "" || got.Failure != nil {
				t.Errorf("pool-a = %+v, want %s with %q", got, tt.state, tt.want)
			}
			if after := w.provider.Calls()[calls:]; len(after) != 0 {
				t.Errorf("the refused spare was touched: %q", after)
			}
			if _, err := os.Stat(w.keys); !os.IsNotExist(err) {
				t.Errorf("a refusal read the key: %v", err)
			}
			if _, err := os.Lstat(w.session.Config.State().Orca("pool-b")); !os.IsNotExist(err) {
				t.Errorf("a refusal wrote Orca task state under another name: %v", err)
			}
			w.free("pool-a")
			if again, _, err := pool.claim(t.Context(), "lane-b", "main"); err != nil || again != nil {
				t.Errorf("a later claim = %+v, %v; want the refused spare kept out", again, err)
			}
		})
	}
}

func TestALaneStopsAfterTwoFailedClaimsAndItsRelaunchPreparesTheNextSpare(t *testing.T) {
	w := newWarmPool(t, "pool-a", "pool-b", "pool-c")
	w.oneExecAtATime()
	*w.session.Config.Orca.Pool.Ready = 3
	standInFill(t)
	pool := openPool(w.session)
	if fill, err := pool.fill(t.Context()); err != nil || !slices.Equal(fill.Created, []string{"pool-a", "pool-b", "pool-c"}) {
		t.Fatalf("fill = %+v, %v", fill, err)
	}
	w.orderIdle("pool-a", "pool-b", "pool-c")
	handle := w.provider.Handle
	w.provider.Handle = func(id string, cmd []string, stdin []byte) providers.Result {
		if strings.Contains(cmd[len(cmd)-1], "fetch --quiet --prune --depth 1 origin") {
			return providers.Result{ExitCode: 1, Stderr: []byte("fatal: failed to connect\n")}
		}
		return handle(id, cmd, stdin)
	}
	calls := len(w.provider.Calls())
	native, commands := w.nativeAs("pool-c")
	err := w.warm(t.Context(), w.session, native, io.Discard, "lane-a", "")
	if err == nil || !strings.Contains(err.Error(), "warm workspace pool-a") || !strings.Contains(err.Error(), "warm workspace pool-b") {
		t.Fatalf("err = %v, want both failed claims", err)
	}
	for _, name := range []string{"pool-a", "pool-b"} {
		if member := w.member(name); member.State != memberStopped || member.Lane != "lane-a" || member.Failure == nil {
			t.Errorf("%s = %+v, want it stopped for lane-a with its failure", name, member)
		}
		if machine, err := w.provider.Get(t.Context(), name); !errors.Is(err, providers.ErrNotFound) {
			t.Errorf("%s's machine = %+v, %v; want it destroyed", name, machine, err)
		}
	}
	if member := w.member("pool-c"); member.State != memberReady || member.Lane != "" {
		t.Errorf("pool-c = %+v, want a third spare left ready", member)
	}
	for _, call := range w.provider.Calls()[calls:] {
		if strings.HasPrefix(call, "create ") {
			t.Errorf("the lane created a workspace after its second failed try: %q", call)
		}
	}
	w.provider.Handle = handle
	t.Setenv("REMOTE_HOME", w.local.Home("pool-c"))
	var out bytes.Buffer
	if err := w.warm(t.Context(), w.session, native, &out, "lane-a", ""); err != nil {
		t.Fatalf("relaunch = %v, want lane-a prepared past the claims whose workers never started", err)
	}
	if allocation := w.allocation(out.Bytes()); allocation.Lane != "lane-a" || allocation.Workspace != "pool-c" || allocation.Allocation != allocationWarm || allocation.Task == nil || allocation.Task.Terminal != "term-1" {
		t.Errorf("allocation = %+v, want lane-a started on pool-c", allocation)
	}
	if !slices.Equal(native.calls, commands) {
		t.Errorf("orca calls =\n%q\nwant one worker's\n%q", native.calls, commands)
	}
	if member := w.member("pool-c"); member.State != memberPrepared || member.Lane != "lane-a" {
		t.Errorf("pool-c = %+v, want it prepared for lane-a", member)
	}
	w.free("pool-a")
	w.free("pool-b")
	w.free("pool-c")
	w.free("lane-a")
	w.refusedWithoutEffects(func(runner orca.Runner) error {
		return w.warm(t.Context(), w.contender(), runner, io.Discard, "lane-a", "")
	}, "lane lane-a already claimed warm workspace pool-c, now prepared")
}

func TestWarmClaimFailsWithoutClaimingWhenTheProviderCannotAnswer(t *testing.T) {
	w := newWarmPool(t)
	pool := openPool(w.session)
	w.spare(pool, "pool-a")
	session := w.over(&observing{Fake: w.provider, on: "pool-a", err: errors.New("sprites api answered 502")})
	member, _, err := openPool(session).claim(t.Context(), "lane-a", "main")
	if err == nil || member != nil || !strings.Contains(err.Error(), "observe warm workspace pool-a before claiming it: sprites api answered 502") {
		t.Fatalf("claim = %+v, %v", member, err)
	}
	if got := w.member("pool-a"); got.State != memberReady || got.Lane != "" || got.Reason != "" || got.Failure != nil {
		t.Errorf("pool-a = %+v, want it still unclaimed", got)
	}
	w.free("pool-a")
}

func TestAClaimPassesASpareTheProviderCannotAnswerForAndTakesTheNext(t *testing.T) {
	w := newWarmPool(t)
	pool := openPool(w.session)
	w.spare(pool, "pool-a")
	w.spare(pool, "pool-b")
	w.orderIdle("pool-a", "pool-b")
	session := w.over(&observing{Fake: w.provider, on: "pool-a", err: &sprites.StatusError{Status: 503}})
	member, release, err := openPool(session).claim(t.Context(), "lane-a", "main")
	if err != nil || member == nil || member.Name != "pool-b" || member.Lane != "lane-a" {
		t.Fatalf("claim = %+v, %v; want pool-b past the unanswered pool-a", member, err)
	}
	release()
	if got := w.member("pool-a"); got.State != memberReady || got.Lane != "" || got.Reason != "" {
		t.Errorf("pool-a = %+v, want it left ready for a later claim", got)
	}
	if member, _, err := openPool(session).claim(t.Context(), "lane-b", "main"); err == nil || member != nil || !strings.Contains(err.Error(), "observe warm workspace pool-a before claiming it") {
		t.Errorf("claim with only the unanswered spare left = %+v, %v; want it to fail naming pool-a", member, err)
	}
	if got := w.member("pool-a"); got.State != memberReady || got.Lane != "" {
		t.Errorf("pool-a = %+v, want it still ready after the failed claim", got)
	}
	w.free("pool-a")
	w.free("pool-b")
}

func TestWarmPoolNeverOffersAClaimedFinishedFailedOrUnfinishedSpareAgain(t *testing.T) {
	w := newWarmPool(t, "pool-new")
	pool := openPool(w.session)
	states := map[string]memberState{
		"pool-claimed":      memberClaimed,
		"pool-prepared":     memberPrepared,
		"pool-failed":       memberFailed,
		"pool-abandoned":    memberAbandoned,
		"pool-refused":      memberRefused,
		"pool-provisioning": memberProvisioning,
	}
	for name, kept := range states {
		w.spare(pool, name)
		member := w.member(name)
		member.State = kept
		if kept == memberClaimed {
			member.Lane = "lane-gone"
		}
		if err := pool.save(member); err != nil {
			t.Fatal(err)
		}
	}
	calls := len(w.provider.Calls())
	if member, _, err := pool.claim(t.Context(), "lane-a", "main"); err != nil || member != nil {
		t.Fatalf("claim = %+v, %v; want none of the used spares", member, err)
	}
	fill, err := pool.fill(t.Context())
	if err != nil || !slices.Equal(fill.Created, []string{"pool-new"}) || !slices.Equal(fill.Ready, []string{"pool-new"}) || !slices.Equal(fill.Abandoned, []string{"pool-provisioning"}) {
		t.Fatalf("fill = %+v, %v; want one new spare beside the abandoned one", fill, err)
	}
	for name, kept := range states {
		want := kept
		if kept == memberProvisioning {
			want = memberAbandoned
		}
		if got := w.member(name); got.State != want {
			t.Errorf("%s = %s, want %s", name, got.State, want)
		}
	}
	for _, call := range w.provider.Calls()[calls:] {
		if call != "create pool-new" && !strings.HasPrefix(call, "exec pool-new ") {
			t.Errorf("the claim or fill touched a used spare: %q", call)
		}
	}
	if err := w.provider.Destroy(t.Context(), "pool-claimed"); err != nil {
		t.Fatal(err)
	}
	if got := w.member("pool-claimed"); got.State != memberClaimed || got.Lane != "lane-gone" {
		t.Errorf("pool-claimed = %+v, want its claim kept without an observation", got)
	}
}

func TestWarmFillCreatesAgentFreeSparesWithoutAModelRuntimeOrKey(t *testing.T) {
	w := newWarmPool(t, "pool-a")
	pool := openPool(w.session)
	fill, err := pool.fill(t.Context())
	if err != nil || fill.Key != pool.key || fill.Target != 1 || !slices.Equal(fill.Created, []string{"pool-a"}) {
		t.Fatalf("fill = %+v, %v", fill, err)
	}
	member := w.member("pool-a")
	if member.State != memberReady || member.Key != pool.key || member.Provider != "fake" || member.Profile != "lean" || member.Lane != "" {
		t.Errorf("pool record = %+v", member)
	}
	machine, err := w.provider.Get(t.Context(), "pool-a")
	if err != nil || machine.Labels[workspace.LabelWorkspace] != "pool-a" || machine.Labels[workspace.LabelPool] != pool.key {
		t.Errorf("machine = %+v, %v; want the workspace and pool labels", machine, err)
	}
	if _, err := w.session.Recorded("pool-a"); err != nil {
		t.Errorf("the spare has no workspace record: %v", err)
	}
	if _, err := os.Stat(w.keys); !os.IsNotExist(err) {
		t.Errorf("a fill read the key: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(w.session.Config.State().Orca("x"))); !os.IsNotExist(err) && (err != nil || len(entries) != 1 || entries[0].Name() != "pool-a.json.lock" || !entries[0].Type().IsRegular()) {
		t.Errorf("a fill wrote Orca task state: %v, %v", entries, err)
	}
	if _, err := os.Lstat(filepath.Join(w.local.Home("pool-a"), ".cc-remote", "orca")); !os.IsNotExist(err) {
		t.Errorf("a fill left Orca runtime state on the spare: %v", err)
	}
	for _, script := range w.local.Scripts("pool-a") {
		if serveCommand.MatchString(script) || strings.Contains(script, "mkfifo") {
			t.Errorf("a fill started a runtime or a key pipe: %q", script)
		}
	}
	if got := sshCalls(t); len(got) != 0 {
		t.Errorf("ssh calls = %q", got)
	}
	again, err := pool.fill(t.Context())
	if err != nil || len(again.Created) != 0 || !slices.Equal(again.Ready, []string{"pool-a"}) {
		t.Errorf("second fill = %+v, %v; want the ready spare counted", again, err)
	}
	creates := 0
	for _, call := range w.provider.Calls() {
		if strings.HasPrefix(call, "create ") {
			creates++
		}
	}
	if creates != 1 {
		t.Errorf("creates = %d, want 1", creates)
	}
}

func TestConcurrentWarmFillsStopAtTheReadyTarget(t *testing.T) {
	w := newWarmPool(t, "pool-a")
	creating := newGate()
	w.paused = creating
	first := make(chan error, 1)
	var filled *orcaFill
	go func() {
		var err error
		filled, err = openPool(w.session).fill(t.Context())
		first <- err
	}()
	w.reach(creating, first)
	refilled, err := openPool(w.contender()).fill(t.Context())
	if err != nil || len(refilled.Created) != 0 || len(refilled.Ready) != 0 || len(refilled.Abandoned) != 0 {
		t.Errorf("fill during a create = %+v, %v; want it to count pool-a's create and return at once", refilled, err)
	}
	close(creating.release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(filled.Created, []string{"pool-a"}) {
		t.Errorf("fill = %+v, want pool-a made", filled)
	}
	creates := 0
	for _, call := range w.provider.Calls() {
		if strings.HasPrefix(call, "create ") {
			creates++
		}
	}
	if creates != 1 {
		t.Errorf("creates = %d, want 1 for a target of 1", creates)
	}
}

func TestAClaimDuringAFillGetsItsOwnCreateWithoutWaiting(t *testing.T) {
	w := newWarmPool(t, "pool-b", "pool-c")
	w.oneExecAtATime()
	*w.session.Config.Orca.Pool.Ready = 2
	pool := openPool(w.session)
	w.spare(pool, "pool-a")
	creating := newGate()
	w.paused = creating
	first, second := make(chan error, 1), make(chan error, 1)
	var filled, refilled *orcaFill
	go func() {
		var err error
		filled, err = pool.fill(t.Context())
		first <- err
	}()
	w.reach(creating, first)
	claimed, release, err := openPool(w.contender()).claim(t.Context(), "lane-a", "main")
	if err != nil || claimed == nil || claimed.Name != "pool-a" {
		t.Fatalf("claim during the fill = %+v, %v; want pool-a without waiting for the create", claimed, err)
	}
	release()
	go func() {
		var err error
		refilled, err = openPool(w.contender()).fill(t.Context())
		second <- err
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		member, err := pool.load("pool-c")
		if err != nil {
			t.Fatal(err)
		}
		if member != nil && member.State == memberProvisioning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pool-c = %+v; want the second fill to start its create while pool-b's is still running", member)
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(creating.release)
	for _, done := range []chan error{first, second} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(filled.Created, []string{"pool-b"}) || !slices.Equal(refilled.Created, []string{"pool-c"}) {
		t.Errorf("fills = %+v and %+v, want pool-b from the first and pool-c from the fill the claim started", filled, refilled)
	}
	for name, want := range map[string]memberState{"pool-a": memberClaimed, "pool-b": memberReady, "pool-c": memberReady} {
		if got := w.member(name); got.State != want {
			t.Errorf("%s = %s, want %s", name, got.State, want)
		}
	}
	w.free("pool-a")
}

func TestTheDetachedFillGetsNoModelCredentials(t *testing.T) {
	keys := []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "CODEX_API_KEY", "OPENAI_API_KEY", "TYPESAFE_API_KEY"}
	if got := slices.Sorted(slices.Values(orca.CredentialEnv())); !slices.Equal(got, keys) {
		t.Fatalf("CredentialEnv = %q, want %q", got, keys)
	}
	environ := []string{"PATH=/usr/bin", "ANTHROPIC_API_KEY=sk-synthetic-a", "GH_TOKEN=synthetic-git", "OPENAI_API_KEY=sk-synthetic-b", "ORCA_TERMINAL_HANDLE=term-synthetic", "CLAUDE_CODE_OAUTH_TOKEN=synthetic-c", "ANTHROPIC_AUTH_TOKEN=synthetic-d", "CODEX_API_KEY=synthetic-e", "SPRITE_PROVIDER_PROBE=kept"}
	want := []string{"PATH=/usr/bin", "GH_TOKEN=synthetic-git", "ORCA_TERMINAL_HANDLE=term-synthetic", "SPRITE_PROVIDER_PROBE=kept"}
	if got := fillEnv(environ); !slices.Equal(got, want) {
		t.Errorf("fillEnv = %q, want %q", got, want)
	}
	if len(environ) != 9 || environ[1] != "ANTHROPIC_API_KEY=sk-synthetic-a" {
		t.Errorf("fillEnv changed its input: %q", environ)
	}
	if got := fillEnv(nil); got == nil || len(got) != 0 {
		t.Errorf("fillEnv(nil) = %#v, want an explicit empty environment", got)
	}
	for _, key := range keys {
		t.Setenv(key, "sk-synthetic-"+strings.ToLower(key))
	}
	t.Setenv("SPRITE_PROVIDER_PROBE", "synthetic-provider")
	session := &workspace.Session{Config: &config.Config{Path: "/config/cc-remote.yaml"}, Kind: "sprites", Profile: "lean", Log: slog.New(slog.DiscardHandler)}
	pool := &orcaPool{session: session, dir: state.Dir(t.TempDir()), key: strings.Repeat("a", 64), target: 1}
	marker := filepath.Join(t.TempDir(), "names")
	original := fillCommand
	t.Cleanup(func() { fillCommand = original })
	fillCommand = func(string, string, string) (*exec.Cmd, error) {
		probe := `for name in PATH SPRITE_PROVIDER_PROBE ` + strings.Join(keys, " ") + `; do if printenv "$name" > /dev/null; then echo "$name"; fi; done > "$0.tmp"; mv "$0.tmp" "$0"`
		return exec.Command("sh", "-c", probe, marker), nil
	}
	if replenish := pool.replenish(); replenish.PID == 0 || replenish.Failure != nil {
		t.Fatalf("replenish = %+v", replenish)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		listed, err := os.ReadFile(marker)
		if err == nil {
			if string(listed) != "PATH\nSPRITE_PROVIDER_PROBE\n" {
				t.Errorf("the fill saw %q set, want PATH and the provider probe without any model key", listed)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the fill never reported its environment: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestAFillCountsOnlySparesThatAreStillEligible(t *testing.T) {
	tests := []struct {
		name    string
		edit    func(*firstWorker) func()
		refused bool
	}{
		{"a machine that is gone", func(w *firstWorker) func() {
			if err := w.provider.Destroy(w.t.Context(), "pool-a"); err != nil {
				w.t.Fatal(err)
			}
			return func() {}
		}, true},
		{"a recorded Orca task", func(w *firstWorker) func() {
			if err := state.Save(w.session.Config.State().Orca("pool-a"), &orcaTask{SchemaVersion: orcaTaskSchema, Workspace: "pool-a"}); err != nil {
				w.t.Fatal(err)
			}
			return func() {}
		}, true},
		{"a spare another command holds", func(w *firstWorker) func() {
			unlock, held, err := state.TryLock(w.session.Config.State().Orca("pool-a") + ".lock")
			if err != nil || !held {
				w.t.Fatalf("hold pool-a: %t, %v", held, err)
			}
			return unlock
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWarmPool(t, "pool-new")
			pool := openPool(w.session)
			w.spare(pool, "pool-a")
			release := tt.edit(w)
			calls := len(w.provider.Calls())
			fill, err := pool.fill(t.Context())
			release()
			if err != nil || !slices.Equal(fill.Created, []string{"pool-new"}) || !slices.Equal(fill.Ready, []string{"pool-new"}) {
				t.Fatalf("fill = %+v, %v; want pool-a left uncounted and pool-new made", fill, err)
			}
			want, refused := memberReady, []string(nil)
			if tt.refused {
				want, refused = memberRefused, []string{"pool-a"}
			}
			if got := w.member("pool-a"); got.State != want || !slices.Equal(fill.Refused, refused) {
				t.Errorf("pool-a = %+v, refused %q; want %s", got, fill.Refused, want)
			}
			for _, call := range w.provider.Calls()[calls:] {
				if strings.Contains(call, "pool-a") {
					t.Errorf("the fill touched pool-a: %q", call)
				}
			}
		})
	}
}

func spritesConfig(t *testing.T, dir, script string) (path, calls string) {
	t.Helper()
	cli, calls := filepath.Join(dir, "sprite"), filepath.Join(dir, "calls")
	t.Setenv("SPRITE_CALLS", calls)
	if err := os.WriteFile(cli, []byte("#!/bin/sh\nprintf '%s\\n' \"$1\" >> \"$SPRITE_CALLS\"\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "inventory.yaml"), []byte(workspacetest.Inventory), 0o600); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(dir, "config.yaml")
	text := fmt.Sprintf("repository: https://github.com/example/app\nref: main\nprovider: sprites\nprofile: lean\nstate_dir: %s\nproviders:\n  sprites: { org: test, cli: %s }\nworkspace_dirs:\n  sprites: /home/sprite\nprofiles:\n  lean: {}\ninventory: ./inventory.yaml\nforwards:\n  - { label: web, env: WEB_PORT }\n", filepath.Join(dir, "state"), cli)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, calls
}

func runPublicFill(t *testing.T, path string) (string, error) {
	t.Helper()
	var logged bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(original)
	cmd := NewRootCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetArgs([]string{"orca", "pool", "fill", "--config", path})
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	err := cmd.ExecuteContext(t.Context())
	if err == nil {
		t.Fatal("the public fill succeeded against a failing provider")
	}
	for stream, text := range map[string]string{"error": err.Error(), "stdout": stdout.String(), "stderr": stderr.String(), "log": logged.String()} {
		for _, leaked := range []string{"sk-leakedsecret", "fatal", "synthetic provider"} {
			if strings.Contains(text, leaked) {
				t.Errorf("the public fill's %s carried %q: %s", stream, leaked, text)
			}
		}
	}
	return stdout.String(), err
}

func TestThePublicFillRecordsOnlyTheFailedStepAndMetadata(t *testing.T) {
	const absent = `printf '{"error":"sprite not found"}\n404'` + "\n"
	tests := []struct {
		name    string
		script  string
		want    string
		failure string
		machine string
		calls   string
	}{
		{
			"a lookup the CLI cannot make", spriteFails,
			"exit 1 and HTTP status unknown at create.preflight", `{"step":"create.preflight","class":"exit","exit":1,"httpStatus":null,"bytes":0,"sha256":""}`, "", "api\n",
		},
		{
			"a lookup the API refuses", `printf '{"error":"fatal: sk-leakedsecret answered by the synthetic provider"}\n503'` + "\n",
			"exit unknown and HTTP status 503 at create.preflight", `{"step":"create.preflight","class":"http","exit":null,"httpStatus":503,"bytes":0,"sha256":""}`, "", "api\n",
		},
		{
			"a create the CLI rejects", `if [ "$1" = create ]; then echo 'fatal: sk-leakedsecret answered by the synthetic provider' >&2; exit 1; fi` + "\n" + absent,
			"exit 1 and HTTP status unknown at create.command", `{"step":"create.command","class":"exit","exit":1,"httpStatus":null,"bytes":0,"sha256":""}`, "", "api\ncreate\napi\n",
		},
		{
			"a readback the API refuses", `if [ "$1" = create ]; then : > "$SPRITE_CALLS.created"; exit 0; fi` + "\n" + `if [ -e "$SPRITE_CALLS.created" ]; then printf '{"error":"fatal: sk-leakedsecret answered by the synthetic provider"}\n500'; exit 0; fi` + "\n" + absent,
			"exit unknown and HTTP status 500 at create.readback", `{"step":"create.readback","class":"http","exit":null,"httpStatus":500,"bytes":0,"sha256":""}`, "pool-a", "api\ncreate\napi\napi\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path, calls := spritesConfig(t, dir, tt.script)
			nameSpares(t, "pool-a")
			_, err := runPublicFill(t, path)
			if !strings.Contains(err.Error(), "create warm workspace pool-a failed with "+tt.want+";") {
				t.Fatalf("fill = %v, want the failed create reported as %q", err, tt.want)
			}
			states := state.Dir(filepath.Join(dir, "state"))
			member := &orcaMember{}
			if _, err := state.Load(states.Pool("pool-a"), member); err != nil || member.State != memberFailed || member.Failure == nil || member.Failure.Bytes == 0 || len(member.Failure.SHA256) != 64 {
				t.Fatalf("pool-a = %+v, %v; want it failed with error metadata", member, err)
			}
			member.Failure.Bytes, member.Failure.SHA256 = 0, ""
			if failure, err := json.Marshal(member.Failure); err != nil || string(failure) != tt.failure {
				t.Errorf("failure = %s, %v; want %s", failure, err, tt.failure)
			}
			record := &workspace.Record{}
			if _, err := state.Load(states.Workspace("pool-a"), record); err != nil || !record.Unverified || record.Machine != tt.machine {
				t.Errorf("workspace pool-a = %+v, %v; want its record kept unverified with machine %q", record, err, tt.machine)
			}
			for _, stored := range []string{states.Pool("pool-a"), states.Workspace("pool-a")} {
				raw, err := os.ReadFile(stored)
				if err != nil {
					t.Fatal(err)
				}
				for _, leaked := range []string{"sk-leakedsecret", "fatal", "synthetic provider", "sprite create"} {
					if bytes.Contains(raw, []byte(leaked)) {
						t.Errorf("%s kept %q: %s", stored, leaked, raw)
					}
				}
			}
			if invoked, err := os.ReadFile(calls); err != nil || string(invoked) != tt.calls {
				t.Errorf("provider CLI calls = %q, %v; want %q with no retry or destroy", invoked, err, tt.calls)
			}
		})
	}
}

func TestAFillKeepsItsReadySpareWhenAParallelCreateIsRejected(t *testing.T) {
	w := newWarmPool(t, "pool-a", "pool-b")
	w.oneExecAtATime()
	*w.session.Config.Orca.Pool.Ready = 2
	provider := &rejecting{Fake: w.provider, name: "pool-b"}
	session := w.over(provider)
	session.Token = w.session.Token
	session.Stderr = io.Discard
	pool := openPool(session)
	fill, err := pool.fill(t.Context())
	if err == nil || !strings.Contains(err.Error(), "create warm workspace pool-b failed with exit 1 and HTTP status unknown at create.command;") || strings.Contains(err.Error(), "sk-leakedsecret") || !slices.Equal(fill.Created, []string{"pool-a"}) {
		t.Fatalf("fill = %+v, %v; want pool-a made and pool-b's rejected create reported as metadata", fill, err)
	}
	if got := w.member("pool-a"); got.State != memberReady {
		t.Errorf("pool-a = %+v, want it kept ready", got)
	}
	failed := w.member("pool-b")
	if failed.State != memberFailed || failed.Failure == nil || failed.Failure.Step != string(sprites.StepCommand) || failed.Failure.Exit == nil || *failed.Failure.Exit != 1 || failed.Failure.HTTPStatus != nil {
		t.Errorf("pool-b = %+v, want it failed at the create command with exit 1", failed)
	}
	if stored, err := os.ReadFile(w.session.Config.State().Pool("pool-b")); err != nil || bytes.Contains(stored, []byte("sk-leakedsecret")) || bytes.Contains(stored, []byte("fatal")) || bytes.Contains(stored, []byte("sprites.dev")) {
		t.Errorf("the pool record kept provider output: %s, %v", stored, err)
	}
	record := &workspace.Record{}
	if _, err := state.Load(w.session.Config.State().Workspace("pool-b"), record); err != nil || !record.Unverified || record.Machine != "" {
		t.Errorf("workspace pool-b = %+v, %v; want its record kept unverified without a machine ID", record, err)
	}
	creates := 0
	for _, call := range w.provider.Calls() {
		if strings.HasPrefix(call, "create ") {
			creates++
		}
		if strings.HasPrefix(call, "destroy ") {
			t.Errorf("the fill destroyed a machine after the rejected create: %q", call)
		}
	}
	if creates != 1 || provider.creates.Load() != 1 {
		t.Errorf("creates = %d made and %d rejected, want one of each and no retry", creates, provider.creates.Load())
	}
}

func TestAFillDestroysASpareLeftReadyAnHourUnderAnOldPoolKey(t *testing.T) {
	w := newWarmPool(t)
	*w.session.Config.Orca.Pool.Ready = 0
	pool := openPool(w.session)
	for name, age := range map[string]time.Duration{"pool-old": 2 * time.Hour, "pool-fresh": 10 * time.Minute} {
		w.spare(pool, name)
		member := w.member(name)
		member.Key, member.UpdatedAt = strings.Repeat("0", 64), time.Now().UTC().Add(-age)
		if err := state.Save(w.session.Config.State().Pool(name), member); err != nil {
			t.Fatal(err)
		}
	}
	fill, err := pool.fill(t.Context())
	if err != nil || !slices.Equal(fill.Retired, []string{"pool-old"}) || len(fill.Created) != 0 {
		t.Fatalf("fill = %+v, %v; want only pool-old retired and nothing created", fill, err)
	}
	if _, err := w.provider.Get(t.Context(), "pool-old"); !errors.Is(err, providers.ErrNotFound) {
		t.Errorf("pool-old after the fill = %v, want its machine destroyed", err)
	}
	if member := w.member("pool-old"); member.State != memberRefused || !strings.Contains(member.Reason, "pool key no claim takes") {
		t.Errorf("pool-old = %+v, want it refused for its old key", member)
	}
	if machine, err := w.provider.Get(t.Context(), "pool-fresh"); err != nil || machine.State != providers.StateRunning {
		t.Errorf("pool-fresh = %+v, %v; want a spare readied an hour ago under the old key kept", machine, err)
	}
	if member := w.member("pool-fresh"); member.State != memberReady {
		t.Errorf("pool-fresh = %+v, want it still ready", member)
	}
}

func TestWarmFillRecordsAFailedCreateWithoutRetrying(t *testing.T) {
	w := newWarmPool(t, "pool-a")
	w.provider.Handle = func(id string, cmd []string, stdin []byte) providers.Result {
		if strings.Contains(cmd[len(cmd)-1], "clone --quiet") {
			return providers.Result{ExitCode: 1, Stderr: []byte("fatal: sk-leakedsecret could not read the origin\n")}
		}
		return w.handle(id, cmd, stdin)
	}
	pool := openPool(w.session)
	fill, err := pool.fill(t.Context())
	if err == nil || !strings.Contains(err.Error(), "create warm workspace pool-a failed with exit 1 and HTTP status unknown at checkout;") || strings.Contains(err.Error(), "sk-leakedsecret") || strings.Contains(err.Error(), "fatal") || len(fill.Created) != 0 || len(fill.Ready) != 0 {
		t.Fatalf("fill = %+v, %v; want the failed create reported as metadata", fill, err)
	}
	member := w.member("pool-a")
	if member.State != memberFailed || member.Failure == nil || member.Failure.Step != "checkout" || member.Failure.Class != classExit || member.Failure.Exit == nil || *member.Failure.Exit != 1 || member.Failure.Bytes == 0 || len(member.Failure.SHA256) != 64 {
		t.Errorf("pool-a = %+v with failure %+v, want it failed at the checkout with exit 1 and error metadata", member, member.Failure)
	}
	if stored, err := os.ReadFile(w.session.Config.State().Pool("pool-a")); err != nil || bytes.Contains(stored, []byte("sk-leakedsecret")) || bytes.Contains(stored, []byte("fatal")) {
		t.Errorf("the pool record kept remote output: %s, %v", stored, err)
	}
	if !slices.Contains(w.provider.Calls(), "destroy pool-a") {
		t.Errorf("provider calls = %q, want the failed create to remove its machine", w.provider.Calls())
	}
	if claimed, _, err := pool.claim(t.Context(), "lane-a", "main"); err != nil || claimed != nil {
		t.Errorf("claim = %+v, %v; want the failed spare kept out", claimed, err)
	}
}

func TestAFillCountsASpareThatAnotherFillReadiedAfterItsCensus(t *testing.T) {
	w := newWarmPool(t)
	*w.session.Config.Orca.Pool.Ready = 2
	pool := openPool(w.session)
	w.spare(pool, "pool-a")
	readied := &orcaMember{SchemaVersion: orcaPoolSchema, Name: "pool-b", Provider: "fake", Profile: "lean", Key: pool.key, State: memberProvisioning, CreatedAt: time.Now().UTC()}
	if err := pool.save(readied); err != nil {
		t.Fatal(err)
	}
	calls := len(w.provider.Calls())
	observed := &observing{Fake: w.provider, paused: newGate(), on: "pool-a"}
	done := make(chan error, 1)
	var fill *orcaFill
	go func() {
		var err error
		fill, err = openPool(w.over(observed)).fill(t.Context())
		done <- err
	}()
	select {
	case <-observed.paused.reached:
	case err := <-done:
		t.Fatalf("the fill returned %v before its census observed pool-a", err)
	}
	readied.State = memberReady
	if err := pool.save(readied); err != nil {
		t.Fatal(err)
	}
	close(observed.paused.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(fill.Created) != 0 || !slices.Equal(fill.Ready, []string{"pool-a", "pool-b"}) {
		t.Errorf("fill = %+v, want pool-b counted ready and nothing created past the target", fill)
	}
	for _, call := range w.provider.Calls()[calls:] {
		if strings.HasPrefix(call, "create ") {
			t.Errorf("the fill overshot the target with %q", call)
		}
	}
}

func TestReplenishStartsOneDetachedFillAndReturnsAtOnce(t *testing.T) {
	session := &workspace.Session{Config: &config.Config{Path: "/config/cc-remote.yaml"}, Kind: "sprites", Profile: "lean", Log: slog.New(slog.DiscardHandler)}
	pool := &orcaPool{session: session, dir: state.Dir(t.TempDir()), key: strings.Repeat("a", 64), target: 1}
	marker := filepath.Join(t.TempDir(), "fill")
	var argv []string
	original := fillCommand
	t.Cleanup(func() { fillCommand = original })
	fillCommand = func(config, provider, profile string) (*exec.Cmd, error) {
		argv = []string{config, provider, profile}
		return exec.Command("sh", "-c", `printf '%s %s\n' "$$" "$(ps -o pgid= -p $$ | tr -d ' ')" > "$0.tmp"; cat; echo "stdin closed" >> "$0.tmp"; echo "fill output"; echo "fill error" >&2; mv "$0.tmp" "$0"; sleep 3`, marker), nil
	}
	started := time.Now()
	replenish := pool.replenish()
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("replenish waited %s for its fill", elapsed)
	}
	if replenish.Target != 1 || replenish.PID == 0 || replenish.Failure != nil || !slices.Equal(argv, []string{"/config/cc-remote.yaml", "sprites", "lean"}) {
		t.Fatalf("replenish = %+v for %q", replenish, argv)
	}
	want := fmt.Sprintf("%d %d\nstdin closed\n", replenish.PID, replenish.PID)
	deadline := time.Now().Add(30 * time.Second)
	for {
		marked, err := os.ReadFile(marker)
		if err == nil && string(marked) == want {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fill marker = %q, %v; want %q from a session of its own reading the null device", marked, err, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if logged, err := os.ReadFile(pool.dir.PoolLog(pool.key)); err != nil || string(logged) != "fill output\nfill error\n" {
		t.Errorf("fill log = %q, %v; want the fill's stdout and stderr appended", logged, err)
	}
	fillCommand = func(string, string, string) (*exec.Cmd, error) {
		return nil, errors.New("no helper binary")
	}
	if failed := pool.replenish(); failed.PID != 0 || failed.Failure == nil || failed.Failure.Bytes != len("no helper binary") || failed.Failure.Exit != nil {
		t.Errorf("replenish = %+v, want the failed start reported as metadata", failed)
	}
	pool.target = 0
	fillCommand = func(string, string, string) (*exec.Cmd, error) {
		t.Error("a pool with no ready target started a fill")
		return nil, errors.New("unexpected")
	}
	if disabled := pool.replenish(); *disabled != (orcaReplenish{}) {
		t.Errorf("replenish = %+v, want nothing started", disabled)
	}
}

func TestFailureKeepsOnlyErrorMetadata(t *testing.T) {
	secret := providers.Result{ExitCode: 7, Stderr: []byte("sk-secret https://api.sprites.dev/v1/sprites?token=sk-secret {\"body\":1}")}
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"a command", fmt.Errorf("check: %w", &providers.CommandError{Command: "sh -c on pool-a", Result: secret}), `{"class":"exit","exit":7,"httpStatus":null,"bytes":0,"sha256":""}`},
		{"plain text", errors.New("sprites api answered 502: body"), `{"class":"other","exit":null,"httpStatus":null,"bytes":0,"sha256":""}`},
		{"a provisioning phase that exits", &workspace.PhaseError{Phase: "payload.mount", Err: fmt.Errorf("provision payload: %w", &providers.CommandError{Command: "sudo on pool-a", Result: secret})}, `{"step":"payload.mount","class":"exit","exit":7,"httpStatus":null,"bytes":0,"sha256":""}`},
		{"a phase the deadline ends", &workspace.PhaseError{Phase: "tools.install", Err: fmt.Errorf("install on pool-a with sk-secret: %w", context.DeadlineExceeded)}, `{"step":"tools.install","class":"deadline","exit":null,"httpStatus":null,"bytes":0,"sha256":""}`},
		{"a phase its caller cancels", &workspace.PhaseError{Phase: "checkout", Err: fmt.Errorf("clone on pool-a with sk-secret: %w", context.Canceled)}, `{"step":"checkout","class":"canceled","exit":null,"httpStatus":null,"bytes":0,"sha256":""}`},
		{"a rejected create", &sprites.CreateError{Step: sprites.StepCommand, Err: fmt.Errorf("sprite pool-a: whether the create allocated it is unknown: %w", &providers.CommandError{Command: "sprite create -o org --skip-console pool-a", Result: secret})}, `{"step":"create.command","class":"exit","exit":7,"httpStatus":null,"bytes":0,"sha256":""}`},
		{"a rejected create inside its phase", &workspace.PhaseError{Phase: "machine.create", Err: &sprites.CreateError{Step: sprites.StepPreflight, Err: &sprites.StatusError{Status: 503}}}, `{"step":"create.preflight","class":"http","exit":null,"httpStatus":503,"bytes":0,"sha256":""}`},
		{"a refused readback", fmt.Errorf("create pool-a: %w", &sprites.CreateError{Step: sprites.StepReadback, Err: fmt.Errorf("%w for pool-a: %s", &sprites.StatusError{Status: 502}, secret.Stderr)}), `{"step":"create.readback","class":"http","exit":null,"httpStatus":502,"bytes":0,"sha256":""}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			failure := failureOf(tt.err)
			raw, err := json.Marshal(failure)
			if err != nil || failure.Bytes != len(tt.err.Error()) || len(failure.SHA256) != 64 {
				t.Fatalf("failureOf(%v) = %s, %v", tt.err, raw, err)
			}
			for _, leaked := range []string{"secret", "body", "sprites.dev", "token", "pool-a"} {
				if bytes.Contains(raw, []byte(leaked)) {
					t.Errorf("failureOf kept %q: %s", leaked, raw)
				}
			}
			failure.Bytes, failure.SHA256 = 0, ""
			if metadata, err := json.Marshal(failure); err != nil || string(metadata) != tt.want {
				t.Errorf("failureOf(%v) = %s, %v; want %s", tt.err, metadata, err, tt.want)
			}
		})
	}
}

func TestWarmRefusesWhatThePoolCannotKeep(t *testing.T) {
	if err := warmable(&workspace.Session{Kind: "namespace"}); err == nil || err.Error() != "the warm pool keeps only sprites and boat workspaces, not namespace ones" {
		t.Errorf("namespace = %v", err)
	}
	if err := warmable(&workspace.Session{Kind: "boat"}); err != nil {
		t.Errorf("boat = %v, want nil", err)
	}
	fakeRemote(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fills := standInFill(t)
	brief := filepath.Join(t.TempDir(), "brief.md")
	if err := os.WriteFile(brief, []byte("do the work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	example := filepath.Join("..", "..", "examples", "config.yaml")
	calls := 0
	runner := taskOrcaRunner(func(context.Context, ...string) ([]byte, error) {
		calls++
		return nil, errors.New("no runtime operation is expected")
	})
	for _, cmd := range []*cobra.Command{newOrcaPrepareCmd(runner), newOrcaPoolFillCmd(runner), newOrcaPoolStatusCmd()} {
		args := []string{"--config", example, "--provider", "sprites", "--profile", "full"}
		if cmd.Name() == "prepare" {
			args = append([]string{"lane-a", "--warm", "--model", "claude-opus-5-5", "--effort", "xhigh", "--brief-file", brief}, args...)
		}
		cmd.SetArgs(args)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "profile full runs prepare steps") {
			t.Errorf("%s = %v, want the profile refused", cmd.Name(), err)
		}
	}
	if calls != 0 || fills.Load() != 0 {
		t.Errorf("a refusal made %d Orca calls and started %d fills", calls, fills.Load())
	}
	if got := sshCalls(t); len(got) != 0 {
		t.Errorf("ssh calls = %q", got)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("XDG_STATE_HOME"), "cc-remote", "pool")); !os.IsNotExist(err) {
		t.Errorf("a refusal wrote pool state: %v", err)
	}
}

type specRecorder struct {
	*fakeTTLExtender
	mu        sync.Mutex
	specs     []providers.Spec
	extendErr error
}

func (r *specRecorder) Create(ctx context.Context, spec providers.Spec) (providers.Machine, error) {
	r.mu.Lock()
	r.specs = append(r.specs, spec)
	r.mu.Unlock()
	return r.Fake.Create(ctx, spec)
}

func (r *specRecorder) Get(ctx context.Context, id string) (providers.Machine, error) {
	m, err := r.Fake.Get(ctx, id)
	if err == nil {
		m.Provider = boat.Name
	}
	return m, err
}

func (r *specRecorder) Extend(ctx context.Context, id string, by time.Duration) (time.Time, error) {
	if r.extendErr != nil {
		return time.Time{}, r.extendErr
	}
	return r.fakeTTLExtender.Extend(ctx, id, by)
}

func TestBoatPoolFillKeepsSparesRunning(t *testing.T) {
	dir := t.TempDir()
	invPath := filepath.Join(dir, "inventory.yaml")
	if err := os.WriteFile(invPath, []byte("version: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inv, err := images.Load(invPath)
	if err != nil {
		t.Fatal(err)
	}
	scripts, err := images.Render(inv, "lean")
	if err != nil {
		t.Fatal(err)
	}
	snapshot := images.SnapshotName("lean", scripts.Fingerprint())
	antSecret := "sk-ant-pool-sentinel"
	oaiSecret := "sk-oai-pool-sentinel"
	antScript := filepath.Join(dir, "anthropic")
	oaiScript := filepath.Join(dir, "openai")
	if err := os.WriteFile(antScript, []byte("#!/bin/sh\nprintf '"+antSecret+"\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oaiScript, []byte("#!/bin/sh\nprintf '"+oaiSecret+"\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	body := "repository: https://github.com/example/app\n" +
		"ref: main\n" +
		"provider: boat\n" +
		"profile: lean\n" +
		"state_dir: " + filepath.Join(dir, "state") + "\n" +
		"providers:\n  boat:\n    ttl: 24h\n" +
		"workspace_dirs:\n  boat: /home/user\n" +
		"orca:\n  pool: { ready: 1 }\n  keys:\n    anthropic: [" + antScript + "]\n    openai: [" + oaiScript + "]\n" +
		"profiles:\n  lean:\n    checkout: shallow\n    machine:\n      boat: { image: " + snapshot + ", size: large }\n" +
		"inventory: ./inventory.yaml\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	configuredTTL := 24 * time.Hour
	wantDeadline := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	fake := &specRecorder{
		fakeTTLExtender: &fakeTTLExtender{
			Fake: &providertest.Fake{
				Facts: providers.Traits{
					TailnetMode: providers.TailnetKernel,
					Supervisor:  providers.SupervisorSystemd,
					Platform:    "linux/amd64",
				},
			},
			ttl:     configuredTTL,
			granted: wantDeadline,
		},
	}
	session, err := workspace.Open(cfg, fake, boat.Name, "lean", platform(fake.Traits()))
	if err != nil {
		t.Fatal(err)
	}
	session.Log = slog.New(slog.DiscardHandler)
	session.Stderr = io.Discard
	session.Token = func(context.Context) (string, error) { return workspacetest.Token, nil }
	nameSpares(t, "pool-a", "pool-b")
	standInFill(t)

	fill, err := openPool(session).fill(t.Context())
	if err != nil {
		t.Fatalf("fill = %v", err)
	}
	if len(fill.Created) != 1 {
		t.Fatalf("fill.Created = %v, want 1 spare", fill.Created)
	}
	if len(fake.specs) != 1 {
		t.Fatalf("boat spare creates = %d, want 1", len(fake.specs))
	}
	if len(fake.specs[0].Env) != 2 || fake.specs[0].Env["ANTHROPIC_API_KEY"] != antSecret || fake.specs[0].Env["OPENAI_API_KEY"] != oaiSecret {
		t.Fatalf("boat spare create did not receive both agent keys in Spec.Env (envCount=%d)", len(fake.specs[0].Env))
	}
	for _, path := range []string{session.State.Workspace(fill.Created[0]), session.State.Pool(fill.Created[0])} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{antSecret, oaiSecret} {
			if strings.Contains(string(raw), secret) {
				t.Errorf("state file %s leaked a key value", path)
			}
		}
	}
	record, err := session.Recorded(fill.Created[0])
	if err != nil {
		t.Fatal(err)
	}
	if !fake.specs[0].NoTTL || !record.RecordedDeadline().IsZero() || len(fake.asked) != 0 {
		t.Fatalf("idle spare NoTTL=%t deadline=%v asked=%v, want true/zero/empty", fake.specs[0].NoTTL, record.RecordedDeadline(), fake.asked)
	}
	machine, err := fake.Get(t.Context(), record.Machine)
	if err != nil {
		t.Fatal(err)
	}
	if machine.State != providers.StateRunning {
		t.Errorf("boat spare state = %s, want %s", machine.State, providers.StateRunning)
	}
	if slices.Contains(fake.Calls(), "suspend "+record.Machine) {
		t.Errorf("boat fill suspended spare %s: %q", record.Machine, fake.Calls())
	}

	claimed, err := claimWorkspace(t.Context(), session, "lane-a", "main")
	if err != nil || claimed.Allocation != allocationWarm || claimed.Workspace != "pool-a" {
		t.Fatalf("warm claim = %+v, %v; want warm pool-a", claimed, err)
	}
	if !slices.Equal(fake.asked, []time.Duration{configuredTTL}) {
		t.Fatalf("claim TTL extensions = %v, want [%v]", fake.asked, configuredTTL)
	}
	claimedRecord, err := session.Recorded("pool-a")
	if err != nil {
		t.Fatal(err)
	}
	if !claimedRecord.RecordedDeadline().Equal(wantDeadline) {
		t.Fatalf("claimed spare deadline = %v, want %v", claimedRecord.RecordedDeadline(), wantDeadline)
	}

	direct, err := claimWorkspace(t.Context(), session, "lane-b", "main")
	if err != nil || direct.Allocation != allocationCreated || len(fake.specs) != 2 || fake.specs[1].NoTTL {
		t.Fatalf("fallback claim = %+v, %v, specs=%d NoTTL=%t; want created with TTL", direct, err, len(fake.specs), len(fake.specs) > 1 && fake.specs[1].NoTTL)
	}

	fill, err = openPool(session).fill(t.Context())
	if err != nil || len(fill.Created) != 1 {
		t.Fatalf("second fill = %+v, %v; want 1 spare", fill, err)
	}
	fake.extendErr = errors.New("patch failed")
	if _, err := claimWorkspace(t.Context(), session, "lane-c", "main"); !errors.Is(err, fake.extendErr) {
		t.Fatalf("claim with failing TTL = %v, want %v", err, fake.extendErr)
	}
	if slices.Contains(fake.Calls(), "wake pool-b") {
		t.Errorf("claim ran Reuse before startTTL failed: %q", fake.Calls())
	}
	if _, err := fake.Get(t.Context(), "pool-b"); !errors.Is(err, providers.ErrNotFound) {
		t.Errorf("spare after failed claim TTL = %v, want destroyed (ErrNotFound)", err)
	}
}

func TestBoatStartWindowExhaustionPropagatesThroughPoolClaimAndFill(t *testing.T) {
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

	now := time.Date(2026, 12, 16, 23, 0, 0, 0, time.UTC)
	wantFreesAt := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	var creates, sleeps atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "sandboxes": []any{}, "pageInfo": map[string]any{"hasMore": false, "nextCursor": ""}})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			creates.Add(1)
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":                false,
				"code":              "rate_limited",
				"message":           "raw secret-sentinel billing text",
				"window":            "day",
				"limit":             924,
				"cause":             "plan",
				"nextStartAt":       wantFreesAt.Format(time.RFC3339),
				"retryAfterSeconds": 3600,
			})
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
	provider.After = func(time.Duration) <-chan time.Time {
		sleeps.Add(1)
		ch := make(chan time.Time, 1)
		ch <- now
		return ch
	}

	session, err := workspace.Open(cfg, provider, boat.Name, "lean", platform(provider.Traits()))
	if err != nil {
		t.Fatal(err)
	}
	session.Log = slog.New(slog.DiscardHandler)
	session.Stderr = io.Discard
	session.Token = func(context.Context) (string, error) { return workspacetest.Token, nil }
	nameSpares(t, "pool-a")
	fills := standInFill(t)

	_, err = claimWorkspace(t.Context(), session, "lane-a", "main")
	if err == nil {
		t.Fatal("claimWorkspace succeeded, want start-window exhaustion error")
	}
	var status *boat.StatusError
	if !errors.As(err, &status) || !status.StartWindowExhausted() || status.Window != "day" || status.Limit != 924 || !status.FreesAt.Equal(wantFreesAt) {
		t.Fatalf("claimWorkspace error = %v (%+v), want day start window exhausted with freesAt %s", err, status, wantFreesAt)
	}
	if sleeps.Load() != 0 || creates.Load() != 1 || fills.Load() != 0 {
		t.Errorf("claimWorkspace sleeps=%d creates=%d fills=%d, want 0/1/0", sleeps.Load(), creates.Load(), fills.Load())
	}
	if !strings.Contains(err.Error(), "start_window_exhausted") || !strings.Contains(err.Error(), wantFreesAt.Format(time.RFC3339)) || strings.Contains(err.Error(), "secret-sentinel") {
		t.Errorf("claimWorkspace error text = %q, want safe reason and freesAt without raw message", err.Error())
	}
	if _, recErr := session.Recorded("lane-a"); !errors.Is(recErr, workspace.ErrNotRecorded) {
		t.Errorf("lane-a Recorded = %v, want ErrNotRecorded on explicit start-window refusal", recErr)
	}

	pool := openPool(session)
	fill, err := pool.fill(t.Context())
	if err == nil || len(fill.Created) != 0 {
		t.Fatalf("fill = %+v, %v; want failed fill with no created spares", fill, err)
	}
	if sleeps.Load() != 0 || creates.Load() != 2 {
		t.Errorf("fill sleeps=%d creates=%d, want 0/2", sleeps.Load(), creates.Load())
	}
	if _, recErr := session.Recorded("pool-a"); !errors.Is(recErr, workspace.ErrNotRecorded) {
		t.Errorf("pool-a Recorded = %v, want ErrNotRecorded on explicit start-window refusal", recErr)
	}
	member, loadErr := pool.load("pool-a")
	if loadErr != nil || member == nil || member.State != memberFailed || member.Failure == nil {
		t.Fatalf("pool-a = %+v, %v; want failed member with failure metadata", member, loadErr)
	}
	if member.Failure.Step != "machine.create" || member.Failure.Class != classHTTP || member.Failure.HTTPStatus == nil || *member.Failure.HTTPStatus != http.StatusTooManyRequests || member.Failure.Reason != reasonStartWindowExhausted || member.Failure.Window != "day" || member.Failure.FreesAt == nil || !member.Failure.FreesAt.Equal(wantFreesAt) {
		t.Errorf("pool-a failure = %+v, want 429 start_window_exhausted day freesAt %s", member.Failure, wantFreesAt)
	}
	rawFailure, marshalErr := json.Marshal(member.Failure)
	if marshalErr != nil || strings.Contains(string(rawFailure), "secret-sentinel") {
		t.Errorf("marshaled failure = %s, %v; leaked raw message", rawFailure, marshalErr)
	}
	shown := withheld(err).Error()
	for _, want := range []string{"HTTP status 429", "class http", "reason start_window_exhausted", "window day", "freesAt " + wantFreesAt.Format(time.RFC3339)} {
		if !strings.Contains(shown, want) {
			t.Errorf("withheld(fill err) = %q, want %q", shown, want)
		}
	}
	if strings.Contains(shown, "secret-sentinel") {
		t.Errorf("withheld(fill err) leaked raw message: %q", shown)
	}
}

func TestBoatFillDestroysMachineWhenCreateFailsAfterAllocation(t *testing.T) {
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

	now := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	var labels map[string]string
	var exists bool
	var deletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "sandboxes": []any{}, "pageInfo": map[string]any{"hasMore": false, "nextCursor": ""}})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			var req struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			labels = req.Labels
			exists = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"sandbox": map[string]any{
					"id":        "sb_alloc",
					"name":      req.Name,
					"state":     "provisioning",
					"labels":    req.Labels,
					"createdAt": now.Format(time.RFC3339),
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/sb_alloc":
			mu.Lock()
			alive, savedLabels := exists, labels
			mu.Unlock()
			if !alive {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "code": "not_found"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"sandbox": map[string]any{
					"id":        "sb_alloc",
					"name":      "pool-a",
					"state":     "provisioning",
					"labels":    savedLabels,
					"createdAt": now.Format(time.RFC3339),
				},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sb_alloc":
			if got := r.Header.Get("X-Ascii-Confirm-Delete"); got != "sb_alloc" {
				http.Error(w, "missing delete confirmation", http.StatusBadRequest)
				return
			}
			mu.Lock()
			exists = false
			mu.Unlock()
			deletes.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	fillCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	provider, err := boat.New(boat.Config{TTL: boat.DefaultTTL, StateDir: filepath.Join(dir, "boat-state")})
	if err != nil {
		t.Fatal(err)
	}
	provider.Base = srv.URL
	provider.Client = srv.Client()
	provider.Token = func() (string, error) { return "boat_test", nil }
	provider.Now = func() time.Time { return now }
	provider.After = func(time.Duration) <-chan time.Time {
		cancel()
		return make(chan time.Time)
	}

	session, err := workspace.Open(cfg, provider, boat.Name, "lean", platform(provider.Traits()))
	if err != nil {
		t.Fatal(err)
	}
	session.Log = slog.New(slog.DiscardHandler)
	session.Stderr = io.Discard
	session.Token = func(context.Context) (string, error) { return workspacetest.Token, nil }
	nameSpares(t, "pool-a")

	pool := openPool(session)
	fill, err := pool.fill(fillCtx)
	if err == nil || len(fill.Created) != 0 {
		t.Fatalf("fill = %+v, %v; want failed fill with no created spares", fill, err)
	}
	if deletes.Load() != 1 {
		t.Errorf("deletes = %d, want 1 destroy of sb_alloc", deletes.Load())
	}
	if _, getErr := provider.Get(t.Context(), "sb_alloc"); !errors.Is(getErr, providers.ErrNotFound) {
		t.Errorf("Get(sb_alloc) = %v, want ErrNotFound", getErr)
	}
	if _, recErr := session.Recorded("pool-a"); !errors.Is(recErr, workspace.ErrNotRecorded) {
		t.Errorf("pool-a Recorded = %v, want ErrNotRecorded after destroy", recErr)
	}
	member, loadErr := pool.load("pool-a")
	if loadErr != nil || member == nil || member.State != memberFailed || member.Failure == nil {
		t.Fatalf("pool-a = %+v, %v; want failed member with failure metadata", member, loadErr)
	}
	if member.Failure.Step != "machine.create" || member.Failure.Class != classCanceled {
		t.Errorf("pool-a failure = %+v, want machine.create canceled", member.Failure)
	}
}
