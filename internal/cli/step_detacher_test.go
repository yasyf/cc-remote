package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yasyf/cc-remote/internal/providers"
)

type fakeDetacherProvider struct {
	providers.Provider
	mu       sync.Mutex
	ttl      time.Duration
	events   []string
	nextPID  int
	procs    map[string]*fakeDetachedProc
	attachCh chan struct{}
	killed   []string
	execs    int
}

var _ providers.Detacher = (*fakeDetacherProvider)(nil)

type fakeDetachedProc struct {
	cmd    []string
	stdin  []byte
	output []byte
	code   int
	block  bool
}

func (f *fakeDetacherProvider) Traits() providers.Traits {
	return providers.Traits{TailnetMode: providers.TailnetKernel, Supervisor: providers.SupervisorSystemd}
}

func (f *fakeDetacherProvider) TTL() time.Duration { return f.ttl }

func (f *fakeDetacherProvider) Exec(context.Context, string, []string, io.Reader) (providers.Result, error) {
	f.mu.Lock()
	f.execs++
	f.mu.Unlock()
	return providers.Result{}, nil
}

func (f *fakeDetacherProvider) Extend(_ context.Context, id string, by time.Duration) (time.Time, error) {
	f.mu.Lock()
	f.events = append(f.events, "extend:"+id+":"+by.String())
	f.mu.Unlock()
	return time.Now().Add(by), nil
}

