package wait

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// compositeDrainTimeout bounds collection of child results after a
// composite context ends; non-cooperative children cannot hold the caller.
const compositeDrainTimeout = 100 * time.Millisecond

// anyChildResult carries one ForAny child's result and the final observation
// slot that child's own final check may have populated.
type anyChildResult struct {
	err         error
	observation *finalObservation
}

// AllStrategy waits for every strategy, in order.
type AllStrategy struct {
	strategies     []Strategy
	startupTimeout time.Duration
}

// ForAll waits for every strategy, in order. The composite owns a copy of the
// supplied slice, so the caller cannot replace a child after construction.
func ForAll(strategies ...Strategy) *AllStrategy {
	return &AllStrategy{strategies: slices.Clone(strategies)}
}

// clone returns a strategy with an independent child slice. Builders derive a
// new value from the receiver so a composite shared by parallel callers cannot
// be reconfigured through another caller's options.
func (s *AllStrategy) clone() *AllStrategy {
	cloned := *s
	cloned.strategies = slices.Clone(s.strategies)
	return &cloned
}

// WithStartupTimeout bounds the total time spent waiting across all
// strategies in the sequence. The composite is unbounded by default; a
// non-positive d leaves the sequence unbounded, relying on each strategy's
// own startup timeout. Negative values retain the original composite-wait
// compatibility meaning.
func (s *AllStrategy) WithStartupTimeout(d time.Duration) *AllStrategy {
	cloned := s.clone()
	cloned.startupTimeout = d
	return cloned
}

func (s *AllStrategy) DiagnosticValues() []string {
	var values []string
	for _, child := range s.strategies {
		values = append(values, DiagnosticValues(child)...)
	}
	return values
}

func (s *AllStrategy) validate() error {
	// Negative composite timeouts historically meant unbounded. Keep
	// that compatibility while still validating every child.
	return validateStrategies(s.strategies)
}

func (s *AllStrategy) WaitUntilReady(ctx context.Context, target Target) (retErr error) {
	return s.waitUntilReady(ctx, target, nil)
}

