package wait

import (
	"context"
	"errors"
	"testing"
	"time"
)

// overridingFuncStrategy embeds a built-in strategy but overrides
// WaitUntilReady. Composites must call the override rather than the promoted
// internal helper of the embedded built-in.
type overridingFuncStrategy struct {
	*FuncStrategy
	called bool
	err    error
}

func (s *overridingFuncStrategy) WaitUntilReady(context.Context, Target) error {
	s.called = true
	return s.err
}

func TestCompositesCallOverriddenEmbeddedWaitUntilReady(t *testing.T) {
	t.Parallel()
	cases := map[string]func(Strategy) error{
		"ForAll": func(s Strategy) error {
			return ForAll(s).WithStartupTimeout(time.Second).WaitUntilReady(context.Background(), newFakeTarget())
		},
		"ForAny": func(s Strategy) error {
			return ForAny(s).WithStartupTimeout(time.Second).WaitUntilReady(context.Background(), newFakeTarget())
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			sentinel := errors.New("override failed")
			child := &overridingFuncStrategy{
				FuncStrategy: ForFunc(func(context.Context, Target) error { return nil }),
				err:          sentinel,
			}
			err := run(child)
			if !child.called {
				t.Fatalf("%s skipped the embedded strategy's overridden WaitUntilReady", name)
			}
			if !errors.Is(err, sentinel) {
				t.Fatalf("error = %v, want the override error", err)
			}
		})
	}
}
