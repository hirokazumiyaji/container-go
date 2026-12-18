package container

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

type probeSkipRunner struct {
	calls []string
	err   error
}

func (r *probeSkipRunner) Run(_ context.Context, args ...string) ([]byte, []byte, error) {
	r.calls = append(r.calls, strings.Join(args, " "))
	if r.err != nil {
		return nil, nil, r.err
	}
	return []byte("29.7.2"), nil, nil
}

func TestDockerProbeSkipsDaemonResponseStderr(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		args       []string
		stderr     string
		wantProbes int
	}{
		{
			name:   "daemon no such container",
			args:   []string{"inspect", "myctr"},
			stderr: "Error response from daemon: No such container: myctr",
		},
		{
			name:   "daemon no such object",
			args:   []string{"inspect", "myctr"},
			stderr: "Error response from daemon: No such object: myctr",
		},
		{
			name:   "daemon conflict",
			args:   []string{"run", "--name", "myctr", "redis:7-alpine"},
			stderr: `Error response from daemon: Conflict. The container name "/myctr" is already in use by container "abc"`,
		},
		{
			name:   "generic not-found wrapper",
			args:   []string{"inspect", "myctr"},
			stderr: "Error: No such container: myctr",
		},
		{
			name:       "application not-found wording",
			args:       []string{"inspect", "myctr"},
			stderr:     "Error: application: no such container: myctr",
			wantProbes: 1,
		},
		{
			name:       "ordinary failure",
			args:       []string{"inspect", "myctr"},
			stderr:     "command failed",
			wantProbes: 1,
		},
		{
			name:       "daemon desktop startup failure",
			args:       []string{"inspect", "myctr"},
			stderr:     "Error response from daemon: Docker Desktop is unable to start",
			wantProbes: 1,
		},
		{
			name:       "daemon connection refused",
			args:       []string{"inspect", "myctr"},
			stderr:     "Error response from daemon: dial unix /var/run/docker.sock: connect: connection refused",
			wantProbes: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := &cli.CLIError{
				Binary: "docker", Args: tc.args, ExitCode: 1, Stderr: tc.stderr,
			}
			runner := &probeSkipRunner{}
			got := cli.Classify(context.Background(), runner, original, dockerEngine{}.probe())
			if len(runner.calls) != tc.wantProbes {
				t.Fatalf("probe calls = %v, want %d", runner.calls, tc.wantProbes)
			}
			if !errors.Is(got, original) {
				t.Fatalf("error = %v, want original error preserved", got)
			}
			if errors.Is(got, ErrSystemNotRunning) {
				t.Fatalf("error = %v, want no daemon-down classification", got)
			}
		})
	}
}

func TestDockerDaemonResponseLivenessStillClassifiesDaemonDown(t *testing.T) {
	t.Parallel()
	for _, stderr := range []string{
		"Error response from daemon: Docker Desktop is unable to start",
		"Error response from daemon: dial unix /var/run/docker.sock: connect: connection refused",
	} {
		t.Run(stderr, func(t *testing.T) {
			original := &cli.CLIError{
				Binary: "docker", Args: []string{"inspect", "myctr"}, ExitCode: 1, Stderr: stderr,
			}
			probeErr := &cli.CLIError{
				Binary: "docker", Args: []string{"version", "--format", "{{.Server.Version}}"},
				ExitCode: 1, Stderr: "Cannot connect to the Docker daemon",
			}
			runner := &probeSkipRunner{err: probeErr}

			got := cli.Classify(context.Background(), runner, original, dockerEngine{}.probe())
			if len(runner.calls) != 1 {
				t.Fatalf("probe calls = %v, want 1 for daemon-down response", runner.calls)
			}
			for _, want := range []error{original, probeErr, ErrSystemNotRunning} {
				if !errors.Is(got, want) {
					t.Fatalf("classify error = %v, want chain %v", got, want)
				}
			}
		})
	}
}

