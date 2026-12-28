package sprites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/yasyf/cc-remote/internal/providers"
)

const (
	Name       = "sprites"
	DefaultCLI = "sprite"
	nameLimit  = 55
	user       = "sprite"
	pageSize   = 500
	localDisk  = "/tmp"
	// fs/read answers 502 to any response over about 64 MiB, measured Dec 3, 2026.
	downloadChunk = 64 << 20
)

const (
	blockDeviceCacheLimit = 5 << 30
	blockDeviceWriteFloor = 512 << 20
	platformFilesOnDisk   = 1 << 30
	localDiskReserve      = blockDeviceCacheLimit + blockDeviceWriteFloor + platformFilesOnDisk
)

const (
	containerMemoryMax  = 8 << 30
	containerMemoryHigh = containerMemoryMax - 512<<20
	goBuildJobs         = 3
	cargoBuildJobs      = 2
	goMemoryLimit       = 3 << 29
	buildCacheFloor     = 3 << 30
)

var unusedImageAgents = []string{
	".local/share/claude",
	".codex/packages/standalone",
	".local/share/cursor-agent",
	".local/bin/agent",
	".local/bin/cursor-agent",
	".local/bin/copilot",
	".local/bin/agy",
	".local/bin/muse",
	".local/bin/muse-bin-*",
	".grok",
	".local/bin/grok",
	".pi",
	".local/bin/pi",
}

var (
	pauseWithin  = 2 * time.Minute
	pauseEvery   = 5 * time.Second
	destroyTries = 3
	destroyPause = 2 * time.Second
)

const (
	StepValidate  CreateStep = "create.validate"
	StepPreflight CreateStep = "create.preflight"
	StepCommand   CreateStep = "create.command"
	StepReadback  CreateStep = "create.readback"
	StepRecord    CreateStep = "create.record"
)

const (
	startFailure    = "Error: failed to start sprite command: failed to connect"
	storageNotReady = "Storage not ready"
)

var startWaits = []time.Duration{2 * time.Second, 8 * time.Second}

type Config struct {
	Org      string `yaml:"org"`
	CLI      string `yaml:"cli"`
	StateDir string `yaml:"-"`
	Helper   string `yaml:"-"`
}

func (c Config) validate() error {
	switch {
	case c.Org == "":
		return errors.New("sprites needs an org; set it in the sprites config")
	case c.CLI == "" || c.Helper == "" || !filepath.IsAbs(c.StateDir):
		return errors.New("sprites needs a cli, a helper binary, and an absolute state directory")
	}
	return nil
}

type Provider struct {
	Config
	Runner providers.Runner
	token  func() string
	client *http.Client
	base   string
}

var (
	_ providers.Provider       = (*Provider)(nil)
	_ providers.StorageChecker = (*Provider)(nil)
)

type CreateStep string

type CreateError struct {
	Step CreateStep
	Err  error
}

type StatusError struct {
	Status int
}

func New(config Config) (*Provider, error) {
	if err := config.validate(); err != nil {
		return nil, err
	}
	return &Provider{Config: config, Runner: providers.OSRunner{}, token: credential(config.Org), client: http.DefaultClient, base: apiBase}, nil
}

func (p *Provider) Traits() providers.Traits {
	return providers.Traits{
		TailnetMode:      providers.TailnetKernel,
		Supervisor:       providers.SupervisorSpriteEnv,
		GoBuildJobs:      goBuildJobs,
		CargoBuildJobs:   cargoBuildJobs,
		GoMemoryLimit:    goMemoryLimit,
		BuildCacheFloor:  buildCacheFloor,
		MemoryMax:        containerMemoryMax,
		MemoryHigh:       containerMemoryHigh,
		LocalDisk:        localDisk,
		LocalDiskReserve: localDiskReserve,
		LocalDiskSkip:    unusedImageAgents,
	}
}

