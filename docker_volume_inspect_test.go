package container_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func inspectDockerVolumeWith(ctx context.Context, run func(context.Context, ...string) ([]byte, error), name string) (bool, error) {
	out, err := run(ctx, "volume", "inspect", name)
	if err == nil {
		return true, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, fmt.Errorf("inspect Docker volume %q: %w: %s", name, ctxErr, strings.TrimSpace(string(out)))
	}
	if strings.Contains(strings.ToLower(string(out)), "no such volume") {
		return false, nil
	}
	return false, fmt.Errorf("inspect Docker volume %q: %w: %s", name, err, strings.TrimSpace(string(out)))
}

func TestDockerVolumeInspectClassifiesOnlyNoSuchVolumeAsAbsent(t *testing.T) {
	t.Parallel()
	exitErr := errors.New("exit status 1")
	for _, tc := range []struct {
		name        string
		out         string
		err         error
		wantExists  bool
		wantErrText string
	}{
		{name: "present", out: "[]", wantExists: true},
		{name: "absent", out: "Error response from daemon: get missing: no such volume\n", err: exitErr},
		{name: "daemon error", out: "Cannot connect to the Docker daemon\n", err: exitErr, wantErrText: "Cannot connect"},
		{name: "permission error", out: "permission denied while trying to connect to the Docker daemon socket\n", err: exitErr, wantErrText: "permission denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotArgs []string
			exists, err := inspectDockerVolumeWith(context.Background(), func(_ context.Context, args ...string) ([]byte, error) {
				gotArgs = append([]string(nil), args...)
				return []byte(tc.out), tc.err
			}, "volume-under-test")
			if exists != tc.wantExists {
				t.Errorf("exists = %v, want %v", exists, tc.wantExists)
			}
			if tc.wantErrText == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErrText != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErrText)) {
				t.Fatalf("error = %v, want text %q", err, tc.wantErrText)
			}
			if want := []string{"volume", "inspect", "volume-under-test"}; !slices.Equal(gotArgs, want) {
				t.Errorf("args = %v, want %v", gotArgs, want)
			}
		})
	}

	t.Run("context error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		exists, err := inspectDockerVolumeWith(ctx, func(ctx context.Context, _ ...string) ([]byte, error) {
			return []byte("no such volume"), ctx.Err()
		}, "volume-under-test")
		if exists {
			t.Error("exists = true, want false")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	})
}
