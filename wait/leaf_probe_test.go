package wait

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLeafPollRejectsStopDuringSuccessfulCheck(t *testing.T) {
	t.Parallel()
	target := newLifecycleTarget(StateRunning)
	target.stateScript = []struct {
		state State
		err   error
	}{
		{state: StateRunning},
		{state: StateStopped},
	}

	err := poll(
		context.Background(),
		options{startupTimeout: time.Second, pollInterval: time.Millisecond},
		target,
		"wait for test",
		func(context.Context) error { return nil },
	)
	if err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("error = %v, want stopped lifecycle failure", err)
	}
}

func TestForLogRejectsStopDuringMatch(t *testing.T) {
	t.Parallel()
	target := newLifecycleTarget(StateRunning)
	target.stateScript = []struct {
		state State
		err   error
	}{
		{state: StateStopped},
	}
	target.logStreams = []io.ReadCloser{
		io.NopCloser(strings.NewReader("ready\n")),
	}

	err := ForLog("ready").
		WithStartupTimeout(time.Second).
		WithPollInterval(time.Millisecond).
		WaitUntilReady(context.Background(), target)
	if err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("error = %v, want stopped lifecycle failure", err)
	}
}

type transientTailReader struct {
	sent bool
}

func (r *transientTailReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, "ready\n"), nil
	}
	return 0, errors.New("temporary log transport failure")
}

func (*transientTailReader) Close() error { return nil }

func TestTransientScannerErrorDoesNotCommitReplayOrOccurrence(t *testing.T) {
	t.Parallel()
	target := newLifecycleTarget(StateRunning)
	target.logStreams = []io.ReadCloser{
		&transientTailReader{},
		io.NopCloser(strings.NewReader("ready\n")),
		io.NopCloser(strings.NewReader("ready\nready\n")),
	}

	err := ForLog("ready").
		WithOccurrence(2).
		WithStartupTimeout(time.Second).
		WithPollInterval(time.Millisecond).
		WaitUntilReady(context.Background(), target)
	if err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
	if got := target.logCalls; got != 3 {
		t.Fatalf("FollowLogs calls = %d, want transient partial replay to be discarded", got)
	}
}

type cancelingMissingTarget struct {
	cancel context.CancelFunc
}

func (*cancelingMissingTarget) Endpoint(context.Context, string) (string, error) {
	return "127.0.0.1:1", nil
}
func (*cancelingMissingTarget) Running(context.Context) (bool, error) { return true, nil }
func (*cancelingMissingTarget) FollowLogs(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}
func (*cancelingMissingTarget) ExecCommand(context.Context, []string) (int, error) {
	return 0, nil
}
func (t *cancelingMissingTarget) State(context.Context) (State, error) {
	t.cancel()
	return StateUnknown, fmt.Errorf("inspect raced cancellation: %w", ErrTargetNotFound)
}

func TestLeafStateProbePrefersCallerCancellation(t *testing.T) {
	t.Parallel()
	t.Run("poll", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		target := &cancelingMissingTarget{cancel: cancel}
		err := poll(ctx, options{startupTimeout: time.Second, pollInterval: time.Millisecond}, target, "wait for test", func(context.Context) error { return nil })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if errors.Is(err, ErrTargetNotFound) {
			t.Fatalf("error = %v, disappearance hid cancellation", err)
		}
	})

	t.Run("log", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		target := &cancelingMissingTarget{cancel: cancel}
		err := ForLog("ready").WithStartupTimeout(time.Second).WaitUntilReady(ctx, target)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if errors.Is(err, ErrTargetNotFound) {
			t.Fatalf("error = %v, disappearance hid cancellation", err)
		}
	})
}

type deadlineMissingTarget struct {
	stateCalls atomic.Int32
}

func (*deadlineMissingTarget) Endpoint(context.Context, string) (string, error) {
	return "127.0.0.1:1", nil
}
func (*deadlineMissingTarget) Running(context.Context) (bool, error) { return true, nil }
func (*deadlineMissingTarget) FollowLogs(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}
func (*deadlineMissingTarget) ExecCommand(context.Context, []string) (int, error) {
	return 0, nil
}
func (t *deadlineMissingTarget) State(ctx context.Context) (State, error) {
	t.stateCalls.Add(1)
	<-ctx.Done()
	return StateUnknown, fmt.Errorf("inspect raced deadline: %w", ErrTargetNotFound)
}

