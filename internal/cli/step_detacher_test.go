package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/providertest"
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
	statusFn func(ctx context.Context, id, pid string) (providers.DetachedStatus, error)
	followFn func(ctx context.Context, id, pid string, offset int, onChunk func(providers.DetachedChunk) error) (providers.DetachedExit, error)
}

var _ providers.Detacher = (*fakeDetacherProvider)(nil)

type fakeDetacherOnly struct {
	providers.Provider
	detacher providers.Detacher
}

func (d fakeDetacherOnly) Detach(ctx context.Context, id string, cmd []string, stdin io.Reader) (string, error) {
	return d.detacher.Detach(ctx, id, cmd, stdin)
}

func (d fakeDetacherOnly) Attach(ctx context.Context, id, pid string, offset int, stdout io.Writer) (int, error) {
	return d.detacher.Attach(ctx, id, pid, offset, stdout)
}

func (d fakeDetacherOnly) Follow(ctx context.Context, id, pid string, offset int, onChunk func(providers.DetachedChunk) error) (providers.DetachedExit, error) {
	return d.detacher.Follow(ctx, id, pid, offset, onChunk)
}

func (d fakeDetacherOnly) Status(ctx context.Context, id, pid string) (providers.DetachedStatus, error) {
	return d.detacher.Status(ctx, id, pid)
}

func (d fakeDetacherOnly) Kill(ctx context.Context, id, pid string) error {
	return d.detacher.Kill(ctx, id, pid)
}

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
	fn := f.followFn
	p := f.procs[pid]
	ch := f.attachCh
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, id, pid, offset, onChunk)
	}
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

func (f *fakeDetacherProvider) Status(ctx context.Context, id, pid string) (providers.DetachedStatus, error) {
	f.mu.Lock()
	f.events = append(f.events, "status:"+id+":"+pid)
	fn := f.statusFn
	p := f.procs[pid]
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, id, pid)
	}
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

type watchHarness struct {
	t          *testing.T
	inW        *io.PipeWriter
	outW       *io.PipeWriter
	events     chan watchEvent
	done       chan error
	readerDone chan struct{}
	stopOnce   sync.Once
	watchErr   error
}

func startWatchHarness(t *testing.T, provider providers.Provider, records providers.Records) *watchHarness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	h := &watchHarness{
		t:          t,
		inW:        inW,
		outW:       outW,
		events:     make(chan watchEvent, 64),
		done:       make(chan error, 1),
		readerDone: make(chan struct{}),
	}
	go func() {
		h.done <- runStepWatch(t.Context(), fixedRoute(provider, records), inR, outW)
	}()
	go func() {
		defer close(h.readerDone)
		defer close(h.events)
		reader := bufio.NewReader(outR)
		for {
			line, err := reader.ReadBytes('\n')
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var ev watchEvent
				if decErr := json.Unmarshal(trimmed, &ev); decErr != nil {
					t.Errorf("decode watch event %q: %v", trimmed, decErr)
					return
				}
				h.events <- ev
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = h.stop()
	})
	return h
}

func (h *watchHarness) send(line string) {
	h.t.Helper()
	if _, err := io.WriteString(h.inW, line+"\n"); err != nil {
		h.t.Fatalf("write stdin %q: %v", line, err)
	}
}

func (h *watchHarness) next() watchEvent {
	h.t.Helper()
	select {
	case ev, ok := <-h.events:
		if !ok {
			h.t.Fatal("watch stdout closed before expected event")
		}
		return ev
	case <-time.After(5 * time.Second):
		h.t.Fatal("timed out waiting for watch event")
		return watchEvent{}
	}
}

func (h *watchHarness) stop() error {
	h.stopOnce.Do(func() {
		_ = h.inW.Close()
		h.watchErr = <-h.done
		_ = h.outW.Close()
		<-h.readerDone
	})
	return h.watchErr
}