func (p *Provider) command(stdin io.Reader, args ...string) providers.Command {
	command := providers.Command{Name: p.CLI, Args: args, Stdin: stdin}
	if token := p.token(); token != "" {
		command.Env = []string{tokenEnv + "=" + token}
	}
	return command
}

func (p *Provider) records() providers.Records {
	return providers.Records{Dir: filepath.Join(p.StateDir, Name, "machines")}
}

func (p *Provider) Check(ctx context.Context) error {
	if _, err := exec.LookPath(p.CLI); err != nil {
		return fmt.Errorf("sprite CLI %q not found; install it from https://sprites.dev: %w", p.CLI, err)
	}
	status, body, err := p.api(ctx, http.MethodGet, "/v1/sprites?max_results=1")
	switch {
	case err != nil:
		return fmt.Errorf("sprites org %s is not reachable; run 'sprite login -o %s': %w", p.Org, p.Org, err)
	case status == 401 || status == 403:
		return fmt.Errorf("not logged in to sprites org %s; run 'sprite login -o %s'", p.Org, p.Org)
	case status != 200:
		return fmt.Errorf("sprites api answered %d: %s", status, bytes.TrimSpace(body))
	}
	return nil
}

func (p *Provider) ValidateSpec(spec providers.Spec) error {
	switch {
	case spec.Image != "":
		return fmt.Errorf("a sprite boots no image; provision %s after create instead of naming %q", spec.Name, spec.Image)
	case spec.Size != "":
		return fmt.Errorf("sprites have one size, not %q", spec.Size)
	case spec.Region != "":
		return fmt.Errorf("sprites choose no region, not %q", spec.Region)
	}
	return nil
}

func (p *Provider) Create(ctx context.Context, spec providers.Spec) (providers.Machine, error) {
	named := providers.Machine{ID: spec.Name, Provider: Name, State: providers.StateUnknown}
	if err := providers.CheckName(spec.Name, nameLimit); err != nil {
		return providers.Machine{}, &CreateError{Step: StepValidate, Err: err}
	}
	if err := p.ValidateSpec(spec); err != nil {
		return providers.Machine{}, &CreateError{Step: StepValidate, Err: err}
	}
	switch _, err := p.Get(ctx, spec.Name); {
	case err == nil:
		return providers.Machine{}, &CreateError{Step: StepPreflight, Err: fmt.Errorf("sprite %s: %w", spec.Name, providers.ErrExists)}
	case !errors.Is(err, providers.ErrNotFound):
		return providers.Machine{}, &CreateError{Step: StepPreflight, Err: err}
	}
	if _, err := providers.Output(ctx, p.Runner, p.command(nil, "create", "-o", p.Org, "--skip-console", spec.Name)); err != nil {
		if _, found := p.Get(ctx, spec.Name); found == nil {
			return named, &CreateError{Step: StepCommand, Err: fmt.Errorf("sprite %s: %w: %w", spec.Name, providers.ErrAmbiguous, err)}
		}
		return providers.Machine{}, &CreateError{Step: StepCommand, Err: fmt.Errorf("sprite %s: whether the create allocated it is unknown: %w", spec.Name, err)}
	}
	created, err := p.Get(ctx, spec.Name)
	if err != nil {
		return named, &CreateError{Step: StepReadback, Err: fmt.Errorf("sprite %s: %w: created but unreadable: %w", spec.Name, providers.ErrAmbiguous, err)}
	}
	if err := p.records().Save(spec.Name, spec.Labels, created.CreatedAt); err != nil {
		return named, &CreateError{Step: StepRecord, Err: fmt.Errorf("sprite %s: %w: created but its labels were not recorded: %w", spec.Name, providers.ErrAmbiguous, err)}
	}
	created.Labels = maps.Clone(spec.Labels)
	return created, nil
}

