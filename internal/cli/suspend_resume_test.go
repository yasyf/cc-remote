package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yasyf/cc-remote/internal/images"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/workspace"
)

func newCLIBoatProvider(t *testing.T, handler http.HandlerFunc) *boat.Provider {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	p, err := boat.New(boat.Config{TTL: boat.DefaultTTL, StateDir: t.TempDir()})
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
	return p
}

func TestSuspendAndResumeMachineEmitSingleLineJSON(t *testing.T) {
	var mu sync.Mutex
	state := "ready"
	var gotStopBody, gotResumeBody map[string]any
	p := newCLIBoatProvider(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/bx_23456789":
			mu.Lock()
			cur := state
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"sandbox": map[string]any{
					"id":                "bx_23456789",
					"name":              "worker",
					"state":             cur,
					"hydrated":          true,
					"snapshotAvailable": true,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/bx_23456789/stop":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			gotStopBody = body
			state = "archived"
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":        true,
				"status":    "archived",
				"operation": map[string]any{"id": "stop_1", "status": "completed"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/bx_23456789/resume":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			gotResumeBody = body
			state = "idle"
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "status": "resuming"})
		default:
			http.NotFound(w, r)
		}
	})

	var suspendOut bytes.Buffer
	if err := runSuspendMachine(t.Context(), p, "bx_23456789", &suspendOut); err != nil {
		t.Fatalf("runSuspendMachine = %v", err)
	}
	if strings.Count(suspendOut.String(), "\n") != 1 {
		t.Fatalf("suspend output = %q, want one JSON line", suspendOut.String())
	}
	var gotSuspend map[string]any
	if err := json.Unmarshal(suspendOut.Bytes(), &gotSuspend); err != nil || len(gotSuspend) != 2 || gotSuspend["machine"] != "bx_23456789" || gotSuspend["state"] != "suspended" {
		t.Fatalf("suspend JSON = %s (%v), want machine=bx_23456789 state=suspended", suspendOut.String(), err)
	}
	mu.Lock()
	stopBody := gotStopBody
	mu.Unlock()
	if req, _ := stopBody["requireDiskRetention"].(bool); !req {
		t.Errorf("stop body = %v, want requireDiskRetention=true", stopBody)
	}

	var resumeOut bytes.Buffer
	if err := runResumeMachine(t.Context(), p, "bx_23456789", &resumeOut); err != nil {
		t.Fatalf("runResumeMachine = %v", err)
	}
	if strings.Count(resumeOut.String(), "\n") != 1 {
		t.Fatalf("resume output = %q, want one JSON line", resumeOut.String())
	}
	var gotResume map[string]any
	if err := json.Unmarshal(resumeOut.Bytes(), &gotResume); err != nil || len(gotResume) != 2 || gotResume["machine"] != "bx_23456789" || gotResume["state"] != "running" {
		t.Fatalf("resume JSON = %s (%v), want machine=bx_23456789 state=running", resumeOut.String(), err)
	}
	mu.Lock()
	resumeBody := gotResumeBody
	mu.Unlock()
	if gotTTL, _ := resumeBody["ttlSeconds"].(float64); int(gotTTL) != int(boat.DefaultTTL.Seconds()) {
		t.Errorf("resume body = %v, want ttlSeconds=%d", resumeBody, int(boat.DefaultTTL.Seconds()))
	}
}

