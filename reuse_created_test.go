package container

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

func TestCreatedReportsOrdinaryRun(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f)

	if !ctr.Created() {
		t.Error("Created() = false for a plain Run")
	}
	if ctr.Reused() {
		t.Error("Reused() = true for a plain Run")
	}
}

func TestCreatedDistinguishesReuseCreateFromAttach(t *testing.T) {
	f := newReuseCreateRunner()
	created, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(),
		withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	if !created.Created() || created.Reused() {
		t.Fatalf("creating caller Created() = %v, Reused() = %v", created.Created(), created.Reused())
	}

	attached, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(),
		withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if attached.Created() || !attached.Reused() {
		t.Fatalf("attaching caller Created() = %v, Reused() = %v", attached.Created(), attached.Reused())
	}
}

func TestSharedPreservesCreatedState(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f)
	shared := ctr.Shared()
	if shared == nil {
		t.Fatal("Shared() = nil")
	}
	if !shared.Created() || shared.Reused() {
		t.Fatalf("ordinary Shared handle Created() = %v, Reused() = %v", shared.Created(), shared.Reused())
	}
}

func TestSharedPreservesReusedState(t *testing.T) {
	f := &attachRunner{fakeRunner: newTestRunner(), state: "running"}
	f.imagePresent = true
	ctr, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithReuse(),
		withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	shared := ctr.Shared()
	if shared == nil {
		t.Fatal("Shared() = nil")
	}
	if shared.Created() || !shared.Reused() {
		t.Fatalf("reused Shared handle Created() = %v, Reused() = %v", shared.Created(), shared.Reused())
	}
}

// resettableReuseCreateRunner treats a successful delete as removing the
// generated container so a later Run must create a fresh generation.
type resettableReuseCreateRunner struct {
	*reuseCreateRunner
}

func newResettableReuseCreateRunner() *resettableReuseCreateRunner {
	return &resettableReuseCreateRunner{reuseCreateRunner: newReuseCreateRunner()}
}

func (r *resettableReuseCreateRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	out, stderr, err := r.reuseCreateRunner.Run(ctx, args...)
	if err == nil && args[0] == "delete" {
		r.mu.Lock()
		r.created.Store(false)
		r.labels = nil
		r.mu.Unlock()
	}
	return out, stderr, err
}

type blockingCreationRunner struct {
	*resettableReuseCreateRunner
	runStarted chan struct{}
	releaseRun chan struct{}
	deleted    chan struct{}
	startOnce  sync.Once
	deleteOnce sync.Once
}

func newBlockingCreationRunner() *blockingCreationRunner {
	return &blockingCreationRunner{
		resettableReuseCreateRunner: newResettableReuseCreateRunner(),
		runStarted:                  make(chan struct{}),
		releaseRun:                  make(chan struct{}),
		deleted:                     make(chan struct{}),
	}
}

func (r *blockingCreationRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "run" {
		r.startOnce.Do(func() { close(r.runStarted) })
		select {
		case <-r.releaseRun:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	out, stderr, err := r.resettableReuseCreateRunner.Run(ctx, args...)
	if err == nil && args[0] == "delete" {
		r.deleteOnce.Do(func() { close(r.deleted) })
	}
	return out, stderr, err
}

func TestReuseCanceledLeaderHandsCreatedToWaiter(t *testing.T) {
	f := newBlockingCreationRunner()
	joined := waitForReuseFlightJoin(t)

	var leaderHookRuns, waiterHookRuns, laterHookRuns atomic.Int32
	leaderCtx, cancel := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := Run(leaderCtx, "redis:7-alpine",
			WithName("shared"), WithReuse(),
			WithPostReadyHook(func(_ context.Context, c *Container) error {
				if c.Created() {
					leaderHookRuns.Add(1)
				}
				return nil
			}),
			withRunner(f), withEngine(appleEngine{}))
		leaderErr <- err
	}()
	<-f.runStarted

	type runResult struct {
		ctr *Container
		err error
	}
	waiterResult := make(chan runResult, 1)
	go func() {
		ctr, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(),
			WithPostReadyHook(func(_ context.Context, c *Container) error {
				if c.Created() {
					waiterHookRuns.Add(1)
				}
				return nil
			}),
			withRunner(f), withEngine(appleEngine{}))
		waiterResult <- runResult{ctr: ctr, err: err}
	}()
	<-joined

	cancel()
	if err := <-leaderErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader error = %v, want context.Canceled", err)
	}
	close(f.releaseRun)

	waiter := <-waiterResult
	if waiter.err != nil {
		t.Fatalf("waiter Run: %v", waiter.err)
	}
	if !waiter.ctr.Created() || waiter.ctr.Reused() {
		t.Fatalf("waiter Created() = %v, Reused() = %v", waiter.ctr.Created(), waiter.ctr.Reused())
	}
	if got := waiterHookRuns.Load(); got != 1 {
		t.Fatalf("created-gated waiter hook runs = %d, want 1", got)
	}
	if got := leaderHookRuns.Load(); got != 0 {
		t.Fatalf("canceled leader hook runs = %d, want 0", got)
	}
	if got := countRunnerCalls(f.fakeRunner, "run"); got != 1 {
		t.Fatalf("run calls = %d, want 1 shared create", got)
	}
	if got := countRunnerCalls(f.fakeRunner, "delete"); got != 0 {
		t.Fatalf("delete calls = %d, want 0 when a waiter receives creation", got)
	}

	later, err := Run(context.Background(), "redis:7-alpine",
		WithName("shared"), WithReuse(),
		WithPostReadyHook(func(_ context.Context, c *Container) error {
			if c.Created() {
				laterHookRuns.Add(1)
			}
			return nil
		}),
		withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("later Run: %v", err)
	}
	if later.Created() || !later.Reused() {
		t.Fatalf("later Created() = %v, Reused() = %v, want attach", later.Created(), later.Reused())
	}
	if got := laterHookRuns.Load(); got != 0 {
		t.Fatalf("created-gated later hook runs = %d, want 0", got)
	}
	if got := countRunnerCalls(f.fakeRunner, "run"); got != 1 {
		t.Fatalf("run calls = %d after later attach, want 1", got)
	}
}

