package boat

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yasyf/cc-remote/internal/providers"
)

const (
	Name       = "boat"
	DefaultTTL = 8 * time.Hour
	Platform   = "linux/amd64"

	maxTTL           = 2592000 * time.Second
	nameLimit        = 63
	pollInterval     = time.Second
	maxRateRetries   = 8
	largeMemoryMax   = 15 << 30
	largeMemoryHigh  = 14 << 30
	largeGoBuildJobs = 6
	largeCargoJobs   = 4
	largeGoMemLimit  = 4 << 30
	largeCacheFloor  = 3 << 30
)

var (
	_ providers.Provider = (*Provider)(nil)
	_ providers.Streamer = (*Provider)(nil)
	_ providers.Detacher = (*Provider)(nil)
	_ providers.Extender = (*Provider)(nil)
	_ providers.Tunneler = (*Provider)(nil)
	_ providers.Hydrator = (*Provider)(nil)

	validSizes   = []string{"small", "default", "large", "xlarge"}
	snapshotName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

type Config struct {
	TTL      time.Duration `yaml:"ttl"`
	StateDir string        `yaml:"-"`
}

type Provider struct {
	Config
	Runner providers.Runner
	Client *http.Client
	Base   string
	Token  func() (string, error)
	Now    func() time.Time
	After  func(time.Duration) <-chan time.Time

	tokenOnce sync.Once
	tokenVal  string
	tokenErr  error
}

type StatusError struct {
	Status  int
	Code    string
	Message string
}

func (e *StatusError) Error() string {
	switch {
	case e.Code != "" && e.Message != "":
		return fmt.Sprintf("boat api HTTP %d (%s): %s", e.Status, e.Code, e.Message)
	case e.Code != "":
		return fmt.Sprintf("boat api HTTP %d (%s)", e.Status, e.Code)
	case e.Message != "":
		return fmt.Sprintf("boat api HTTP %d: %s", e.Status, e.Message)
	default:
		return fmt.Sprintf("boat api HTTP %d", e.Status)
	}
}

type transportError struct {
	method string
	path   string
	err    error
}

func (e *transportError) Error() string {
	return fmt.Sprintf("boat api %s %s: %v", e.method, e.path, e.err)
}

func (e *transportError) Unwrap() error { return e.err }

type sandboxRecord struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	State        string            `json:"state"`
	Error        string            `json:"error"`
	Labels       map[string]string `json:"labels"`
	Hydrated     bool              `json:"hydrated"`
	Type         string            `json:"type"`
	IP           string            `json:"ip"`
	SSHEndpoint  string            `json:"sshEndpoint"`
	CreatedAt    time.Time         `json:"createdAt"`
	UpdatedAt    time.Time         `json:"updatedAt"`
	ArchiveAfter time.Time         `json:"archiveAfter"`
	TTLSeconds   int               `json:"ttlSeconds"`
}

type sandboxResponse struct {
	Sandbox sandboxRecord `json:"sandbox"`
}

type sandboxesResponse struct {
	Sandboxes []sandboxRecord `json:"sandboxes"`
	PageInfo  struct {
		NextCursor string `json:"nextCursor"`
		HasMore    bool   `json:"hasMore"`
	} `json:"pageInfo"`
}

type createSandboxRequest struct {
	Type       string            `json:"type,omitempty"`
	TTLSeconds int               `json:"ttlSeconds,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Name       string            `json:"name,omitempty"`
	From       string            `json:"from,omitempty"`
	FailFast   bool              `json:"failFast,omitempty"`
	Monitoring *bool             `json:"monitoring,omitempty"`
	NoEnv      bool              `json:"noEnv,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
}

type deletionResponse struct {
	Operation struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Stage  string `json:"stage"`
	} `json:"operation"`
}

type SavedSnapshot struct {
	Name            string `json:"name"`
	Status          string `json:"status"`
	Error           string `json:"error"`
	SourceSandboxID string `json:"sourceSandboxId"`
	SnapshotID      string `json:"snapshotId"`
	Type            string `json:"type"`
	SizeBytes       int64  `json:"sizeBytes"`
}

type savedSnapshotResponse struct {
	Snapshot SavedSnapshot `json:"snapshot"`
}

