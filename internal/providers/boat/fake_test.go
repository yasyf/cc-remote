package boat_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/providertest"
)

type fakeSandbox struct {
	id           string
	name         string
	state        string
	hydrated     bool
	hydratePolls int
	boxType      string
	labels       map[string]string
	createdAt    time.Time
	archiveAfter time.Time
	hostSigner   ssh.Signer
	hostKey      string
	sshAddr      string
	authorized   map[string]bool
}

type fakeDetached struct {
	mu       sync.Mutex
	cmd      *exec.Cmd
	stdout   bytes.Buffer
	stderr   bytes.Buffer
	done     chan struct{}
	exitCode int
}

type fakeSnapshot struct {
	name     string
	sourceID string
	status   string
	polls    int
}

type fakeDeletion struct {
	id     string
	status string
	polls  int
}

type fakePrompt struct {
	id      string
	convID  string
	frames  []map[string]any
	dropAt  int
	dropped bool
}

type fakeServer struct {
	t      *testing.T
	server *httptest.Server

	mu              sync.Mutex
	token           string
	authStatus      int
	now             time.Time
	nextID          int
	nextPID         int
	sandboxes       map[string]*fakeSandbox
	deletions       map[string]*fakeDeletion
	snapshots       map[string]*fakeSnapshot
	detached        map[string]map[int]*fakeDetached
	prompts         map[string]map[string]*fakePrompt
	createReqs      []map[string]any
	idempotencyKeys []string
	failFast503     int
	rateLimit429    int
	retryAfterSec   int
	hydratePolls    int
	reconnectOnce   bool
	reconnected     bool
	prompt409       bool
	sshListener     net.Listener
	sshSandboxID    string
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	f := &fakeServer{
		t:         t,
		token:     "boat_test_token",
		now:       time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
		sandboxes: map[string]*fakeSandbox{},
		deletions: map[string]*fakeDeletion{},
		snapshots: map[string]*fakeSnapshot{},
		detached:  map[string]map[int]*fakeDetached{},
		prompts:   map[string]map[string]*fakePrompt{},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(func() {
		f.server.Close()
		f.mu.Lock()
		listener := f.sshListener
		f.mu.Unlock()
		if listener != nil {
			_ = listener.Close()
		}
	})
	return f
}

func (f *fakeServer) provider(t *testing.T) (*boat.Provider, *[]time.Duration) {
	t.Helper()
	p, err := boat.New(boat.Config{TTL: boat.DefaultTTL, StateDir: filepath.Join(t.TempDir(), "state")})
	if err != nil {
		t.Fatal(err)
	}
	p.Base = f.server.URL
	p.Client = f.server.Client()
	p.Token = func() (string, error) { return f.token, nil }
	var sleeps []time.Duration
	var sleepMu sync.Mutex
	p.Now = func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.now
	}
	p.After = func(d time.Duration) <-chan time.Time {
		sleepMu.Lock()
		sleeps = append(sleeps, d)
		sleepMu.Unlock()
		ch := make(chan time.Time, 1)
		ch <- f.now.Add(d)
		return ch
	}
	return p, &sleeps
}

func (f *fakeServer) startSSH(t *testing.T, id string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.sshListener = ln
	f.sshSandboxID = id
	f.sandboxes[id].sshAddr = ln.Addr().String()
	f.mu.Unlock()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handleSSHConn(conn)
		}
	}()
}

func (f *fakeServer) handleSSHConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	f.mu.Lock()
	box := f.sandboxes[f.sshSandboxID]
	if box == nil {
		f.mu.Unlock()
		return
	}
	signer := box.hostSigner
	authorized := maps.Clone(box.authorized)
	f.mu.Unlock()
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if authorized[strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))] {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized key")
		},
	}
	cfg.AddHostKey(signer)
	serverConn, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer func() { _ = serverConn.Close() }()
	go func() {
		for req := range reqs {
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		}
	}()
	for ch := range chans {
		_ = ch.Reject(ssh.UnknownChannelType, "test")
	}
}