func TestStepDetachSetsTTLRecordsStepAndIsIdempotent(t *testing.T) {
	records := providers.Records{Dir: filepath.Join(t.TempDir(), "machines")}
	p := &fakeDetacherProvider{
		ttl: 8 * time.Hour,
		procs: map[string]*fakeDetachedProc{
			"101": {output: []byte("ignored")},
		},
	}

	var out bytes.Buffer
	if err := runStepDetach(t.Context(), p, records, "box-1", "s1", 24*time.Hour, []string{"claude", "-p", "hi"}, []byte("prompt"), &out); err != nil {
		t.Fatalf("runStepDetach = %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("detach stdout lines = %d, want 1: %q", len(lines), out.String())
	}
	var started stepStarted
	if err := json.Unmarshal([]byte(lines[0]), &started); err != nil {
		t.Fatalf("unmarshal detach output %q: %v", lines[0], err)
	}
	if started.Machine != "box-1" || started.Step != "s1" || started.PID != "101" || started.Offset != 0 || started.Deadline.IsZero() {
		t.Fatalf("started = %+v, want machine=box-1 step=s1 pid=101 offset=0 non-zero deadline", started)
	}
	if !bytes.Equal(p.procs["101"].stdin, []byte("prompt")) {
		t.Errorf("stdin = %q, want prompt", p.procs["101"].stdin)
	}
	if len(p.procs["101"].cmd) < 6 || !strings.Contains(p.procs["101"].cmd[2], "exec 2>&1") || !strings.Contains(p.procs["101"].cmd[5], "exec claude -p hi") {
		t.Errorf("cmd = %q, want exec 2>&1 and quoted argv", p.procs["101"].cmd)
	}
	if want := []string{"extend:box-1:24h0m0s", "detach:box-1:101"}; !slices.Equal(p.events, want) {
		t.Errorf("events = %v, want %v", p.events, want)
	}

	var second bytes.Buffer
	if err := runStepDetach(t.Context(), p, records, "box-1", "s1", 24*time.Hour, []string{"claude", "-p", "hi"}, nil, &second); err != nil {
		t.Fatalf("second runStepDetach = %v", err)
	}
	if strings.Contains(second.String(), `"deadline"`) {
		t.Errorf("idempotent detach included deadline: %s", second.String())
	}
	var again stepStarted
	if err := json.Unmarshal(second.Bytes(), &again); err != nil {
		t.Fatal(err)
	}
	if again.Machine != "box-1" || again.Step != "s1" || again.PID != "101" || again.Offset != 0 {
		t.Errorf("again = %+v, want reused pid 101", again)
	}
	if want := []string{"extend:box-1:24h0m0s", "detach:box-1:101"}; !slices.Equal(p.events, want) {
		t.Errorf("idempotent detach triggered extra calls: %v", p.events)
	}

	if err := runStepDetach(t.Context(), &providertest.Fake{}, records, "box-1", "s2", 0, []string{"echo", "hi"}, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "detached commands") {
		t.Errorf("runStepDetach on non-detacher = %v, want refusal", err)
	}
	noExt := fakeDetacherOnly{Provider: &providertest.Fake{}, detacher: p}
	if err := runStepDetach(t.Context(), noExt, records, "box-1", "s3", time.Hour, []string{"echo", "hi"}, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "--ttl") {
		t.Errorf("runStepDetach --ttl on non-extender = %v, want refusal", err)
	}
}

func TestStepStatusAndStop(t *testing.T) {
	records := providers.Records{Dir: filepath.Join(t.TempDir(), "machines")}
	if err := records.SaveStep("box-1", "s-run", "101"); err != nil {
		t.Fatal(err)
	}
	if err := records.SaveStep("box-1", "s-ok", "102"); err != nil {
		t.Fatal(err)
	}
	if err := records.SaveStep("box-1", "s-oom", "103"); err != nil {
		t.Fatal(err)
	}
	if err := records.SaveStep("box-1", "s-lost", "104"); err != nil {
		t.Fatal(err)
	}
	if err := records.SaveStep("box-1", "s-gone", "105"); err != nil {
		t.Fatal(err)
	}
	if err := records.SaveStep("box-1", "s-archived", "106"); err != nil {
		t.Fatal(err)
	}
	if err := records.SaveStep("box-1", "s-err", "107"); err != nil {
		t.Fatal(err)
	}

	zero := 0
	p := &fakeDetacherProvider{
		statusFn: func(_ context.Context, _, pid string) (providers.DetachedStatus, error) {
			switch pid {
			case "101":
				return providers.DetachedStatus{State: providers.DetachedRunning, Offset: 0}, nil
			case "102":
				return providers.DetachedStatus{State: providers.DetachedExited, ExitCode: &zero, Offset: 42}, nil
			case "103":
				return providers.DetachedStatus{State: providers.DetachedExited, Signal: "SIGKILL", OOMKilled: true, Offset: 9}, nil
			case "104":
				return providers.DetachedStatus{State: providers.DetachedLost, Offset: 5}, nil
			case "105":
				return providers.DetachedStatus{}, providers.ErrNotFound
			case "106":
				return providers.DetachedStatus{}, providers.ErrDetachedLost
			default:
				return providers.DetachedStatus{}, errors.New("boom 500")
			}
		},
	}

	check := func(step, pid string) (string, stepStatusOutput) {
		t.Helper()
		var out bytes.Buffer
		if err := runStepStatus(t.Context(), p, records, "box-1", step, pid, &out); err != nil {
			t.Fatalf("runStepStatus(%s, %s) = %v", step, pid, err)
		}
		var got stepStatusOutput
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal status %q: %v", out.String(), err)
		}
		return out.String(), got
	}

	raw, got := check("s-run", "")
	if got.State != providers.DetachedRunning || got.ExitCode != nil || got.Offset == nil || *got.Offset != 0 || strings.Contains(raw, `"exitCode"`) {
		t.Errorf("running status = %+v (%s)", got, raw)
	}
	raw, got = check("s-ok", "")
	if got.State != providers.DetachedExited || got.ExitCode == nil || *got.ExitCode != 0 || got.Offset == nil || *got.Offset != 42 || !strings.Contains(raw, `"exitCode":0`) {
		t.Errorf("exited 0 status = %+v (%s)", got, raw)
	}
	raw, got = check("s-oom", "")
	if got.State != providers.DetachedExited || got.ExitCode != nil || got.Signal != "SIGKILL" || !got.OOMKilled || strings.Contains(raw, `"exitCode"`) {
		t.Errorf("signaled status = %+v (%s)", got, raw)
	}
	_, got = check("s-lost", "")
	if got.State != providers.DetachedLost || got.Offset == nil || *got.Offset != 5 {
		t.Errorf("lost status = %+v", got)
	}
	raw, got = check("s-gone", "")
	if got.State != providers.DetachedLost || got.Offset != nil || got.Error == "" || strings.Contains(raw, `"offset"`) {
		t.Errorf("not-found status = %+v (%s)", got, raw)
	}
	_, got = check("s-archived", "")
	if got.State != providers.DetachedLost || got.Error == "" {
		t.Errorf("archived status = %+v", got)
	}
	_, got = check("unrecorded", "102")
	if got.State != providers.DetachedExited || got.PID != "102" || got.ExitCode == nil || *got.ExitCode != 0 {
		t.Errorf("explicit pid status = %+v", got)
	}

	var errOut bytes.Buffer
	if err := runStepStatus(t.Context(), p, records, "box-1", "s-err", "", &errOut); err == nil || !strings.Contains(err.Error(), "boom 500") || errOut.Len() != 0 {
		t.Errorf("transient error status = %v, out %q; want error and empty stdout", err, errOut.String())
	}
	if err := runStepStatus(t.Context(), p, records, "box-1", "missing", "", io.Discard); err == nil || !strings.Contains(err.Error(), "no step missing started") {
		t.Errorf("missing step status = %v, want missing step error", err)
	}
	if err := runStepStatus(t.Context(), &providertest.Fake{}, records, "box-1", "s-run", "", io.Discard); err == nil || !strings.Contains(err.Error(), "detached commands") {
		t.Errorf("non-detacher status = %v, want refusal", err)
	}

	if err := runStepStop(t.Context(), p, records, "box-1", "s-run", ""); err != nil {
		t.Fatalf("runStepStop = %v", err)
	}
	if err := runStepStop(t.Context(), p, records, "box-1", "unrecorded", "999"); err != nil {
		t.Fatalf("runStepStop(--pid) = %v", err)
	}
	if !slices.Equal(p.killed, []string{"box-1:101", "box-1:999"}) {
		t.Errorf("killed = %v, want [box-1:101 box-1:999]", p.killed)
	}
	if pid, found, err := records.Step("box-1", "s-run"); err != nil || !found || pid != "101" {
		t.Errorf("record after stop = (%q, %t, %v), want preserved", pid, found, err)
	}
	if err := runStepStop(t.Context(), p, records, "box-1", "missing", ""); err == nil || !strings.Contains(err.Error(), "no step missing started") {
		t.Errorf("missing step stop = %v, want missing step error", err)
	}
}