func TestLeafStateProbePrefersDeadline(t *testing.T) {
	t.Parallel()
	t.Run("poll", func(t *testing.T) {
		target := &deadlineMissingTarget{}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		err := poll(ctx, options{startupTimeout: time.Second, pollInterval: time.Millisecond}, target, "wait for test", func(context.Context) error { return nil })
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
		if errors.Is(err, ErrTargetNotFound) {
			t.Fatalf("error = %v, disappearance hid deadline", err)
		}
	})

	t.Run("log", func(t *testing.T) {
		target := &deadlineMissingTarget{}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		err := ForLog("ready").WithStartupTimeout(time.Second).WaitUntilReady(ctx, target)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
		if errors.Is(err, ErrTargetNotFound) {
			t.Fatalf("error = %v, disappearance hid deadline", err)
		}
	})
}

type probeBudgetTarget struct {
	budgets []time.Duration
}

func (*probeBudgetTarget) Endpoint(context.Context, string) (string, error) {
	return "127.0.0.1:1", nil
}
func (*probeBudgetTarget) Running(context.Context) (bool, error) { return true, nil }
func (*probeBudgetTarget) FollowLogs(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}
func (*probeBudgetTarget) ExecCommand(context.Context, []string) (int, error) {
	return 0, nil
}
func (t *probeBudgetTarget) State(ctx context.Context) (State, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		t.budgets = append(t.budgets, 0)
		return StateRunning, nil
	}
	t.budgets = append(t.budgets, time.Until(deadline))
	return StateRunning, nil
}

func TestPollBoundsLifecycleProbes(t *testing.T) {
	previous := lifecycleProbeTimeout
	lifecycleProbeTimeout = 20 * time.Millisecond
	t.Cleanup(func() { lifecycleProbeTimeout = previous })

	target := &probeBudgetTarget{}
	err := poll(
		context.Background(),
		options{startupTimeout: time.Second, pollInterval: time.Millisecond},
		target,
		"wait for test",
		func(context.Context) error { return nil },
	)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if len(target.budgets) < 2 {
		t.Fatalf("State calls = %d, want the initial and final lifecycle probes", len(target.budgets))
	}
	for i, budget := range target.budgets {
		if budget <= 0 || budget > 100*time.Millisecond {
			t.Errorf("State probe %d budget = %v, want bounded by the lifecycle probe timeout", i, budget)
		}
	}
}

// reusableStateOverrideTarget offers a shared lifecycle probe through the
// optional extension while State keeps returning its current state.
type reusableStateOverrideTarget struct {
	*fakeTarget
	reused      State
	reusedCalls atomic.Int32
}

func (t *reusableStateOverrideTarget) LifecycleState(context.Context) (State, error) {
	t.reusedCalls.Add(1)
	return t.reused, nil
}

// TestFinalLifecycleProbeIgnoresReusableState pins that the final check
// re-inspects even when the target offers a cached Running observation, so a
// stop during the readiness check is detected through wrapper targets too.
func TestFinalLifecycleProbeIgnoresReusableState(t *testing.T) {
	t.Parallel()
	target := &reusableStateOverrideTarget{
		fakeTarget: newFakeTarget(),
		reused:     StateRunning,
	}
	target.state.Store(StateStopped)
	err := poll(
		context.Background(),
		options{startupTimeout: time.Second, pollInterval: time.Millisecond},
		target,
		"wait for test",
		func(context.Context) error { return nil },
	)
	if err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("error = %v, want stopped lifecycle failure from a fresh State probe", err)
	}
	if got := target.reusedCalls.Load(); got != 1 {
		t.Fatalf("LifecycleState calls = %d, want only the initial probe to use the cache", got)
	}
	if got := target.stateCalls.Load(); got != 1 {
		t.Fatalf("State calls = %d, want the final lifecycle check to re-inspect once", got)
	}
}