type apiErrorEnvelope struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func New(cfg Config) (*Provider, error) {
	if cfg.TTL < time.Second || cfg.TTL > maxTTL {
		return nil, fmt.Errorf("boat ttl %s must be between 1s and %s", cfg.TTL, maxTTL)
	}
	if !filepath.IsAbs(cfg.StateDir) {
		return nil, fmt.Errorf("boat state dir %q must be absolute", cfg.StateDir)
	}
	return &Provider{
		Config: cfg,
		Runner: providers.OSRunner{},
		Client: &http.Client{},
		Base:   apiBase,
		Now:    time.Now,
		After:  time.After,
	}, nil
}

func (p *Provider) TTL() time.Duration { return p.Config.TTL }

func (p *Provider) Traits() providers.Traits {
	return providers.Traits{
		TailnetMode:       providers.TailnetKernel,
		Supervisor:        providers.SupervisorSystemd,
		Platform:          Platform,
		ManagedSystemBins: []string{"claude", "codex"},
		GoBuildJobs:       largeGoBuildJobs,
		CargoBuildJobs:    largeCargoJobs,
		GoMemoryLimit:     largeGoMemLimit,
		BuildCacheFloor:   largeCacheFloor,
		MemoryMax:         largeMemoryMax,
		MemoryHigh:        largeMemoryHigh,
	}
}

func (p *Provider) records() providers.Records {
	return providers.Records{Dir: filepath.Join(p.StateDir, Name, "machines")}
}

func (p *Provider) ValidateSpec(spec providers.Spec) error {
	if spec.Region != "" {
		return fmt.Errorf("boat does not take a region (%q)", spec.Region)
	}
	if spec.Image == "" {
		return errors.New("boat requires a saved snapshot name in image")
	}
	if !snapshotName.MatchString(spec.Image) {
		return fmt.Errorf("boat snapshot name %q must be 1 to 63 lowercase letters, digits, and hyphens starting with a letter or digit", spec.Image)
	}
	if !slices.Contains(validSizes, spec.Size) {
		return fmt.Errorf("boat size %q must be one of %s", spec.Size, strings.Join(validSizes, ", "))
	}
	return nil
}

func (p *Provider) Check(ctx context.Context) error {
	if _, err := p.authToken(); err != nil {
		return err
	}
	var out sandboxesResponse
	err := p.doJSON(ctx, http.MethodGet, "/sandboxes?limit=1", nil, nil, &out)
	var status *StatusError
	if errors.As(err, &status) && (status.Status == http.StatusUnauthorized || status.Status == http.StatusForbidden) {
		return fmt.Errorf("boat rejected the API key (%w); %s", status, authGuidance())
	}
	return err
}

func (p *Provider) Create(ctx context.Context, spec providers.Spec) (providers.Machine, error) {
	if err := providers.CheckName(spec.Name, nameLimit); err != nil {
		return providers.Machine{}, err
	}
	if err := p.ValidateSpec(spec); err != nil {
		return providers.Machine{}, err
	}
	var existing sandboxesResponse
	query := url.Values{"name": {spec.Name}, "limit": {"1"}}
	if err := p.doJSON(ctx, http.MethodGet, "/sandboxes?"+query.Encode(), nil, nil, &existing); err != nil {
		return providers.Machine{}, fmt.Errorf("check existing boat sandbox %s: %w", spec.Name, err)
	}
	if len(existing.Sandboxes) > 0 {
		return providers.Machine{}, fmt.Errorf("boat sandbox %s: %w", spec.Name, providers.ErrExists)
	}
	monitoring := false
	req := createSandboxRequest{
		Type:       spec.Size,
		TTLSeconds: int(p.Config.TTL.Seconds()),
		Labels:     spec.Labels,
		Name:       spec.Name,
		From:       spec.Image,
		FailFast:   true,
		Monitoring: &monitoring,
		NoEnv:      true,
		Env:        maps.Clone(spec.Env),
	}
	return p.createAndWait(ctx, req, spec.Allocated)
}

func (p *Provider) CreateFresh(ctx context.Context, name, size string, labels map[string]string) (providers.Machine, error) {
	if err := providers.CheckName(name, nameLimit); err != nil {
		return providers.Machine{}, err
	}
	if !slices.Contains(validSizes, size) {
		return providers.Machine{}, fmt.Errorf("boat size %q must be one of %s", size, strings.Join(validSizes, ", "))
	}
	monitoring := false
	req := createSandboxRequest{
		Type:       size,
		TTLSeconds: int(p.Config.TTL.Seconds()),
		Labels:     labels,
		Name:       name,
		FailFast:   true,
		Monitoring: &monitoring,
		NoEnv:      true,
	}
	return p.createAndWait(ctx, req, nil)
}

