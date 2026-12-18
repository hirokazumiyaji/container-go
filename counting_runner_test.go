package container

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/wait"
)

// countingRunner wraps a cli.Runner and counts every invocation. The
// benchmark scenarios (#17) and the regression tests for the
// subprocess-reduction issues (#18, #19, #20) use it to assert how
// many CLI child processes a code path spawns.
type countingRunner struct {
	inner cli.Runner
	calls atomic.Int64

	mu   sync.Mutex
	args [][]string // args of each counted call
}

func newCountingRunner(inner cli.Runner) *countingRunner {
	return &countingRunner{inner: inner}
}

func (r *countingRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	r.calls.Add(1)
	r.mu.Lock()
	r.args = append(r.args, args)
	r.mu.Unlock()
	return r.inner.Run(ctx, args...)
}

// RunTo preserves the streaming capability of the wrapped runner so
// instrumentation does not silently reintroduce full-output buffering.
func (r *countingRunner) RunTo(ctx context.Context, stdout, stderr io.Writer, args ...string) (cli.OutputStats, error) {
	r.calls.Add(1)
	r.mu.Lock()
	r.args = append(r.args, args)
	r.mu.Unlock()
	return cli.RunTo(r.inner, ctx, stdout, stderr, args...)
}

// Stream forwards to the inner runner when it supports streaming and
// counts the spawned child process.
func (r *countingRunner) Stream(ctx context.Context, args ...string) (io.ReadCloser, error) {
	s, ok := r.inner.(cli.Streamer)
	if !ok {
		return nil, fmt.Errorf("countingRunner: inner runner does not support streaming")
	}
	r.calls.Add(1)
	r.mu.Lock()
	r.args = append(r.args, args)
	r.mu.Unlock()
	return s.Stream(ctx, args...)
}

// External forwards the inner runner's externalness. Implementing
// cli.ExternalRunner keeps Run's reaper registration active around the
// counting scenarios, so they measure the production path; wrapping a
// test double stays non-external, like the double itself.
func (r *countingRunner) External() bool {
	er, ok := r.inner.(cli.ExternalRunner)
	return ok && er.External()
}

// ExternalBinary forwards the inner runner's binary, or "" when the
// inner runner is not external (Run then falls back to the engine
// default, which is unreachable because External reports false).
func (r *countingRunner) ExternalBinary() string {
	er, ok := r.inner.(cli.ExternalRunner)
	if !ok {
		return ""
	}
	return er.ExternalBinary()
}

func (r *countingRunner) count() int64 { return r.calls.Load() }

// streamExecRunner combines the log stream and exec test doubles so a
// ForAll(log, exec) scenario can run against one fake backend.
type streamExecRunner struct {
	*streamRunner
	execStdout string
}

func (r *streamExecRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) > 0 && args[0] == "exec" {
		r.mu.Lock()
		r.calls = append(r.calls, args)
		r.mu.Unlock()
		return []byte(r.execStdout), nil, nil
	}
	return r.streamRunner.Run(ctx, args...)
}

// TestCountingRunnerCountsEveryCall pins the counter to a known CLI
// call sequence.
func TestCountingRunnerCountsEveryCall(t *testing.T) {
	f := newTestRunner()
	r := newCountingRunner(f)

	// Seed the image into the fake store so the pull policy performs
	// only the existence check.
	f.imagePresent = true

	ctr := runTestContainer(t, r, WithExposedPorts("6379/tcp"))

	// Expected calls: image inspect (present, no pull), a second
	// addressability inspect for Apple's pinned reference, run, and the
	// post-create container identity verification. That verification also
	// seeds the short dynamic snapshot, so Endpoint does not spawn another
	// inspect.
	if got := r.count(); got != 4 {
		t.Fatalf("after Run: calls = %d, want 4", got)
	}
	if _, err := ctr.Endpoint(context.Background(), "6379/tcp"); err != nil {
		t.Fatalf("Endpoint: %v", err)
	}
	// Endpoint reuses the verified dynamic snapshot.
	if got := r.count(); got != 4 {
		t.Fatalf("after Endpoint: calls = %d, want 4", got)
	}
	if _, err := ctr.Endpoint(context.Background(), "6379/tcp"); err != nil {
		t.Fatalf("Endpoint again: %v", err)
	}
	// A second Endpoint within the dynamic TTL reuses the snapshot.
	if got := r.count(); got != 4 {
		t.Fatalf("after Endpoint within TTL: calls = %d, want 4", got)
	}

	// The wrapper forwards results unchanged.
	if got := len(f.calls); int64(got) != r.count() {
		t.Errorf("inner calls = %d, counted = %d", got, r.count())
	}
}

