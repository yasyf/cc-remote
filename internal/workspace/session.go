package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/images"
	"github.com/yasyf/cc-remote/internal/keys"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/state"
	"github.com/yasyf/cc-remote/internal/tailnet"
)

const (
	LabelWorkspace      = "cc-remote/workspace"
	LabelProfile        = "cc-remote/profile"
	LabelPool           = "cc-remote/pool"
	poolSchema          = "1"
	tailnetTimeout      = 60 * time.Second
	urlCommandTimeout   = 60 * time.Second
	urlCommandWaitDelay = 2 * time.Second
	payloadMountWithin  = 3 * time.Minute
	bindHomeWithin      = 2 * time.Minute
	wakeWithin          = 5 * time.Minute
	signedURLReuse      = 3 * time.Minute
	signedURLFloor      = 10 * time.Minute
)

type Session struct {
	Config     *config.Config
	Provider   providers.Provider
	Kind       string
	Profile    string
	Platform   Platform
	State      state.Dir
	Enroller   *tailnet.Enroller
	Log        *slog.Logger
	Stderr     io.Writer
	Token      func(context.Context) (string, error)
	Retain     func(ctx context.Context, record *Record) error
	Alongside  func(ctx context.Context, machine string) error
	AfterTools func(ctx context.Context, machine string)
	Now        func() time.Time
	Scripts    images.Scripts
	Stamp      string

	profile          config.Profile
	labels           []LabelledEnv
	image            string
	imageSpec        string
	baked            []byte
	home             string
	payload          *config.Payload
	closure          bool
	captainHook      bool
	privatePlugins   bool
	tailnetFromTools bool
	stderr           sync.Mutex
}

func (s *Session) inPlace() bool {
	return s.image == ""
}

func Open(cfg *config.Config, provider providers.Provider, kind, profile string, platform Platform) (*Session, error) {
	spec, err := cfg.ProfileNamed(profile)
	if err != nil {
		return nil, err
	}
	machine := spec.Machine[kind]
	err = provider.ValidateSpec(providers.Spec{Name: "workspace", Profile: profile, Image: machine.Image, Size: machine.Size, Region: machine.Region})
	if err != nil {
		return nil, err
	}
	if supervisor := provider.Traits().Supervisor; machine.Payload != nil && supervisor != providers.SupervisorSpriteEnv {
		return nil, fmt.Errorf("profile %s: machine %s mounts a payload, which only a %s host remounts at boot; provider %s runs %s", profile, kind, providers.SupervisorSpriteEnv, kind, supervisor)
	}
	rendered, err := render(cfg, kind, profile, machine, machine.Payload != nil, provider.Traits())
	if err != nil {
		return nil, err
	}
	if machine.Payload != nil && !rendered.closure {
		return nil, fmt.Errorf("profile %s: machine %s mounts a payload, which needs apt.payload in the inventory; only a closure payload is admitted and mounted", profile, kind)
	}
	if machine.Payload != nil && machine.Payload.Packages == nil {
		return nil, fmt.Errorf("profile %s: machine %s mounts a payload whose inventory declares apt.payload, so it installs the resident packages from the archive its payload build wrote; pin it under payload.packages", profile, kind)
	}
	if err := coverEnv(cfg.Forwards, rendered.scripts.Env); err != nil {
		return nil, err
	}
	s := &Session{
		Config:           cfg,
		Provider:         provider,
		Kind:             kind,
		Profile:          profile,
		Platform:         platform,
		State:            cfg.State(),
		Log:              slog.Default(),
		Stderr:           os.Stderr,
		Now:              time.Now,
		Scripts:          rendered.scripts,
		Stamp:            rendered.stamp,
		profile:          spec,
		image:            machine.Image,
		imageSpec:        rendered.imageSpec,
		baked:            rendered.baked,
		home:             rendered.home,
		payload:          machine.Payload,
		closure:          rendered.closure,
		captainHook:      rendered.captainHook,
		privatePlugins:   rendered.private,
		tailnetFromTools: rendered.tailnetFromTools,
	}
	s.Token = s.gitToken
	for _, forward := range cfg.Forwards {
		s.labels = append(s.labels, LabelledEnv{Label: forward.Label, Env: forward.Env})
	}
	if cfg.Tailnet != nil {
		s.Enroller = &tailnet.Enroller{
			Connect:  s.tailnetClient,
			Bindings: tailnet.Bindings{Dir: s.State.Tailnet()},
			Daemon:   platform.Daemon,
			Log:      s.Log,
		}
	}
	return s, nil
}

type rendered struct {
	scripts          images.Scripts
	stamp            string
	imageSpec        string
	baked            []byte
	home             string
	private          bool
	tailnetFromTools bool
	closure          bool
	captainHook      bool
}

func render(cfg *config.Config, kind, profile string, machine config.Machine, payload bool, traits providers.Traits) (rendered, error) {
	inventory, err := images.Load(cfg.ScriptPath(cfg.Inventory))
	if err != nil {
		return rendered{}, err
	}
	if !payload {
		inventory.Apt.Payload = nil
	}
	scripts, err := images.Render(inventory, profile, traits.ManagedSystemBins...)
	if err != nil {
		return rendered{}, err
	}
	out := rendered{
		scripts:          scripts,
		private:          inventory.PrivateSources(profile),
		tailnetFromTools: inventory.TailnetFromTools(),
		closure:          inventory.Apt.Payload != nil,
		captainHook:      inventory.CaptainHook != nil,
	}
	if machine.Image == "" {
		var payload, packages string
		if machine.Payload != nil {
			payload = machine.Payload.SHA256
		}
		if machine.Payload != nil && machine.Payload.Packages != nil {
			packages = machine.Payload.Packages.SHA256
		}
		out.stamp = images.Stamp(scripts, nil, payload, packages)
		return out, nil
	}
	if kind == boat.Name {
		out.stamp = images.Stamp(scripts, nil, "", "")
		out.imageSpec = scripts.Fingerprint()
		return out, nil
	}
	image, err := images.RenderImage(inventory, profile, traits.Platform)
	if err != nil {
		return rendered{}, err
	}
	out.stamp, out.imageSpec, out.baked = images.Stamp(scripts, &image, "", ""), image.Fingerprint(), image.Manifest
	var baked images.Baked
	if err := json.Unmarshal(image.Manifest, &baked); err != nil {
		return rendered{}, fmt.Errorf("read the rendered image manifest: %w", err)
	}
	out.home = baked.Home
	return out, nil
}

func coverEnv(forwards []config.Forward, declared []string) error {
	names := make([]string, 0, len(forwards))
	for _, forward := range forwards {
		names = append(names, forward.Env)
	}
	slices.Sort(names)
	if want := slices.Sorted(slices.Values(declared)); !slices.Equal(names, want) {
		return fmt.Errorf("forwards export %v but the inventory's configure.env declares %v; the two must name the same variables", names, want)
	}
	return nil
}