func TestReuseCanceledLeaderWithoutWaiterDiscardsGeneration(t *testing.T) {
	f := newBlockingCreationRunner()
	leaderCtx, cancel := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := Run(leaderCtx, "redis:7-alpine",
			WithName("shared"), WithReuse(),
			withRunner(f), withEngine(appleEngine{}))
		leaderErr <- err
	}()
	<-f.runStarted

	cancel()
	if err := <-leaderErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader error = %v, want context.Canceled", err)
	}
	close(f.releaseRun)

	select {
	case <-f.deleted:
	case <-time.After(5 * time.Second):
		t.Fatal("abandoned reuse generation was not discarded")
	}

	var hookRuns atomic.Int32
	later, err := Run(context.Background(), "redis:7-alpine",
		WithName("shared"), WithReuse(),
		WithPostReadyHook(func(_ context.Context, c *Container) error {
			if c.Created() {
				hookRuns.Add(1)
			}
			return nil
		}),
		withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("later Run: %v", err)
	}
	if !later.Created() || later.Reused() {
		t.Fatalf("later Created() = %v, Reused() = %v, want a fresh generation", later.Created(), later.Reused())
	}
	if got := hookRuns.Load(); got != 1 {
		t.Fatalf("created-gated hook runs = %d, want 1", got)
	}
	if got := countRunnerCalls(f.fakeRunner, "run"); got != 2 {
		t.Fatalf("run calls = %d, want 2 (discarded generation plus replacement)", got)
	}
	if got := countRunnerCalls(f.fakeRunner, "delete"); got != 1 {
		t.Fatalf("delete calls = %d, want 1", got)
	}
}

func TestReuseCanceledCreatorDuringWaitDiscardsGeneration(t *testing.T) {
	f := newResettableReuseCreateRunner()
	ctx, cancel := context.WithCancel(context.Background())
	ctr, err := Run(ctx, "redis:7-alpine",
		WithName("shared"), WithReuse(),
		WithWaitStrategy(cancelOnSuccessStrategy{cancel: cancel}),
		withRunner(f), withEngine(appleEngine{}))
	if ctr != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = (%v, %v), want canceled without handle", ctr, err)
	}
	if got := countRunnerCalls(f.fakeRunner, "delete"); got != 1 {
		t.Fatalf("delete calls = %d, want 1 after creator cancellation", got)
	}

	var hookRuns atomic.Int32
	later, err := Run(context.Background(), "redis:7-alpine",
		WithName("shared"), WithReuse(),
		WithPostReadyHook(func(_ context.Context, c *Container) error {
			if c.Created() {
				hookRuns.Add(1)
			}
			return nil
		}),
		withRunner(f), withEngine(appleEngine{}))
	if err != nil {
		t.Fatalf("later Run: %v", err)
	}
	if !later.Created() || later.Reused() {
		t.Fatalf("later Created() = %v, Reused() = %v, want a fresh generation", later.Created(), later.Reused())
	}
	if got := hookRuns.Load(); got != 1 {
		t.Fatalf("created-gated hook runs = %d, want 1", got)
	}
	if got := countRunnerCalls(f.fakeRunner, "run"); got != 2 {
		t.Fatalf("run calls = %d, want 2", got)
	}
}

