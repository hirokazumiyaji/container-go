package container

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

func TestReuseAttachCopiesWithFiles(t *testing.T) {
	f := &attachRunner{fakeRunner: newTestRunner(), state: "running"}
	f.imagePresent = true
	src := filepath.Join(t.TempDir(), "fixture.txt")
	if err := os.WriteFile(src, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(), WithFiles(File{HostPath: src, ContainerPath: "/fixture.txt"}),
		withRunner(f), withEngine(appleEngine{})); err != nil {
		t.Fatalf("Run: %v", err)
	}

	call := f.callWith("cp")
	if call == nil || len(call) != 3 || call[0] != "cp" || call[1] == src || call[2] != "myctr:/fixture.txt" {
		t.Fatalf("cp call = %v, want staged attach copy to myctr:/fixture.txt", call)
	}
}

func TestReuseAttachPullAlwaysPulls(t *testing.T) {
	f := &attachRunner{fakeRunner: newTestRunner(), state: "running"}
	f.imagePresent = true

	if _, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(), WithPullPolicy(PullAlways),
		withRunner(f), withEngine(appleEngine{})); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if f.pullCalls != 1 {
		t.Fatalf("pulls = %d, want 1 for PullAlways attach", f.pullCalls)
	}
}

type reusePullFailRunner struct {
	*attachRunner
}

func (r *reusePullFailRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "pull" || (args[0] == "image" && len(args) > 1 && args[1] == "pull") {
		r.mu.Lock()
		r.calls = append(r.calls, args)
		r.mu.Unlock()
		return nil, nil, &cli.CLIError{Args: args, ExitCode: 1, Stderr: "injected pull failure"}
	}
	return r.attachRunner.Run(ctx, args...)
}

func TestReuseAttachPullAlwaysPropagatesFailure(t *testing.T) {
	base := &attachRunner{fakeRunner: newTestRunner(), state: "running"}
	base.imagePresent = true
	f := &reusePullFailRunner{attachRunner: base}

	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(), WithPullPolicy(PullAlways),
		withRunner(f), withEngine(appleEngine{}))
	if err == nil || !strings.Contains(err.Error(), "injected pull failure") {
		t.Fatalf("error = %v, want pull failure", err)
	}
	if f.callWith("run") != nil {
		t.Fatal("run issued after PullAlways attach pull failure")
	}
}

type reusePullThenMismatchRunner struct {
	*attachRunner
	pulled atomic.Bool
}

func (r *reusePullThenMismatchRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "pull" || (args[0] == "image" && len(args) > 1 && args[1] == "pull") {
		r.mu.Lock()
		r.calls = append(r.calls, args)
		r.mu.Unlock()
		r.pulled.Store(true)
		return nil, nil, nil
	}
	if args[0] == "inspect" {
		image := "redis:7-alpine@sha256:1111111111111111111111111111111111111111111111111111111111111111"
		digest := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		if r.pulled.Load() {
			image = "redis:7-alpine@sha256:2222222222222222222222222222222222222222222222222222222222222222"
			digest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		}
		r.mu.Lock()
		r.calls = append(r.calls, args)
		r.mu.Unlock()
		return []byte(reuseInspectJSONWithDigest(args[len(args)-1], "running", image, digest)), nil, nil
	}
	return r.attachRunner.Run(ctx, args...)
}

func TestReusePullAlwaysRechecksImageAfterPull(t *testing.T) {
	base := &attachRunner{fakeRunner: newTestRunner(), state: "running"}
	base.imagePresent = true
	f := &reusePullThenMismatchRunner{attachRunner: base}

	_, err := Run(context.Background(), "redis:7-alpine@sha256:1111111111111111111111111111111111111111111111111111111111111111",
		WithName("myctr"), WithReuse(), WithPullPolicy(PullAlways),
		withRunner(f), withEngine(appleEngine{}))
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("error = %v, want post-pull image mismatch", err)
	}
	if f.callWith("delete") != nil {
		t.Fatal("post-pull mismatch must not delete the running shared container")
	}
}

type reuseCopyFailRunner struct {
	*attachRunner
}

func (r *reuseCopyFailRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "cp" {
		r.mu.Lock()
		r.calls = append(r.calls, args)
		r.mu.Unlock()
		return nil, nil, &cli.CLIError{Args: args, ExitCode: 1, Stderr: "injected copy failure"}
	}
	return r.attachRunner.Run(ctx, args...)
}

func TestReuseAttachWithFilesFailureLeavesSharedContainer(t *testing.T) {
	base := &attachRunner{fakeRunner: newTestRunner(), state: "running"}
	base.imagePresent = true
	f := &reuseCopyFailRunner{attachRunner: base}
	src := filepath.Join(t.TempDir(), "fixture.txt")
	if err := os.WriteFile(src, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(), WithFiles(File{HostPath: src, ContainerPath: "/fixture.txt"}),
		withRunner(f), withEngine(appleEngine{}))
	if err == nil || !strings.Contains(err.Error(), "injected copy failure") {
		t.Fatalf("error = %v, want copy failure", err)
	}
	if f.callWith("delete") != nil {
		t.Fatal("attach copy failure must not delete the shared container")
	}
}