func (s *AllStrategy) waitUntilReady(ctx context.Context, target Target, observation *finalObservation) (retErr error) {
	defer func() { retErr = safeStrategyError(retErr, s) }()
	if err := s.validate(); err != nil {
		return err
	}

	callerCtx := ctx
	// Always derive a cancelable context, even without a composite timeout.
	// The lifecycle monitor and the running child share it, so returning from
	// this call stops the 1 Hz inspect before the caller's context ends.
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var startupDeadline time.Time
	if s.startupTimeout > 0 {
		startupDeadline = time.Now().Add(s.startupTimeout)
		var timeoutCancel context.CancelFunc
		waitCtx, timeoutCancel = context.WithDeadline(waitCtx, startupDeadline)
		defer timeoutCancel()
	}
	callerDeadline, callerHasDeadline := callerCtx.Deadline()
	if err := allContextError(callerCtx, waitCtx, s.startupTimeout, startupDeadline, callerDeadline, callerHasDeadline, "before waiting"); err != nil {
		return err
	}

	lifecycleErr, lifecycleDone, err := startLifecycleMonitor(waitCtx, target, "wait for all")
	if err != nil {
		return err
	}
	defer func() {
		cancel()
		<-lifecycleDone
	}()

	for i, strategy := range s.strategies {
		if err := allContextError(callerCtx, waitCtx, s.startupTimeout, startupDeadline, callerDeadline, callerHasDeadline, fmt.Sprintf("before strategy %d", i)); err != nil {
			return err
		}

		childObservation := newFinalObservation()
		result := make(chan error, 1)
		if builtIn, ok := builtInChild(strategy); ok {
			go func() {
				result <- builtIn.waitUntilReady(waitCtx, target, childObservation)
			}()
		} else {
			// Custom strategies cannot publish into the parent's final-check
			// slot; the composite re-inspects instead.
			childObservation = nil
			go func(strategy Strategy) {
				result <- strategy.WaitUntilReady(waitCtx, target)
			}(strategy)
		}

		select {
		case lifecycleErrValue := <-lifecycleErr:
			return lifecycleErrValue
		case err := <-result:
			select {
			case lifecycleErrValue := <-lifecycleErr:
				return lifecycleErrValue
			default:
			}
			if err != nil {
				term := allContextError(callerCtx, waitCtx, s.startupTimeout, startupDeadline, callerDeadline, callerHasDeadline, fmt.Sprintf("in strategy %d", i))
				if term == nil && s.startupTimeout > 0 && !time.Now().Before(startupDeadline) && !callerOwnsDeadline(callerDeadline, callerHasDeadline, startupDeadline) && errors.Is(err, context.DeadlineExceeded) && callerCtx.Err() == nil {
					// A child can observe the derived deadline just before the
					// parent context records Err. Treat that boundary as the
					// composite's startup timeout rather than leaking a generic
					// child deadline.
					term = newWaitError(fmt.Sprintf("wait for all: startup timeout %v elapsed in strategy %d", s.startupTimeout, i), context.DeadlineExceeded)
				}
				if term != nil {
					// Unwrap now exposes the complete child tree, so the
					// termination reason's own context error stays reachable
					// without extracting a single primary cause here.
					return newWaitError(fmt.Sprintf("wait for all: %v (strategy %d: %v)", term, i, err), term, err)
				}
				return err
			}
			if err := allContextError(callerCtx, waitCtx, s.startupTimeout, startupDeadline, callerDeadline, callerHasDeadline, fmt.Sprintf("after strategy %d", i)); err != nil {
				return err
			}
			if finalErr := finalLifecycleCheck(waitCtx, target, "wait for all", childObservation, observation); finalErr != nil {
				if err := allContextError(callerCtx, waitCtx, s.startupTimeout, startupDeadline, callerDeadline, callerHasDeadline, fmt.Sprintf("after strategy %d final check", i)); err != nil {
					return errors.Join(err, finalErr)
				}
				return finalErr
			}
			select {
			case lifecycleErrValue := <-lifecycleErr:
				return lifecycleErrValue
			default:
			}
		case <-waitCtx.Done():
			term := allContextError(callerCtx, waitCtx, s.startupTimeout, startupDeadline, callerDeadline, callerHasDeadline, fmt.Sprintf("in strategy %d", i))
			if term == nil {
				term = context.Canceled
			}
			return drainCompositeResult(result, term)
		}
	}
	return nil
}

func allContextError(callerCtx, waitCtx context.Context, startupTimeout time.Duration, startupDeadline, callerDeadline time.Time, callerHasDeadline bool, phase string) error {
	if err := callerCtx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return newWaitError(fmt.Sprintf("wait for all: caller deadline elapsed %s", phase), err)
		}
		return newWaitError(fmt.Sprintf("wait for all: caller context ended %s", phase), err)
	}
	if err := waitCtx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) && callerOwnsDeadline(callerDeadline, callerHasDeadline, startupDeadline) {
			return newWaitError(fmt.Sprintf("wait for all: caller deadline elapsed %s", phase), context.DeadlineExceeded)
		}
		if startupTimeout > 0 && errors.Is(err, context.DeadlineExceeded) {
			return newWaitError(fmt.Sprintf("wait for all: startup timeout %v elapsed in %s", startupTimeout, phase), context.DeadlineExceeded)
		}
		return newWaitError(fmt.Sprintf("wait for all: context ended %s", phase), err)
	}
	return nil
}

// callerOwnsDeadline reports whether the wait context's deadline comes from
// the caller. A composite without its own startup deadline derives only a
// cancel context from the caller, so any deadline there belongs to the caller.
func callerOwnsDeadline(callerDeadline time.Time, callerHasDeadline bool, startupDeadline time.Time) bool {
	return callerHasDeadline && (startupDeadline.IsZero() || !callerDeadline.After(startupDeadline))
}

