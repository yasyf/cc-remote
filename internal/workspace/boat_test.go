package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/images"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/providertest"
	"github.com/yasyf/cc-remote/internal/providers/sprites"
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
	boatTraits := (&boat.Provider{}).Traits()
	scripts, err := images.Render(inv, "lean", boatTraits.ManagedSystemBins...)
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
		cfg.Orca.Keys = nil
		return cfg
	}

	var ranMu sync.Mutex
	var ran []string
	base := &providertest.Fake{
		Facts: boatTraits,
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
			cfg.Orca.Keys = nil
			base := &providertest.Fake{
				Facts: boatTraits,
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

type specCaptureFake struct {
	*providertest.Fake
	mu    sync.Mutex
	specs []providers.Spec
}

func (f *specCaptureFake) Create(ctx context.Context, spec providers.Spec) (providers.Machine, error) {
	f.mu.Lock()
	f.specs = append(f.specs, spec)
	f.mu.Unlock()
	return f.Fake.Create(ctx, spec)
}

func newBoatHTTPFake(t *testing.T) (*boat.Provider, func() []map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var createReqs []map[string]any
	nextID := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"sandboxes": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			var raw map[string]any
			_ = json.NewDecoder(r.Body).Decode(&raw)
			name, _ := raw["name"].(string)
			mu.Lock()
			createReqs = append(createReqs, raw)
			nextID++
			id := fmt.Sprintf("sb_%d", nextID)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sandbox": map[string]any{"id": id, "name": name, "state": "ready", "hydrated": true},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sandboxes/") && strings.HasSuffix(r.URL.Path, "/stream"):
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprint(w, "{\"type\":\"attached\",\"processId\":1}\n{\"type\":\"exit\",\"status\":\"exited\",\"exitCode\":0}\n")
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
			id := strings.TrimPrefix(r.URL.Path, "/sandboxes/")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sandbox": map[string]any{"id": id, "name": id, "state": "ready", "hydrated": true},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/files/upload-url"):
			var body struct {
				Path string `json:"path"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "type": "file.upload_url", "url": srv.URL + "/upload", "method": "PUT", "path": body.Path,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/upload":
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/commands"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "processId": 1})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sshkey"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"machineIp":   "127.0.0.1",
				"sshUser":     "user",
				"sshEndpoint": "127.0.0.1:22",
				"hostKey":     "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMockHostKeyForUnitTest",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	p, err := boat.New(boat.Config{TTL: time.Hour, StateDir: filepath.Join(t.TempDir(), "boat-state")})
	if err != nil {
		t.Fatal(err)
	}
	p.Base = srv.URL
	p.Client = srv.Client()
	p.Token = func() (string, error) { return "boat_test", nil }
	return p, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		out := make([]map[string]any, len(createReqs))
		copy(out, createReqs)
		return out
	}
}

func writeKeyScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertNoSecretInDir(t *testing.T, root string, secrets ...string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, secret := range secrets {
			if strings.Contains(string(raw), secret) {
				t.Errorf("state file %s leaked a key value", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestBoatCreateAndSpareSendAgentKeysToBoatFake(t *testing.T) {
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

	antSecret := "sk-ant-boat-create-sentinel"
	oaiSecret := "sk-oai-boat-create-sentinel"
	antScript := writeKeyScript(t, dir, "anthropic", "printf '"+antSecret+"\\n'")
	oaiScript := writeKeyScript(t, dir, "openai", "printf '"+oaiSecret+"\\n'")

	cfgPath := filepath.Join(dir, "config.yaml")
	body := "repository: https://github.com/example/app\n" +
		"ref: main\n" +
		"provider: boat\n" +
		"profile: lean\n" +
		"state_dir: " + filepath.Join(dir, "state") + "\n" +
		"providers:\n  boat: {}\n" +
		"workspace_dirs:\n  boat: /home/user\n" +
		"orca:\n  keys:\n    anthropic: [" + antScript + "]\n    openai: [" + oaiScript + "]\n" +
		"profiles:\n  lean:\n    checkout: shallow\n    machine:\n      boat: { image: " + snapshot + ", size: large }\n" +
		"inventory: ./inventory.yaml\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	p, reqs := newBoatHTTPFake(t)
	var logBuf, stderrBuf bytes.Buffer
	session, err := Open(cfg, p, boat.Name, "lean", Platform{})
	if err != nil {
		t.Fatal(err)
	}
	session.Log = slog.New(slog.NewTextHandler(&logBuf, nil))
	session.Stderr = &stderrBuf
	session.Token = func(context.Context) (string, error) { return "test-token", nil }

	if _, err := session.Create(t.Context(), "ws-boat", Source{Ref: "main"}); err != nil {
		t.Fatalf("Create = %v", err)
	}
	if _, err := session.CreateSpare(t.Context(), "pool-boat", Source{Ref: "main"}); err != nil {
		t.Fatalf("CreateSpare = %v", err)
	}

	delete(cfg.Orca.Keys, config.KeyOpenAI)
	if _, err := session.Create(t.Context(), "ws-boat-one-key", Source{Ref: "main"}); err != nil {
		t.Fatalf("Create with one key = %v", err)
	}

	if _, err := p.CreateFresh(t.Context(), "builder", "large", nil); err != nil {
		t.Fatalf("CreateFresh = %v", err)
	}

	got := reqs()
	if len(got) != 4 {
		t.Fatalf("create requests = %d, want 4", len(got))
	}
	for i, label := range []string{"workspace create", "pool spare create"} {
		if noEnv, _ := got[i]["noEnv"].(bool); !noEnv {
			t.Errorf("%s noEnv = %v, want true", label, got[i]["noEnv"])
		}
		env, ok := got[i]["env"].(map[string]any)
		if !ok || len(env) != 2 || env["ANTHROPIC_API_KEY"] != antSecret || env["OPENAI_API_KEY"] != oaiSecret {
			t.Errorf("%s did not send both expected keys in env (present=%t count=%d)", label, ok, len(env))
		}
	}
	oneEnv, ok := got[2]["env"].(map[string]any)
	if !ok || len(oneEnv) != 1 || oneEnv["ANTHROPIC_API_KEY"] != antSecret {
		t.Errorf("single-key create did not send only ANTHROPIC_API_KEY (present=%t count=%d)", ok, len(oneEnv))
	}
	if _, hasEnv := got[3]["env"]; hasEnv {
		t.Error("CreateFresh sent env, want none")
	}
	if ttl, ok := got[0]["ttlSeconds"].(float64); !ok || int(ttl) != 3600 {
		t.Errorf("workspace create ttlSeconds = %v, want 3600", got[0]["ttlSeconds"])
	}
	if rawTTL, hasTTL := got[1]["ttlSeconds"]; !hasTTL || rawTTL != nil {
		t.Errorf("pool spare create ttlSeconds = (%v, present=%t), want explicit null", rawTTL, hasTTL)
	}
	if ttl, ok := got[3]["ttlSeconds"].(float64); !ok || int(ttl) != 3600 {
		t.Errorf("CreateFresh ttlSeconds = %v, want 3600", got[3]["ttlSeconds"])
	}

	for _, secret := range []string{antSecret, oaiSecret} {
		if strings.Contains(logBuf.String(), secret) {
			t.Error("logs leaked a key value")
		}
		if strings.Contains(stderrBuf.String(), secret) {
			t.Error("stderr leaked a key value")
		}
	}
	assertNoSecretInDir(t, string(cfg.State()), antSecret, oaiSecret)
}

func TestNonBoatProviderGetsNoEnv(t *testing.T) {
	dir := t.TempDir()
	invPath := filepath.Join(dir, "inventory.yaml")
	if err := os.WriteFile(invPath, []byte("version: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	failing := writeKeyScript(t, dir, "fail", "exit 9")
	cfgPath := filepath.Join(dir, "config.yaml")
	body := "repository: https://github.com/example/app\n" +
		"ref: main\n" +
		"provider: sprites\n" +
		"profile: lean\n" +
		"state_dir: " + filepath.Join(dir, "state") + "\n" +
		"providers:\n  sprites:\n    org: acme\n" +
		"workspace_dirs:\n  sprites: /home/sprite\n" +
		"orca:\n  keys:\n    anthropic: [" + failing + "]\n    openai: [" + failing + "]\n" +
		"profiles:\n  lean:\n    checkout: shallow\n    machine:\n      sprites: {}\n" +
		"inventory: ./inventory.yaml\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	fake := &specCaptureFake{
		Fake: &providertest.Fake{
			Handle: func(string, []string, []byte) providers.Result { return providers.Result{} },
		},
	}
	session, err := Open(cfg, fake, sprites.Name, "lean", Platform{})
	if err != nil {
		t.Fatal(err)
	}
	session.Log = slog.New(slog.DiscardHandler)
	session.Stderr = io.Discard
	session.Token = func(context.Context) (string, error) { return "test-token", nil }

	if _, err := session.Create(t.Context(), "ws-sprites", Source{Ref: "main"}); err != nil {
		t.Fatalf("Create = %v", err)
	}
	if _, err := session.CreateSpare(t.Context(), "pool-sprites", Source{Ref: "main"}); err != nil {
		t.Fatalf("CreateSpare = %v", err)
	}
	if len(fake.specs) != 2 {
		t.Fatalf("create specs = %d, want 2", len(fake.specs))
	}
	for i, spec := range fake.specs {
		if len(spec.Env) != 0 {
			t.Errorf("non-boat create %d sent %d env vars, want none", i, len(spec.Env))
		}
	}
}

func TestBoatCreateFailsWhenKeyCommandFailsWithoutLeakingValue(t *testing.T) {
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

	antSecret := "sk-ant-ok-sentinel"
	oaiSecret := "sk-oai-leaked-sentinel"
	antScript := writeKeyScript(t, dir, "anthropic", "printf '"+antSecret+"\\n'")
	oaiScript := writeKeyScript(t, dir, "openai", "echo '"+oaiSecret+"'; echo '"+oaiSecret+"' >&2; exit 3")

	cfgPath := filepath.Join(dir, "config.yaml")
	body := "repository: https://github.com/example/app\n" +
		"ref: main\n" +
		"provider: boat\n" +
		"profile: lean\n" +
		"state_dir: " + filepath.Join(dir, "state") + "\n" +
		"providers:\n  boat: {}\n" +
		"workspace_dirs:\n  boat: /home/user\n" +
		"orca:\n  keys:\n    anthropic: [" + antScript + "]\n    openai: [" + oaiScript + "]\n" +
		"profiles:\n  lean:\n    checkout: shallow\n    machine:\n      boat: { image: " + snapshot + ", size: large }\n" +
		"inventory: ./inventory.yaml\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	fake := &providertest.Fake{Facts: boatTraits}
	var logBuf, stderrBuf bytes.Buffer
	session, err := Open(cfg, fake, boat.Name, "lean", Platform{})
	if err != nil {
		t.Fatal(err)
	}
	session.Log = slog.New(slog.NewTextHandler(&logBuf, nil))
	session.Stderr = &stderrBuf
	session.Token = func(context.Context) (string, error) { return "test-token", nil }

	_, err = session.Create(t.Context(), "ws-fail", Source{Ref: "main"})
	if err == nil || !strings.Contains(err.Error(), "exit status 3") || !strings.Contains(err.Error(), config.KeyOpenAI) {
		t.Fatalf("Create error = %v, want openai key command exit status 3", err)
	}
	for _, secret := range []string{antSecret, oaiSecret} {
		if strings.Contains(err.Error(), secret) {
			t.Error("Create error leaked a key value")
		}
		if strings.Contains(logBuf.String(), secret) {
			t.Error("logs leaked a key value")
		}
		if strings.Contains(stderrBuf.String(), secret) {
			t.Error("stderr leaked a key value")
		}
	}
	if calls := fake.Calls(); len(calls) != 0 {
		t.Errorf("provider calls after failing key command = %v, want none", calls)
	}
	if _, recErr := session.Recorded("ws-fail"); !errors.Is(recErr, ErrNotRecorded) {
		t.Errorf("Recorded after failing key command = %v, want ErrNotRecorded", recErr)
	}
}

func boatTestConfig(t *testing.T) *config.Config {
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
	cfg.Orca.Keys = nil
	return cfg
}

type hydratingFake struct {
	*providertest.Fake
	mu        sync.Mutex
	hydrated  map[string]bool
	waitCalls int
	waitErr   error
	onWait    func(string)
}

var _ providers.Hydrator = (*hydratingFake)(nil)

func (f *hydratingFake) WaitHydrated(_ context.Context, id string) error {
	f.mu.Lock()
	err := f.waitErr
	onWait := f.onWait
	f.waitCalls++
	f.mu.Unlock()
	if onWait != nil {
		onWait(id)
	}
	if err != nil {
		return err
	}
	f.mu.Lock()
	if f.hydrated == nil {
		f.hydrated = map[string]bool{}
	}
	f.hydrated[id] = true
	f.mu.Unlock()
	return nil
}

func (f *hydratingFake) isHydrated(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hydrated[id]
}

func (f *hydratingFake) resetHydration(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hydrated == nil {
		f.hydrated = map[string]bool{}
	}
	f.hydrated[id] = false
}

func TestBoatProvisionReopenAndRefreshWaitForHydrationBeforeConfigure(t *testing.T) {
	type boxState struct {
		id           string
		name         string
		state        string
		hydrated     bool
		hydratePolls int
		hydrateErr   string
	}
	var mu sync.Mutex
	boxes := map[string]*boxState{}
	nextID := 0
	hydratePolls := 4
	hydrateErr := ""
	var configureHydrated []bool
	preConfigureUnhydrated := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes":
			_ = json.NewEncoder(w).Encode(map[string]any{"sandboxes": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			var raw map[string]any
			_ = json.NewDecoder(r.Body).Decode(&raw)
			name, _ := raw["name"].(string)
			mu.Lock()
			nextID++
			id := fmt.Sprintf("sb_%d", nextID)
			box := &boxState{id: id, name: name, state: "ready", hydrated: false, hydratePolls: hydratePolls, hydrateErr: hydrateErr}
			boxes[id] = box
			resp := map[string]any{"id": box.id, "name": box.name, "state": box.state, "hydrated": box.hydrated}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"sandbox": resp})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sandboxes/") && strings.HasSuffix(r.URL.Path, "/stream"):
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprint(w, "{\"type\":\"attached\",\"processId\":1}\n{\"type\":\"exit\",\"status\":\"exited\",\"exitCode\":0}\n")
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
			id := strings.TrimPrefix(r.URL.Path, "/sandboxes/")
			mu.Lock()
			box, ok := boxes[id]
			if !ok {
				mu.Unlock()
				http.NotFound(w, r)
				return
			}
			if box.state != "archived" && box.hydratePolls > 0 {
				box.hydratePolls--
				if box.hydratePolls == 0 {
					if box.hydrateErr != "" {
						box.state = "error"
					} else {
						box.hydrated = true
					}
				}
			}
			resp := map[string]any{"id": box.id, "name": box.name, "state": box.state, "hydrated": box.hydrated, "error": box.hydrateErr}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"sandbox": resp})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sandboxes/"), "/stop")
			mu.Lock()
			box := boxes[id]
			box.state = "archived"
			box.hydrated = false
			resp := map[string]any{"id": box.id, "name": box.name, "state": box.state, "hydrated": box.hydrated}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"sandbox": resp})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resume"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sandboxes/"), "/resume")
			mu.Lock()
			box := boxes[id]
			box.state = "idle"
			box.hydrated = false
			box.hydratePolls = hydratePolls
			box.hydrateErr = hydrateErr
			resp := map[string]any{"id": box.id, "name": box.name, "state": box.state, "hydrated": box.hydrated}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"sandbox": resp})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/files/upload-url"):
			var body struct {
				Path string `json:"path"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "type": "file.upload_url", "url": srv.URL + "/upload", "method": "PUT", "path": body.Path,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/upload":
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/files"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/commands"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sandboxes/"), "/commands")
			var body struct {
				Command string `json:"command"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			hydrated := boxes[id].hydrated
			if strings.Contains(body.Command, configures) {
				configureHydrated = append(configureHydrated, hydrated)
			} else if !hydrated {
				preConfigureUnhydrated++
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "processId": 1})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sshkey"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"machineIp":   "127.0.0.1",
				"sshUser":     "user",
				"sshEndpoint": "127.0.0.1:22",
				"hostKey":     "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMockHostKeyForUnitTest",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	p, err := boat.New(boat.Config{TTL: time.Hour, StateDir: filepath.Join(t.TempDir(), "boat-state")})
	if err != nil {
		t.Fatal(err)
	}
	p.Base = srv.URL
	p.Client = srv.Client()
	p.Token = func() (string, error) { return "boat_test", nil }
	p.After = func(time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		ch <- time.Now()
		return ch
	}

	session, err := Open(boatTestConfig(t), p, boat.Name, "lean", Platform{})
	if err != nil {
		t.Fatal(err)
	}
	session.Log = slog.New(slog.DiscardHandler)
	session.Stderr = io.Discard
	session.Token = func(context.Context) (string, error) { return "test-token", nil }

	if _, err := session.Create(t.Context(), "ws-boat", Source{Ref: "main"}); err != nil {
		t.Fatalf("Create = %v", err)
	}
	if err := session.Suspend(t.Context(), "ws-boat"); err != nil {
		t.Fatalf("Suspend before Resume = %v", err)
	}
	if _, err := session.Resume(t.Context(), "ws-boat"); err != nil {
		t.Fatalf("Resume = %v", err)
	}
	if err := session.Suspend(t.Context(), "ws-boat"); err != nil {
		t.Fatalf("Suspend before Reuse = %v", err)
	}
	if _, err := session.Reuse(t.Context(), "ws-boat", Source{Ref: "main"}); err != nil {
		t.Fatalf("Reuse = %v", err)
	}

	mu.Lock()
	gotConfigure := slices.Clone(configureHydrated)
	gotPreConfigure := preConfigureUnhydrated
	mu.Unlock()
	if !slices.Equal(gotConfigure, []bool{true, true, true}) {
		t.Fatalf("configure hydrated states across provision, reopen, refresh = %v, want [true true true]", gotConfigure)
	}
	if gotPreConfigure == 0 {
		t.Error("expected commands before configure to run while unhydrated, proving Create and Wake stayed fast")
	}

	if err := session.Suspend(t.Context(), "ws-boat"); err != nil {
		t.Fatalf("Suspend before hydration failure = %v", err)
	}
	mu.Lock()
	hydratePolls = 2
	hydrateErr = "lazy home failed"
	mu.Unlock()
	_, err = session.Resume(t.Context(), "ws-boat")
	var phase *PhaseError
	if !errors.As(err, &phase) || phase.Phase != "configure" || !strings.Contains(err.Error(), "lazy home failed") {
		t.Fatalf("Resume after hydration error = %v, want configure PhaseError naming lazy home failed", err)
	}
	mu.Lock()
	gotConfigureAfterErr := len(configureHydrated)
	mu.Unlock()
	if gotConfigureAfterErr != 3 {
		t.Errorf("configure ran %d times after failed hydration, want 3", gotConfigureAfterErr)
	}
}

func TestConfigureWaitsForHydrationAndSkipsProvidersWithoutHydration(t *testing.T) {
	t.Run("hydrating provider", func(t *testing.T) {
		checkoutSeen := make(chan struct{})
		var checkoutOnce sync.Once
		var cmdMu sync.Mutex
		var configureHydrated []bool
		var fake *hydratingFake
		base := &providertest.Fake{
			Facts: (&boat.Provider{}).Traits(),
			Handle: func(id string, cmd []string, _ []byte) providers.Result {
				joined := strings.Join(cmd, " ")
				if strings.Contains(joined, checkout) {
					checkoutOnce.Do(func() { close(checkoutSeen) })
				}
				if strings.Contains(joined, configures) {
					cmdMu.Lock()
					configureHydrated = append(configureHydrated, fake.isHydrated(id))
					cmdMu.Unlock()
				}
				return providers.Result{}
			},
		}
		fake = &hydratingFake{
			Fake:   base,
			onWait: func(string) { <-checkoutSeen },
		}
		session, err := Open(boatTestConfig(t), fake, boat.Name, "lean", Platform{})
		if err != nil {
			t.Fatal(err)
		}
		session.Log = slog.New(slog.DiscardHandler)
		session.Stderr = io.Discard
		session.Token = func(context.Context) (string, error) { return "test-token", nil }

		if _, err := session.Create(t.Context(), "ws-hyd", Source{Ref: "main"}); err != nil {
			t.Fatalf("Create = %v", err)
		}
		fake.mu.Lock()
		fake.onWait = nil
		fake.mu.Unlock()

		fake.resetHydration("ws-hyd")
		if _, err := session.Resume(t.Context(), "ws-hyd"); err != nil {
			t.Fatalf("Resume = %v", err)
		}

		fake.resetHydration("ws-hyd")
		if _, err := session.Reuse(t.Context(), "ws-hyd", Source{Ref: "main"}); err != nil {
			t.Fatalf("Reuse = %v", err)
		}

		cmdMu.Lock()
		gotConfigure := slices.Clone(configureHydrated)
		cmdMu.Unlock()
		fake.mu.Lock()
		gotWaits := fake.waitCalls
		fake.mu.Unlock()
		if !slices.Equal(gotConfigure, []bool{true, true, true}) || gotWaits != 3 {
			t.Fatalf("configure hydrated = %v, waits = %d; want [true true true], 3", gotConfigure, gotWaits)
		}

		fake.mu.Lock()
		fake.waitErr = errors.New("hydration timed out")
		fake.mu.Unlock()
		for _, tc := range []struct {
			name string
			run  func(context.Context) error
		}{
			{"reopen", func(ctx context.Context) error { _, err := session.Resume(ctx, "ws-hyd"); return err }},
			{"refresh", func(ctx context.Context) error {
				_, err := session.Reuse(ctx, "ws-hyd", Source{Ref: "main"})
				return err
			}},
			{"provision", func(ctx context.Context) error {
				_, err := session.Create(ctx, "ws-hyd-err", Source{Ref: "main"})
				return err
			}},
		} {
			t.Run(tc.name+" hydration error", func(t *testing.T) {
				fake.resetHydration("ws-hyd")
				err := tc.run(t.Context())
				var phase *PhaseError
				if !errors.As(err, &phase) || phase.Phase != "configure" || !strings.Contains(err.Error(), "hydration timed out") {
					t.Fatalf("%s = %v, want configure PhaseError naming hydration timed out", tc.name, err)
				}
			})
		}
		cmdMu.Lock()
		gotConfigureAfterErr := len(configureHydrated)
		cmdMu.Unlock()
		if gotConfigureAfterErr != 3 {
			t.Errorf("configure ran %d times after hydration errors, want 3", gotConfigureAfterErr)
		}
	})

	t.Run("provider without hydration", func(t *testing.T) {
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
			"providers:\n  sprites:\n    org: acme\n" +
			"workspace_dirs:\n  sprites: /home/sprite\n" +
			"profiles:\n  lean:\n    checkout: shallow\n    machine:\n      sprites: {}\n" +
			"inventory: ./inventory.yaml\n"
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		var cmdMu sync.Mutex
		configureCount := 0
		plain := &providertest.Fake{
			Handle: func(_ string, cmd []string, _ []byte) providers.Result {
				if strings.Contains(strings.Join(cmd, " "), configures) {
					cmdMu.Lock()
					configureCount++
					cmdMu.Unlock()
				}
				return providers.Result{}
			},
		}
		if _, ok := providers.Provider(plain).(providers.Hydrator); ok {
			t.Fatal("providertest.Fake unexpectedly implements providers.Hydrator")
		}
		session, err := Open(cfg, plain, sprites.Name, "lean", Platform{})
		if err != nil {
			t.Fatal(err)
		}
		session.Log = slog.New(slog.DiscardHandler)
		session.Stderr = io.Discard
		session.Token = func(context.Context) (string, error) { return "test-token", nil }

		if _, err := session.Create(t.Context(), "ws-plain", Source{Ref: "main"}); err != nil {
			t.Fatalf("Create = %v", err)
		}
		if _, err := session.Resume(t.Context(), "ws-plain"); err != nil {
			t.Fatalf("Resume = %v", err)
		}
		if _, err := session.Reuse(t.Context(), "ws-plain", Source{Ref: "main"}); err != nil {
			t.Fatalf("Reuse = %v", err)
		}
		cmdMu.Lock()
		gotCount := configureCount
		cmdMu.Unlock()
		if gotCount != 3 {
			t.Errorf("configure ran %d times on provider without hydration, want 3", gotCount)
		}
	})
}