func newHostKey(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeErr(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"ok":      false,
		"status":  status,
		"code":    code,
		"message": message,
		"error":   map[string]any{"code": code, "message": message, "status": status},
	})
}

func (f *fakeServer) sandboxJSON(box *fakeSandbox) map[string]any {
	return map[string]any{
		"id":           box.id,
		"name":         box.name,
		"state":        box.state,
		"hydrated":     box.hydrated,
		"type":         box.boxType,
		"labels":       box.labels,
		"createdAt":    box.createdAt,
		"updatedAt":    box.createdAt,
		"archiveAfter": box.archiveAfter,
	}
}

func (f *fakeServer) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	authStatus := f.authStatus
	wantToken := f.token
	f.mu.Unlock()
	if authStatus != 0 {
		writeErr(w, authStatus, "unauthorized", "invalid key")
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+wantToken {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "missing bearer token")
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.Split(path, "/")

	switch {
	case len(parts) == 1 && parts[0] == "sandboxes" && r.Method == http.MethodGet:
		f.handleListSandboxes(w, r)
	case len(parts) == 1 && parts[0] == "sandboxes" && r.Method == http.MethodPost:
		f.handleCreateSandbox(w, r)
	case len(parts) == 2 && parts[0] == "sandboxes" && r.Method == http.MethodGet:
		f.handleGetSandbox(w, parts[1])
	case len(parts) == 2 && parts[0] == "sandboxes" && r.Method == http.MethodPatch:
		f.handlePatchSandbox(w, r, parts[1])
	case len(parts) == 2 && parts[0] == "sandboxes" && r.Method == http.MethodDelete:
		f.handleDeleteSandbox(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "sandboxes" && parts[2] == "stop" && r.Method == http.MethodPost:
		f.handleStopSandbox(w, parts[1])
	case len(parts) == 3 && parts[0] == "sandboxes" && parts[2] == "resume" && r.Method == http.MethodPost:
		f.handleResumeSandbox(w, parts[1])
	case len(parts) == 3 && parts[0] == "sandboxes" && parts[2] == "sshkey" && r.Method == http.MethodPost:
		f.handleSSHKey(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "sandboxes" && parts[2] == "commands" && r.Method == http.MethodPost:
		f.handleCommands(w, r, parts[1])
	case len(parts) == 4 && parts[0] == "sandboxes" && parts[2] == "commands" && r.Method == http.MethodDelete:
		f.handleKillCommand(w, parts[1], parts[3])
	case len(parts) == 5 && parts[0] == "sandboxes" && parts[2] == "commands" && parts[4] == "stream" && r.Method == http.MethodGet:
		f.handleAttachStream(w, r, parts[1], parts[3])
	case len(parts) == 3 && parts[0] == "sandboxes" && parts[2] == "prompt" && r.Method == http.MethodPost:
		f.handlePrompt(w, r, parts[1])
	case len(parts) == 4 && parts[0] == "sandboxes" && parts[2] == "events" && parts[3] == "stream" && r.Method == http.MethodGet:
		f.handleEventsStream(w, r, parts[1])
	case len(parts) == 2 && parts[0] == "deletion-operations" && r.Method == http.MethodGet:
		f.handleDeletionOp(w, parts[1])
	case len(parts) == 1 && parts[0] == "saved-snapshots" && r.Method == http.MethodPost:
		f.handleSaveSnapshot(w, r)
	case len(parts) == 2 && parts[0] == "saved-snapshots" && r.Method == http.MethodGet:
		f.handleGetSnapshot(w, parts[1])
	default:
		writeErr(w, http.StatusNotFound, "not_found", r.Method+" "+r.URL.Path)
	}
}

func (f *fakeServer) handleListSandboxes(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	nameFilter := r.URL.Query().Get("name")
	wantLabels := map[string]string{}
	for _, entry := range r.URL.Query()["label"] {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			wantLabels[k] = v
		}
	}
	ids := slices.Sorted(maps.Keys(f.sandboxes))
	matched := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		box := f.sandboxes[id]
		if nameFilter != "" && box.name != nameFilter {
			continue
		}
		ok := true
		for k, v := range wantLabels {
			if box.labels[k] != v {
				ok = false
				break
			}
		}
		if ok {
			matched = append(matched, f.sandboxJSON(box))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"sandboxes": matched,
		"pageInfo":  map[string]any{"hasMore": false, "nextCursor": ""},
	})
}