func TestResumeMachineFailsClearlyWhenBoxGoneOrSnapshotExpired(t *testing.T) {
	tests := []struct {
		name      string
		getStatus int
		sandbox   map[string]any
		resumeErr *struct {
			status  int
			code    string
			message string
		}
		wantIs   error
		wantText string
	}{
		{
			name:      "deleted sandbox 404",
			getStatus: http.StatusNotFound,
			wantIs:    providers.ErrNotFound,
			wantText:  "machine not found",
		},
		{
			name:      "expired snapshot in sandbox record",
			getStatus: http.StatusOK,
			sandbox: map[string]any{
				"id":            "bx_expired1",
				"state":         "archived",
				"dataExpiredAt": "2026-12-20T00:00:00Z",
			},
			wantIs:   boat.ErrSnapshotExpired,
			wantText: "snapshot expired or deleted",
		},
		{
			name:      "expired snapshot 409 on resume",
			getStatus: http.StatusOK,
			sandbox: map[string]any{
				"id":    "bx_expired2",
				"state": "archived",
			},
			resumeErr: &struct {
				status  int
				code    string
				message string
			}{
				status:  http.StatusConflict,
				code:    "snapshot_data_expired",
				message: "snapshot data expired after 14 days",
			},
			wantIs:   boat.ErrSnapshotExpired,
			wantText: "snapshot_data_expired",
		},
		{
			name:      "cancelled sandbox",
			getStatus: http.StatusOK,
			sandbox: map[string]any{
				"id":    "bx_gone1234",
				"state": "cancelled",
				"error": "no machine available",
			},
			wantText: "cancelled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id := "bx_missing1"
			if tt.sandbox != nil {
				id, _ = tt.sandbox["id"].(string)
			}
			p := newCLIBoatProvider(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/"+id:
					w.WriteHeader(tt.getStatus)
					if tt.getStatus == http.StatusNotFound {
						_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "status": 404, "code": "not_found", "message": "missing sandbox"})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "sandbox": tt.sandbox})
				case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/"+id+"/resume":
					w.WriteHeader(tt.resumeErr.status)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"ok":      false,
						"status":  tt.resumeErr.status,
						"code":    tt.resumeErr.code,
						"message": tt.resumeErr.message,
					})
				default:
					http.NotFound(w, r)
				}
			})

			var out bytes.Buffer
			err := runResumeMachine(t.Context(), p, id, &out)
			if err == nil {
				t.Fatalf("runResumeMachine(%s) = nil, want error", id)
			}
			if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
				t.Errorf("err = %v, want %v", err, tt.wantIs)
			}
			if !strings.Contains(err.Error(), tt.wantText) {
				t.Errorf("err = %v, want substring %q", err, tt.wantText)
			}
			if out.Len() != 0 {
				t.Errorf("stdout on error = %q, want empty", out.String())
			}
		})
	}
}

func TestSuspendAndResumeMachineRefuseNonBoatProviders(t *testing.T) {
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

	for _, verb := range []string{"suspend", "resume"} {
		t.Run(verb, func(t *testing.T) {
			var out bytes.Buffer
			root := NewRootCmd()
			root.SetArgs([]string{verb, "bx_23456789", "--config", cfgPath})
			root.SetOut(&out)
			root.SetErr(io.Discard)
			err := root.Execute()
			want := verb + " <machine> is only supported on the boat provider, not sprites"
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s on sprites = %v, want %q", verb, err, want)
			}
			if out.Len() != 0 {
				t.Errorf("stdout = %q, want empty", out.String())
			}
		})
	}
}

func TestSuspendAndResumeCLIRouteWorkspaceNamesSeparatelyFromBoatIDs(t *testing.T) {
	dir := t.TempDir()
	invPath := filepath.Join(dir, "inventory.yaml")
	if err := os.WriteFile(invPath, []byte("version: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inv, err := images.Load(invPath)
	if err != nil {
		t.Fatal(err)
	}
	scripts, err := images.Render(inv, "lean", (&boat.Provider{}).Traits().ManagedSystemBins...)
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

	for _, verb := range []string{"suspend", "resume"} {
		t.Run(verb, func(t *testing.T) {
			root := NewRootCmd()
			root.SetArgs([]string{verb, "ws-unrecorded", "--config", cfgPath})
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			err := root.Execute()
			if !errors.Is(err, workspace.ErrNotRecorded) {
				t.Fatalf("%s workspace name = %v, want ErrNotRecorded", verb, err)
			}
		})
	}
}