func (p *Provider) createAndWait(ctx context.Context, req createSandboxRequest, allocated func(context.Context, providers.Machine) error) (providers.Machine, error) {
	var created sandboxResponse
	err := p.doJSON(ctx, http.MethodPost, "/sandboxes", map[string]string{"Idempotency-Key": idempotencyKey()}, req, &created)
	var status *StatusError
	if errors.As(err, &status) && status.Status == http.StatusServiceUnavailable && req.FailFast {
		req.FailFast = false
		err = p.doJSON(ctx, http.MethodPost, "/sandboxes", map[string]string{"Idempotency-Key": idempotencyKey()}, req, &created)
	}
	if err != nil {
		return providers.Machine{}, fmt.Errorf("create boat sandbox %s: %w", req.Name, err)
	}
	if created.Sandbox.ID == "" {
		return providers.Machine{}, fmt.Errorf("create boat sandbox %s: response carried no sandbox id", req.Name)
	}
	machine := toMachine(created.Sandbox)
	if allocated != nil {
		if err := allocated(ctx, machine); err != nil {
			return machine, err
		}
	}
	ready, err := p.waitReady(ctx, created.Sandbox.ID)
	if err != nil {
		return machine, fmt.Errorf("wait for boat sandbox %s: %w", created.Sandbox.ID, err)
	}
	return toMachine(ready), nil
}

func (p *Provider) SaveSnapshot(ctx context.Context, sandboxID, name string) (SavedSnapshot, error) {
	if !snapshotName.MatchString(name) {
		return SavedSnapshot{}, fmt.Errorf("boat snapshot name %q must be 1 to 63 lowercase letters, digits, and hyphens starting with a letter or digit", name)
	}
	if err := p.WaitHydrated(ctx, sandboxID); err != nil {
		return SavedSnapshot{}, err
	}
	body := struct {
		SandboxID string `json:"sandboxId"`
		Name      string `json:"name"`
	}{SandboxID: sandboxID, Name: name}
	var out savedSnapshotResponse
	if err := p.doJSON(ctx, http.MethodPost, "/saved-snapshots", nil, body, &out); err != nil {
		return SavedSnapshot{}, fmt.Errorf("save boat snapshot %s from %s: %w", name, sandboxID, err)
	}
	for {
		switch out.Snapshot.Status {
		case "ready":
			return out.Snapshot, nil
		case "failed":
			return SavedSnapshot{}, fmt.Errorf("boat snapshot %s failed: %s", name, out.Snapshot.Error)
		}
		if err := p.sleep(ctx, pollInterval); err != nil {
			return SavedSnapshot{}, err
		}
		if err := p.doJSON(ctx, http.MethodGet, "/saved-snapshots/"+url.PathEscape(name), nil, nil, &out); err != nil {
			return SavedSnapshot{}, fmt.Errorf("poll boat snapshot %s: %w", name, err)
		}
	}
}

func (p *Provider) Get(ctx context.Context, id string) (providers.Machine, error) {
	box, err := p.getSandbox(ctx, id)
	if err != nil {
		return providers.Machine{}, err
	}
	return toMachine(box), nil
}

func (p *Provider) getSandbox(ctx context.Context, id string) (sandboxRecord, error) {
	var out sandboxResponse
	err := p.doJSON(ctx, http.MethodGet, "/sandboxes/"+url.PathEscape(id), nil, nil, &out)
	var status *StatusError
	if errors.As(err, &status) && status.Status == http.StatusNotFound {
		return sandboxRecord{}, fmt.Errorf("boat sandbox %s: %w", id, providers.ErrNotFound)
	}
	if err != nil {
		return sandboxRecord{}, fmt.Errorf("get boat sandbox %s: %w", id, err)
	}
	return out.Sandbox, nil
}

func (p *Provider) List(ctx context.Context, labels map[string]string) ([]providers.Machine, error) {
	keys := slices.Sorted(maps.Keys(labels))
	var machines []providers.Machine
	cursor := ""
	for {
		query := url.Values{"limit": {"100"}}
		for _, k := range keys {
			query.Add("label", k+"="+labels[k])
		}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		var out sandboxesResponse
		if err := p.doJSON(ctx, http.MethodGet, "/sandboxes?"+query.Encode(), nil, nil, &out); err != nil {
			return nil, fmt.Errorf("list boat sandboxes: %w", err)
		}
		for _, box := range out.Sandboxes {
			machines = append(machines, toMachine(box))
		}
		if !out.PageInfo.HasMore || out.PageInfo.NextCursor == "" {
			return machines, nil
		}
		cursor = out.PageInfo.NextCursor
	}
}