type blockingReuseRunner struct {
	*reuseCreateRunner
	runStarted chan struct{}
	releaseRun chan struct{}
	startOnce  sync.Once
}

func newBlockingReuseRunner() *blockingReuseRunner {
	return &blockingReuseRunner{
		reuseCreateRunner: newReuseCreateRunner(),
		runStarted:        make(chan struct{}),
		releaseRun:        make(chan struct{}),
	}
}

func (r *blockingReuseRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "run" {
		r.startOnce.Do(func() { close(r.runStarted) })
		select {
		case <-r.releaseRun:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	return r.reuseCreateRunner.Run(ctx, args...)
}

func waitForReuseFlightJoin(t *testing.T) <-chan struct{} {
	t.Helper()
	joined := make(chan struct{})
	var once sync.Once
	old := reuseFlights.onJoin
	reuseFlights.onJoin = func(string) {
		once.Do(func() { close(joined) })
	}
	t.Cleanup(func() { reuseFlights.onJoin = old })
	return joined
}

func countRunnerCalls(r *fakeRunner, subcommand string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, call := range r.calls {
		if len(call) > 0 && call[0] == subcommand {
			n++
		}
	}
	return n
}

func TestReuseConcurrentLeaderAndWaiterApplyOwnFiles(t *testing.T) {
	f := newBlockingReuseRunner()
	dir := t.TempDir()
	leaderFile := filepath.Join(dir, "leader.txt")
	waiterFile := filepath.Join(dir, "waiter.txt")
	for _, path := range []string{leaderFile, waiterFile} {
		if err := os.WriteFile(path, []byte(filepath.Base(path)), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	joined := waitForReuseFlightJoin(t)
	leaderErr := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(), WithFiles(File{HostPath: leaderFile, ContainerPath: "/leader.txt"}),
			withRunner(f), withEngine(appleEngine{}))
		leaderErr <- err
	}()
	<-f.runStarted

	waiterErr := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(), WithFiles(File{HostPath: waiterFile, ContainerPath: "/waiter.txt"}),
			withRunner(f), withEngine(appleEngine{}))
		waiterErr <- err
	}()
	<-joined
	close(f.releaseRun)

	if err := <-leaderErr; err != nil {
		t.Fatalf("leader: %v", err)
	}
	if err := <-waiterErr; err != nil {
		t.Fatalf("waiter: %v", err)
	}
	if got := countRunnerCalls(f.fakeRunner, "cp"); got != 2 {
		t.Fatalf("cp calls = %d, want one copy per caller", got)
	}
}

// reuseContentBorrowRunner blocks create like blockingReuseRunner and records
// the staged WithFiles Content bytes seen by cp.
type reuseContentBorrowRunner struct {
	*blockingReuseRunner
	mu         sync.Mutex
	stagedData []byte
}

func (r *reuseContentBorrowRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) >= 3 && args[0] == "cp" && strings.Contains(args[2], ":") {
		data, err := os.ReadFile(args[1])
		if err != nil {
			return nil, nil, err
		}
		r.mu.Lock()
		r.stagedData = append([]byte(nil), data...)
		r.mu.Unlock()
	}
	return r.blockingReuseRunner.Run(ctx, args...)
}

func (r *reuseContentBorrowRunner) stagedContent() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]byte(nil), r.stagedData...)
}

func TestReuseCanceledLeaderContentBufferIsSafeToReuse(t *testing.T) {
	// Reproduce issue #416 without a wall-clock race: hold create on a
	// channel, cancel the leader, mutate File.Content in place, then resume.
	// Creation must still stage the original bytes for waiting callers.
	inner := newBlockingReuseRunner()
	runner := &reuseContentBorrowRunner{blockingReuseRunner: inner}
	content := []byte("before")

	joined := waitForReuseFlightJoin(t)
	leaderCtx, cancel := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := Run(leaderCtx, "redis:7-alpine",
			WithName("shared"), WithReuse(),
			WithFiles(File{Content: content, ContainerPath: "/payload.txt"}),
			withRunner(runner), withEngine(appleEngine{}))
		leaderErr <- err
	}()
	<-inner.runStarted

	waiterErr := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(),
			withRunner(runner), withEngine(appleEngine{}))
		waiterErr <- err
	}()
	<-joined

	cancel()
	if err := <-leaderErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader = %v, want context.Canceled", err)
	}
	copy(content, []byte("AFTER!"))
	close(inner.releaseRun)

	if err := <-waiterErr; err != nil {
		t.Fatalf("waiter: %v", err)
	}
	if got := string(runner.stagedContent()); got != "before" {
		t.Fatalf("staged content = %q, want original bytes after canceled leader reused its buffer", got)
	}
}

