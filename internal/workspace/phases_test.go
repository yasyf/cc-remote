package workspace

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/state"
)

type tickingClock struct {
	mu    sync.Mutex
	ticks []time.Time
}

func (c *tickingClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	next := c.ticks[0]
	c.ticks = c.ticks[1:]
	return next
}

func at(offsets ...float64) *tickingClock {
	origin := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	clock := &tickingClock{}
	for _, offset := range offsets {
		clock.ticks = append(clock.ticks, origin.Add(time.Duration(offset*float64(time.Second))))
	}
	return clock
}

func records(t *testing.T, logged *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	scanner := bufio.NewScanner(bytes.NewReader(logged.Bytes()))
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		record := map[string]any{}
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			t.Fatalf("log line %q: %v", scanner.Text(), err)
		}
		delete(record, "time")
		delete(record, "level")
		out = append(out, record)
	}
	return out
}

func TestTimedPhasesLogTheirSpanAndTheSummaryListsThem(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name  string
		clock *tickingClock
		run   func(ctx context.Context, s *Session) error
		err   error
		want  []map[string]any
	}{
		{
			name:  "one phase that succeeds",
			clock: at(0, 2, 3.5, 4),
			run: func(ctx context.Context, s *Session) error {
				return s.timed(ctx, laneCheckout, "checkout", "ws-1", func(context.Context) error { return nil })
			},
			want: []map[string]any{
				{"msg": "phase", "phase": "checkout", "lane": "checkout", "machine": "ws-1", "start": 2.0, "end": 3.5, "seconds": 1.5, "ok": true},
				{"msg": "create phases", "workspace": "ws-1", "seconds": 4.0, "execs": 0.0, "ok": true, "phases": map[string]any{
					"checkout": map[string]any{"lane": "checkout", "start": 2.0, "end": 3.5, "seconds": 1.5, "ok": true},
				}},
			},
		},
		{
			name:  "one phase that fails",
			clock: at(0, 0.25, 1.2504, 2),
			run: func(ctx context.Context, s *Session) error {
				return s.timed(ctx, lanePackages, "packages", "ws-1", func(context.Context) error { return boom })
			},
			err: boom,
			want: []map[string]any{
				{"msg": "phase", "phase": "packages", "lane": "packages", "machine": "ws-1", "start": 0.25, "end": 1.25, "seconds": 1.0, "ok": false},
				{"msg": "create phases", "workspace": "ws-1", "seconds": 2.0, "execs": 0.0, "ok": false, "phases": map[string]any{
					"packages": map[string]any{"lane": "packages", "start": 0.25, "end": 1.25, "seconds": 1.0, "ok": false},
				}},
			},
		},
		{
			name:  "overlapping phases on two lanes",
			clock: at(0, 1, 2, 5, 7, 9),
			run: func(ctx context.Context, s *Session) error {
				return s.timed(ctx, laneMount, "payload.stage", "ws-1", func(ctx context.Context) error {
					return s.timed(ctx, laneCheckout, "checkout", "ws-1", func(context.Context) error { return nil })
				})
			},
			want: []map[string]any{
				{"msg": "phase", "phase": "checkout", "lane": "checkout", "machine": "ws-1", "start": 2.0, "end": 5.0, "seconds": 3.0, "ok": true},
				{"msg": "phase", "phase": "payload.stage", "lane": "mount", "machine": "ws-1", "start": 1.0, "end": 7.0, "seconds": 6.0, "ok": true},
				{"msg": "create phases", "workspace": "ws-1", "seconds": 9.0, "execs": 0.0, "ok": true, "phases": map[string]any{
					"payload.stage": map[string]any{"lane": "mount", "start": 1.0, "end": 7.0, "seconds": 6.0, "ok": true},
					"checkout":      map[string]any{"lane": "checkout", "start": 2.0, "end": 5.0, "seconds": 3.0, "ok": true},
				}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logged bytes.Buffer
			s := &Session{Log: slog.New(slog.NewJSONHandler(&logged, nil)), Now: tt.clock.now}
			ctx := s.begin(context.Background(), io.Discard)
			err := tt.run(ctx, s)
			if !errors.Is(err, tt.err) {
				t.Fatalf("timed = %v, want %v unchanged", err, tt.err)
			}
			s.summarize(ctx, "ws-1", err)
			if got := records(t, &logged); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("records = %v\nwant %v", got, tt.want)
			}
			if len(tt.clock.ticks) != 0 {
				t.Errorf("%d clock readings left unread", len(tt.clock.ticks))
			}
		})
	}
}