func (p *Provider) Wake(ctx context.Context, id string) error {
	box, err := p.getSandbox(ctx, id)
	if err != nil {
		return err
	}
	if isReady(box) {
		return nil
	}
	if box.State == "archiving" {
		if err := p.waitArchived(ctx, id); err != nil {
			return err
		}
		box.State = "archived"
	}
	switch box.State {
	case "archived":
		if err := p.doJSON(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/resume", nil, nil, nil); err != nil {
			return fmt.Errorf("resume boat sandbox %s: %w", id, err)
		}
	case "init", "provisioning", "provisioned", "cloning":
	default:
		return fmt.Errorf("boat sandbox %s is %s, which wake does not resume", id, box.State)
	}
	_, err = p.waitReady(ctx, id)
	return err
}

func (p *Provider) Suspend(ctx context.Context, id string) error {
	box, err := p.getSandbox(ctx, id)
	if err != nil {
		return err
	}
	if box.State == "archived" {
		return nil
	}
	if box.State != "archiving" {
		if err := p.waitBoxHydrated(ctx, id, box); err != nil {
			return err
		}
		if err := p.doJSON(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/stop", nil, nil, nil); err != nil {
			return fmt.Errorf("stop boat sandbox %s: %w", id, err)
		}
	}
	return p.waitArchived(ctx, id)
}

func (p *Provider) Extend(ctx context.Context, id string, by time.Duration) (time.Time, error) {
	if by < time.Second || by > maxTTL {
		return time.Time{}, fmt.Errorf("boat extend %s must be between 1s and %s", by, maxTTL)
	}
	seconds := int(math.Ceil(by.Seconds()))
	body := struct {
		TTLSeconds int `json:"ttlSeconds"`
	}{TTLSeconds: seconds}
	var out sandboxResponse
	err := p.doJSON(ctx, http.MethodPatch, "/sandboxes/"+url.PathEscape(id), nil, body, &out)
	var status *StatusError
	if errors.As(err, &status) && status.Status == http.StatusNotFound {
		return time.Time{}, fmt.Errorf("boat sandbox %s: %w", id, providers.ErrNotFound)
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("extend boat sandbox %s: %w", id, err)
	}
	if out.Sandbox.ArchiveAfter.IsZero() {
		return time.Time{}, fmt.Errorf("extend boat sandbox %s returned no archiveAfter deadline", id)
	}
	return out.Sandbox.ArchiveAfter, nil
}

func (p *Provider) Destroy(ctx context.Context, id string) error {
	var out deletionResponse
	err := p.doJSON(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id), map[string]string{"X-Ascii-Confirm-Delete": id}, nil, &out)
	var status *StatusError
	if errors.As(err, &status) && status.Status == http.StatusNotFound {
		return fmt.Errorf("boat sandbox %s: %w", id, providers.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("destroy boat sandbox %s: %w", id, err)
	}
	if opID := out.Operation.ID; opID != "" {
		for out.Operation.Status != "completed" {
			if out.Operation.Status == "blocked" {
				return fmt.Errorf("destroy boat sandbox %s: deletion operation %s is blocked", id, opID)
			}
			if err := p.sleep(ctx, pollInterval); err != nil {
				return err
			}
			if err := p.doJSON(ctx, http.MethodGet, "/deletion-operations/"+url.PathEscape(opID), nil, nil, &out); err != nil {
				return fmt.Errorf("poll deletion operation %s for boat sandbox %s: %w", opID, id, err)
			}
		}
	}
	return errors.Join(p.keys().remove(id), p.records().Remove(id))
}

func (p *Provider) waitReady(ctx context.Context, id string) (sandboxRecord, error) {
	for {
		box, err := p.getSandbox(ctx, id)
		if err != nil {
			return sandboxRecord{}, err
		}
		if isReady(box) {
			return box, nil
		}
		if box.State == "error" || box.State == "cancelled" {
			return sandboxRecord{}, fmt.Errorf("boat sandbox %s entered state %s: %s", id, box.State, box.Error)
		}
		if err := p.sleep(ctx, pollInterval); err != nil {
			return sandboxRecord{}, err
		}
	}
}

func (p *Provider) waitArchived(ctx context.Context, id string) error {
	for {
		box, err := p.getSandbox(ctx, id)
		if err != nil {
			return err
		}
		if box.State == "archived" {
			return nil
		}
		if box.State == "error" || box.State == "cancelled" {
			return fmt.Errorf("boat sandbox %s entered state %s while stopping: %s", id, box.State, box.Error)
		}
		if err := p.sleep(ctx, pollInterval); err != nil {
			return err
		}
	}
}

