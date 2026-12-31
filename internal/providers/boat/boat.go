package boat

import (
	"bytes"
	"cmp"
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

	ErrSnapshotExpired = errors.New("sandbox snapshot expired or deleted")
	ErrNoSnapshot      = errors.New("sandbox has no snapshot to resume")

	validSizes   = []string{"small", "default", "large", "xlarge"}
	snapshotName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	sandboxID    = regexp.MustCompile(`^bx_[a-z0-9]+$`)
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
	Status     int
	Code       string
	Message    string
	Window     string
	Limit      int
	Cause      string
	FreesAt    time.Time
	retryAfter time.Duration
}

func (e *StatusError) StartWindow() string {
	return validStartWindow(e.Window)
}

func (e *StatusError) StartWindowExhausted() bool {
	return e.Status == http.StatusTooManyRequests && (e.StartWindow() != "" || !e.FreesAt.IsZero())
}

func (e *StatusError) Error() string {
	if e.StartWindowExhausted() {
		var parts []string
		if e.Limit > 0 {
			parts = append(parts, fmt.Sprintf("limit %d", e.Limit))
		}
		if cause := validStartCause(e.Cause); cause != "" {
			parts = append(parts, "cause "+cause)
		}
		if !e.FreesAt.IsZero() {
			parts = append(parts, "freesAt "+e.FreesAt.UTC().Format(time.RFC3339))
		}
		subject := "start window exhausted"
		if window := e.StartWindow(); window != "" {
			subject = window + " " + subject
		}
		if len(parts) > 0 {
			return fmt.Sprintf("boat api HTTP %d (start_window_exhausted): %s (%s)", e.Status, subject, strings.Join(parts, ", "))
		}
		return fmt.Sprintf("boat api HTTP %d (start_window_exhausted): %s", e.Status, subject)
	}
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

type stopOperation struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  string `json:"error"`
}

type sandboxRecord struct {
	ID                string            `json:"id"`
	Name              string            `json:"name"`
	State             string            `json:"state"`
	Error             string            `json:"error"`
	Labels            map[string]string `json:"labels"`
	Hydrated          bool              `json:"hydrated"`
	Type              string            `json:"type"`
	IP                string            `json:"ip"`
	SSHEndpoint       string            `json:"sshEndpoint"`
	CreatedAt         time.Time         `json:"createdAt"`
	UpdatedAt         time.Time         `json:"updatedAt"`
	ArchiveAfter      time.Time         `json:"archiveAfter"`
	DataExpiredAt     time.Time         `json:"dataExpiredAt"`
	TTLSeconds        int               `json:"ttlSeconds"`
	Snapshots         *bool             `json:"snapshots"`
	SnapshotAvailable *bool             `json:"snapshotAvailable"`
	Stop              *stopOperation    `json:"stop"`
}

type sandboxResponse struct {
	Sandbox sandboxRecord `json:"sandbox"`
}

type sandboxActionResponse struct {
	Operation *stopOperation `json:"operation"`
}

type stopSandboxRequest struct {
	RequireDiskRetention bool `json:"requireDiskRetention,omitempty"`
}

