package wait

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/domain"
)

// PortListenStatus is the result of a container-side TCP listen check.
type PortListenStatus int

const (
	// PortListenUnsupported means the target cannot inspect the
	// container's sockets. Strategies then accept the host connection
	// alone.
	PortListenUnsupported PortListenStatus = iota
	// PortListenClosed means no container-side socket is in LISTEN state
	// for the port yet.
	PortListenClosed
	// PortListenOpen means a container-side socket is in LISTEN state.
	PortListenOpen
)

// PortListenTarget is an optional extension to Target for backends whose
// published host endpoint can accept a TCP connection before the container
// process listens (Docker's userland proxy or Docker Desktop's port
// forwarder). Built-in port strategies consult it after a successful host
// connection and fall back to that connection when the target reports
// PortListenUnsupported. That fallback is best-effort: it restores the
// historical host-only behavior because the container-side check is
// unavailable, not because the port is known to be ready.
type PortListenTarget interface {
	// ContainerPortStatus reports whether the declared TCP port ("6379" or
	// "6379/tcp") is in LISTEN state inside the container. An empty port
	// asks the target for the same implicit selection as Endpoint. It
	// returns PortListenUnsupported, with a nil error, when the backend or
	// image cannot run the check; those targets must not fail the wait.
	ContainerPortStatus(ctx context.Context, port string) (PortListenStatus, error)
}

// HostPortStrategy waits until a TCP connection to the container's
// endpoint succeeds and, when the target implements PortListenTarget, the
// declared container port is in LISTEN state.
type HostPortStrategy struct {
	options
	port     string
	portSet  bool
	hostOnly bool
}

// ForListeningPort waits for the given declared port ("6379/tcp" or
// "6379") to accept TCP connections. UDP and malformed port specifications
// return a ConfigError before probing the container.
//
// A successful host connection is not sufficient on Docker: docker-proxy
// or Docker Desktop's port forwarder completes the handshake before the
// container process listens. The strategy therefore also checks the
// declared container port via PortListenTarget. Apple Container and images
// where the check cannot run (for example distroless images without cat)
// fall back to the host connection alone; that fallback is best-effort. Use
// WithHostOnly to skip the container-side check explicitly.
func ForListeningPort(port string) *HostPortStrategy {
	return &HostPortStrategy{port: port, portSet: true}
}

// ForExposedPort waits on the first TCP port declared via
// WithExposedPorts, falling back to the first published TCP port when
// the container has no exposed TCP port. On Docker it also verifies that
// the selected container port is in LISTEN state through PortListenTarget,
// with the same fallback as ForListeningPort; use WithHostOnly to skip
// that check.
func ForExposedPort() *HostPortStrategy {
	return &HostPortStrategy{}
}

// clone returns a copy of the strategy. Builders derive a new value from the
// receiver so a strategy shared by parallel callers cannot be reconfigured
// through another caller's options.
func (s *HostPortStrategy) clone() *HostPortStrategy {
	cloned := *s
	return &cloned
}

// WithStartupTimeout sets how long the strategy waits before failing. The
// default is 60s; zero restores the default and a negative value is rejected
// as a *ConfigError.
func (s *HostPortStrategy) WithStartupTimeout(d time.Duration) *HostPortStrategy {
	cloned := s.clone()
	cloned.startupTimeout = d
	return cloned
}

// WithPollInterval sets the delay between readiness checks. The default is
// 100ms; zero restores the default and a negative value is rejected as a
// *ConfigError.
func (s *HostPortStrategy) WithPollInterval(d time.Duration) *HostPortStrategy {
	cloned := s.clone()
	cloned.pollInterval = d
	return cloned
}

// WithHostOnly skips the container-side listen check and accepts a
// successful host connection alone. The check is already skipped
// automatically when the target reports PortListenUnsupported.
func (s *HostPortStrategy) WithHostOnly() *HostPortStrategy {
	cloned := s.clone()
	cloned.hostOnly = true
	return cloned
}

// DiagnosticValues returns no static values. The port specification is
// diagnostic context rather than a credential, so it stays visible in wait
// failures.
func (s *HostPortStrategy) DiagnosticValues() []string { return nil }