func (s *Session) tailnetClient(ctx context.Context) (*tailnet.Client, error) {
	credential, err := tailnet.LoadCredential(ctx, s.Config.Tailnet.KeychainService)
	if err != nil {
		return nil, err
	}
	return &tailnet.Client{
		Tag:        s.Config.Tailnet.Tag,
		Base:       s.Config.Tailnet.API,
		Credential: credential,
		HTTP:       &http.Client{Timeout: tailnetTimeout},
	}, nil
}

func (s *Session) gitToken(ctx context.Context) (string, error) {
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if token := os.Getenv(name); token != "" {
			return token, nil
		}
	}
	command := s.Config.Git.TokenCommand
	out, err := exec.CommandContext(ctx, command[0], command[1:]...).Output()
	if err != nil {
		return "", fmt.Errorf("no GH_TOKEN or GITHUB_TOKEN, and %q failed: %w", strings.Join(command, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (s *Session) ProjectRoot() string {
	return s.Config.ProjectRoot(s.Kind)
}

func (s *Session) spec(name string, labels, env map[string]string, allocated func(context.Context, providers.Machine) error) providers.Spec {
	machine := s.profile.Machine[s.Kind]
	labels[LabelProfile] = s.Profile
	return providers.Spec{Name: name, Profile: s.Profile, Image: machine.Image, Size: machine.Size, Region: machine.Region, Root: s.Config.Roots[s.Kind], Home: s.home, Labels: labels, Env: env, NoTTL: labels[LabelPool] != "", Allocated: allocated}
}

func (s *Session) boatAgentEnv(ctx context.Context) (map[string]string, error) {
	if s.Kind != boat.Name {
		return nil, nil
	}
	var env map[string]string
	for _, entry := range []struct {
		name     string
		variable string
	}{
		{name: config.KeyAnthropic, variable: "ANTHROPIC_API_KEY"},
		{name: config.KeyOpenAI, variable: "OPENAI_API_KEY"},
	} {
		command, ok := s.Config.Orca.Keys[entry.name]
		if !ok {
			continue
		}
		val, err := keys.Capture(ctx, s.State, command)
		if err != nil {
			clear(env)
			return nil, fmt.Errorf("%s %w", entry.name, err)
		}
		if env == nil {
			env = map[string]string{}
		}
		env[entry.variable] = string(val)
		clear(val)
	}
	return env, nil
}

func (s *Session) allocated(record *Record) func(context.Context, providers.Machine) error {
	return func(ctx context.Context, machine providers.Machine) error {
		record.Machine, record.Compute, record.Deadline = machine.ID, machine.Compute, machine.Deadline
		if err := s.save(record); err != nil {
			return err
		}
		if s.Retain == nil {
			return nil
		}
		return s.Retain(ctx, record)
	}
}

type runner struct {
	session *Session
	machine string
}

func (r runner) Run(ctx context.Context, script string, stdin io.Reader) ([]byte, error) {
	return r.session.run(ctx, r.machine, script, stdin)
}

type ExitError struct {
	Code int
	text string
}

func (e *ExitError) Error() string { return e.text }

func (e *ExitError) ExitCode() int { return e.Code }

func (s *Session) run(ctx context.Context, machine, script string, stdin io.Reader) ([]byte, error) {
	return s.execute(ctx, machine, []string{"sh", "-c", script}, stdin)
}

func (s *Session) execute(ctx context.Context, machine string, argv []string, stdin io.Reader) ([]byte, error) {
	countExec(ctx)
	result, err := s.Provider.Exec(ctx, machine, argv, stdin)
	if err != nil {
		return nil, err
	}
	if err := s.writeStderr(result.Stderr); err != nil {
		return nil, err
	}
	if result.ExitCode != 0 {
		return result.Stdout, &ExitError{Code: result.ExitCode, text: fmt.Sprintf("%s on %s exited %d: %s", argv[0], machine, result.ExitCode, bytes.TrimSpace(result.Stderr))}
	}
	return result.Stdout, nil
}

func (s *Session) writeStderr(output []byte) error {
	s.stderr.Lock()
	defer s.stderr.Unlock()
	_, err := s.Stderr.Write(output)
	return err
}

func (s *Session) exec(machine string) images.Exec {
	return func(ctx context.Context, argv []string, stdin io.Reader) error {
		_, err := s.execute(ctx, machine, argv, stdin)
		return err
	}
}

func (s *Session) output(machine string) images.Capture {
	return func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
		return s.execute(ctx, machine, argv, stdin)
	}
}

func (s *Session) capture(machine string) images.Capture {
	return func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
		countExec(ctx)
		result, err := s.Provider.Exec(ctx, machine, argv, stdin)
		if err != nil {
			return nil, err
		}
		if result.ExitCode != 0 {
			return nil, &ExitError{Code: result.ExitCode, text: fmt.Sprintf("%s on %s exited %d", argv[0], machine, result.ExitCode)}
		}
		return result.Stdout, nil
	}
}

func (s *Session) verifyTailnet(ctx context.Context) error {
	if s.Enroller == nil {
		return nil
	}
	_, err := s.Enroller.Client(ctx)
	return err
}

var (
	ErrNotRecorded = errors.New("no workspace is recorded")
	ErrUnverified  = errors.New("never confirmed")
	ErrStale       = errors.New("workspace is stale")
)

func (s *Session) Recorded(name string) (*Record, error) {
	record := &Record{}
	found, err := state.Load(s.State.Workspace(name), record)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w for %s under %s", ErrNotRecorded, name, s.State)
	}
	if record.Provider != s.Kind || record.Profile != s.Profile {
		return nil, fmt.Errorf("workspace %s is a %s/%s workspace, not %s/%s", name, record.Provider, record.Profile, s.Kind, s.Profile)
	}
	return record, nil
}

func (s *Session) save(record *Record) error {
	record.UpdatedAt = s.Now()
	return state.Save(s.State.Workspace(record.Name), record)
}

func (s *Session) forget(name string) error {
	return errors.Join(state.Remove(s.State.Workspace(name)), state.Remove(s.State.SSH(name)))
}

func (s *Session) Create(ctx context.Context, name string, source Source) (*Result, error) {
	return s.create(ctx, name, source, map[string]string{LabelWorkspace: name}, s.AfterTools)
}

func (s *Session) CreateSpare(ctx context.Context, name string, source Source) (*Result, error) {
	return s.create(ctx, name, source, map[string]string{LabelWorkspace: name, LabelPool: s.PoolKey()}, nil)
}

