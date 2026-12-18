package container

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

func countRunnerArgs(r *countingRunner, prefix ...string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, args := range r.args {
		if len(args) < len(prefix) {
			continue
		}
		match := true
		for i, want := range prefix {
			if args[i] != want {
				match = false
				break
			}
		}
		if match {
			count++
		}
	}
	return count
}

func installProcessJoinHook(t *testing.T, onJoin func()) {
	t.Helper()
	previous := dockerProcessMetadata.flights.onJoin
	var once sync.Once
	dockerProcessMetadata.flights.onJoin = func(string) {
		once.Do(onJoin)
	}
	t.Cleanup(func() {
		dockerProcessMetadata.flights.onJoin = previous
	})
}

func newFixtureDockerRunner(t *testing.T) *dockerRunner {
	t.Helper()
	data, err := os.ReadFile("testdata/docker_inspect_v29.json")
	if err != nil {
		t.Fatal(err)
	}
	base := newDockerTestRunner()
	base.imagePresent = true
	return &dockerRunner{fakeRunner: base, inspectJSON: data}
}

// gatedDockerRunner serializes calls into the shared fake Docker CLI and
// holds the first context inspect until the parallel caller has joined.
type gatedDockerRunner struct {
	*dockerRunner
	mu          sync.Mutex
	started     chan struct{}
	release     chan struct{}
	startedOnce sync.Once
}

func (r *gatedDockerRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(args) > 1 && args[0] == "context" && args[1] == "inspect" {
		r.startedOnce.Do(func() {
			close(r.started)
			<-r.release
		})
	}
	return r.dockerRunner.Run(ctx, args...)
}

func TestPackageRunReusesDockerContextAndPlatformMetadata(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_CONFIG", "")

	r := newCountingRunner(newFixtureDockerRunner(t))
	for i := 0; i < 3; i++ {
		ctr, err := Run(context.Background(), "redis:7-alpine",
			WithName(fmt.Sprintf("repeat-%d", i)),
			WithExposedPorts("6379/tcp"),
			WithPullPolicy(PullNever),
			withEngine(dockerEngine{}),
			withRunner(r),
		)
		if err != nil {
			t.Fatalf("Run %d: %v", i, err)
		}
		if _, err := ctr.Endpoint(context.Background(), "6379/tcp"); err != nil {
			t.Fatalf("Endpoint %d: %v", i, err)
		}
	}
	if got := countRunnerArgs(r, "context", "inspect"); got != 1 {
		t.Fatalf("context inspect calls = %d, want 1 across repeated package Runs", got)
	}
	if got := countRunnerArgs(r, "version"); got != 0 {
		t.Fatalf("version calls = %d, want none: inspect platform determines the default network", got)
	}
}

func TestParallelPackageRunsShareDockerMetadata(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_CONFIG", "")

	inner := &gatedDockerRunner{
		dockerRunner: newFixtureDockerRunner(t),
		started:      make(chan struct{}),
		release:      make(chan struct{}),
	}
	r := newCountingRunner(inner)

	joined := make(chan struct{})
	installProcessJoinHook(t, func() { close(joined) })

	const parallel = 8
	start := make(chan struct{})
	errs := make(chan error, parallel)
	var wg sync.WaitGroup
	for i := 0; i < parallel; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ctr, err := Run(context.Background(), "redis:7-alpine",
				WithName(fmt.Sprintf("parallel-%d", i)),
				WithExposedPorts("6379/tcp"),
				WithPullPolicy(PullNever),
				withEngine(dockerEngine{}),
				withRunner(r),
			)
			if err == nil {
				_, err = ctr.Endpoint(context.Background(), "6379/tcp")
			}
			errs <- err
		}(i)
	}
	close(start)

	select {
	case <-inner.started:
	case <-time.After(5 * time.Second):
		t.Fatal("context inspect did not start")
	}
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("a parallel Run never joined the in-flight context lookup")
	}
	close(inner.release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("parallel Run: %v", err)
		}
	}

	if got := countRunnerArgs(r, "context", "inspect"); got != 1 {
		t.Fatalf("context inspect calls = %d, want 1 across parallel package Runs", got)
	}
	if got := countRunnerArgs(r, "version"); got != 0 {
		t.Fatalf("version calls = %d, want none: inspect platform determines the default network", got)
	}
}