func (f *fakeServer) handleCreateSandbox(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createReqs = append(f.createReqs, body)
	f.idempotencyKeys = append(f.idempotencyKeys, r.Header.Get("Idempotency-Key"))
	if f.rateLimit429 > 0 {
		f.rateLimit429--
		if f.retryAfterSec > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(f.retryAfterSec))
		}
		writeErr(w, http.StatusTooManyRequests, "rate_limited", "slow down")
		return
	}
	if f.failFast503 > 0 {
		if ff, _ := body["failFast"].(bool); ff {
			f.failFast503--
			writeErr(w, http.StatusServiceUnavailable, "no_ready_machine", "no warm machine")
			return
		}
	}
	f.nextID++
	id := fmt.Sprintf("bx_%04d", f.nextID)
	name, _ := body["name"].(string)
	boxType, _ := body["type"].(string)
	ttl := int(boat.DefaultTTL.Seconds())
	if rawTTL, ok := body["ttlSeconds"].(float64); ok && rawTTL > 0 {
		ttl = int(rawTTL)
	}
	labels := map[string]string{}
	if rawLabels, ok := body["labels"].(map[string]any); ok {
		for k, v := range rawLabels {
			if s, ok := v.(string); ok {
				labels[k] = s
			}
		}
	}
	signer, hostKey := newHostKey(f.t)
	state := "ready"
	hydrated := true
	if f.hydratePolls > 0 {
		state = "provisioning"
		hydrated = false
	}
	box := &fakeSandbox{
		id:           id,
		name:         name,
		state:        state,
		hydrated:     hydrated,
		hydratePolls: f.hydratePolls,
		boxType:      boxType,
		labels:       labels,
		createdAt:    f.now,
		archiveAfter: f.now.Add(time.Duration(ttl) * time.Second),
		hostSigner:   signer,
		hostKey:      hostKey,
		authorized:   map[string]bool{},
	}
	f.sandboxes[id] = box
	f.detached[id] = map[int]*fakeDetached{}
	f.prompts[id] = map[string]*fakePrompt{}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":         true,
		"status":     "provisioning",
		"ttlSeconds": ttl,
		"sandbox":    f.sandboxJSON(box),
	})
}

