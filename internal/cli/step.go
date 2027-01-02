package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/frontends/orca"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/remote"
)

const (
	stepStop          = 30 * time.Second
	defaultStepExtend = 8 * time.Hour
	stepTrailer       = remote.Prefix + " step"
	stepMemory        = "/dev/shm/" + remote.Prefix
	stepHold          = `awake -X PUT -d '{"expire":"1h"}'`
	stepRelease       = "awake -X DELETE"
)

const stepDetachScript = `set -eu
exec 2>&1
step=$1 dir="` + remote.StateDir + `/steps/$1" memory="` + stepMemory + `/steps/$1"
mkdir -p "${dir%/*}"
mkdir -m 700 "$dir"
(umask 077 && mkdir -p "${memory%/*}" && cat > "$memory.part" && mv "$memory.part" "$memory")
export -p > "$dir/env"
printf '%s\n' "$2" > "$dir/run"
chmod 700 "$dir/run"
exec "$dir/run"
`

var (
	stepRedial      = 5 * time.Second
	stepID          = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	errWatchStopped = errors.New("watch stopped")
	stepAwake       = map[providers.Supervisor]string{
		providers.SupervisorSpriteEnv: `awake() { curl -fsS -m 5 --unix-socket /.sprite/api.sock -H 'Host: sprite' -H 'Content-Type: application/json' "http://sprite/v1/tasks/cc-remote-step-$step" "$@" > /dev/null; }`,
		providers.SupervisorSystemd:   "",
	}
	stepRenew = "1800"
	stepRetry = "30"
)

type stepStarted struct {
	Machine  string    `json:"machine"`
	Step     string    `json:"step"`
	PID      string    `json:"pid"`
	Offset   int       `json:"offset"`
	Deadline time.Time `json:"deadline,omitzero"`
}

type stepStatusOutput struct {
	Machine   string                  `json:"machine"`
	Step      string                  `json:"step"`
	PID       string                  `json:"pid"`
	State     providers.DetachedState `json:"state"`
	ExitCode  *int                    `json:"exitCode,omitempty"`
	Signal    string                  `json:"signal,omitempty"`
	OOMKilled bool                    `json:"oomKilled,omitempty"`
	Offset    *int                    `json:"offset,omitempty"`
	Error     string                  `json:"error,omitempty"`
}

type watchCommand struct {
	Op      string `json:"op"`
	Machine string `json:"machine"`
	Step    string `json:"step"`
	PID     string `json:"pid,omitempty"`
	Offset  int    `json:"offset,omitempty"`
}

type watchEvent struct {
	Type     string `json:"type"`
	Machine  string `json:"machine,omitempty"`
	Step     string `json:"step,omitempty"`
	PID      string `json:"pid,omitempty"`
	Data     string `json:"data,omitempty"`
	Offset   int    `json:"offset"`
	ExitCode *int   `json:"exitCode,omitempty"`
	Signal   string `json:"signal,omitempty"`
	Error    string `json:"error,omitempty"`
}

type watchKey struct {
	machine string
	step    string
}

type watchRun struct {
	key      watchKey
	detacher providers.Detacher
	pid      string
	offset   int
	cancel   context.CancelFunc
}

type stepWatcher struct {
	route  machineRoute
	enc    *json.Encoder
	cancel context.CancelFunc

	mu       sync.Mutex
	runs     map[watchKey]*watchRun
	writeErr error
	wg       sync.WaitGroup
}

