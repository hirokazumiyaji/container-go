package diagnostic

import (
	"reflect"
	"testing"
)

type nonComparableBag struct{ data []byte }

func (e nonComparableBag) Error() string { return string(e.data) }

// rawFacade mirrors the parity fixture: an interface field makes
// Type().Comparable() true while Value.Comparable() is false when the bag
// holds a non-comparable dynamic type.
type rawFacade struct {
	bag  error
	next error
}

func (r rawFacade) Error() string { return "facade" }
func (r rawFacade) UnwrapRaw() error { return r.next }

func TestSameErrorDoesNotPanicOnNonComparableInterfaceField(t *testing.T) {
	t.Parallel()
	a := rawFacade{bag: nonComparableBag{data: []byte("a")}}
	b := rawFacade{bag: nonComparableBag{data: []byte("a")}}

	// The drifted Type().Comparable() path panics here on Interface()==.
	defer func() {
		if recovered := recover(); recovered != nil {
			t.Fatalf("SameError panicked: %v", recovered)
		}
	}()
	if SameError(a, b) {
		t.Fatal("SameError = true, want false for non-comparable bags")
	}
	if SameError(a, a) {
		// Value.Comparable() is false, so identity among non-comparable
		// values is not claimed; RawChildren still terminates because a
		// nil next child ends the walk.
		t.Fatal("SameError(a, a) = true for non-comparable value; keep the Value.Comparable path")
	}
}

func TestDriftedTypeComparableSameErrorPanics(t *testing.T) {
	t.Parallel()
	a := rawFacade{bag: nonComparableBag{data: []byte("a")}}
	b := rawFacade{bag: nonComparableBag{data: []byte("a")}}

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = driftedTypeComparableSameError(a, b)
	}()
	if !panicked {
		t.Fatal("expected drifted Type().Comparable() SameError to panic on non-comparable bags")
	}

	defer func() {
		if recovered := recover(); recovered != nil {
			t.Fatalf("fixed SameError panicked: %v", recovered)
		}
	}()
	if SameError(a, b) {
		t.Fatal("fixed SameError must not report equality for non-comparable bags")
	}
}

// driftedTypeComparableSameError is the pre-fix algorithm that used
// Type().Comparable(). Kept only so the suite proves the parity/regression
// guard fails against that drift.
func driftedTypeComparableSameError(a, b error) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	av, bv := reflect.ValueOf(a), reflect.ValueOf(b)
	if av.Type() != bv.Type() {
		return false
	}
	if av.Type().Comparable() {
		return av.Interface() == bv.Interface()
	}
	return false
}
