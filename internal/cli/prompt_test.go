package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/providertest"
)

func TestPromptStreamsDeltasJSONAndResumesDroppedStream(t *testing.T) {
	var mu sync.Mutex
	var gotReq boat.PromptRequest
	var cursors []string
	streamCalls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sb_1/prompt":
			var decoded boat.PromptRequest
			_ = json.NewDecoder(r.Body).Decode(&decoded)
			mu.Lock()
			gotReq = decoded
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"promptId":       "pr_1",
				"conversationId": "conv_9",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/sb_1/events/stream":
			mu.Lock()
			streamCalls++
			call := streamCalls
			cursors = append(cursors, r.URL.Query().Get("cursor"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/x-ndjson")
			if call == 1 {
				_, _ = fmt.Fprintln(w, `{"type":"text_delta","text":"hello ","cursor":"c1"}`)
				return
			}
			_, _ = fmt.Fprintln(w, `{"type":"text_delta","text":"world","cursor":"c2"}`)
			_, _ = fmt.Fprintln(w, `{"type":"done","cursor":"c3"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p, err := boat.New(boat.Config{TTL: time.Hour, StateDir: t.TempDir()})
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

	var out, notes bytes.Buffer
	req := boat.PromptRequest{Prompt: "say hi", Provider: "claude", Model: "sonnet", ReasoningEffort: "high", New: true}
	if err := runPrompt(t.Context(), p, "sb_1", req, false, &out, &notes); err != nil {
		t.Fatalf("runPrompt text = %v", err)
	}
	if out.String() != "hello world\n" {
		t.Errorf("text stdout = %q, want %q", out.String(), "hello world\n")
	}
	if !strings.Contains(notes.String(), "conversation conv_9") {
		t.Errorf("notes = %q, want conversation id", notes.String())
	}
	if gotReq != req {
		t.Errorf("prompt req = %+v, want %+v", gotReq, req)
	}
	if !slices.Equal(cursors, []string{"", "c1"}) {
		t.Errorf("cursors = %v, want [\"\" \"c1\"]", cursors)
	}

	mu.Lock()
	streamCalls = 0
	cursors = nil
	mu.Unlock()
	var jsonOut bytes.Buffer
	resumeReq := boat.PromptRequest{Prompt: "follow up", Provider: "codex", ConversationID: "conv_9"}
	if err := runPrompt(t.Context(), p, "sb_1", resumeReq, true, &jsonOut, io.Discard); err != nil {
		t.Fatalf("runPrompt json = %v", err)
	}
	if gotReq.New || gotReq.ConversationID != "conv_9" || gotReq.Provider != "codex" {
		t.Errorf("resume req = %+v, want conversationId conv_9 and new=false", gotReq)
	}
	lines := strings.Split(strings.TrimSpace(jsonOut.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], `"hello "`) || !strings.Contains(lines[1], `"world"`) || !strings.Contains(lines[2], `"done"`) {
		t.Errorf("json frames = %q, want 3 raw NDJSON frames", lines)
	}
}

func TestPromptRefusesNonBoatProviders(t *testing.T) {
	if err := runPrompt(t.Context(), &providertest.Fake{}, "m1", boat.PromptRequest{Prompt: "hi"}, false, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "boat") {
		t.Errorf("runPrompt on fake = %v, want boat refusal", err)
	}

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

	root := NewRootCmd()
	root.SetArgs([]string{"prompt", "m1", "--config", cfgPath, "--", "hello"})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "only supported on the boat provider, not sprites") {
		t.Errorf("CLI prompt on sprites = %v, want sprites refusal", err)
	}
}