func (f *fakeDetacherProvider) Detach(_ context.Context, id string, cmd []string, stdin io.Reader) (string, error) {
	var in []byte
	if stdin != nil {
		var err error
		if in, err = io.ReadAll(stdin); err != nil {
			return "", err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextPID++
	pid := strconv.Itoa(100 + f.nextPID)
	f.events = append(f.events, "detach:"+id+":"+pid)
	if f.procs == nil {
		f.procs = map[string]*fakeDetachedProc{}
	}
	p := f.procs[pid]
	if p == nil {
		p = &fakeDetachedProc{output: append([]byte("out:"), in...)}
		f.procs[pid] = p
	}
	p.cmd = slices.Clone(cmd)
	p.stdin = in
	return pid, nil
}

func (f *fakeDetacherProvider) Attach(ctx context.Context, id, pid string, offset int, stdout io.Writer) (int, error) {
	f.mu.Lock()
	f.events = append(f.events, "attach:"+id+":"+pid+":"+strconv.Itoa(offset))
	p := f.procs[pid]
	ch := f.attachCh
	f.mu.Unlock()
	if p == nil {
		return 0, errors.New("unknown pid " + pid)
	}
	if p.block {
		if ch != nil {
			close(ch)
		}
		<-ctx.Done()
		return 0, ctx.Err()
	}
	if offset < len(p.output) {
		if _, err := stdout.Write(p.output[offset:]); err != nil {
			return 0, err
		}
	}
	return p.code, nil
}

func (f *fakeDetacherProvider) Follow(ctx context.Context, id, pid string, offset int, onChunk func(providers.DetachedChunk) error) (providers.DetachedExit, error) {
	f.mu.Lock()
	f.events = append(f.events, "follow:"+id+":"+pid+":"+strconv.Itoa(offset))
	p := f.procs[pid]
	ch := f.attachCh
	f.mu.Unlock()
	if p == nil {
		return providers.DetachedExit{}, providers.ErrNotFound
	}
	if p.block {
		if ch != nil {
			close(ch)
		}
		<-ctx.Done()
		return providers.DetachedExit{}, ctx.Err()
	}
	if offset < len(p.output) && onChunk != nil {
		if err := onChunk(providers.DetachedChunk{Data: string(p.output[offset:]), Offset: len(p.output)}); err != nil {
			return providers.DetachedExit{}, err
		}
	}
	code := p.code
	return providers.DetachedExit{ExitCode: &code, Offset: max(offset, len(p.output))}, nil
}

func (f *fakeDetacherProvider) Status(_ context.Context, id, pid string) (providers.DetachedStatus, error) {
	f.mu.Lock()
	f.events = append(f.events, "status:"+id+":"+pid)
	p := f.procs[pid]
	f.mu.Unlock()
	if p == nil {
		return providers.DetachedStatus{}, providers.ErrNotFound
	}
	if p.block {
		return providers.DetachedStatus{State: providers.DetachedRunning, Offset: len(p.output)}, nil
	}
	code := p.code
	return providers.DetachedStatus{State: providers.DetachedExited, ExitCode: &code, Offset: len(p.output)}, nil
}

func (f *fakeDetacherProvider) Kill(_ context.Context, id, pid string) error {
	f.mu.Lock()
	f.events = append(f.events, "kill:"+id+":"+pid)
	f.killed = append(f.killed, id+":"+pid)
	f.mu.Unlock()
	return nil
}

func TestStepWithDetacherLaunchesAttachesFromOffsetAndKills(t *testing.T) {
	records := providers.Records{Dir: filepath.Join(t.TempDir(), "machines")}
	p := &fakeDetacherProvider{
		ttl: 6 * time.Hour,
		procs: map[string]*fakeDetachedProc{
			"101": {output: []byte("hello world\n"), code: 3},
		},
	}

	var out, notes bytes.Buffer
	err := runStepWithRecords(t.Context(), p, records, "box-1", "s1", 0, []string{"echo", "hi"}, []byte("payload"), &out, &notes)
	var exited *CommandExit
	if !errors.As(err, &exited) || exited.Code != 3 {
		t.Fatalf("runStepWithRecords = %v, want exit 3", err)
	}
	if got := out.String(); got != "hello world\n" {
		t.Errorf("stdout = %q, want %q", got, "hello world\n")
	}
	if !strings.Contains(notes.String(), "step s1 on box-1") {
		t.Errorf("notes = %q, want banner", notes.String())
	}
	pid, found, err := records.Step("box-1", "s1")
	if err != nil || !found || pid != "101" {
		t.Fatalf("records.Step = (%q, %v, %v), want (101, true, nil)", pid, found, err)
	}
	if !bytes.Equal(p.procs["101"].stdin, []byte("payload")) {
		t.Errorf("detach stdin = %q, want payload", p.procs["101"].stdin)
	}
	if len(p.procs["101"].cmd) < 6 || !strings.Contains(p.procs["101"].cmd[5], `exec echo hi`) {
		t.Errorf("detach cmd = %q, want quoted argv inside $dir/run", p.procs["101"].cmd)
	}
	wantEvents := make([]string, 0, 4)
	wantEvents = append(wantEvents, "extend:box-1:6h0m0s", "detach:box-1:101", "attach:box-1:101:0")
	if !slices.Equal(p.events, wantEvents) {
		t.Errorf("events = %v, want %v", p.events, wantEvents)
	}

	var reattached bytes.Buffer
	err = runStepWithRecords(t.Context(), p, records, "box-1", "s1", 6, nil, nil, &reattached, io.Discard)
	if !errors.As(err, &exited) || exited.Code != 3 {
		t.Fatalf("reattach = %v, want exit 3", err)
	}
	if got := reattached.String(); got != "world\n" {
		t.Errorf("reattached stdout = %q, want %q", got, "world\n")
	}
	wantEvents = append(wantEvents, "attach:box-1:101:6")
	if !slices.Equal(p.events, wantEvents) {
		t.Errorf("events after attach = %v, want %v", p.events, wantEvents)
	}

	if err := runStepWithRecords(t.Context(), p, records, "box-1", "missing", 0, nil, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "no step missing started on this machine") {
		t.Errorf("missing step attach = %v, want missing step error", err)
	}

	p.procs["102"] = &fakeDetachedProc{block: true}
	p.attachCh = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runStepWithRecords(ctx, p, records, "box-1", "s2", 0, []string{"sleep", "60"}, nil, io.Discard, io.Discard)
	}()
	<-p.attachCh
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled step = %v, want context.Canceled", err)
	}
	if !slices.Equal(p.killed, []string{"box-1:102"}) {
		t.Errorf("killed = %v, want [box-1:102]", p.killed)
	}
	if p.execs != 0 {
		t.Errorf("execs = %d, want 0 (detacher path never shells out via Exec)", p.execs)
	}
}

func TestSystemdStepSupervisorProducesValidShellScripts(t *testing.T) {
	if stepAwake[providers.SupervisorSystemd] != "" {
		t.Errorf("stepAwake[systemd] = %q, want empty", stepAwake[providers.SupervisorSystemd])
	}
	launch, finish := stepSupervisor(providers.SupervisorSystemd)
	for _, want := range []string{"cc-remote-step-$1.service", "systemctl --user daemon-reload", "systemctl --user enable --now"} {
		if !strings.Contains(launch, want) {
			t.Errorf("systemd launch lacks %q:\n%s", want, launch)
		}
	}
	if !strings.Contains(finish, "systemctl --user disable") {
		t.Errorf("systemd finish lacks disable:\n%s", finish)
	}
	for name, script := range map[string]string{
		"stepScript":    stepScript(launch, stepAwake[providers.SupervisorSystemd]),
		"stepRun":       stepRun([]string{"echo", "ok"}, stepAwake[providers.SupervisorSystemd], finish),
		"detachScript":  stepDetachScript,
		"stepDetachRun": stepDetachRun([]string{"echo", "ok"}),
	} {
		if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("sh -n %s: %v: %s", name, err, out)
		}
	}
}