// AnyStrategy waits until one of the strategies succeeds.
type AnyStrategy struct {
	strategies     []Strategy
	startupTimeout time.Duration
}

// ForAny waits until one of the strategies succeeds. It requires at least one
// strategy; Validate rejects an empty ForAny. The composite owns a copy of the
// supplied slice, so the caller cannot replace a child after construction.
func ForAny(strategies ...Strategy) *AnyStrategy {
	return &AnyStrategy{strategies: slices.Clone(strategies)}
}

// clone returns a strategy with an independent child slice. Builders derive a
// new value from the receiver so a composite shared by parallel callers cannot
// be reconfigured through another caller's options.
func (s *AnyStrategy) clone() *AnyStrategy {
	cloned := *s
	cloned.strategies = slices.Clone(s.strategies)
	return &cloned
}

// WithStartupTimeout bounds the total time spent waiting for any
// strategy to succeed. The composite is unbounded by default; a non-positive
// d leaves the wait unbounded, relying on each strategy's own startup
// timeout. Negative values retain the original composite-wait compatibility
// meaning.
func (s *AnyStrategy) WithStartupTimeout(d time.Duration) *AnyStrategy {
	cloned := s.clone()
	cloned.startupTimeout = d
	return cloned
}

func (s *AnyStrategy) DiagnosticValues() []string {
	var values []string
	for _, child := range s.strategies {
		values = append(values, DiagnosticValues(child)...)
	}
	return values
}

func (s *AnyStrategy) validate() error {
	if len(s.strategies) == 0 {
		return invalidConfigf("ForAny", "strategies", "", "must contain at least one strategy")
	}
	// Negative composite timeouts historically meant unbounded. Keep
	// that compatibility while still validating every child.
	return validateStrategies(s.strategies)
}

func (s *AnyStrategy) WaitUntilReady(ctx context.Context, target Target) (retErr error) {
	return s.waitUntilReady(ctx, target, nil)
}