// TestRunForLogDefersInspectUntilFinalLifecycleCheck pins that a successful
// ForLog wait does not pay for an eager post-start inspect.
func TestRunForLogDefersInspectUntilFinalLifecycleCheck(t *testing.T) {
	inner := &streamRunner{
		fakeRunner: newTestRunner(),
		streamData: "Ready to accept connections\n",
	}
	inner.imagePresent = true
	r := newCountingRunner(inner)

	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(r), withEngine(appleEngine{}),
		WithWaitStrategy(wait.ForLog("Ready to accept connections")),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// image inspect + pinned-reference inspect + run + post-create
	// verification inspect + logs stream + final lifecycle inspect.
	if got := r.count(); got != 6 {
		t.Fatalf("after ForLog Run: calls = %d, want 6; calls = %v", got, r.args)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	inspectCalls := 0
	for _, args := range r.args {
		if len(args) > 0 && args[0] == "inspect" {
			inspectCalls++
		}
	}
	if inspectCalls != 2 {
		t.Fatalf("container inspect calls = %d, want post-create verification and final lifecycle check: %v", inspectCalls, r.args)
	}
}

// TestCountingRunnerExternalForwarding pins the cli.ExternalRunner
// forwarding: around the real ExecRunner the wrapper must stay
// external so Run keeps registering containers with the reaper, and
// around a test double it must not claim externalness.
func TestCountingRunnerExternalForwarding(t *testing.T) {
	t.Parallel()
	double := newCountingRunner(newTestRunner())
	if double.External() {
		t.Error("countingRunner around a test double reports external, want false")
	}

	external := newCountingRunner(&cli.ExecRunner{Binary: "docker"})
	if !external.External() {
		t.Error("countingRunner around ExecRunner reports external = false, want true")
	}
	if got := external.ExternalBinary(); got != "docker" {
		t.Errorf("ExternalBinary = %q, want %q", got, "docker")
	}
}

// stateOnlyWaitStrategy performs the final lifecycle observation real wait
// strategies make before success, without any probe of its own.
type stateOnlyWaitStrategy struct{}

func (stateOnlyWaitStrategy) WaitUntilReady(ctx context.Context, target wait.Target) error {
	stateTarget, ok := target.(wait.StateTarget)
	if !ok {
		return fmt.Errorf("wait target does not report state")
	}
	_, err := stateTarget.State(ctx)
	return err
}

// TestReuseAttachInvocationUpperBounds pins the CLI subprocess count for
// attaching to an existing running container. The leader reuses the ensure
// observation and image resolution, and the post-wait check reuses the wait's
// final lifecycle observation when it is fresh.
func TestReuseAttachInvocationUpperBounds(t *testing.T) {
	backends := reuseBackendFixtures()
	cases := []struct {
		name        string
		backend     reuseBackendFixture
		withoutWait int64
		withWait    int64
	}{
		// Docker: the container inspect and image inspect. The explicit
		// network keeps the daemon-default lookup out of the shared path.
		{name: "docker", backend: backends[0], withoutWait: 2, withWait: 3},
		// Apple additionally inspects its pinned reference for strict
		// image identity; the wait adds one final lifecycle inspect.
		{name: "apple", backend: backends[1], withoutWait: 3, withWait: 4},
	}
	for _, backendCase := range cases {
		backend := backendCase.backend
		t.Run(backendCase.name, func(t *testing.T) {
			t.Setenv("DOCKER_HOST", "")
			t.Setenv("DOCKER_CONTEXT", "")
			spec := backend.runningSpec()
			for _, tc := range []struct {
				name  string
				wait  wait.Strategy
				limit int64
			}{
				{name: "without wait", limit: backendCase.withoutWait},
				{name: "with wait", wait: stateOnlyWaitStrategy{}, limit: backendCase.withWait},
			} {
				t.Run(tc.name, func(t *testing.T) {
					inner := newReuseTransitionRunner(backend.inspect(spec), backend.inspect(spec), backend.eng)
					runner := newCountingRunner(inner)
					opts := []Option{
						WithName("shared"),
						WithReuse(),
						withRunner(runner),
						withEngine(backend.eng),
					}
					if backend.eng.name() == "docker" {
						opts = append(opts, WithDockerHost("unix:///var/run/docker.sock"), WithNetwork("bridge"))
					}
					if tc.wait != nil {
						opts = append(opts, WithWaitStrategy(tc.wait))
					}
					if _, err := Run(context.Background(), "redis:7-alpine", opts...); err != nil {
						t.Fatalf("Run: %v", err)
					}
					if got := runner.count(); got > tc.limit {
						t.Fatalf("CLI invocations = %d, want at most %d: %v", got, tc.limit, runner.args)
					}
				})
			}
		})
	}
}

// TestVerifyCreatedOwnershipSeedsDynamicSnapshot pins that the verified
// post-create observation answers dynamic reads and the first wait lifecycle
// probe without spawning another inspect.
func TestVerifyCreatedOwnershipSeedsDynamicSnapshot(t *testing.T) {
	t.Parallel()
	f := newTestRunner()
	f.creations = map[string]string{"myctr": testAppleCreationA}
	r := newCountingRunner(f)
	ctr := testAppleContainer(f, portSpec{Port: 6379, Proto: "tcp"})
	ctr.runner = r
	clock := installDynamicClock(ctr)

	cfg := newConfig()
	cfg.eng = appleEngine{}
	cfg.runner = r
	if _, err := verifyCreatedOwnership(context.Background(), ctr, cfg); err != nil {
		t.Fatalf("verifyCreatedOwnership: %v", err)
	}
	if got := r.count(); got != 1 {
		t.Fatalf("after verification: calls = %d, want 1", got)
	}
	if _, err := ctr.ContainerIP(context.Background()); err != nil {
		t.Fatalf("ContainerIP: %v", err)
	}
	target := waitTarget{c: ctr}
	if state, err := target.LifecycleState(context.Background()); err != nil || state != wait.StateRunning {
		t.Fatalf("LifecycleState = (%q, %v), want the verified Running observation", state, err)
	}
	if got := r.count(); got != 1 {
		t.Fatalf("after dynamic reads: calls = %d, want the verified snapshot reused", got)
	}
	clock.Advance(waitLifecycleReuseWindow)
	if state, err := target.LifecycleState(context.Background()); err != nil || state != wait.StateRunning {
		t.Fatalf("LifecycleState after reuse window = (%q, %v)", state, err)
	}
	if got := r.count(); got != 2 {
		t.Fatalf("after reuse window: calls = %d, want a fresh inspect", got)
	}
}

// TestWaitTargetStateAlwaysFreshWhileReusedStateIsBounded pins that State
// never reuses a cached observation while the optional initial-probe
// extension exposes one only inside the short reuse window.
func TestWaitTargetStateAlwaysFreshWhileReusedStateIsBounded(t *testing.T) {
	t.Parallel()
	validUID := strings.Repeat("a", 64)
	var inspects atomic.Int32
	runner := waitRunnerFunc(func(context.Context, ...string) ([]byte, []byte, error) {
		inspects.Add(1)
		return []byte(fmt.Sprintf(`[{"Id":%q,"Name":"/myctr","State":{"Status":"running"}}]`, validUID)), nil, nil
	})
	ctr := &Container{id: "myctr", runner: runner, eng: dockerEngine{}}
	ctr.pack().uid = validUID
	clock := installDynamicClock(ctr)
	target := waitTarget{c: ctr}

	if _, err := target.State(context.Background()); err != nil {
		t.Fatalf("State: %v", err)
	}
	if _, err := target.State(context.Background()); err != nil {
		t.Fatalf("second State: %v", err)
	}
	if got := inspects.Load(); got != 2 {
		t.Fatalf("State inspects = %d, want every State call to re-inspect", got)
	}
	if state, err := target.LifecycleState(context.Background()); err != nil || state != wait.StateRunning {
		t.Fatalf("LifecycleState = (%q, %v), want the recent Running observation", state, err)
	}
	if got := inspects.Load(); got != 2 {
		t.Fatalf("LifecycleState inspects = %d, want the recent Running observation reused", got)
	}
	clock.Advance(waitLifecycleReuseWindow)
	if _, err := target.LifecycleState(context.Background()); err != nil {
		t.Fatalf("LifecycleState after reuse window: %v", err)
	}
	if got := inspects.Load(); got != 3 {
		t.Fatalf("LifecycleState inspects = %d, want a fresh probe after the window", got)
	}
	if _, err := target.State(context.Background()); err != nil {
		t.Fatalf("State after LifecycleState: %v", err)
	}
	if got := inspects.Load(); got != 4 {
		t.Fatalf("State inspects = %d, want State to stay always fresh", got)
	}
}

// TestWaitTargetLifecycleStateRefreshesCachedNonRunning pins that a fresh
// cached Created observation is not returned as LifecycleState's result; the
// adapter re-inspects until it can reuse a Running observation.
func TestWaitTargetLifecycleStateRefreshesCachedNonRunning(t *testing.T) {
	t.Parallel()
	validUID := strings.Repeat("a", 64)
	responses := []string{
		fmt.Sprintf(`[{"Id":%q,"Name":"/myctr","State":{"Status":"created"}}]`, validUID),
		fmt.Sprintf(`[{"Id":%q,"Name":"/myctr","State":{"Status":"running"}}]`, validUID),
	}
	inspects := 0
	runner := waitRunnerFunc(func(context.Context, ...string) ([]byte, []byte, error) {
		index := inspects
		if index >= len(responses) {
			index = len(responses) - 1
		}
		inspects++
		return []byte(responses[index]), nil, nil
	})
	ctr := &Container{id: "myctr", runner: runner, eng: dockerEngine{}}
	ctr.pack().uid = validUID
	installDynamicClock(ctr)
	target := waitTarget{c: ctr}

	if state, err := target.State(context.Background()); err != nil || state != wait.StateCreated {
		t.Fatalf("State = (%q, %v), want the cached Created observation seeded", state, err)
	}
	if state, err := target.LifecycleState(context.Background()); err != nil || state != wait.StateRunning {
		t.Fatalf("LifecycleState = (%q, %v), want a fresh Running observation", state, err)
	}
	if inspects != 2 {
		t.Fatalf("inspects = %d, want the non-running cache to fall back to a fresh inspect", inspects)
	}
	if state, err := target.LifecycleState(context.Background()); err != nil || state != wait.StateRunning {
		t.Fatalf("LifecycleState within window = (%q, %v)", state, err)
	}
	if inspects != 2 {
		t.Fatalf("inspects = %d, want the fresh Running observation reused", inspects)
	}
}

// TestWaitForAllSharesLifecycleObservationAcrossChildren pins that the
// monitor, child initial probes, and composite final checks share one fresh
// observation per child instead of inspecting three times at each boundary.
func TestWaitForAllSharesLifecycleObservationAcrossChildren(t *testing.T) {
	t.Parallel()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	inner := &streamExecRunner{streamRunner: &streamRunner{
		fakeRunner: newTestRunner(),
		streamData: "ready\n",
	}}
	inner.creations = map[string]string{"myctr": testAppleCreationA}
	r := newCountingRunner(inner)
	ctr := &Container{
		id:       "myctr",
		runner:   r,
		eng:      appleEngine{},
		creation: testAppleCreationA,
		exposed:  []portSpec{{Port: 6379, Proto: "tcp"}},
	}
	installDynamicClock(ctr)
	target := fixedEndpointTarget{waitTarget: waitTarget{c: ctr}, endpoint: ln.Addr().String()}

	err = wait.ForAll(
		wait.ForListeningPort("6379/tcp"),
		wait.ForLog("ready"),
		wait.ForExec([]string{"true"}),
	).WithStartupTimeout(2*time.Second).WaitUntilReady(context.Background(), target)
	if err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}

	// monitor initial inspect, per-child fresh final checks: 4 inspects.
	// The port check uses the local endpoint, the log check streams one
	// line, and the exec check runs one command.
	if got := r.count(); got != 6 {
		t.Fatalf("calls = %d, want 4 inspects + logs + exec; calls = %v", got, r.args)
	}
	inspects := 0
	for _, args := range r.args {
		if len(args) > 0 && args[0] == "inspect" {
			inspects++
		}
	}
	if inspects != 4 {
		t.Fatalf("container inspect calls = %d, want monitor + one final per child; calls = %v", inspects, r.args)
	}
}

