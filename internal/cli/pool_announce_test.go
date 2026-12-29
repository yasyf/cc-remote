package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/images"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/providertest"
	"github.com/yasyf/cc-remote/internal/workspace"
	"github.com/yasyf/cc-remote/internal/workspace/workspacetest"
)

type flushingBuffer struct {
	mu          sync.Mutex
	buf         bytes.Buffer
	flushes     int
	firstFlush  sync.Once
	firstSignal chan struct{}
}

func newFlushingBuffer() *flushingBuffer {
	return &flushingBuffer{firstSignal: make(chan struct{})}
}

func (b *flushingBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *flushingBuffer) Flush() error {
	b.mu.Lock()
	b.flushes++
	b.mu.Unlock()
	b.firstFlush.Do(func() { close(b.firstSignal) })
	return nil
}

func (b *flushingBuffer) snapshot() (string, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String(), b.flushes
}

type boatAnnounceFake struct {
	*providertest.Fake
	mu                sync.Mutex
	hydrated          map[string]bool
	waitHook          func(ctx context.Context, id string) error
	execHook          func(id, joined string) (providers.Result, bool)
	configureHydrated []bool
	published         int
}

var _ providers.Hydrator = (*boatAnnounceFake)(nil)

func newBoatAnnounceFake() *boatAnnounceFake {
	f := &boatAnnounceFake{
		Fake: &providertest.Fake{
			Facts: (&boat.Provider{}).Traits(),
		},
	}
	f.Fake.Handle = func(id string, cmd []string, _ []byte) providers.Result {
		joined := strings.Join(cmd, " ")
		f.mu.Lock()
		hook := f.execHook
		f.mu.Unlock()
		if hook != nil {
			if res, ok := hook(id, joined); ok {
				return res
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if strings.Contains(joined, "plugins.sh configure") {
			f.configureHydrated = append(f.configureHydrated, f.hydrated[id])
		}
		if strings.Contains(joined, "plugins.sh publish ") {
			f.published++
		}
		return providers.Result{}
	}
	return f
}

func (f *boatAnnounceFake) Create(ctx context.Context, spec providers.Spec) (providers.Machine, error) {
	renamed := spec
	renamed.Name = "bx_" + spec.Name
	m, err := f.Fake.Create(ctx, renamed)
	if err == nil {
		m.Provider = boat.Name
	}
	return m, err
}

func (f *boatAnnounceFake) Get(ctx context.Context, id string) (providers.Machine, error) {
	m, err := f.Fake.Get(ctx, id)
	if err == nil {
		m.Provider = boat.Name
	}
	return m, err
}

func (f *boatAnnounceFake) WaitHydrated(ctx context.Context, id string) error {
	f.mu.Lock()
	hook := f.waitHook
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, id); err != nil {
			return err
		}
	}
	f.mu.Lock()
	if f.hydrated == nil {
		f.hydrated = map[string]bool{}
	}
	f.hydrated[id] = true
	f.mu.Unlock()
	return nil
}

func (f *boatAnnounceFake) setWaitHook(hook func(ctx context.Context, id string) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.waitHook = hook
}

func (f *boatAnnounceFake) setExecHook(hook func(id, joined string) (providers.Result, bool)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execHook = hook
}

func (f *boatAnnounceFake) stats() (configureHydrated []bool, published int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.configureHydrated), f.published
}