func TestReuseConcurrentPullAlwaysWaiterPullsBeforeAttach(t *testing.T) {
	f := &inspectGatedReuseRunner{
		reuseCreateRunner: newReuseCreateRunner(),
		inspectStarted:    make(chan struct{}),
		releaseInspect:    make(chan struct{}),
	}
	joined := waitForReuseFlightJoin(t)
	leaderErr := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(), withRunner(f), withEngine(appleEngine{}))
		leaderErr <- err
	}()
	<-f.inspectStarted

	waiterErr := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(), WithPullPolicy(PullAlways),
			withRunner(f), withEngine(appleEngine{}))
		waiterErr <- err
	}()

	var err error
	select {
	case err = <-waiterErr:
	case <-joined:
		close(f.releaseInspect)
		leader := <-leaderErr
		waiter := <-waiterErr
		t.Fatalf("PullAlways waiter joined PullMissing leader flight: waiter=%v leader=%v", waiter, leader)
	}
	close(f.releaseInspect)

	if err != nil {
		t.Fatalf("waiter: %v", err)
	}
	if err := <-leaderErr; err != nil {
		t.Fatalf("leader: %v", err)
	}
	if f.pullCalls != 1 {
		t.Fatalf("pulls = %d, want one pull from the PullAlways waiter", f.pullCalls)
	}
}

// inspectGatedReuseRunner holds the first container inspect so a concurrent
// caller can complete its own ensure flight before the leader resumes.
type inspectGatedReuseRunner struct {
	*reuseCreateRunner
	mu             sync.Mutex
	inspects       int
	inspectStarted chan struct{}
	releaseInspect chan struct{}
}

func (r *inspectGatedReuseRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) > 0 && args[0] == "inspect" {
		r.mu.Lock()
		r.inspects++
		first := r.inspects == 1
		r.mu.Unlock()
		if first {
			close(r.inspectStarted)
			select {
			case <-r.releaseInspect:
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
	}
	return r.reuseCreateRunner.Run(ctx, args...)
}

func TestReuseSequentialPullAlwaysPullsEveryAttach(t *testing.T) {
	f := &attachRunner{fakeRunner: newTestRunner(), state: "running"}
	f.imagePresent = true
	for i := range 2 {
		if _, err := Run(context.Background(), "redis:7-alpine",
			WithName("myctr"), WithReuse(), WithPullPolicy(PullAlways),
			withRunner(f), withEngine(appleEngine{})); err != nil {
			t.Fatalf("attach %d: %v", i, err)
		}
	}
	if f.pullCalls != 2 {
		t.Fatalf("pulls = %d, want one pull per sequential attach", f.pullCalls)
	}
}

func TestReuseCreatePullAlwaysDoesNotPullTwice(t *testing.T) {
	f := newReuseCreateRunner()
	if _, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(), WithPullPolicy(PullAlways),
		withRunner(f), withEngine(appleEngine{})); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if f.pullCalls != 1 {
		t.Fatalf("pulls = %d, want one fetch for the creating caller", f.pullCalls)
	}
}

type concurrentPullRunner struct {
	*attachRunner
	pullStarted chan struct{}
	releasePull chan struct{}
	startOnce   sync.Once
}

func (r *concurrentPullRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "pull" || (args[0] == "image" && len(args) > 1 && args[1] == "pull") {
		r.startOnce.Do(func() {
			close(r.pullStarted)
			<-r.releasePull
		})
	}
	return r.attachRunner.Run(ctx, args...)
}

func TestReuseConcurrentPullAlwaysBothPull(t *testing.T) {
	base := &attachRunner{fakeRunner: newTestRunner(), state: "running"}
	base.imagePresent = true
	r := &concurrentPullRunner{
		attachRunner: base,
		pullStarted:  make(chan struct{}),
		releasePull:  make(chan struct{}),
	}

	err1 := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("myctr"), WithReuse(), WithPullPolicy(PullAlways),
			withRunner(r), withEngine(appleEngine{}))
		err1 <- err
	}()
	<-r.pullStarted

	err2 := make(chan error, 1)
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("myctr"), WithReuse(), WithPullPolicy(PullAlways),
			withRunner(r), withEngine(appleEngine{}))
		err2 <- err
	}()

	close(r.releasePull)
	if err := <-err1; err != nil {
		t.Fatalf("first caller: %v", err)
	}
	if err := <-err2; err != nil {
		t.Fatalf("second caller: %v", err)
	}
	if r.pullCalls != 2 {
		t.Fatalf("pullCalls = %d, want each PullAlways caller to perform its own pull", r.pullCalls)
	}
}