type sprite struct {
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

type service struct {
	Name  string `json:"name"`
	State struct {
		Status string `json:"status"`
	} `json:"state"`
}

type page struct {
	Sprites               []sprite `json:"sprites"`
	HasMore               bool     `json:"has_more"`
	NextContinuationToken string   `json:"next_continuation_token"`
}

func (p *Provider) machine(s sprite) (providers.Machine, error) {
	var state providers.State
	switch s.Status {
	case "running":
		state = providers.StateRunning
	case "warm", "cold":
		state = providers.StateSuspended
	default:
		return providers.Machine{}, fmt.Errorf("sprite %s has status %q", s.Name, s.Status)
	}
	labels, err := p.records().Labels(s.Name, s.CreatedAt)
	if err != nil {
		return providers.Machine{}, err
	}
	return providers.Machine{ID: s.Name, Provider: Name, State: state, CreatedAt: s.CreatedAt, Labels: labels}, nil
}

func (p *Provider) Get(ctx context.Context, id string) (providers.Machine, error) {
	if providers.CheckName(id, nameLimit) != nil {
		return providers.Machine{}, fmt.Errorf("sprite %q: %w", id, providers.ErrNotFound)
	}
	status, body, err := p.api(ctx, http.MethodGet, "/v1/sprites/"+id)
	if err != nil {
		return providers.Machine{}, err
	}
	switch status {
	case 200:
	case 404:
		return providers.Machine{}, fmt.Errorf("sprite %s: %w", id, providers.ErrNotFound)
	default:
		return providers.Machine{}, fmt.Errorf("%w for %s: %s", &StatusError{Status: status}, id, bytes.TrimSpace(body))
	}
	var found sprite
	if err := json.Unmarshal(body, &found); err != nil {
		return providers.Machine{}, fmt.Errorf("reading sprite %s: %w", id, err)
	}
	return p.machine(found)
}

func (p *Provider) List(ctx context.Context, labels map[string]string) ([]providers.Machine, error) {
	var machines []providers.Machine
	token := ""
	for {
		query := url.Values{"max_results": {strconv.Itoa(pageSize)}}
		if token != "" {
			query.Set("continuation_token", token)
		}
		status, body, err := p.api(ctx, http.MethodGet, "/v1/sprites?"+query.Encode())
		if err != nil {
			return nil, err
		}
		if status != 200 {
			return nil, fmt.Errorf("sprites api answered %d listing sprites: %s", status, bytes.TrimSpace(body))
		}
		var listed page
		if err := json.Unmarshal(body, &listed); err != nil {
			return nil, fmt.Errorf("reading the sprite list: %w", err)
		}
		for _, s := range listed.Sprites {
			machine, err := p.machine(s)
			if err != nil {
				return nil, err
			}
			if machine.HasLabels(labels) {
				machines = append(machines, machine)
			}
		}
		if !listed.HasMore {
			return machines, nil
		}
		token = listed.NextContinuationToken
	}
}

func (p *Provider) Wake(ctx context.Context, id string) error {
	result, err := p.Exec(ctx, id, []string{"true"}, nil)
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("waking sprite %s: exit %d: %s", id, result.ExitCode, bytes.TrimSpace(result.Stderr))
	}
	return nil
}

func (p *Provider) Suspend(ctx context.Context, id string) error {
	if _, err := p.Get(ctx, id); err != nil {
		return err
	}
	listed, err := p.services(ctx, id)
	if err != nil {
		return fmt.Errorf("suspending sprite %s: %w", id, err)
	}
	services := "/v1/sprites/" + id + "/services"
	for _, running := range listed {
		if running.State.Status == "stopped" {
			continue
		}
		status, body, err := p.api(ctx, http.MethodPost, services+"/"+url.PathEscape(running.Name)+"/stop")
		if err != nil {
			return err
		}
		if status/100 != 2 && status != 409 {
			return fmt.Errorf("suspending sprite %s: %w stopping service %s: %s", id, &StatusError{Status: status}, running.Name, bytes.TrimSpace(body))
		}
	}
	return p.paused(ctx, id)
}

