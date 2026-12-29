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
	"sync/atomic"
	"testing"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/images"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/providertest"
	"github.com/yasyf/cc-remote/internal/workspace"
	"github.com/yasyf/cc-remote/internal/workspace/workspacetest"
)

type syncBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	wrote chan struct{}
}

func newSyncBuffer() *syncBuffer {
	return &syncBuffer{wrote: make(chan struct{}, 1)}
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	n, err := b.buf.Write(p)
	b.mu.Unlock()
	select {
	case b.wrote <- struct{}{}:
	default:
	}
	return n, err
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type boatAnnounceFake struct {
	*providertest.Fake
	wait       func(ctx context.Context, id string) error
	configured atomic.Int32
}

var _ providers.Hydrator = (*boatAnnounceFake)(nil)

func newBoatAnnounceSession(t *testing.T) (*workspace.Session, *boatAnnounceFake) {
	t.Helper()
	fake := &boatAnnounceFake{Fake: &providertest.Fake{Facts: (&boat.Provider{}).Traits()}}
	fake.Handle = func(_ string, cmd []string, _ []byte) providers.Result {
		if strings.Contains(strings.Join(cmd, " "), "plugins.sh configure") {
			fake.configured.Add(1)
		}
		return providers.Result{}
	}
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
	cfgPath := filepath.Join(dir, "config.yaml")
	body := "repository: https://github.com/example/app\n" +
		"ref: main\nprovider: boat\nprofile: lean\n" +
		"state_dir: " + filepath.Join(dir, "state") + "\n" +
		"providers:\n  boat: {}\n" +
		"workspace_dirs:\n  boat: /home/user\n" +
		"orca:\n  pool: { ready: 1 }\n" +
		"profiles:\n  lean:\n    checkout: shallow\n    machine:\n      boat: { image: " + images.SnapshotName("lean", scripts.Fingerprint()) + ", size: large }\n" +
		"inventory: ./inventory.yaml\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Orca.Keys = nil
	session, err := workspace.Open(cfg, fake, boat.Name, "lean", platform(fake.Traits()))
	if err != nil {
		t.Fatal(err)
	}
	session.Log = slog.New(slog.DiscardHandler)
	session.Stderr = io.Discard
	session.Token = func(context.Context) (string, error) { return workspacetest.Token, nil }
	standInFill(t)
	return session, fake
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
	if f.wait != nil {
		return f.wait(ctx, id)
	}
	return nil
}

func claimTo(ctx context.Context, session *workspace.Session, lane string, announce bool, out io.Writer) error {
	var announceOut io.Writer
	if announce {
		announceOut = out
	}
	claimed, err := claimWorkspaceWith(ctx, session, lane, "main", announceOut)
	if err != nil {
		return err
	}
	return emit(out, claimed)
}

func TestPoolClaimAnnounceOrderingAndOptIn(t *testing.T) {
	if flag := newPoolClaimCmd().Flags().Lookup("announce"); flag == nil || flag.DefValue != "false" {
		t.Fatalf("--announce flag = %+v, want bool defaulting to false", flag)
	}

	session, fake := newBoatAnnounceSession(t)
	out := newSyncBuffer()
	var duringHydrate string
	var configuredBeforeHydrate int32
	fake.wait = func(ctx context.Context, _ string) error {
		select {
		case <-out.wrote:
		case <-ctx.Done():
			return ctx.Err()
		}
		duringHydrate = out.String()
		configuredBeforeHydrate = fake.configured.Load()
		return nil
	}

	if err := claimTo(t.Context(), session, "lane-a", true, out); err != nil {
		t.Fatalf("claimTo = %v", err)
	}
	wantLine := `{"event":"preparing","workspace":"lane-a","machine":"bx_lane-a"}`
	if duringHydrate != wantLine+"\n" || configuredBeforeHydrate != 0 || fake.configured.Load() != 1 {
		t.Fatalf("duringHydrate=%q configuredBefore=%d configuredAfter=%d, want %q / 0 / 1", duringHydrate, configuredBeforeHydrate, fake.configured.Load(), wantLine+"\n")
	}
	if session.AfterTools != nil {
		t.Error("session.AfterTools was not reset after fresh Boat claim")
	}
	first, rest, ok := strings.Cut(out.String(), "\n")
	if !ok || first != wantLine || !strings.Contains(rest, "\n  \"") {
		t.Fatalf("stdout = %q, want compact preparing line followed by multiline final JSON", out.String())
	}
	var claimed poolClaim
	if err := json.Unmarshal([]byte(rest), &claimed); err != nil {
		t.Fatalf("final claim JSON %q: %v", rest, err)
	}
	if claimed.Workspace != "lane-a" || claimed.Machine != "bx_lane-a" || claimed.Allocation != allocationCreated || claimed.Replenish == nil {
		t.Errorf("final claim = %+v, want created lane-a on bx_lane-a", claimed)
	}

	fake.wait = nil
	nameSpares(t, "pool-a")
	if _, err := openPool(session).fill(t.Context()); err != nil {
		t.Fatalf("fill = %v", err)
	}
	w := newWarmPool(t, "pool-s")
	standInFill(t)
	t.Setenv("REMOTE_HOME", w.local.Home("lane-sprite"))
	defer w.free("lane-sprite")

	cases := []struct {
		name      string
		session   *workspace.Session
		lane      string
		announce  bool
		workspace string
		alloc     string
	}{
		{"warm boat", session, "lane-warm", true, "pool-a", allocationWarm},
		{"default boat", session, "lane-default", false, "lane-default", allocationCreated},
		{"reuse boat", session, "lane-a", true, "lane-a", allocationCreated},
		{"non-boat sprites", w.session, "lane-sprite", true, "lane-sprite", allocationCreated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := newSyncBuffer()
			if err := claimTo(t.Context(), tc.session, tc.lane, tc.announce, buf); err != nil {
				t.Fatalf("claimTo = %v", err)
			}
			raw := buf.String()
			if strings.Contains(raw, `"preparing"`) {
				t.Fatalf("unexpected preparing event: %q", raw)
			}
			var got poolClaim
			if err := json.Unmarshal([]byte(raw), &got); err != nil {
				t.Fatalf("decode %q: %v", raw, err)
			}
			if got.Workspace != tc.workspace || got.Allocation != tc.alloc {
				t.Errorf("claim = %+v, want workspace=%s allocation=%s", got, tc.workspace, tc.alloc)
			}
		})
	}
}