func (s *Session) PoolKey() string {
	var tailnetTag string
	if s.Config.Tailnet != nil {
		tailnetTag = s.Config.Tailnet.Tag
	}
	parts := append([]string{poolSchema, s.Config.Repository, s.Kind, s.Profile, s.ProjectRoot(), string(s.profile.Checkout), s.Stamp, s.image, s.imageSpec, tailnetTag}, s.profile.Prepare...)
	if helper := s.Config.Orca.BootstrapHelper; helper != nil {
		parts = append(parts, images.HelperArtifact.Label, helper.Version, helper.Platform, helper.SHA256, strconv.FormatInt(helper.Size, 10), helper.BinarySHA256)
	}
	var encoded strings.Builder
	for _, part := range parts {
		fmt.Fprintf(&encoded, "%d:%s,", len(part), part)
	}
	sum := sha256.Sum256([]byte(encoded.String()))
	return hex.EncodeToString(sum[:])
}

func (s *Session) Poolable() error {
	switch {
	case len(s.profile.Prepare) > 0:
		return fmt.Errorf("profile %s runs prepare steps, so its workspaces are not agent-only and keep no warm pool", s.Profile)
	case s.profile.Checkout == config.Full:
		return fmt.Errorf("profile %s keeps a full checkout, and a warm pool keeps only shallow or blobless ones", s.Profile)
	}
	return nil
}

func (s *Session) create(ctx context.Context, name string, source Source, labels map[string]string, afterTools func(context.Context, string)) (result *Result, err error) {
	ctx = s.begin(ctx, state.Appended(s.State.PhaseLog(name)))
	defer func() { s.summarize(ctx, name, err) }()
	if err := state.ValidateName(name); err != nil {
		return nil, err
	}
	if err := source.Validate(); err != nil {
		return nil, err
	}
	if s.Kind == boat.Name {
		if err := images.CheckSnapshot(s.image, s.Profile, s.Scripts.Fingerprint()); err != nil {
			return nil, err
		}
	}
	held, err := s.State.Hold(name)
	if err != nil {
		return nil, err
	}
	defer held.Release()
	if err := s.verifyTailnet(ctx); err != nil {
		return nil, err
	}
	recorded, err := s.Recorded(name)
	if err != nil && !errors.Is(err, ErrNotRecorded) {
		return nil, err
	}
	if err := s.reconcile(name, recorded); err != nil {
		return nil, err
	}
	if err := s.unbound(name); err != nil {
		return nil, err
	}
	env, err := s.boatAgentEnv(ctx)
	if err != nil {
		return nil, err
	}
	now := s.Now()
	record := &Record{Name: name, Provider: s.Kind, Profile: s.Profile, Source: source, Image: s.image, ImageSpec: s.imageSpec, Unverified: true, CreatedAt: now}
	if err := s.save(record); err != nil {
		return nil, err
	}
	s.Log.Info("creating", "workspace", name, "provider", s.Kind, "profile", s.Profile)
	sourcing := s.startSources(ctx, name)
	var machine providers.Machine
	created := s.timed(ctx, laneMain, "machine.create", name, func(ctx context.Context) error {
		var err error
		machine, err = s.Provider.Create(ctx, s.spec(name, labels, env, s.allocated(record)))
		return err
	})
	if machine.ID != "" {
		record.Machine, record.Compute, record.Deadline = machine.ID, machine.Compute, machine.Deadline
	}
	if created != nil {
		sourcing.stop()
		return nil, s.unmade(record, created)
	}
	record.Unverified = false
	if err := s.save(record); err != nil {
		sourcing.stop()
		return nil, errors.Join(err, s.abandon(context.WithoutCancel(ctx), held, record))
	}
	s.Log.Info("created", "machine", record.Machine)
	staged, err := sourcing.wait()
	if err != nil {
		return nil, errors.Join(err, s.abandon(context.WithoutCancel(ctx), held, record))
	}
	result, err = s.provision(ctx, held, record, staged, afterTools)
	if err == nil {
		err = s.save(record)
	}
	if err != nil {
		return nil, errors.Join(err, s.abandon(context.WithoutCancel(ctx), held, record))
	}
	return result, nil
}

func (s *Session) unmade(record *Record, cause error) error {
	if errors.Is(cause, providers.ErrExists) || (record.Machine == "" && startWindowExhausted(cause)) {
		return errors.Join(cause, s.forget(record.Name))
	}
	if err := s.save(record); err != nil {
		return errors.Join(cause, err)
	}
	if record.Machine == "" {
		return fmt.Errorf("%w; the provider returned no machine ID for %s, so its record is kept unverified and nothing is destroyed by name", cause, record.Name)
	}
	return fmt.Errorf("%w; %s was allocated as %s but not provisioned, so its record is kept: run destroy %s once the provider answers", cause, record.Name, record.Machine, record.Name)
}

func startWindowExhausted(err error) bool {
	var status *boat.StatusError
	return errors.As(err, &status) && status.StartWindowExhausted()
}

func (s *Session) reconcile(name string, recorded *Record) error {
	if recorded == nil {
		return nil
	}
	return fmt.Errorf("%s already exists and is already recorded under %s as machine %s; resume it or destroy it before creating again", name, s.State, recorded.Machine)
}

func (s *Session) unbound(name string) error {
	if s.Enroller == nil {
		return nil
	}
	binding, err := s.Enroller.Bindings.Read(name)
	if err != nil {
		return err
	}
	if binding != (tailnet.Binding{}) {
		return fmt.Errorf("%s is still bound to tailnet node %v from an earlier attempt whose cleanup did not finish, so destroy %s before creating again", name, binding, name)
	}
	return nil
}

func (s *Session) provision(ctx context.Context, held *state.Held, record *Record, staged transfers, afterTools func(context.Context, string)) (*Result, error) {
	machine := record.Machine
	env, err := s.forwards(record)
	if err != nil {
		return nil, err
	}
	if err := s.adopt(ctx, machine); err != nil {
		return nil, err
	}
	if err := s.moveToLocalDisk(ctx, machine); err != nil {
		return nil, err
	}
	if err := s.limitMemory(ctx, machine); err != nil {
		return nil, err
	}
	if err := s.installPrerequisites(ctx, machine); err != nil {
		return nil, err
	}
	run := newLanes(ctx)
	if s.Alongside != nil {
		run.Go(func(ctx context.Context) error { return s.Alongside(ctx, machine) })
	}
	mounted, packages, tools := s.installLanes(run, machine, staged)
	run.Go(func(ctx context.Context) error {
		if err := run.after(mounted); err != nil {
			return err
		}
		return s.prefetchPayload(ctx, machine)
	})
	tooled := make(chan struct{})
	loader := run.Go(func(ctx context.Context) error {
		if err := run.after(packages, tools); err != nil {
			return err
		}
		if err := s.registerClosure(ctx, machine); err != nil {
			return err
		}
		close(tooled)
		return nil
	})
	step := beside(ctx, tooled, machine, afterTools)
	defer step.stop()
	run.Go(func(ctx context.Context) error {
		if err := s.checkout(ctx, record); err != nil {
			return err
		}
		if len(s.profile.Prepare) == 0 {
			return nil
		}
		if err := run.after(loader); err != nil {
			return err
		}
		return s.prepare(ctx, record, env)
	})
	run.Go(func(ctx context.Context) error {
		if err := run.after(loader); err != nil {
			return err
		}
		return s.configure(ctx, record, env)
	})
	enrollAfter := []<-chan struct{}{packages, tools}
	if s.tailnetFromTools {
		enrollAfter = []<-chan struct{}{tools}
	}
	run.Go(func(ctx context.Context) error {
		if err := run.after(enrollAfter...); err != nil {
			return err
		}
		return s.enroll(context.WithoutCancel(ctx), held, record)
	})
	if err := run.Wait(); err != nil {
		return nil, err
	}
	tail := newLanes(ctx)
	var access providers.Access
	var drift []images.HookDrift
	tail.Go(func(ctx context.Context) error { return s.publish(ctx, machine) })
	tail.Go(func(ctx context.Context) (err error) {
		access, err = s.access(ctx, machine)
		return err
	})
	tail.Go(func(ctx context.Context) error {
		drift = s.hookDrift(ctx, machine)
		return nil
	})
	if err := tail.Wait(); err != nil {
		return nil, err
	}
	step.wait()
	return s.deliverAccess(record, access, drift)
}

