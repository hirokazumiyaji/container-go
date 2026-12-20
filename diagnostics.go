package container

import (
	"context"
	"errors"
	"fmt"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/wait"
)

func (c *config) diagnosticValues() []string {
	// Container names, port specifications, and command arguments are
	// diagnostic context, not secrets; command arguments are matched only at
	// token boundaries through diagnosticBoundaryValues.
	values := make([]string, 0, len(c.env)+len(c.labels)+len(c.mounts)+len(c.files)+5)
	values = append(values, c.reuseGroup)
	for _, value := range c.env {
		values = append(values, value)
	}
	for _, value := range c.labels {
		values = append(values, value)
	}
	for _, mount := range c.mounts {
		values = append(values, mount.Source, mount.Target, mount.arg())
	}
	for _, file := range c.files {
		// Content is deliberately excluded: it must never be rendered into a
		// diagnostic, and hashing a large in-memory secret would retain it.
		values = append(values, file.HostPath, file.ContainerPath)
	}
	if c.dockerHost != nil {
		values = append(values, *c.dockerHost)
	}
	if c.dockerContext != nil && *c.dockerContext != "default" {
		values = append(values, *c.dockerContext)
	}
	if c.dockerConfigDir != nil {
		values = append(values, *c.dockerConfigDir)
	}
	// Client.Run freezes the target on the engine and leaves the config
	// fields above nil, so cover an engine-resolved target as well. The
	// platform is left visible: it is diagnostic context, not a secret.
	// Environment-sourced values did not pass option validation, so skip
	// any value the bounded streaming window cannot redact instead of
	// making every stream on this handle fail.
	if c.eng != nil {
		if target := c.eng.target(); target != nil {
			for _, value := range target.diagnosticTargetValues() {
				if value != "" && len(value) <= cli.MaxStreamOverlap && cli.StreamValueFits(value) {
					values = append(values, value)
				}
			}
		}
	}
	values = append(values, c.waitDiagnosticValues()...)
	return uniqueStrings(values)
}

func (c *config) waitDiagnosticValues() []string {
	values := append([]string(nil), c.waitDiagnosticSecrets...)
	values = append(values, wait.DiagnosticValues(c.waitStrategy)...)
	// Strategy values are caller-owned and have no size validation, so drop
	// any value the bounded stream window cannot redact. Otherwise one large
	// header, query, or exec environment value would make every log-tail
	// redaction on the handle fail.
	return streamFittingValues(values)
}

func (c *config) rememberDiagnosticValues() {
	c.diagnosticSecrets = uniqueStrings(append(c.diagnosticSecrets, c.diagnosticValues()...))
}

func (c *config) diagnosticRedactor(extra ...string) *cli.Redactor {
	values := append([]string(nil), c.diagnosticSecrets...)
	values = append(values, c.diagnosticValues()...)
	values = append(values, extra...)
	return newDiagnosticMatcher(values).WithBoundaryValues(c.diagnosticBoundaryValues()...)
}

func safePublicError(err error, values ...string) error {
	return cli.WithRedactor(err, cli.NewHashedRedactor(values...).WithShortBoundaryValues())
}

func (c *config) publicError(err error, extra ...string) error { //nolint:unparam // extra is nil at one call site and carries values at others
	var validation *ValidationError
	if errors.As(err, &validation) {
		extra = append(extra, validationErrorDiagnosticValues(validation)...)
		if validation.Value == nil && validation.Option == "Run" && validation.Err != nil {
			extra = append(extra, validation.Err.Error())
		}
	}
	return cli.WithRedactor(err, c.diagnosticRedactor(extra...))
}

// validationErrorDiagnosticValues returns the rejected ValidationError value
// that must be registered for redaction. Container names and port
// specifications are diagnostic context, not secrets, so their validation
// errors keep the rejected value visible.
func validationErrorDiagnosticValues(validation *ValidationError) []string {
	if validation == nil || validation.Value == nil {
		return nil
	}
	switch validation.Option {
	case "WithName", "WithExposedPorts", "WithPublishedPort":
		return nil
	}
	if validation.Field == "port" {
		return nil
	}
	switch value := validation.Value.(type) {
	case Mount:
		return []string{value.Source, value.Target, value.arg()}
	case string:
		return []string{value}
	}
	return nil
}

func newDiagnosticMatcher(values []string) *cli.Redactor {
	return cli.NewHashedContextRedactor(values...).WithShortBoundaryValues()
}

func composeDiagnosticMatchers(matchers ...*cli.Redactor) *cli.Redactor {
	return cli.ComposeRedactors(matchers...)
}

// diagnosticRedactorCache retains the composed matcher for a handle while its
// long-lived diagnostic matcher is unchanged. The handle identity and declared
// bindings do not change after construction, so rebuilding and re-hashing them
// for every returned error is unnecessary.
type diagnosticRedactorCache struct {
	base     *cli.Redactor
	redactor *cli.Redactor
}

func (c *Container) diagnosticRedactor(extra ...string) *cli.Redactor {
	return c.diagnosticRedactorWithBoundary(nil, extra...)
}

