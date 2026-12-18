package wait

import (
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"strings"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/internal/domain"
)

// invalidConfigf reports a static configuration error as a *ConfigError so
// every validation failure in this package shares one public error type.
func invalidConfigf(strategy, field, value, format string, args ...any) error {
	return &ConfigError{
		Strategy: strategy,
		Field:    field,
		Value:    value,
		Reason:   fmt.Sprintf(format, args...),
	}
}

func (o options) validate(strategy string) error {
	if o.startupTimeout < 0 {
		return invalidConfigf(strategy, "startup timeout", o.startupTimeout.String(), "must not be negative")
	}
	if o.pollInterval < 0 {
		return invalidConfigf(strategy, "poll interval", o.pollInterval.String(), "must not be negative")
	}
	return nil
}

func isPermanentCheckError(err error) bool {
	if err == nil {
		return false
	}
	// A per-attempt timeout describes one try, not the strategy, so it
	// stays retryable even when the canceled command failed in a way that
	// normally ends the poll.
	var attemptTimeout *execAttemptTimeoutError
	if errors.As(err, &attemptTimeout) {
		return false
	}
	var fatal fatalCheckError
	if errors.As(err, &fatal) {
		return true
	}
	var fatalPointer *fatalCheckError
	if errors.As(err, &fatalPointer) && fatalPointer != nil {
		return true
	}
	if errors.Is(err, ErrPortNotExposed) ||
		errors.Is(err, ErrContainerNotFound) ||
		errors.Is(err, ErrTargetNotFound) ||
		errors.Is(err, ErrLogStreamSetup) ||
		errors.Is(err, ErrInvalidConfiguration) ||
		errors.Is(err, errLogLineTooLong) {
		return true
	}
	if cli.PermanentStartError(err) {
		return true
	}
	var launchErr *exec.Error
	return errors.As(err, &launchErr)
}

// isTerminalStreamError identifies a backend process that has already
// exited unsuccessfully. Such an error cannot be repaired by reconnecting
// a logs --follow stream, and must remain visible to the caller.
func isTerminalStreamError(err error) bool {
	if err == nil {
		return false
	}
	var cliErr *cli.CLIError
	return errors.As(err, &cliErr)
}

func validateHTTPHeader(strategy, key, value string) error {
	if !validHeaderFieldName(key) {
		return invalidConfigf(strategy, "header name", key, "must be a valid HTTP header field name")
	}
	for i := 0; i < len(value); i++ {
		if value[i] == '\t' {
			continue
		}
		if value[i] < 0x20 || value[i] == 0x7f {
			return invalidConfigf(strategy, "header value for "+key, "", "must not contain control characters")
		}
	}
	return nil
}

func validHeaderFieldName(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)):
		default:
			return false
		}
	}
	return true
}

type strategyValidator interface {
	validate() error
}

// Validate checks a strategy before a container is pulled or created.
// Composite strategies are checked recursively, including typed-nil
// strategy values held in a non-nil interface. A configuration error is
// rendered with the strategy's own redactor and control-character
// sanitization, because its fields can quote caller-provided values.
func Validate(strategy Strategy) error {
	if err := validateStrategy(strategy); err != nil {
		return safeStrategyError(err, strategy)
	}
	return nil
}

// ValidateWithPorts additionally checks the built-in port strategies
// against the ports that Run will declare or publish. It is useful at
// the public container.Run boundary, where the target declarations are
// known before an image is inspected.
func ValidateWithPorts(strategy Strategy, ports []string) error {
	if err := Validate(strategy); err != nil {
		return err
	}
	allowed := make(map[string]struct{}, len(ports))
	for _, port := range ports {
		canonical, err := canonicalPortSpec("", port)
		if err != nil {
			return safeStrategyError(err, strategy)
		}
		allowed[canonical] = struct{}{}
	}
	if err := validateStrategyPorts(strategy, allowed); err != nil {
		return safeStrategyError(err, strategy)
	}
	return nil
}

func validateStrategy(strategy Strategy) error {
	if isNilStrategy(strategy) {
		return invalidConfigf("", "strategy", "", "must not be nil")
	}
	validator, ok := strategy.(strategyValidator)
	if !ok {
		return nil
	}
	return validator.validate()
}

func isNilStrategy(strategy Strategy) bool {
	if strategy == nil {
		return true
	}
	value := reflect.ValueOf(strategy)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

// validateStrategies validates composite children recursively and rejects a
// child that waits for the container to stop. ForAll and ForAny require the
// container to be running after every child succeeds, so such a child can
// never satisfy the composite's lifecycle check.
func validateStrategies(strategies []Strategy) error {
	for i, strategy := range strategies {
		if err := validateStrategy(strategy); err != nil {
			return fmt.Errorf("strategy %d: %w", i, err)
		}
		if err := rejectExitWaitStrategy(strategy); err != nil {
			return fmt.Errorf("strategy %d: %w", i, err)
		}
	}
	return nil
}

func rejectExitWaitStrategy(strategy Strategy) error {
	switch s := strategy.(type) {
	case *ExitStrategy:
		return invalidConfigf("ForExit", "composite", "", "must not be used inside ForAll or ForAny")
	case *FuncStrategy:
		if !s.exitCheck {
			return invalidConfigf("ForFunc", "exit check", "false", "must be enabled inside ForAll or ForAny")
		}
	}
	return nil
}

func canonicalPortSpec(strategy, port string) (string, error) {
	if port == "" {
		return "", invalidConfigf(strategy, "port specification", port, "port must not be empty")
	}
	spec, err := domain.ParsePortSpec(port)
	if err != nil {
		return "", invalidConfigf(strategy, "port specification", port, "%s", err)
	}
	return spec.String(), nil
}

func validateStrategyPorts(strategy Strategy, allowed map[string]struct{}) error {
	if isNilStrategy(strategy) {
		return nil
	}
	switch s := strategy.(type) {
	case *HostPortStrategy:
		if s.portSet {
			return requireWaitPort("ForListeningPort", allowed, s.port)
		}
		return requireWaitTCPPort(allowed)
	case *HTTPStrategy:
		if !s.portSet {
			return requireWaitTCPPort(allowed)
		}
		return requireWaitPort("ForHTTP", allowed, s.port)
	case *SQLStrategy:
		if s.port == "" {
			return requireWaitTCPPort(allowed)
		}
		return requireWaitPort("ForSQL", allowed, s.port)
	case *AllStrategy:
		for i, child := range s.strategies {
			if err := validateStrategyPorts(child, allowed); err != nil {
				return fmt.Errorf("strategy %d: %w", i, err)
			}
		}
	case *AnyStrategy:
		for i, child := range s.strategies {
			if err := validateStrategyPorts(child, allowed); err != nil {
				return fmt.Errorf("strategy %d: %w", i, err)
			}
		}
	}
	return nil
}

func requireWaitPort(strategy string, allowed map[string]struct{}, port string) error {
	canonical, err := canonicalPortSpec(strategy, port)
	if err != nil {
		return err
	}
	if _, ok := allowed[canonical]; !ok {
		return fmt.Errorf("%w: %s", ErrPortNotExposed, port)
	}
	return nil
}

func requireWaitTCPPort(allowed map[string]struct{}) error {
	for port := range allowed {
		if strings.HasSuffix(port, "/tcp") {
			return nil
		}
	}
	return ErrPortNotExposed
}