type sideStep struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func beside(ctx context.Context, ready <-chan struct{}, machine string, step func(context.Context, string)) sideStep {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if step == nil {
			return
		}
		select {
		case <-ready:
		case <-ctx.Done():
			return
		}
		if ctx.Err() == nil {
			step(ctx, machine)
		}
	}()
	return sideStep{cancel: cancel, done: done}
}

func (b sideStep) wait() {
	<-b.done
}

func (b sideStep) stop() {
	b.cancel()
	<-b.done
}

func (s *Session) installTools(ctx context.Context, machine string) error {
	staged, err := s.sources(ctx, machine)
	if err != nil {
		return err
	}
	if err := s.adopt(ctx, machine); err != nil {
		return err
	}
	if err := s.installPrerequisites(ctx, machine); err != nil {
		return err
	}
	run := newLanes(ctx)
	s.installLanes(run, machine, staged)
	if err := run.Wait(); err != nil {
		return err
	}
	if err := s.registerClosure(ctx, machine); err != nil {
		return err
	}
	return s.publish(ctx, machine)
}

func (s *Session) installLanes(run *lanes, machine string, staged transfers) (mounted, packages, tools <-chan struct{}) {
	mounted = run.Go(func(ctx context.Context) error { return s.mountPayload(ctx, machine, staged.payload) })
	packages = run.Go(func(ctx context.Context) error { return s.installPackages(ctx, machine, staged.packages) })
	tools = run.Go(func(ctx context.Context) error {
		if err := run.after(mounted); err != nil {
			return err
		}
		return s.installPlugins(ctx, machine)
	})
	return mounted, packages, tools
}

func (s *Session) adopt(ctx context.Context, machine string) error {
	if s.inPlace() || s.baked == nil {
		return nil
	}
	var baked []byte
	if err := s.timed(ctx, laneTools, "image.adopt", machine, func(ctx context.Context) error {
		var err error
		baked, err = images.ReadBaked(ctx, s.capture(machine))
		return err
	}); err != nil {
		return err
	}
	if err := images.Adopt(s.baked, baked); err != nil {
		return fmt.Errorf("machine %s booted image %q, which profile %s cannot adopt: %w; build it with cc-remote images build --profile %s and point the profile at the image it prints", machine, s.image, s.Profile, err, s.Profile)
	}
	s.Log.Info("adopted the baked tools", "machine", machine, "image", s.image)
	return nil
}

func (s *Session) wake(ctx context.Context, machine string) error {
	waking, cancel := context.WithTimeout(ctx, wakeWithin)
	defer cancel()
	if err := s.Provider.Wake(waking, machine); err != nil {
		return fmt.Errorf("wake %s within %s: %w", machine, wakeWithin, err)
	}
	if err := s.BindHome(ctx, machine); err != nil {
		return err
	}
	if err := s.mountPayloadForBoot(ctx, machine); err != nil {
		return err
	}
	return s.limitMemory(ctx, machine)
}

func (s *Session) mountPayloadForBoot(ctx context.Context, machine string) error {
	if s.payload == nil {
		return nil
	}
	return s.timed(ctx, laneMount, "payload.boot", machine, func(ctx context.Context) error {
		return s.Scripts.MountPayloadForBoot(ctx, s.exec(machine))
	})
}

func (s *Session) BindHome(ctx context.Context, machine string) error {
	if s.Provider.Traits().LocalDisk == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, bindHomeWithin)
	defer cancel()
	if err := s.Scripts.RebindLocalDisk(ctx, s.exec(machine)); err != nil {
		return fmt.Errorf("bind the home volume on %s within %s: %w", machine, bindHomeWithin, err)
	}
	return nil
}

func (s *Session) limitMemory(ctx context.Context, machine string) error {
	traits := s.Provider.Traits()
	if traits.MemoryMax == 0 {
		return nil
	}
	return s.timed(ctx, laneMain, "memory.limit", machine, func(ctx context.Context) error {
		switch traits.Supervisor {
		case providers.SupervisorSpriteEnv:
			return s.Scripts.LimitMemory(ctx, s.exec(machine), traits.MemoryMax, traits.MemoryHigh)
		case providers.SupervisorSystemd:
			return s.Scripts.LimitMemorySystemd(ctx, s.exec(machine), traits.MemoryMax, traits.MemoryHigh)
		default:
			return fmt.Errorf("limit memory: unsupported supervisor %q", traits.Supervisor)
		}
	})
}

func (s *Session) moveToLocalDisk(ctx context.Context, machine string) error {
	traits := s.Provider.Traits()
	if traits.LocalDisk == "" {
		return nil
	}
	return s.timed(ctx, laneMain, "local.disk", machine, func(ctx context.Context) error {
		return s.Scripts.MoveToLocalDisk(ctx, s.exec(machine), traits.LocalDisk, traits.LocalDiskReserve, traits.LocalDiskSkip)
	})
}

func (s *Session) installPrerequisites(ctx context.Context, machine string) error {
	if !s.inPlace() {
		return nil
	}
	return s.timed(ctx, laneMain, "prerequisites", machine, func(ctx context.Context) error {
		return s.Scripts.Provision(ctx, s.exec(machine), images.PhasePrerequisites)
	})
}

func (s *Session) installPackages(ctx context.Context, machine string, stage transfer) error {
	if !s.inPlace() {
		return nil
	}
	var mode []string
	switch {
	case s.closure:
		if err := stage(ctx, machine, s.exec(machine)); err != nil {
			return err
		}
		mode = []string{images.PackagesResident, s.payload.Packages.SHA256}
	case s.payload != nil:
		mode = []string{images.PackagesResident}
	}
	if err := s.timed(ctx, lanePackages, "packages", machine, func(ctx context.Context) error {
		err := s.Scripts.Provision(ctx, s.exec(machine), images.PhasePackages, mode...)
		if err == nil || !s.closure {
			return err
		}
		return s.installPackagesOnline(ctx, machine, err, mode)
	}); err != nil {
		return err
	}
	s.Log.Info("installed the packages", "machine", machine)
	return nil
}