func TestStepWatchMultiplexesRunsReattachesAtOffsetAndHandlesAddRemoveAndLoss(t *testing.T) {
	records := providers.Records{Dir: filepath.Join(t.TempDir(), "machines")}
	for _, entry := range [][3]string{
		{"box-1", "s1", "101"},
		{"box-1", "s3", "303"},
		{"box-dead", "s4", "404"},
		{"box-arch", "s5", "505"},
		{"box-1", "s6", "606"},
		{"box-1", "s7", "707"},
	} {
		if err := records.SaveStep(entry[0], entry[1], entry[2]); err != nil {
			t.Fatal(err)
		}
	}

	releaseA := make(chan struct{})
	releaseB := make(chan struct{})
	canceledC := make(chan struct{})
	canceledF1 := make(chan struct{})
	canceledG := make(chan struct{})

	var offsetMu sync.Mutex
	seenOffsets := map[string][]int{}
	recordOffset := func(key string, off int) {
		offsetMu.Lock()
		seenOffsets[key] = append(seenOffsets[key], off)
		offsetMu.Unlock()
	}

	p := &fakeDetacherProvider{
		followFn: func(ctx context.Context, id, pid string, offset int, onChunk func(providers.DetachedChunk) error) (providers.DetachedExit, error) {
			recordOffset(id+":"+pid, offset)
			switch pid {
			case "101":
				if err := onChunk(providers.DetachedChunk{Data: "a1\n", Offset: 3}); err != nil {
					return providers.DetachedExit{}, err
				}
				select {
				case <-releaseA:
				case <-ctx.Done():
					return providers.DetachedExit{}, ctx.Err()
				}
				if err := onChunk(providers.DetachedChunk{Data: "a2\n", Offset: 6}); err != nil {
					return providers.DetachedExit{}, err
				}
				code := 0
				return providers.DetachedExit{ExitCode: &code, Offset: 6}, nil
			case "202":
				if err := onChunk(providers.DetachedChunk{Data: "b2\n", Offset: offset + 3}); err != nil {
					return providers.DetachedExit{}, err
				}
				select {
				case <-releaseB:
				case <-ctx.Done():
					return providers.DetachedExit{}, ctx.Err()
				}
				code := 5
				return providers.DetachedExit{ExitCode: &code, Offset: offset + 3}, nil
			case "303":
				if err := onChunk(providers.DetachedChunk{Data: "c1\n", Offset: 3}); err != nil {
					return providers.DetachedExit{}, err
				}
				<-ctx.Done()
				close(canceledC)
				return providers.DetachedExit{}, ctx.Err()
			case "404":
				return providers.DetachedExit{}, providers.ErrNotFound
			case "505":
				return providers.DetachedExit{}, providers.ErrDetachedLost
			case "606":
				if offset == 0 {
					if err := onChunk(providers.DetachedChunk{Data: "f1\n", Offset: 3}); err != nil {
						return providers.DetachedExit{}, err
					}
					<-ctx.Done()
					close(canceledF1)
					return providers.DetachedExit{}, ctx.Err()
				}
				if err := onChunk(providers.DetachedChunk{Data: "f2\n", Offset: offset + 3}); err != nil {
					return providers.DetachedExit{}, err
				}
				code := 0
				return providers.DetachedExit{ExitCode: &code, Offset: offset + 3}, nil
			case "707":
				if err := onChunk(providers.DetachedChunk{Data: "g1\n", Offset: 3}); err != nil {
					return providers.DetachedExit{}, err
				}
				<-ctx.Done()
				close(canceledG)
				return providers.DetachedExit{}, ctx.Err()
			default:
				return providers.DetachedExit{}, errors.New("unexpected pid " + pid)
			}
		},
	}

	h := startWatchHarness(t, p, records)

	h.send(`{"op":"add","machine":"box-1","step":"s1","offset":0}`)
	h.send(`{"op":"add","machine":"box-2","step":"s2","pid":"202","offset":4}`)
	h.send(`{"op":"add","machine":"box-1","step":"s3","offset":0}`)

	initial := map[string]watchEvent{}
	for range 3 {
		ev := h.next()
		initial[ev.Step] = ev
	}
	if ev := initial["s1"]; ev.Type != "output" || ev.Machine != "box-1" || ev.PID != "101" || ev.Data != "a1\n" || ev.Offset != 3 {
		t.Errorf("s1 initial = %+v", ev)
	}
	if ev := initial["s2"]; ev.Type != "output" || ev.Machine != "box-2" || ev.PID != "202" || ev.Data != "b2\n" || ev.Offset != 7 {
		t.Errorf("s2 initial = %+v", ev)
	}
	if ev := initial["s3"]; ev.Type != "output" || ev.Machine != "box-1" || ev.PID != "303" || ev.Data != "c1\n" || ev.Offset != 3 {
		t.Errorf("s3 initial = %+v", ev)
	}

	h.send(`{"op":"remove","machine":"box-1","step":"s3"}`)
	h.send(`{"op":"remove","machine":"box-1","step":"unknown"}`)
	select {
	case <-canceledC:
	case <-time.After(5 * time.Second):
		t.Fatal("removed run s3 was not canceled")
	}

	h.send(`{"op":"add","machine":"box-dead","step":"s4","offset":2}`)
	h.send(`{"op":"add","machine":"box-arch","step":"s5","offset":8}`)
	h.send(`not-json`)
	h.send(`{"op":"bogus","machine":"box-1","step":"s1"}`)
	h.send(`{"op":"add","machine":"box-1","step":"s1","offset":-1}`)
	h.send(`{"op":"add","machine":"box-1","step":"unrecorded","offset":0}`)

	var lostDead, lostArch watchEvent
	errCount := 0
	for range 6 {
		ev := h.next()
		switch {
		case ev.Step == "s4":
			lostDead = ev
		case ev.Step == "s5":
			lostArch = ev
		case ev.Type == "error":
			errCount++
		default:
			t.Errorf("unexpected phase-3 event: %+v", ev)
		}
	}
	if lostDead.Type != "lost" || lostDead.Offset != 2 || lostDead.Error == "" {
		t.Errorf("lostDead = %+v, want lost at offset 2", lostDead)
	}
	if lostArch.Type != "lost" || lostArch.Offset != 8 || lostArch.Error == "" {
		t.Errorf("lostArch = %+v, want lost at offset 8", lostArch)
	}
	if errCount != 4 {
		t.Errorf("error event count = %d, want 4", errCount)
	}

	h.send(`{"op":"add","machine":"box-1","step":"s6","offset":0}`)
	if ev := h.next(); ev.Type != "output" || ev.Step != "s6" || ev.Data != "f1\n" || ev.Offset != 3 {
		t.Fatalf("s6 first = %+v", ev)
	}
	h.send(`{"op":"add","machine":"box-1","step":"s6","offset":10}`)
	select {
	case <-canceledF1:
	case <-time.After(5 * time.Second):
		t.Fatal("replaced run s6 was not canceled")
	}
	if ev := h.next(); ev.Type != "output" || ev.Step != "s6" || ev.Data != "f2\n" || ev.Offset != 13 {
		t.Fatalf("s6 replacement output = %+v", ev)
	}
	if ev := h.next(); ev.Type != "exit" || ev.Step != "s6" || ev.ExitCode == nil || *ev.ExitCode != 0 || ev.Offset != 13 {
		t.Fatalf("s6 replacement exit = %+v", ev)
	}

	close(releaseA)
	close(releaseB)
	var aOut, aExit, bExit watchEvent
	for range 3 {
		ev := h.next()
		switch {
		case ev.Step == "s1" && ev.Type == "output":
			aOut = ev
		case ev.Step == "s1" && ev.Type == "exit":
			aExit = ev
		case ev.Step == "s2" && ev.Type == "exit":
			bExit = ev
		default:
			t.Errorf("unexpected completion event: %+v", ev)
		}
	}
	if aOut.Data != "a2\n" || aOut.Offset != 6 {
		t.Errorf("s1 second output = %+v", aOut)
	}
	if aExit.ExitCode == nil || *aExit.ExitCode != 0 || aExit.Offset != 6 {
		t.Errorf("s1 exit = %+v", aExit)
	}
	if bExit.ExitCode == nil || *bExit.ExitCode != 5 || bExit.Offset != 7 {
		t.Errorf("s2 exit = %+v", bExit)
	}

	h.send(`{"op":"add","machine":"box-1","step":"s7","offset":0}`)
	if ev := h.next(); ev.Type != "output" || ev.Step != "s7" || ev.Data != "g1\n" {
		t.Fatalf("s7 output = %+v", ev)
	}
	if err := h.stop(); err != nil {
		t.Fatalf("watch stop on EOF = %v, want nil", err)
	}
	select {
	case <-canceledG:
	case <-time.After(5 * time.Second):
		t.Fatal("s7 stream was not canceled on EOF")
	}

	offsetMu.Lock()
	bOffsets := slices.Clone(seenOffsets["box-2:202"])
	fOffsets := slices.Clone(seenOffsets["box-1:606"])
	offsetMu.Unlock()
	if !slices.Equal(bOffsets, []int{4}) {
		t.Errorf("box-2:202 offsets = %v, want [4]", bOffsets)
	}
	if !slices.Equal(fOffsets, []int{0, 10}) {
		t.Errorf("box-1:606 offsets = %v, want [0 10]", fOffsets)
	}
	p.mu.Lock()
	killed := slices.Clone(p.killed)
	p.mu.Unlock()
	if len(killed) != 0 {
		t.Errorf("watch killed remote commands %v, want none", killed)
	}
}