func (s *AnyStrategy) waitUntilReady(ctx context.Context, target Target, observation *finalObservation) (retErr error) {
	defer func() { retErr = safeStrategyError(retErr, s) }()
	if err := s.validate(); err != nil {
		return err
	}
	callerCtx := ctx
	if err := callerCtx.Err(); err != nil {
		return newWaitError("wait for any: caller context ended before waiting", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	waitCtx := runCtx
	var startupDeadline time.Time
	if s.startupTimeout > 0 {
		startupDeadline = time.Now().Add(s.startupTimeout)
		var timeoutCancel context.CancelFunc
		waitCtx, timeoutCancel = context.WithDeadline(runCtx, startupDeadline)
		defer timeoutCancel()
	}
	callerDeadline, callerHasDeadline := callerCtx.Deadline()

	lifecycleErr, lifecycleDone, err := startLifecycleMonitor(waitCtx, target, "wait for any")
	if err != nil {
		return err
	}
	defer func() {
		cancel()
		<-lifecycleDone
	}()

	results := make(chan anyChildResult, len(s.strategies))
	for _, strategy := range s.strategies {
		if builtIn, ok := builtInChild(strategy); ok {
			childObservation := newFinalObservation()
			go func(strategy builtInStrategy, observation *finalObservation) {
				results <- anyChildResult{
					err:         strategy.waitUntilReady(waitCtx, target, observation),
					observation: observation,
				}
			}(builtIn, childObservation)
		} else {
			go func(strategy Strategy) {
				results <- anyChildResult{err: strategy.WaitUntilReady(waitCtx, target)}
			}(strategy)
		}
	}

	var errs []error
	remaining := len(s.strategies)
	for remaining > 0 {
		select {
		case lifecycleErrValue := <-lifecycleErr:
			cancel()
			return lifecycleErrValue
		case result := <-results:
			err := result.err
			remaining--
			select {
			case lifecycleErrValue := <-lifecycleErr:
				cancel()
				return lifecycleErrValue
			default:
			}
			if terminal := anyContextError(callerCtx, waitCtx, s.startupTimeout, startupDeadline, callerDeadline, callerHasDeadline); terminal != nil {
				errs = append(errs, err)
				cancel()
				childErrs := drainCompositeResults(results, remaining)
				return errors.Join(append([]error{terminal}, append(errs, childErrs...)...)...)
			}
			if err == nil {
				if finalErr := finalLifecycleCheck(waitCtx, target, "wait for any", result.observation, observation); finalErr != nil {
					// Classify against the still-live wait context before
					// canceling so a filtered backend probe cause is not
					// joined with a synthetic context.Canceled from cleanup.
					if terminal := anyContextError(callerCtx, waitCtx, s.startupTimeout, startupDeadline, callerDeadline, callerHasDeadline); terminal != nil {
						cancel()
						return errors.Join(terminal, finalErr)
					}
					cancel()
					return finalErr
				}
				select {
				case lifecycleErrValue := <-lifecycleErr:
					cancel()
					return lifecycleErrValue
				default:
				}
				return nil
			}
			errs = append(errs, err)
		case <-waitCtx.Done():
			terminalErr := anyContextError(callerCtx, waitCtx, s.startupTimeout, startupDeadline, callerDeadline, callerHasDeadline)
			if terminalErr == nil {
				// A custom Context may close Done without exposing Err.
				terminalErr = context.Canceled
			}
			cancel()
			childErrs := drainCompositeResults(results, remaining)
			return errors.Join(append([]error{terminalErr}, append(errs, childErrs...)...)...)
		}
	}
	return errors.Join(errs...)
}

func finalLifecycleCheck(ctx context.Context, target Target, what string, child, parent *finalObservation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Cap the whole retry sequence even when the composite wait context is
	// unbounded (no WithStartupTimeout + Background). Child startup timeouts
	// no longer apply once WaitUntilReady has returned successfully.
	checkCtx, cancel := context.WithTimeout(ctx, finalLifecycleProbeTimeout)
	defer cancel()
	var lastErr error
	for {
		if err := checkCtx.Err(); err != nil {
			return newWaitError(fmt.Sprintf("%s: final lifecycle check: %s", what, err), err, lastErr)
		}
		if at, ok := child.recentRunning(time.Now()); ok {
			parent.publishRunning(at)
			return nil
		}
		probeCtx, probeCancel := context.WithTimeout(checkCtx, lifecycleProbeTimeout)
		if err := probeCtx.Err(); err != nil {
			probeCancel()
			return newWaitError(fmt.Sprintf("%s: final lifecycle check: %s", what, err), err, lastErr)
		}
		state, err := targetState(probeCtx, target)
		observedAt := time.Now()
		probeErr := probeCtx.Err()
		probeCancel()
		// Retain only non-context branches so a mixed Join(context, backend)
		// probe cannot make the composite result match context.Canceled while
		// the caller context is still active.
		rawErr := err
		if filtered := nonContextCause(err); filtered != nil {
			err = filtered
			lastErr = filtered
		} else {
			err = nil
		}
		if ctxErr := checkCtx.Err(); ctxErr != nil {
			return newWaitError(fmt.Sprintf("%s: final lifecycle check: %s", what, ctxErr), ctxErr, lastErr)
		}
		if probeErr != nil {
			if err := waitForReconnect(checkCtx, defaultPollInterval); err != nil {
				return newWaitError(fmt.Sprintf("%s: final lifecycle check: %s", what, err), err, lastErr)
			}
			continue
		}
		if err != nil {
			if permanentProbeError(err) || isPermanentCheckError(err) {
				return fmt.Errorf("%s: final lifecycle check: %w", what, err)
			}
			if waitErr := waitForReconnect(checkCtx, defaultPollInterval); waitErr != nil {
				return newWaitError(fmt.Sprintf("%s: final lifecycle check: %s", what, waitErr), waitErr, lastErr)
			}
			continue
		}
		if rawErr != nil {
			// Context-only probe while the check budget remains: retry instead
			// of treating StateUnknown as a hard failure (mirrors
			// finalLifecycleError).
			if waitErr := waitForReconnect(checkCtx, defaultPollInterval); waitErr != nil {
				return newWaitError(fmt.Sprintf("%s: final lifecycle check: %s", what, waitErr), waitErr, lastErr)
			}
			continue
		}
		if terminalWaitState(state) {
			return stateFailure(what, state, nil, lastErr)
		}
		if state != StateRunning {
			return fmt.Errorf("%s: final lifecycle state %s; want running", what, state)
		}
		parent.publishRunning(observedAt)
		return nil
	}
}

// startLifecycleMonitor reports a terminal lifecycle change on the returned
// channel. The done channel closes when the monitor goroutine has stopped, so
// a composite can wait for the 1 Hz inspect to end before returning.
func startLifecycleMonitor(ctx context.Context, target Target, what string) (<-chan error, <-chan struct{}, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", what, err)
	}
	lifecycleErr := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var lastStateErr error
		check := func(reuse bool) bool {
			probeCtx, cancel := boundedProbeContext(ctx, lifecycleProbeTimeout)
			var state State
			var err error
			if reuse {
				state, err = targetStateReusable(probeCtx, target)
			} else {
				state, err = targetState(probeCtx, target)
			}
			probeErr := probeCtx.Err()
			cancel()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false
			}
			if filtered := nonContextCause(err); filtered != nil {
				err = filtered
			} else {
				err = nil
			}
			if probeErr != nil {
				if err != nil {
					lastStateErr = err
				}
				return true
			}
			if err != nil {
				if permanentProbeError(err) || isPermanentCheckError(err) {
					lifecycleErr <- fmt.Errorf("%s: %w", what, err)
					return false
				}
				lastStateErr = err
				return true
			}
			if terminalWaitState(state) {
				lifecycleErr <- stateFailure(what, state, nil, lastStateErr)
				return false
			}
			return true
		}
		if !check(true) {
			return
		}
		ticker := time.NewTicker(stateCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !check(false) {
					return
				}
			}
		}
	}()
	return lifecycleErr, done, nil
}