func (s *Session) installPackagesOnline(ctx context.Context, machine string, failed error, mode []string) error {
	_, differs, drifted := strings.Cut(failed.Error(), images.BaseDriftListing)
	if !drifted {
		return failed
	}
	said := "cc-remote: the resident packages did not install offline, so they install online once, and the packages on this machine differ from the base its payload captured them against " + images.BaseDriftListing + differs + "\n"
	if err := s.writeStderr([]byte(said)); err != nil {
		return err
	}
	if err := s.Scripts.InstallPackagesOnline(ctx, s.exec(machine), s.payload.Packages.SHA256); err != nil {
		return errors.Join(failed, err)
	}
	return s.Scripts.Provision(ctx, s.exec(machine), images.PhasePackages, mode...)
}

func (s *Session) registerClosure(ctx context.Context, machine string) error {
	if !s.inPlace() || s.payload == nil || !s.closure {
		return nil
	}
	if err := s.timed(ctx, laneLoader, "loader", machine, func(ctx context.Context) error {
		return s.Scripts.Provision(ctx, s.exec(machine), images.PhaseLoader)
	}); err != nil {
		return err
	}
	s.Log.Info("registered the payload's closure with the loader", "machine", machine)
	return nil
}

func (s *Session) installPlugins(ctx context.Context, machine string) error {
	run := s.exec(machine)
	var payload string
	if s.payload != nil {
		payload = s.payload.SHA256
	}
	if s.inPlace() {
		if err := s.timed(ctx, laneTools, "tools.provision", machine, func(ctx context.Context) error {
			return s.Scripts.Provision(ctx, run, images.PhaseTools)
		}); err != nil {
			return err
		}
		s.Log.Info("provisioned", "machine", machine)
	}
	if err := s.timed(ctx, laneTools, "plugins.stage", machine, func(ctx context.Context) error {
		return s.Scripts.StagePlugins(ctx, run, payload)
	}); err != nil {
		return err
	}
	if !s.inPlace() {
		return nil
	}
	var token string
	if s.privatePlugins {
		var err error
		if token, err = s.Token(ctx); err != nil {
			return err
		}
	}
	if err := s.timed(ctx, laneTools, "tools.install", machine, func(ctx context.Context) error {
		return s.Scripts.Install(ctx, run, token, payload)
	}); err != nil {
		return err
	}
	s.Log.Info("installed the tools", "machine", machine, "stamp", s.Stamp[:12])
	return nil
}

type transfer func(ctx context.Context, machine string, run images.Exec) error

type transfers struct {
	payload  transfer
	packages transfer
}

type artifactSource struct {
	artifact images.TransferArtifact
	lane     string
	source   config.Source
}

type pendingSources struct {
	cancel context.CancelFunc
	done   chan struct{}
	staged transfers
	err    error
}

func (s *Session) startSources(ctx context.Context, machine string) *pendingSources {
	ctx, cancel := context.WithCancel(ctx)
	pending := &pendingSources{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(pending.done)
		pending.staged, pending.err = s.sources(ctx, machine)
	}()
	return pending
}

func (p *pendingSources) wait() (transfers, error) {
	<-p.done
	p.cancel()
	return p.staged, p.err
}

func (p *pendingSources) stop() {
	p.cancel()
	<-p.done
}

func (s *Session) sources(ctx context.Context, machine string) (transfers, error) {
	if s.payload == nil {
		return transfers{}, nil
	}
	var staged transfers
	run := newLanes(ctx)
	run.Go(func(ctx context.Context) (err error) {
		staged.payload, err = s.source(ctx, machine, artifactSource{images.PayloadArtifact, laneMount, s.payload.Source})
		return err
	})
	if s.payload.Packages != nil {
		run.Go(func(ctx context.Context) (err error) {
			staged.packages, err = s.source(ctx, machine, artifactSource{images.PackagesArtifact, lanePackages, *s.payload.Packages})
			return err
		})
	}
	if err := run.Wait(); err != nil {
		return transfers{}, err
	}
	return staged, nil
}

func (s *Session) source(ctx context.Context, machine string, from artifactSource) (transfer, error) {
	if from.source.Path != "" {
		return func(ctx context.Context, machine string, run images.Exec) error {
			return s.stream(ctx, machine, run, from)
		}, nil
	}
	var url images.PayloadURL
	if err := s.timed(ctx, laneMain, from.artifact.Label+".url", machine, func(ctx context.Context) error {
		var err error
		url, err = s.sourceURL(ctx, from)
		return err
	}); err != nil {
		return nil, err
	}
	return func(ctx context.Context, machine string, run images.Exec) error {
		if err := s.timed(ctx, from.lane, from.artifact.Label+".fetch", machine, func(ctx context.Context) error {
			return s.Scripts.Fetch(ctx, run, from.artifact, url, from.source.SHA256, from.source.Size)
		}); err != nil {
			return err
		}
		s.Log.Info("fetched the "+from.artifact.Name, "sha256", from.source.SHA256[:12])
		return nil
	}, nil
}

func (s *Session) FetchHelper(ctx context.Context, machine string) error {
	ctx = s.begin(ctx, io.Discard)
	fetch, err := s.source(ctx, machine, artifactSource{images.HelperArtifact, laneMain, s.Config.Orca.BootstrapHelper.Source})
	if err != nil {
		return err
	}
	return fetch(ctx, machine, s.exec(machine))
}

func (s *Session) sourceURL(ctx context.Context, from artifactSource) (images.PayloadURL, error) {
	command := from.source.URLCommand
	argv := slices.Concat([]string{s.Config.ScriptPath(command[0])}, command[1:], []string{from.source.SHA256, strconv.FormatInt(from.source.Size, 10)})
	digest := sha256.Sum256(fmt.Appendf(nil, "%q", argv))
	path := s.Config.State().PayloadURL(hex.EncodeToString(digest[:]))
	unlock, err := state.Lock(path + ".lock")
	if err != nil {
		return images.PayloadURL{}, err
	}
	defer unlock()
	var held heldURL
	found, err := state.Load(path, &held)
	if err != nil {
		return images.PayloadURL{}, err
	}
	if found {
		kept, err := images.ParsePayloadURL(held.Line)
		if err != nil {
			return images.PayloadURL{}, fmt.Errorf("%s: %w", path, err)
		}
		if reusable(kept, time.Now()) {
			return kept, nil
		}
	}
	line, err := s.runURLCommand(ctx, from, argv)
	if err != nil {
		return images.PayloadURL{}, err
	}
	url, err := images.ParsePayloadURL(line)
	if err != nil {
		return images.PayloadURL{}, fmt.Errorf("%s url_command %s: %w", from.artifact.Name, command[0], err)
	}
	if _, _, signed := url.Signed(); signed {
		if err := state.Save(path, heldURL{Line: line}); err != nil {
			return images.PayloadURL{}, err
		}
	}
	return url, nil
}

