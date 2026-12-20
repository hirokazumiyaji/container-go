package wait

import (
	"context"
	"fmt"
	"strconv"
	"time"
)

// defaultExitPollInterval is the first delay for the default ForExit poll.
// Every check is a lifecycle inspect that spawns a backend CLI process, so
// the delay backs off to defaultExitPollMaxInterval unless the caller sets an
// explicit poll interval. Starting at 100ms keeps short startup timeouts able
// to observe a quick exit.
const (
	defaultExitPollInterval    = defaultPollInterval
	defaultExitPollMaxInterval = time.Second
)

func nextExitPollInterval(current time.Duration) time.Duration {
	next := current * 2
	if next > defaultExitPollMaxInterval {
		return defaultExitPollMaxInterval
	}
	return next
}

// ExitStatus is a one-shot container's process result reported by an
// ExitCodeTarget. Its zero value means the target observed a state other than
// stopped.
type ExitStatus struct {
	// State is the container's lifecycle state at the observation.
	State State
	// Reported reports whether the backend supplied Code. It is meaningful
	// only when State is StateStopped.
	Reported bool
	// Code is the process exit code. It is meaningful only when Reported is
	// true.
	Code int
}

// ExitCodeTarget is an optional extension to Target for targets that can
// report a one-shot container's completion. ForExit returns a *ConfigError for
// targets that do not implement it.
type ExitCodeTarget interface {
	// ExitStatus reports the container's lifecycle state and, once it has
	// stopped, the backend-reported exit code. A backend that omits the exit
	// code reports StateStopped with Reported false.
	ExitStatus(ctx context.Context) (ExitStatus, error)
}

// ExitStrategy waits until a one-shot container stops with an accepted exit
// code.
type ExitStrategy struct {
	options
	exitCode    int
	exitCodeSet bool
	exitMatcher func(int) bool
	matcherSet  bool
}

// ForExit waits for a one-shot container to stop and accepts exit code 0 as
// success. Any other exit code fails the wait immediately. It is intended for
// job-like containers (database migrations, seeders, configuration
// generators) whose completion is the readiness signal, unlike the other
// strategies, which treat a stopped container as a lifecycle failure. Use
// WithExitCode or WithExitCodeMatcher to accept a different result.
// By default the exit-status poll backs off from 100ms to a 1s cap.
//
// ForExit needs a target implementing the optional ExitCodeTarget interface;
// the container adapter does. A custom target without it fails immediately
// with a *ConfigError. Validate rejects ForExit inside ForAll or ForAny:
// those composites require the container to be running after every child
// succeeds.
func ForExit() *ExitStrategy {
	return &ExitStrategy{}
}

// clone returns a copy of the strategy. Builders derive a new value from the
// receiver so a strategy shared by parallel callers cannot be reconfigured
// through another caller's options.
func (s *ExitStrategy) clone() *ExitStrategy {
	cloned := *s
	return &cloned
}

// WithExitCode accepts exactly code and fails any other result immediately.
func (s *ExitStrategy) WithExitCode(code int) *ExitStrategy {
	cloned := s.clone()
	cloned.exitCode, cloned.exitCodeSet = code, true
	cloned.exitMatcher, cloned.matcherSet = nil, false
	return cloned
}

// WithExitCodeMatcher replaces the default exit-code-zero check. It also
// clears a fixed code set by WithExitCode.
func (s *ExitStrategy) WithExitCodeMatcher(matcher func(code int) bool) *ExitStrategy {
	cloned := s.clone()
	cloned.exitMatcher, cloned.matcherSet = matcher, true
	cloned.exitCode, cloned.exitCodeSet = 0, false
	return cloned
}

// WithStartupTimeout sets how long the strategy waits before failing. The
// default is 60s; zero restores the default and a negative value is rejected
// as a *ConfigError.
func (s *ExitStrategy) WithStartupTimeout(d time.Duration) *ExitStrategy {
	cloned := s.clone()
	cloned.startupTimeout = d
	return cloned
}

// WithPollInterval sets a fixed delay between exit-status checks and disables
// the default backoff. By default ForExit starts at 100ms and doubles the
// delay after each check up to a 1s cap; zero selects that default backoff and
// a negative value is rejected as a *ConfigError.
func (s *ExitStrategy) WithPollInterval(d time.Duration) *ExitStrategy {
	cloned := s.clone()
	cloned.pollInterval = d
	return cloned
}