type discardWaitRunner struct {
	*blockingCreationRunner
	deleteStarted   chan struct{}
	releaseDelete   chan struct{}
	deleteErr       error
	deleteStartOnce sync.Once
}

func newDiscardWaitRunner(deleteErr error) *discardWaitRunner {
	return &discardWaitRunner{
		blockingCreationRunner: newBlockingCreationRunner(),
		deleteStarted:          make(chan struct{}),
		releaseDelete:          make(chan struct{}),
		deleteErr:              deleteErr,
	}
}

func (r *discardWaitRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "delete" {
		r.deleteStartOnce.Do(func() { close(r.deleteStarted) })
		select {
		case <-r.releaseDelete:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
		if r.deleteErr != nil {
			return nil, nil, r.deleteErr
		}
	}
	return r.blockingCreationRunner.Run(ctx, args...)
}

func startCanceledLeaderDiscard(t *testing.T, f *discardWaitRunner) {
	t.Helper()
	leaderCtx, cancel := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := Run(leaderCtx, "redis:7-alpine",
			WithName("shared"), WithReuse(),
			withRunner(f), withEngine(appleEngine{}))
		leaderErr <- err
	}()
	<-f.runStarted
	cancel()
	if err := <-leaderErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader error = %v, want context.Canceled", err)
	}
	close(f.releaseRun)
	select {
	case <-f.deleteStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("discard cleanup did not start")
	}
}

func TestReuseJoiningDuringDiscardRetriesAfterCleanup(t *testing.T) {
	f := newDiscardWaitRunner(nil)
	startCanceledLeaderDiscard(t, f)

	type runResult struct {
		ctr *Container
		err error
	}
	joined := make(chan runResult, 1)
	go func() {
		ctr, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(),
			withRunner(f), withEngine(appleEngine{}))
		joined <- runResult{ctr: ctr, err: err}
	}()
	select {
	case res := <-joined:
		t.Fatalf("Run returned while discard cleanup was in progress: (%v, %v)", res.ctr, res.err)
	case <-time.After(50 * time.Millisecond):
	}
	close(f.releaseDelete)

	res := <-joined
	if res.err != nil {
		t.Fatalf("joining Run: %v", res.err)
	}
	if !res.ctr.Created() || res.ctr.Reused() {
		t.Fatalf("joining Run Created() = %v, Reused() = %v, want a fresh generation", res.ctr.Created(), res.ctr.Reused())
	}
	if got := countRunnerCalls(f.fakeRunner, "run"); got != 2 {
		t.Fatalf("run calls = %d, want 2", got)
	}
	if got := countRunnerCalls(f.fakeRunner, "delete"); got != 1 {
		t.Fatalf("delete calls = %d, want 1", got)
	}
}

func TestReuseJoiningDuringDiscardReceivesCleanupError(t *testing.T) {
	deleteErr := &cli.CLIError{
		Binary:   "container",
		Args:     []string{"delete", "--force", "shared"},
		ExitCode: 1,
		Stderr:   "daemon down",
	}
	f := newDiscardWaitRunner(deleteErr)
	startCanceledLeaderDiscard(t, f)

	type runResult struct {
		ctr *Container
		err error
	}
	joined := make(chan runResult, 1)
	go func() {
		ctr, err := Run(context.Background(), "redis:7-alpine",
			WithName("shared"), WithReuse(),
			withRunner(f), withEngine(appleEngine{}))
		joined <- runResult{ctr: ctr, err: err}
	}()
	select {
	case res := <-joined:
		t.Fatalf("Run returned while discard cleanup was in progress: (%v, %v)", res.ctr, res.err)
	case <-time.After(50 * time.Millisecond):
	}
	close(f.releaseDelete)

	res := <-joined
	if res.ctr != nil {
		t.Fatalf("Run returned handle %v with cleanup failure", res.ctr)
	}
	if !errors.Is(res.err, ErrCleanupFailed) {
		t.Fatalf("Run error = %v, want ErrCleanupFailed", res.err)
	}
	if got := countRunnerCalls(f.fakeRunner, "run"); got != 1 {
		t.Fatalf("run calls = %d, want 1", got)
	}
}
