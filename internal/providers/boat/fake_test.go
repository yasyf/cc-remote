package boat_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/providertest"
)

type fakeStopOp struct {
	id     string
	status string
	errMsg string
}

type fakeAPIError struct {
	status  int
	code    string
	message string
}

type fakeSandbox struct {
	id                string
	name              string
	state             string
	readyState        string
	readyPolls        int
	hydrated          bool
	hydratePolls      int
	boxType           string
	labels            map[string]string
	createdAt         time.Time
	archiveAfter      time.Time
	dataExpiredAt     time.Time
	snapshots         *bool
	snapshotAvailable *bool
	stopOp            *fakeStopOp
	stopPolls         int
	stopFinalStatus   string
	stopFinalError    string
	stopFinalState    string
	hostSigner        ssh.Signer
	hostKey           string
	sshAddr           string
	authorized        map[string]bool
	errMsg            string
}

type fakeDetached struct {
	mu        sync.Mutex
	cmd       *exec.Cmd
	stdout    bytes.Buffer
	stderr    bytes.Buffer
	done      chan struct{}
	exitCode  int
	status    string
	noCode    bool
	signal    string
	oomKilled bool
}

type fakeSnapshot struct {
	name     string
	sourceID string
	status   string
	polls    int
}

type fakePrompt struct {
	id      string
	convID  string
	frames  []map[string]any
	dropAt  int
	dropped bool
}

type fakeServer struct {
	server *httptest.Server

	mu                sync.Mutex
	token             string
	authStatus        int
	now               time.Time
	nextID            int
	nextPID           int
	sandboxes         map[string]*fakeSandbox
	snapshots         map[string]*fakeSnapshot
	detached          map[string]map[int]*fakeDetached
	prompts           map[string]map[string]*fakePrompt
	createReqs        []map[string]any
	idempotencyKeys   []string
	failFast503       int
	rateLimit429      int
	retryAfterSec     int
	readyPolls        int
	readyState        string
	readyError        string
	hydratePolls      int
	hydrateError      string
	stopHydrated      []bool
	saveHydrated      []bool
	reconnectOnce     bool
	reconnected       bool
	prompt409         bool
	promptStatus      string
	sshListener       net.Listener
	sshSandboxID      string
	uploadDir         string
	uploads           map[string]string
	uploadPaths       []string
	uploadBytes       []int
	uploadAuthHeaders []string
	commandReqs       []map[string]any
	stopReqs          []map[string]any
	resumeReqs        []map[string]any
	stopErr           *fakeAPIError
	resumeErr         *fakeAPIError
	statusTailBytes   []string
	killedPIDs        []int
	attachScript      func(w http.ResponseWriter, r *http.Request, id string, pid, stdoutOff, stderrOff int) bool
	uploadScript      func(w http.ResponseWriter, r *http.Request) bool
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	f := &fakeServer{
		token:     "boat_test_token",
		now:       time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
		sandboxes: map[string]*fakeSandbox{},
		snapshots: map[string]*fakeSnapshot{},
		detached:  map[string]map[int]*fakeDetached{},
		prompts:   map[string]map[string]*fakePrompt{},
		uploadDir: t.TempDir(),
		uploads:   map[string]string{},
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
		f.mu.Lock()
		next := f.now.Add(d)
		f.mu.Unlock()
		ch := make(chan time.Time, 1)
		ch <- next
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

func newHostKey() (ssh.Signer, string) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		panic(err)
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
	out := map[string]any{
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
	if box.errMsg != "" {
		out["error"] = box.errMsg
	}
	if !box.dataExpiredAt.IsZero() {
		out["dataExpiredAt"] = box.dataExpiredAt
	}
	if box.snapshots != nil {
		out["snapshots"] = *box.snapshots
	}
	if box.snapshotAvailable != nil {
		out["snapshotAvailable"] = *box.snapshotAvailable
	}
	if box.stopOp != nil {
		stop := map[string]any{
			"id":     box.stopOp.id,
			"status": box.stopOp.status,
		}
		if box.stopOp.errMsg != "" {
			stop["error"] = box.stopOp.errMsg
		}
		out["stop"] = stop
	}
	return out
}

func (f *fakeServer) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.Split(path, "/")
	if len(parts) == 2 && parts[0] == "uploads" && r.Method == http.MethodPut {
		f.handleUploadPut(w, r, parts[1])
		return
	}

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
		f.handleStopSandbox(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "sandboxes" && parts[2] == "resume" && r.Method == http.MethodPost:
		f.handleResumeSandbox(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "sandboxes" && parts[2] == "sshkey" && r.Method == http.MethodPost:
		f.handleSSHKey(w, r, parts[1])
	case len(parts) == 4 && parts[0] == "sandboxes" && parts[2] == "files" && parts[3] == "upload-url" && r.Method == http.MethodPost:
		f.handleUploadURL(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "sandboxes" && parts[2] == "files" && r.Method == http.MethodDelete:
		f.handleDeleteFile(w, r, parts[1])
	case len(parts) == 3 && parts[0] == "sandboxes" && parts[2] == "commands" && r.Method == http.MethodPost:
		f.handleCommands(w, r, parts[1])
	case len(parts) == 4 && parts[0] == "sandboxes" && parts[2] == "commands" && r.Method == http.MethodGet:
		f.handleGetCommand(w, r, parts[1], parts[3])
	case len(parts) == 4 && parts[0] == "sandboxes" && parts[2] == "commands" && r.Method == http.MethodDelete:
		f.handleKillCommand(w, parts[1], parts[3])
	case len(parts) == 5 && parts[0] == "sandboxes" && parts[2] == "commands" && parts[4] == "stream" && r.Method == http.MethodGet:
		f.handleAttachStream(w, r, parts[1], parts[3])
	case len(parts) == 3 && parts[0] == "sandboxes" && parts[2] == "prompt" && r.Method == http.MethodPost:
		f.handlePrompt(w, r, parts[1])
	case len(parts) == 4 && parts[0] == "sandboxes" && parts[2] == "events" && parts[3] == "stream" && r.Method == http.MethodGet:
		f.handleEventsStream(w, r, parts[1])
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
	signer, hostKey := newHostKey()
	box := &fakeSandbox{
		id:           id,
		name:         name,
		boxType:      boxType,
		labels:       labels,
		createdAt:    f.now,
		archiveAfter: f.now.Add(time.Duration(ttl) * time.Second),
		hostSigner:   signer,
		hostKey:      hostKey,
		authorized:   map[string]bool{},
	}
	f.initSandboxState(box)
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

func (f *fakeServer) initSandboxState(box *fakeSandbox) {
	target := f.readyState
	if target == "" {
		target = "ready"
	}
	box.readyState = target
	box.readyPolls = f.readyPolls
	box.hydratePolls = f.hydratePolls
	box.errMsg = ""
	switch {
	case box.readyPolls > 0 || f.readyError != "":
		box.state = "provisioning"
		box.hydrated = false
	case box.hydratePolls > 0 || f.hydrateError != "":
		box.state = target
		box.hydrated = false
	default:
		box.state = target
		box.hydrated = true
	}
}

func (f *fakeServer) handleGetSandbox(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	box, ok := f.sandboxes[id]
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	switch {
	case box.stopPolls > 0 && box.state == "archiving":
		box.stopPolls--
		if box.stopPolls == 0 {
			if box.stopOp != nil && box.stopFinalStatus != "" {
				box.stopOp.status = box.stopFinalStatus
				box.stopOp.errMsg = box.stopFinalError
			}
			if box.stopFinalState != "" {
				box.state = box.stopFinalState
			} else if box.stopFinalStatus == "" || box.stopFinalStatus == "completed" {
				box.state = "archived"
			}
		}
	case box.readyPolls > 0:
		box.readyPolls--
		if box.readyPolls == 0 {
			if f.readyError != "" {
				box.state = "error"
				box.errMsg = f.readyError
			} else {
				box.state = box.readyState
				box.hydrated = box.hydratePolls == 0 && f.hydrateError == ""
			}
		}
	case f.readyError != "" && box.state == "provisioning":
		box.state = "error"
		box.errMsg = f.readyError
	case box.hydratePolls > 0 && box.state != "archived":
		box.hydratePolls--
		if box.hydratePolls == 0 {
			if f.hydrateError != "" {
				box.state = "error"
				box.errMsg = f.hydrateError
			} else {
				box.hydrated = true
			}
		}
	case f.hydrateError != "" && !box.hydrated && box.state != "archived":
		box.state = "error"
		box.errMsg = f.hydrateError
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
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":        true,
		"operation": map[string]any{"id": opID, "status": "blocked", "stage": "waiting_for_uploads"},
	})
}

func decodeOptionalJSON(r *http.Request) (map[string]any, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	return body, nil
}

func (f *fakeServer) handleStopSandbox(w http.ResponseWriter, r *http.Request, id string) {
	req, err := decodeOptionalJSON(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopReqs = append(f.stopReqs, req)
	if f.stopErr != nil {
		writeErr(w, f.stopErr.status, f.stopErr.code, f.stopErr.message)
		return
	}
	box, ok := f.sandboxes[id]
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	f.stopHydrated = append(f.stopHydrated, box.hydrated)
	if box.stopPolls > 0 {
		box.state = "archiving"
		if box.stopOp == nil {
			box.stopOp = &fakeStopOp{id: "stop_" + id, status: "running"}
		}
		writeJSON(w, http.StatusAccepted, map[string]any{
			"ok":        true,
			"status":    "archiving",
			"operation": map[string]any{"id": box.stopOp.id, "status": box.stopOp.status},
			"sandbox":   f.sandboxJSON(box),
		})
		return
	}
	if box.stopOp != nil && (box.stopOp.status == "failed" || box.stopOp.status == "superseded") {
		op := map[string]any{"id": box.stopOp.id, "status": box.stopOp.status}
		if box.stopOp.errMsg != "" {
			op["error"] = box.stopOp.errMsg
		}
		writeJSON(w, http.StatusAccepted, map[string]any{
			"ok":        true,
			"status":    box.state,
			"operation": op,
			"sandbox":   f.sandboxJSON(box),
		})
		return
	}
	box.state = "archived"
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "sandbox": f.sandboxJSON(box)})
}

func (f *fakeServer) handleResumeSandbox(w http.ResponseWriter, r *http.Request, id string) {
	req, err := decodeOptionalJSON(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumeReqs = append(f.resumeReqs, req)
	if f.resumeErr != nil {
		writeErr(w, f.resumeErr.status, f.resumeErr.code, f.resumeErr.message)
		return
	}
	box, ok := f.sandboxes[id]
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	if rawTTL, ok := req["ttlSeconds"].(float64); ok && rawTTL > 0 {
		box.archiveAfter = f.now.Add(time.Duration(int(rawTTL)) * time.Second)
	}
	box.stopOp = nil
	signer, hostKey := newHostKey()
	box.hostSigner = signer
	box.hostKey = hostKey
	f.initSandboxState(box)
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
	box.authorized[strings.Join(strings.Fields(body.Key)[:2], " ")] = true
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

func (f *fakeServer) handleUploadURL(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Path string `json:"path"`
	}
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
	f.uploadPaths = append(f.uploadPaths, body.Path)
	tok := fmt.Sprintf("up_%d", len(f.uploads)+1)
	localPath := filepath.Join(f.uploadDir, tok+"-"+filepath.Base(body.Path))
	f.uploads[tok] = localPath
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"type":   "file.upload_url",
		"url":    f.server.URL + "/uploads/" + tok,
		"method": "PUT",
		"path":   localPath,
	})
}

func (f *fakeServer) handleUploadPut(w http.ResponseWriter, r *http.Request, tok string) {
	f.mu.Lock()
	f.uploadAuthHeaders = append(f.uploadAuthHeaders, r.Header.Get("Authorization"))
	localPath, ok := f.uploads[tok]
	script := f.uploadScript
	f.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing upload token")
		return
	}
	if script != nil && script(w, r) {
		return
	}
	file, err := os.Create(localPath)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "write_failed", err.Error())
		return
	}
	n, copyErr := io.Copy(file, r.Body)
	closeErr := file.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		writeErr(w, http.StatusInternalServerError, "write_failed", err.Error())
		return
	}
	f.mu.Lock()
	f.uploadBytes = append(f.uploadBytes, int(n))
	f.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (f *fakeServer) handleDeleteFile(w http.ResponseWriter, r *http.Request, id string) {
	f.mu.Lock()
	_, ok := f.sandboxes[id]
	f.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	path := r.URL.Query().Get("path")
	_ = os.Remove(path)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "type": "file.deleted", "success": true, "path": path})
}

