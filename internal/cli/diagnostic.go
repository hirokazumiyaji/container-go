package cli

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"strings"

	"github.com/hirokazumiyaji/container-go/internal/diagnostic"
)

// Redactor describes values that must be removed from a diagnostic in
// addition to the structural redaction applied to every CLIError.
type Redactor = diagnostic.Redactor

const MaxStreamOverlap = diagnostic.MaxStreamOverlap

func StreamValueFits(value string) bool { return diagnostic.StreamValueFits(value) }

// IsSecretName reports whether a field name marks its value as a secret.
func IsSecretName(name string) bool { return diagnostic.IsSecretName(name) }

// NewRedactor creates a boundary-aware redactor for values supplied by a
// caller.
func NewRedactor(values ...string) *Redactor {
	return diagnostic.NewRedactor(values...)
}

// NewContextRedactor creates a redactor for operation context. Its explicit
// values are replaced even when adjacent to other text, preventing a short
// value from surviving a tail boundary.
func NewContextRedactor(values ...string) *Redactor {
	return diagnostic.NewContextRedactor(values...)
}

// NewHashedRedactor creates a redactor that retains hashes rather than
// caller-provided plaintext after construction.
func NewHashedRedactor(values ...string) *Redactor {
	return diagnostic.NewHashedRedactor(values...)
}

// NewHashedContextRedactor is the force-replacement variant used for
// operation context and handle lifetimes.
func NewHashedContextRedactor(values ...string) *Redactor {
	return diagnostic.NewHashedContextRedactor(values...)
}

// ComposeRedactors combines redactors without mutating any input.
func ComposeRedactors(redactors ...*Redactor) *Redactor {
	return diagnostic.ComposeRedactors(redactors...)
}

// WithRedactor returns err with a safe diagnostic rendering. The original
// error remains available through errors.Is/errors.As, while the returned
// error's Error method uses the supplied redactor. It deliberately has no
// ordinary Unwrap method: raw diagnostics are available only through the
// explicit UnwrapRaw escape hatch.
func WithRedactor(err error, r *Redactor) error {
	if err == nil {
		return nil
	}
	if r == nil {
		r = NewRedactor()
	}
	r = r.WithForce()
	if existing, ok := err.(*safeError); ok { //nolint:errorlint // walks the chain node by node; errors.Is/As would re-traverse it and cross safe facades
		return existing.withRedactor(r)
	}
	combined := r
	for _, existing := range redactorsIn(err) {
		combined = existing.Compose(combined)
	}
	return &safeError{err: err, redactor: combined}
}

// RegisterRedactedAsProvider registers support for a public error type whose
// redaction method is unexported. Providers are consulted when errors.As
// crosses a safe diagnostic boundary.
func RegisterRedactedAsProvider(provider func(err error, target any, r *Redactor) bool) {
	diagnostic.RegisterRedactedAs(provider)
}

func init() {
	RegisterRedactedAsProvider(func(err error, target any, r *Redactor) bool {
		switch target.(type) {
		case **CLIError:
			var value *CLIError
			if errors.As(err, &value) {
				return value.asRedacted(target, r)
			}
		case **SystemNotRunningError:
			var value *SystemNotRunningError
			if errors.As(err, &value) {
				return value.asRedacted(target, r)
			}
		}
		return false
	})
	diagnostic.RegisterDiagnosticRedactor(func(err error) *diagnostic.Redactor {
		if system, ok := err.(*SystemNotRunningError); ok { //nolint:errorlint // walks the chain node by node; errors.Is/As would re-traverse it and cross safe facades
			return system.diagnosticRedactor()
		}
		return nil
	})
}

// DiagnosticRedactor returns the redactor attached to a safe diagnostic, if
// any. It keeps SystemNotRunningError from exposing the internal redactor type
// as a public method while preserving redactor composition across boundaries.
func DiagnosticRedactor(err error) *Redactor {
	switch value := err.(type) { //nolint:errorlint // walks the chain node by node; errors.Is/As would re-traverse it and cross safe facades
	case *SystemNotRunningError:
		return value.diagnosticRedactor()
	case *safeError:
		return value.DiagnosticRedactor()
	}
	if provider, ok := err.(interface{ DiagnosticRedactor() *Redactor }); ok {
		return provider.DiagnosticRedactor()
	}
	return nil
}

// safeError is the public-boundary error facade. It keeps the source error
// only for Is and explicit UnwrapRaw; ordinary Unwrap traversal would make a
// raw CLI diagnostic reachable again through errors.As.
type safeError struct {
	err      error
	redactor *Redactor
}

