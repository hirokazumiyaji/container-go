package wait

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeTarget implements Target for tests.
type fakeTarget struct {
	endpoint      string
	endpointCalls atomic.Int32
	state         atomic.Value
	stateErr      error
	stateCalls    atomic.Int32
	runningCalls  atomic.Int32
	logs          io.ReadCloser
	execCode      int
	execErr       error
	execCalls     atomic.Int32
}

func newFakeTarget() *fakeTarget {
	t := &fakeTarget{logs: io.NopCloser(strings.NewReader(""))}
	t.state.Store(StateRunning)
	return t
}

func (f *fakeTarget) Endpoint(_ context.Context, port string) (string, error) {
	f.endpointCalls.Add(1)
	if f.endpoint == "" {
		return "", errors.New("no endpoint configured")
	}
	return f.endpoint, nil
}

func (f *fakeTarget) Running(context.Context) (bool, error) {
	state, err := f.State(context.Background())
	return state == StateRunning, err
}

func (f *fakeTarget) State(_ context.Context) (State, error) {
	f.stateCalls.Add(1)
	return f.state.Load().(State), f.stateErr
}

type firstStateTarget struct {
	*fakeTarget
	first    State
	firstErr error
}

func (t *firstStateTarget) State(_ context.Context) (State, error) {
	t.stateCalls.Add(1)
	if t.stateCalls.Load() == 1 {
		t.state.Store(t.first)
		return t.first, t.firstErr
	}
	t.state.Store(StateRunning)
	return StateRunning, nil
}

func (f *fakeTarget) FollowLogs(_ context.Context) (io.ReadCloser, error) { return f.logs, nil }

func (f *fakeTarget) ExecCommand(_ context.Context, cmd []string) (int, error) {
	f.execCalls.Add(1)
	return f.execCode, f.execErr
}

func TestForListeningPortSucceedsWhenPortOpen(t *testing.T) {
	t.Parallel()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	for _, spec := range []string{"6379", "6379/tcp"} {
		t.Run(spec, func(t *testing.T) {
			target := newFakeTarget()
			target.endpoint = ln.Addr().String()

			s := ForListeningPort(spec).WithStartupTimeout(3 * time.Second)
			if err := s.WaitUntilReady(context.Background(), target); err != nil {
				t.Fatalf("WaitUntilReady: %v", err)
			}
		})
	}
}

func TestForExposedPortSucceedsWhenPortOpen(t *testing.T) {
	t.Parallel()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	target := newFakeTarget()
	target.endpoint = ln.Addr().String()

	s := ForExposedPort().WithStartupTimeout(3 * time.Second)
	if err := s.WaitUntilReady(context.Background(), target); err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
}

func TestForListeningPortRejectsInvalidConfiguration(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		port string
		want string
	}{
		{name: "UDP", port: "5353/udp", want: "only TCP is supported"},
		{name: "empty", port: "", want: "port must be 1-65535"},
		{name: "non-numeric", port: "not-a-port", want: "port must be 1-65535"},
		{name: "out of range", port: "65536/tcp", want: "port must be 1-65535"},
		{name: "unknown protocol", port: "6379/sctp", want: "protocol must be tcp"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := newFakeTarget()
			err := ForListeningPort(tt.port).
				WithStartupTimeout(100*time.Millisecond).
				WithPollInterval(10*time.Millisecond).
				WaitUntilReady(context.Background(), target)
			if err == nil {
				t.Fatal("want configuration error")
			}
			var configErr *ConfigError
			if !errors.As(err, &configErr) {
				t.Fatalf("error = %T %q, want *ConfigError", err, err)
			}
			if !errors.Is(err, ErrInvalidConfiguration) {
				t.Errorf("error = %v, want ErrInvalidConfiguration", err)
			}
			if configErr.Strategy != "ForListeningPort" ||
				configErr.Field != "port specification" ||
				configErr.Value != tt.port ||
				configErr.Reason != tt.want {
				t.Errorf("ConfigError = %+v", configErr)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "timed out") {
				t.Errorf("error = %q, want fail-fast configuration error", err)
			}
			if got := target.endpointCalls.Load(); got != 0 {
				t.Errorf("Endpoint calls = %d, want 0", got)
			}
			if got := target.runningCalls.Load(); got != 0 {
				t.Errorf("Running calls = %d, want 0", got)
			}
		})
	}
}

