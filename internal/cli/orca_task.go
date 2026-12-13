package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/frontends/orca"
	"github.com/yasyf/cc-remote/internal/images"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/sprites"
	"github.com/yasyf/cc-remote/internal/remote"
	"github.com/yasyf/cc-remote/internal/state"
	"github.com/yasyf/cc-remote/internal/workspace"
)

const (
	orcaTaskSchema     = 1
	keyTimeout         = 30 * time.Second
	keyPipeTimeout     = 2 * time.Minute
	keyDropTimeout     = 5 * time.Second
	submitWait         = 15 * time.Second
	gatewayStart       = 30 * time.Second
	gatewayPoll        = 100 * time.Millisecond
	launchWithin       = 30 * time.Minute
	machineStepWithin  = 2 * time.Minute
	runtimeStartWithin = 5 * time.Minute
	beforeWorkerWithin = 20 * time.Minute
	collectWithin      = 10 * time.Minute
	reconnectWithin    = 5 * time.Minute
)

var parentEvery = 5 * time.Second

var ErrNotSubmitted = errors.New("the prompt was accepted, but no turn_started was observed")

var errNoTask = errors.New("no Orca task is recorded")

type orcaTask struct {
	SchemaVersion int            `json:"schemaVersion"`
	Workspace     string         `json:"workspace"`
	Provider      string         `json:"provider"`
	Profile       string         `json:"profile"`
	Machine       string         `json:"machine"`
	ProjectRoot   string         `json:"projectRoot"`
	Service       string         `json:"service"`
	Port          int            `json:"port"`
	Forward       *orcaTunnel    `json:"forward,omitempty"`
	Gateway       *orcaGateway   `json:"gateway,omitempty"`
	Environment   string         `json:"environment"`
	EnvironmentID string         `json:"environmentId,omitempty"`
	RuntimeID     string         `json:"runtimeId,omitempty"`
	ManagedServer string         `json:"managedServer,omitempty"`
	RepoID        string         `json:"repoId,omitempty"`
	WorktreeID    string         `json:"worktreeId,omitempty"`
	Agent         orca.Agent     `json:"agent"`
	Terminal      string         `json:"terminal,omitempty"`
	Bootstrap     []string       `json:"bootstrap,omitempty"`
	Receipts      []orca.Receipt `json:"receipts,omitempty"`
	Prepared      bool           `json:"prepared,omitempty"`
	Stopped       bool           `json:"stopped,omitempty"`
	Brief         *orcaArtifact  `json:"brief,omitempty"`
	BaseCommit    string         `json:"baseCommit,omitempty"`
	Pregrant      *orca.Pregrant `json:"pregrant,omitempty"`
	BeforeWorker  string         `json:"beforeWorker,omitempty"`

	provider     providers.Provider
	dir          state.Dir
	claimed      bool
	booted       *orcaBoot
	author       author
	beforeWorker string
	transcript   []byte
	drift        []images.HookDrift
}

type orcaBoot struct {
	port    int
	ready   orca.Ready
	pairing string
	err     error
}

type orcaGateway struct {
	Instance      string `json:"instance"`
	ContainerPort int    `json:"containerPort"`
	Lock          string `json:"lock"`
	Log           string `json:"log"`
	PID           int    `json:"pid,omitempty"`
}

type orcaLaunch struct {
	flags          selection
	ref, title     string
	agent          orca.Agent
	existing, warm bool
	noWorker       bool
	beforeWorker   string
	transcript     []byte
	author         author
}

type orcaOpening int

const (
	openCreated orcaOpening = iota
	openExisting
	openContinued
	openSpare
)

type orcaTunnel struct {
	Host    string `json:"host"`
	Config  string `json:"config"`
	Control string `json:"control"`
	Log     string `json:"log"`
}

type orcaHealth struct {
	Task    *orcaTask           `json:"task"`
	Forward bool                `json:"forward"`
	Lease   json.RawMessage     `json:"lease,omitempty"`
	Runtime *orca.RuntimeStatus `json:"runtime,omitempty"`
	Error   string              `json:"error,omitempty"`
}

type orcaScreen struct {
	Terminal string   `json:"terminal"`
	Status   string   `json:"status"`
	Tail     []string `json:"tail"`
}

func (t orcaTunnel) args(extra ...string) []string {
	return slices.Concat([]string{"-F", t.Config, "-S", t.Control, "-o", "BatchMode=yes"}, extra, []string{t.Host})
}

func (t orcaTunnel) openArgs(port int) []string {
	forward := fmt.Sprintf("%s:%d:%s:%d", orca.Loopback, port, orca.Loopback, port)
	return t.args(
		"-o", "ControlMaster=yes", "-o", "ControlPersist=yes", "-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3", "-f", "-N", "-L", forward,
	)
}

func (t orcaTunnel) up(ctx context.Context) bool {
	return exec.CommandContext(ctx, "ssh", t.args("-O", "check")...).Run() == nil
}

func (t orcaTunnel) ensure(ctx context.Context, port int) error {
	if err := state.EnsureOrcaControl(t.Control); err != nil {
		return err
	}
	if t.up(ctx) {
		return nil
	}
	log, err := os.OpenFile(t.Log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()
	// The backgrounded master inherits these descriptors; pipes would hold Run open until it exits.
	cmd := exec.CommandContext(ctx, "ssh", t.openArgs(port)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("forward %s:%d to %s (see %s): %w", orca.Loopback, port, t.Host, t.Log, err)
	}
	return nil
}

func (t orcaTunnel) command(script string, stdin io.Reader) providers.Command {
	return providers.Command{Name: "ssh", Args: append(t.args(), "sh", "-c", remote.Quote(script)), Stdin: stdin}
}

func (g orcaGateway) up() bool { return locked(g.Lock) }

func locked(path string) bool {
	unlock, free, err := state.TryLock(path)
	if err != nil {
		return false
	}
	if free {
		unlock()
	}
	return !free
}

func (g *orcaGateway) ensure(ctx context.Context, workspace, config string, port int) error {
	if g.up() {
		return nil
	}
	cmd, err := forwardCommand(workspace, config)
	if err != nil {
		return err
	}
	log, err := os.OpenFile(g.Log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start the gateway forward for %s: %w", workspace, err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.After(gatewayStart)
	for !g.up() {
		select {
		case err := <-exited:
			return fmt.Errorf("the gateway forward for %s on %s:%d exited before it held the listener: %w: %s (see %s)", workspace, orca.Loopback, port, err, lastLine(g.Log), g.Log)
		case <-deadline:
			return fmt.Errorf("the gateway forward for %s did not hold %s:%d within %s (see %s); it is left running", workspace, orca.Loopback, port, gatewayStart, g.Log)
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(gatewayPoll):
		}
	}
	g.PID = cmd.Process.Pid
	return nil
}

var forwardCommand = func(workspace, config string) (*exec.Cmd, error) {
	helper, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return exec.Command(helper, "orca", "forward", workspace, "--config", config), nil
}

func (t *orcaTask) proxied() bool { return t.Provider == sprites.Name || t.Provider == boat.Name }

func (t *orcaTask) up(ctx context.Context) bool {
	switch {
	case t.Gateway != nil:
		return t.Gateway.up()
	case t.proxied():
		return locked(t.dir.OrcaProxyLock(t.Workspace))
	}
	return t.Forward.up(ctx)
}

func (t *orcaTask) ensure(ctx context.Context, config string) error {
	switch {
	case t.Gateway != nil:
		return t.Gateway.ensure(ctx, t.Workspace, config, t.Port)
	case t.proxied():
		return t.hold(ctx, config)
	}
	return t.Forward.ensure(ctx, t.Port)
}

func (t *orcaTask) shell(ctx context.Context, script string, stdin io.Reader) (providers.Result, error) {
	if t.Gateway != nil || t.proxied() {
		return t.provider.Exec(ctx, t.Machine, []string{"sh", "-c", script}, stdin)
	}
	return providers.OSRunner{}.Run(ctx, t.Forward.command(script, stdin))
}

func (t *orcaTask) run(ctx context.Context, script string, stdin io.Reader) ([]byte, error) {
	if t.Gateway == nil && !t.proxied() {
		return providers.Output(ctx, providers.OSRunner{}, t.Forward.command(script, stdin))
	}
	result, err := t.provider.Exec(ctx, t.Machine, []string{"sh", "-c", script}, stdin)
	if err != nil {
		return nil, err
	}
	if result.ExitCode != 0 {
		return nil, &providers.CommandError{Command: "sh -c on " + t.Machine, Result: result}
	}
	return result.Stdout, nil
}

func (t *orcaTask) dropKey(ctx context.Context, dir string) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), keyDropTimeout)
	defer cancel()
	_, err := t.run(cleanup, orca.KeyDropScript(dir), nil)
	return err
}

