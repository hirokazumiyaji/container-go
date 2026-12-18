package container

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"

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
	// post-create container identity verification. Endpoint then pays for
	// a fresh dynamic inspect rather than reusing that identity cache.
	if got := r.count(); got != 4 {
		t.Fatalf("after Run: calls = %d, want 4", got)
	}
	if _, err := ctr.Endpoint(context.Background(), "6379/tcp"); err != nil {
		t.Fatalf("Endpoint: %v", err)
	}
	// Endpoint triggers a dynamic inspect and stores a short-TTL snapshot.
	if got := r.count(); got != 5 {
		t.Fatalf("after Endpoint: calls = %d, want 5", got)
	}
	if _, err := ctr.Endpoint(context.Background(), "6379/tcp"); err != nil {
		t.Fatalf("Endpoint again: %v", err)
	}
	// A second Endpoint within the dynamic TTL reuses the snapshot.
	if got := r.count(); got != 5 {
		t.Fatalf("after Endpoint within TTL: calls = %d, want 5", got)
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