func TestForListeningPortTimesOut(t *testing.T) {
	t.Parallel()
	// A listener that is immediately closed leaves a port nobody
	// answers on.
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	target := newFakeTarget()
	target.endpoint = addr

	s := ForListeningPort("6379/tcp").WithStartupTimeout(300 * time.Millisecond).WithPollInterval(50 * time.Millisecond)
	err = s.WaitUntilReady(context.Background(), target)
	if err == nil {
		t.Fatal("want timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
}

func TestForListeningPortFailsFastWhenContainerStops(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.endpoint = "127.0.0.1:1" // nothing listens
	target.state.Store(StateStopped)

	s := ForListeningPort("6379/tcp").WithStartupTimeout(30 * time.Second)
	start := time.Now()
	err := s.WaitUntilReady(context.Background(), target)
	if err == nil {
		t.Fatal("want error when container stopped")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("took %v; want fail-fast, not full timeout", elapsed)
	}
	if !strings.Contains(err.Error(), "stopped") {
		t.Errorf("error = %v, want mention of stopped container", err)
	}
}

func TestForListeningPortFailsFastWhenContainerPaused(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.endpoint = "127.0.0.1:1" // nothing listens
	target.state.Store(StatePaused)

	s := ForListeningPort("6379/tcp").WithStartupTimeout(30 * time.Second)
	start := time.Now()
	err := s.WaitUntilReady(context.Background(), target)
	if err == nil {
		t.Fatal("want error when container is paused")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("took %v; want fail-fast, not full timeout", elapsed)
	}
	if !strings.Contains(err.Error(), "paused") {
		t.Errorf("error = %v, want mention of paused container", err)
	}
}

func TestPollRetriesCreatedUntilRunning(t *testing.T) {
	t.Parallel()
	target := &firstStateTarget{fakeTarget: newFakeTarget(), first: StateCreated}
	checks := 0
	err := poll(
		context.Background(),
		options{startupTimeout: 2500 * time.Millisecond, pollInterval: time.Millisecond},
		target,
		"wait for test",
		func(context.Context) error {
			checks++
			if target.state.Load() != StateRunning {
				return errors.New("not ready")
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if target.stateCalls.Load() < 2 {
		t.Fatalf("State calls = %d, want Created -> Running transition", target.stateCalls.Load())
	}
}

func TestPollRetriesRestartingUntilRunning(t *testing.T) {
	t.Parallel()
	target := &firstStateTarget{fakeTarget: newFakeTarget(), first: StateRestarting}
	checks := 0
	err := poll(
		context.Background(),
		options{startupTimeout: 2500 * time.Millisecond, pollInterval: time.Millisecond},
		target,
		"wait for test",
		func(context.Context) error {
			checks++
			if target.state.Load() != StateRunning {
				return errors.New("not ready")
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if checks < 2 {
		t.Fatalf("checks = %d, want retry after Restarting", checks)
	}
}

func TestPollRetriesUnknownAndTransientInspectErrorUntilTimeout(t *testing.T) {
	t.Parallel()
	cases := map[string]error{
		"unknown state": nil,
		"inspect error": errors.New("temporary inspect failure"),
	}
	for name, stateErr := range cases {
		t.Run(name, func(t *testing.T) {
			target := newFakeTarget()
			target.state.Store(StateUnknown)
			target.stateErr = stateErr
			checks := 0
			err := poll(
				context.Background(),
				options{startupTimeout: 100 * time.Millisecond, pollInterval: 20 * time.Millisecond},
				target,
				"wait for test",
				func(context.Context) error {
					checks++
					return errors.New("not ready")
				},
			)
			if err == nil || !strings.Contains(err.Error(), "timed out") {
				t.Fatalf("poll error = %v, want timeout", err)
			}
			if checks < 3 {
				t.Errorf("checks = %d, want retries until timeout", checks)
			}
		})
	}
}

func TestTerminalWaitStatePolicy(t *testing.T) {
	t.Parallel()
	cases := map[State]bool{
		StateCreated:    false,
		StateRunning:    false,
		StateStopping:   true,
		StateRestarting: false,
		StateUnknown:    false,
		StateStopped:    true,
		StatePaused:     true,
	}
	for state, want := range cases {
		if got := terminalWaitState(state); got != want {
			t.Errorf("terminalWaitState(%q) = %t, want %t", state, got, want)
		}
	}
}

func TestForLogFindsSubstring(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	pr, pw := io.Pipe()
	target.logs = pr
	go func() {
		fmt.Fprintln(pw, "starting up")
		fmt.Fprintln(pw, "Ready to accept connections")
	}()

	s := ForLog("Ready to accept connections").WithStartupTimeout(3 * time.Second)
	if err := s.WaitUntilReady(context.Background(), target); err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
}

func TestForLogCountsOccurrences(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	pr, pw := io.Pipe()
	target.logs = pr
	go func() {
		fmt.Fprintln(pw, "ready")
		time.Sleep(50 * time.Millisecond)
		fmt.Fprintln(pw, "ready")
	}()

	s := ForLog("ready").WithOccurrence(2).WithStartupTimeout(3 * time.Second)
	if err := s.WaitUntilReady(context.Background(), target); err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
}

func TestForLogRejectsOversizedPattern(t *testing.T) {
	t.Parallel()
	strategy := ForLog(strings.Repeat("x", maxLogLineSize+1))
	err := strategy.validate()
	if !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("validate error = %v, want invalid configuration", err)
	}
	var configErr *ConfigError
	if !errors.As(err, &configErr) || configErr.Field != "pattern" {
		t.Fatalf("validate error = %v, want pattern ConfigError", err)
	}
}

func TestForLogAsRegexp(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	pr, pw := io.Pipe()
	target.logs = pr
	go fmt.Fprintln(pw, "listening on port 6379")

	s := ForLog(`listening on port \d+`).AsRegexp().WithStartupTimeout(3 * time.Second)
	if err := s.WaitUntilReady(context.Background(), target); err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
}

func TestForLogTimesOutWhenPatternNeverAppears(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.logs = newBlockingPipeReader()

	s := ForLog("never").WithStartupTimeout(300 * time.Millisecond)
	err := s.WaitUntilReady(context.Background(), target)
	if err == nil {
		t.Fatal("want timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("error = %v, want timeout diagnostic", err)
	}
	// Each State call is an inspect subprocess on a real backend.
	if n := target.stateCalls.Load(); n != 0 {
		t.Errorf("State calls = %d, want none before stateCheckInterval elapses", n)
	}
}

type delayedTerminalLogReader struct {
	reader       io.Reader
	done         chan struct{}
	closeOnce    sync.Once
	terminal     error
	finishOnRead bool
}

func (r *delayedTerminalLogReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if r.finishOnRead {
		r.finish()
	}
	return n, err
}

func (r *delayedTerminalLogReader) Close() error { return nil }

func (r *delayedTerminalLogReader) Done() <-chan struct{} { return r.done }

func (r *delayedTerminalLogReader) TerminalError() error { return r.terminal }

func (r *delayedTerminalLogReader) finish() {
	r.closeOnce.Do(func() { close(r.done) })
}

func TestForLogRejectsMatchingLineWhenTerminalErrorAlreadySettled(t *testing.T) {
	t.Parallel()
	terminalErr := errors.New("terminal CLI failure")
	reader := &delayedTerminalLogReader{
		reader:   strings.NewReader("diagnostic matching line\n"),
		done:     make(chan struct{}),
		terminal: terminalErr,
	}
	reader.finish()
	target := newFakeTarget()
	target.logs = reader

	err := ForLog("diagnostic matching line").WithStartupTimeout(time.Second).WaitUntilReady(context.Background(), target)
	if !errors.Is(err, terminalErr) {
		t.Fatalf("error = %v, want terminal error", err)
	}
	if target.runningCalls.Load() != 0 {
		t.Fatalf("Running calls = %d, want no state probe after terminal error", target.runningCalls.Load())
	}
}

func TestForLogObservesTerminalStatusAfterMatchingLine(t *testing.T) {
	t.Parallel()
	terminalErr := errors.New("terminal CLI failure after match")
	reader := &delayedTerminalLogReader{
		reader:       strings.NewReader("diagnostic matching line\n"),
		done:         make(chan struct{}),
		terminal:     terminalErr,
		finishOnRead: true,
	}
	target := newFakeTarget()
	target.logs = reader

	err := ForLog("diagnostic matching line").WithStartupTimeout(time.Second).WaitUntilReady(context.Background(), target)
	if !errors.Is(err, terminalErr) {
		t.Fatalf("error = %v, want terminal error", err)
	}
}

func TestForLogPreservesTerminalReaderError(t *testing.T) {
	t.Parallel()
	terminalErr := errors.New("reader terminal failure")
	target := newFakeTarget()
	target.logs = &errorAfterReader{Reader: strings.NewReader("no match\n"), err: terminalErr}

	err := ForLog("never").WithStartupTimeout(time.Second).WaitUntilReady(context.Background(), target)
	if !errors.Is(err, terminalErr) {
		t.Fatalf("error = %v, want terminal reader error", err)
	}
}

type errorAfterReader struct {
	io.Reader
	err error
}

func (r *errorAfterReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		return n, r.err
	}
	return n, err
}

func (r *errorAfterReader) Close() error { return nil }

func TestForLogStreamsHugeLinesWithoutScannerBufferLimit(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.logs = io.NopCloser(strings.NewReader(strings.Repeat("x", 8*1024*1024)))

	err := ForLog("never").WithStartupTimeout(time.Second).WaitUntilReady(context.Background(), target)
	if err == nil {
		t.Fatal("want stream-ended error")
	}
	if strings.Contains(err.Error(), "token too long") {
		t.Fatalf("error = %v, want bounded streaming behavior", err)
	}
}

func TestForLogPreservesTerminalReadError(t *testing.T) {
	t.Parallel()
	readErr := errors.New("log transport failed")
	target := newFakeTarget()
	target.logs = io.NopCloser(&securityTerminalLogReader{err: readErr})

	err := ForLog("never").WithStartupTimeout(time.Second).WaitUntilReady(context.Background(), target)
	if !errors.Is(err, readErr) {
		t.Fatalf("error = %v, want terminal read error", err)
	}
}

type securityTerminalLogReader struct {
	err  error
	sent bool
}

func (r *securityTerminalLogReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, []byte("not-ready")), nil
	}
	return 0, r.err
}

func TestForHTTPMatchesStatusCode(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if hits.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	target := newFakeTarget()
	target.endpoint = strings.TrimPrefix(srv.URL, "http://")

	s := ForHTTP("/health").WithStartupTimeout(5 * time.Second).WithPollInterval(20 * time.Millisecond)
	if err := s.WaitUntilReady(context.Background(), target); err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
	if hits.Load() < 3 {
		t.Errorf("hits = %d, want >= 3 (polling)", hits.Load())
	}
}

func TestForHTTPCustomStatusMatcher(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	target := newFakeTarget()
	target.endpoint = strings.TrimPrefix(srv.URL, "http://")

	s := ForHTTP("/").
		WithStatusCodeMatcher(func(code int) bool { return code == http.StatusUnauthorized }).
		WithStartupTimeout(3 * time.Second)
	if err := s.WaitUntilReady(context.Background(), target); err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
}

func TestForExecWaitsForExitCode(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.execCode = 0

	s := ForExec([]string{"pg_isready"}).WithStartupTimeout(3 * time.Second)
	if err := s.WaitUntilReady(context.Background(), target); err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
	if target.execCalls.Load() == 0 {
		t.Error("exec never called")
	}
}

func TestForExecTimesOutOnPersistentFailure(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.execCode = 1

	s := ForExec([]string{"pg_isready"}).WithStartupTimeout(300 * time.Millisecond).WithPollInterval(50 * time.Millisecond)
	if err := s.WaitUntilReady(context.Background(), target); err == nil {
		t.Fatal("want timeout error")
	}
}

func TestForListeningPortProbesStateDuringPoll(t *testing.T) {
	t.Parallel()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	target := newFakeTarget()
	target.endpoint = addr

	s := ForListeningPort("6379/tcp").
		WithStartupTimeout(2500 * time.Millisecond).
		WithPollInterval(50 * time.Millisecond)
	if err := s.WaitUntilReady(context.Background(), target); err == nil {
		t.Fatal("want timeout error")
	}
	// stateCheckInterval is 1s; a 2.5s poll should probe state a few times.
	if n := target.stateCalls.Load(); n < 2 || n > 5 {
		t.Errorf("State calls = %d, want 2..5 during connection poll", n)
	}
}

func TestForExecProbesStateDuringPoll(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.execCode = 1

	// Default ForExec interval is 250ms; a 3s timeout should exec a
	// modest number of times and inspect state at the bounded cadence.
	s := ForExec([]string{"pg_isready"}).WithStartupTimeout(3 * time.Second)
	if err := s.WaitUntilReady(context.Background(), target); err == nil {
		t.Fatal("want timeout error")
	}
	if n := target.stateCalls.Load(); n < 3 || n > 5 {
		t.Errorf("State calls = %d, want periodic checks plus final classification", n)
	}
	// 3s / 250ms ≈ 12 intervals plus the initial check → ~13; allow slack.
	if n := target.execCalls.Load(); n < 10 || n > 16 {
		t.Errorf("exec calls = %d, want 10..16 with 250ms default interval", n)
	}
}

func TestForExecFailsImmediatelyOnLaunchError(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.execErr = &exec.Error{Name: "container", Err: errors.New("executable file not found in $PATH")}

	s := ForExec([]string{"pg_isready"}).
		WithStartupTimeout(30 * time.Second).
		WithPollInterval(50 * time.Millisecond)
	start := time.Now()
	err := s.WaitUntilReady(context.Background(), target)
	if err == nil {
		t.Fatal("want error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v; want immediate fail on launch error", elapsed)
	}
	if target.execCalls.Load() != 1 {
		t.Errorf("exec calls = %d, want 1 (no retry)", target.execCalls.Load())
	}
	if target.stateCalls.Load() != 1 {
		t.Errorf("State calls = %d, want 1 initial lifecycle check", target.stateCalls.Load())
	}
	if !strings.Contains(err.Error(), "executable file not found") {
		t.Errorf("error = %v, want launch failure", err)
	}
}

func TestForExecRetriesTransientErrors(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.execErr = errors.New("temporary exec failure")

	s := ForExec([]string{"pg_isready"}).
		WithStartupTimeout(400 * time.Millisecond).
		WithPollInterval(50 * time.Millisecond)
	err := s.WaitUntilReady(context.Background(), target)
	if err == nil {
		t.Fatal("want timeout error")
	}
	if n := target.execCalls.Load(); n < 3 {
		t.Errorf("exec calls = %d, want >= 3 (retries)", n)
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error = %v, want timeout", err)
	}
}

func TestForExecReportsStoppedAtTimeout(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.execCode = 1
	target.state.Store(StateStopped)

	s := ForExec([]string{"pg_isready"}).
		WithStartupTimeout(200 * time.Millisecond).
		WithPollInterval(40 * time.Millisecond)
	err := s.WaitUntilReady(context.Background(), target)
	if err == nil {
		t.Fatal("want error")
	}
	if !strings.Contains(err.Error(), "stopped") {
		t.Errorf("error = %v, want stopped container", err)
	}
}

func TestForExecFinalStateProbeRespectsCallerCancel(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.execCode = 1

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()

	s := ForExec([]string{"pg_isready"}).
		WithStartupTimeout(30 * time.Second).
		WithPollInterval(20 * time.Millisecond)
	err := s.WaitUntilReady(ctx, target)
	if err == nil {
		t.Fatal("want error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if target.stateCalls.Load() != 1 {
		t.Errorf("State calls = %d, want only the initial lifecycle check", target.stateCalls.Load())
	}
}

func TestForExecStateProbeHonorsDeadline(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.execCode = 1
	// State ignores progress until its context ends; a probe must not
	// outlive the strategy deadline or create a fresh timeout budget.
	slow := &slowStateTarget{fakeTarget: target, block: 30 * time.Second}

	s := ForExec([]string{"pg_isready"}).
		WithStartupTimeout(150 * time.Millisecond).
		WithPollInterval(40 * time.Millisecond)
	start := time.Now()
	err := s.WaitUntilReady(context.Background(), slow)
	if err == nil {
		t.Fatal("want error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v; want State probe bounded by strategy deadline", elapsed)
	}
}

// slowStateTarget blocks in State until ctx ends or block elapses.
type slowStateTarget struct {
	*fakeTarget
	block time.Duration
}

func (s *slowStateTarget) State(ctx context.Context) (State, error) {
	s.stateCalls.Add(1)
	timer := time.NewTimer(s.block)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return StateUnknown, ctx.Err()
	case <-timer.C:
		return s.state.Load().(State), nil
	}
}

// slowRunningTarget blocks in Running until ctx ends or block elapses.
type slowRunningTarget struct {
	*fakeTarget
	block time.Duration
}

func (s *slowRunningTarget) Running(ctx context.Context) (bool, error) {
	s.runningCalls.Add(1)
	timer := time.NewTimer(s.block)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
		state, err := s.fakeTarget.State(ctx)
		return state == StateRunning, err
	}
}

func (s *slowRunningTarget) State(ctx context.Context) (State, error) {
	running, err := s.Running(ctx)
	if err != nil {
		return StateUnknown, err
	}
	if running {
		return StateRunning, nil
	}
	return StateStopped, nil
}

func TestForAllRunsStrategiesInOrder(t *testing.T) {
	t.Parallel()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	target := newFakeTarget()
	target.endpoint = ln.Addr().String()
	pr, pw := io.Pipe()
	target.logs = pr
	go fmt.Fprintln(pw, "ready")

	s := ForAll(
		ForLog("ready").WithStartupTimeout(2*time.Second),
		ForListeningPort("6379/tcp").WithStartupTimeout(2*time.Second),
	)
	if err := s.WaitUntilReady(context.Background(), target); err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
}

func TestForAllFailsWhenAnyFails(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.execCode = 1

	s := ForAll(
		ForExec([]string{"false"}).WithStartupTimeout(200 * time.Millisecond).WithPollInterval(50 * time.Millisecond),
	)
	if err := s.WaitUntilReady(context.Background(), target); err == nil {
		t.Fatal("want error")
	}
}

func TestForAnySucceedsWhenOneSucceeds(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.execCode = 0
	target.endpoint = "127.0.0.1:1" // dead port

	s := ForAny(
		ForListeningPort("6379/tcp").WithStartupTimeout(2*time.Second).WithPollInterval(50*time.Millisecond),
		ForExec([]string{"true"}).WithStartupTimeout(2*time.Second),
	)
	if err := s.WaitUntilReady(context.Background(), target); err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
}

func TestForAllWithStartupTimeout(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.endpoint = "127.0.0.1:1" // dead port

	s := ForAll(
		ForListeningPort("6379/tcp").WithStartupTimeout(10*time.Second).WithPollInterval(20*time.Millisecond),
		ForListeningPort("6380/tcp").WithStartupTimeout(10*time.Second).WithPollInterval(20*time.Millisecond),
	).WithStartupTimeout(100 * time.Millisecond)

	start := time.Now()
	err := s.WaitUntilReady(context.Background(), target)
	if err == nil {
		t.Fatal("want error on timeout")
	}
	if !strings.Contains(err.Error(), "wait for all: startup timeout") {
		t.Errorf("error %q missing composite timeout context", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v, want <= 2s", elapsed)
	}
}

func TestForAnyWithStartupTimeout(t *testing.T) {
	t.Parallel()
	target := newFakeTarget()
	target.endpoint = "127.0.0.1:1" // dead port

	s := ForAny(
		ForListeningPort("6379/tcp").WithStartupTimeout(10*time.Second).WithPollInterval(20*time.Millisecond),
		ForListeningPort("6380/tcp").WithStartupTimeout(10*time.Second).WithPollInterval(20*time.Millisecond),
	).WithStartupTimeout(100 * time.Millisecond)

	start := time.Now()
	err := s.WaitUntilReady(context.Background(), target)
	if err == nil {
		t.Fatal("want error on timeout")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v: want DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v, want <= 2s", elapsed)
	}
}

// TestWaitErrorUnwrapExposesEveryRetainedChild pins that a diagnostic
// boundary can reach every cause even when a context error terminated the
// wait. Returning only the termination reason hid a backend CLIError from the
// leaf-by-leaf redaction path.
func TestWaitErrorUnwrapExposesEveryRetainedChild(t *testing.T) {
	t.Parallel()
	checkErr := errors.New("check failed")
	probeErr := errors.New("probe failed")
	causeErr := errors.New("terminal cause")
	extraErr := errors.New("extra cause")
	err := &waitError{
		reason:     waitReasonTimeout,
		what:       "wait for test",
		timeout:    time.Second,
		contextErr: context.DeadlineExceeded,
		checkErr:   checkErr,
		probeErr:   probeErr,
		cause:      causeErr,
		causes:     []error{extraErr},
	}
	children := err.Unwrap()
	for _, want := range []error{context.DeadlineExceeded, checkErr, probeErr, causeErr, extraErr} {
		if !slices.Contains(children, want) {
			t.Errorf("Unwrap() = %v, missing %v", children, want)
		}
	}
}

func TestForExecRejectsEmptyCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cmd  []string
	}{
		{name: "empty command", cmd: nil},
		{name: "empty executable", cmd: []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := newFakeTarget()
			s := ForExec(tc.cmd).WithStartupTimeout(60 * time.Second)
			start := time.Now()
			err := s.WaitUntilReady(context.Background(), target)
			if err == nil || !errors.Is(err, ErrInvalidConfiguration) {
				t.Fatalf("error = %v, want ErrInvalidConfiguration", err)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Errorf("took %v, want immediate error", elapsed)
			}
			if got := target.execCalls.Load(); got != 0 {
				t.Fatalf("exec calls = %d, want 0", got)
			}
		})
	}
}

func TestForAnyEmptyStrategiesIsConfigurationError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	target := newFakeTarget()
	err := ForAny().WaitUntilReady(ctx, target)
	if err == nil || !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("ForAny() with no strategies error = %v, want ErrInvalidConfiguration", err)
	}
	var configErr *ConfigError
	if !errors.As(err, &configErr) || configErr.Strategy != "ForAny" {
		t.Fatalf("error = %v, want a ForAny *ConfigError", err)
	}
	if got := target.stateCalls.Load(); got != 0 {
		t.Fatalf("State calls = %d, want no lifecycle probe", got)
	}
}