func TestPackageReuseAttachSharesDockerMetadata(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_CONFIG", "")

	backend := reuseBackendFixtures()[0]
	if backend.name != "docker" {
		t.Fatalf("fixture order changed: got %q, want docker", backend.name)
	}
	data := backend.inspect(backend.runningSpec())
	r := newCountingRunner(newReuseTransitionRunner(data, data, backend.eng))

	for i := 0; i < 3; i++ {
		ctr, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(),
			WithExposedPorts("6379/tcp"),
			WithPullPolicy(PullNever),
			withEngine(dockerEngine{}),
			withRunner(r),
		)
		if err != nil {
			t.Fatalf("reuse attach %d: %v", i, err)
		}
		if ctr == nil {
			t.Fatalf("reuse attach %d returned no handle", i)
		}
	}
	if got := countRunnerArgs(r, "context", "inspect"); got != 1 {
		t.Fatalf("context inspect calls = %d, want 1 across reuse attaches", got)
	}
	if got := countRunnerArgs(r, "version"); got != 0 {
		t.Fatalf("version calls = %d, want none: inspect platform determines the default network", got)
	}
}

func TestDockerDefaultNetworkUsesInspectPlatform(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		platform string
		want     string
	}{
		{platform: "linux", want: dockerNetworkBridge},
		{platform: "linux/amd64", want: dockerNetworkBridge},
		{platform: "windows", want: dockerNetworkNAT},
		{platform: "windows/amd64", want: dockerNetworkNAT},
	} {
		t.Run(tc.platform, func(t *testing.T) {
			runner := newMetadataRunner()
			cfg := dockerMetadataConfig(nil, runner, "tcp://daemon-a:2375")
			info := &engineInfo{
				platform:     tc.platform,
				platformMeta: platformMetadataFromString(tc.platform),
			}
			if err := attachDefaultNetworkForConfig(context.Background(), cfg, info); err != nil {
				t.Fatalf("attach: %v", err)
			}
			if info.defaultNetwork != tc.want {
				t.Fatalf("default network = %q, want %q", info.defaultNetwork, tc.want)
			}
			if got := runner.versionCount(); got != 0 {
				t.Fatalf("version queries = %d, want none when inspect reports the platform", got)
			}
		})
	}
}

func TestDockerProcessMetadataCacheSeparatesEnvironmentAndRunner(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_CONFIG", "/config-a")

	inner := newDockerTestRunner()
	inner.contextJSON = `[{"Name":"ctx-a","Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`
	r := newCountingRunner(inner)
	if name, _, err := resolveDockerContextEndpoint(context.Background(), r, ""); err != nil || name != "ctx-a" {
		t.Fatalf("first resolution = %q, %v", name, err)
	}

	// A changed DOCKER_CONFIG must not reuse the previous environment's
	// cached context even though the runner and context name are identical.
	t.Setenv("DOCKER_CONFIG", "/config-b")
	inner.contextJSON = `[{"Name":"ctx-b","Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`
	if name, _, err := resolveDockerContextEndpoint(context.Background(), r, ""); err != nil || name != "ctx-b" {
		t.Fatalf("second resolution = %q, %v", name, err)
	}
	if got := countRunnerArgs(r, "context", "inspect"); got != 2 {
		t.Fatalf("context inspect calls = %d, want 2 after the environment changed", got)
	}

	// Another runner must not observe the first runner's cached context.
	otherInner := newDockerTestRunner()
	otherInner.contextJSON = `[{"Name":"ctx-c","Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`
	other := newCountingRunner(otherInner)
	if name, _, err := resolveDockerContextEndpoint(context.Background(), other, ""); err != nil || name != "ctx-c" {
		t.Fatalf("other runner resolution = %q, %v", name, err)
	}
	if got := countRunnerArgs(other, "context", "inspect"); got != 1 {
		t.Fatalf("other runner context inspect calls = %d, want 1", got)
	}
}

