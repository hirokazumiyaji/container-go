package diagnostic

import (
	"errors"
	"fmt"
	"reflect"
)

// RedactedAsFunc fills target with a redacted clone of err and reports
// whether it matched. It lets a package register support for a public error
// type whose redaction method is intentionally unexported, because an
// unexported method cannot satisfy an interface in another package.
type RedactedAsFunc func(err error, target any, r *Redactor) bool

var redactedAsFuncs []RedactedAsFunc

// RegisterRedactedAs registers an additional redaction provider. It must be
// called during package initialization, before diagnostics are wrapped.
func RegisterRedactedAs(provider RedactedAsFunc) {
	if provider != nil {
		redactedAsFuncs = append(redactedAsFuncs, provider)
	}
}

// RedactedAs reports whether target was populated with a redacted clone. It
// consults registered providers first and then an AsRedacted method, which
// remains available to internal safe wrappers and unexported error types.
func RedactedAs(err error, target any, r *Redactor) bool {
	if err == nil {
		return false
	}
	for _, provider := range redactedAsFuncs {
		if provider(err, target, r) {
			return true
		}
	}
	if provider, ok := err.(interface {
		AsRedacted(any, *Redactor) bool
	}); ok {
		return provider.AsRedacted(target, r)
	}
	return false
}

// DiagnosticRedactorFunc returns the redactor attached to err, if any. It
// serves the same purpose as RedactedAsFunc for public error types whose
// diagnostic context accessor is intentionally unexported.
type DiagnosticRedactorFunc func(err error) *Redactor

var diagnosticRedactorFuncs []DiagnosticRedactorFunc

// RegisterDiagnosticRedactor registers an additional redactor provider. It
// must be called during package initialization.
func RegisterDiagnosticRedactor(provider DiagnosticRedactorFunc) {
	if provider != nil {
		diagnosticRedactorFuncs = append(diagnosticRedactorFuncs, provider)
	}
}

// DiagnosticRedactorOf returns the redactor carried by err, if any. Registered
// providers run before the DiagnosticRedactor method, which remains available
// to internal types because its return type names an internal Redactor.
func DiagnosticRedactorOf(err error) *Redactor {
	if err == nil {
		return nil
	}
	for _, provider := range diagnosticRedactorFuncs {
		if r := provider(err); r != nil {
			return r
		}
	}
	if provider, ok := err.(interface{ DiagnosticRedactor() *Redactor }); ok {
		return provider.DiagnosticRedactor()
	}
	return nil
}

// safeError is kept in this package for the small generic wrapper used by
// callers that only need structural redaction. CLI-specific wrappers live in
// internal/cli so they can intercept errors.As for *CLIError.
type safeError struct {
	err      error
	redactor *Redactor
}

// DiagnosticRedactor exposes the context to higher-level safe wrappers so
// they can compose instead of dropping an earlier wait or public boundary.
func (e *safeError) DiagnosticRedactor() *Redactor {
	if e == nil {
		return nil
	}
	return e.redactor
}

// UnwrapRaw is an explicit opt-in escape hatch. It is intentionally not named
// Unwrap, because a safe wrapper must not let errors.As/errors.Unwrap reach a
// raw diagnostic accidentally.
func (e *safeError) UnwrapRaw() error {
	if e == nil {
		return nil
	}
	return e.err
}

// WithRedactor returns err with a safe diagnostic rendering while retaining
// source identity for errors.Is and explicit UnwrapRaw.
func WithRedactor(err error, r *Redactor) error {
	if err == nil {
		return nil
	}
	if r == nil {
		r = NewRedactor()
	}
	r = r.WithForce()
	if existing, ok := err.(*safeError); ok { //nolint:errorlint // node-level walk of the redaction chain
		return existing.withRedactor(r)
	}
	combined := r
	for _, existing := range redactorsIn(err) {
		combined = existing.Compose(combined)
	}
	return &safeError{err: err, redactor: combined}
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

func redactorsIn(err error) []*Redactor {
	return CollectRedactors(err, func(current error) (*Redactor, bool) {
		safe, ok := current.(*safeError) //nolint:errorlint // node-level walk of the redaction chain
		if !ok {
			return nil, false
		}
		return safe.redactor, true
	})
}

// CollectRedactors walks err's raw children collecting attached redactors.
// localSafe is consulted first: returning stop=true means current is a local
// safe facade — append r when non-nil and do not walk through it. When
// localSafe does not claim the node, DiagnosticRedactorOf is consulted and
// children are visited.
func CollectRedactors(err error, localSafe func(error) (r *Redactor, stop bool)) []*Redactor {
	var redactors []*Redactor
	var walk func(error)
	walk = func(current error) {
		if current == nil {
			return
		}
		if localSafe != nil {
			if r, stop := localSafe(current); stop {
				if r != nil {
					redactors = append(redactors, r)
				}
				return
			}
		}
		if provider := DiagnosticRedactorOf(current); provider != nil {
			redactors = append(redactors, provider)
		}
		for _, child := range RawChildren(current) {
			walk(child)
		}
	}
	walk(err)
	return redactors
}

// RawChildren returns the errors reachable from err while constructing a safe
// clone. Standard errors.As/errors.Is never call it; safe facades expose a
// child solely via UnwrapRaw for explicit callers.
func RawChildren(err error) []error {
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
		if child != nil && !SameError(child, err) {
			return []error{child}
		}
	}
	return nil
}

func (e *safeError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return e.redactor.Text(e.err.Error())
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

func (e *safeError) AsRedacted(target any, r *Redactor) bool {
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
	return e.as(target, combined)
}

// SameError reports whether a and b are the same comparable error value.
// It uses Value.Comparable so structs whose interface fields hold
// non-comparable dynamic types return false instead of panicking on ==.
// Type().Comparable() is not safe here: it is true for those structs and
// Interface()== then panics on the non-comparable dynamic type.
func SameError(a, b error) bool {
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

func (e *safeError) as(target any, r *Redactor) bool {
	var walk func(error) bool
	walk = func(current error) bool {
		if current == nil {
			return false
		}
		if RedactedAs(current, target, r) {
			return true
		}
		if _, safe := current.(interface{ DiagnosticSafe() }); safe && errors.As(current, target) {
			return true
		}
		for _, child := range RawChildren(current) {
			if walk(child) {
				return true
			}
		}
		return false
	}
	return walk(e.err)
}

func (e *safeError) Format(state fmt.State, _ rune) {
	_, _ = fmt.Fprint(state, e.Error())
}