type heldURL struct {
	Line string `json:"line"`
}

func reusable(url images.PayloadURL, now time.Time) bool {
	signed, expires, ok := url.Signed()
	return ok && now.Sub(signed) < signedURLReuse && expires.Sub(now) >= signedURLFloor
}

func (s *Session) runURLCommand(ctx context.Context, from artifactSource, argv []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, urlCommandTimeout)
	defer cancel()
	command := from.source.URLCommand
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = filepath.Dir(s.Config.Path)
	cmd.WaitDelay = urlCommandWaitDelay
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s url_command %s: %w", from.artifact.Name, command[0], err)
	}
	line, _, more := strings.Cut(strings.TrimSuffix(stdout.String(), "\n"), "\n")
	if more {
		return "", fmt.Errorf("%s url_command %s printed more than one line", from.artifact.Name, command[0])
	}
	return line, nil
}

func (s *Session) mountPayload(ctx context.Context, machine string, stage transfer) error {
	if s.payload == nil {
		return nil
	}
	run := s.exec(machine)
	if err := stage(ctx, machine, run); err != nil {
		return err
	}
	args := []string{s.payload.SHA256, s.Scripts.Fingerprint()}
	if s.closure {
		args = append(args, s.payload.Packages.SHA256)
	}
	if err := s.timed(ctx, laneMount, "payload.mount", machine, func(ctx context.Context) error {
		return s.Scripts.Provision(ctx, run, images.PhasePayload, args...)
	}); err != nil {
		return err
	}
	s.Log.Info("mounted the payload", "machine", machine, "sha256", s.payload.SHA256[:12])
	return nil
}

func (s *Session) prefetchPayload(ctx context.Context, machine string) error {
	if s.payload == nil {
		return nil
	}
	if err := s.timed(ctx, lanePrefetch, "payload.prefetch", machine, func(ctx context.Context) error {
		return s.Scripts.Prefetch(ctx, s.exec(machine), images.PayloadArtifact, s.payload.SHA256)
	}); err != nil {
		return err
	}
	s.Log.Info("read the mounted payload into the page cache", "machine", machine, "sha256", s.payload.SHA256[:12])
	return nil
}

func (s *Session) stream(ctx context.Context, machine string, run images.Exec, from artifactSource) (err error) {
	name := from.artifact.Name
	// O_NONBLOCK keeps a FIFO from blocking the open until a writer appears, so the fstat can reject it.
	file, err := os.OpenFile(s.Config.ScriptPath(from.source.Path), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", name, err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("open %s: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("open %s: %s is not a regular file (mode %v)", name, file.Name(), info.Mode())
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("open %s: %s is readable by others (mode %v); only its owner may read a %s", name, file.Name(), info.Mode(), name)
	}
	if owner := info.Sys().(*syscall.Stat_t).Uid; int(owner) != os.Getuid() {
		return fmt.Errorf("open %s: %s is owned by uid %d, not by this user (uid %d)", name, file.Name(), owner, os.Getuid())
	}
	return s.timed(ctx, from.lane, from.artifact.Label+".stage", machine, func(ctx context.Context) error {
		return s.Scripts.Stage(ctx, run, from.artifact, file, from.source.SHA256)
	})
}

func (s *Session) publish(ctx context.Context, machine string) error {
	if err := s.timed(ctx, lanePublish, "tools.publish", machine, func(ctx context.Context) error {
		return s.Scripts.Publish(ctx, s.exec(machine), s.Stamp)
	}); err != nil {
		return err
	}
	s.Log.Info("published the tools", "machine", machine, "stamp", s.Stamp[:12])
	return nil
}

func (s *Session) sameImage(record *Record) error {
	if record.Image != s.image || record.ImageSpec != s.imageSpec {
		return fmt.Errorf("%w: the image of profile %s changed since %s was created (image %q with declaration %.12s, now %q with %.12s); a machine cannot change its image in place, so destroy %s and create it again", ErrStale, s.Profile, record.Name, record.Image, record.ImageSpec, s.image, s.imageSpec, record.Name)
	}
	return nil
}

func (s *Session) toolsReady(ctx context.Context, record *Record) error {
	if err := s.sameImage(record); err != nil {
		return err
	}
	if err := s.Scripts.Ready(ctx, s.exec(record.Machine), s.Stamp); err != nil {
		var exited *ExitError
		if errors.As(err, &exited) {
			return fmt.Errorf("%w: the tools on %s are not ready at stamp %.12s, and a reused workspace is never provisioned again in place: %w", ErrStale, record.Machine, s.Stamp, err)
		}
		return fmt.Errorf("the tools on %s are not ready at stamp %.12s, and a reused workspace is never provisioned again in place: %w", record.Machine, s.Stamp, err)
	}
	s.Log.Info("the tools are ready at the current stamp", "machine", record.Machine, "stamp", s.Stamp[:12])
	return nil
}

func (s *Session) readyTools(ctx context.Context, record *Record) error {
	machine := record.Machine
	if err := s.sameImage(record); err != nil {
		return err
	}
	err := s.Scripts.Ready(ctx, s.exec(machine), s.Stamp)
	if err == nil {
		s.Log.Info("the tools are ready at the current stamp", "machine", machine, "stamp", s.Stamp[:12])
		return nil
	}
	s.Log.Info("the tools are not at the current stamp; provisioning them again", "machine", machine, "stamp", s.Stamp[:12], "err", err)
	return s.installTools(ctx, machine)
}

func (s *Session) checkout(ctx context.Context, record *Record) error {
	machine, root := record.Machine, s.ProjectRoot()
	if err := record.Source.Validate(); err != nil {
		return err
	}
	token, err := s.checkoutToken(ctx)
	if err != nil {
		return err
	}
	if err := s.timed(ctx, laneCheckout, "checkout", machine, func(ctx context.Context) error {
		out, err := s.run(ctx, machine, CheckoutScript(root, s.Config.Repository, record.Source, s.profile.Checkout), strings.NewReader(token+"\n"))
		for _, step := range stepMark.FindAllStringSubmatch(string(out), -1) {
			current(ctx).saved.Info("step", "phase", "checkout", "machine", machine, "step", step[1], "seconds", step[2])
		}
		return err
	}); err != nil {
		return err
	}
	s.Log.Info("checked out", "machine", machine, "ref", record.Source.Ref, "head", record.Source.Head)
	return nil
}

func (s *Session) prepare(ctx context.Context, record *Record, env map[string]string) error {
	if err := s.timed(ctx, laneCheckout, "prepare", record.Machine, func(ctx context.Context) error {
		_, err := s.run(ctx, record.Machine, RefreshScript(s.ProjectRoot(), ExportEnv(env), s.profile.Prepare), nil)
		return err
	}); err != nil {
		return err
	}
	s.Log.Info("prepared", "machine", record.Machine)
	return nil
}