// retryContextRunner blocks the first context inspect on the test-provided
// function and answers later calls with a usable context.
type retryContextRunner struct {
	mu           sync.Mutex
	calls        int
	firstStarted chan struct{}
	firstOnce    sync.Once
	first        func(context.Context) error
}

func (r *retryContextRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) == 0 || args[0] != "context" {
		return nil, nil, nil
	}
	r.mu.Lock()
	r.calls++
	call := r.calls
	r.mu.Unlock()
	if call == 1 {
		r.firstOnce.Do(func() { close(r.firstStarted) })
		return nil, nil, r.first(ctx)
	}
	return []byte(`[{"Name":"ctx-ok","Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`), nil, nil
}

func (r *retryContextRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func TestNewClientBypassesProcessMetadataCache(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_CONFIG", "")

	inner := newDockerTestRunner()
	inner.contextJSON = `[{"Name":"ctx-old","Endpoints":{"docker":{"Host":"tcp://first-box:2375"}}}]`
	r := newCountingRunner(inner)
	if name, host, err := resolveDockerContextEndpoint(context.Background(), r, ""); err != nil || name != "ctx-old" || host != "tcp://first-box:2375" {
		t.Fatalf("prime resolution = %q/%q, %v", name, host, err)
	}

	inner.contextJSON = `[{"Name":"ctx-new","Endpoints":{"docker":{"Host":"tcp://second-box:2375"}}}]`
	client, err := NewClient(WithClientBackend("docker"), WithClientRunner(r))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if !client.IsRemote() || client.DefaultHost() != "second-box" {
		t.Fatalf("client target = remote %t host %q, want fresh second-box", client.IsRemote(), client.DefaultHost())
	}
	if got := countRunnerArgs(r, "context", "inspect"); got != 2 {
		t.Fatalf("context inspect calls = %d, want 2: NewClient must bypass the process cache", got)
	}
}

func TestDockerContextLookupRetriesAfterShorterLeaderTimeout(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_CONFIG", "")

	failFirst := make(chan struct{})
	runner := &retryContextRunner{
		firstStarted: make(chan struct{}),
		first: func(context.Context) error {
			<-failFirst
			return context.DeadlineExceeded
		},
	}
	joined := make(chan struct{})
	installProcessJoinHook(t, func() { close(joined) })

	firstCtx, cancelFirst := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancelFirst()
	firstDone := make(chan error, 1)
	go func() {
		_, _, err := resolveDockerContextEndpoint(firstCtx, runner, "")
		firstDone <- err
	}()
	<-runner.firstStarted

	secondCtx, cancelSecond := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelSecond()
	type result struct {
		name string
		err  error
	}
	secondDone := make(chan result, 1)
	go func() {
		name, _, err := resolveDockerContextEndpoint(secondCtx, runner, "")
		secondDone <- result{name: name, err: err}
	}()
	<-joined
	close(failFirst)

	if err := <-firstDone; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first caller error = %v, want DeadlineExceeded", err)
	}
	second := <-secondDone
	if second.err != nil || second.name != "ctx-ok" {
		t.Fatalf("longer-budget caller = %q, %v; want retry success", second.name, second.err)
	}
	if got := runner.count(); got != 2 {
		t.Fatalf("context inspect calls = %d, want 2 after the leader timed out", got)
	}
}

func TestDockerContextLookupRetriesAfterLeaderCancellation(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_CONFIG", "")

	runner := &retryContextRunner{
		firstStarted: make(chan struct{}),
		first: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}
	joined := make(chan struct{})
	installProcessJoinHook(t, func() { close(joined) })

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() {
		_, _, err := resolveDockerContextEndpoint(firstCtx, runner, "")
		firstDone <- err
	}()
	<-runner.firstStarted

	type result struct {
		name string
		err  error
	}
	secondDone := make(chan result, 1)
	go func() {
		name, _, err := resolveDockerContextEndpoint(context.Background(), runner, "")
		secondDone <- result{name: name, err: err}
	}()
	<-joined
	cancelFirst()

	if err := <-firstDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller error = %v, want Canceled", err)
	}
	second := <-secondDone
	if second.err != nil || second.name != "ctx-ok" {
		t.Fatalf("live caller = %q, %v; want retry success", second.name, second.err)
	}
	if got := runner.count(); got != 2 {
		t.Fatalf("context inspect calls = %d, want 2 after the leader was canceled", got)
	}
}