func (f *fakeServer) handleCommands(w http.ResponseWriter, r *http.Request, id string) {
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_body", err.Error())
		return
	}
	var rawMap map[string]any
	if err := json.Unmarshal(rawBody, &rawMap); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	var body struct {
		Command  string `json:"command"`
		Stdin    string `json:"stdin"`
		Stream   bool   `json:"stream"`
		Detached bool   `json:"detached"`
	}
	if err := json.Unmarshal(rawBody, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	f.mu.Lock()
	f.commandReqs = append(f.commandReqs, rawMap)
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
	err = cmd.Run()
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

func (f *fakeServer) handleGetCommand(w http.ResponseWriter, r *http.Request, id, rawPID string) {
	pid, err := strconv.Atoi(rawPID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_pid", err.Error())
		return
	}
	f.mu.Lock()
	f.statusTailBytes = append(f.statusTailBytes, r.URL.Query().Get("tailBytes"))
	box, boxOK := f.sandboxes[id]
	var boxState string
	if boxOK {
		boxState = box.state
	}
	var proc *fakeDetached
	if procs, ok := f.detached[id]; ok {
		proc = procs[pid]
	}
	f.mu.Unlock()
	if !boxOK {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	if boxState == "archived" || boxState == "error" {
		writeErr(w, http.StatusConflict, "sandbox_not_ready", "sandbox is not ready")
		return
	}
	if proc == nil {
		writeErr(w, http.StatusNotFound, "not_found", "missing process")
		return
	}
	running := false
	select {
	case <-proc.done:
	default:
		running = true
	}
	proc.mu.Lock()
	status := proc.status
	if status == "" {
		if running {
			status = "running"
		} else {
			status = "exited"
		}
	} else {
		running = status == "running"
	}
	resp := map[string]any{
		"ok":               true,
		"processId":        pid,
		"status":           status,
		"running":          running,
		"oomKilled":        proc.oomKilled,
		"stdoutNextOffset": proc.stdout.Len(),
		"stderrNextOffset": proc.stderr.Len(),
	}
	if !running && status == "exited" && !proc.noCode {
		resp["exitCode"] = proc.exitCode
	}
	if proc.signal != "" {
		resp["signal"] = proc.signal
	}
	proc.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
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
	script := f.attachScript
	box, boxOK := f.sandboxes[id]
	var boxState string
	if boxOK {
		boxState = box.state
	}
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
	if !boxOK {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	if boxState == "archived" || boxState == "error" {
		writeErr(w, http.StatusConflict, "sandbox_not_ready", "sandbox is not ready")
		return
	}
	if proc == nil {
		writeErr(w, http.StatusNotFound, "not_found", "missing process")
		return
	}
	if script != nil && script(w, r, id, pid, stdoutOff, stderrOff) {
		return
	}
	select {
	case <-proc.done:
	case <-r.Context().Done():
		return
	}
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
	box, boxOK := f.sandboxes[id]
	var boxState string
	if boxOK {
		boxState = box.state
	}
	var proc *fakeDetached
	if procs, ok := f.detached[id]; ok {
		proc = procs[pid]
	}
	if boxOK && boxState != "archived" && boxState != "error" && proc != nil {
		f.killedPIDs = append(f.killedPIDs, pid)
	}
	f.mu.Unlock()
	if !boxOK {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	if boxState == "archived" || boxState == "error" {
		writeErr(w, http.StatusConflict, "sandbox_not_ready", "sandbox is not ready")
		return
	}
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
	box, ok := f.sandboxes[body.SandboxID]
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "missing sandbox")
		return
	}
	f.saveHydrated = append(f.saveHydrated, box.hydrated)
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
	status := f.promptStatus
	if status == "" {
		status = "finished"
	}
	pr := &fakePrompt{
		id:     "prm_1",
		convID: convID,
		dropAt: 2,
		frames: []map[string]any{
			{"type": "text_delta", "promptId": "prm_1", "text": "hello ", "cursor": "c1"},
			{"type": "event", "promptId": "prm_1", "cursor": "c2"},
			{"type": "text_delta", "promptId": "prm_1", "text": "world", "cursor": "c3"},
			{"type": "done", "promptId": "prm_1", "cursor": "c4", "promptRun": map[string]any{"id": "prm_1", "promptId": "prm_1", "sandboxId": id, "status": status, "done": true}},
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

func TestCreateRetriesFailFastAndRateLimitAndPollsReadiness(t *testing.T) {
	f := newFakeServer(t)
	f.failFast503 = 1
	f.rateLimit429 = 1
	f.retryAfterSec = 3
	f.readyPolls = 2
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
	f.mu.Lock()
	hydrated := f.sandboxes[machine.ID].hydrated
	f.mu.Unlock()
	if hydrated {
		t.Error("Create waited for hydration, want return as soon as sandbox is ready")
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
	if _, hasEnv := f.createReqs[2]["env"]; hasEnv {
		t.Error("Create with no Spec.Env sent env")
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
	if noEnv, _ := f.createReqs[0]["noEnv"].(bool); !noEnv {
		t.Errorf("CreateFresh noEnv = %v, want true", f.createReqs[0]["noEnv"])
	}
	if _, hasEnv := f.createReqs[0]["env"]; hasEnv {
		t.Error("CreateFresh sent env, want none")
	}
	snap, err := p.SaveSnapshot(t.Context(), machine.ID, "cc-remote-lean-0123456789abcdef")
	if err != nil {
		t.Fatalf("SaveSnapshot = %v", err)
	}
	if snap.Status != "ready" || snap.Name != "cc-remote-lean-0123456789abcdef" {
		t.Errorf("snapshot = %+v, want ready", snap)
	}
}

func TestCreateSendsSpecEnvWithNoEnv(t *testing.T) {
	f := newFakeServer(t)
	p, _ := f.provider(t)
	want := map[string]string{
		"ANTHROPIC_API_KEY": "sk-ant-boat-fake",
		"OPENAI_API_KEY":    "sk-oai-boat-fake",
	}
	if _, err := p.Create(t.Context(), providers.Spec{
		Name:  "alpha",
		Image: "cc-remote-lean-0123456789abcdef",
		Size:  "large",
		Env:   want,
	}); err != nil {
		t.Fatalf("Create = %v", err)
	}
	if noEnv, _ := f.createReqs[0]["noEnv"].(bool); !noEnv {
		t.Errorf("noEnv = %v, want true", f.createReqs[0]["noEnv"])
	}
	got, ok := f.createReqs[0]["env"].(map[string]any)
	if !ok || len(got) != len(want) {
		t.Fatalf("create request env key count = %d (present=%t), want %d", len(got), ok, len(want))
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("create request env[%s] did not match expected value", k)
		}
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
	if _, err := p.Prompt(t.Context(), machine.ID, boat.PromptRequest{Prompt: "hi", Provider: "claude"}); err == nil || !strings.Contains(err.Error(), "recreate the workspace") {
		t.Errorf("Prompt(409) = %v, want recreate guidance", err)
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

func (f *fakeServer) detachedProc(id string, pid int) *fakeDetached {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.detached[id][pid]
}

type notifyWriter struct {
	mu      sync.Mutex
	buf     *bytes.Buffer
	onWrite func(all string)
}

func (n *notifyWriter) Write(p []byte) (int, error) {
	n.mu.Lock()
	written, err := n.buf.Write(p)
	all := n.buf.String()
	n.mu.Unlock()
	if n.onWrite != nil {
		n.onWrite(all)
	}
	return written, err
}

func TestExecOutlives30sOfFakeTimeAndKillsOnCancel(t *testing.T) {
	f := newFakeServer(t)
	p, _ := f.provider(t)
	machine, err := p.Create(t.Context(), providers.Spec{Name: "alpha", Image: "cc-remote-lean-0123456789abcdef", Size: "large"})
	if err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	start := f.now
	var attachCalls int
	f.attachScript = func(w http.ResponseWriter, r *http.Request, id string, pid, _, _ int) bool {
		f.mu.Lock()
		attachCalls++
		call := attachCalls
		f.mu.Unlock()
		if call != 1 {
			return false
		}
		proc := f.detachedProc(id, pid)
		select {
		case <-proc.done:
		case <-r.Context().Done():
			return true
		}
		proc.mu.Lock()
		outBytes := append([]byte(nil), proc.stdout.Bytes()...)
		proc.mu.Unlock()
		half := len(outBytes) / 2
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		enc := json.NewEncoder(w)
		_ = enc.Encode(map[string]any{"type": "attached", "processId": pid})
		f.mu.Lock()
		f.now = f.now.Add(20 * time.Second)
		f.mu.Unlock()
		_ = enc.Encode(map[string]any{"type": "heartbeat"})
		_ = enc.Encode(map[string]any{"type": "stdout", "data": string(outBytes[:half]), "nextOffset": half})
		f.mu.Lock()
		f.now = f.now.Add(20 * time.Second)
		f.mu.Unlock()
		_ = enc.Encode(map[string]any{"type": "reconnect", "stdoutOffset": half, "stderrOffset": 0})
		return true
	}
	f.mu.Unlock()

	res, err := p.Exec(t.Context(), machine.ID, []string{"sh", "-c", "printf 'hello world'; printf 'warn' >&2; exit 4"}, nil)
	if err != nil {
		t.Fatalf("Exec = %v", err)
	}
	if string(res.Stdout) != "hello world" || string(res.Stderr) != "warn" || res.ExitCode != 4 {
		t.Fatalf("Exec = %q, %q, exit %d; want hello world, warn, exit 4", res.Stdout, res.Stderr, res.ExitCode)
	}
	f.mu.Lock()
	elapsed := f.now.Sub(start)
	calls := attachCalls
	firstReq := maps.Clone(f.commandReqs[0])
	f.mu.Unlock()
	if calls != 2 {
		t.Errorf("attachCalls = %d, want 2", calls)
	}
	if elapsed < 40*time.Second {
		t.Errorf("elapsed fake time = %s, want >= 40s", elapsed)
	}
	if detached, _ := firstReq["detached"].(bool); !detached {
		t.Errorf("POST /commands detached = %v, want true", firstReq["detached"])
	}
	if _, hasStream := firstReq["stream"]; hasStream {
		t.Errorf("POST /commands unexpectedly set stream: %v", firstReq)
	}

	attachedCh := make(chan struct{})
	var attachedOnce sync.Once
	f.mu.Lock()
	f.attachScript = func(w http.ResponseWriter, r *http.Request, _ string, pid, _, _ int) bool {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "attached", "processId": pid})
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		attachedOnce.Do(func() { close(attachedCh) })
		<-r.Context().Done()
		return true
	}
	f.mu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, execErr := p.Exec(ctx, machine.ID, []string{"sleep", "60"}, nil)
		done <- execErr
	}()
	<-attachedCh
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Exec after cancel = %v, want context.Canceled", err)
	}
	f.mu.Lock()
	killed := slices.Clone(f.killedPIDs)
	f.mu.Unlock()
	if len(killed) != 1 {
		t.Errorf("killedPIDs = %v, want 1 killed process", killed)
	}
}

func TestLargeStdinUploadsViaUploadURLAndCleansUp(t *testing.T) {
	f := newFakeServer(t)
	p, _ := f.provider(t)
	machine, err := p.Create(t.Context(), providers.Spec{Name: "alpha", Image: "cc-remote-lean-0123456789abcdef", Size: "large"})
	if err != nil {
		t.Fatal(err)
	}

	payload := make([]byte, 5*1024*1024+123)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}
	res, err := p.Exec(t.Context(), machine.ID, []string{"cat"}, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("Exec(5MB+ stdin) = %v", err)
	}
	if res.ExitCode != 0 || !bytes.Equal(res.Stdout, payload) {
		t.Fatalf("Exec(5MB+ stdin) exit=%d len(stdout)=%d, want exit=0 len=%d", res.ExitCode, len(res.Stdout), len(payload))
	}

	f.mu.Lock()
	paths := slices.Clone(f.uploadPaths)
	sizes := slices.Clone(f.uploadBytes)
	auths := slices.Clone(f.uploadAuthHeaders)
	firstReq := maps.Clone(f.commandReqs[0])
	f.mu.Unlock()
	if len(paths) != 1 || !strings.HasPrefix(paths[0], "/tmp/cc-remote-stdin-") {
		t.Errorf("uploadPaths = %v, want one /tmp/cc-remote-stdin-* path", paths)
	}
	if len(sizes) != 1 || sizes[0] != len(payload) {
		t.Errorf("uploadBytes = %v, want [%d]", sizes, len(payload))
	}
	if len(auths) != 1 || auths[0] != "" {
		t.Errorf("upload Authorization headers = %q, want empty", auths)
	}
	if _, hasStdin := firstReq["stdin"]; hasStdin {
		t.Errorf("POST /commands still sent stdin field: %v", firstReq)
	}
	entries, err := os.ReadDir(f.uploadDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("leftover uploaded stdin files = %d, want 0", len(entries))
	}

	var streamed bytes.Buffer
	res, err = p.Stream(t.Context(), machine.ID, []string{"sh", "-c", "cat; printf 's-err' >&2; exit 2"}, strings.NewReader("streamed stdin\n"), &streamed)
	if err != nil {
		t.Fatalf("Stream(stdin) = %v", err)
	}
	if res.ExitCode != 2 || streamed.String() != "streamed stdin\n" || string(res.Stderr) != "s-err" {
		t.Errorf("Stream(stdin) = out %q, err %q, exit %d", streamed.String(), res.Stderr, res.ExitCode)
	}
	entries, err = os.ReadDir(f.uploadDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("leftover uploaded stdin files after Stream = %d, want 0", len(entries))
	}
}

func TestUploadStdinRetriesRestoringRefusal(t *testing.T) {
	const payload = "memory-limit-stdin-payload\n"
	for _, tc := range []struct {
		name string
		open func() io.Reader
	}{
		{name: "seekable", open: func() io.Reader { return strings.NewReader(payload) }},
		{name: "non-seekable", open: func() io.Reader { return struct{ io.Reader }{strings.NewReader(payload)} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeServer(t)
			p, sleeps := f.provider(t)
			machine, err := p.Create(t.Context(), providers.Spec{Name: "alpha", Image: "cc-remote-lean-0123456789abcdef", Size: "large"})
			if err != nil {
				t.Fatal(err)
			}

			var scriptMu sync.Mutex
			var seen []string
			f.mu.Lock()
			f.uploadScript = func(w http.ResponseWriter, r *http.Request) bool {
				scriptMu.Lock()
				defer scriptMu.Unlock()
				if len(seen) >= 2 {
					return false
				}
				body, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					t.Errorf("read upload body: %v", readErr)
				}
				seen = append(seen, string(body))
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, "Box is restoring; retry in a few seconds")
				return true
			}
			f.mu.Unlock()

			before := len(*sleeps)
			res, err := p.Exec(t.Context(), machine.ID, []string{"cat"}, tc.open())
			if err != nil {
				t.Fatalf("Exec(restoring upload) = %v", err)
			}
			if res.ExitCode != 0 || string(res.Stdout) != payload {
				t.Fatalf("Exec = exit %d stdout %q, want exit 0 stdout %q", res.ExitCode, res.Stdout, payload)
			}
			scriptMu.Lock()
			gotSeen := slices.Clone(seen)
			scriptMu.Unlock()
			if !slices.Equal(gotSeen, []string{payload, payload}) {
				t.Errorf("retried upload bodies = %q, want two full copies of %q", gotSeen, payload)
			}
			if len(*sleeps)-before != 2 {
				t.Errorf("retry sleeps = %d, want 2", len(*sleeps)-before)
			}
		})
	}

	t.Run("unrelated 409 fails immediately", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			write func(w http.ResponseWriter)
		}{
			{
				name: "uncoded",
				write: func(w http.ResponseWriter) {
					w.WriteHeader(http.StatusConflict)
					_, _ = io.WriteString(w, "file already exists")
				},
			},
			{
				name: "coded",
				write: func(w http.ResponseWriter) {
					writeErr(w, http.StatusConflict, "sandbox_not_ready", "sandbox is not ready")
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFakeServer(t)
				p, sleeps := f.provider(t)
				machine, err := p.Create(t.Context(), providers.Spec{Name: "alpha", Image: "cc-remote-lean-0123456789abcdef", Size: "large"})
				if err != nil {
					t.Fatal(err)
				}

				var scriptMu sync.Mutex
				attempts := 0
				f.mu.Lock()
				f.uploadScript = func(w http.ResponseWriter, r *http.Request) bool {
					scriptMu.Lock()
					attempts++
					scriptMu.Unlock()
					_, _ = io.Copy(io.Discard, r.Body)
					tc.write(w)
					return true
				}
				f.mu.Unlock()

				before := len(*sleeps)
				_, err = p.Exec(t.Context(), machine.ID, []string{"cat"}, strings.NewReader(payload))
				var status *boat.StatusError
				if !errors.As(err, &status) || status.Status != http.StatusConflict {
					t.Fatalf("Exec(unrelated 409) = %v, want HTTP 409 StatusError", err)
				}
				scriptMu.Lock()
				gotAttempts := attempts
				scriptMu.Unlock()
				if gotAttempts != 1 {
					t.Errorf("attempts = %d, want 1", gotAttempts)
				}
				if len(*sleeps)-before != 0 {
					t.Errorf("retry sleeps = %d, want 0", len(*sleeps)-before)
				}
			})
		}
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRestoringBoxIsWaitedForUntilTheDeadline(t *testing.T) {
	const within = 2 * time.Minute
	for _, tc := range []struct {
		name     string
		restored time.Duration
		took     time.Duration
		want     error
	}{
		{name: "restored after 40 s", restored: 40 * time.Second, took: 40 * time.Second},
		{name: "never restored", restored: time.Hour, took: within, want: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				p, err := boat.New(boat.Config{TTL: boat.DefaultTTL, StateDir: t.TempDir()})
				if err != nil {
					t.Fatal(err)
				}
				p.Token = func() (string, error) { return "token", nil }
				p.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
					status, body := http.StatusOK, `{"url": "https://upload.example/stdin", "processId": 7}`
					if r.Method == http.MethodPut && time.Since(start) < tc.restored {
						status, body = http.StatusConflict, "Box is restoring; retry in a few seconds."
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}
				ctx, cancel := context.WithTimeout(t.Context(), within)
				defer cancel()
				if _, err := p.Detach(ctx, "bx_1", []string{"cat"}, strings.NewReader("in")); !errors.Is(err, tc.want) {
					t.Errorf("Detach = %v, want %v", err, tc.want)
				}
				if took := time.Since(start); took != tc.took {
					t.Errorf("Detach took %s, want %s", took, tc.took)
				}
			})
		})
	}
}