func (s *Session) configure(ctx context.Context, record *Record, env map[string]string) error {
	if err := s.timed(ctx, laneConfigure, "configure", record.Machine, func(ctx context.Context) error {
		if hydrator, ok := s.Provider.(providers.Hydrator); ok {
			if err := hydrator.WaitHydrated(ctx, record.Machine); err != nil {
				return fmt.Errorf("waiting for %s to hydrate before configure: %w", record.Machine, err)
			}
		}
		return s.Scripts.Configure(ctx, s.exec(record.Machine), env)
	}); err != nil {
		return err
	}
	s.Log.Info("configured", "machine", record.Machine)
	return nil
}

func (s *Session) checkoutToken(ctx context.Context) (string, error) {
	if !TokenAllowed(s.Config.Repository) {
		return "", nil
	}
	return s.Token(ctx)
}

func (s *Session) forwards(record *Record) (map[string]string, error) {
	forwards, err := AllocateForwards(s.labels, record.Forwards)
	if err != nil {
		return nil, err
	}
	record.Forwards = forwards
	return ForwardEnv(forwards, s.labels), nil
}

func (s *Session) enroll(ctx context.Context, held *state.Held, record *Record) error {
	if s.Enroller == nil {
		return nil
	}
	return s.timed(ctx, laneEnroll, "tailnet.enroll", record.Machine, func(ctx context.Context) error {
		node, err := s.Enroller.Enroll(ctx, held, runner{s, record.Machine})
		record.Tailnet = node
		return err
	})
}

func (s *Session) connect(ctx context.Context, record *Record) (*Result, error) {
	lanes := newLanes(ctx)
	var access providers.Access
	var drift []images.HookDrift
	lanes.Go(func(ctx context.Context) (err error) {
		access, err = s.access(ctx, record.Machine)
		return err
	})
	lanes.Go(func(ctx context.Context) error {
		drift = s.hookDrift(ctx, record.Machine)
		return nil
	})
	if err := lanes.Wait(); err != nil {
		return nil, err
	}
	return s.deliverAccess(record, access, drift)
}

func (s *Session) hookDrift(ctx context.Context, machine string) []images.HookDrift {
	if !s.captainHook {
		return nil
	}
	drift, err := s.Scripts.CaptainHookDrift(ctx, s.output(machine), s.ProjectRoot())
	if err != nil {
		drift = []images.HookDrift{{Hook: s.ProjectRoot() + "/.claude/hooks", Error: err.Error()}}
	}
	for _, d := range drift {
		s.Log.Warn("a checkout hook does not load under the machine's Captain Hook, so its guard is not running", "machine", machine, "hook", d.Hook, "error", d.Error)
	}
	return drift
}

func (s *Session) access(ctx context.Context, machine string) (providers.Access, error) {
	var access providers.Access
	err := s.timed(ctx, laneSSH, "ssh.target", machine, func(ctx context.Context) error {
		var err error
		access, err = s.Provider.Access(ctx, machine)
		return err
	})
	return access, err
}

func (s *Session) deliverAccess(record *Record, access providers.Access, drift []images.HookDrift) (*Result, error) {
	result := &Result{
		SchemaVersion: SchemaVersion,
		Name:          record.Name,
		Provider:      s.Kind,
		Profile:       s.Profile,
		Source:        record.Source,
		Machine:       record.Machine,
		ProjectRoot:   s.ProjectRoot(),
		Forwards:      record.Forwards,
		Tailnet:       record.Tailnet,
		HookDrift:     drift,
	}
	switch access.Kind {
	case providers.AccessCompute:
		compute := access.Compute
		record.Compute, result.Compute = &compute, &compute
		return result, nil
	case providers.AccessOpenSSH:
		fragment := s.State.SSH(record.Name)
		if err := state.Write(fragment, SSHFragment(record.Name, access.SSH)); err != nil {
			return nil, err
		}
		ssh := sshFromTarget(access.SSH)
		ssh.Config = fragment
		result.SSH = &ssh
		return result, nil
	}
	panic(fmt.Sprintf("access kind %q", access.Kind))
}

func (s *Session) abandon(ctx context.Context, held *state.Held, record *Record) error {
	s.Log.Error("create failed; removing what it made", "workspace", record.Name, "machine", record.Machine)
	var left error
	if s.Enroller != nil {
		if err := s.Enroller.Leave(ctx, held, record.Tailnet); err != nil {
			left = fmt.Errorf("removing the tailnet node of %s after the failed create also failed, so delete it from the tailnet by hand: %w", record.Name, err)
		}
	}
	if err := errors.Join(left, s.discard(ctx, record.Machine, record.Name)); err != nil {
		return fmt.Errorf("%w; the record of %s is kept so that destroy can retry", err, record.Name)
	}
	return s.forget(record.Name)
}

func (s *Session) discard(ctx context.Context, machine, owner string) error {
	found, err := s.Provider.Get(ctx, machine)
	switch {
	case errors.Is(err, providers.ErrNotFound):
	case err != nil:
		return fmt.Errorf("could not tell whether %s is still there, so check the provider for it: %w", machine, err)
	default:
		if found.Labels[LabelWorkspace] != owner {
			return fmt.Errorf("%s exists at the provider without a label proving this workspace state made it (want %s=%s, labels %v, created %s), so it was left running and its record is kept: if it is yours, remove it at the provider, then run this again", machine, LabelWorkspace, owner, found.Labels, found.CreatedAt.Format(time.RFC3339))
		}
		if err := s.Provider.Destroy(ctx, machine); err != nil {
			return fmt.Errorf("removing %s failed, so check the provider for it: %w", machine, err)
		}
		if _, err := s.Provider.Get(ctx, machine); !errors.Is(err, providers.ErrNotFound) {
			return fmt.Errorf("%s is still at the provider after its destroy, so check the provider for it: %w", machine, err)
		}
	}
	return nil
}

func (s *Session) Resume(ctx context.Context, name string) (*Result, error) {
	ctx = s.begin(ctx, state.Appended(s.State.PhaseLog(name)))
	held, err := s.State.Hold(name)
	if err != nil {
		return nil, err
	}
	defer held.Release()
	record, err := s.Recorded(name)
	if err != nil {
		return nil, err
	}
	if err := s.verifyTailnet(ctx); err != nil {
		return nil, err
	}
	if record.Unverified {
		return nil, fmt.Errorf("the create of %s %w that %s came to exist, so it was not provisioned: run destroy %s, then create it again", record.Name, ErrUnverified, record.Machine, record.Name)
	}
	if s.Retain != nil {
		if err := s.Retain(ctx, record); err != nil {
			return nil, err
		}
	}
	return s.restore(ctx, held, record)
}