func (s *HostPortStrategy) validate() error {
	if err := s.options.validate("ForListeningPort"); err != nil {
		return err
	}
	if s.portSet {
		return validateTCPPortSpec("ForListeningPort", s.port)
	}
	return nil
}

func (s *HostPortStrategy) WaitUntilReady(ctx context.Context, target Target) (retErr error) {
	return s.waitUntilReady(ctx, target, nil)
}

func (s *HostPortStrategy) waitUntilReady(ctx context.Context, target Target, observation *finalObservation) (retErr error) {
	defer func() { retErr = safeDiagnosticError(retErr) }()
	if err := s.validate(); err != nil {
		return err
	}
	// One dialer shared by every poll iteration; it holds no
	// per-connection state, so rebuilding it per iteration only
	// wasted an allocation.
	d := net.Dialer{Timeout: time.Second}
	confirm := s.listenConfirmer(target)
	return pollWithObservation(ctx, s.options, target, fmt.Sprintf("wait for listening port %q", s.port), func(ctx context.Context) error {
		endpoint, err := target.Endpoint(ctx, s.port)
		if err != nil {
			return err
		}
		conn, err := d.DialContext(ctx, "tcp", endpoint)
		if err != nil {
			return err
		}
		if err := conn.Close(); err != nil {
			return err
		}
		return confirm.confirm(ctx)
	}, observation)
}

// containerPortProbeInterval bounds how often one wait runs the exec-based
// container-side listen check. A Docker port proxy completes the host
// handshake before the container process listens, so without a floor the
// strategy would spawn a `docker exec` on every poll (10 Hz by default).
// Reusing a recent closed result keeps the poll cadence, lifecycle probes,
// and diagnostics unchanged while cutting those subprocesses to 4 Hz.
// Overridable in tests.
var containerPortProbeInterval = 250 * time.Millisecond

// containerListenConfirmer rejects a host connection that precedes the
// container process. It caches the most recent container-side result so the
// poll loop cannot launch the same exec repeatedly within
// containerPortProbeInterval. Instances are created per wait, so a strategy
// reused by concurrent waits shares no state.
type containerListenConfirmer struct {
	hostOnly bool
	port     string
	target   PortListenTarget
	interval time.Duration
	last     time.Time
	lastErr  error
	probed   bool
}

// listenConfirmer builds the per-wait container-side checker. The floor never
// shortens a caller's own poll interval, so a slower poll keeps its cadence.
func (s *HostPortStrategy) listenConfirmer(target Target) *containerListenConfirmer {
	c := &containerListenConfirmer{hostOnly: s.hostOnly, port: s.port, interval: containerPortProbeInterval}
	c.target, _ = target.(PortListenTarget)
	_, pollInterval := s.effective()
	if pollInterval > c.interval {
		c.interval = pollInterval
	}
	return c
}

func (c *containerListenConfirmer) confirm(ctx context.Context) error {
	if c.hostOnly || c.target == nil {
		return nil
	}
	now := time.Now()
	if c.probed && now.Sub(c.last) < c.interval {
		return c.lastErr
	}
	c.probed = true
	c.last = now
	status, err := c.target.ContainerPortStatus(ctx, c.port)
	if err != nil {
		c.lastErr = err
		return err
	}
	switch status {
	case PortListenOpen, PortListenUnsupported:
		c.lastErr = nil
	default:
		c.lastErr = containerPortNotListeningError(c.port)
	}
	return c.lastErr
}

func containerPortNotListeningError(port string) error {
	if port == "" {
		return errors.New("selected container port is not listening yet")
	}
	return fmt.Errorf("container port %q is not listening yet", port)
}

func validateTCPPortSpec(strategy, spec string) error {
	_, err := domain.ParseTCPPortSpec(spec)
	if err == nil {
		return nil
	}
	// ConfigError.Value already carries the specification, so keep only the
	// reason rather than repeating the value in the message.
	reason := err.Error()
	if _, rest, ok := strings.Cut(reason, ": "); ok {
		reason = rest
	}
	return &ConfigError{
		Strategy: strategy,
		Field:    "port specification",
		Value:    spec,
		Reason:   reason,
	}
}