func TestStepWatchExitsPromptlyOnContextCancelWithoutClosingStdin(t *testing.T) {
	records := providers.Records{Dir: filepath.Join(t.TempDir(), "machines")}
	p := &fakeDetacherProvider{}
	inR, inW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- runStepWatch(ctx, fixedRoute(p, records), inR, io.Discard)
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("runStepWatch after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runStepWatch hung on cancel while stdin remained open")
	}
}

func TestStepWatchEndToEndWithBoatProviderSurvivesDropAndCapturesExit(t *testing.T) {
	var mu sync.Mutex
	var ttlSeconds int
	var streamOffsets []int
	var killed []string
	var tailParams []string
	exited := false
	deadline := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/sandboxes/bx_1":
			var body struct {
				TTLSeconds int `json:"ttlSeconds"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			ttlSeconds = body.TTLSeconds
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":      true,
				"sandbox": map[string]any{"id": "bx_1", "state": "ready", "archiveAfter": deadline},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/bx_1/commands":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "processId": 42})
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/bx_1/commands/42":
			mu.Lock()
			tailParams = append(tailParams, r.URL.Query().Get("tailBytes"))
			isExited := exited
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if !isExited {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok":               true,
					"processId":        42,
					"status":           "running",
					"running":          true,
					"stdoutNextOffset": 0,
					"stderrNextOffset": 0,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":               true,
				"processId":        42,
				"status":           "exited",
				"running":          false,
				"exitCode":         3,
				"stdoutNextOffset": 12,
				"stderrNextOffset": 0,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/bx_1/commands/42/stream":
			off, _ := strconv.Atoi(r.URL.Query().Get("stdoutOffset"))
			mu.Lock()
			streamOffsets = append(streamOffsets, off)
			call := len(streamOffsets)
			if call == 1 {
				exited = true
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/x-ndjson")
			enc := json.NewEncoder(w)
			_ = enc.Encode(map[string]any{"type": "attached", "processId": 42, "stdoutOffset": off, "stderrOffset": 0})
			switch off {
			case 0:
				_ = enc.Encode(map[string]any{"type": "stdout", "data": "part1\n", "nextOffset": 6})
			case 6:
				_ = enc.Encode(map[string]any{"type": "stdout", "data": "part2\n", "nextOffset": 12})
				_ = enc.Encode(map[string]any{"type": "exit", "status": "exited", "exitCode": 3, "stdoutOffset": 12, "stderrOffset": 0})
			default:
				_ = enc.Encode(map[string]any{"type": "exit", "status": "exited", "exitCode": 3, "stdoutOffset": 12, "stderrOffset": 0})
			}
		case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/bx_1/commands/42":
			mu.Lock()
			killed = append(killed, "bx_1:42")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "code": "not_found", "message": "missing sandbox"})
		}
	}))
	t.Cleanup(srv.Close)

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

	records := providers.Records{Dir: filepath.Join(t.TempDir(), "machines")}
	var detachOut bytes.Buffer
	if err := runStepDetach(t.Context(), p, records, "bx_1", "s1", 24*time.Hour, []string{"echo", "hi"}, nil, &detachOut); err != nil {
		t.Fatalf("runStepDetach = %v", err)
	}
	var started stepStarted
	if err := json.Unmarshal(detachOut.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	if started.Machine != "bx_1" || started.Step != "s1" || started.PID != "42" || !started.Deadline.Equal(deadline) {
		t.Fatalf("started = %+v", started)
	}

	var statusOut bytes.Buffer
	if err := runStepStatus(t.Context(), p, records, "bx_1", "s1", "", &statusOut); err != nil {
		t.Fatalf("runStepStatus(running) = %v", err)
	}
	var st stepStatusOutput
	if err := json.Unmarshal(statusOut.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.State != providers.DetachedRunning || st.ExitCode != nil {
		t.Fatalf("running status = %+v", st)
	}

	h := startWatchHarness(t, p, records)
	h.send(`{"op":"add","machine":"bx_1","step":"s1","offset":0}`)
	ev1 := h.next()
	ev2 := h.next()
	ev3 := h.next()
	if ev1.Type != "output" || ev1.Data != "part1\n" || ev1.Offset != 6 {
		t.Errorf("ev1 = %+v, want part1 offset 6", ev1)
	}
	if ev2.Type != "output" || ev2.Data != "part2\n" || ev2.Offset != 12 {
		t.Errorf("ev2 = %+v, want part2 offset 12", ev2)
	}
	if ev3.Type != "exit" || ev3.ExitCode == nil || *ev3.ExitCode != 3 || ev3.Offset != 12 {
		t.Errorf("ev3 = %+v, want exit 3 offset 12", ev3)
	}

	h.send(`{"op":"add","machine":"bx_1","step":"s1","offset":12}`)
	ev4 := h.next()
	if ev4.Type != "exit" || ev4.ExitCode == nil || *ev4.ExitCode != 3 || ev4.Offset != 12 {
		t.Errorf("reattach after exit = %+v, want exit 3 offset 12 with no duplicate output", ev4)
	}

	h.send(`{"op":"add","machine":"bx_gone","step":"s2","pid":"99","offset":0}`)
	ev5 := h.next()
	if ev5.Type != "lost" || ev5.Machine != "bx_gone" || ev5.Step != "s2" || ev5.PID != "99" || ev5.Error == "" {
		t.Errorf("lost box event = %+v, want lost", ev5)
	}
	if err := h.stop(); err != nil {
		t.Fatalf("watch stop = %v", err)
	}

	statusOut.Reset()
	if err := runStepStatus(t.Context(), p, records, "bx_1", "s1", "", &statusOut); err != nil {
		t.Fatalf("runStepStatus(exited) = %v", err)
	}
	st = stepStatusOutput{}
	if err := json.Unmarshal(statusOut.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.State != providers.DetachedExited || st.ExitCode == nil || *st.ExitCode != 3 || st.Offset == nil || *st.Offset != 12 {
		t.Errorf("exited status = %+v", st)
	}

	if err := runStepStop(t.Context(), p, records, "bx_1", "s1", ""); err != nil {
		t.Fatalf("runStepStop = %v", err)
	}

	mu.Lock()
	gotTTL := ttlSeconds
	gotOffsets := slices.Clone(streamOffsets)
	gotKilled := slices.Clone(killed)
	gotTails := slices.Clone(tailParams)
	mu.Unlock()
	if gotTTL != 86400 {
		t.Errorf("ttlSeconds = %d, want 86400", gotTTL)
	}
	if !slices.Equal(gotOffsets, []int{0, 6, 12}) {
		t.Errorf("streamOffsets = %v, want [0 6 12]", gotOffsets)
	}
	if !slices.Equal(gotKilled, []string{"bx_1:42"}) {
		t.Errorf("killed = %v, want [bx_1:42]", gotKilled)
	}
	if !slices.Equal(gotTails, []string{"1", "1"}) {
		t.Errorf("tailBytes = %v, want [1 1]", gotTails)
	}
}

func TestStepCLIFlagsAndValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"zero ttl", []string{"step", "--detach", "--ttl", "0s", "box-1", "--", "echo", "hi"}, "--ttl"},
		{"negative ttl", []string{"step", "--detach", "--ttl", "-5m", "box-1", "--", "echo", "hi"}, "--ttl"},
		{"watch extra arg", []string{"step", "watch", "extra"}, "unknown command"},
		{"status bad step id", []string{"step", "status", "box-1", "BAD_ID"}, "step id"},
		{"stop bad step id", []string{"step", "stop", "box-1", "BAD_ID"}, "step id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := NewRootCmd()
			root.SetArgs(tc.args)
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			if err := root.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Execute(%q) = %v, want error containing %q", tc.args, err, tc.want)
			}
		})
	}
}

func fixedRoute(provider providers.Provider, records providers.Records) machineRoute {
	return func(string) (providers.Provider, providers.Records, error) { return provider, records, nil }
}