func (s *ExitStrategy) validate() error {
	if err := s.options.validate("ForExit"); err != nil {
		return err
	}
	if s.exitCodeSet && s.exitCode < 0 {
		return &ConfigError{
			Strategy: "ForExit",
			Field:    "exit code",
			Value:    strconv.Itoa(s.exitCode),
			Reason:   "exit code must not be negative",
		}
	}
	if s.matcherSet && s.exitMatcher == nil {
		return &ConfigError{
			Strategy: "ForExit",
			Field:    "exit code matcher",
			Reason:   "exit code matcher must not be nil",
		}
	}
	return nil
}

func (s *ExitStrategy) WaitUntilReady(ctx context.Context, target Target) (retErr error) {
	defer func() { retErr = safeDiagnosticError(retErr) }()
	if err := s.validate(); err != nil {
		return err
	}
	exitTarget, ok := target.(ExitCodeTarget)
	if !ok {
		return &ConfigError{
			Strategy: "ForExit",
			Field:    "target",
			Value:    fmt.Sprintf("%T", target),
			Reason:   "target does not report container exit status",
		}
	}
	matcher := s.exitMatcher
	switch {
	case matcher != nil:
	case s.exitCodeSet:
		want := s.exitCode
		matcher = func(code int) bool { return code == want }
	default:
		matcher = func(code int) bool { return code == 0 }
	}
	pollOptions := s.options
	backoff := pollOptions.pollInterval == 0
	if backoff {
		pollOptions.pollInterval = defaultExitPollInterval
	}
	timeout, interval := pollOptions.effective()
	return waitForExit(ctx, exitTarget, matcher, timeout, interval, backoff)
}

// exitAttemptTimeout bounds one ExitStatus observation so a hung inspect
// cannot consume the whole startup budget. When less than twice this value
// remains, the attempt budget shrinks to half the remaining time so at least
// one retry still fits.
var exitAttemptTimeout = 5 * time.Second

func exitAttemptBudget(waitCtx context.Context) time.Duration {
	deadline, ok := waitCtx.Deadline()
	if !ok {
		return exitAttemptTimeout
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return 0
	}
	if remaining < 2*exitAttemptTimeout {
		return remaining / 2
	}
	return exitAttemptTimeout
}

// waitForExit polls completion instead of readiness: a stopped container is
// the success condition, so the generic poll lifecycle check (which requires
// the container to stay running) does not apply.
func waitForExit(ctx context.Context, target ExitCodeTarget, accept func(int) bool, timeout, interval time.Duration, backoff bool) error {
	const what = "wait for container exit"
	callerCtx := ctx
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var lastErr error
	terminationErr := func() error {
		return waitContextTerminationError(callerCtx, waitCtx, what, timeout, lastErr, nil)
	}
	for {
		if err := terminationErr(); err != nil {
			return err
		}
		attemptTimeout := exitAttemptBudget(waitCtx)
		attemptCtx, attemptCancel := context.WithTimeout(waitCtx, attemptTimeout)
		status, err := target.ExitStatus(attemptCtx)
		attemptTimedOut := attemptCtx.Err() != nil && waitCtx.Err() == nil && callerCtx.Err() == nil
		attemptCancel()
		if terminalErr := terminationErr(); terminalErr != nil {
			return terminalErr
		}
		switch {
		case attemptTimedOut:
			lastErr = fmt.Errorf("exit status check timed out after %v", attemptTimeout)
		case err != nil:
			if filtered := nonContextCause(err); filtered != nil {
				lastErr = filtered
			}
			if isPermanentCheckError(err) || permanentProbeError(err) {
				cause := permanentCause(err)
				if filtered := nonContextCause(cause); filtered != nil {
					return wrapWaitCause(what, filtered)
				}
			}
		default:
			state := canonicalState(status.State)
			switch {
			case state == StateStopped:
				if !status.Reported {
					return fmt.Errorf("%s: container stopped but the backend did not report an exit code", what)
				}
				if accept(status.Code) {
					return nil
				}
				return fmt.Errorf("%s: container exited with code %d", what, status.Code)
			case terminalWaitState(state):
				return waitStoppedStateError(what, state, lastErr, nil)
			}
		}

		timer := time.NewTimer(interval)
		if backoff {
			interval = nextExitPollInterval(interval)
		}
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return terminationErrOrTimeout(terminationErr(), what, timeout, lastErr, nil)
		case <-timer.C:
		}
	}
}
