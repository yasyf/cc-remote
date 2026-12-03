package workspace

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/images"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/providertest"
)

type boatDeadlineFake struct {
	*providertest.Fake
	deadline time.Time
	extended []time.Duration
	granted  time.Time
}

func (b *boatDeadlineFake) Create(ctx context.Context, spec providers.Spec) (providers.Machine, error) {
	m, err := b.Fake.Create(ctx, spec)
	if err != nil {
		return m, err
	}
	m.Deadline = b.deadline
	return m, nil
}

func (b *boatDeadlineFake) Extend(_ context.Context, _ string, by time.Duration) (time.Time, error) {
	b.extended = append(b.extended, by)
	return b.granted, nil
}

func TestBoatCreateRefusesMismatchedSnapshotAndExtendsDeadline(t *testing.T) {
	dir := t.TempDir()
	invPath := filepath.Join(dir, "inventory.yaml")
	invYAML := "version: 1\n"
	if err := os.WriteFile(invPath, []byte(invYAML), 0o600); err != nil {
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
	wantSnapshot := images.SnapshotName("lean", scripts.Fingerprint())

	makeCfg := func(snapshot string) *config.Config {
		cfgPath := filepath.Join(dir, "config-"+snapshot+".yaml")
		body := "repository: https://github.com/example/app\n" +
			"ref: main\n" +
			"provider: boat\n" +
			"profile: lean\n" +
			"state_dir: " + filepath.Join(dir, "state-"+snapshot) + "\n" +
			"providers:\n  boat: {}\n" +
			"workspace_dirs:\n  boat: /home/user\n" +
			"profiles:\n  lean:\n    checkout: shallow\n    machine:\n      boat: { image: " + snapshot + ", size: large }\n" +
			"inventory: ./inventory.yaml\n"
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	var ranMu sync.Mutex
	var ran []string
	base := &providertest.Fake{
		Facts: providers.Traits{
			TailnetMode: providers.TailnetKernel,
			Supervisor:  providers.SupervisorSystemd,
			Platform:    "linux/amd64",
		},
		Handle: func(_ string, cmd []string, _ []byte) providers.Result {
			ranMu.Lock()
			ran = append(ran, strings.Join(cmd, " "))
			ranMu.Unlock()
			return providers.Result{}
		},
	}
	createdDeadline := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	extendedDeadline := createdDeadline.Add(8 * time.Hour)
	fake := &boatDeadlineFake{Fake: base, deadline: createdDeadline, granted: extendedDeadline}

	badSession, err := Open(makeCfg("cc-remote-lean-0000000000000000"), fake, boat.Name, "lean", Platform{})
	if err != nil {
		t.Fatalf("Open with stale snapshot = %v", err)
	}
	badSession.Log = slog.New(slog.DiscardHandler)
	badSession.Stderr = io.Discard
	badSession.Token = func(context.Context) (string, error) { return "test-token", nil }
	if _, err := badSession.Create(t.Context(), "ws-bad", Source{Ref: "main"}); err == nil || !strings.Contains(err.Error(), wantSnapshot) {
		t.Fatalf("Create with mismatched snapshot = %v, want %q named", err, wantSnapshot)
	}
	if len(ran) != 0 {
		t.Errorf("mismatched snapshot ran commands %v, want none", ran)
	}

	goodSession, err := Open(makeCfg(wantSnapshot), fake, boat.Name, "lean", Platform{})
	if err != nil {
		t.Fatalf("Open with matching snapshot = %v", err)
	}
	goodSession.Log = slog.New(slog.DiscardHandler)
	goodSession.Stderr = io.Discard
	goodSession.Token = func(context.Context) (string, error) { return "test-token", nil }
	if _, err := goodSession.Create(t.Context(), "ws-good", Source{Ref: "main"}); err != nil {
		t.Fatalf("Create with matching snapshot = %v", err)
	}
	for _, cmd := range ran {
		if strings.Contains(cmd, "sudo bash -s packages") || strings.Contains(cmd, "sudo bash -s tools") || strings.Contains(cmd, "plugins.sh install") {
			t.Errorf("boat snapshot create ran in-place install command %q", cmd)
		}
	}
	record, err := goodSession.Recorded("ws-good")
	if err != nil {
		t.Fatal(err)
	}
	if !record.RecordedDeadline().Equal(createdDeadline) {
		t.Errorf("RecordedDeadline = %v, want %v", record.RecordedDeadline(), createdDeadline)
	}

	updated, err := goodSession.Extend(t.Context(), "ws-good", 8*time.Hour)
	if err != nil {
		t.Fatalf("Extend boat workspace = %v", err)
	}
	if !updated.RecordedDeadline().Equal(extendedDeadline) || len(fake.extended) != 1 || fake.extended[0] != 8*time.Hour {
		t.Errorf("Extend = %v, asked = %v; want %v and [8h]", updated.RecordedDeadline(), fake.extended, extendedDeadline)
	}
	saved, err := goodSession.Recorded("ws-good")
	if err != nil || !saved.RecordedDeadline().Equal(extendedDeadline) {
		t.Errorf("saved deadline = %v, %v; want %v", saved.RecordedDeadline(), err, extendedDeadline)
	}
}

type failingReadinessFake struct {
	*providertest.Fake
	machine     providers.Machine
	returnEmpty bool
	err         error
}

func (f *failingReadinessFake) Create(ctx context.Context, spec providers.Spec) (providers.Machine, error) {
	if spec.Allocated != nil {
		if err := spec.Allocated(ctx, f.machine); err != nil {
			return f.machine, err
		}
	}
	if f.returnEmpty {
		return providers.Machine{}, f.err
	}
	return f.machine, f.err
}

func TestCreateReadinessFailureKeepsRecordedMachineID(t *testing.T) {
	for _, tt := range []struct {
		name        string
		returnEmpty bool
	}{
		{name: "with returned machine", returnEmpty: false},
		{name: "with empty machine after allocated callback", returnEmpty: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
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
			cfgPath := filepath.Join(dir, "config.yaml")
			body := "repository: https://github.com/example/app\n" +
				"ref: main\n" +
				"provider: boat\n" +
				"profile: lean\n" +
				"state_dir: " + filepath.Join(dir, "state") + "\n" +
				"providers:\n  boat: {}\n" +
				"workspace_dirs:\n  boat: /home/user\n" +
				"profiles:\n  lean:\n    checkout: shallow\n    machine:\n      boat: { image: " + snapshot + ", size: large }\n" +
				"inventory: ./inventory.yaml\n"
			if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			base := &providertest.Fake{
				Facts: providers.Traits{
					TailnetMode: providers.TailnetKernel,
					Supervisor:  providers.SupervisorSystemd,
					Platform:    "linux/amd64",
				},
			}
			fake := &failingReadinessFake{
				Fake:        base,
				machine:     providers.Machine{ID: "sb_stuck", Provider: boat.Name},
				returnEmpty: tt.returnEmpty,
				err:         errors.New("wait for boat sandbox sb_stuck: entered state error"),
			}
			session, err := Open(cfg, fake, boat.Name, "lean", Platform{})
			if err != nil {
				t.Fatalf("Open = %v", err)
			}
			session.Log = slog.New(slog.DiscardHandler)
			session.Stderr = io.Discard
			session.Token = func(context.Context) (string, error) { return "test-token", nil }

			_, err = session.Create(t.Context(), "ws-stuck", Source{Ref: "main"})
			if err == nil || !strings.Contains(err.Error(), "sb_stuck") {
				t.Fatalf("Create = %v, want error naming sb_stuck", err)
			}
			rec, err := session.Recorded("ws-stuck")
			if err != nil {
				t.Fatalf("Recorded = %v", err)
			}
			if rec.Machine != "sb_stuck" || !rec.Unverified {
				t.Errorf("record = %+v, want Machine=sb_stuck Unverified=true", rec)
			}
		})
	}
}