func (f *fakeServer) handleGetSandbox(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	box, ok := f.sandboxes[id]
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	if box.hydratePolls > 0 {
		box.hydratePolls--
		if box.hydratePolls == 1 {
			box.state = "ready"
			box.hydrated = false
		} else if box.hydratePolls == 0 {
			box.state = "ready"
			box.hydrated = true
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sandbox": f.sandboxJSON(box)})
}

func (f *fakeServer) handlePatchSandbox(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		TTLSeconds int `json:"ttlSeconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	box, ok := f.sandboxes[id]
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	box.archiveAfter = f.now.Add(time.Duration(body.TTLSeconds) * time.Second)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sandbox": f.sandboxJSON(box)})
}

func (f *fakeServer) handleDeleteSandbox(w http.ResponseWriter, r *http.Request, id string) {
	if r.Header.Get("X-Ascii-Confirm-Delete") != id {
		writeErr(w, http.StatusBadRequest, "missing_confirm", "missing X-Ascii-Confirm-Delete")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sandboxes[id]; !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	delete(f.sandboxes, id)
	opID := "bdop_" + strings.Repeat("a", 32-len(id)) + strings.ReplaceAll(id, "_", "0")
	op := &fakeDeletion{id: opID, status: "pending", polls: 1}
	f.deletions[opID] = op
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":        true,
		"operation": map[string]any{"id": op.id, "status": op.status, "stage": "removing"},
	})
}

func (f *fakeServer) handleDeletionOp(w http.ResponseWriter, opID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	op, ok := f.deletions[opID]
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing operation")
		return
	}
	if op.polls > 0 {
		op.polls--
	}
	if op.polls == 0 {
		op.status = "completed"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"operation": map[string]any{"id": op.id, "status": op.status, "stage": op.status},
	})
}

func (f *fakeServer) handleStopSandbox(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	box, ok := f.sandboxes[id]
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	box.state = "archived"
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "sandbox": f.sandboxJSON(box)})
}

func (f *fakeServer) handleResumeSandbox(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	box, ok := f.sandboxes[id]
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	signer, hostKey := newHostKey(f.t)
	box.hostSigner = signer
	box.hostKey = hostKey
	box.state = "ready"
	box.hydrated = true
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "sandbox": f.sandboxJSON(box)})
}

func (f *fakeServer) handleSSHKey(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	box, ok := f.sandboxes[id]
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	box.authorized[strings.TrimSpace(body.Key)] = true
	resp := map[string]any{
		"ok":        true,
		"success":   true,
		"machineIp": "203.0.113.10",
		"sshUser":   "user",
		"hostKey":   box.hostKey,
	}
	if box.sshAddr != "" {
		resp["sshEndpoint"] = box.sshAddr
	}
	writeJSON(w, http.StatusOK, resp)
}

func (f *fakeServer) handleCommands(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Command  string `json:"command"`
		Stdin    string `json:"stdin"`
		Stream   bool   `json:"stream"`
		Detached bool   `json:"detached"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	f.mu.Lock()
	if _, ok := f.sandboxes[id]; !ok {
		f.mu.Unlock()
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	if body.Detached {
		f.nextPID++
		pid := f.nextPID
		proc := &fakeDetached{done: make(chan struct{})}
		cmd := exec.Command("sh", "-c", body.Command)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if body.Stdin != "" {
			cmd.Stdin = strings.NewReader(body.Stdin)
		}
		proc.cmd = cmd
		cmd.Stdout = &lockedWriter{mu: &proc.mu, buf: &proc.stdout}
		cmd.Stderr = &lockedWriter{mu: &proc.mu, buf: &proc.stderr}
		if err := cmd.Start(); err != nil {
			f.mu.Unlock()
			writeErr(w, http.StatusInternalServerError, "start_failed", err.Error())
			return
		}
		f.detached[id][pid] = proc
		f.mu.Unlock()
		go func() {
			err := cmd.Wait()
			proc.mu.Lock()
			if err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) {
					proc.exitCode = exitErr.ExitCode()
				} else {
					proc.exitCode = 1
				}
			}
			proc.mu.Unlock()
			close(proc.done)
		}()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "success": true, "processId": pid, "pid": cmd.Process.Pid})
		return
	}
	f.mu.Unlock()

	cmd := exec.CommandContext(r.Context(), "sh", "-c", body.Command)
	if body.Stdin != "" {
		cmd.Stdin = strings.NewReader(body.Stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			writeErr(w, http.StatusInternalServerError, "exec_failed", err.Error())
			return
		}
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	_ = enc.Encode(map[string]any{"type": "started", "commandId": "cmd_test"})
	if outBuf.Len() > 0 {
		_ = enc.Encode(map[string]any{"type": "stdout", "data": outBuf.String()})
	}
	if errBuf.Len() > 0 {
		_ = enc.Encode(map[string]any{"type": "stderr", "data": errBuf.String()})
	}
	_ = enc.Encode(map[string]any{"type": "exit", "exitCode": exitCode, "success": exitCode == 0})
}