// fixedEndpointTarget overrides only Endpoint so the wait lifecycle probes
// still reach the container adapter.
type fixedEndpointTarget struct {
	waitTarget
	endpoint string
}

func (t fixedEndpointTarget) Endpoint(context.Context, string) (string, error) {
	return t.endpoint, nil
}

// TestRunForAllSharesLifecycleInspects runs the full Run path with a ForAll
// wait and asserts the post-create verification inspect feeds the wait and
// each child's final check feeds the composite final and next child's initial
// probe.
func TestRunForAllSharesLifecycleInspects(t *testing.T) {
	inner := &streamExecRunner{streamRunner: &streamRunner{
		fakeRunner: newTestRunner(),
		streamData: "Ready to accept connections\n",
	}}
	inner.imagePresent = true
	r := newCountingRunner(inner)

	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(r), withEngine(appleEngine{}),
		WithWaitStrategy(wait.ForAll(
			wait.ForLog("Ready to accept connections"),
			wait.ForExec([]string{"true"}),
		)))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// image inspect + pinned image inspect + run + post-create verification
	// inspect + logs stream + log final inspect + exec + exec final inspect.
	if got := r.count(); got != 8 {
		t.Fatalf("calls = %d, want 8; calls = %v", got, r.args)
	}
	inspects := 0
	for _, args := range r.args {
		if len(args) > 0 && args[0] == "inspect" {
			inspects++
		}
	}
	if inspects != 3 {
		t.Fatalf("container inspect calls = %d, want verification + one final per child; calls = %v", inspects, r.args)
	}
}