func TestAttachSurvivesMidFrameEOFAndConnectionResetWithoutGapsOrDuplicates(t *testing.T) {
	f := newFakeServer(t)
	p, _ := f.provider(t)
	machine, err := p.Create(t.Context(), providers.Spec{Name: "alpha", Image: "cc-remote-lean-0123456789abcdef", Size: "large"})
	if err != nil {
		t.Fatal(err)
	}
	pid, err := p.Detach(t.Context(), machine.ID, []string{"sh", "-c", "printf 'ABCDEFGHIJ'; printf 'XYZ' >&2; exit 5"}, nil)
	if err != nil {
		t.Fatalf("Detach = %v", err)
	}

	var combined bytes.Buffer
	sawDEF := make(chan struct{})
	var sawDEFOnce sync.Once
	out := &notifyWriter{
		buf: &combined,
		onWrite: func(all string) {
			if strings.Contains(all, "DEF") {
				sawDEFOnce.Do(func() { close(sawDEF) })
			}
		},
	}

	var scriptMu sync.Mutex
	attempts := 0
	var seenOffsets [][2]int

	f.mu.Lock()
	f.attachScript = func(w http.ResponseWriter, r *http.Request, _ string, pid, stdoutOff, stderrOff int) bool {
		scriptMu.Lock()
		attempts++
		n := attempts
		seenOffsets = append(seenOffsets, [2]int{stdoutOff, stderrOff})
		scriptMu.Unlock()

		switch {
		case n == 1:
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
			enc := json.NewEncoder(w)
			_ = enc.Encode(map[string]any{"type": "attached", "processId": pid})
			_ = enc.Encode(map[string]any{"type": "stdout", "data": "ABC", "nextOffset": 3})
			_, _ = io.WriteString(w, `{"type":"stdout","data":"DEF`)
			return true
		case n == 2:
			hj, ok := w.(http.Hijacker)
			if !ok {
				writeErr(w, http.StatusInternalServerError, "no_hijack", "hijack unsupported")
				return true
			}
			conn, rw, hijackErr := hj.Hijack()
			if hijackErr != nil {
				return true
			}
			chunk := "{\"type\":\"attached\"}\n{\"type\":\"stdout\",\"data\":\"DEF\",\"nextOffset\":6}\n{\"type\":\"stdout\",\"data\":\"GH"
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nContent-Type: application/x-ndjson\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", len(chunk), chunk)
			_ = rw.Flush()
			select {
			case <-sawDEF:
			case <-r.Context().Done():
			}
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
			_ = conn.Close()
			return true
		case n == 3:
			hj, ok := w.(http.Hijacker)
			if !ok {
				writeErr(w, http.StatusInternalServerError, "no_hijack", "hijack unsupported")
				return true
			}
			conn, _, hijackErr := hj.Hijack()
			if hijackErr != nil {
				return true
			}
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
			_ = conn.Close()
			return true
		case n >= 4 && n <= 9:
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "attached", "processId": pid})
			return true
		case n == 10:
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
			enc := json.NewEncoder(w)
			_ = enc.Encode(map[string]any{"type": "attached", "processId": pid})
			_ = enc.Encode(map[string]any{"type": "stdout", "data": "GHIJ", "nextOffset": 10})
			_ = enc.Encode(map[string]any{"type": "stderr", "data": "XY", "nextOffset": 2})
			_, _ = io.WriteString(w, `{"type":"stderr","data":"Z`)
			return true
		default:
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
			enc := json.NewEncoder(w)
			_ = enc.Encode(map[string]any{"type": "attached", "processId": pid})
			_ = enc.Encode(map[string]any{"type": "stderr", "data": "Z", "nextOffset": 3})
			_ = enc.Encode(map[string]any{"type": "exit", "status": "exited", "exitCode": 5, "stdoutOffset": 10, "stderrOffset": 3})
			return true
		}
	}
	f.mu.Unlock()

	code, err := p.Attach(t.Context(), machine.ID, pid, 0, out)
	if err != nil {
		t.Fatalf("Attach = %v", err)
	}
	if code != 5 || combined.String() != "ABCDEFGHIJXYZ" {
		t.Fatalf("Attach = code %d, out %q; want 5, ABCDEFGHIJXYZ", code, combined.String())
	}
	scriptMu.Lock()
	gotAttempts := attempts
	gotOffsets := slices.Clone(seenOffsets)
	scriptMu.Unlock()
	wantOffsets := [][2]int{
		{0, 0},
		{3, 0},
		{6, 0},
		{6, 0},
		{6, 0},
		{6, 0},
		{6, 0},
		{6, 0},
		{6, 0},
		{6, 0},
		{10, 2},
	}
	if gotAttempts != len(wantOffsets) || !reflect.DeepEqual(gotOffsets, wantOffsets) {
		t.Errorf("attach attempts = %d, offsets = %v; want %v", gotAttempts, gotOffsets, wantOffsets)
	}
}