func (p *Provider) CheckStorage(ctx context.Context, id string) error {
	_, err := p.services(ctx, id)
	return err
}

func (p *Provider) services(ctx context.Context, id string) ([]service, error) {
	status, body, err := p.api(ctx, http.MethodGet, "/v1/sprites/"+id+"/services")
	if err != nil {
		return nil, err
	}
	if status == 503 && string(bytes.TrimSpace(body)) == storageNotReady {
		return nil, fmt.Errorf("%w: listing its services answered 503 %s", providers.ErrNoStorage, storageNotReady)
	}
	if status != 200 {
		return nil, fmt.Errorf("%w listing its services: %s", &StatusError{Status: status}, bytes.TrimSpace(body))
	}
	var listed []service
	if err := json.Unmarshal(body, &listed); err != nil {
		return nil, fmt.Errorf("reading its services: %w", err)
	}
	return listed, nil
}

func (p *Provider) paused(ctx context.Context, id string) error {
	deadline := time.Now().Add(pauseWithin)
	for {
		machine, err := p.Get(ctx, id)
		if err != nil || machine.State != providers.StateRunning {
			return err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("suspending sprite %s: its services stopped, but it still runs %v later, so a session, request, or connection holds it, such as an open cc-remote orca forward", id, pauseWithin)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pauseEvery):
		}
	}
}

func (p *Provider) Destroy(ctx context.Context, id string) error {
	for try := 1; ; try++ {
		err := p.destroy(ctx, id)
		var answered *StatusError
		if !errors.As(err, &answered) || answered.Status < 500 || try == destroyTries {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(destroyPause << (try - 1)):
		}
	}
}

func (p *Provider) destroy(ctx context.Context, id string) error {
	if _, err := p.Get(ctx, id); err != nil {
		if errors.Is(err, providers.ErrNotFound) {
			return errors.Join(err, p.keys().remove(id), p.records().Remove(id))
		}
		return err
	}
	if _, err := providers.Output(ctx, p.Runner, p.command(nil, "destroy", "-o", p.Org, "-s", id, "--force")); err != nil {
		return err
	}
	switch _, err := p.Get(ctx, id); {
	case errors.Is(err, providers.ErrNotFound):
		return errors.Join(p.keys().remove(id), p.records().Remove(id))
	case err != nil:
		return err
	}
	return nil
}

func (p *Provider) Exec(ctx context.Context, id string, cmd []string, stdin io.Reader) (providers.Result, error) {
	result, err := p.Stream(ctx, id, cmd, stdin, nil)
	if err == nil && neverStarted(result, 0) {
		return providers.Result{}, fmt.Errorf("sprite %s: %s", id, bytes.TrimSpace(result.Stderr))
	}
	return result, err
}

func (p *Provider) Stream(ctx context.Context, id string, cmd []string, stdin io.Reader, stdout io.Writer) (providers.Result, error) {
	if providers.CheckName(id, nameLimit) != nil {
		return providers.Result{}, fmt.Errorf("sprite %q: %w", id, providers.ErrNotFound)
	}
	args := []string{"exec", "-o", p.Org, "-s", id, "--no-port-forward"}
	if stdin == nil {
		args = append(args, "--no-stdin")
	}
	var streamed byteCount
	run := func() (providers.Result, error) {
		command := p.command(stdin, append(append(args, "--"), cmd...)...)
		if stdout != nil {
			command.Stdout = io.MultiWriter(stdout, &streamed)
		}
		return p.Runner.Run(ctx, command)
	}
	result, err := run()
	for _, wait := range startWaits {
		if err != nil || !neverStarted(result, streamed) || !rewound(stdin) {
			break
		}
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(wait):
		}
		result, err = run()
	}
	if err != nil || result.ExitCode == 0 {
		return result, err
	}
	_, err = p.Get(ctx, id)
	return result, err
}