func (s *Session) Reuse(ctx context.Context, name string, source Source) (*Result, error) {
	ctx = s.begin(ctx, state.Appended(s.State.PhaseLog(name)))
	if err := source.Validate(); err != nil {
		return nil, err
	}
	held, err := s.State.Hold(name)
	if err != nil {
		return nil, err
	}
	defer held.Release()
	record, err := s.Recorded(name)
	if err != nil {
		return nil, err
	}
	if err := s.verifyTailnet(ctx); err != nil {
		return nil, err
	}
	if record.Unverified {
		return nil, fmt.Errorf("the create of %s %w that %s came to exist, so it is not reused", record.Name, ErrUnverified, record.Machine)
	}
	if s.Retain != nil {
		if err := s.Retain(ctx, record); err != nil {
			return nil, err
		}
	}
	if err := s.wake(ctx, record.Machine); err != nil {
		return nil, err
	}
	s.refreshDeadline(ctx, record)
	if err := s.toolsReady(ctx, record); err != nil {
		return nil, err
	}
	tooled := make(chan struct{})
	close(tooled)
	step := beside(ctx, tooled, record.Machine, s.AfterTools)
	defer step.stop()
	result, err := s.refresh(ctx, held, record, source)
	if err != nil {
		return nil, err
	}
	step.wait()
	return result, nil
}

func (s *Session) refresh(ctx context.Context, held *state.Held, record *Record, source Source) (*Result, error) {
	record.Source = source
	if err := s.checkout(ctx, record); err != nil {
		return nil, err
	}
	if err := s.save(record); err != nil {
		return nil, err
	}
	env, err := s.forwards(record)
	if err != nil {
		return nil, err
	}
	if err := s.configure(ctx, record, env); err != nil {
		return nil, err
	}
	return s.rejoin(ctx, held, record)
}

func (s *Session) restore(ctx context.Context, held *state.Held, record *Record) (*Result, error) {
	if err := s.reopen(ctx, record); err != nil {
		return nil, err
	}
	return s.rejoin(ctx, held, record)
}

func (s *Session) rejoin(ctx context.Context, held *state.Held, record *Record) (*Result, error) {
	if s.Enroller == nil {
		return s.deliver(ctx, record)
	}
	machine := runner{s, record.Machine}
	node, joined, err := s.Enroller.Reattach(ctx, held, machine, record.Tailnet)
	record.Tailnet = node
	if err != nil {
		return nil, err
	}
	result, err := s.deliver(ctx, record)
	if err != nil && joined && record.Tailnet != nil {
		return nil, errors.Join(err, s.Enroller.Leave(context.WithoutCancel(ctx), held, record.Tailnet))
	}
	return result, err
}

func (s *Session) deliver(ctx context.Context, record *Record) (*Result, error) {
	result, err := s.connect(ctx, record)
	if err != nil {
		return nil, err
	}
	return result, s.save(record)
}

func (s *Session) refreshDeadline(ctx context.Context, record *Record) {
	if record.Compute == nil && !record.Deadline.IsZero() {
		if refreshed, err := s.Provider.Get(ctx, record.Machine); err == nil && !refreshed.Deadline.IsZero() {
			record.Deadline = refreshed.Deadline
		}
	}
}

func (s *Session) reopen(ctx context.Context, record *Record) error {
	machine := record.Machine
	if err := s.wake(ctx, machine); err != nil {
		return err
	}
	s.refreshDeadline(ctx, record)
	if err := s.readyTools(ctx, record); err != nil {
		return err
	}
	env, err := s.forwards(record)
	if err != nil {
		return err
	}
	if err := s.prepare(ctx, record, env); err != nil {
		return err
	}
	return s.configure(ctx, record, env)
}

func (s *Session) Suspend(ctx context.Context, name string) error {
	held, err := s.State.Hold(name)
	if err != nil {
		return err
	}
	defer held.Release()
	record, err := s.Recorded(name)
	if err != nil {
		return err
	}
	if err := s.Provider.Suspend(ctx, record.Machine); err != nil {
		return err
	}
	return nil
}

func (s *Session) Destroy(ctx context.Context, name string) error {
	held, err := s.State.Hold(name)
	if err != nil {
		return err
	}
	defer held.Release()
	record, err := s.Recorded(name)
	if errors.Is(err, ErrNotRecorded) {
		return s.forgetUnrecorded(ctx, held, err)
	}
	if err != nil {
		return err
	}
	if record.Machine == "" {
		return fmt.Errorf("the create of %s never learned a machine ID from %s, so nothing can be destroyed by ID: look for an instance labelled with workspace %s at the provider and remove it there, then delete %s", name, s.Kind, name, s.State.Workspace(name))
	}
	if s.Enroller != nil {
		if err := s.Enroller.Leave(ctx, held, record.Tailnet); err != nil {
			return err
		}
	}
	if err := s.discard(ctx, record.Machine, name); err != nil {
		return err
	}
	return errors.Join(s.forget(name), state.Remove(s.State.Pool(name)))
}

func (s *Session) Extend(ctx context.Context, name string, by time.Duration) (*Record, error) {
	held, err := s.State.Hold(name)
	if err != nil {
		return nil, err
	}
	defer held.Release()
	record, err := s.Recorded(name)
	if err != nil {
		return nil, err
	}
	extender, ok := s.Provider.(providers.Extender)
	if !ok {
		return nil, fmt.Errorf("provider %s has no explicit lifetime to extend", s.Kind)
	}
	sized, hasTTL := s.Provider.(interface{ TTL() time.Duration })
	if record.Unverified || record.Machine == "" || (record.Compute == nil && record.Deadline.IsZero() && (!hasTTL || sized.TTL() <= 0)) {
		return nil, fmt.Errorf("%s has no provisioned instance with a recorded deadline to extend", name)
	}
	deadline, err := extender.Extend(ctx, record.Machine, by)
	if err != nil {
		return nil, err
	}
	record.Deadline = deadline
	if record.Compute != nil {
		record.Compute.Deadline = deadline
	}
	return record, s.save(record)
}

func (s *Session) forgetUnrecorded(ctx context.Context, held *state.Held, missing error) error {
	pool := s.State.Pool(held.Name)
	switch _, err := os.Lstat(pool); {
	case err == nil:
		if err := state.Remove(pool); err != nil {
			return err
		}
		s.Log.Info("no workspace is recorded, so destroy removed only its warm pool record and touched no machine", "workspace", held.Name, "record", pool)
		missing = nil
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	return s.forgetBinding(ctx, held, missing)
}

func (s *Session) forgetBinding(ctx context.Context, held *state.Held, missing error) error {
	if s.Enroller == nil {
		return missing
	}
	binding, err := s.Enroller.Bindings.Read(held.Name)
	if err != nil {
		return err
	}
	if binding == (tailnet.Binding{}) {
		return missing
	}
	s.Log.Info("revoking the tailnet node an earlier attempt left bound to this name", "workspace", held.Name, "bound", binding)
	return s.Enroller.Leave(ctx, held, nil)
}