type restoringOnce map[string]bool

func (seen restoringOnce) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body := http.StatusOK, `{"url": "https://upload.example/stdin", "processId": 7}`
	if !seen[r.URL.Path] {
		seen[r.URL.Path] = true
		status, body = http.StatusConflict, "Box is restoring; retry in a few seconds."
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestASuccessfulStartSavesItsPhaseTimesAndRestoringReplies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider, err := boat.New(boat.Config{TTL: boat.DefaultTTL, StateDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		provider.Token = func() (string, error) { return "token", nil }
		provider.Client = &http.Client{Transport: restoringOnce{}}
		s := &Session{Log: slog.New(slog.DiscardHandler), Now: time.Now, State: state.Dir(t.TempDir())}
		path := s.State.PhaseLog("ws-1")
		ctx := s.begin(t.Context(), state.Appended(path))
		if err := s.timed(ctx, laneMain, "memory.limit", "bx_1", func(ctx context.Context) error {
			_, err := provider.Detach(ctx, "bx_1", []string{"cat"}, strings.NewReader("in"))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.timed(ctx, laneCheckout, "checkout", "bx_1", func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
		saved, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for line := range strings.Lines(string(saved)) {
			_, attrs, _ := strings.Cut(line, " msg=phase ")
			got = append(got, attrs)
		}
		want := []string{
			"restoring=3 phase=memory.limit lane=main machine=bx_1 start=0 end=3 seconds=3 ok=true\n",
			"restoring=0 phase=checkout lane=checkout machine=bx_1 start=3 end=3 seconds=0 ok=true\n",
		}
		if !slices.Equal(got, want) {
			t.Errorf("saved phases = %q, want %q", got, want)
		}
	})
}

func TestTheSummaryListsPhasesInStartOrder(t *testing.T) {
	var logged bytes.Buffer
	s := &Session{Log: slog.New(slog.NewJSONHandler(&logged, nil)), Now: at(0, 3, 4, 1, 2, 5).now}
	ctx := s.begin(context.Background(), io.Discard)
	for _, phase := range []string{"tools.publish", "machine.create"} {
		if err := s.timed(ctx, laneMain, phase, "ws-1", func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	s.summarize(ctx, "ws-1", nil)
	got := records(t, &logged)
	line := strings.Split(strings.TrimSpace(logged.String()), "\n")[len(got)-1]
	if early, late := strings.Index(line, `"machine.create":`), strings.Index(line, `"tools.publish":`); early < 0 || late < 0 || early > late {
		t.Errorf("summary %s does not list early before late", line)
	}
}

func TestOperationsOnOneSessionOwnTheirSpansAndExecCounts(t *testing.T) {
	h := newHarness(t, false)
	for _, machine := range []string{"ws-1", "ws-2"} {
		if _, err := h.fake.Create(context.Background(), providers.Spec{Name: machine}); err != nil {
			t.Fatal(err)
		}
	}
	var logged bytes.Buffer
	h.session.Log = slog.New(slog.NewJSONHandler(&logged, nil))
	clock := at(0, 10, 1, 2, 11, 12, 3, 13)
	h.session.Now = clock.now
	first := h.session.begin(context.Background(), io.Discard)
	second := h.session.begin(context.Background(), io.Discard)
	if err := h.session.timed(first, laneMain, "memory.limit", "ws-1", func(context.Context) error {
		return h.session.exec("ws-1")(first, []string{"true"}, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.session.timed(second, lanePackages, "packages", "ws-2", func(context.Context) error {
		for range 2 {
			if _, err := h.session.capture("ws-2")(second, []string{"true"}, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.session.execute(context.Background(), "ws-1", []string{"true"}, nil); err != nil {
		t.Fatal(err)
	}
	h.session.summarize(first, "ws-1", nil)
	h.session.summarize(second, "ws-2", nil)
	want := []map[string]any{
		{"msg": "phase", "phase": "memory.limit", "lane": "main", "machine": "ws-1", "start": 1.0, "end": 2.0, "seconds": 1.0, "ok": true},
		{"msg": "phase", "phase": "packages", "lane": "packages", "machine": "ws-2", "start": 1.0, "end": 2.0, "seconds": 1.0, "ok": true},
		{"msg": "create phases", "workspace": "ws-1", "seconds": 3.0, "execs": 1.0, "ok": true, "phases": map[string]any{
			"memory.limit": map[string]any{"lane": "main", "start": 1.0, "end": 2.0, "seconds": 1.0, "ok": true},
		}},
		{"msg": "create phases", "workspace": "ws-2", "seconds": 3.0, "execs": 2.0, "ok": true, "phases": map[string]any{
			"packages": map[string]any{"lane": "packages", "start": 1.0, "end": 2.0, "seconds": 1.0, "ok": true},
		}},
	}
	if got := records(t, &logged); !reflect.DeepEqual(got, want) {
		t.Errorf("records = %v\nwant %v", got, want)
	}
	if len(clock.ticks) != 0 {
		t.Errorf("%d clock readings left unread", len(clock.ticks))
	}
}

type steppingClock struct {
	mu    sync.Mutex
	ticks int
}

func (c *steppingClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ticks++
	return time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC).Add(time.Duration(c.ticks-1) * time.Second)
}

func TestOverlappingCreatesOnOneSessionSummarizeOnlyTheirOwnPhases(t *testing.T) {
	h := newHarness(t, false)
	var logged bytes.Buffer
	h.session.Log = slog.New(slog.NewJSONHandler(&logged, nil))
	h.session.Now = (&steppingClock{}).now
	parked := h.machine.holdOn(t, "ws-1", prereqsPhase)
	first := make(chan error, 1)
	go func() {
		_, err := h.session.Create(context.Background(), "ws-1", Source{Ref: "main"})
		first <- err
	}()
	parked.awaitEntered(t)
	if _, err := h.session.Create(context.Background(), "ws-2", Source{Ref: "main"}); err != nil {
		t.Fatal(err)
	}
	parked.release <- providers.Result{}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	summaries, lines := map[string]map[string]any{}, map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(logged.String()), "\n") {
		record := records(t, bytes.NewBufferString(line))[0]
		if record["msg"] != "create phases" {
			continue
		}
		workspace := record["workspace"].(string)
		summaries[workspace], lines[workspace] = record, line
	}
	if got := slices.Sorted(maps.Keys(summaries)); !slices.Equal(got, []string{"ws-1", "ws-2"}) {
		t.Fatalf("summaries for %v, want one each for ws-1 and ws-2", got)
	}
	spanOf := func(workspace, phase string) (start, end float64) {
		recorded := summaries[workspace]["phases"].(map[string]any)[phase].(map[string]any)
		return recorded["start"].(float64), recorded["end"].(float64)
	}
	for workspace, summary := range summaries {
		listed := summary["phases"].(map[string]any)
		if got, want := slices.Sorted(maps.Keys(listed)), slices.Sorted(maps.Keys(plainLanes)); !slices.Equal(got, want) {
			t.Errorf("%s lists %v, want %v", workspace, got, want)
		}
		last := 0.0
		for phase := range listed {
			if n := strings.Count(lines[workspace], `"`+phase+`":`); n != 1 {
				t.Errorf("%s carries %d %s spans, want its own one", workspace, n, phase)
			}
			_, end := spanOf(workspace, phase)
			last = max(last, end)
		}
		if summary["seconds"] != last+2 {
			t.Errorf("%s ran %v seconds, want %v: its own save and summary readings after its last phase", workspace, summary["seconds"], last+2)
		}
		if got, want := summary["execs"], float64(execsOn(h.fake.Calls(), workspace)); got != want {
			t.Errorf("%s counted %v execs, want the %v made on it", workspace, got, want)
		}
		if start, end := spanOf(workspace, "machine.create"); start != 3 || end != 5 {
			t.Errorf("%s machine.create spans %v..%v, want 3..5 from its own origin, with the allocation record saved inside it", workspace, start, end)
		}
		if start, _ := spanOf(workspace, "prerequisites"); start != 7 {
			t.Errorf("%s prerequisites starts at %v, want 7 from its own origin", workspace, start)
		}
	}
	if _, end := spanOf("ws-2", "prerequisites"); end != 8 {
		t.Errorf("ws-2 prerequisites ends at %v, want 8", end)
	}
	held, resumed := spanOf("ws-1", "prerequisites")
	if other := summaries["ws-2"]["seconds"].(float64); resumed != held+other+2 {
		t.Errorf("ws-1 prerequisites ends at %v, want %v: held from %v, ws-2 began on the next reading and ran %v, and ws-1 resumed on the reading after ws-2's summary", resumed, held+other+2, held, other)
	}
}

func execsOn(calls []string, machine string) int {
	count := 0
	for _, call := range calls {
		if strings.HasPrefix(call, "exec "+machine+" ") {
			count++
		}
	}
	return count
}

func newClosureTailnetHarness(t *testing.T) *harness {
	t.Helper()
	path, archive := closureFiles(t)
	return build(t, true, inventory+closureApt, fmt.Sprintf("{ payload: { path: %q, sha256: %s, packages: { path: %q, sha256: %s } } }", path, sha, archive, packagesSHA), providers.Traits{Supervisor: providers.SupervisorSpriteEnv})
}

var plainLanes = map[string]string{
	"machine.create": laneMain, "prerequisites": laneMain, "packages": lanePackages,
	"tools.provision": laneTools, "plugins.stage": laneTools, "tools.install": laneTools,
	"checkout": laneCheckout, "prepare": laneCheckout, "configure": laneConfigure,
	"tools.publish": lanePublish, "ssh.target": laneSSH,
}

func TestEveryCreatePhaseLogsOnceWithItsLaneAndTheSummaryCountsTheExecs(t *testing.T) {
	plain := plainLanes
	payload := maps.Clone(plain)
	payload["payload.stage"], payload["payload.mount"], payload["payload.prefetch"] = laneMount, laneMount, lanePrefetch
	direct := maps.Clone(plain)
	direct["payload.url"], direct["payload.fetch"], direct["payload.mount"], direct["payload.prefetch"], direct["loader"], direct["packages.stage"] = laneMain, laneMount, laneMount, lanePrefetch, laneLoader, lanePackages
	closure := maps.Clone(payload)
	closure["loader"], closure["packages.stage"] = laneLoader, lanePackages
	directClosure := maps.Clone(closure)
	delete(directClosure, "packages.stage")
	directClosure["packages.url"], directClosure["packages.fetch"] = laneMain, lanePackages
	enrolled := maps.Clone(closure)
	enrolled["tailnet.enroll"] = laneEnroll
	tests := []struct {
		name   string
		open   func(*testing.T) *harness
		execs  int
		phases map[string]string
	}{
		{"plain", func(t *testing.T) *harness { return newHarness(t, false) }, 9, plain},
		{"plain with a tailnet", func(t *testing.T) *harness { return newHarness(t, true) }, 11, func() map[string]string {
			phases := maps.Clone(plain)
			phases["tailnet.enroll"] = laneEnroll
			return phases
		}()},
		{"imaged", newImagedHarness, 6, map[string]string{
			"machine.create": laneMain, "image.adopt": laneTools, "plugins.stage": laneTools,
			"checkout": laneCheckout, "prepare": laneCheckout, "configure": laneConfigure,
			"tools.publish": lanePublish, "ssh.target": laneSSH,
		}},
		{"direct payload", func(t *testing.T) *harness {
			h, _ := newDirectPayloadHarness(t, "printf '%s\\n' '"+payloadURL+"'")
			return h
		}, 14, direct},
		{"closure", newPayloadHarness, 14, closure},
		{"closure with a direct packages archive", func(t *testing.T) *harness {
			h, _ := newDirectPackagesHarness(t, "printf '%s\\n' '"+packagesURL+"'")
			return h
		}, 14, directClosure},
		{"closure with a tailnet", newClosureTailnetHarness, 16, enrolled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := tt.open(t)
			var logged bytes.Buffer
			h.session.Log = slog.New(slog.NewJSONHandler(&logged, nil))
			if _, err := h.session.Create(context.Background(), "ws-1", Source{Ref: "main"}); err != nil {
				t.Fatal(err)
			}
			if got := execsOn(h.fake.Calls(), "ws-1"); got != tt.execs {
				t.Errorf("the create made %d execs, want %d:\n%s", got, tt.execs, strings.Join(h.fake.Calls(), "\n"))
			}
			if got := h.machine.ran("ws-1", "enable-payload-plugins"); got != 0 {
				t.Errorf("the create ran %d separate plugin enables, want them folded into the plugins.sh staging", got)
			}
			lanes := map[string]string{}
			var summaries []map[string]any
			for _, record := range records(t, &logged) {
				switch record["msg"] {
				case "phase":
					name := record["phase"].(string)
					if _, seen := lanes[name]; seen {
						t.Errorf("phase %s logged twice", name)
					}
					lanes[name] = record["lane"].(string)
					if record["ok"] != true || record["machine"] != "ws-1" || record["start"].(float64) > record["end"].(float64) {
						t.Errorf("phase record %v", record)
					}
				case "create phases":
					summaries = append(summaries, record)
				}
			}
			if !maps.Equal(lanes, tt.phases) {
				t.Errorf("phases = %v, want %v", lanes, tt.phases)
			}
			if len(summaries) != 1 {
				t.Fatalf("%d summaries, want 1", len(summaries))
			}
			summary := summaries[0]
			listed := summary["phases"].(map[string]any)
			if got, want := slices.Sorted(maps.Keys(listed)), slices.Sorted(maps.Keys(tt.phases)); !slices.Equal(got, want) {
				t.Errorf("the summary lists %v, want %v", got, want)
			}
			for name, span := range listed {
				if span.(map[string]any)["lane"] != tt.phases[name] {
					t.Errorf("the summary puts %s on lane %v, want %s", name, span.(map[string]any)["lane"], tt.phases[name])
				}
			}
			if summary["workspace"] != "ws-1" || summary["ok"] != true || summary["execs"] != float64(tt.execs) {
				t.Errorf("summary = %v, want ws-1, ok, %d execs", summary, tt.execs)
			}
			if strings.Contains(logged.String(), token) {
				t.Error("a timing record carries the GitHub token")
			}
		})
	}
}

func TestAFailedCreateStillLogsItsSummary(t *testing.T) {
	h := newHarness(t, false)
	h.provider.unreachable.Store(true)
	var logged bytes.Buffer
	h.session.Log = slog.New(slog.NewJSONHandler(&logged, nil))
	if _, err := h.session.Create(context.Background(), "ws-1", Source{Ref: "main"}); err == nil {
		t.Fatal("the create succeeded")
	}
	var summary, target map[string]any
	for _, record := range records(t, &logged) {
		switch {
		case record["msg"] == "create phases":
			summary = record
		case record["msg"] == "phase" && record["phase"] == "ssh.target":
			target = record
		}
	}
	if summary == nil || summary["ok"] != false || target == nil || target["ok"] != false {
		t.Errorf("summary %v, ssh.target %v; want both logged with ok=false", summary, target)
	}
}

func TestAFailedPhaseNamesItselfAndTheRemoteExit(t *testing.T) {
	h := newHarness(t, false)
	h.machine.hold(t, configures).release <- providers.Result{Stderr: []byte("the configure step refused\n"), ExitCode: 7}
	_, err := h.session.Create(context.Background(), "ws-1", Source{Ref: "main"})
	var phase *PhaseError
	var exited *ExitError
	if !errors.As(err, &phase) || phase.Phase != "configure" || !errors.As(err, &exited) || exited.ExitCode() != 7 {
		t.Fatalf("Create = %v; want the configure phase and its exit 7", err)
	}
	if !strings.Contains(err.Error(), "exited 7: the configure step refused") {
		t.Errorf("Create = %q; want the remote exit's own text", err)
	}
}

func TestTheSSHTargetResolvesWhilePublishIsInFlight(t *testing.T) {
	tests := []struct {
		name    string
		publish providers.Result
		created bool
	}{
		{"publish succeeds", providers.Result{}, true},
		{"publish fails", providers.Result{Stderr: []byte("publish refused"), ExitCode: 1}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, false)
			publish := h.machine.hold(t, publishes)
			targeted := make(chan struct{})
			var once sync.Once
			h.provider.onSSH = func() { once.Do(func() { close(targeted) }) }
			created := make(chan error, 1)
			go func() {
				_, err := h.session.Create(context.Background(), "ws-1", Source{Ref: "main"})
				created <- err
			}()
			publish.awaitEntered(t)
			select {
			case <-targeted:
			case <-time.After(5 * time.Second):
				t.Fatal("the SSH target did not resolve while publish was in flight")
			}
			fragment := h.session.State.SSH("ws-1")
			if _, err := os.Stat(fragment); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the SSH fragment exists before publish finished: %v", err)
			}
			publish.release <- tt.publish
			err := <-created
			if (err == nil) != tt.created {
				t.Fatalf("Create = %v, want success %v", err, tt.created)
			}
			_, statErr := os.Stat(fragment)
			if tt.created && statErr != nil {
				t.Errorf("the created workspace has no SSH fragment: %v", statErr)
			}
			if !tt.created && !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("the failed create left its SSH fragment: %v", statErr)
			}
		})
	}
}