func (c *Container) diagnosticRedactorWithBoundary(boundary []string, extra ...string) *cli.Redactor {
	c.secretsMu.RLock()
	base := c.diagnosticRedactorValue
	cached := c.diagnosticBaseRedactor
	c.secretsMu.RUnlock()
	if len(extra) == 0 && len(boundary) == 0 && cached != nil && cached.base == base {
		return cached.redactor
	}

	var matchers []*cli.Redactor
	if base != nil {
		matchers = append(matchers, base)
	}
	if len(extra) > 0 || len(boundary) > 0 {
		matchers = append(matchers, newDiagnosticMatcher(extra).WithBoundaryValues(boundary...))
	}
	redactor := composeDiagnosticMatchers(matchers...)
	if len(extra) == 0 && len(boundary) == 0 {
		c.secretsMu.Lock()
		// clearDiagnosticSecrets may have run while this matcher was built.
		// Only cache it while the long-lived matcher it contains is still the
		// handle's current one, so a cleared secret is not retained.
		if c.diagnosticRedactorValue == base {
			c.diagnosticBaseRedactor = &diagnosticRedactorCache{base: base, redactor: redactor}
		}
		c.secretsMu.Unlock()
	}
	return redactor
}

// testLogRedactor returns the redactor used for container test log output.
// Configured values are matched only at token boundaries and values shorter
// than the structural minimum are ignored, so ordinary log lines stay
// readable while structural secret rules remain active.
func (c *Container) testLogRedactor() *cli.Redactor {
	c.secretsMu.RLock()
	base := c.diagnosticRedactorValue
	c.secretsMu.RUnlock()
	var matchers []*cli.Redactor
	if base != nil {
		matchers = append(matchers, base.WithBoundaryMatching())
	}
	return composeDiagnosticMatchers(matchers...)
}

func (c *Container) publicError(err error, extra ...string) error {
	return c.publicErrorWithBoundary(err, nil, extra...)
}

func (c *Container) publicErrorWithBoundary(err error, boundary []string, extra ...string) error {
	var validation *ValidationError
	if errors.As(err, &validation) {
		extra = append(extra, validationErrorDiagnosticValues(validation)...)
	}
	return cli.WithRedactor(err, c.diagnosticRedactorWithBoundary(boundary, extra...))
}

func (c *Container) clearDiagnosticSecrets() {
	if c == nil {
		return
	}
	c.secretsMu.Lock()
	// The matcher is immutable and may be shared with an in-flight error.
	// Dropping the handle reference is sufficient; do not mutate it here.
	c.diagnosticRedactorValue = nil
	c.diagnosticBaseRedactor = nil
	c.secretsMu.Unlock()
}

// redactError is retained as the short internal spelling used throughout
// the container lifecycle.
func (c *Container) redactError(err error, extra ...string) error {
	return c.publicError(err, extra...)
}

// redactOperationError applies the handle's diagnostic redactor to an error
// returned by a public read or lifecycle operation. Bare context sentinels are
// returned unchanged so callers that compare them by identity keep working.
func (c *Container) redactOperationError(err error) error {
	if err == nil || err == context.Canceled || err == context.DeadlineExceeded { //nolint:errorlint // exact sentinel identity selects the unredacted path
		return err
	}
	return c.redactError(err)
}

func (c *Container) redactErrorWithBoundary(err error, boundary []string, extra ...string) error {
	return c.publicErrorWithBoundary(err, boundary, extra...)
}

func execDiagnosticValues(cfg *execConfig, cmd []string) (values, boundary []string) {
	values = make([]string, 0, len(cfg.env)*3)
	for key, value := range cfg.env {
		values = append(values, key, value, key+"="+value)
	}
	boundary = append(boundary, cfg.user, cfg.workdir)
	boundary = append(boundary, cmd...)
	boundary = append(boundary, fmt.Sprint(cmd))
	return uniqueStrings(values), uniqueStrings(boundary)
}

func invalidOption(field, problem string) error {
	return newValidationError(field, nil, errors.New(problem))
}

func optionBoundaryError(err error) error {
	var validation *ValidationError
	if errors.As(err, &validation) {
		return err
	}
	return newValidationError("Run", nil, err)
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func (c *config) diagnosticBoundaryValues() []string {
	values := make([]string, 0, len(c.cmd)+4)
	values = append(values, c.entrypoint, c.user, c.workdir, c.network)
	values = append(values, c.cmd...)
	values = append(values, wait.DiagnosticBoundaryValues(c.waitStrategy)...)
	if c.eng != nil {
		if target := c.eng.target(); target != nil {
			values = append(values, target.diagnosticBoundaryValues()...)
		}
	}
	if c.dockerHost != nil {
		if endpoint, err := parseDockerEndpoint(*c.dockerHost); err == nil && endpoint.isRemote {
			values = append(values, dockerEndpointBoundaryValues(endpoint)...)
		}
	}
	return streamFittingValues(values)
}

// streamFittingValues drops values the bounded streaming window cannot
// redact, so one oversized value cannot make every stream on a handle fail.
func streamFittingValues(values []string) []string {
	var filtered []string
	for _, value := range uniqueStrings(values) {
		if len(value) <= cli.MaxStreamOverlap && cli.StreamValueFits(value) {
			filtered = append(filtered, value)
		}
	}
	return filtered
}

func dockerEndpointBoundaryValues(endpoint dockerTargetEndpoint) []string {
	values := make([]string, 0, 2)
	for _, value := range []string{endpoint.host, endpoint.clientHost} {
		if value != "docker" {
			values = append(values, value)
		}
	}
	return values
}
