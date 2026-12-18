package container

import (
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const maxStopTestDuration time.Duration = math.MaxInt64

type stopArgsBuilder func(string, *time.Duration) ([]string, error)

func TestDockerStopArgs(t *testing.T) {
	t.Parallel()
	testStopArgs(t, dockerEngine{}.stopArgs, maxDockerStopSeconds, "-t")
}

func TestAppleStopArgs(t *testing.T) {
	t.Parallel()
	testStopArgs(t, appleEngine{}.stopArgs, maxAppleStopSeconds, "--time")
}

func testStopArgs(t *testing.T, build stopArgsBuilder, maxSeconds int64, timeoutFlag string) {
	t.Helper()

	maxTimeout := time.Duration(maxSeconds) * time.Second
	maxArg := strconv.FormatInt(maxSeconds, 10)
	cases := []struct {
		name        string
		nilTimeout  bool
		timeout     time.Duration
		wantSeconds string
		wantErr     bool
	}{
		{name: "nil omits time", nilTimeout: true},
		{name: "zero", wantSeconds: "0"},
		{name: "one nanosecond", timeout: time.Nanosecond, wantSeconds: "1"},
		{name: "sub-second", timeout: 999 * time.Millisecond, wantSeconds: "1"},
		{name: "whole second", timeout: time.Second, wantSeconds: "1"},
		{name: "fractional second", timeout: 1500 * time.Millisecond, wantSeconds: "2"},
		{name: "negative", timeout: -time.Second, wantErr: true},
		{name: "backend maximum", timeout: maxTimeout, wantSeconds: maxArg},
		{name: "first value rounding above maximum", timeout: maxTimeout + time.Nanosecond, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var timeout *time.Duration
			if !tc.nilTimeout {
				timeout = &tc.timeout
			}
			got, err := build("myctr", timeout)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("stopArgs = %v, want error", got)
				}
				if got != nil {
					t.Errorf("stopArgs = %v, want nil on error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("stopArgs: %v", err)
			}
			want := []string{"stop"}
			if !tc.nilTimeout {
				want = append(want, timeoutFlag, tc.wantSeconds)
			}
			want = append(want, "myctr")
			if !slices.Equal(got, want) {
				t.Errorf("stopArgs = %v, want %v", got, want)
			}
		})
	}
}

func TestStopTimeout(t *testing.T) {
	backends := []struct {
		name        string
		engine      engine
		maxSeconds  int64
		timeoutFlag string
	}{
		{name: "Apple", engine: appleEngine{}, maxSeconds: maxAppleStopSeconds, timeoutFlag: "--time"},
		{name: "Docker", engine: dockerEngine{}, maxSeconds: maxDockerStopSeconds, timeoutFlag: "-t"},
	}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			maxTimeout := time.Duration(backend.maxSeconds) * time.Second
			cases := []struct {
				name        string
				nilTimeout  bool
				timeout     time.Duration
				wantFlag    bool
				wantSeconds string
				wantErr     bool
			}{
				{name: "nil uses backend default", nilTimeout: true},
				{name: "zero requests immediate stop", wantFlag: true, wantSeconds: "0"},
				{name: "one nanosecond rounds up", timeout: time.Nanosecond, wantFlag: true, wantSeconds: "1"},
				{name: "sub-second rounds up", timeout: 999 * time.Millisecond, wantFlag: true, wantSeconds: "1"},
				{name: "one second is unchanged", timeout: time.Second, wantFlag: true, wantSeconds: "1"},
				{name: "fractional second rounds up", timeout: 1500 * time.Millisecond, wantFlag: true, wantSeconds: "2"},
				{name: "negative is rejected", timeout: -time.Second, wantErr: true},
				{name: "backend maximum", timeout: maxTimeout, wantFlag: true, wantSeconds: strconv.FormatInt(backend.maxSeconds, 10)},
				{name: "first value rounding above maximum", timeout: maxTimeout + time.Nanosecond, wantErr: true},
				{name: "maximum duration", timeout: maxStopTestDuration, wantErr: true},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					ctr, runner := newStopTestContainer(t, backend.engine)
					runner.calls = nil

					var timeout *time.Duration
					if !tc.nilTimeout {
						timeout = &tc.timeout
					}
					err := ctr.Stop(context.Background(), timeout)
					if tc.wantErr {
						if err == nil {
							t.Fatal("Stop returned nil error")
						}
						if stop := runner.callWith("stop"); stop != nil {
							t.Fatalf("invalid timeout reached backend: %v", stop)
						}
						return
					}
					if err != nil {
						t.Fatalf("Stop: %v", err)
					}

					want := []string{"stop"}
					if tc.wantFlag {
						want = append(want, backend.timeoutFlag, tc.wantSeconds)
					}
					wantTarget := "myctr"
					if _, ok := backend.engine.(dockerEngine); ok {
						wantTarget = dockerFixtureID
					}
					want = append(want, wantTarget)
					if got := runner.callWith("stop"); !slices.Equal(got, want) {
						t.Errorf("stop args = %v, want %v", got, want)
					}
				})
			}
		})
	}
}

func newStopTestContainer(t *testing.T, eng engine) (*Container, *fakeRunner) {
	t.Helper()
	if _, ok := eng.(dockerEngine); ok {
		runner := &dockerRunner{fakeRunner: newTestRunner()}
		return runDockerTestContainer(t, runner), runner.fakeRunner
	}
	runner := newTestRunner()
	return runTestContainer(t, runner), runner
}

// A caller-supplied Duration can be large enough that adding the operation's
// query budget overflows. The backend's range validation must report the
// invalid timeout instead of an already-expired context.
func TestStopOverflowingTimeoutUsesBackendValidation(t *testing.T) {
	backends := []struct {
		name   string
		engine engine
	}{
		{name: "Apple", engine: appleEngine{}},
		{name: "Docker", engine: dockerEngine{}},
	}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			ctr, runner := newStopTestContainer(t, backend.engine)
			runner.calls = nil

			timeout := maxStopTestDuration
			err := ctr.Stop(context.Background(), &timeout)
			if err == nil {
				t.Fatal("Stop accepted an out-of-range timeout")
			}
			if errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Stop error = %v, want the backend timeout validation", err)
			}
			if !strings.Contains(err.Error(), "exceeds backend limit") {
				t.Fatalf("Stop error = %v, want the backend timeout limit", err)
			}
			if stop := runner.callWith("stop"); stop != nil {
				t.Fatalf("out-of-range timeout reached the backend: %v", stop)
			}
		})
	}
}

func TestRestartOverflowingTimeoutUsesBackendValidation(t *testing.T) {
	ctr, runner := newStopTestContainer(t, dockerEngine{})
	runner.calls = nil

	timeout := maxStopTestDuration
	err := ctr.Restart(context.Background(), &timeout)
	if err == nil {
		t.Fatal("Restart accepted an out-of-range timeout")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Restart error = %v, want the backend timeout validation", err)
	}
	if !strings.Contains(err.Error(), "exceeds backend limit") {
		t.Fatalf("Restart error = %v, want the backend timeout limit", err)
	}
	if restart := runner.callWith("restart"); restart != nil {
		t.Fatalf("out-of-range timeout reached the backend: %v", restart)
	}
}