func (e *safeError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return formatErrorWith(e.err, e.redactor)
}

// formatErrorWith renders CLI diagnostics with the caller's redactor before
// their diagnostic tail is trimmed. Applying the redactor afterwards could
// miss a caller value that spans the rendered boundary. Wrapped and joined
// errors replace each rendered diagnostic node in place, preserving wrapper
// formatting with one final control-character pass.
func formatErrorWith(err error, r *Redactor) string {
	switch value := err.(type) { //nolint:errorlint // walks the chain node by node; errors.Is/As would re-traverse it and cross safe facades
	case *CLIError:
		return formatCLIError(value, r)
	case *diagnosticError:
		return value.errorWith(r)
	case *safeError:
		return formatErrorWith(value.err, value.redactor.Compose(r))
	}
	leaves := collectDiagnosticLeaves(err, r, nil)
	if len(leaves) == 0 {
		return r.Text(err.Error())
	}
	message := err.Error()
	var rendered strings.Builder
	last := 0
	for _, leaf := range leaves {
		raw := leaf.node.Error()
		if raw == "" {
			continue
		}
		offset := strings.Index(message[last:], raw)
		if offset < 0 {
			// An unexpected wrapper layout: fall back to redacting the
			// complete message rather than risk emitting a raw segment.
			return r.Text(message)
		}
		offset += last
		rendered.WriteString(r.Text(message[last:offset]))
		rendered.WriteString(leaf.render)
		last = offset + len(raw)
	}
	rendered.WriteString(r.Text(message[last:]))
	return rendered.String()
}

// diagnosticLeaf is one rendered node whose text appears in its parent's
// error message.
type diagnosticLeaf struct {
	node   error
	render string
}

func collectDiagnosticLeaves(err error, r *Redactor, leaves []diagnosticLeaf) []diagnosticLeaf {
	if err == nil {
		return leaves
	}
	switch value := err.(type) { //nolint:errorlint // walks the chain node by node; errors.Is/As would re-traverse it and cross safe facades
	case *CLIError:
		return append(leaves, diagnosticLeaf{node: value, render: formatCLIError(value, r)})
	case *diagnosticError:
		return append(leaves, diagnosticLeaf{node: value, render: value.errorWith(r)})
	case *safeError:
		return append(leaves, diagnosticLeaf{
			node:   value,
			render: formatErrorWith(value.err, value.redactor.Compose(r)),
		})
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			leaves = collectDiagnosticLeaves(child, r, leaves)
		}
		return leaves
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		if inner := wrapped.Unwrap(); inner != nil && inner != err { //nolint:errorlint // identity assertion; errors.Is would also match the wrapped child this check distinguishes
			return collectDiagnosticLeaves(inner, r, leaves)
		}
	}
	return leaves
}

// UnwrapRaw is the explicit opt-in path to the source error. It is not named
// Unwrap, so errors.Is/errors.As and errors.Unwrap cannot cross this boundary
// accidentally.
func (e *safeError) UnwrapRaw() error {
	if e == nil {
		return nil
	}
	return e.err
}

func (e *safeError) Is(target error) bool {
	return e != nil && errors.Is(e.err, target)
}

func (e *safeError) As(target any) bool {
	if e == nil {
		return false
	}
	return e.as(target, e.redactor)
}

func (e *safeError) AsRedacted(target any, r *diagnostic.Redactor) bool {
	if e == nil {
		return false
	}
	if r == nil {
		r = NewRedactor()
	}
	combined := e.redactor
	if combined == nil {
		combined = r
	} else {
		combined = combined.Compose(r)
	}
	for _, existing := range redactorsIn(e.err) {
		combined = existing.Compose(combined)
	}
	return e.as(target, combined)
}

func (e *safeError) as(target any, r *Redactor) bool {
	if r == nil {
		r = NewRedactor()
	}
	// The standard context sentinels carry no caller diagnostics, and callers
	// use errors.As to observe net.Error/Timeout on a wrapped deadline even
	// after a CLI error in the same tree was redacted.
	if errors.Is(e.err, context.DeadlineExceeded) && errors.As(context.DeadlineExceeded, target) {
		return true
	}
	if errors.Is(e.err, context.Canceled) && errors.As(context.Canceled, target) {
		return true
	}
	switch ptr := target.(type) {
	case **CLIError:
		raw, ok := findRawCLIError(e.err)
		if !ok {
			return asSafeDiagnostic(e.err, target, r)
		}
		*ptr = &CLIError{
			Binary:   r.Text(raw.Binary),
			Args:     r.Args(raw.Args),
			ExitCode: raw.ExitCode,
			Stderr:   redactedStderr(r, raw.Stderr),
		}
		return true
	case **SystemNotRunningError:
		raw, ok := findRawSystemNotRunning(e.err)
		if !ok {
			return asSafeDiagnostic(e.err, target, r)
		}
		*ptr = raw.withRedactor(r)
		return true
	case **exec.Error:
		var raw *exec.Error
		if !errors.As(e.err, &raw) {
			return false
		}
		*ptr = &exec.Error{Name: r.Text(raw.Name), Err: WithRedactor(raw.Err, r)}
		return true
	default:
		return asSafeDiagnostic(e.err, target, r)
	}
}

