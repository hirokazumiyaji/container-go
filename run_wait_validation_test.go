package container

import (
	"context"
	"errors"
	"testing"

	"github.com/hirokazumiyaji/container-go/wait"
)

func TestRunRejectsInvalidForExecOptionsBeforeBackend(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		strategy wait.Strategy
	}{
		{name: "argv NUL", strategy: wait.ForExec([]string{"probe\x00x"})},
		{name: "relative workdir", strategy: wait.ForExec([]string{"true"}).WithWorkDir("relative")},
		{name: "invalid env key", strategy: wait.ForExec([]string{"true"}).WithEnv(map[string]string{"A=B": "v"})},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newTestRunner()
			f.imagePresent = true
			_, err := Run(context.Background(), "redis:7-alpine",
				WithName("myctr"), withRunner(f), withEngine(appleEngine{}),
				WithWaitStrategy(tc.strategy),
			)
			if err == nil {
				t.Fatal("Run accepted an invalid ForExec wait strategy")
			}
			var configErr *wait.ConfigError
			if !errors.As(err, &configErr) {
				t.Fatalf("Run error = %T %v, want *wait.ConfigError", err, err)
			}
			if len(f.calls) != 0 {
				t.Fatalf("Run invoked the backend before rejecting invalid wait options: %v", f.calls)
			}
		})
	}
}
