package wait

import (
	"context"
	"fmt"
	"time"
)

// HealthcheckStrategy waits until the container's Docker HEALTHCHECK
// reports healthy.
type HealthcheckStrategy struct {
	options
	// tolerateUnhealthy keeps polling after an unhealthy verdict so a
	// start_period-less probe that recovers to healthy can still succeed.
	tolerateUnhealthy bool
}

// ForHealthcheck waits for the image's Docker HEALTHCHECK to report
// healthy. Docker reports starting while the check is still running, which
// keeps polling. unhealthy is terminal by default; use
// WithFailOnUnhealthy(false) to keep polling through an unhealthy verdict
// until the check recovers to healthy or the startup timeout expires. An
// image without a HEALTHCHECK fails immediately with a ConfigError, and a
// target that cannot report healthcheck status (including Apple Container)
// is rejected rather than retried.
func ForHealthcheck() *HealthcheckStrategy {
	// Health reads the Docker adapter's lifecycle snapshot, which the poll's
	// 1 Hz state probe refreshes. Polling faster than that cadence does not
	// spawn additional CLI processes.
	return &HealthcheckStrategy{options: options{stateFirst: true}}
}

// clone returns a copy of the strategy. Builders derive a new value from the
// receiver so a strategy shared by parallel callers cannot be reconfigured
// through another caller's options.
func (s *HealthcheckStrategy) clone() *HealthcheckStrategy {
	cloned := *s
	return &cloned
}

// WithStartupTimeout sets how long the strategy waits before failing. The
// default is 60s; zero restores the default and a negative value is rejected
// as a *ConfigError.
func (s *HealthcheckStrategy) WithStartupTimeout(d time.Duration) *HealthcheckStrategy {
	cloned := s.clone()
	cloned.startupTimeout = d
	return cloned
}

// WithPollInterval sets the delay between healthcheck status checks. The
// default is 100ms; zero restores the default and a negative value is rejected
// as a *ConfigError.
func (s *HealthcheckStrategy) WithPollInterval(d time.Duration) *HealthcheckStrategy {
	cloned := s.clone()
	cloned.pollInterval = d
	return cloned
}

// WithFailOnUnhealthy changes whether Docker's unhealthy verdict ends the
// wait. The default is true. WithFailOnUnhealthy(false) treats unhealthy as a
// transient status and keeps polling until the container reports healthy or
// the wait times out, which fits images whose HEALTHCHECK can recover without
// a configured start period. A missing or unknown health status remains
// fatal.
func (s *HealthcheckStrategy) WithFailOnUnhealthy(fail bool) *HealthcheckStrategy {
	cloned := s.clone()
	cloned.tolerateUnhealthy = !fail
	return cloned
}

func (s *HealthcheckStrategy) validate() error {
	return s.options.validate("ForHealthcheck")
}

func (s *HealthcheckStrategy) WaitUntilReady(ctx context.Context, target Target) (retErr error) {
	return s.waitUntilReady(ctx, target, nil)
}

func (s *HealthcheckStrategy) waitUntilReady(ctx context.Context, target Target, observation *finalObservation) (retErr error) {
	defer func() { retErr = safeDiagnosticError(retErr) }()
	if err := s.validate(); err != nil {
		return err
	}
	healthTarget, ok := target.(HealthTarget)
	if !ok {
		return &ConfigError{
			Strategy: "ForHealthcheck",
			Field:    "target",
			Value:    fmt.Sprintf("%T", target),
			Reason:   "target does not report Docker HEALTHCHECK status",
		}
	}

	return pollWithObservation(ctx, s.options, target, "wait for container healthcheck", func(ctx context.Context) error {
		health, err := healthTarget.Health(ctx)
		if err != nil {
			return err
		}
		switch health {
		case HealthHealthy:
			return nil
		case HealthStarting:
			return fmt.Errorf("health status %q", health)
		case HealthNone:
			// Docker reports a null State.Health only when the image
			// defines no HEALTHCHECK; no retry can add one.
			return fatalCheckError{err: &ConfigError{
				Strategy: "ForHealthcheck",
				Field:    "healthcheck",
				Reason:   "image does not define a HEALTHCHECK",
			}}
		case HealthUnhealthy:
			err := fmt.Errorf("container healthcheck reported unhealthy")
			if s.tolerateUnhealthy {
				return err
			}
			return fatalCheckError{err: err}
		default:
			return fatalCheckError{err: &ConfigError{
				Strategy: "ForHealthcheck",
				Field:    "health status",
				Value:    string(health),
				Reason:   "unknown Docker HEALTHCHECK status",
			}}
		}
	}, observation)
}

// RequiresHealthcheck reports whether strategy waits on Docker HEALTHCHECK
// status, including through composite strategies. Backends without
// healthchecks use it to reject a strategy before creating a container.
func RequiresHealthcheck(strategy Strategy) bool {
	if isNilStrategy(strategy) {
		return false
	}
	switch s := strategy.(type) {
	case *HealthcheckStrategy:
		return true
	case *AllStrategy:
		for _, child := range s.strategies {
			if RequiresHealthcheck(child) {
				return true
			}
		}
	case *AnyStrategy:
		// Any succeeds through one supported branch, so it needs
		// healthcheck support only when every branch does.
		if len(s.strategies) == 0 {
			return false
		}
		for _, child := range s.strategies {
			if !RequiresHealthcheck(child) {
				return false
			}
		}
		return true
	}
	return false
}