func (l *orcaLaunch) bind(cmd *cobra.Command, mcp string) {
	l.flags.bind(cmd)
	cmd.Flags().StringVar(&l.ref, "ref", "", "branch or tag to check out (default config.ref)")
	cmd.Flags().StringVar(&l.agent.Kind, "agent", orca.AgentClaude, "worker CLI: claude or codex")
	cmd.Flags().StringVar(&l.agent.Model, "model", "", "the worker's model, passed through unchanged")
	cmd.Flags().StringVar(&l.agent.Effort, "effort", "", "the worker's effort, passed through unchanged")
	cmd.Flags().StringVar(&l.agent.Tier, "service-tier", "", "codex only: the worker's explicit service_tier, such as fast (default none)")
	cmd.Flags().StringArrayVar(&l.agent.MCP, "mcp-config", nil, mcp)
	cmd.Flags().StringArrayVar(&l.agent.Env, "env", nil, "NAME=VALUE the worker's environment exports (repeatable)")
	cmd.Flags().StringVar(&l.agent.Settings, "settings", "", "claude only: a JSON object of settings the worker starts on, merged under cc-remote's own into its one --settings")
	cmd.Flags().StringVar(&l.title, "title", "", "Orca terminal title (default the workspace name)")
	_ = cmd.MarkFlagRequired("model")
	_ = cmd.MarkFlagRequired("effort")
}

func (l *orcaLaunch) run(cmd *cobra.Command, runner orca.Runner, name string, finish func(context.Context, orcaDriver, *orcaTask) error) error {
	for _, pair := range l.agent.Env {
		if name, _, ok := strings.Cut(pair, "="); !ok || name == "" {
			return fmt.Errorf("--env %q is not NAME=VALUE", pair)
		}
	}
	session, err := l.flags.open()
	if err != nil {
		return err
	}
	start := l.start
	if l.warm {
		if err := warmable(session); err != nil {
			return err
		}
		start = l.allocate
	}
	if l.author, err = captureAuthor(cmd.Context()); err != nil {
		return err
	}
	runtime, err := orcaRuntime(session)
	if err != nil {
		return err
	}
	ctx, cancel := launchContext(cmd.Context(), os.Getppid)
	defer cancel()
	err = start(ctx, cmd.OutOrStdout(), session, runner, runtime, name, finish)
	if cause := context.Cause(ctx); err != nil && (errors.Is(cause, errOrphaned) || errors.Is(cause, errLaunchDeadline)) {
		return errors.Join(cause, err)
	}
	return err
}

var (
	errOrphaned       = errors.New("the process that started this launch exited, so the launch stopped")
	errLaunchDeadline = fmt.Errorf("the launch did not finish within %s", launchWithin)
)

func launchContext(ctx context.Context, parent func() int) (context.Context, context.CancelFunc) {
	ctx, timeout := context.WithTimeoutCause(ctx, launchWithin, errLaunchDeadline)
	ctx, orphan := context.WithCancelCause(ctx)
	started := parent()
	if started != 1 {
		go watchParent(ctx, parent, started, orphan)
	}
	return ctx, func() {
		orphan(nil)
		timeout()
	}
}

func watchParent(ctx context.Context, parent func() int, started int, orphan context.CancelCauseFunc) {
	ticker := time.NewTicker(parentEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if parent() != started {
				orphan(errOrphaned)
				return
			}
		}
	}
}

func (l *orcaLaunch) source(cfg *config.Config) workspace.Source {
	return workspace.Source{Ref: cmp.Or(l.ref, cfg.Ref)}
}

func (l *orcaLaunch) start(ctx context.Context, out io.Writer, session *workspace.Session, runner orca.Runner, runtime orca.Runtime, name string, finish func(context.Context, orcaDriver, *orcaTask) error) error {
	unlock, err := claimTask(session.Config.State(), name)
	if err != nil {
		return err
	}
	defer unlock()
	opening, err := l.opening(session.Config.State(), name, runtime)
	if err != nil {
		return err
	}
	task, err := l.prime(ctx, session, runner, runtime, name, opening, nil, finish)
	if task == nil {
		return err
	}
	return errors.Join(err, emit(out, task))
}

func (l *orcaLaunch) opening(dir state.Dir, name string, runtime orca.Runtime) (orcaOpening, error) {
	if !l.existing {
		return openCreated, absentTask(dir, name)
	}
	recorded, err := state.Load(dir.Orca(name), &orcaTask{})
	switch {
	case err != nil:
		return 0, err
	case !recorded:
		return openExisting, nil
	case !runtime.Supervised:
		return 0, fmt.Errorf("%s already has an Orca task under %s, and continuing it restarts the machine's Orca runtime, which only a sprite-env or systemd service does", name, dir)
	}
	return openContinued, nil
}

