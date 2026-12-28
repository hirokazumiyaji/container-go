package cli

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/hirokazumiyaji/container-go/internal/diagnostic"
)

// nonComparableBag is a non-comparable error used to exercise SameError /
// RawChildren. errors.Is cannot target it: Go panics when comparing
// non-comparable dynamic types.
type nonComparableBag struct{ data []byte }

func (e nonComparableBag) Error() string { return string(e.data) }

// rawFacade holds an interface field so Type().Comparable() is true while
// Value.Comparable() is false when the field stores a non-comparable error.
// UnwrapRaw returns another rawFacade so RawChildren compares two values of
// this type — the drifted Type().Comparable() SameError path panics on ==.
type rawFacade struct {
	bag  error
	next error
}

func (r rawFacade) Error() string {
	if r.bag == nil {
		return "facade"
	}
	return "facade:" + r.bag.Error()
}

func (r rawFacade) UnwrapRaw() error { return r.next }

type comparableLeaf string

func (e comparableLeaf) Error() string { return string(e) }

func TestWithRedactorParity(t *testing.T) {
	t.Parallel()
	const secret = "parity-secret-value"
	const other = "parity-other-value"

	leaf := errors.New(secret)
	wrapped := fmt.Errorf("context: %w", leaf)
	joined := errors.Join(leaf, errors.New(other))
	nonComparable := nonComparableBag{data: []byte(secret)}
	// Nested facades force SameError to compare two rawFacade values whose
	// interface fields hold a non-comparable dynamic type.
	facade := rawFacade{
		bag:  nonComparable,
		next: rawFacade{bag: nonComparableBag{data: []byte(other)}, next: nil},
	}
	rewrappedSeed := errors.New(secret + " " + other)

	cases := []struct {
		name string
		err  error
		vals []string
		// rewrap applies a second WithRedactor with extra values.
		rewrap []string
		// isTargets are comparable identities that errors.Is must preserve.
		// Omit non-comparable targets: errors.Is itself panics on them.
		isTargets []error
	}{
		{
			name:      "plain leaf",
			err:       leaf,
			vals:      []string{secret},
			isTargets: []error{leaf},
		},
		{
			name:      "wrapped",
			err:       wrapped,
			vals:      []string{secret},
			isTargets: []error{leaf, wrapped},
		},
		{
			name:      "joined multi-error",
			err:       joined,
			vals:      []string{secret, other},
			isTargets: []error{leaf},
		},
		{
			name: "non-comparable leaf",
			err:  nonComparable,
			vals: []string{secret},
		},
		{
			name: "unwrap-raw facade with non-comparable bag",
			err:  facade,
			vals: []string{secret, other},
		},
		{
			name:      "rewrapped redactors",
			err:       rewrappedSeed,
			vals:      []string{secret},
			rewrap:    []string{other},
			isTargets: []error{rewrappedSeed},
		},
		{
			name:      "comparable named type",
			err:       comparableLeaf(secret),
			vals:      []string{secret},
			isTargets: []error{comparableLeaf(secret)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cliErr := WithRedactor(tc.err, NewContextRedactor(tc.vals...))
			diagErr := diagnostic.WithRedactor(tc.err, diagnostic.NewContextRedactor(tc.vals...))
			if len(tc.rewrap) > 0 {
				cliErr = WithRedactor(cliErr, NewContextRedactor(tc.rewrap...))
				diagErr = diagnostic.WithRedactor(diagErr, diagnostic.NewContextRedactor(tc.rewrap...))
			}

			if cliErr == nil || diagErr == nil {
				t.Fatalf("WithRedactor returned nil: cli=%v diagnostic=%v", cliErr, diagErr)
			}
			if cliMsg, diagMsg := cliErr.Error(), diagErr.Error(); cliMsg != diagMsg {
				t.Fatalf("Error() mismatch\ncli:        %q\ndiagnostic: %q", cliMsg, diagMsg)
			}
			for _, secretVal := range append(append([]string(nil), tc.vals...), tc.rewrap...) {
				if strings.Contains(cliErr.Error(), secretVal) {
					t.Fatalf("Error() leaked %q: %q", secretVal, cliErr.Error())
				}
			}
			for _, target := range tc.isTargets {
				if errors.Is(cliErr, target) != errors.Is(diagErr, target) {
					t.Fatalf("errors.Is mismatch for %v: cli=%v diagnostic=%v",
						target, errors.Is(cliErr, target), errors.Is(diagErr, target))
				}
				if !errors.Is(cliErr, target) {
					t.Fatalf("errors.Is(%v) = false, want true", target)
				}
			}

			if got := errors.Unwrap(cliErr); got != nil {
				t.Fatalf("errors.Unwrap(cli) = %v, want nil", got)
			}
			if got := errors.Unwrap(diagErr); got != nil {
				t.Fatalf("errors.Unwrap(diagnostic) = %v, want nil", got)
			}

			var leafTarget comparableLeaf
			cliAs := errors.As(cliErr, &leafTarget)
			diagAs := errors.As(diagErr, &leafTarget)
			if cliAs != diagAs {
				t.Fatalf("errors.As(comparableLeaf) mismatch: cli=%v diagnostic=%v", cliAs, diagAs)
			}
		})
	}
}