// TestForExitDefaultBackoffFindsQuickExitAndPreservesTimeout pins that the
// default ForExit poll backs off from 100ms to 1s so an exit inside a 900ms
// startup timeout is still observed, while the timeout remains a hard budget.
func TestForExitDefaultBackoffFindsQuickExitAndPreservesTimeout(t *testing.T) {
	t.Parallel()
	validUID := strings.Repeat("a", 64)
	inspects := 0
	r := newCountingRunner(waitRunnerFunc(func(context.Context, ...string) ([]byte, []byte, error) {
		inspects++
		status := "running"
		if inspects >= 3 {
			status = "exited"
		}
		return []byte(fmt.Sprintf(`[{"Id":%q,"Name":"/myctr","State":{"Status":%q,"ExitCode":0}}]`, validUID, status)), nil, nil
	}))
	ctr := &Container{id: "myctr", runner: r, eng: dockerEngine{}}
	ctr.pack().uid = validUID

	start := time.Now()
	err := wait.ForExit().
		WithStartupTimeout(900*time.Millisecond).
		WaitUntilReady(context.Background(), waitTarget{c: ctr})
	if err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond || elapsed >= 900*time.Millisecond {
		t.Fatalf("wait took %v, want the 100ms/200ms backoff before the 900ms timeout", elapsed)
	}
	if got := r.count(); got != 3 {
		t.Fatalf("inspects = %d, want 3 polls at 0ms, 100ms, and 300ms", got)
	}
}