func newBoatAnnounceSession(t *testing.T, fake *boatAnnounceFake) (*workspace.Session, string) {
	t.Helper()
	dir := t.TempDir()
	invPath := filepath.Join(dir, "inventory.yaml")
	if err := os.WriteFile(invPath, []byte("version: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inv, err := images.Load(invPath)
	if err != nil {
		t.Fatal(err)
	}
	scripts, err := images.Render(inv, "lean", fake.Traits().ManagedSystemBins...)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := images.SnapshotName("lean", scripts.Fingerprint())
	secret := "sk-ant-announce-sentinel"
	keyScript := filepath.Join(dir, "key")
	if err := os.WriteFile(keyScript, []byte("#!/bin/sh\nprintf '"+secret+"\\n'\n"), 0o700); err != nil {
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
		"orca:\n  pool: { ready: 1 }\n  keys:\n    anthropic: [" + keyScript + "]\n    openai: [" + keyScript + "]\n" +
		"profiles:\n  lean:\n    checkout: shallow\n    machine:\n      boat: { image: " + snapshot + ", size: large }\n" +
		"inventory: ./inventory.yaml\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	session, err := workspace.Open(cfg, fake, boat.Name, "lean", platform(fake.Traits()))
	if err != nil {
		t.Fatal(err)
	}
	session.Log = slog.New(slog.DiscardHandler)
	session.Stderr = io.Discard
	session.Token = func(context.Context) (string, error) { return workspacetest.Token, nil }
	standInFill(t)
	return session, secret
}

func TestPoolClaimAnnounceFreshBoatOrder(t *testing.T) {
	fake := newBoatAnnounceFake()
	session, secret := newBoatAnnounceSession(t, fake)
	out := newFlushingBuffer()

	var duringHydrate string
	var flushesDuringHydrate int
	var configureBeforeHydrate int
	var publishBeforeHydrate int
	fake.setWaitHook(func(ctx context.Context, id string) error {
		if id != "bx_lane-a" {
			return errors.New("unexpected machine id " + id)
		}
		select {
		case <-out.firstSignal:
		case <-ctx.Done():
			return ctx.Err()
		}
		duringHydrate, flushesDuringHydrate = out.snapshot()
		cfg, pub := fake.stats()
		configureBeforeHydrate, publishBeforeHydrate = len(cfg), pub
		return nil
	})

	if err := runPoolClaim(t.Context(), session, "lane-a", "main", true, out); err != nil {
		t.Fatalf("runPoolClaim = %v", err)
	}
	wantLine := `{"event":"preparing","workspace":"lane-a","machine":"bx_lane-a"}`
	if duringHydrate != wantLine+"\n" || flushesDuringHydrate != 1 {
		t.Fatalf("during WaitHydrated stdout = %q (flushes=%d), want %q (flushes=1)", duringHydrate, flushesDuringHydrate, wantLine+"\n")
	}
	if configureBeforeHydrate != 0 || publishBeforeHydrate != 0 {
		t.Errorf("before hydration completed configure=%d publish=%d, want 0/0", configureBeforeHydrate, publishBeforeHydrate)
	}
	configureHydrated, published := fake.stats()
	if !slices.Equal(configureHydrated, []bool{true}) || published != 1 {
		t.Errorf("configureHydrated=%v published=%d, want [true]/1", configureHydrated, published)
	}
	if session.AfterTools != nil {
		t.Error("session.AfterTools was not restored after fresh Boat claim")
	}

	raw, flushes := out.snapshot()
	if flushes != 1 {
		t.Errorf("total flushes = %d, want 1", flushes)
	}
	if strings.Contains(raw, secret) {
		t.Error("stdout leaked secret value")
	}
	firstLine, rest, ok := strings.Cut(raw, "\n")
	if !ok || firstLine != wantLine {
		t.Fatalf("first stdout line = %q (ok=%t), want %q", firstLine, ok, wantLine)
	}
	var claimed poolClaim
	if err := json.Unmarshal([]byte(rest), &claimed); err != nil {
		t.Fatalf("final claim JSON %q: %v", rest, err)
	}
	if claimed.Workspace != "lane-a" || claimed.Machine != "bx_lane-a" || claimed.Allocation != allocationCreated || claimed.Replenish == nil {
		t.Errorf("final claim = %+v, want created lane-a on bx_lane-a", claimed)
	}

	fake.setWaitHook(nil)
	reuseOut := newFlushingBuffer()
	if err := runPoolClaim(t.Context(), session, "lane-a", "main", true, reuseOut); err != nil {
		t.Fatalf("reuse runPoolClaim = %v", err)
	}
	reuseRaw, reuseFlushes := reuseOut.snapshot()
	if reuseFlushes != 0 || strings.Contains(reuseRaw, `"preparing"`) {
		t.Errorf("reuse with --announce emitted early event (flushes=%d): %q", reuseFlushes, reuseRaw)
	}
	var reused poolClaim
	if err := json.Unmarshal([]byte(reuseRaw), &reused); err != nil {
		t.Fatalf("reuse JSON %q: %v", reuseRaw, err)
	}
	if reused.Workspace != "lane-a" || reused.Machine != "bx_lane-a" || reused.Allocation != allocationCreated {
		t.Errorf("reused claim = %+v, want lane-a on bx_lane-a", reused)
	}

	nameSpares(t, "pool-a")
	if _, err := openPool(session).fill(t.Context()); err != nil {
		t.Fatalf("fill = %v", err)
	}
	warmOut := newFlushingBuffer()
	if err := runPoolClaim(t.Context(), session, "lane-warm", "main", true, warmOut); err != nil {
		t.Fatalf("warm runPoolClaim = %v", err)
	}
	warmRaw, warmFlushes := warmOut.snapshot()
	if warmFlushes != 0 || strings.Contains(warmRaw, `"preparing"`) {
		t.Errorf("warm claim with --announce emitted early event (flushes=%d): %q", warmFlushes, warmRaw)
	}
	var warm poolClaim
	if err := json.Unmarshal([]byte(warmRaw), &warm); err != nil {
		t.Fatalf("warm JSON %q: %v", warmRaw, err)
	}
	if warm.Workspace != "pool-a" || warm.Machine != "bx_pool-a" || warm.Allocation != allocationWarm {
		t.Errorf("warm claim = %+v, want warm pool-a on bx_pool-a", warm)
	}
}

func TestPoolClaimAnnounceDefaultAndNonBoat(t *testing.T) {
	flag := newPoolClaimCmd().Flags().Lookup("announce")
	if flag == nil || flag.DefValue != "false" {
		t.Fatalf("--announce flag = %+v, want bool defaulting to false", flag)
	}

	t.Run("fresh boat default omits preparing event", func(t *testing.T) {
		fake := newBoatAnnounceFake()
		session, _ := newBoatAnnounceSession(t, fake)
		out := newFlushingBuffer()
		if err := runPoolClaim(t.Context(), session, "lane-default", "main", false, out); err != nil {
			t.Fatalf("runPoolClaim = %v", err)
		}
		raw, flushes := out.snapshot()
		if flushes != 0 || strings.Contains(raw, `"preparing"`) {
			t.Fatalf("default Boat claim emitted preparing event (flushes=%d): %q", flushes, raw)
		}
		var claimed poolClaim
		if err := json.Unmarshal([]byte(raw), &claimed); err != nil {
			t.Fatalf("default claim JSON %q: %v", raw, err)
		}
		if claimed.Workspace != "lane-default" || claimed.Machine != "bx_lane-default" || claimed.Allocation != allocationCreated {
			t.Errorf("default claim = %+v, want created lane-default on bx_lane-default", claimed)
		}
	})

	t.Run("fresh non-boat ignores announce", func(t *testing.T) {
		w := newWarmPool(t, "pool-a")
		standInFill(t)
		t.Setenv("REMOTE_HOME", w.local.Home("lane-sprite"))
		out := newFlushingBuffer()
		if err := runPoolClaim(t.Context(), w.session, "lane-sprite", "main", true, out); err != nil {
			t.Fatalf("runPoolClaim = %v", err)
		}
		raw, flushes := out.snapshot()
		if flushes != 0 || strings.Contains(raw, `"preparing"`) {
			t.Fatalf("non-Boat claim with --announce emitted preparing event (flushes=%d): %q", flushes, raw)
		}
		var claimed poolClaim
		if err := json.Unmarshal([]byte(raw), &claimed); err != nil {
			t.Fatalf("non-Boat claim JSON %q: %v", raw, err)
		}
		if claimed.Workspace != "lane-sprite" || claimed.Allocation != allocationCreated {
			t.Errorf("non-Boat claim = %+v, want created lane-sprite", claimed)
		}
		w.free("lane-sprite")
	})
}

func TestPoolClaimAnnounceFailure(t *testing.T) {
	t.Run("failure before tools ready emits nothing and cleans up", func(t *testing.T) {
		fake := newBoatAnnounceFake()
		session, _ := newBoatAnnounceSession(t, fake)
		fake.setExecHook(func(_, joined string) (providers.Result, bool) {
			if strings.Contains(joined, "plugins.sh.tmp") {
				return providers.Result{Stderr: []byte("stage tools failed"), ExitCode: 1}, true
			}
			return providers.Result{}, false
		})
		out := newFlushingBuffer()
		err := runPoolClaim(t.Context(), session, "lane-fail-tools", "main", true, out)
		if err == nil || !strings.Contains(err.Error(), "stage tools failed") {
			t.Fatalf("runPoolClaim = %v, want stage tools failure", err)
		}
		if !slices.Contains(fake.Calls(), "destroy bx_lane-fail-tools") {
			t.Errorf("provider calls = %q, want destroy bx_lane-fail-tools", fake.Calls())
		}
		raw, flushes := out.snapshot()
		if raw != "" || flushes != 0 {
			t.Errorf("stdout = %q (flushes=%d), want empty output on pre-tools failure", raw, flushes)
		}
		if _, err := fake.Get(t.Context(), "bx_lane-fail-tools"); !errors.Is(err, providers.ErrNotFound) {
			t.Errorf("machine after pre-tools failure = %v, want ErrNotFound", err)
		}
		if _, err := session.Recorded("lane-fail-tools"); !errors.Is(err, workspace.ErrNotRecorded) {
			t.Errorf("record after pre-tools failure = %v, want ErrNotRecorded", err)
		}
	})

	t.Run("failure during hydration emits no final claim and destroys machine", func(t *testing.T) {
		fake := newBoatAnnounceFake()
		session, _ := newBoatAnnounceSession(t, fake)
		out := newFlushingBuffer()
		hydrateErr := errors.New("home restore failed")
		fake.setWaitHook(func(ctx context.Context, _ string) error {
			select {
			case <-out.firstSignal:
			case <-ctx.Done():
				return ctx.Err()
			}
			return hydrateErr
		})
		err := runPoolClaim(t.Context(), session, "lane-fail-hydrate", "main", true, out)
		if !errors.Is(err, hydrateErr) {
			t.Fatalf("runPoolClaim = %v, want %v", err, hydrateErr)
		}
		raw, flushes := out.snapshot()
		wantLine := `{"event":"preparing","workspace":"lane-fail-hydrate","machine":"bx_lane-fail-hydrate"}` + "\n"
		if raw != wantLine || flushes != 1 {
			t.Errorf("stdout = %q (flushes=%d), want only preparing line %q (flushes=1)", raw, flushes, wantLine)
		}
		configureHydrated, published := fake.stats()
		if len(configureHydrated) != 0 || published != 0 {
			t.Errorf("after failed hydration configure=%d publish=%d, want 0/0", len(configureHydrated), published)
		}
		if _, err := fake.Get(t.Context(), "bx_lane-fail-hydrate"); !errors.Is(err, providers.ErrNotFound) {
			t.Errorf("machine after hydration failure = %v, want ErrNotFound", err)
		}
		if _, err := session.Recorded("lane-fail-hydrate"); !errors.Is(err, workspace.ErrNotRecorded) {
			t.Errorf("record after hydration failure = %v, want ErrNotRecorded", err)
		}
		if session.AfterTools != nil {
			t.Error("session.AfterTools was not restored after failed claim")
		}
	})
}
