package container

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/wait"
)

func TestRunTimeoutBoundsReadinessWait(t *testing.T) {
	f := newTestRunner()
	f.imagePresent = true
	start := time.Now()
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(f), withEngine(appleEngine{}),
		WithRunTimeout(250*time.Millisecond),
		WithWaitStrategy(wait.ForExit().WithStartupTimeout(3*time.Second)),
	)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Run succeeded, want run timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("Run took %v, want it bounded by the 250ms run timeout", elapsed)
	}
}

func TestRunTimeoutBoundsPostReadyHook(t *testing.T) {
	f := newTestRunner()
	f.imagePresent = true
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := Run(context.Background(), "redis:7-alpine",
			WithName("myctr"), withRunner(f), withEngine(appleEngine{}),
			WithRunTimeout(250*time.Millisecond),
			WithPostReadyHook(func(ctx context.Context, _ *Container) error {
				<-ctx.Done()
				return ctx.Err()
			}),
		)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Run succeeded, want run timeout error")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Run error = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
			t.Fatalf("Run took %v, want it bounded by the 250ms run timeout", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after the run timeout expired in a post-ready hook")
	}
}

// blockingCopyRunner blocks the backend cp command until its context ends.
type blockingCopyRunner struct {
	*fakeRunner
}

func (r *blockingCopyRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if len(args) > 0 && args[0] == "cp" {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	return r.fakeRunner.Run(ctx, args...)
}

func TestRunTimeoutBoundsFileCopy(t *testing.T) {
	base := newTestRunner()
	base.imagePresent = true
	r := &blockingCopyRunner{fakeRunner: base}
	start := time.Now()
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(r), withEngine(appleEngine{}),
		WithRunTimeout(250*time.Millisecond),
		WithFiles(FileFromContent("/tmp/input.txt", []byte("hello"))),
	)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Run succeeded, want copy timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("Run took %v, want it bounded by the 250ms run timeout", elapsed)
	}
}