func TestPoolClaimAnnounceFailure(t *testing.T) {
	t.Run("before tools ready", func(t *testing.T) {
		session, fake := newBoatAnnounceSession(t)
		fake.Handle = func(_ string, cmd []string, _ []byte) providers.Result {
			if strings.Contains(strings.Join(cmd, " "), "plugins.sh.tmp") {
				return providers.Result{Stderr: []byte("stage tools failed"), ExitCode: 1}
			}
			return providers.Result{}
		}
		out := newSyncBuffer()
		err := claimTo(t.Context(), session, "lane-fail-tools", true, out)
		if err == nil || !strings.Contains(err.Error(), "stage tools failed") {
			t.Fatalf("claimTo = %v, want stage tools failure", err)
		}
		if out.String() != "" || !slices.Contains(fake.Calls(), "destroy bx_lane-fail-tools") {
			t.Errorf("stdout=%q calls=%q, want empty output and destroy", out.String(), fake.Calls())
		}
		if _, err := session.Recorded("lane-fail-tools"); !errors.Is(err, workspace.ErrNotRecorded) {
			t.Errorf("record after failure = %v, want ErrNotRecorded", err)
		}
	})

	t.Run("during hydration", func(t *testing.T) {
		session, fake := newBoatAnnounceSession(t)
		out := newSyncBuffer()
		hydrateErr := errors.New("home restore failed")
		fake.wait = func(ctx context.Context, _ string) error {
			select {
			case <-out.wrote:
			case <-ctx.Done():
				return ctx.Err()
			}
			return hydrateErr
		}
		err := claimTo(t.Context(), session, "lane-fail-hydrate", true, out)
		if !errors.Is(err, hydrateErr) {
			t.Fatalf("claimTo = %v, want %v", err, hydrateErr)
		}
		wantLine := `{"event":"preparing","workspace":"lane-fail-hydrate","machine":"bx_lane-fail-hydrate"}` + "\n"
		if out.String() != wantLine || fake.configured.Load() != 0 {
			t.Errorf("stdout=%q configured=%d, want only preparing line and configured=0", out.String(), fake.configured.Load())
		}
		if _, err := fake.Get(t.Context(), "bx_lane-fail-hydrate"); !errors.Is(err, providers.ErrNotFound) {
			t.Errorf("machine after hydration failure = %v, want ErrNotFound", err)
		}
		if _, err := session.Recorded("lane-fail-hydrate"); !errors.Is(err, workspace.ErrNotRecorded) {
			t.Errorf("record after hydration failure = %v, want ErrNotRecorded", err)
		}
		if session.AfterTools != nil {
			t.Error("session.AfterTools was not reset after failed claim")
		}
	})
}