func newStepCmd() *cobra.Command {
	var flags selection
	var forwardStdin, detach bool
	var id string
	var ttl time.Duration
	cmd := &cobra.Command{
		Use:   "step <machine> -- <command> [args...]",
		Short: "Run a command detached on a machine, streaming its output and exit status across dropped connections",
		Long: `step runs the command detached on the machine, saves its combined output and exit status under
~/.cc-remote/steps/<id>, streams the output as the command writes it, reconnects after a drop from the
last byte it streamed, and exits with the command's own status. It prints the step's id to stderr
first. A step with the id of one that already started follows that command instead of starting
another, as step attach does. With --detach, step starts the command on a provider with detached
commands, extends the machine's lifetime once (--ttl or the provider default), prints one JSON line
identifying the run, and exits. A Sprite stays awake while the command runs, with or without
a connection. An interrupt stops the command. The command sources the keys that
keys push wrote to the machine's memory, then reads an empty stdin unless --stdin forwards this one,
read to its end first and held in the machine's memory, never on its disk, until the command opens it.`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("ttl") && ttl <= 0 {
				return fmt.Errorf("--ttl %s must be greater than 0", ttl)
			}
			if id == "" {
				id = strings.ToLower(rand.Text()[:8])
			}
			if !stepID.MatchString(id) {
				return fmt.Errorf("--id %q must be 1 to 63 lowercase letters, digits and dashes, starting with a letter or digit", id)
			}
			provider, records, err := flags.machines(args[0])
			if err != nil {
				return err
			}
			var stdin []byte
			if forwardStdin {
				if stdin, err = io.ReadAll(cmd.InOrStdin()); err != nil {
					return err
				}
			}
			if detach {
				return runStepDetach(cmd.Context(), provider, records, args[0], id, ttl, args[1:], stdin, cmd.OutOrStdout())
			}
			return runStepWithOptions(cmd.Context(), provider, records, args[0], id, "", 0, ttl, args[1:], stdin, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	cmd.Flags().BoolVar(&forwardStdin, "stdin", false, "forward this stdin to the command, read to its end first")
	cmd.Flags().StringVar(&id, "id", "", "the step's id, so a caller that loses this process can attach to the command (default random)")
	cmd.Flags().BoolVar(&detach, "detach", false, "start the step detached, print one JSON line describing it, and exit")
	cmd.Flags().DurationVar(&ttl, "ttl", 0, "extend the machine's lifetime once when starting the step (e.g. 24h)")
	flags.bind(cmd)
	cmd.AddCommand(newStepAttachCmd(), newStepStatusCmd(), newStepStopCmd(), newStepWatchCmd())
	return cmd
}

func newStepAttachCmd() *cobra.Command {
	var flags selection
	var offset int
	var pid string
	cmd := &cobra.Command{
		Use:   "attach <machine> <id>",
		Short: "Follow a step that already started, streaming its output from a byte offset and exiting with its status",
		Long:  "attach follows the step with this id as step does once it has started, from --offset, the count of output bytes the caller already holds. An interrupt stops the command.",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !stepID.MatchString(args[1]) {
				return fmt.Errorf("step id %q is not one step prints", args[1])
			}
			if offset < 0 {
				return fmt.Errorf("--offset %d must be 0 or more", offset)
			}
			provider, records, err := flags.machines(args[0])
			if err != nil {
				return err
			}
			return runStepWithOptions(cmd.Context(), provider, records, args[0], args[1], pid, offset, 0, nil, nil, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	cmd.Flags().IntVar(&offset, "offset", 0, "output bytes already read, which attach skips")
	cmd.Flags().StringVar(&pid, "pid", "", "provider process id (defaults to the recorded step pid)")
	flags.bind(cmd)
	return cmd
}

func newStepStatusCmd() *cobra.Command {
	var flags selection
	var pid string
	cmd := &cobra.Command{
		Use:   "status <machine> <step>",
		Short: "Print a detached step's current state and exit status as JSON",
		Long:  "status queries the provider once for the detached step's state (running, exited, or lost) and prints one JSON line.",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !stepID.MatchString(args[1]) {
				return fmt.Errorf("step id %q is not one step prints", args[1])
			}
			provider, records, err := flags.machines(args[0])
			if err != nil {
				return err
			}
			return runStepStatus(cmd.Context(), provider, records, args[0], args[1], pid, cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&pid, "pid", "", "provider process id (defaults to the recorded step pid)")
	flags.bind(cmd)
	return cmd
}

func newStepStopCmd() *cobra.Command {
	var flags selection
	var pid string
	cmd := &cobra.Command{
		Use:   "stop <machine> <step>",
		Short: "Stop a detached step running on a machine",
		Long:  "stop terminates the detached step on the machine while keeping its local step record so status and attach remain readable.",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !stepID.MatchString(args[1]) {
				return fmt.Errorf("step id %q is not one step prints", args[1])
			}
			provider, records, err := flags.machines(args[0])
			if err != nil {
				return err
			}
			return runStepStop(cmd.Context(), provider, records, args[0], args[1], pid)
		},
	}
	cmd.Flags().StringVar(&pid, "pid", "", "provider process id (defaults to the recorded step pid)")
	flags.bind(cmd)
	return cmd
}

func newStepWatchCmd() *cobra.Command {
	var flags selection
	cmd := &cobra.Command{
		Use:   "watch",
		Short: "Follow many detached steps in one process via JSON lines on stdin and stdout",
		Long: `watch reads JSON line commands on stdin ({"op":"add","machine":"...","step":"...","pid":"...","offset":0}
and {"op":"remove","machine":"...","step":"..."}) and streams each run's output, exit, loss, and
errors as tagged JSON lines on stdout in a single process. Keep stdin open while watching; closing
stdin or canceling the process stops all local streams without killing remote commands.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, route, err := flags.router()
			if err != nil {
				return err
			}
			return runStepWatch(cmd.Context(), route, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	flags.bind(cmd)
	return cmd
}

type machineRoute func(machine string) (providers.Provider, providers.Records, error)

func (f *selection) machines(machine string) (providers.Provider, providers.Records, error) {
	_, route, err := f.router()
	if err != nil {
		return nil, providers.Records{}, err
	}
	return route(machine)
}

func (f *selection) router() (*config.Config, machineRoute, error) {
	explicit := f.provider != ""
	cfg, err := f.load()
	if err != nil {
		return nil, nil, err
	}
	records := func(kind string) providers.Records {
		return providers.Records{Dir: filepath.Join(string(cfg.State()), kind, "machines")}
	}
	opened := map[string]providers.Provider{}
	return cfg, func(machine string) (providers.Provider, providers.Records, error) {
		kind := f.provider
		for other := range cfg.Providers {
			if !explicit && other != kind && records(other).Has(machine) {
				kind = other
			}
		}
		if provider, ok := opened[kind]; ok {
			return provider, records(kind), nil
		}
		provider, err := openProvider(cfg, kind)
		if err != nil {
			return nil, providers.Records{}, err
		}
		opened[kind] = provider
		return provider, records(kind), nil
	}, nil
}

func runStep(ctx context.Context, provider providers.Provider, machine, id string, offset int, argv []string, stdin []byte, out, notes io.Writer) error {
	return runStepWithRecords(ctx, provider, providers.Records{}, machine, id, offset, argv, stdin, out, notes)
}

func runStepWithRecords(ctx context.Context, provider providers.Provider, records providers.Records, machine, id string, offset int, argv []string, stdin []byte, out, notes io.Writer) error {
	return runStepWithOptions(ctx, provider, records, machine, id, "", offset, 0, argv, stdin, out, notes)
}

func runStepWithOptions(ctx context.Context, provider providers.Provider, records providers.Records, machine, id, pid string, offset int, ttl time.Duration, argv []string, stdin []byte, out, notes io.Writer) error {
	if _, err := fmt.Fprintf(notes, "%s: step %s on %s\n", remote.Prefix, id, machine); err != nil {
		return err
	}
	if detacher, ok := provider.(providers.Detacher); ok {
		return runDetachedStep(ctx, provider, detacher, records, machine, id, pid, offset, ttl, argv, stdin, out)
	}
	if pid != "" {
		return errors.New("--pid requires a provider with detached commands")
	}
	if ttl > 0 {
		extender, ok := provider.(providers.Extender)
		if !ok {
			return errors.New("--ttl requires a provider that supports extending machine lifetime")
		}
		if _, err := extender.Extend(ctx, machine, ttl); err != nil {
			return err
		}
	}
	supervisor := provider.Traits().Supervisor
	launch, finish := stepSupervisor(supervisor)
	run := ""
	if argv != nil {
		run = stepRun(argv, stepAwake[supervisor], finish)
	}
	script, streamed := stepScript(launch, stepAwake[supervisor]), offset
	for {
		var got byteCount
		result, err := stream(ctx, provider, machine, []string{"sh", "-c", script, "step", id, strconv.Itoa(streamed), run}, bytes.NewReader(stdin), io.MultiWriter(out, &got))
		streamed += int(got)
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), stopStep(ctx, provider, records, machine, id, ""))
		}
		if err != nil {
			return err
		}
		size, code, ended, failed := stepEnd(result.Stderr)
		switch {
		case failed:
			return fmt.Errorf("step %s on %s: %s", id, machine, bytes.TrimSpace(result.Stderr))
		case ended && size == streamed && code != 0:
			return &CommandExit{code}
		case ended && size == streamed:
			return nil
		case ended && size < streamed:
			return fmt.Errorf("step %s on %s ended with %d bytes of output, fewer than the %d already read", id, machine, size, streamed)
		}
		slog.Warn("step connection dropped, reconnecting", "step", id, "machine", machine, "streamed", streamed, "exit", result.ExitCode, "stderr", string(bytes.TrimSpace(result.Stderr)))
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), stopStep(ctx, provider, records, machine, id, ""))
		case <-time.After(stepRedial):
		}
	}
}

func runStepDetach(ctx context.Context, provider providers.Provider, records providers.Records, machine, id string, ttl time.Duration, argv []string, stdin []byte, out io.Writer) error {
	detacher, ok := provider.(providers.Detacher)
	if !ok {
		return errors.New("step --detach requires a provider with detached commands")
	}
	started, err := startDetachedStep(ctx, provider, detacher, records, machine, id, ttl, argv, stdin)
	if err != nil {
		return err
	}
	return writeJSONLine(out, started)
}

func runStepStatus(ctx context.Context, provider providers.Provider, records providers.Records, machine, id, pid string, out io.Writer) error {
	detacher, ok := provider.(providers.Detacher)
	if !ok {
		return errors.New("step status requires a provider with detached commands")
	}
	resolved, err := resolveStepPID(records, machine, id, pid)
	if err != nil {
		return err
	}
	status, err := detacher.Status(ctx, machine, resolved)
	if err != nil {
		if errors.Is(err, providers.ErrNotFound) || errors.Is(err, providers.ErrDetachedLost) {
			return writeJSONLine(out, stepStatusOutput{
				Machine: machine,
				Step:    id,
				PID:     resolved,
				State:   providers.DetachedLost,
				Error:   err.Error(),
			})
		}
		return err
	}
	offset := status.Offset
	return writeJSONLine(out, stepStatusOutput{
		Machine:   machine,
		Step:      id,
		PID:       resolved,
		State:     status.State,
		ExitCode:  status.ExitCode,
		Signal:    status.Signal,
		OOMKilled: status.OOMKilled,
		Offset:    &offset,
	})
}

func runStepStop(ctx context.Context, provider providers.Provider, records providers.Records, machine, id, pid string) error {
	if detacher, ok := provider.(providers.Detacher); ok {
		resolved, err := resolveStepPID(records, machine, id, pid)
		if err != nil {
			return err
		}
		return detacher.Kill(ctx, machine, resolved)
	}
	if pid != "" {
		return errors.New("--pid requires a provider with detached commands")
	}
	return stopLegacyStep(ctx, provider, machine, id)
}

func runStepWatch(ctx context.Context, route machineRoute, in io.Reader, out io.Writer) error {
	watchCtx, watchCancel := context.WithCancel(ctx)
	defer watchCancel()
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	w := &stepWatcher{
		route:  route,
		enc:    enc,
		cancel: watchCancel,
		runs:   map[watchKey]*watchRun{},
	}

	type stdinLine struct {
		data []byte
		err  error
	}
	lines := make(chan stdinLine)
	go func() {
		defer close(lines)
		reader := bufio.NewReader(in)
		for {
			line, err := reader.ReadBytes('\n')
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				select {
				case lines <- stdinLine{data: bytes.Clone(trimmed)}:
				case <-watchCtx.Done():
					return
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					select {
					case lines <- stdinLine{err: err}:
					case <-watchCtx.Done():
					}
				}
				return
			}
		}
	}()

	var loopErr error
	for running := true; running; {
		select {
		case <-watchCtx.Done():
			running = false
		case msg, ok := <-lines:
			if !ok {
				running = false
				continue
			}
			if msg.err != nil {
				loopErr = msg.err
				running = false
				continue
			}
			if err := w.handleLine(watchCtx, msg.data); err != nil {
				loopErr = err
				running = false
			}
		}
	}
	watchCancel()
	w.stopAll()
	w.wg.Wait()

	w.mu.Lock()
	writeErr := w.writeErr
	w.mu.Unlock()
	if writeErr != nil {
		return writeErr
	}
	if loopErr != nil {
		return loopErr
	}
	return ctx.Err()
}

func (w *stepWatcher) handleLine(ctx context.Context, raw []byte) error {
	var req watchCommand
	if err := json.Unmarshal(raw, &req); err != nil {
		return w.emitError("", "", "", 0, fmt.Sprintf("decode watch command: %v", err))
	}
	switch req.Op {
	case "add":
		return w.add(ctx, req)
	case "remove":
		if req.Machine == "" || req.Step == "" {
			return w.emitError(req.Machine, req.Step, "", 0, "remove requires machine and step")
		}
		w.remove(watchKey{machine: req.Machine, step: req.Step})
		return nil
	default:
		return w.emitError(req.Machine, req.Step, req.PID, req.Offset, fmt.Sprintf("unknown watch op %q", req.Op))
	}
}

func (w *stepWatcher) add(ctx context.Context, req watchCommand) error {
	if req.Machine == "" {
		return w.emitError("", req.Step, req.PID, req.Offset, "add requires machine")
	}
	if !stepID.MatchString(req.Step) {
		return w.emitError(req.Machine, req.Step, req.PID, req.Offset, fmt.Sprintf("step id %q is not one step prints", req.Step))
	}
	if req.Offset < 0 {
		return w.emitError(req.Machine, req.Step, req.PID, req.Offset, fmt.Sprintf("offset %d must be 0 or more", req.Offset))
	}
	provider, records, err := w.route(req.Machine)
	if err != nil {
		return w.emitError(req.Machine, req.Step, req.PID, req.Offset, err.Error())
	}
	detacher, ok := provider.(providers.Detacher)
	if !ok {
		return w.emitError(req.Machine, req.Step, req.PID, req.Offset, "step watch requires a provider with detached commands")
	}
	pid, err := resolveStepPID(records, req.Machine, req.Step, req.PID)
	if err != nil {
		return w.emitError(req.Machine, req.Step, req.PID, req.Offset, err.Error())
	}
	key := watchKey{machine: req.Machine, step: req.Step}
	w.mu.Lock()
	if prev := w.runs[key]; prev != nil {
		prev.cancel()
	}
	runCtx, runCancel := context.WithCancel(ctx)
	entry := &watchRun{
		key:      key,
		detacher: detacher,
		pid:      pid,
		offset:   req.Offset,
		cancel:   runCancel,
	}
	w.runs[key] = entry
	w.mu.Unlock()
	w.wg.Go(func() { w.follow(runCtx, entry) })
	return nil
}

func (w *stepWatcher) remove(key watchKey) {
	w.mu.Lock()
	prev := w.runs[key]
	delete(w.runs, key)
	w.mu.Unlock()
	if prev != nil {
		prev.cancel()
	}
}

func (w *stepWatcher) stopAll() {
	w.mu.Lock()
	for key, entry := range w.runs {
		delete(w.runs, key)
		entry.cancel()
	}
	w.mu.Unlock()
}

func (w *stepWatcher) follow(ctx context.Context, entry *watchRun) {
	defer entry.cancel()
	exit, err := entry.detacher.Follow(ctx, entry.key.machine, entry.pid, entry.offset, func(chunk providers.DetachedChunk) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.runs[entry.key] != entry {
			return errWatchStopped
		}
		entry.offset = chunk.Offset
		return w.emitLocked(watchEvent{
			Type:    "output",
			Machine: entry.key.machine,
			Step:    entry.key.step,
			PID:     entry.pid,
			Data:    chunk.Data,
			Offset:  chunk.Offset,
		})
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.runs[entry.key] != entry {
		return
	}
	delete(w.runs, entry.key)
	if err == nil {
		_ = w.emitLocked(watchEvent{
			Type:     "exit",
			Machine:  entry.key.machine,
			Step:     entry.key.step,
			PID:      entry.pid,
			Offset:   max(entry.offset, exit.Offset),
			ExitCode: exit.ExitCode,
			Signal:   exit.Signal,
		})
		return
	}
	if ctx.Err() != nil {
		return
	}
	kind := "error"
	if errors.Is(err, providers.ErrNotFound) || errors.Is(err, providers.ErrDetachedLost) {
		kind = "lost"
	}
	_ = w.emitLocked(watchEvent{
		Type:    kind,
		Machine: entry.key.machine,
		Step:    entry.key.step,
		PID:     entry.pid,
		Offset:  entry.offset,
		Error:   err.Error(),
	})
}

func (w *stepWatcher) emitError(machine, step, pid string, offset int, msg string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.emitLocked(watchEvent{
		Type:    "error",
		Machine: machine,
		Step:    step,
		PID:     pid,
		Offset:  offset,
		Error:   msg,
	})
}

func (w *stepWatcher) emitLocked(event watchEvent) error {
	if w.writeErr != nil {
		return w.writeErr
	}
	if err := w.enc.Encode(event); err != nil {
		w.writeErr = err
		w.cancel()
		return err
	}
	return nil
}

func startDetachedStep(ctx context.Context, provider providers.Provider, detacher providers.Detacher, records providers.Records, machine, id string, ttl time.Duration, argv []string, stdin []byte) (stepStarted, error) {
	pid, found, err := records.Step(machine, id)
	if err != nil {
		return stepStarted{}, err
	}
	if found {
		return stepStarted{Machine: machine, Step: id, PID: pid, Offset: 0}, nil
	}
	if argv == nil {
		return stepStarted{}, fmt.Errorf("step %s on %s: %s: no step %s started on this machine", id, machine, remote.Prefix, id)
	}
	var deadline time.Time
	if ttl > 0 {
		extender, ok := provider.(providers.Extender)
		if !ok {
			return stepStarted{}, errors.New("--ttl requires a provider that supports extending machine lifetime")
		}
		deadline, err = extender.Extend(ctx, machine, ttl)
		if err != nil {
			return stepStarted{}, err
		}
	} else if extender, ok := provider.(providers.Extender); ok {
		extendBy := defaultStepExtend
		if sized, ok := provider.(interface{ TTL() time.Duration }); ok && sized.TTL() > 0 {
			extendBy = sized.TTL()
		}
		deadline, err = extender.Extend(ctx, machine, extendBy)
		if err != nil {
			return stepStarted{}, err
		}
	}
	pid, err = detacher.Detach(ctx, machine, []string{"sh", "-c", stepDetachScript, "step", id, stepDetachRun(argv)}, bytes.NewReader(stdin))
	if err != nil {
		return stepStarted{}, err
	}
	if err := records.SaveStep(machine, id, pid); err != nil {
		return stepStarted{}, err
	}
	return stepStarted{
		Machine:  machine,
		Step:     id,
		PID:      pid,
		Offset:   0,
		Deadline: deadline,
	}, nil
}

func runDetachedStep(ctx context.Context, provider providers.Provider, detacher providers.Detacher, records providers.Records, machine, id, pid string, offset int, ttl time.Duration, argv []string, stdin []byte, out io.Writer) error {
	if pid == "" {
		started, err := startDetachedStep(ctx, provider, detacher, records, machine, id, ttl, argv, stdin)
		if err != nil {
			return err
		}
		pid = started.PID
	}
	code, err := detacher.Attach(ctx, machine, pid, offset, out)
	if ctx.Err() != nil {
		return errors.Join(ctx.Err(), stopStep(ctx, provider, records, machine, id, pid))
	}
	if err != nil {
		return err
	}
	if code != 0 {
		return &CommandExit{code}
	}
	return nil
}

func resolveStepPID(records providers.Records, machine, id, pid string) (string, error) {
	if pid != "" {
		return pid, nil
	}
	saved, found, err := records.Step(machine, id)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("step %s on %s: %s: no step %s started on this machine", id, machine, remote.Prefix, id)
	}
	return saved, nil
}

func writeJSONLine(out io.Writer, value any) error {
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	return enc.Encode(value)
}

func stream(ctx context.Context, provider providers.Provider, machine string, cmd []string, stdin io.Reader, out io.Writer) (providers.Result, error) {
	if streamer, ok := provider.(providers.Streamer); ok {
		return streamer.Stream(ctx, machine, cmd, stdin, out)
	}
	result, err := provider.Exec(ctx, machine, cmd, stdin)
	if err != nil {
		return result, err
	}
	_, err = out.Write(result.Stdout)
	return result, err
}

type byteCount int

func (c *byteCount) Write(p []byte) (int, error) {
	*c += byteCount(len(p))
	return len(p), nil
}

func stepEnd(stderr []byte) (size, code int, ended, failed bool) {
	for line := range strings.Lines(string(stderr)) {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), stepTrailer+" ")
		if !ok {
			continue
		}
		if _, err := fmt.Sscanf(rest, "failed %d", &code); err == nil {
			return 0, code, false, true
		}
		if _, err := fmt.Sscanf(rest, "ended %d %d", &size, &code); err == nil {
			return size, code, true, false
		}
	}
	return 0, 0, false, false
}

func stopStep(ctx context.Context, provider providers.Provider, records providers.Records, machine, id, pid string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stepStop)
	defer cancel()
	if detacher, ok := provider.(providers.Detacher); ok {
		if pid == "" {
			var found bool
			var err error
			pid, found, err = records.Step(machine, id)
			if err != nil || !found {
				return err
			}
		}
		return detacher.Kill(ctx, machine, pid)
	}
	return stopLegacyStep(ctx, provider, machine, id)
}

func stopLegacyStep(ctx context.Context, provider providers.Provider, machine, id string) error {
	script := `step=$1 dir="` + remote.StateDir + `/steps/$1"; test -e "$dir/exit" || kill -s TERM -- "-$(cat "$dir/pid")"`
	if awake := stepAwake[provider.Traits().Supervisor]; awake != "" {
		script = awake + "\n" + script + "\n" + stepRelease
	}
	_, err := provider.Exec(ctx, machine, []string{"sh", "-c", script, "stop", id}, nil)
	return err
}

func stepSupervisor(supervisor providers.Supervisor) (launch, finish string) {
	switch supervisor {
	case providers.SupervisorSpriteEnv:
		return `sprite-env services create "cc-remote-step-$1" --cmd "$dir/run" --dir "$PWD" --duration 1ms --no-stream >&2`,
			`exec sprite-env services delete "cc-remote-step-${dir##*/}" > /dev/null 9>&-`
	case providers.SupervisorSetsid:
		return `nohup setsid "$dir/run" > /dev/null 2>&1 < /dev/null &`, ""
	case providers.SupervisorSystemd:
		return `mkdir -p "$HOME/.config/systemd/user" && printf '[Unit]\nDescription=cc-remote step %s\n[Service]\nType=simple\nWorkingDirectory=%s\nExecStart=%s/run\n[Install]\nWantedBy=default.target\n' "$1" "$PWD" "$dir" > "$HOME/.config/systemd/user/cc-remote-step-$1.service" && systemctl --user daemon-reload && systemctl --user enable --now "cc-remote-step-$1.service" >&2`,
			`systemctl --user disable "cc-remote-step-${dir##*/}.service" > /dev/null 2>&1 9>&-; rm -f "$HOME/.config/systemd/user/cc-remote-step-${dir##*/}.service"; systemctl --user daemon-reload > /dev/null 2>&1 9>&-`
	}
	panic("unknown step supervisor " + string(supervisor))
}

func stepScript(launch, awake string) string {
	held := []string{}
	if awake != "" {
		held = []string{
			"  " + awake,
			"  tries=0",
			"  until " + stepHold + "; do",
			"    tries=$((tries + 1))",
			`    test "$tries" -lt 3 || { rm -rf "$dir"; echo "` + remote.Prefix + `: step $1 could not hold the machine awake, so its command never started" >&2; exit 1; }`,
			"    sleep 2",
			"  done",
		}
	}
	return remote.Script(slices.Concat(
		[]string{
			`step=$1 dir="` + remote.StateDir + `/steps/$1" memory="` + stepMemory + `/steps/$1" offset=$2`,
			`trap 'code=$?; test -n "${framed-}" || echo "` + stepTrailer + ` failed $code" >&2' EXIT`,
			`mkdir -p "${dir%/*}"`,
			`if test -n "$3" && mkdir -m 700 "$dir" 2> /dev/null; then`,
		},
		held,
		[]string{
			`  (umask 077 && mkdir -p "${memory%/*}" && cat > "$memory.part" && mv "$memory.part" "$memory")`,
			`  export -p > "$dir/env"`,
			`  printf '%s\n' "$3" > "$dir/run"`,
			`  chmod 700 "$dir/run"`,
			`  : > "$dir/output"`,
			"  " + launch,
			"fi",
			`test -d "$dir" || { echo "` + remote.Prefix + `: no step $1 started on this machine" >&2; exit 1; }`,
			`until test -e "$dir/pid"; do sleep 0.1; done`,
			`if test -e "$dir/exit"; then tail -c "+$((offset + 1))" "$dir/output"; else tail -c "+$((offset + 1))" -f --pid="$(cat "$dir/pid")" "$dir/output"; fi`,
			`flock "$dir/lock" true`,
			`test -e "$dir/exit" || { echo "` + remote.Prefix + `: step $1 stopped before its command recorded an exit status: it was stopped, or the machine suspended mid-step, which stops every service and the command with it; run the step again" >&2; exit 1; }`,
			"framed=1",
			`echo "` + stepTrailer + ` ended $(wc -c < "$dir/output") $(cat "$dir/exit")" >&2`,
		},
	)...)
}

func stepRun(argv []string, awake, finish string) string {
	lines := []string{
		"#!/bin/sh",
		`dir=${0%/*}`,
		`step=${dir##*/}`,
		`memory="` + stepMemory + `/steps/$step"`,
		`exec 9> "$dir/lock"`,
		"flock 9",
		`if ! test -e "$dir/pid"; then`,
		`  echo $$ > "$dir/pid"`,
	}
	if awake != "" {
		lines = append(lines,
			"  "+awake,
			`  trap 'kill "$renew" 2> /dev/null; `+stepRelease+`' EXIT`,
			`  trap 'exit 143' HUP INT TERM`,
			`  (while sleep `+stepRenew+`; do until `+stepHold+`; do sleep `+stepRetry+`; done; done) > /dev/null 2>&1 8<&- 9>&- &`,
			"  renew=$!",
		)
	}
	lines = append(lines,
		`  exec 8< "$memory"`,
		`  rm -f "$memory"`,
		`  (. "$dir/env" && { test ! -r `+orca.KeysFile+` || . `+orca.KeysFile+`; } && exec `+remote.QuoteAll(argv)+`) <&8 > "$dir/output" 2>&1 8<&- 9>&-`,
		`  echo $? > "$dir/exit"`,
	)
	if awake != "" {
		lines = append(lines, `  kill "$renew"`, "  "+stepRelease, "  trap - EXIT HUP INT TERM")
	}
	return strings.Join(append(lines, "fi", finish), "\n")
}

func stepDetachRun(argv []string) string {
	return strings.Join([]string{
		"#!/bin/sh",
		`dir=${0%/*}`,
		`step=${dir##*/}`,
		`memory="` + stepMemory + `/steps/$step"`,
		`exec 9> "$dir/lock"`,
		"flock 9",
		`if ! test -e "$dir/pid"; then`,
		`  echo $$ > "$dir/pid"`,
		`  exec 8< "$memory"`,
		`  rm -f "$memory"`,
		`  code=0`,
		`  (. "$dir/env" && { test ! -r ` + orca.KeysFile + ` || . ` + orca.KeysFile + `; } && exec ` + remote.QuoteAll(argv) + `) <&8 2>&1 8<&- 9>&- || code=$?`,
		`  echo "$code" > "$dir/exit"`,
		`  exit "$code"`,
		"fi",
	}, "\n")
}