type resumeSandboxRequest struct {
	TTLSeconds *int `json:"ttlSeconds,omitempty"`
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
	TTLSeconds *int              `json:"ttlSeconds"`
	Labels     map[string]string `json:"labels,omitempty"`
	Name       string            `json:"name,omitempty"`
	From       string            `json:"from,omitempty"`
	FailFast   bool              `json:"failFast,omitempty"`
	Monitoring *bool             `json:"monitoring,omitempty"`
	NoEnv      bool              `json:"noEnv,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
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

type startWindowEnvelope struct {
	Window  string `json:"window"`
	Limit   int    `json:"limit"`
	FreesAt string `json:"freesAt"`
}

type apiErrorDetails struct {
	Window            string `json:"window"`
	Limit             int    `json:"limit"`
	Cause             string `json:"cause"`
	NextStartAt       string `json:"nextStartAt"`
	FreesAt           string `json:"freesAt"`
	RetryAfterSeconds int    `json:"retryAfterSeconds"`
}

type apiErrorEnvelope struct {
	Code              string               `json:"code"`
	Message           string               `json:"message"`
	Window            string               `json:"window"`
	Limit             int                  `json:"limit"`
	Cause             string               `json:"cause"`
	NextStartAt       string               `json:"nextStartAt"`
	FreesAt           string               `json:"freesAt"`
	RetryAfterSeconds int                  `json:"retryAfterSeconds"`
	StartWindowFull   *startWindowEnvelope `json:"startWindowFull"`
	Error             json.RawMessage      `json:"error"`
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

func IsSandboxID(id string) bool {
	return sandboxID.MatchString(id)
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
	exists, err := p.HasNamed(ctx, spec.Name)
	if err != nil {
		return providers.Machine{}, err
	}
	if exists {
		return providers.Machine{}, fmt.Errorf("boat sandbox %s: %w", spec.Name, providers.ErrExists)
	}
	var ttl *int
	if !spec.NoTTL {
		seconds := int(p.Config.TTL.Seconds())
		ttl = &seconds
	}
	monitoring := false
	req := createSandboxRequest{
		Type:       spec.Size,
		TTLSeconds: ttl,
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
	seconds := int(p.Config.TTL.Seconds())
	monitoring := false
	req := createSandboxRequest{
		Type:       size,
		TTLSeconds: &seconds,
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

func (p *Provider) HasNamed(ctx context.Context, name string) (bool, error) {
	var existing sandboxesResponse
	query := url.Values{"name": {name}, "limit": {"1"}}
	if err := p.doJSON(ctx, http.MethodGet, "/sandboxes?"+query.Encode(), nil, nil, &existing); err != nil {
		return false, fmt.Errorf("check existing boat sandbox %s: %w", name, err)
	}
	if existing.Sandboxes == nil {
		return false, fmt.Errorf("check existing boat sandbox %s: response omitted sandboxes", name)
	}
	if len(existing.Sandboxes) > 0 {
		return true, nil
	}
	if existing.PageInfo.HasMore {
		return false, fmt.Errorf("check existing boat sandbox %s: response returned no sandboxes with hasMore", name)
	}
	return false, nil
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
		if out.Sandboxes == nil {
			return nil, errors.New("list boat sandboxes: response omitted sandboxes")
		}
		for _, box := range out.Sandboxes {
			machines = append(machines, toMachine(box))
		}
		if !out.PageInfo.HasMore {
			return machines, nil
		}
		if out.PageInfo.NextCursor == "" {
			return nil, errors.New("list boat sandboxes: response set hasMore with no nextCursor")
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
		stopID := ""
		if box.Stop != nil {
			stopID = box.Stop.ID
		}
		box, err = p.waitArchived(ctx, id, stopID)
		if err != nil {
			return err
		}
	}
	switch box.State {
	case "archived":
		if err := checkResumable(id, box); err != nil {
			return err
		}
		var req any
		if p.Config.TTL > 0 {
			seconds := int(p.Config.TTL.Seconds())
			req = resumeSandboxRequest{TTLSeconds: &seconds}
		}
		if err := p.doJSON(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/resume", nil, req, nil); err != nil {
			return mapResumeError(id, err)
		}
	case "init", "provisioning", "provisioned", "cloning":
	default:
		if box.Error != "" {
			return fmt.Errorf("boat sandbox %s is %s, which wake does not resume: %s", id, box.State, box.Error)
		}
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
	switch box.State {
	case "archived":
		return nil
	case "error", "cancelled":
		if box.Error != "" {
			return fmt.Errorf("boat sandbox %s is %s, which suspend does not snapshot: %s", id, box.State, box.Error)
		}
		return fmt.Errorf("boat sandbox %s is %s, which suspend does not snapshot", id, box.State)
	case "archiving":
		stopID := ""
		if box.Stop != nil {
			stopID = box.Stop.ID
		}
		_, err = p.waitArchived(ctx, id, stopID)
		return err
	}
	if err := p.waitBoxHydrated(ctx, id, box); err != nil {
		return err
	}
	var out sandboxActionResponse
	if err := p.doJSON(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/stop", nil, stopSandboxRequest{RequireDiskRetention: true}, &out); err != nil {
		return mapSandboxNotFound(id, "stop", err)
	}
	stopID := ""
	if out.Operation != nil {
		if err := stopOperationError(id, out.Operation); err != nil {
			return err
		}
		stopID = out.Operation.ID
	}
	_, err = p.waitArchived(ctx, id, stopID)
	return err
}

func checkResumable(id string, box sandboxRecord) error {
	if !box.DataExpiredAt.IsZero() {
		return fmt.Errorf("resume boat sandbox %s: %w (expired %s)", id, ErrSnapshotExpired, box.DataExpiredAt.UTC().Format(time.RFC3339))
	}
	if box.Snapshots != nil && !*box.Snapshots {
		return fmt.Errorf("resume boat sandbox %s: %w (snapshots are disabled)", id, ErrNoSnapshot)
	}
	if box.SnapshotAvailable != nil && !*box.SnapshotAvailable {
		return fmt.Errorf("resume boat sandbox %s: %w", id, ErrNoSnapshot)
	}
	return nil
}

func mapResumeError(id string, err error) error {
	var status *StatusError
	if errors.As(err, &status) {
		switch {
		case status.Status == http.StatusNotFound:
			return fmt.Errorf("boat sandbox %s: %w", id, providers.ErrNotFound)
		case status.Status == http.StatusConflict && status.Code == "snapshot_data_expired":
			return fmt.Errorf("resume boat sandbox %s: %w: %w", id, ErrSnapshotExpired, status)
		case status.Status == http.StatusConflict && status.Code == "no_snapshot":
			return fmt.Errorf("resume boat sandbox %s: %w: %w", id, ErrNoSnapshot, status)
		}
	}
	return fmt.Errorf("resume boat sandbox %s: %w", id, err)
}

func stopOperationError(id string, op *stopOperation) error {
	switch op.Status {
	case "failed":
		return fmt.Errorf("stop boat sandbox %s failed: %s", id, cmp.Or(op.Error, "snapshot save failed"))
	case "superseded":
		return fmt.Errorf("stop boat sandbox %s was superseded by a resume", id)
	default:
		return nil
	}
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
	err := p.doJSON(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id), map[string]string{"X-Ascii-Confirm-Delete": id}, nil, nil)
	var status *StatusError
	if errors.As(err, &status) && status.Status == http.StatusNotFound {
		return fmt.Errorf("boat sandbox %s: %w", id, providers.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("destroy boat sandbox %s: %w", id, err)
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

func (p *Provider) waitArchived(ctx context.Context, id, stopID string) (sandboxRecord, error) {
	for {
		box, err := p.getSandbox(ctx, id)
		if err != nil {
			return sandboxRecord{}, err
		}
		if box.State == "archived" {
			return box, nil
		}
		if box.Stop != nil && (stopID == "" || box.Stop.ID == stopID) {
			if err := stopOperationError(id, box.Stop); err != nil {
				return sandboxRecord{}, err
			}
		}
		if box.State == "error" || box.State == "cancelled" {
			return sandboxRecord{}, fmt.Errorf("boat sandbox %s entered state %s while stopping: %s", id, box.State, box.Error)
		}
		if err := p.sleep(ctx, pollInterval); err != nil {
			return sandboxRecord{}, err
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
	for attempt := 0; ; attempt++ {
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
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		statusErr := parseStatusError(resp.StatusCode, raw)
		countRestoring(ctx, statusErr)
		if resp.StatusCode == http.StatusTooManyRequests {
			if statusErr.FreesAt.IsZero() {
				switch {
				case statusErr.retryAfter > 0:
					statusErr.FreesAt = p.Now().Add(statusErr.retryAfter).UTC()
				case statusErr.Window != "":
					if wait, ok := p.parseRetryAfter(resp.Header.Get("Retry-After")); ok {
						statusErr.FreesAt = p.Now().Add(wait).UTC()
					}
				}
			}
			if !statusErr.StartWindowExhausted() && attempt < maxRateRetries {
				wait := p.retryAfter(resp.Header.Get("Retry-After"))
				if err := p.sleep(ctx, wait); err != nil {
					return nil, err
				}
				continue
			}
		}
		return nil, statusErr
	}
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

func parseStatusError(status int, raw []byte) *StatusError {
	var envelope apiErrorEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return &StatusError{Status: status, Message: strings.TrimSpace(string(raw))}
	}
	var nested struct {
		Code    string           `json:"code"`
		Message string           `json:"message"`
		Details *apiErrorDetails `json:"details"`
	}
	if trimmed := bytes.TrimSpace(envelope.Error); len(trimmed) > 0 && trimmed[0] == '{' {
		_ = json.Unmarshal(trimmed, &nested)
	}
	window := envelope.Window
	limit := envelope.Limit
	cause := envelope.Cause
	freesRaw := cmp.Or(envelope.FreesAt, envelope.NextStartAt)
	retrySec := envelope.RetryAfterSeconds
	if envelope.StartWindowFull != nil {
		window = cmp.Or(window, envelope.StartWindowFull.Window)
		limit = cmp.Or(limit, envelope.StartWindowFull.Limit)
		freesRaw = cmp.Or(freesRaw, envelope.StartWindowFull.FreesAt)
	}
	if nested.Details != nil {
		window = cmp.Or(window, nested.Details.Window)
		limit = cmp.Or(limit, nested.Details.Limit)
		cause = cmp.Or(cause, nested.Details.Cause)
		freesRaw = cmp.Or(freesRaw, nested.Details.FreesAt, nested.Details.NextStartAt)
		retrySec = cmp.Or(retrySec, nested.Details.RetryAfterSeconds)
	}
	statusErr := &StatusError{
		Status:     status,
		Code:       cmp.Or(envelope.Code, nested.Code),
		Message:    cmp.Or(envelope.Message, nested.Message),
		Window:     validStartWindow(window),
		Limit:      max(limit, 0),
		Cause:      validStartCause(cause),
		FreesAt:    parseTimestamp(freesRaw),
		retryAfter: time.Duration(max(retrySec, 0)) * time.Second,
	}
	if statusErr.Code == "" && statusErr.Message == "" && !statusErr.StartWindowExhausted() {
		statusErr.Message = strings.TrimSpace(string(raw))
	}
	return statusErr
}

func validStartWindow(window string) string {
	switch window {
	case "minute", "hour", "day":
		return window
	default:
		return ""
	}
}

func validStartCause(cause string) string {
	switch cause {
	case "trial", "plan", "cap", "ceiling":
		return cause
	default:
		return ""
	}
}

func parseTimestamp(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func (p *Provider) parseRetryAfter(header string) (time.Duration, bool) {
	header = strings.TrimSpace(header)
	if seconds, err := strconv.Atoi(header); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second, true
	}
	if when, err := http.ParseTime(header); err == nil {
		if wait := when.Sub(p.Now()); wait > 0 {
			return wait, true
		}
	}
	return 0, false
}

func (p *Provider) retryAfter(header string) time.Duration {
	if wait, ok := p.parseRetryAfter(header); ok {
		return wait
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