func (l *orcaLaunch) prime(ctx context.Context, session *workspace.Session, runner orca.Runner, runtime orca.Runtime, name string, opening orcaOpening, pregrant *orca.Pregrant, finish func(context.Context, orcaDriver, *orcaTask) error) (*orcaTask, error) {
	driver := orcaDriver{client: orca.NewClient(runner), state: session.Config.State(), log: session.Log}
	if l.agent.Kind != orca.AgentCodex {
		pregrant = nil
	}
	var task *orcaTask
	var booted *orcaBoot
	if (opening == openCreated || opening == openSpare) && l.agent.Kind != orca.AgentCodex {
		session.AfterTools = func(ctx context.Context, machine string) {
			booted = driver.boot(ctx, session, task, runtime, machine)
		}
		defer func() { session.AfterTools = nil }()
	}
	session.Retain = func(ctx context.Context, record *workspace.Record) (err error) {
		switch opening {
		case openExisting, openContinued:
			err = owned(ctx, session.Provider, record, name)
		case openSpare:
			within, cancel := context.WithTimeout(ctx, spareAnswersWithin)
			defer cancel()
			err = checkUnused(within, session, record)
		}
		if err != nil {
			return err
		}
		task, err = driver.retain(ctx, session, record, l.agent, false)
		return err
	}
	var result *workspace.Result
	var keys secrets
	var err error
	defer func() { keys.clear() }()
	switch opening {
	case openExisting:
		if result, err = session.Resume(ctx, name); err != nil {
			return nil, err
		}
		if err = checkRetained(ctx, session, result); err == nil && !l.noWorker {
			keys, err = captureKeys(ctx, session.Config.State(), session.Config.Orca.Keys, l.agent)
		}
	case openContinued:
		if result, err = session.Resume(ctx, name); err != nil {
			return nil, err
		}
		if err = disconnect(ctx, driver.state, driver.client, name); err != nil {
			return nil, err
		}
		runtime.Restart = true
		if err = checkCheckout(ctx, session, "check the continued checkout", result.Name, result.Machine, result.ProjectRoot); err == nil && !l.noWorker {
			keys, err = captureKeys(ctx, session.Config.State(), session.Config.Orca.Keys, l.agent)
		}
	case openSpare:
		if result, err = session.Reuse(ctx, name, l.source(session.Config)); err != nil {
			return nil, err
		}
		if err = reclaim(ctx, session, result, pregrant); err == nil {
			err = claimHelper(ctx, session, result.Machine)
		}
		if err == nil {
			keys, err = captureKeys(ctx, session.Config.State(), session.Config.Orca.Keys, l.agent)
		}
	case openCreated:
		var helper *config.BootstrapHelper
		if helper, err = selectHelper(session); err != nil {
			return nil, err
		}
		if helper != nil {
			session.Alongside = func(ctx context.Context, machine string) error {
				return ensureHelper(ctx, session, machine, helper)
			}
		}
		if keys, err = captureKeys(ctx, session.Config.State(), session.Config.Orca.Keys, l.agent); err != nil {
			return nil, err
		}
		if result, err = session.Create(ctx, name, l.source(session.Config)); err != nil {
			return nil, err
		}
	}
	switch {
	case err != nil || task != nil:
	case booted != nil && booted.err == nil:
		task, err = driver.taskOn(result, l.agent, session.Provider, booted.port)
	default:
		task, err = driver.task(result, l.agent, session.Provider)
	}
	if err == nil {
		task.Pregrant, task.claimed, task.booted, task.author, task.drift = pregrant, opening == openSpare, booted, l.author, result.HookDrift
		task.beforeWorker = l.beforeWorker
		task.transcript = l.transcript
		if l.noWorker {
			err = driver.attach(ctx, session, task, runtime)
		} else {
			err = driver.launch(ctx, session, task, runtime, keys, cmp.Or(l.title, result.Name))
		}
	}
	if err == nil && finish != nil {
		err = finish(ctx, driver, task)
	}
	return task, err
}

func claimTask(dir state.Dir, name string) (func(), error) {
	if err := state.ValidateName(name); err != nil {
		return nil, err
	}
	unlock, held, err := state.TryLock(dir.Orca(name) + ".lock")
	switch {
	case err != nil:
		return nil, err
	case !held:
		return nil, fmt.Errorf("another cc-remote command holds the Orca task for %s, so this one started and changed nothing", name)
	}
	return unlock, nil
}

func absentTask(dir state.Dir, name string) error {
	found, err := state.Load(dir.Orca(name), &orcaTask{})
	switch {
	case err != nil:
		return err
	case found:
		return fmt.Errorf("%s already has an Orca task under %s; a first launch neither resumes nor replaces it", name, dir)
	}
	return nil
}

func owned(ctx context.Context, provider providers.Provider, record *workspace.Record, name string) error {
	if record.Name != name || record.Machine == "" {
		return fmt.Errorf("the workspace record for %s names no machine of its own, so no worker starts on it", name)
	}
	if err := record.Source.Validate(); err != nil {
		return fmt.Errorf("the workspace record for %s holds no valid source: %w", name, err)
	}
	machine, err := provider.Get(ctx, record.Machine)
	if err != nil {
		return fmt.Errorf("find machine %s of workspace %s: %w", record.Machine, name, err)
	}
	if machine.ID != record.Machine || machine.Provider != record.Provider || machine.Labels[workspace.LabelWorkspace] != name {
		return fmt.Errorf("%s machine %s does not carry the ownership of workspace %s, so it is neither resumed nor given a worker", record.Provider, record.Machine, name)
	}
	return nil
}

func newOrcaTaskCmds(runner orca.Runner) []*cobra.Command {
	return []*cobra.Command{
		newOrcaCreateCmd(runner),
		newOrcaPrepareCmd(runner),
		newOrcaStatusCmd(runner),
		newOrcaReconnectCmd(runner),
		newOrcaSendCmd(runner),
		newOrcaReadCmd(runner),
		newOrcaCollectCmd(runner),
		newOrcaForwardCmd(),
		newOrcaPoolCmd(runner),
		newOrcaStopCmd(runner),
		newOrcaReleaseCmd(runner),
		newOrcaPruneCmd(runner),
		newOrcaKeepCmd(runner),
	}
}