func (f *fakeServer) handleAttachStream(w http.ResponseWriter, r *http.Request, id, rawPID string) {
	pid, err := strconv.Atoi(rawPID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_pid", err.Error())
		return
	}
	stdoutOff, _ := strconv.Atoi(r.URL.Query().Get("stdoutOffset"))
	stderrOff, _ := strconv.Atoi(r.URL.Query().Get("stderrOffset"))
	f.mu.Lock()
	procs, ok := f.detached[id]
	var proc *fakeDetached
	if ok {
		proc = procs[pid]
	}
	reconnect := f.reconnectOnce && !f.reconnected
	if reconnect {
		f.reconnected = true
	}
	f.mu.Unlock()
	if proc == nil {
		writeErr(w, http.StatusNotFound, "not_found", "missing process")
		return
	}
	<-proc.done
	proc.mu.Lock()
	outBytes := proc.stdout.Bytes()
	errBytes := proc.stderr.Bytes()
	exitCode := proc.exitCode
	proc.mu.Unlock()

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	_ = enc.Encode(map[string]any{"type": "attached", "processId": pid, "stdoutOffset": stdoutOff, "stderrOffset": stderrOff})
	_ = enc.Encode(map[string]any{"type": "heartbeat"})
	if stdoutOff < len(outBytes) {
		chunk := outBytes[stdoutOff:]
		if reconnect && len(chunk) > 2 {
			half := len(chunk) / 2
			_ = enc.Encode(map[string]any{"type": "stdout", "data": string(chunk[:half]), "nextOffset": stdoutOff + half})
			_ = enc.Encode(map[string]any{"type": "reconnect", "stdoutOffset": stdoutOff + half, "stderrOffset": stderrOff})
			return
		}
		_ = enc.Encode(map[string]any{"type": "stdout", "data": string(chunk), "nextOffset": len(outBytes)})
	}
	if stderrOff < len(errBytes) {
		_ = enc.Encode(map[string]any{"type": "stderr", "data": string(errBytes[stderrOff:]), "nextOffset": len(errBytes)})
	}
	_ = enc.Encode(map[string]any{"type": "exit", "status": "exited", "exitCode": exitCode, "stdoutOffset": len(outBytes), "stderrOffset": len(errBytes)})
}

func (f *fakeServer) handleKillCommand(w http.ResponseWriter, id, rawPID string) {
	pid, err := strconv.Atoi(rawPID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_pid", err.Error())
		return
	}
	f.mu.Lock()
	var proc *fakeDetached
	if procs, ok := f.detached[id]; ok {
		proc = procs[pid]
	}
	f.mu.Unlock()
	if proc == nil {
		writeErr(w, http.StatusNotFound, "not_found", "missing process")
		return
	}
	if proc.cmd.Process != nil {
		_ = syscall.Kill(-proc.cmd.Process.Pid, syscall.SIGKILL)
	}
	<-proc.done
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (f *fakeServer) handleSaveSnapshot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SandboxID string `json:"sandboxId"`
		Name      string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sandboxes[body.SandboxID]; !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	snap := &fakeSnapshot{name: body.Name, sourceID: body.SandboxID, status: "saving", polls: 1}
	f.snapshots[body.Name] = snap
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":       true,
		"status":   "saving",
		"snapshot": map[string]any{"name": snap.name, "status": snap.status, "sourceSandboxId": snap.sourceID},
	})
}

func (f *fakeServer) handleGetSnapshot(w http.ResponseWriter, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap, ok := f.snapshots[name]
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing snapshot")
		return
	}
	if snap.polls > 0 {
		snap.polls--
	}
	if snap.polls == 0 {
		snap.status = "ready"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"snapshot": map[string]any{"name": snap.name, "status": snap.status, "sourceSandboxId": snap.sourceID, "snapshotId": "snap_1"},
	})
}

func (f *fakeServer) handlePrompt(w http.ResponseWriter, r *http.Request, id string) {
	var body boat.PromptRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sandboxes[id]; !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	if f.prompt409 {
		writeErr(w, http.StatusConflict, "provider_not_configured", "missing api key")
		return
	}
	convID := body.ConversationID
	if convID == "" {
		convID = "conv_1"
	}
	pr := &fakePrompt{
		id:     "prm_1",
		convID: convID,
		dropAt: 2,
		frames: []map[string]any{
			{"type": "text_delta", "promptId": "prm_1", "text": "hello ", "cursor": "c1"},
			{"type": "event", "promptId": "prm_1", "cursor": "c2"},
			{"type": "text_delta", "promptId": "prm_1", "text": "world", "cursor": "c3"},
			{"type": "done", "promptId": "prm_1", "cursor": "c4"},
		},
	}
	f.prompts[id][pr.id] = pr
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "promptId": pr.id, "conversationId": pr.convID})
}

