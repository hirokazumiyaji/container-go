package wait

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

func TestForExecValidateRejectsInvalidOptions(t *testing.T) {
	t.Parallel()
	invalidUTF8 := string([]byte{0xff})
	tests := []struct {
		name      string
		strategy  *ExecStrategy
		wantField string
	}{
		{name: "argv NUL", strategy: ForExec([]string{"probe\x00x"}), wantField: "command argument"},
		{name: "argv invalid UTF-8", strategy: ForExec([]string{"probe", invalidUTF8}), wantField: "command argument"},
		{name: "invalid user", strategy: ForExec([]string{"true"}).WithUser("bad user"), wantField: "user"},
		{name: "relative workdir", strategy: ForExec([]string{"true"}).WithWorkDir("relative"), wantField: "working directory"},
		{name: "workdir control character", strategy: ForExec([]string{"true"}).WithWorkDir("/tmp/bad\nline"), wantField: "working directory"},
		{name: "workdir invalid UTF-8", strategy: ForExec([]string{"true"}).WithWorkDir("/tmp/" + invalidUTF8), wantField: "working directory"},
		{name: "env key with equals", strategy: ForExec([]string{"true"}).WithEnv(map[string]string{"A=B": "v"}), wantField: "environment variable"},
		{name: "env key with whitespace", strategy: ForExec([]string{"true"}).WithEnv(map[string]string{"A B": "v"}), wantField: "environment variable"},
		{name: "env value NUL", strategy: ForExec([]string{"true"}).WithEnv(map[string]string{"A": "v\x00"}), wantField: "environment variable"},
		{name: "env value newline", strategy: ForExec([]string{"true"}).WithEnv(map[string]string{"A": "line1\nline2"}), wantField: "environment variable"},
		{name: "env value too large", strategy: ForExec([]string{"true"}).WithEnv(map[string]string{"A": strings.Repeat("x", cli.MaxStreamOverlap+1)}), wantField: "environment variable"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := Validate(tc.strategy)
			if err == nil {
				t.Fatal("Validate accepted invalid ForExec options")
			}
			var configErr *ConfigError
			if !errors.As(err, &configErr) {
				t.Fatalf("Validate error = %T %v, want *ConfigError", err, err)
			}
			if configErr.Strategy != "ForExec" || configErr.Field != tc.wantField {
				t.Fatalf("ConfigError = %+v, want ForExec field %q", configErr, tc.wantField)
			}
			if !errors.Is(err, ErrInvalidConfiguration) {
				t.Fatalf("Validate error = %v, want ErrInvalidConfiguration", err)
			}
			if waitErr := tc.strategy.WaitUntilReady(context.Background(), newFakeTarget()); !errors.As(waitErr, &configErr) {
				t.Fatalf("WaitUntilReady error = %T %v, want *ConfigError", waitErr, waitErr)
			}
		})
	}
}

func TestForExecValidateAcceptsValidOptions(t *testing.T) {
	t.Parallel()
	strategy := ForExec([]string{"sh", "-c", "exit 0"}).
		WithUser("1000:1000").
		WithWorkDir("/tmp").
		WithEnv(map[string]string{"A": "value", "B": "value=with=equals"})
	if err := Validate(strategy); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestForExecValidateDoesNotLeakEnvironmentValues(t *testing.T) {
	t.Parallel()
	const secret = "exec-validation-secret-value"
	err := Validate(ForExec([]string{"true"}).WithEnv(map[string]string{"A": secret + "\x00"}))
	if err == nil {
		t.Fatal("Validate accepted a NUL environment value")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("Validate error = %q, leaks the environment value", err)
	}
}