func newOrcaCreateCmd(runner orca.Runner) *cobra.Command {
	var launch orcaLaunch
	var promptFile string
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a workspace, pair its Orca runtime with this Orca CLI, and start a worker on its checkout",
		Long: `create makes a fresh provider machine as the create command does, starts the Orca runtime there as a
provider service, forwards its loopback port over SSH, pairs it with this machine's Orca CLI as an
environment named after the workspace, adds the workspace's checkout as an Orca repo, and starts the
worker in an Orca terminal on that checkout. The worker's API key comes from the orca.keys command for
its provider and reaches only the worker, through a one-use pipe over SSH. The worker commits as this
machine's git user.name and user.email, which travel down the same pipe; create refuses before it
reaches the provider when either is unset. stdout carries the task record, also kept under the state
directory for status, reconnect, send, and read.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := launch.agent.Validate(); err != nil {
				return err
			}
			prompt, err := readPrompt(cmd, promptFile)
			if err != nil {
				return err
			}
			return launch.run(cmd, runner, args[0], func(ctx context.Context, driver orcaDriver, task *orcaTask) error {
				_, err := driver.prompt(ctx, task, prompt)
				return err
			})
		},
	}
	launch.bind(cmd, "MCP servers the worker may start: for claude an --mcp-config file or JSON, repeatable; for codex one TOML inline table for mcp_servers (default none)")
	cmd.Flags().StringVar(&promptFile, "prompt-file", "", "file holding the worker's first prompt, or - for stdin")
	_ = cmd.MarkFlagRequired("prompt-file")
	return cmd
}

func newOrcaPrepareCmd(runner orca.Runner) *cobra.Command {
	var launch orcaLaunch
	var briefFile, beforeWorkerFile, transcriptFile string
	cmd := &cobra.Command{
		Use:   "prepare <name>",
		Short: "Create a workspace and start an idle worker on its checkout with its brief on the machine, sending no prompt",
		Long: `prepare runs create's machine, runtime, pairing, checkout, key and worker steps once, stopping when the
worker is idle. It copies the brief file byte for byte to a private task directory on the machine, outside
the checkout, verifies its SHA-256 and length, and records the checkout's HEAD as baseCommit. It sends the
worker no input; Orca's worker-start delivers the first task. stdout carries the task record, prepared: true.

With --warm, the name is the lane the worker is requested for, not a machine name. prepare claims one unused
agent-free Sprite of the warm pool, refreshes its shallow checkout to --ref, and starts the worker there; when
the pool holds none it creates the lane's own workspace as plain prepare does. It then starts one detached
cc-remote orca pool fill toward orca.pool.ready unused workspaces. stdout carries the lane, the actual workspace,
allocation warm or created, the checkout's HEAD, the fill it started, and the task record.

With --existing, prepare starts a worker on a recorded workspace instead of creating one: it resumes the exact
recorded machine and keeps its checkout as it is, uncommitted work included. A workspace with no Orca task gets
its first worker, and earlier Orca runtime state on its machine is refused. A workspace whose Orca task is
recorded is continued: prepare closes that task's forward, removes its Orca environment, and restarts the
machine's Orca runtime service, which ends any worker the earlier task left running, then starts the new worker
and replaces the task record and the brief. Only a machine whose runtime runs as a sprite-env or systemd service is
continued. It refuses a machine without the workspace's ownership and a checkout or origin that differs from the
config, and it takes no --ref.

With --resume, the claude worker that --existing starts resumes that Claude session from the machine instead of
starting a new one, keeping the whole context of a worker whose machine restarted under it, and its startup takes
the full session over a summary when Claude offers one.

With --resume-transcript, the claude worker resumes the Claude session the file holds on a machine that never
ran it, such as a fresh Sprite after the one it ran on was lost: prepare writes the file to that session's
place under ~/.claude/projects for the checkout, its name less .jsonl being the session id, before the worker
starts, and the worker resumes it as --resume does. It takes no --existing or --resume.

With --before-worker-file, the file's script runs with sh on the machine after the checkout and before the worker
starts, so the worker's first session sees whatever it installs. A nonzero exit stops prepare with no worker. The
task record carries the script's stdout as beforeWorker.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if transcriptFile != "" {
				if launch.existing || launch.agent.Resume != "" {
					return errors.New("--resume-transcript places a Claude session on a machine that never ran it, so it takes no --existing or --resume")
				}
				transcript, err := os.ReadFile(transcriptFile)
				if err != nil {
					return err
				}
				launch.transcript, launch.agent.Resume = transcript, strings.TrimSuffix(filepath.Base(transcriptFile), ".jsonl")
			}
			if err := launch.agent.Validate(); err != nil {
				return err
			}
			if err := launch.agent.InlineMCP(); err != nil {
				return err
			}
			if launch.existing && launch.warm {
				return errors.New("--existing starts on a recorded workspace and --warm claims a pool workspace for a lane, so pass only one")
			}
			if launch.existing && cmd.Flags().Changed("ref") {
				return errors.New("--existing starts a worker on the workspace's retained checkout, so it takes no --ref")
			}
			if launch.agent.Resume != "" && !launch.existing && launch.transcript == nil {
				return errors.New("--resume continues a Claude session recorded on the workspace's machine, so it needs --existing")
			}
			brief, err := readBrief(briefFile)
			if err != nil {
				return err
			}
			if beforeWorkerFile != "" {
				script, err := os.ReadFile(beforeWorkerFile)
				if err != nil {
					return err
				}
				launch.beforeWorker = string(script)
			}
			return launch.run(cmd, runner, args[0], func(ctx context.Context, driver orcaDriver, task *orcaTask) error {
				return driver.publish(ctx, task, brief)
			})
		},
	}
	launch.bind(cmd, "MCP servers the worker may start, inline only: for claude one JSON object per flag; for codex one TOML inline table for mcp_servers (default none)")
	cmd.Flags().StringVar(&briefFile, "brief-file", "", "file holding the worker's complete brief, copied unchanged to the machine")
	cmd.Flags().StringVar(&beforeWorkerFile, "before-worker-file", "", "file holding a script to run on the machine before the worker starts; a nonzero exit stops prepare with no worker")
	cmd.Flags().StringVar(&transcriptFile, "resume-transcript", "", "claude only: a Claude session's <session-id>.jsonl transcript, placed on the machine before the worker starts so the worker resumes that session")
	cmd.Flags().BoolVar(&launch.existing, "existing", false, "start a worker on the recorded workspace's machine and retained checkout instead of creating one, continuing its recorded Orca task")
	cmd.Flags().StringVar(&launch.agent.Resume, "resume", "", "claude only, with --existing: the id of a Claude session on the machine that the worker resumes instead of starting a new one")
	cmd.Flags().BoolVar(&launch.warm, "warm", false, "treat the name as a lane: claim an unused warm pool Sprite refreshed to --ref, moving to the next when one fails before its worker starts, or create the lane's workspace when none is left, refilling the pool in the background after each claim")
	_ = cmd.MarkFlagRequired("brief-file")
	return cmd
}

func newOrcaCollectCmd(runner orca.Runner) *cobra.Command {
	var flags selection
	var request orcaCollect
	cmd := &cobra.Command{
		Use:   "collect <name>",
		Short: "Copy a prepared task's report and patch from its task directory into a new local directory",
		Long: `collect reads two regular files, never links, from the directory holding the prepared task's brief. The
report is JSON: schemaVersion 1, the prepared baseCommit, the patch's sha256 and bytes, and files naming each
changed path with its sha256 or deleted: true. On the recorded live runtime and an unmoved HEAD, collect checks
the patch against the report, writes both files unchanged into the new --output directory, and prints their
hashes and bounded git status entries. The machine is unchanged; a matching report does not prove completeness.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), collectWithin)
			defer cancel()
			cfg, err := flags.load()
			if err != nil {
				return err
			}
			task, err := openTask(cfg, args[0])
			if err != nil {
				return err
			}
			collection, err := request.collect(ctx, orca.NewClient(runner), task)
			if err != nil {
				return err
			}
			return emit(cmd.OutOrStdout(), collection)
		},
	}
	flags.bind(cmd)
	cmd.Flags().StringVar(&request.report, "report-file", "", "absolute path of the report in the task's directory on the machine")
	cmd.Flags().StringVar(&request.patch, "patch-file", "", "absolute path of the patch in the task's directory on the machine")
	cmd.Flags().StringVar(&request.output, "output", "", "local directory to create for the two files; it must not exist yet")
	_ = cmd.MarkFlagRequired("report-file")
	_ = cmd.MarkFlagRequired("patch-file")
	_ = cmd.MarkFlagRequired("output")
	return cmd
}

func newOrcaStatusCmd(runner orca.Runner) *cobra.Command {
	var flags selection
	cmd := &cobra.Command{
		Use:   "status <name>",
		Short: "Report a task's forward and its Orca runtime as JSON",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.load()
			if err != nil {
				return err
			}
			task, err := openTask(cfg, args[0])
			if err != nil {
				return err
			}
			health := orcaHealth{Task: task, Forward: task.up(cmd.Context())}
			if task.Gateway != nil {
				if health.Lease, err = readLease(cfg.State(), task.Workspace, task.Gateway.Instance); err != nil {
					return err
				}
			}
			err = errors.New("the forward is down; run cc-remote orca reconnect " + task.Workspace)
			if health.Forward {
				var status orca.RuntimeStatus
				status, err = orca.NewClient(runner).On(task.Environment, task.RuntimeID).Status(cmd.Context())
				health.Runtime = &status
			}
			if err != nil {
				health.Error = err.Error()
			}
			return errors.Join(emit(cmd.OutOrStdout(), health), err)
		},
	}
	flags.bind(cmd)
	return cmd
}

func newOrcaReconnectCmd(runner orca.Runner) *cobra.Command {
	var flags selection
	cmd := &cobra.Command{
		Use:   "reconnect <name>",
		Short: "Restore a task's SSH forward to the Orca runtime its machine runs",
		Long: `reconnect reopens the recorded SSH forward when it is down, or has orca keep hold a Sprite task's
port, reads the ready line of the Orca runtime
the machine's launcher runs, waiting up to two minutes for a cold-booted machine to print it, and
confirms the paired environment answers from that runtime, then keeps the task so orca keep reopens
its forward if it exits again. A runtime other than the saved one, as a cold boot starts, is adopted
into the task. It does not resume a machine or start a runtime or worker.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), reconnectWithin)
			defer cancel()
			cfg, err := flags.load()
			if err != nil {
				return err
			}
			task, err := openTask(cfg, args[0])
			if err != nil {
				return err
			}
			if err := task.ensure(ctx, cfg.Path); err != nil {
				return err
			}
			driver := orcaDriver{state: cfg.State(), log: slog.Default()}
			if err := driver.save(task); err != nil {
				return err
			}
			probed, err := task.run(ctx, orca.ProbeScript, nil)
			if err != nil {
				return err
			}
			ready, _, err := orca.ParseReady(lastReady(probed), task.runtime(orca.Runtime{}).Port, task.Port)
			if err != nil {
				return err
			}
			if _, err := orca.NewClient(runner).On(task.Environment, ready.RuntimeID).Status(ctx); err != nil {
				return err
			}
			if err := driver.adopt(task, ready); err != nil {
				return err
			}
			if err := driver.keep(task, cfg.Path); err != nil {
				return err
			}
			return emit(cmd.OutOrStdout(), task)
		},
	}
	flags.bind(cmd)
	return cmd
}