func (f *fakeServer) handleEventsStream(w http.ResponseWriter, r *http.Request, id string) {
	promptID := r.URL.Query().Get("promptId")
	cursor := r.URL.Query().Get("cursor")
	f.mu.Lock()
	var pr *fakePrompt
	if byID, ok := f.prompts[id]; ok {
		pr = byID[promptID]
	}
	f.mu.Unlock()
	if pr == nil {
		writeErr(w, http.StatusNotFound, "not_found", "missing prompt")
		return
	}
	start := 0
	if cursor != "" {
		for i, frame := range pr.frames {
			if c, _ := frame["cursor"].(string); c == cursor {
				start = i + 1
				break
			}
		}
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	for i := start; i < len(pr.frames); i++ {
		f.mu.Lock()
		drop := !pr.dropped && i == pr.dropAt
		if drop {
			pr.dropped = true
		}
		f.mu.Unlock()
		if drop {
			return
		}
		_ = enc.Encode(pr.frames[i])
	}
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func TestContract(t *testing.T) {
	providertest.Run(t, func(t *testing.T) providertest.Harness {
		f := newFakeServer(t)
		p, _ := f.provider(t)
		return providertest.Harness{
			Provider: p,
			Spec: func(name string, labels map[string]string) providers.Spec {
				return providers.Spec{
					Name:   name,
					Image:  "cc-remote-lean-0123456789abcdef",
					Size:   "large",
					Labels: labels,
				}
			},
			TracksState: true,
			Suspends:    true,
		}
	})
}

func TestCheckAuthGuidance(t *testing.T) {
	f := newFakeServer(t)
	p, _ := f.provider(t)
	if err := p.Check(t.Context()); err != nil {
		t.Fatalf("Check with valid key = %v", err)
	}
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		f.mu.Lock()
		f.authStatus = status
		f.mu.Unlock()
		err := p.Check(t.Context())
		if err == nil || !strings.Contains(err.Error(), "boat api-key create cc-remote --preset ci") || !strings.Contains(err.Error(), "cc-remote-boat-api-key") {
			t.Errorf("Check(%d) = %v, want key creation and keychain guidance", status, err)
		}
	}
}

func TestValidateSpec(t *testing.T) {
	f := newFakeServer(t)
	p, _ := f.provider(t)
	for _, size := range []string{"small", "default", "large", "xlarge"} {
		if err := p.ValidateSpec(providers.Spec{Image: "cc-remote-lean-0123456789abcdef", Size: size}); err != nil {
			t.Errorf("ValidateSpec(size=%s) = %v", size, err)
		}
	}
	for _, tt := range []struct {
		name string
		spec providers.Spec
		want string
	}{
		{"missing image", providers.Spec{Size: "large"}, "saved snapshot name"},
		{"bad image", providers.Spec{Image: "Bad_Name", Size: "large"}, "snapshot name"},
		{"bad size", providers.Spec{Image: "cc-remote-lean-0123456789abcdef", Size: "huge"}, "must be one of"},
		{"region set", providers.Spec{Image: "cc-remote-lean-0123456789abcdef", Size: "large", Region: "us-east"}, "does not take a region"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := p.ValidateSpec(tt.spec); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("ValidateSpec = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestCreateRetriesFailFastAndRateLimitAndPollsHydration(t *testing.T) {
	f := newFakeServer(t)
	f.failFast503 = 1
	f.rateLimit429 = 1
	f.retryAfterSec = 3
	f.hydratePolls = 2
	p, sleeps := f.provider(t)

	machine, err := p.Create(t.Context(), providers.Spec{
		Name:   "alpha",
		Image:  "cc-remote-lean-0123456789abcdef",
		Size:   "large",
		Labels: map[string]string{"cc-remote/workspace": "alpha"},
	})
	if err != nil {
		t.Fatalf("Create = %v", err)
	}
	if machine.State != providers.StateRunning || machine.Deadline.IsZero() {
		t.Errorf("machine = %+v, want running with deadline", machine)
	}
	if len(f.createReqs) != 3 {
		t.Fatalf("create attempts = %d, want 3 (429, 503 failFast, fallback)", len(f.createReqs))
	}
	if ff, _ := f.createReqs[1]["failFast"].(bool); !ff {
		t.Errorf("second create failFast = %v, want true", f.createReqs[1]["failFast"])
	}
	if _, hasFF := f.createReqs[2]["failFast"]; hasFF {
		t.Errorf("retry after 503 kept failFast: %v", f.createReqs[2])
	}
	if mon, ok := f.createReqs[2]["monitoring"].(bool); !ok || mon {
		t.Errorf("monitoring = %v, want false", f.createReqs[2]["monitoring"])
	}
	if noEnv, _ := f.createReqs[2]["noEnv"].(bool); !noEnv {
		t.Errorf("noEnv = %v, want true", f.createReqs[2]["noEnv"])
	}
	if f.idempotencyKeys[0] == "" || f.idempotencyKeys[1] == f.idempotencyKeys[2] {
		t.Errorf("idempotency keys = %q, want non-empty and fresh on failFast retry", f.idempotencyKeys)
	}
	if !slices.Contains(*sleeps, 3*time.Second) {
		t.Errorf("sleeps = %v, want Retry-After 3s", *sleeps)
	}
}

func TestExtend(t *testing.T) {
	f := newFakeServer(t)
	p, _ := f.provider(t)
	machine, err := p.Create(t.Context(), providers.Spec{Name: "alpha", Image: "cc-remote-lean-0123456789abcdef", Size: "large"})
	if err != nil {
		t.Fatal(err)
	}
	deadline, err := p.Extend(t.Context(), machine.ID, 4*time.Hour)
	if err != nil {
		t.Fatalf("Extend = %v", err)
	}
	if want := f.now.Add(4 * time.Hour); !deadline.Equal(want) {
		t.Errorf("Extend deadline = %v, want %v", deadline, want)
	}
	if _, err := p.Extend(t.Context(), machine.ID, 0); err == nil {
		t.Error("Extend(0) succeeded, want error")
	}
}

func TestAccessAndTunnelRepinHostKeyOnResume(t *testing.T) {
	f := newFakeServer(t)
	p, _ := f.provider(t)
	machine, err := p.Create(t.Context(), providers.Spec{Name: "alpha", Image: "cc-remote-lean-0123456789abcdef", Size: "large"})
	if err != nil {
		t.Fatal(err)
	}
	f.startSSH(t, machine.ID)

	firstAccess, err := p.Access(t.Context(), machine.ID)
	if err != nil {
		t.Fatalf("first Access = %v", err)
	}
	firstKnown, err := os.ReadFile(firstAccess.SSH.HostKeyPolicy.KnownHostsFile)
	if err != nil {
		t.Fatal(err)
	}
	tun1, err := p.Tunnel(t.Context(), machine.ID)
	if err != nil {
		t.Fatalf("first Tunnel = %v", err)
	}
	_ = tun1.Close()

	if err := p.Suspend(t.Context(), machine.ID); err != nil {
		t.Fatal(err)
	}
	if err := p.Wake(t.Context(), machine.ID); err != nil {
		t.Fatal(err)
	}

	secondAccess, err := p.Access(t.Context(), machine.ID)
	if err != nil {
		t.Fatalf("second Access = %v", err)
	}
	secondKnown, err := os.ReadFile(secondAccess.SSH.HostKeyPolicy.KnownHostsFile)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(firstKnown, secondKnown) {
		t.Errorf("known_hosts did not update after resume: %s", secondKnown)
	}
	tun2, err := p.Tunnel(t.Context(), machine.ID)
	if err != nil {
		t.Fatalf("Tunnel after host key rotation = %v", err)
	}
	_ = tun2.Close()
}

func TestDetachAttachOffsetReconnectAndKill(t *testing.T) {
	f := newFakeServer(t)
	f.reconnectOnce = true
	p, _ := f.provider(t)
	machine, err := p.Create(t.Context(), providers.Spec{Name: "alpha", Image: "cc-remote-lean-0123456789abcdef", Size: "large"})
	if err != nil {
		t.Fatal(err)
	}
	pid, err := p.Detach(t.Context(), machine.ID, []string{"sh", "-c", "printf '0123456789'; exit 7"}, nil)
	if err != nil {
		t.Fatalf("Detach = %v", err)
	}
	var full bytes.Buffer
	code, err := p.Attach(t.Context(), machine.ID, pid, 0, &full)
	if err != nil || code != 7 || full.String() != "0123456789" {
		t.Fatalf("Attach(0) = code %d, out %q, err %v; want 7, 0123456789", code, full.String(), err)
	}
	var tail bytes.Buffer
	code, err = p.Attach(t.Context(), machine.ID, pid, 4, &tail)
	if err != nil || code != 7 || tail.String() != "456789" {
		t.Fatalf("Attach(4) = code %d, out %q, err %v; want 7, 456789", code, tail.String(), err)
	}
	sleeper, err := p.Detach(t.Context(), machine.ID, []string{"sleep", "60"}, nil)
	if err != nil {
		t.Fatalf("Detach(sleep) = %v", err)
	}
	if err := p.Kill(t.Context(), machine.ID, sleeper); err != nil {
		t.Fatalf("Kill = %v", err)
	}
}

func TestCreateFreshAndSaveSnapshot(t *testing.T) {
	f := newFakeServer(t)
	p, _ := f.provider(t)
	machine, err := p.CreateFresh(t.Context(), "builder", "large", map[string]string{"cc-remote/build": "lean"})
	if err != nil {
		t.Fatalf("CreateFresh = %v", err)
	}
	if _, hasFrom := f.createReqs[0]["from"]; hasFrom {
		t.Errorf("CreateFresh sent from: %v", f.createReqs[0])
	}
	snap, err := p.SaveSnapshot(t.Context(), machine.ID, "cc-remote-lean-0123456789abcdef")
	if err != nil {
		t.Fatalf("SaveSnapshot = %v", err)
	}
	if snap.Status != "ready" || snap.Name != "cc-remote-lean-0123456789abcdef" {
		t.Errorf("snapshot = %+v, want ready", snap)
	}
}

func TestPromptStreamsAndResumesCursor(t *testing.T) {
	f := newFakeServer(t)
	p, _ := f.provider(t)
	machine, err := p.Create(t.Context(), providers.Spec{Name: "alpha", Image: "cc-remote-lean-0123456789abcdef", Size: "large"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.Prompt(t.Context(), machine.ID, boat.PromptRequest{Prompt: "say hi", Provider: "claude"})
	if err != nil {
		t.Fatalf("Prompt = %v", err)
	}
	var text strings.Builder
	var frameTypes []string
	if err := p.StreamPrompt(t.Context(), machine.ID, resp.PromptID, func(frame boat.PromptFrame) error {
		frameTypes = append(frameTypes, frame.Type)
		if frame.Type == "text_delta" {
			text.WriteString(frame.Text)
		}
		return nil
	}); err != nil {
		t.Fatalf("StreamPrompt = %v", err)
	}
	if text.String() != "hello world" {
		t.Errorf("streamed text = %q, want %q", text.String(), "hello world")
	}
	if !reflect.DeepEqual(frameTypes, []string{"text_delta", "event", "text_delta", "done"}) {
		t.Errorf("frameTypes = %v", frameTypes)
	}

	f.mu.Lock()
	f.prompt409 = true
	f.mu.Unlock()
	if _, err := p.Prompt(t.Context(), machine.ID, boat.PromptRequest{Prompt: "hi", Provider: "claude"}); err == nil || !strings.Contains(err.Error(), "ANTHROPIC_API_KEY") {
		t.Errorf("Prompt(409) = %v, want credential guidance", err)
	}
}

func TestTokenFromEnv(t *testing.T) {
	f := newFakeServer(t)
	p, _ := f.provider(t)
	p.Token = nil
	t.Setenv("BOAT_API_KEY", f.token)
	if err := p.Check(t.Context()); err != nil {
		t.Fatalf("Check with BOAT_API_KEY = %v", err)
	}
}
