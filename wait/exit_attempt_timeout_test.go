package wait

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// hangingFirstExitTarget blocks its first ExitStatus call until that attempt's
// context ends, then reports a successful exit on the next attempt.
type hangingFirstExitTarget struct {
	*fakeTarget
	calls   atomic.Int32
	hangAll bool
}

func (t *hangingFirstExitTarget) ExitStatus(ctx context.Context) (ExitStatus, error) {
	call := t.calls.Add(1)
	if t.hangAll || call == 1 {
		<-ctx.Done()
		return ExitStatus{}, ctx.Err()
	}
	return stoppedStatus(0), nil
}

func TestForExitRetriesAfterHungExitStatusAttempt(t *testing.T) {
	t.Parallel()
	target := &hangingFirstExitTarget{fakeTarget: newFakeTarget()}
	start := time.Now()
	err := ForExit().
		WithPollInterval(time.Millisecond).
		WithStartupTimeout(120*time.Millisecond).
		WaitUntilReady(context.Background(), target)
	if err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
	if calls := target.calls.Load(); calls < 2 {
		t.Fatalf("ExitStatus calls = %d, want a retry after the hung attempt", calls)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("wait took %v, want completion within the startup budget", elapsed)
	}
}

// A hung ExitStatus attempt must still stop at the caller's deadline and
// report the timeout when every attempt fails.
func TestForExitHungAttemptsStillHonorStartupTimeout(t *testing.T) {
	t.Parallel()
	target := &hangingFirstExitTarget{fakeTarget: newFakeTarget(), hangAll: true}
	start := time.Now()
	err := ForExit().
		WithPollInterval(time.Millisecond).
		WithStartupTimeout(80*time.Millisecond).
		WaitUntilReady(context.Background(), target)
	if err == nil {
		t.Fatal("WaitUntilReady succeeded with a target that never completes")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("wait took %v, want the 80ms startup timeout", elapsed)
	}
	if calls := target.calls.Load(); calls < 2 {
		t.Fatalf("ExitStatus calls = %d, want at least one retry within the budget", calls)
	}
}