func (e *safeError) withRedactor(r *Redactor) *safeError {
	if e == nil {
		return nil
	}
	if r == nil {
		r = NewRedactor()
	}
	combined := e.redactor
	if combined == nil {
		combined = r
	} else {
		combined = combined.Compose(r)
	}
	return &safeError{err: e.err, redactor: combined}
}

func (e *safeError) Format(state fmt.State, _ rune) {
	_, _ = fmt.Fprint(state, e.Error())
}

// DiagnosticRedactor exposes the context to higher-level safe wrappers so
// they can compose instead of dropping an earlier wait or public boundary.
func (e *safeError) DiagnosticRedactor() *Redactor {
	if e == nil {
		return nil
	}
	return e.redactor
}

// withRedactor makes a safe SystemNotRunningError clone. Its children are
// passed through redactErrorValue so Unwrap, OriginalError, and ProbeError
// never expose a raw child after the clone is returned.
func (e *SystemNotRunningError) withRedactor(r *Redactor) *SystemNotRunningError {
	if e == nil {
		return nil
	}
	if r == nil {
		r = NewRedactor()
	}
	raw := e
	if e.rawSystem != nil {
		raw = e.rawSystem
	}
	combined := r
	if e.redactor != nil {
		combined = e.redactor.Compose(r)
	}
	return &SystemNotRunningError{
		hint:      combined.Text(e.hint),
		original:  redactErrorValue(e.original, combined),
		probe:     redactErrorValue(e.probe, combined),
		redactor:  combined,
		rawSystem: raw,
	}
}

func (e *SystemNotRunningError) diagnosticRedactor() *Redactor {
	if e == nil {
		return nil
	}
	return e.redactor
}

func (e *SystemNotRunningError) asRedacted(target any, r *diagnostic.Redactor) bool {
	ptr, ok := target.(**SystemNotRunningError)
	if !ok || e == nil {
		return false
	}
	*ptr = e.withRedactor(r)
	return true
}

func (e *CLIError) asRedacted(target any, r *diagnostic.Redactor) bool {
	ptr, ok := target.(**CLIError)
	if !ok || e == nil {
		return false
	}
	if r == nil {
		r = NewRedactor()
	}
	*ptr = &CLIError{
		Binary: r.Text(e.Binary), Args: r.Args(e.Args),
		ExitCode: e.ExitCode, Stderr: redactedStderr(r, e.Stderr),
	}
	return true
}

func redactErrorValue(err error, r *Redactor) error {
	if err == nil {
		return nil
	}
	if r == nil {
		r = NewRedactor()
	}
	switch value := err.(type) { //nolint:errorlint // walks the chain node by node; errors.Is/As would re-traverse it and cross safe facades
	case *CLIError:
		return &safeError{err: value, redactor: r}
	case *SystemNotRunningError:
		return value.withRedactor(r)
	case *safeError:
		return value.withRedactor(r)
	default:
		return &safeError{err: err, redactor: r}
	}
}

// MatchError keeps diagnostic redaction from changing classification identities.
// The predicate must return only a verdict, never retain the raw error.
func MatchError(err error, predicate func(error) bool) bool {
	return predicate(classificationErrorTree(err))
}

// ClassificationBranches keeps redaction from merging distinct backend targets.
// Its raw diagnostics must remain inside backend classification.
func ClassificationBranches(err error, binary string) []ErrorBranch {
	branches := collectCLIErrorBranches(classificationErrorTree(err), binary)
	if redactors := redactorsIn(err); len(redactors) > 0 {
		redactor := ComposeRedactors(redactors...)
		for i := range branches {
			branches[i].Cause = WithRedactor(branches[i].Cause, redactor)
		}
	}
	return branches
}

type classificationError struct {
	error
	child error
}

func (e classificationError) Unwrap() error        { return e.child }
func (e classificationError) Is(target error) bool { return errors.Is(e.error, target) }
func (e classificationError) As(target any) bool   { return errors.As(e.error, target) }