func TestDockerNotFoundClassificationDoesNotProbe(t *testing.T) {
	t.Parallel()
	original := &cli.CLIError{
		Binary: "docker", Args: []string{"inspect", "myctr"}, ExitCode: 1,
		Stderr: "Error response from daemon: No such container: myctr",
	}
	probeErr := &cli.CLIError{
		Binary: "docker", Args: []string{"version", "--format", "{{.Server.Version}}"},
		ExitCode: 1, Stderr: "Cannot connect to the Docker daemon",
	}
	runner := &probeSkipRunner{err: probeErr}

	got := classifyErrorFor(context.Background(), runner, original, dockerEngine{}, "inspect", "myctr")
	if len(runner.calls) != 0 {
		t.Fatalf("probe calls = %v, want none for a daemon not-found response", runner.calls)
	}
	if !errors.Is(got, original) {
		t.Fatalf("classify error = %v, want original error", got)
	}
	if errors.Is(got, ErrSystemNotRunning) {
		t.Fatalf("classify error = %v, daemon not-found response must not be daemon-down", got)
	}
}

type probeCacheFuncRunner func(context.Context, ...string) ([]byte, []byte, error)

func (f probeCacheFuncRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	return f(ctx, args...)
}

type probeCacheStructRunner struct {
	calls *int
}

func (r probeCacheStructRunner) Run(context.Context, ...string) ([]byte, []byte, error) {
	*r.calls++
	return []byte("29.7.2"), nil, nil
}

func TestProbeCacheDoesNotShareNonPointerRunners(t *testing.T) {
	t.Parallel()
	original := &cli.CLIError{
		Binary: "docker", Args: []string{"inspect", "myctr"}, ExitCode: 1,
		Stderr: "command failed",
	}
	firstFuncCalls, secondFuncCalls := 0, 0
	firstFunc := probeCacheFuncRunner(func(context.Context, ...string) ([]byte, []byte, error) {
		firstFuncCalls++
		return []byte("29.7.2"), nil, nil
	})
	secondFunc := probeCacheFuncRunner(func(context.Context, ...string) ([]byte, []byte, error) {
		secondFuncCalls++
		return []byte("29.7.2"), nil, nil
	})
	classifyErrorWithProbe(context.Background(), firstFunc, original, dockerEngine{}, 0)
	classifyErrorWithProbe(context.Background(), secondFunc, original, dockerEngine{}, 0)
	if firstFuncCalls != 1 || secondFuncCalls != 1 {
		t.Fatalf("func runner probe calls = %d and %d, want 1 each", firstFuncCalls, secondFuncCalls)
	}

	firstStructCalls, secondStructCalls := 0, 0
	firstStruct := probeCacheStructRunner{calls: &firstStructCalls}
	secondStruct := probeCacheStructRunner{calls: &secondStructCalls}
	classifyErrorWithProbe(context.Background(), firstStruct, original, dockerEngine{}, 0)
	classifyErrorWithProbe(context.Background(), secondStruct, original, dockerEngine{}, 0)
	if firstStructCalls != 1 || secondStructCalls != 1 {
		t.Fatalf("struct runner probe calls = %d and %d, want 1 each", firstStructCalls, secondStructCalls)
	}
}

func TestClassifyErrorCachesProbePerTarget(t *testing.T) {
	t.Parallel()
	original := &cli.CLIError{
		Binary: "docker", Args: []string{"inspect", "myctr"}, ExitCode: 1,
		Stderr: "command failed",
	}
	probeErr := &cli.CLIError{
		Binary: "docker", Args: []string{"version", "--format", "{{.Server.Version}}"},
		ExitCode: 1, Stderr: "Cannot connect to the Docker daemon",
	}
	runner := &probeSkipRunner{err: probeErr}

	first := classifyErrorWithProbe(context.Background(), runner, original, dockerEngine{}, 0)
	if len(runner.calls) != 1 || !errors.Is(first, ErrSystemNotRunning) {
		t.Fatalf("first classify = %v (calls %v), want one probe and daemon-down", first, runner.calls)
	}
	second := classifyErrorWithProbe(context.Background(), runner, original, dockerEngine{}, 0)
	if len(runner.calls) != 1 {
		t.Fatalf("probe calls = %v after repeated failure, want cached single probe", runner.calls)
	}
	for _, want := range []error{original, probeErr, ErrSystemNotRunning} {
		if !errors.Is(second, want) {
			t.Fatalf("second classify = %v, want chain %v", second, want)
		}
	}

	// Same runner but another daemon target: the cached result must not leak.
	other := newDockerEngine("tcp://daemon-b:2375", "", "", "")
	classifyErrorWithProbe(context.Background(), runner, original, other, 0)
	if len(runner.calls) != 2 {
		t.Fatalf("probe calls = %v for another target, want 2", runner.calls)
	}
}