func drainCompositeResult(result <-chan error, contextErr error) error {
	timer := time.NewTimer(compositeDrainTimeout)
	defer timer.Stop()
	select {
	case childErr := <-result:
		return errors.Join(contextErr, childErr)
	case <-timer.C:
		return contextErr
	}
}

func drainCompositeResults(results <-chan anyChildResult, count int) []error {
	if count <= 0 {
		return nil
	}
	childErrs := make([]error, 0, count)
	timer := time.NewTimer(compositeDrainTimeout)
	defer timer.Stop()
	for received := 0; received < count; received++ {
		select {
		case result := <-results:
			if result.err != nil {
				childErrs = append(childErrs, result.err)
			}
		case <-timer.C:
			return childErrs
		}
	}
	return childErrs
}

func anyContextError(callerCtx, waitCtx context.Context, startupTimeout time.Duration, startupDeadline, callerDeadline time.Time, callerHasDeadline bool) error {
	if err := callerCtx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return newWaitError("wait for any: caller deadline elapsed", err)
		}
		return newWaitError("wait for any: caller context ended", err)
	}
	if err := waitCtx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) && callerOwnsDeadline(callerDeadline, callerHasDeadline, startupDeadline) {
			return newWaitError("wait for any: caller deadline elapsed", context.DeadlineExceeded)
		}
		if startupTimeout > 0 && errors.Is(err, context.DeadlineExceeded) {
			return newWaitError(fmt.Sprintf("wait for any: startup timeout %v elapsed", startupTimeout), context.DeadlineExceeded)
		}
		return newWaitError("wait for any: context ended", err)
	}
	return nil
}