// ignoringCancelRunner deliberately ignores its context, like a custom runner
// that completes a query even after the caller gave up.
type ignoringCancelRunner struct {
	mu    sync.Mutex
	calls int
}

func (r *ignoringCancelRunner) Run(context.Context, ...string) ([]byte, []byte, error) {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return []byte(`[{"Name":"ctx-live","Endpoints":{"docker":{"Host":"tcp://live-box:2375"}}}]`), nil, nil
}

func (r *ignoringCancelRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func TestDockerContextLookupKeepsValueFromCancellationIgnoringRunner(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_CONFIG", "")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runner := &ignoringCancelRunner{}
	name, host, err := resolveDockerContextEndpoint(ctx, runner, "ctx-live")
	if err != nil {
		t.Fatalf("resolve canceled context = %v, want the runner's result", err)
	}
	if name != "ctx-live" || host != "tcp://live-box:2375" {
		t.Fatalf("resolution = %q/%q, want ctx-live/tcp://live-box:2375", name, host)
	}
	if got := runner.count(); got != 1 {
		t.Fatalf("context inspect calls = %d, want 1", got)
	}
}

func TestDockerContextCacheKeyIncludesEnvironmentAndBinary(t *testing.T) {
	t.Parallel()
	base := &cli.ExecRunner{Binary: "/bin/docker", Identity: "docker", Env: []string{"DOCKER_HOST=tcp://daemon-a:2375"}}
	key := dockerContextCacheKey(base, "ctx")
	for name, other := range map[string]*cli.ExecRunner{
		"host":    {Binary: "/bin/docker", Identity: "docker", Env: []string{"DOCKER_HOST=tcp://daemon-b:2375"}},
		"context": {Binary: "/bin/docker", Identity: "docker", Env: []string{"DOCKER_HOST=tcp://daemon-a:2375", "DOCKER_CONTEXT=ctx"}},
		"config":  {Binary: "/bin/docker", Identity: "docker", Env: []string{"DOCKER_HOST=tcp://daemon-a:2375", "DOCKER_CONFIG=/config"}},
		"binary":  {Binary: "/opt/docker", Identity: "docker", Env: []string{"DOCKER_HOST=tcp://daemon-a:2375"}},
	} {
		if otherKey := dockerContextCacheKey(other, "ctx"); otherKey == key {
			t.Errorf("%s change reused cache key %q", name, otherKey)
		}
	}
}

func TestDockerContextCacheKeyIncludesPathForBareBinary(t *testing.T) {
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_CONFIG", "")
	t.Setenv("PATH", "/bin/a")

	runner := &cli.ExecRunner{Binary: "docker", Identity: "docker"}
	base := dockerContextCacheKey(runner, "ctx")
	t.Setenv("PATH", "/bin/b")
	if key := dockerContextCacheKey(runner, "ctx"); key == base {
		t.Fatal("changing PATH reused the context cache key for a bare binary name")
	}
}

func TestDockerContextCacheKeyIncludesEffectiveHome(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_CONFIG", "")
	t.Setenv("HOME", "/home/a")
	t.Setenv("USERPROFILE", "/profile/a")

	r := newCountingRunner(newDockerTestRunner())
	base := dockerContextCacheKey(r, "")
	t.Setenv("HOME", "/home/b")
	if key := dockerContextCacheKey(r, ""); key == base {
		t.Fatal("changing HOME reused the context cache key")
	}
	t.Setenv("HOME", "/home/a")
	t.Setenv("USERPROFILE", "/profile/b")
	if key := dockerContextCacheKey(r, ""); key == base {
		t.Fatal("changing USERPROFILE reused the context cache key")
	}
}