func TestAttachRidesThroughServerErrorFramesUntilTheCommandExits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		faults   int
		code     int
		out      string
		err      string
		attempts int
		waits    int
	}{
		{name: "a box that answers again", faults: 3, code: 5, out: "ABCDEF", attempts: 5, waits: 4},
		{name: "a box that never answers again", faults: 1000, out: "ABC", err: "boat attach error (box_unresponsive): connect ECONNREFUSED 51.91.0.90:21045", attempts: 121, waits: 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeServer(t)
			p, sleeps := f.provider(t)
			machine, err := p.Create(t.Context(), providers.Spec{Name: "alpha", Image: "cc-remote-lean-0123456789abcdef", Size: "large"})
			if err != nil {
				t.Fatal(err)
			}
			pid, err := p.Detach(t.Context(), machine.ID, []string{"sh", "-c", "printf 'ABCDEF'; exit 5"}, nil)
			if err != nil {
				t.Fatalf("Detach = %v", err)
			}
			attempts := 0
			f.mu.Lock()
			f.attachScript = func(w http.ResponseWriter, _ *http.Request, _ string, pid, stdoutOff, _ int) bool {
				attempts++
				w.Header().Set("Content-Type", "application/x-ndjson")
				w.WriteHeader(http.StatusOK)
				enc := json.NewEncoder(w)
				_ = enc.Encode(map[string]any{"type": "attached", "processId": pid})
				switch {
				case attempts == 1:
					_ = enc.Encode(map[string]any{"type": "stdout", "data": "ABC", "nextOffset": 3})
					_ = enc.Encode(map[string]any{"type": "error", "error": "box_unresponsive", "message": "connect ECONNREFUSED 51.91.0.90:21045"})
				case attempts <= 1+tc.faults:
					_ = enc.Encode(map[string]any{"type": "error", "error": "box_unresponsive", "message": "connect ECONNREFUSED 51.91.0.90:21045"})
				default:
					_ = enc.Encode(map[string]any{"type": "stdout", "data": "DEF"[stdoutOff-3:], "nextOffset": 6})
					_ = enc.Encode(map[string]any{"type": "exit", "status": "exited", "exitCode": 5, "stdoutOffset": 6, "stderrOffset": 0})
				}
				return true
			}
			f.mu.Unlock()

			var out bytes.Buffer
			code, err := p.Attach(t.Context(), machine.ID, pid, 0, &out)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) || !errors.Is(err, providers.ErrDetachedLost) {
					t.Fatalf("Attach = code %d, err %v; want ErrDetachedLost naming %q", code, err, tc.err)
				}
			} else if err != nil || code != tc.code {
				t.Fatalf("Attach = code %d, err %v; want %d", code, err, tc.code)
			}
			if out.String() != tc.out {
				t.Errorf("Attach output = %q, want %q", out.String(), tc.out)
			}
			waits := 0
			for _, d := range *sleeps {
				if d == 5*time.Second {
					waits++
				}
			}
			if attempts != tc.attempts || waits != tc.waits {
				t.Errorf("attempts = %d, 5s waits = %d; want %d, %d", attempts, waits, tc.attempts, tc.waits)
			}
		})
	}
}