func (p *Provider) WaitHydrated(ctx context.Context, id string) error {
	box, err := p.getSandbox(ctx, id)
	if err != nil {
		return err
	}
	return p.waitBoxHydrated(ctx, id, box)
}

func (p *Provider) waitBoxHydrated(ctx context.Context, id string, box sandboxRecord) error {
	for !box.Hydrated {
		if box.State == "error" || box.State == "cancelled" {
			return fmt.Errorf("boat sandbox %s entered state %s while waiting for hydration: %s", id, box.State, box.Error)
		}
		if err := p.sleep(ctx, pollInterval); err != nil {
			return err
		}
		var err error
		box, err = p.getSandbox(ctx, id)
		if err != nil {
			return err
		}
	}
	return nil
}

func isReady(box sandboxRecord) bool {
	return box.State == "ready" || box.State == "idle" || box.State == "running"
}

func mapState(state string) providers.State {
	switch state {
	case "ready", "idle", "running":
		return providers.StateRunning
	case "archived", "archiving":
		return providers.StateSuspended
	default:
		return providers.StateUnknown
	}
}

func toMachine(box sandboxRecord) providers.Machine {
	return providers.Machine{
		ID:        box.ID,
		Provider:  Name,
		State:     mapState(box.State),
		CreatedAt: box.CreatedAt,
		Deadline:  box.ArchiveAfter,
		Labels:    maps.Clone(box.Labels),
	}
}

func (p *Provider) authToken() (string, error) {
	if p.Token != nil {
		token, err := p.Token()
		if err != nil {
			return "", err
		}
		if token == "" {
			return "", fmt.Errorf("boat API key is not configured; %s", authGuidance())
		}
		return token, nil
	}
	p.tokenOnce.Do(func() {
		p.tokenVal, p.tokenErr = resolveToken()
	})
	if p.tokenErr != nil {
		return "", p.tokenErr
	}
	if p.tokenVal == "" {
		return "", fmt.Errorf("boat API key is not configured; %s", authGuidance())
	}
	return p.tokenVal, nil
}

func (p *Provider) doStream(ctx context.Context, method, path string, headers map[string]string, payload any) (*http.Response, error) {
	token, err := p.authToken()
	if err != nil {
		return nil, err
	}
	var encoded []byte
	if payload != nil {
		encoded, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}
	for attempt := 0; attempt <= maxRateRetries; attempt++ {
		var body io.Reader
		if encoded != nil {
			body = bytes.NewReader(encoded)
		}
		req, err := http.NewRequestWithContext(ctx, method, p.Base+path, body)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if encoded != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := p.Client.Do(req)
		if err != nil {
			return nil, &transportError{method: method, path: path, err: err}
		}
		if resp.StatusCode == http.StatusTooManyRequests && attempt < maxRateRetries {
			wait := p.retryAfter(resp.Header.Get("Retry-After"))
			_ = resp.Body.Close()
			if err := p.sleep(ctx, wait); err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		return nil, parseStatusError(resp.StatusCode, raw)
	}
	return nil, &StatusError{Status: http.StatusTooManyRequests, Code: "rate_limited", Message: "too many 429 responses"}
}

func (p *Provider) doJSON(ctx context.Context, method, path string, headers map[string]string, payload, out any) error {
	resp, err := p.doStream(ctx, method, path, headers, payload)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("boat api %s %s: reading response: %w", method, path, err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("boat api %s %s: decode response: %w", method, path, err)
	}
	return nil
}

func parseStatusError(status int, raw []byte) error {
	var envelope apiErrorEnvelope
	if err := json.Unmarshal(raw, &envelope); err == nil && (envelope.Code != "" || envelope.Message != "") {
		return &StatusError{Status: status, Code: envelope.Code, Message: envelope.Message}
	}
	return &StatusError{Status: status, Message: strings.TrimSpace(string(raw))}
}

func (p *Provider) retryAfter(header string) time.Duration {
	header = strings.TrimSpace(header)
	if seconds, err := strconv.Atoi(header); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(header); err == nil {
		if wait := when.Sub(p.Now()); wait > 0 {
			return wait
		}
	}
	return pollInterval
}

func (p *Provider) sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.After(d):
		return nil
	}
}

func idempotencyKey() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}