func neverStarted(result providers.Result, streamed byteCount) bool {
	return result.ExitCode != 0 && len(result.Stdout) == 0 && streamed == 0 && bytes.HasPrefix(result.Stderr, []byte(startFailure))
}

func rewound(stdin io.Reader) bool {
	if stdin == nil {
		return true
	}
	seeker, ok := stdin.(io.Seeker)
	if !ok {
		return false
	}
	_, err := seeker.Seek(0, io.SeekStart)
	return err == nil
}

func (p *Provider) Download(ctx context.Context, id, path string, w io.Writer) error {
	if _, err := p.Get(ctx, id); err != nil {
		return err
	}
	read := "/v1/sprites/" + id + "/fs/read?path=" + url.QueryEscape(path)
	probe, err := providers.Output(ctx, p.Runner, p.command(nil, "api", "-o", p.Org, read, "--", "-sS", "-f", "-r", "0-0", "-o", "/dev/null", "-w", "%header{content-range}"))
	if err != nil {
		return fmt.Errorf("downloading %s from sprite %s: %w", path, id, err)
	}
	_, total, found := strings.Cut(string(probe), "/")
	size, err := strconv.ParseInt(total, 10, 64)
	if !found || err != nil {
		return fmt.Errorf("downloading %s from sprite %s: its first byte answered content-range %q, not bytes 0-0/<size>", path, id, probe)
	}
	for start := int64(0); start < size; start += downloadChunk {
		end := min(start+downloadChunk, size) - 1
		var got byteCount
		command := p.command(nil, "api", "-o", p.Org, read, "--", "-sS", "-f", "-r", fmt.Sprintf("%d-%d", start, end))
		command.Stdout = io.MultiWriter(w, &got)
		if _, err := providers.Output(ctx, p.Runner, command); err != nil {
			return fmt.Errorf("downloading %s from sprite %s: %w", path, id, err)
		}
		if want := end - start + 1; int64(got) != want {
			return fmt.Errorf("downloading %s from sprite %s: bytes %d-%d of %d arrived as %d bytes, want %d", path, id, start, end, size, got, want)
		}
	}
	return nil
}

type byteCount int64

func (c *byteCount) Write(p []byte) (int, error) {
	*c += byteCount(len(p))
	return len(p), nil
}

func (p *Provider) api(ctx context.Context, method, path string) (int, []byte, error) {
	token := p.token()
	if token == "" {
		return p.cliAPI(ctx, method, path)
	}
	request, err := http.NewRequestWithContext(ctx, method, p.base+path, nil)
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := p.client.Do(request)
	if err != nil {
		return 0, nil, fmt.Errorf("sprites api %s %s: %w", method, path, err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return 0, nil, fmt.Errorf("sprites api %s %s: reading the answer: %w", method, path, err)
	}
	return response.StatusCode, body, nil
}

func (p *Provider) cliAPI(ctx context.Context, method, path string) (int, []byte, error) {
	args := []string{"api", "-o", p.Org, path, "--", "-sS", "-w", "\n%{http_code}"}
	if method != http.MethodGet {
		args = append(args, "-X", method)
	}
	out, err := providers.Output(ctx, p.Runner, p.command(nil, args...))
	if err != nil {
		return 0, nil, err
	}
	cut := bytes.LastIndexByte(out, '\n')
	if cut < 0 {
		return 0, nil, fmt.Errorf("sprite api %s printed no status: %q", path, out)
	}
	status, err := strconv.Atoi(strings.TrimSpace(string(out[cut+1:])))
	if err != nil {
		return 0, nil, fmt.Errorf("sprite api %s printed no status: %q", path, out)
	}
	return status, out[:cut], nil
}

func (e *CreateError) Error() string { return e.Err.Error() }

func (e *CreateError) Unwrap() error { return e.Err }

func (e *StatusError) Error() string { return fmt.Sprintf("sprites api answered %d", e.Status) }