func TestCreateReadinessFailureReturnsAllocatedID(t *testing.T) {
	f := newFakeServer(t)
	f.readyPolls = 1
	f.readyError = "boot failed"
	p, _ := f.provider(t)

	var allocatedID string
	machine, err := p.Create(t.Context(), providers.Spec{
		Name:  "alpha",
		Image: "cc-remote-lean-0123456789abcdef",
		Size:  "large",
		Allocated: func(_ context.Context, m providers.Machine) error {
			allocatedID = m.ID
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "boot failed") {
		t.Fatalf("Create = %v, want boot failed error", err)
	}
	if machine.ID == "" || machine.ID != allocatedID {
		t.Fatalf("machine.ID = %q, allocatedID = %q; want matching non-empty ID", machine.ID, allocatedID)
	}
	if err := p.Destroy(t.Context(), machine.ID); err != nil {
		t.Fatalf("Destroy(%s) = %v", machine.ID, err)
	}

	f.mu.Lock()
	f.readyPolls = 0
	f.readyError = ""
	f.mu.Unlock()
	allocErr := errors.New("retain failed")
	machine, err = p.Create(t.Context(), providers.Spec{
		Name:  "beta",
		Image: "cc-remote-lean-0123456789abcdef",
		Size:  "large",
		Allocated: func(_ context.Context, _ providers.Machine) error {
			return allocErr
		},
	})
	if !errors.Is(err, allocErr) || machine.ID == "" {
		t.Fatalf("Create(alloc fail) = (%+v, %v); want non-empty ID with %v", machine, err, allocErr)
	}
}

func TestPromptReturnsErrorOnFailedAndInterruptedStatus(t *testing.T) {
	for _, status := range []string{"failed", "interrupted"} {
		t.Run(status, func(t *testing.T) {
			f := newFakeServer(t)
			f.promptStatus = status
			p, _ := f.provider(t)
			machine, err := p.Create(t.Context(), providers.Spec{Name: "alpha", Image: "cc-remote-lean-0123456789abcdef", Size: "large"})
			if err != nil {
				t.Fatal(err)
			}
			resp, err := p.Prompt(t.Context(), machine.ID, boat.PromptRequest{Prompt: "say hi", Provider: "claude"})
			if err != nil {
				t.Fatalf("Prompt = %v", err)
			}
			var gotStatus string
			err = p.StreamPrompt(t.Context(), machine.ID, resp.PromptID, func(frame boat.PromptFrame) error {
				if frame.Type == "done" && frame.PromptRun != nil {
					gotStatus = frame.PromptRun.Status
				}
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), status) {
				t.Fatalf("StreamPrompt(%s) = %v, want error naming %q", status, err, status)
			}
			if gotStatus != status {
				t.Errorf("done frame status = %q, want %q", gotStatus, status)
			}
		})
	}
}

func TestCreateAndWakeReturnBeforeHydrationWhileSuspendAndSaveWaitForIt(t *testing.T) {
	f := newFakeServer(t)
	f.readyPolls = 1
	f.hydratePolls = 3
	p, _ := f.provider(t)

	created, err := p.Create(t.Context(), providers.Spec{
		Name:  "alpha",
		Image: "cc-remote-lean-0123456789abcdef",
		Size:  "large",
	})
	if err != nil {
		t.Fatalf("Create = %v", err)
	}
	f.mu.Lock()
	hydratedAfterCreate := f.sandboxes[created.ID].hydrated
	f.mu.Unlock()
	if hydratedAfterCreate {
		t.Fatal("Create waited for hydration, want return on ready")
	}

	if err := p.Suspend(t.Context(), created.ID); err != nil {
		t.Fatalf("Suspend = %v", err)
	}
	f.mu.Lock()
	stopHydrated := slices.Clone(f.stopHydrated)
	f.readyState = "idle"
	f.mu.Unlock()
	if !slices.Equal(stopHydrated, []bool{true}) {
		t.Fatalf("stopHydrated = %v, want [true]", stopHydrated)
	}

	if err := p.Wake(t.Context(), created.ID); err != nil {
		t.Fatalf("Wake = %v", err)
	}
	f.mu.Lock()
	hydratedAfterWake := f.sandboxes[created.ID].hydrated
	f.mu.Unlock()
	if hydratedAfterWake {
		t.Fatal("Wake waited for hydration, want return on idle")
	}

	fresh, err := p.CreateFresh(t.Context(), "builder", "large", nil)
	if err != nil {
		t.Fatalf("CreateFresh = %v", err)
	}
	f.mu.Lock()
	hydratedAfterFresh := f.sandboxes[fresh.ID].hydrated
	f.mu.Unlock()
	if hydratedAfterFresh {
		t.Fatal("CreateFresh waited for hydration, want return on idle")
	}

	snap, err := p.SaveSnapshot(t.Context(), fresh.ID, "cc-remote-lean-0123456789abcdef")
	if err != nil {
		t.Fatalf("SaveSnapshot = %v", err)
	}
	if snap.Status != "ready" {
		t.Fatalf("snapshot = %+v, want ready", snap)
	}
	f.mu.Lock()
	saveHydrated := slices.Clone(f.saveHydrated)
	f.mu.Unlock()
	if !slices.Equal(saveHydrated, []bool{true}) {
		t.Fatalf("saveHydrated = %v, want [true]", saveHydrated)
	}

	f.mu.Lock()
	f.readyPolls = 0
	f.readyState = "ready"
	f.hydratePolls = 2
	f.hydrateError = "hydration failed"
	f.stopHydrated = nil
	f.saveHydrated = nil
	f.mu.Unlock()

	errBox, err := p.CreateFresh(t.Context(), "broken", "large", nil)
	if err != nil {
		t.Fatalf("CreateFresh(broken) = %v", err)
	}
	if err := p.Suspend(t.Context(), errBox.ID); err == nil || !strings.Contains(err.Error(), "hydration failed") {
		t.Fatalf("Suspend(hydration error) = %v, want hydration failed", err)
	}
	if _, err := p.SaveSnapshot(t.Context(), errBox.ID, "cc-remote-lean-0123456789abcdef"); err == nil || !strings.Contains(err.Error(), "hydration failed") {
		t.Fatalf("SaveSnapshot(hydration error) = %v, want hydration failed", err)
	}
	f.mu.Lock()
	gotStops, gotSaves := len(f.stopHydrated), len(f.saveHydrated)
	f.mu.Unlock()
	if gotStops != 0 || gotSaves != 0 {
		t.Errorf("failed hydration still called stop=%d save=%d, want 0, 0", gotStops, gotSaves)
	}
}

func TestWaitHydratedPollsAfterCreateAndWakeAndPropagatesErrors(t *testing.T) {
	f := newFakeServer(t)
	f.readyPolls = 1
	f.hydratePolls = 3
	p, sleeps := f.provider(t)

	created, err := p.Create(t.Context(), providers.Spec{
		Name:  "alpha",
		Image: "cc-remote-lean-0123456789abcdef",
		Size:  "large",
	})
	if err != nil {
		t.Fatalf("Create = %v", err)
	}
	f.mu.Lock()
	hydratedAfterCreate := f.sandboxes[created.ID].hydrated
	f.mu.Unlock()
	if hydratedAfterCreate {
		t.Fatal("Create waited for hydration, want return on ready")
	}
	if err := p.WaitHydrated(t.Context(), created.ID); err != nil {
		t.Fatalf("WaitHydrated after Create = %v", err)
	}
	f.mu.Lock()
	hydratedAfterWait := f.sandboxes[created.ID].hydrated
	f.mu.Unlock()
	if !hydratedAfterWait {
		t.Fatal("sandbox still unhydrated after WaitHydrated")
	}

	if err := p.Suspend(t.Context(), created.ID); err != nil {
		t.Fatalf("Suspend = %v", err)
	}
	f.mu.Lock()
	f.readyState = "idle"
	f.mu.Unlock()
	if err := p.Wake(t.Context(), created.ID); err != nil {
		t.Fatalf("Wake = %v", err)
	}
	f.mu.Lock()
	hydratedAfterWake := f.sandboxes[created.ID].hydrated
	f.mu.Unlock()
	if hydratedAfterWake {
		t.Fatal("Wake waited for hydration, want return on idle")
	}
	if err := p.WaitHydrated(t.Context(), created.ID); err != nil {
		t.Fatalf("WaitHydrated after Wake = %v", err)
	}
	f.mu.Lock()
	hydratedAfterWakeWait := f.sandboxes[created.ID].hydrated
	f.mu.Unlock()
	if !hydratedAfterWakeWait {
		t.Fatal("sandbox still unhydrated after WaitHydrated on Wake")
	}
	if len(*sleeps) == 0 {
		t.Error("WaitHydrated performed no poll sleeps")
	}

	f.mu.Lock()
	f.readyPolls = 0
	f.readyState = "ready"
	f.hydratePolls = 2
	f.hydrateError = "lazy home failed"
	f.mu.Unlock()
	broken, err := p.Create(t.Context(), providers.Spec{
		Name:  "beta",
		Image: "cc-remote-lean-0123456789abcdef",
		Size:  "large",
	})
	if err != nil {
		t.Fatalf("Create(beta) = %v", err)
	}
	if err := p.WaitHydrated(t.Context(), broken.ID); err == nil || !strings.Contains(err.Error(), "lazy home failed") {
		t.Fatalf("WaitHydrated(error) = %v, want lazy home failed", err)
	}
}

func TestDestroyEndsOnceBoatAcceptsTheDeleteEvenWhileItsErasureIsBlocked(t *testing.T) {
	f := newFakeServer(t)
	p, _ := f.provider(t)
	machine, err := p.Create(t.Context(), providers.Spec{Name: "alpha", Image: "cc-remote-lean-0123456789abcdef", Size: "large"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Destroy(t.Context(), machine.ID); err != nil {
		t.Fatalf("Destroy(%s) = %v, want nil while the erasure is blocked", machine.ID, err)
	}
	if _, err := p.Get(t.Context(), machine.ID); !errors.Is(err, providers.ErrNotFound) {
		t.Fatalf("Get(%s) after Destroy = %v, want ErrNotFound", machine.ID, err)
	}
}

func TestSuspendAndWakeAutoStoppedBoxRestoresTTLAndRequestsDiskRetention(t *testing.T) {
	f := newFakeServer(t)
	p, _ := f.provider(t)

	machine, err := p.Create(t.Context(), providers.Spec{
		Name:  "auto-stop-box",
		Image: "cc-remote-lean-0123456789abcdef",
		Size:  "large",
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := p.Suspend(t.Context(), machine.ID); err != nil {
		t.Fatalf("Suspend = %v", err)
	}
	got, err := p.Get(t.Context(), machine.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != providers.StateSuspended {
		t.Fatalf("state after Suspend = %q, want %q", got.State, providers.StateSuspended)
	}

	if err := p.Suspend(t.Context(), machine.ID); err != nil {
		t.Fatalf("idempotent Suspend = %v", err)
	}
	f.mu.Lock()
	stopReqs := slices.Clone(f.stopReqs)
	f.mu.Unlock()
	if len(stopReqs) != 1 {
		t.Fatalf("stop request count = %d, want 1", len(stopReqs))
	}
	if req, _ := stopReqs[0]["requireDiskRetention"].(bool); !req {
		t.Errorf("stop request = %v, want requireDiskRetention=true", stopReqs[0])
	}

	if err := p.Wake(t.Context(), machine.ID); err != nil {
		t.Fatalf("Wake after Suspend = %v", err)
	}
	shortDeadline, err := p.Extend(t.Context(), machine.ID, 15*time.Minute)
	if err != nil {
		t.Fatalf("Extend(15m) = %v", err)
	}
	wantShort := f.now.Add(15 * time.Minute)
	if !shortDeadline.Equal(wantShort) {
		t.Fatalf("short deadline = %s, want %s", shortDeadline, wantShort)
	}

	snapAvail := true
	f.mu.Lock()
	box := f.sandboxes[machine.ID]
	box.state = "archived"
	box.hydrated = false
	box.snapshotAvailable = &snapAvail
	f.mu.Unlock()

	if err := p.Wake(t.Context(), machine.ID); err != nil {
		t.Fatalf("Wake after auto-stop = %v", err)
	}
	resumed, err := p.Get(t.Context(), machine.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.State != providers.StateRunning {
		t.Fatalf("state after Wake = %q, want %q", resumed.State, providers.StateRunning)
	}
	if !resumed.Deadline.Equal(f.now.Add(boat.DefaultTTL)) {
		t.Errorf("deadline after Wake = %s, want restored %s", resumed.Deadline, f.now.Add(boat.DefaultTTL))
	}
	f.mu.Lock()
	resumeReqs := slices.Clone(f.resumeReqs)
	f.mu.Unlock()
	if len(resumeReqs) != 2 {
		t.Fatalf("resume request count = %d, want 2", len(resumeReqs))
	}
	if gotTTL, _ := resumeReqs[1]["ttlSeconds"].(float64); int(gotTTL) != int(boat.DefaultTTL.Seconds()) {
		t.Errorf("resume request = %v, want ttlSeconds=%d", resumeReqs[1], int(boat.DefaultTTL.Seconds()))
	}
}

func TestWakeFailsClearlyWhenSnapshotGoneOrUnresumable(t *testing.T) {
	falseVal := false
	expiredAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name            string
		box             *fakeSandbox
		resumeErr       *fakeAPIError
		wantIs          error
		wantStatusCode  string
		wantSubstr      string
		wantResumeCalls int
	}{
		{
			name:            "missing sandbox",
			wantIs:          providers.ErrNotFound,
			wantSubstr:      "machine not found",
			wantResumeCalls: 0,
		},
		{
			name: "dataExpiredAt set on archived record",
			box: &fakeSandbox{
				id:            "bx_exp12345",
				state:         "archived",
				dataExpiredAt: expiredAt,
			},
			wantIs:          boat.ErrSnapshotExpired,
			wantSubstr:      "2026-12-01T00:00:00Z",
			wantResumeCalls: 0,
		},
		{
			name: "snapshots disabled on archived record",
			box: &fakeSandbox{
				id:        "bx_nosnap01",
				state:     "archived",
				snapshots: &falseVal,
			},
			wantIs:          boat.ErrNoSnapshot,
			wantSubstr:      "snapshots are disabled",
			wantResumeCalls: 0,
		},
		{
			name: "snapshotAvailable false on archived record",
			box: &fakeSandbox{
				id:                "bx_nosnap02",
				state:             "archived",
				snapshotAvailable: &falseVal,
			},
			wantIs:          boat.ErrNoSnapshot,
			wantSubstr:      "no snapshot",
			wantResumeCalls: 0,
		},
		{
			name: "409 snapshot_data_expired from resume",
			box: &fakeSandbox{
				id:    "bx_exp40900",
				state: "archived",
			},
			resumeErr: &fakeAPIError{
				status:  http.StatusConflict,
				code:    "snapshot_data_expired",
				message: "snapshot data expired after 14 days",
			},
			wantIs:          boat.ErrSnapshotExpired,
			wantStatusCode:  "snapshot_data_expired",
			wantSubstr:      "snapshot_data_expired",
			wantResumeCalls: 1,
		},
		{
			name: "409 no_snapshot from resume",
			box: &fakeSandbox{
				id:    "bx_nos40900",
				state: "archived",
			},
			resumeErr: &fakeAPIError{
				status:  http.StatusConflict,
				code:    "no_snapshot",
				message: "sandbox has no snapshot",
			},
			wantIs:          boat.ErrNoSnapshot,
			wantStatusCode:  "no_snapshot",
			wantSubstr:      "no_snapshot",
			wantResumeCalls: 1,
		},
		{
			name: "404 from resume",
			box: &fakeSandbox{
				id:    "bx_gone4040",
				state: "archived",
			},
			resumeErr: &fakeAPIError{
				status:  http.StatusNotFound,
				code:    "not_found",
				message: "missing sandbox",
			},
			wantIs:          providers.ErrNotFound,
			wantSubstr:      "machine not found",
			wantResumeCalls: 1,
		},
		{
			name: "cancelled sandbox",
			box: &fakeSandbox{
				id:     "bx_cancel01",
				state:  "cancelled",
				errMsg: "provisioning aborted",
			},
			wantSubstr:      "cancelled",
			wantResumeCalls: 0,
		},
		{
			name: "error sandbox",
			box: &fakeSandbox{
				id:     "bx_error001",
				state:  "error",
				errMsg: "disk corruption",
			},
			wantSubstr:      "disk corruption",
			wantResumeCalls: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeServer(t)
			p, _ := f.provider(t)
			id := "bx_missing1"
			f.mu.Lock()
			f.resumeErr = tt.resumeErr
			if tt.box != nil {
				id = tt.box.id
				f.sandboxes[id] = tt.box
			}
			f.mu.Unlock()

			err := p.Wake(t.Context(), id)
			if err == nil {
				t.Fatalf("Wake(%s) = nil, want error", id)
			}
			if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
				t.Errorf("Wake(%s) = %v, want %v", id, err, tt.wantIs)
			}
			if tt.wantStatusCode != "" {
				var statusErr *boat.StatusError
				if !errors.As(err, &statusErr) || statusErr.Code != tt.wantStatusCode {
					t.Errorf("Wake(%s) StatusError = %v, want code %q", id, statusErr, tt.wantStatusCode)
				}
			}
			if !strings.Contains(err.Error(), tt.wantSubstr) {
				t.Errorf("Wake(%s) = %v, want substring %q", id, err, tt.wantSubstr)
			}
			f.mu.Lock()
			gotCalls := len(f.resumeReqs)
			f.mu.Unlock()
			if gotCalls != tt.wantResumeCalls {
				t.Errorf("resume requests = %d, want %d", gotCalls, tt.wantResumeCalls)
			}
		})
	}
}

func TestSuspendAndWakeArchivingStopOperations(t *testing.T) {
	t.Run("async stop polls until archived", func(t *testing.T) {
		f := newFakeServer(t)
		p, _ := f.provider(t)
		f.mu.Lock()
		f.sandboxes["bx_async001"] = &fakeSandbox{
			id:              "bx_async001",
			state:           "ready",
			hydrated:        true,
			stopPolls:       2,
			stopFinalStatus: "completed",
		}
		f.mu.Unlock()

		if err := p.Suspend(t.Context(), "bx_async001"); err != nil {
			t.Fatalf("Suspend(async) = %v", err)
		}
		got, err := p.Get(t.Context(), "bx_async001")
		if err != nil {
			t.Fatal(err)
		}
		if got.State != providers.StateSuspended {
			t.Errorf("state = %q, want %q", got.State, providers.StateSuspended)
		}
	})

	t.Run("failed stop surfaces error immediately", func(t *testing.T) {
		f := newFakeServer(t)
		p, _ := f.provider(t)
		f.mu.Lock()
		f.sandboxes["bx_fail0001"] = &fakeSandbox{
			id:              "bx_fail0001",
			state:           "ready",
			hydrated:        true,
			stopPolls:       2,
			stopFinalStatus: "failed",
			stopFinalError:  "disk flush failed",
			stopFinalState:  "ready",
		}
		f.mu.Unlock()

		err := p.Suspend(t.Context(), "bx_fail0001")
		if err == nil || !strings.Contains(err.Error(), "disk flush failed") {
			t.Fatalf("Suspend(failed) = %v, want disk flush failed", err)
		}
	})

	t.Run("superseded stop surfaces error", func(t *testing.T) {
		f := newFakeServer(t)
		p, _ := f.provider(t)
		f.mu.Lock()
		f.sandboxes["bx_super001"] = &fakeSandbox{
			id:              "bx_super001",
			state:           "ready",
			hydrated:        true,
			stopPolls:       1,
			stopFinalStatus: "superseded",
			stopFinalState:  "ready",
		}
		f.mu.Unlock()

		err := p.Suspend(t.Context(), "bx_super001")
		if err == nil || !strings.Contains(err.Error(), "superseded") {
			t.Fatalf("Suspend(superseded) = %v, want superseded", err)
		}
	})

	t.Run("suspend refuses error and cancelled sandboxes", func(t *testing.T) {
		f := newFakeServer(t)
		p, _ := f.provider(t)
		f.mu.Lock()
		f.sandboxes["bx_errbox01"] = &fakeSandbox{id: "bx_errbox01", state: "error", errMsg: "boot failed"}
		f.sandboxes["bx_canbox01"] = &fakeSandbox{id: "bx_canbox01", state: "cancelled"}
		f.mu.Unlock()

		if err := p.Suspend(t.Context(), "bx_errbox01"); err == nil || !strings.Contains(err.Error(), "boot failed") {
			t.Fatalf("Suspend(error) = %v, want boot failed", err)
		}
		if err := p.Suspend(t.Context(), "bx_canbox01"); err == nil || !strings.Contains(err.Error(), "cancelled") {
			t.Fatalf("Suspend(cancelled) = %v, want cancelled", err)
		}
		f.mu.Lock()
		gotStops := len(f.stopReqs)
		f.mu.Unlock()
		if gotStops != 0 {
			t.Errorf("stop requests = %d, want 0", gotStops)
		}
	})

	t.Run("stop api 409 error is surfaced", func(t *testing.T) {
		f := newFakeServer(t)
		p, _ := f.provider(t)
		f.mu.Lock()
		f.sandboxes["bx_noret001"] = &fakeSandbox{id: "bx_noret001", state: "ready", hydrated: true}
		f.stopErr = &fakeAPIError{
			status:  http.StatusConflict,
			code:    "disk_retention_unavailable",
			message: "snapshots are disabled for this sandbox",
		}
		f.mu.Unlock()

		err := p.Suspend(t.Context(), "bx_noret001")
		if err == nil || !strings.Contains(err.Error(), "disk_retention_unavailable") {
			t.Fatalf("Suspend(409) = %v, want disk_retention_unavailable", err)
		}
	})

	t.Run("wake waits for archiving stop then resumes", func(t *testing.T) {
		f := newFakeServer(t)
		p, _ := f.provider(t)
		f.mu.Lock()
		f.sandboxes["bx_arch0001"] = &fakeSandbox{
			id:              "bx_arch0001",
			state:           "archiving",
			stopOp:          &fakeStopOp{id: "stop_arch", status: "running"},
			stopPolls:       2,
			stopFinalStatus: "completed",
		}
		f.mu.Unlock()

		if err := p.Wake(t.Context(), "bx_arch0001"); err != nil {
			t.Fatalf("Wake(archiving) = %v", err)
		}
		got, err := p.Get(t.Context(), "bx_arch0001")
		if err != nil {
			t.Fatal(err)
		}
		if got.State != providers.StateRunning {
			t.Errorf("state = %q, want %q", got.State, providers.StateRunning)
		}
		f.mu.Lock()
		gotResumes := len(f.resumeReqs)
		f.mu.Unlock()
		if gotResumes != 1 {
			t.Errorf("resume requests = %d, want 1", gotResumes)
		}
	})
}

func TestStatusReportsRunningExitedSignaledLostAndErrors(t *testing.T) {
	f := newFakeServer(t)
	p, _ := f.provider(t)
	machine, err := p.Create(t.Context(), providers.Spec{Name: "alpha", Image: "cc-remote-lean-0123456789abcdef", Size: "large"})
	if err != nil {
		t.Fatal(err)
	}

	sleeper, err := p.Detach(t.Context(), machine.ID, []string{"sleep", "60"}, nil)
	if err != nil {
		t.Fatalf("Detach(sleep) = %v", err)
	}
	status, err := p.Status(t.Context(), machine.ID, sleeper)
	if err != nil {
		t.Fatalf("Status(running) = %v", err)
	}
	if status.State != providers.DetachedRunning || status.ExitCode != nil {
		t.Errorf("Status(running) = %+v, want running with nil exitCode", status)
	}
	if err := p.Kill(t.Context(), machine.ID, sleeper); err != nil {
		t.Fatalf("Kill(sleep) = %v", err)
	}

	pid, err := p.Detach(t.Context(), machine.ID, []string{"sh", "-c", "printf 'hello'; exit 4"}, nil)
	if err != nil {
		t.Fatalf("Detach(exited) = %v", err)
	}
	pidInt, err := strconv.Atoi(pid)
	if err != nil {
		t.Fatal(err)
	}
	proc := f.detachedProc(machine.ID, pidInt)
	<-proc.done
	status, err = p.Status(t.Context(), machine.ID, pid)
	if err != nil {
		t.Fatalf("Status(exited) = %v", err)
	}
	if status.State != providers.DetachedExited || status.ExitCode == nil || *status.ExitCode != 4 || status.Offset != 5 {
		t.Errorf("Status(exited) = %+v, want exited code 4 offset 5", status)
	}

	proc.mu.Lock()
	proc.noCode = true
	proc.signal = "SIGKILL"
	proc.oomKilled = true
	proc.mu.Unlock()
	status, err = p.Status(t.Context(), machine.ID, pid)
	if err != nil {
		t.Fatalf("Status(signaled) = %v", err)
	}
	if status.State != providers.DetachedExited || status.ExitCode != nil || status.Signal != "SIGKILL" || !status.OOMKilled {
		t.Errorf("Status(signaled) = %+v, want exited nil code SIGKILL oomKilled", status)
	}

	proc.mu.Lock()
	proc.status = "lost"
	proc.mu.Unlock()
	status, err = p.Status(t.Context(), machine.ID, pid)
	if err != nil {
		t.Fatalf("Status(lost) = %v", err)
	}
	if status.State != providers.DetachedLost {
		t.Errorf("Status(lost) = %+v, want lost", status)
	}

	if _, err := p.Status(t.Context(), machine.ID, "99999"); !errors.Is(err, providers.ErrNotFound) {
		t.Errorf("Status(missing pid) = %v, want ErrNotFound", err)
	}

	if err := p.Suspend(t.Context(), machine.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Status(t.Context(), machine.ID, pid); !errors.Is(err, providers.ErrDetachedLost) {
		t.Errorf("Status(archived) = %v, want ErrDetachedLost", err)
	}
	if err := p.Kill(t.Context(), machine.ID, pid); !errors.Is(err, providers.ErrDetachedLost) {
		t.Errorf("Kill(archived) = %v, want ErrDetachedLost", err)
	}

	if err := p.Destroy(t.Context(), machine.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Status(t.Context(), machine.ID, pid); !errors.Is(err, providers.ErrNotFound) {
		t.Errorf("Status(destroyed) = %v, want ErrNotFound", err)
	}

	f.mu.Lock()
	tails := slices.Clone(f.statusTailBytes)
	f.mu.Unlock()
	if len(tails) == 0 {
		t.Fatal("no status requests recorded")
	}
	for i, tail := range tails {
		if tail != "1" {
			t.Errorf("statusTailBytes[%d] = %q, want \"1\"", i, tail)
		}
	}
}

func TestFollowStreamsChunksWithOffsetsResumesAfterDropAndReportsLoss(t *testing.T) {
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

	var chunks []providers.DetachedChunk
	exit, err := p.Follow(t.Context(), machine.ID, pid, 0, func(chunk providers.DetachedChunk) error {
		chunks = append(chunks, chunk)
		return nil
	})
	if err != nil {
		t.Fatalf("Follow(0) = %v", err)
	}
	if exit.ExitCode == nil || *exit.ExitCode != 7 || exit.Offset != 10 {
		t.Fatalf("Follow(0) exit = %+v, want code 7 offset 10", exit)
	}
	wantChunks := []providers.DetachedChunk{
		{Data: "01234", Offset: 5},
		{Data: "56789", Offset: 10},
	}
	if !slices.Equal(chunks, wantChunks) {
		t.Errorf("Follow(0) chunks = %+v, want %+v", chunks, wantChunks)
	}

	var tail []providers.DetachedChunk
	exit, err = p.Follow(t.Context(), machine.ID, pid, 4, func(chunk providers.DetachedChunk) error {
		tail = append(tail, chunk)
		return nil
	})
	if err != nil || exit.ExitCode == nil || *exit.ExitCode != 7 || exit.Offset != 10 {
		t.Fatalf("Follow(4) = %+v, %v; want code 7 offset 10", exit, err)
	}
	if !slices.Equal(tail, []providers.DetachedChunk{{Data: "456789", Offset: 10}}) {
		t.Errorf("Follow(4) chunks = %+v, want [{456789 10}]", tail)
	}

	var empty []providers.DetachedChunk
	exit, err = p.Follow(t.Context(), machine.ID, pid, 10, func(chunk providers.DetachedChunk) error {
		empty = append(empty, chunk)
		return nil
	})
	if err != nil || exit.ExitCode == nil || *exit.ExitCode != 7 || exit.Offset != 10 || len(empty) != 0 {
		t.Fatalf("Follow(10) = exit %+v, chunks %+v, err %v; want code 7 offset 10 no chunks", exit, empty, err)
	}

	f.mu.Lock()
	f.attachScript = func(w http.ResponseWriter, _ *http.Request, _ string, pid, _, _ int) bool {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		enc := json.NewEncoder(w)
		_ = enc.Encode(map[string]any{"type": "attached", "processId": pid})
		_ = enc.Encode(map[string]any{"type": "exit", "status": "lost"})
		return true
	}
	f.mu.Unlock()
	if _, err := p.Follow(t.Context(), machine.ID, pid, 0, nil); !errors.Is(err, providers.ErrDetachedLost) {
		t.Errorf("Follow(lost frame) = %v, want ErrDetachedLost", err)
	}

	f.mu.Lock()
	f.attachScript = nil
	f.mu.Unlock()
	if err := p.Suspend(t.Context(), machine.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Follow(t.Context(), machine.ID, pid, 0, nil); !errors.Is(err, providers.ErrDetachedLost) {
		t.Errorf("Follow(archived) = %v, want ErrDetachedLost", err)
	}

	if err := p.Destroy(t.Context(), machine.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Follow(t.Context(), machine.ID, pid, 0, nil); !errors.Is(err, providers.ErrNotFound) {
		t.Errorf("Follow(destroyed) = %v, want ErrNotFound", err)
	}
}