type classificationJoin struct {
	error
	children []error
}

func (e classificationJoin) Unwrap() []error      { return e.children }
func (e classificationJoin) Is(target error) bool { return errors.Is(e.error, target) }
func (e classificationJoin) As(target any) bool   { return errors.As(e.error, target) }

func classificationErrorTree(err error) error {
	children := append([]error(nil), rawChildren(err)...)
	_, joined := err.(interface{ Unwrap() []error })
	_, wrapped := err.(interface{ Unwrap() error })
	if !joined && !wrapped && len(children) == 1 {
		if _, raw := err.(interface{ UnwrapRaw() error }); raw {
			return classificationErrorTree(children[0])
		}
	}
	changed := false
	for i, child := range children {
		children[i] = classificationErrorTree(child)
		changed = changed || !sameError(children[i], child)
	}
	if changed {
		if wrapped {
			return classificationError{error: err, child: children[0]}
		}
		return classificationJoin{error: err, children: children}
	}
	return err
}

func redactorsIn(err error) []*Redactor {
	var redactors []*Redactor
	var walk func(error)
	walk = func(current error) {
		if current == nil {
			return
		}
		if safe, ok := current.(*safeError); ok { //nolint:errorlint // walks the chain node by node; errors.Is/As would re-traverse it and cross safe facades
			if safe.redactor != nil {
				redactors = append(redactors, safe.redactor)
			}
			return
		}
		if redactor := DiagnosticRedactor(current); redactor != nil {
			redactors = append(redactors, redactor)
		}
		for _, child := range rawChildren(current) {
			walk(child)
		}
	}
	walk(err)
	return redactors
}

func findRawCLIError(err error) (*CLIError, bool) {
	if err == nil {
		return nil, false
	}
	if cliErr, ok := err.(*CLIError); ok { //nolint:errorlint // walks the chain node by node; errors.Is/As would re-traverse it and cross safe facades
		return cliErr, true
	}
	for _, child := range rawChildren(err) {
		if raw, ok := findRawCLIError(child); ok {
			return raw, true
		}
	}
	return nil, false
}

func findRawSystemNotRunning(err error) (*SystemNotRunningError, bool) {
	if err == nil {
		return nil, false
	}
	if system, ok := err.(*SystemNotRunningError); ok { //nolint:errorlint // walks the chain node by node; errors.Is/As would re-traverse it and cross safe facades
		return system, true
	}
	for _, child := range rawChildren(err) {
		if raw, ok := findRawSystemNotRunning(child); ok {
			return raw, true
		}
	}
	return nil, false
}

// rawChildren is used only while constructing a safe clone. Standard
// errors.As/errors.Is never call it, and safe facades expose it solely via
// UnwrapRaw for explicit callers.
func rawChildren(err error) []error {
	if err == nil {
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		return joined.Unwrap()
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return []error{wrapped.Unwrap()}
	}
	if raw, ok := err.(interface{ UnwrapRaw() error }); ok {
		child := raw.UnwrapRaw()
		if child != nil && !sameError(child, err) {
			return []error{child}
		}
	}
	return nil
}

// asSafeDiagnostic exposes only explicitly marked value-free concrete types.
// This keeps errors.As useful for ValidationError and OptionError without
// returning arbitrary raw application errors from a safe wrapper.
func sameError(a, b error) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	av, bv := reflect.ValueOf(a), reflect.ValueOf(b)
	if av.Type() != bv.Type() {
		return false
	}
	if av.Comparable() && bv.Comparable() {
		return av.Interface() == bv.Interface()
	}
	return false
}

func asSafeDiagnostic(err error, target any, r *Redactor) bool {
	if err == nil {
		return false
	}
	if diagnostic.RedactedAs(err, target, r) {
		return true
	}
	if _, safe := err.(interface{ DiagnosticSafe() }); safe {
		return errors.As(err, target)
	}
	// A sink failure is the caller's own writer error, not CLI output, so
	// ErrOutputDelivery promises it stays reachable through errors.As.
	if output, ok := err.(*OutputError); ok { //nolint:errorlint // walks the chain node by node; errors.Is/As would re-traverse it and cross safe facades
		if ptr, ok := target.(**OutputError); ok {
			clone := *output
			*ptr = &clone
			return true
		}
		if output.Err != nil && errors.As(output.Err, target) {
			return true
		}
	}
	for _, child := range rawChildren(err) {
		if asSafeDiagnostic(child, target, r) {
			return true
		}
	}
	return false
}