func newOrcaSendCmd(runner orca.Runner) *cobra.Command {
	var flags selection
	var promptFile string
	cmd := &cobra.Command{
		Use:   "send <name>",
		Short: "Send a prompt to a task's worker terminal and print its receipt",
		Long: `send submits one prompt through orca terminal send and records the receipt. When input was
accepted but no turn start was observed, inspect the task with status and read. The command keeps
the accepted receipt and never resends the prompt. Native request replay is not exposed because
the supported Orca runtime can deliver the prompt again when replaying an accepted request.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			prompt, err := readPrompt(cmd, promptFile)
			if err != nil {
				return err
			}
			cfg, err := flags.load()
			if err != nil {
				return err
			}
			task, err := openTask(cfg, args[0])
			if err != nil {
				return err
			}
			if task.Prepared {
				return fmt.Errorf("%s waits for Orca's worker-start; reach its worker through the home Dispatch, not this terminal", task.Workspace)
			}
			if !task.up(cmd.Context()) {
				return errors.New("the forward is down; run cc-remote orca reconnect " + task.Workspace)
			}
			driver := orcaDriver{client: orca.NewClient(runner), state: cfg.State(), log: slog.Default()}
			receipt, err := driver.prompt(cmd.Context(), task, prompt)
			if receipt == nil {
				return err
			}
			return errors.Join(err, emit(cmd.OutOrStdout(), receipt))
		},
	}
	flags.bind(cmd)
	cmd.Flags().StringVar(&promptFile, "prompt-file", "", "file holding the prompt, or - for stdin")
	_ = cmd.MarkFlagRequired("prompt-file")
	return cmd
}

func newOrcaReadCmd(runner orca.Runner) *cobra.Command {
	var flags selection
	cmd := &cobra.Command{
		Use:   "read <name>",
		Short: "Print the rendered screen of a task's worker terminal as JSON",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := flags.load()
			if err != nil {
				return err
			}
			task, err := openTask(cfg, args[0])
			if err != nil {
				return err
			}
			if !task.up(cmd.Context()) {
				return errors.New("the forward is down; run cc-remote orca reconnect " + task.Workspace)
			}
			screen, err := orca.NewClient(runner).On(task.Environment, task.RuntimeID).Screen(cmd.Context(), task.Terminal)
			if err != nil {
				return err
			}
			return emit(cmd.OutOrStdout(), orcaScreen{Terminal: screen.Handle, Status: screen.Status, Tail: orca.Redact(screen.Tail)})
		},
	}
	flags.bind(cmd)
	return cmd
}

type orcaDriver struct {
	client orca.Client
	state  state.Dir
	log    *slog.Logger
}

func (d orcaDriver) task(result *workspace.Result, agent orca.Agent, provider providers.Provider) (*orcaTask, error) {
	port, err := workspace.FreePort()
	if err != nil {
		return nil, err
	}
	return d.taskOn(result, agent, provider, port)
}

func (d orcaDriver) taskOn(result *workspace.Result, agent orca.Agent, provider providers.Provider, port int) (*orcaTask, error) {
	task := &orcaTask{
		SchemaVersion: orcaTaskSchema,
		Workspace:     result.Name,
		Provider:      result.Provider,
		Profile:       result.Profile,
		Machine:       result.Machine,
		ProjectRoot:   result.ProjectRoot,
		Service:       orca.RuntimeService,
		Port:          port,
		Environment:   result.Name,
		Agent:         agent,
		provider:      provider,
		dir:           d.state,
	}
	switch {
	case result.Compute != nil:
		task.Gateway = &orcaGateway{Instance: result.Machine, ContainerPort: result.Compute.ContainerPort, Lock: d.state.OrcaGatewayLock(result.Name, result.Machine), Log: d.state.OrcaForwardLog(result.Name)}
	default:
		control, err := state.NewOrcaControl()
		if err != nil {
			return nil, err
		}
		task.Forward = &orcaTunnel{Host: result.Name, Config: result.SSH.Config, Control: control, Log: d.state.OrcaForwardLog(result.Name)}
	}
	return task, d.save(task)
}

func (d orcaDriver) save(task *orcaTask) error {
	return state.Save(d.state.Orca(task.Workspace), task)
}

func (d orcaDriver) observe(operation string, started time.Time, err error) {
	d.log.Info("timing", "operation", operation, "seconds", time.Since(started).Seconds(), "ok", err == nil)
}

func (d orcaDriver) retain(ctx context.Context, session *workspace.Session, record *workspace.Record, agent orca.Agent, resumed bool) (*orcaTask, error) {
	if record.Compute == nil {
		return nil, nil
	}
	var task *orcaTask
	var err error
	if resumed {
		if task, err = loadTask(d.state, record.Name); err != nil {
			return nil, err
		}
		if task.Gateway == nil || task.Gateway.Instance != record.Machine {
			return nil, fmt.Errorf("the saved Orca task for %s does not forward instance %s, so no keeper is started for it", record.Name, record.Machine)
		}
		task.provider = session.Provider
	} else {
		allocated := &workspace.Result{Name: record.Name, Provider: record.Provider, Profile: record.Profile, Machine: record.Machine, ProjectRoot: session.ProjectRoot(), Compute: record.Compute}
		if task, err = d.task(allocated, agent, session.Provider); err != nil {
			return nil, err
		}
	}
	return task, errors.Join(task.ensure(ctx, session.Config.Path), d.save(task))
}

func orcaRetain(session *workspace.Session, resumed bool) func(context.Context, *workspace.Record) error {
	driver := orcaDriver{state: session.Config.State(), log: session.Log}
	return func(ctx context.Context, record *workspace.Record) error {
		_, err := driver.retain(ctx, session, record, orca.Agent{}, resumed)
		return err
	}
}

func (d orcaDriver) pair(ctx context.Context, session *workspace.Session, task *orcaTask, runtime orca.Runtime) (orca.Remote, orca.Repo, error) {
	var ready orca.Ready
	var pairing string
	var err error
	if booted := task.booted; booted != nil {
		ready, pairing, err = booted.ready, booted.pairing, booted.err
	} else {
		ready, pairing, err = d.start(ctx, session, task, runtime)
	}
	if err != nil {
		return orca.Remote{}, orca.Repo{}, err
	}
	task.RuntimeID, task.ManagedServer = ready.RuntimeID, ready.ManagedServer
	if err := d.save(task); err != nil {
		return orca.Remote{}, orca.Repo{}, err
	}
	if err := task.ensure(ctx, session.Config.Path); err != nil {
		return orca.Remote{}, orca.Repo{}, err
	}
	environment, err := d.client.AddEnvironment(ctx, task.Environment, pairing)
	if err != nil {
		return orca.Remote{}, orca.Repo{}, err
	}
	task.EnvironmentID = environment.ID
	native := d.client.On(task.Environment, task.RuntimeID)
	if _, err := native.Status(ctx); err != nil {
		return orca.Remote{}, orca.Repo{}, errors.Join(err, d.save(task))
	}
	repo, err := native.AddRepo(ctx, task.ProjectRoot)
	if err != nil {
		return orca.Remote{}, orca.Repo{}, err
	}
	task.RepoID = repo.ID
	if err := d.save(task); err != nil {
		return orca.Remote{}, orca.Repo{}, err
	}
	return native, repo, nil
}

func (d orcaDriver) attach(ctx context.Context, session *workspace.Session, task *orcaTask, runtime orca.Runtime) error {
	if _, _, err := d.pair(ctx, session, task, runtime); err != nil {
		return err
	}
	return d.keep(task, session.Config.Path)
}

func (d orcaDriver) launch(ctx context.Context, session *workspace.Session, task *orcaTask, runtime orca.Runtime, keys secrets, title string) error {
	policy, err := shellPolicy(ctx, session, task)
	if err != nil {
		return err
	}
	helper, err := d.prepareHelper(ctx, session, task)
	if err != nil {
		return err
	}
	native, repo, err := d.pair(ctx, session, task, runtime)
	if err != nil {
		return err
	}
	if task.transcript != nil {
		if _, err := task.run(ctx, transcriptScript(task.ProjectRoot, task.Agent.Resume), bytes.NewReader(task.transcript)); err != nil {
			return errors.Join(fmt.Errorf("placing the --resume-transcript session on %s, so no worker started: %w", task.Machine, err), d.save(task))
		}
	}
	if task.beforeWorker != "" {
		before, cancel := context.WithTimeout(ctx, beforeWorkerWithin)
		said, err := task.run(before, task.beforeWorker, nil)
		cancel()
		if err != nil {
			return errors.Join(fmt.Errorf("the --before-worker-file script failed, so no worker started: %w", err), d.save(task))
		}
		task.BeforeWorker = string(said)
	}
	if task.Terminal, err = d.worker(ctx, native, task, repo, title, keys, policy); err != nil {
		return errors.Join(err, d.save(task))
	}
	if err := d.save(task); err != nil {
		return err
	}
	if err := d.keep(task, session.Config.Path); err != nil {
		return err
	}
	d.log.Info("started the worker", "terminal", task.Terminal, "agent", task.Agent.Kind, "model", task.Agent.Model)
	started := time.Now()
	startup, err := orcaStartup(session, task)
	d.observe("startup.config", started, err)
	if err != nil {
		return err
	}
	poll := orca.Poll{Interval: time.Second, Timeout: 3 * time.Minute}
	if helper != "" {
		task.Bootstrap, err = d.guestBootstrap(ctx, task, helper, runtime, startup, session.Config.Trusted(), poll)
	} else {
		task.Bootstrap, err = native.Bootstrap(ctx, task.Terminal, startup, session.Config.Trusted(), poll)
	}
	return errors.Join(err, d.save(task))
}

func orcaServe(ctx context.Context, session *workspace.Session, result *workspace.Result, resumed bool) (string, error) {
	runtime, err := orcaRuntime(session)
	if err != nil {
		return "", err
	}
	driver := orcaDriver{state: session.Config.State(), log: session.Log}
	var task *orcaTask
	if resumed || result.Compute != nil {
		if task, err = loadTask(driver.state, result.Name); err != nil {
			return "", err
		}
		task.provider = session.Provider
	} else if task, err = driver.task(result, orca.Agent{}, session.Provider); err != nil {
		return "", err
	}
	return driver.serve(ctx, session, task, runtime, resumed)
}

func (d orcaDriver) serve(ctx context.Context, session *workspace.Session, task *orcaTask, runtime orca.Runtime, resumed bool) (string, error) {
	if resumed {
		pairing, err := d.resumed(ctx, session, task)
		if err != nil {
			return "", err
		}
		return pairing, task.ensure(ctx, session.Config.Path)
	}
	ready, pairing, err := d.start(ctx, session, task, runtime)
	if err != nil {
		return "", err
	}
	task.RuntimeID, task.ManagedServer = ready.RuntimeID, ready.ManagedServer
	if err := d.save(task); err != nil {
		return "", err
	}
	return pairing, task.ensure(ctx, session.Config.Path)
}

func (t *orcaTask) runtime(runtime orca.Runtime) orca.Runtime {
	runtime.Port = t.Port
	if t.Gateway != nil {
		runtime.Port, runtime.Advertise = t.Gateway.ContainerPort, fmt.Sprintf("ws://%s:%d", orca.Loopback, t.Port)
	}
	return runtime
}

func (d orcaDriver) start(ctx context.Context, session *workspace.Session, task *orcaTask, runtime orca.Runtime) (orca.Ready, string, error) {
	return d.startOn(ctx, session, task.Machine, task.runtime(runtime), task.Port)
}

func (d orcaDriver) boot(ctx context.Context, session *workspace.Session, retained *orcaTask, runtime orca.Runtime, machine string) *orcaBoot {
	booted := &orcaBoot{}
	if retained != nil {
		booted.port, runtime = retained.Port, retained.runtime(runtime)
	} else {
		if booted.port, booted.err = workspace.FreePort(); booted.err != nil {
			return booted
		}
		runtime.Port = booted.port
	}
	booted.ready, booted.pairing, booted.err = d.startOn(ctx, session, machine, runtime, booted.port)
	return booted
}

func (d orcaDriver) startOn(ctx context.Context, session *workspace.Session, machine string, runtime orca.Runtime, port int) (orca.Ready, string, error) {
	ctx, cancel := context.WithTimeout(ctx, runtimeStartWithin)
	defer cancel()
	if hydrator, ok := session.Provider.(providers.Hydrator); ok {
		if err := hydrator.WaitHydrated(ctx, machine); err != nil {
			return orca.Ready{}, "", fmt.Errorf("waiting for %s to hydrate before the Orca runtime starts: %w", machine, err)
		}
	}
	result, err := session.Provider.Exec(ctx, machine, []string{"sh", "-c", runtime.EnsureScript()}, nil)
	if err != nil {
		return orca.Ready{}, "", err
	}
	if result.ExitCode != 0 {
		return orca.Ready{}, "", fmt.Errorf("starting the Orca runtime on %s exited %d: %s", machine, result.ExitCode, bytes.TrimSpace(result.Stderr))
	}
	ready, pairing, err := orca.ParseReady(lastReady(result.Stdout), runtime.Port, port)
	if err != nil {
		return orca.Ready{}, "", err
	}
	d.log.Info("the Orca runtime is ready", "machine", machine, "runtime", ready.RuntimeID, "managedServer", ready.ManagedServer, "service", orca.RuntimeService)
	return ready, pairing, nil
}

func (d orcaDriver) resumed(ctx context.Context, session *workspace.Session, task *orcaTask) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, machineStepWithin)
	defer cancel()
	result, err := session.Provider.Exec(ctx, task.Machine, []string{"sh", "-c", orca.ProbeScript}, nil)
	if err != nil {
		return "", err
	}
	if result.ExitCode != 0 {
		return "", fmt.Errorf("%s has no running Orca runtime to resume (%s); none is started in its place, and the saved task is kept", task.Workspace, bytes.TrimSpace(result.Stderr))
	}
	ready, pairing, err := orca.ParseReady(lastReady(result.Stdout), task.runtime(orca.Runtime{}).Port, task.Port)
	if err != nil {
		return "", err
	}
	return pairing, d.adopt(task, ready)
}

func (d orcaDriver) adopt(task *orcaTask, ready orca.Ready) error {
	if ready.RuntimeID == task.RuntimeID {
		d.log.Info("the Orca runtime survived", "machine", task.Machine, "runtime", ready.RuntimeID)
		return nil
	}
	d.log.Info("adopted the Orca runtime the machine started since the task was saved", "machine", task.Machine, "runtime", ready.RuntimeID, "saved", task.RuntimeID)
	task.RuntimeID, task.ManagedServer = ready.RuntimeID, ready.ManagedServer
	return d.save(task)
}

func lastReady(stdout []byte) []byte {
	lines := strings.Split(strings.TrimSpace(string(stdout)), "\n")
	return []byte(lines[len(lines)-1])
}

func (d orcaDriver) worker(ctx context.Context, native orca.Remote, task *orcaTask, repo orca.Repo, title string, keys secrets, policy orca.ShellPolicy) (string, error) {
	keyDir, cancel := context.WithTimeout(ctx, machineStepWithin)
	out, err := task.run(keyDir, orca.KeyDirScript, nil)
	cancel()
	if err != nil {
		return "", err
	}
	dir, err := orca.ParseKeyDir(out)
	if err != nil {
		return "", err
	}
	terminal, err := native.CreateTerminal(ctx, repo, title, task.Agent.Command(dir, policy))
	if err != nil {
		dropped := task.dropKey(ctx, dir)
		return terminal.Handle, errors.Join(err, dropped)
	}
	task.Terminal, task.WorktreeID = terminal.Handle, terminal.WorktreeID
	if err := d.save(task); err != nil {
		return terminal.Handle, errors.Join(err, task.dropKey(ctx, dir))
	}
	payload := keys.payload(task.author)
	defer clear(payload)
	write, cancel := context.WithTimeout(ctx, keyPipeTimeout)
	defer cancel()
	if _, err := task.run(write, orca.KeyWriteScript(dir), bytes.NewReader(payload)); err != nil {
		dropped := task.dropKey(ctx, dir)
		return terminal.Handle, errors.Join(fmt.Errorf("terminal %s never read its key: %w", terminal.Handle, err), dropped)
	}
	return terminal.Handle, nil
}

func (d orcaDriver) prompt(ctx context.Context, task *orcaTask, prompt string) (*orca.Receipt, error) {
	send, err := d.client.On(task.Environment, task.RuntimeID).Prompt(ctx, task.Terminal, prompt, submitWait)
	if err != nil {
		return nil, err
	}
	receipt := send.Receipt(time.Now().UTC())
	task.Receipts = append(task.Receipts, receipt)
	if err := d.save(task); err != nil {
		return &receipt, err
	}
	if !receipt.Submitted {
		return &receipt, fmt.Errorf("%w for request %s (stages %v, provider %s); inspect the task with status and read before deciding what to send next", ErrNotSubmitted, receipt.RequestID, receipt.Stages, receipt.Provider)
	}
	return &receipt, nil
}

func orcaRuntime(session *workspace.Session) (orca.Runtime, error) {
	cfg := session.Config
	inventory, err := images.Load(cfg.ScriptPath(cfg.Inventory))
	if err != nil {
		return orca.Runtime{}, err
	}
	dir, err := inventory.ToolDir(session.Profile, cfg.Orca.Tool)
	if err != nil {
		return orca.Runtime{}, fmt.Errorf("orca.tool: %w", err)
	}
	traits := session.Provider.Traits()
	return orca.Runtime{
		Entry:           dir + "/" + cfg.Orca.Entry,
		Display:         cfg.Orca.Display,
		Args:            cfg.Orca.Args,
		Supervised:      traits.Supervisor == providers.SupervisorSpriteEnv || traits.Supervisor == providers.SupervisorSystemd,
		Supervisor:      traits.Supervisor,
		GoBuildJobs:     traits.GoBuildJobs,
		CargoBuildJobs:  traits.CargoBuildJobs,
		GoMemoryLimit:   traits.GoMemoryLimit,
		BuildCacheFloor: traits.BuildCacheFloor,
	}, nil
}

func orcaStartup(session *workspace.Session, task *orcaTask) (orca.Startup, error) {
	if task.Agent.Kind != orca.AgentCodex {
		return orca.StartupOf(task.Agent), nil
	}
	if task.Pregrant != nil {
		grant, _, err := codexGrant(session, task.Machine, task.ProjectRoot)
		return orca.GrantedCodexStartup(grant, *task.Pregrant, orca.ServerOf(task.ManagedServer)), err
	}
	cfg := session.Config
	inventory, err := images.Load(cfg.ScriptPath(cfg.Inventory))
	if err != nil {
		return orca.Startup{}, err
	}
	return orca.CodexStartup(orca.HookReview{
		Captain: captainPins(inventory),
		Codex:   codexVersion(inventory, session.Profile),
		Server:  orca.ServerOf(task.ManagedServer),
		Exec:    machineExec(session, task.Machine, "the Codex hook probe"),
	}), nil
}

func shellPolicy(ctx context.Context, session *workspace.Session, task *orcaTask) (orca.ShellPolicy, error) {
	if task.Agent.Kind != orca.AgentCodex {
		return orca.ShellPolicy{}, nil
	}
	cfg := session.Config
	inventory, err := images.Load(cfg.ScriptPath(cfg.Inventory))
	if err != nil {
		return orca.ShellPolicy{}, err
	}
	read := orca.ShellPolicyRead{Codex: codexVersion(inventory, session.Profile), Project: task.ProjectRoot, Exec: machineExec(session, task.Machine, "the Codex shell environment policy read")}
	return read.Run(ctx)
}

func codexGrant(session *workspace.Session, machine, project string) (orca.HookGrant, bool, error) {
	cfg := session.Config
	inventory, err := images.Load(cfg.ScriptPath(cfg.Inventory))
	if err != nil {
		return orca.HookGrant{}, false, err
	}
	pins, version := captainPins(inventory), codexVersion(inventory, session.Profile)
	grant := orca.HookGrant{Captain: pins, Codex: version, Project: project, Exec: machineExec(session, machine, "the Codex trust grant")}
	return grant, len(pins) > 0 && version != "", nil
}

func reclaim(ctx context.Context, session *workspace.Session, result *workspace.Result, pregrant *orca.Pregrant) error {
	if pregrant == nil {
		return nil
	}
	if err := checkClean(ctx, session, "check the claimed checkout before its key", result.Name, result.Machine); err != nil {
		return err
	}
	grant, _, err := codexGrant(session, result.Machine, result.ProjectRoot)
	if err != nil {
		return err
	}
	return grant.Claim(ctx, *pregrant)
}

func machineExec(session *workspace.Session, machine, step string) func(context.Context, []string) ([]byte, error) {
	return func(ctx context.Context, argv []string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, machineStepWithin)
		defer cancel()
		result, err := session.Provider.Exec(ctx, machine, argv, nil)
		if err != nil {
			return nil, err
		}
		if result.ExitCode != 0 {
			return nil, fmt.Errorf("%s on %s exited %d", step, machine, result.ExitCode)
		}
		return result.Stdout, nil
	}
}

func codexVersion(inventory images.Inventory, profile string) string {
	for _, artifact := range slices.Concat(inventory.System, inventory.Tools, inventory.Profiles[profile].Tools) {
		if _, ok := artifact.Bins[orca.AgentCodex]; ok || (len(artifact.Bins) == 0 && artifact.Name == orca.AgentCodex) {
			return artifact.Version
		}
	}
	return ""
}

func captainPins(inventory images.Inventory) []orca.Pin {
	var pins []orca.Pin
	for _, plugin := range inventory.Claude.Plugins {
		if strings.HasPrefix(plugin.ID, orca.CaptainPlugin+"@") {
			pins = append(pins, orca.Pin{ID: plugin.ID, Version: plugin.Version})
		}
	}
	return pins
}

type secrets struct {
	key, judge, typesafe, github, trunk, gemini, githubLogin, env, githubApp, aws []byte
}

func (s secrets) payload(launcher author) []byte {
	lines := [][]byte{s.key, s.judge, s.typesafe, s.github, []byte(launcher.name), []byte(launcher.email), s.trunk, s.gemini, s.githubLogin, s.env, s.githubApp, s.aws}
	return append(bytes.Join(lines, []byte{'\n'}), '\n')
}

func (s secrets) clear() {
	clear(s.key)
	clear(s.judge)
	clear(s.typesafe)
	clear(s.github)
	clear(s.trunk)
	clear(s.gemini)
	clear(s.githubLogin)
	clear(s.env)
	clear(s.aws)
}

// captureKeys captures every configured key and refuses the launch on the first command that fails.
func captureKeys(ctx context.Context, dir state.Dir, keys map[string][]string, agent orca.Agent) (secrets, error) {
	return captureEach(ctx, dir, keys, agent, func(_ string, err error) error { return err })
}

// captureEach captures every configured key in turn. A command that fails goes to failed under its key's
// name: a non-nil answer clears what was captured and ends the capture with it, nil leaves that key out.
func captureEach(ctx context.Context, dir state.Dir, keys map[string][]string, agent orca.Agent, failed func(name string, err error) error) (secrets, error) {
	var captured secrets
	line := func(ctx context.Context, dir state.Dir, command []string) ([]byte, error) {
		return captureKey(ctx, dir, command)
	}
	aws := func(ctx context.Context, dir state.Dir, command []string) ([]byte, error) {
		out, _, err := captureAWS(ctx, dir, command)
		return out, err
	}
	for _, k := range []struct {
		name, label string
		into        *[]byte
		capture     func(context.Context, state.Dir, []string) ([]byte, error)
	}{
		{agent.KeyProvider(), "", &captured.key, line},
		{agent.JudgeKeyProvider(), "judge ", &captured.judge, line},
		{config.KeyTypeSafe, "typesafe ", &captured.typesafe, line},
		{config.KeyGitHub, "github ", &captured.github, line},
		{config.KeyTrunk, "trunk ", &captured.trunk, line},
		{config.KeyGemini, "gemini ", &captured.gemini, line},
		{config.KeyGitHubLogin, "github_login ", &captured.githubLogin, line},
		{config.KeyEnv, "env ", &captured.env, captureEnv},
		{config.KeyAWS, "aws ", &captured.aws, aws},
	} {
		command, ok := keys[k.name]
		if !ok {
			continue
		}
		value, err := k.capture(ctx, dir, command)
		if err == nil {
			*k.into = value
		} else if err = failed(k.name, fmt.Errorf("%s%w", k.label, err)); err != nil {
			captured.clear()
			return secrets{}, err
		}
	}
	if _, ok := keys[config.KeyGitHubApp]; ok {
		captured.githubApp = []byte(orca.GitHubAppFile)
	}
	return captured, nil
}

type author struct {
	name, email string
}

func captureAuthor(ctx context.Context) (author, error) {
	name, err := launcherGitConfig(ctx, "user.name")
	if err != nil {
		return author{}, err
	}
	email, err := launcherGitConfig(ctx, "user.email")
	if err != nil {
		return author{}, err
	}
	return author{name: name, email: email}, nil
}

func launcherGitConfig(ctx context.Context, key string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "config", "--get", key).Output()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		return "", fmt.Errorf("git config --get %s: %w", key, err)
	}
	value := strings.TrimSuffix(string(out), "\n")
	if value == "" || strings.ContainsAny(value, "\r\n") {
		return "", fmt.Errorf("this machine's git config holds no single-line %s, and a remote worker commits under its launcher's identity; set one with git config --global %s", key, key)
	}
	return value, nil
}

func readPrompt(cmd *cobra.Command, path string) (string, error) {
	var raw []byte
	var err error
	if path == "-" {
		raw, err = io.ReadAll(cmd.InOrStdin())
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return "", fmt.Errorf("read the prompt: %w", err)
	}
	prompt := strings.TrimSpace(string(raw))
	if prompt == "" {
		return "", fmt.Errorf("the prompt in %s is empty", path)
	}
	return prompt, nil
}

func openTask(cfg *config.Config, name string) (*orcaTask, error) {
	task, err := loadTask(cfg.State(), name)
	if err != nil || task.Gateway == nil && !task.proxied() {
		return task, err
	}
	if task.provider, err = openProvider(cfg, task.Provider); err != nil {
		return nil, err
	}
	return task, nil
}

func readLease(dir state.Dir, name, instance string) (json.RawMessage, error) {
	raw, err := os.ReadFile(dir.OrcaLease(name, instance))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return raw, err
}

func loadTask(dir state.Dir, name string) (*orcaTask, error) {
	task := &orcaTask{}
	found, err := state.Load(dir.Orca(name), task)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w for %s under %s; cc-remote orca create makes one", errNoTask, name, dir)
	}
	if task.SchemaVersion != orcaTaskSchema {
		return nil, fmt.Errorf("%s holds task schema %d, not %d", dir.Orca(name), task.SchemaVersion, orcaTaskSchema)
	}
	task.dir = dir
	return task, nil
}

var claudeProjectSlug = regexp.MustCompile(`[^A-Za-z0-9]`)

func transcriptScript(projectRoot, session string) string {
	dir := `"$HOME/.claude/projects/` + claudeProjectSlug.ReplaceAllString(projectRoot, "-") + `"`
	return "mkdir -p " + dir + " && cat > " + dir + "/" + session + ".jsonl"
}
