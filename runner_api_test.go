package container_test

import (
	"context"
	"io"
	"testing"

	"github.com/hirokazumiyaji/container-go"
)

// externalCapabilityRunner implements Runner, WriterRunner, and StdinRunner
// using only the public root API. It proves an external package can supply
// streaming output and stdin support without naming an internal type.
type externalCapabilityRunner struct{}

func (*externalCapabilityRunner) Run(context.Context, ...string) ([]byte, []byte, error) {
	return nil, nil, nil
}

func (*externalCapabilityRunner) RunTo(_ context.Context, _, _ io.Writer, _ ...string) (container.RunnerOutputStats, error) {
	return container.RunnerOutputStats{}, nil
}

func (*externalCapabilityRunner) RunWithStdin(_ context.Context, _ io.Reader, _, _ io.Writer, _ ...string) (container.RunnerOutputStats, error) {
	return container.RunnerOutputStats{}, nil
}

var (
	_ container.Runner       = (*externalCapabilityRunner)(nil)
	_ container.WriterRunner = (*externalCapabilityRunner)(nil)
	_ container.StdinRunner  = (*externalCapabilityRunner)(nil)
)

// externalEmbeddedRunner inherits the optional capabilities by embedding
// ExecRunner.
type externalEmbeddedRunner struct {
	container.ExecRunner
}

var (
	_ container.Runner       = (*externalEmbeddedRunner)(nil)
	_ container.WriterRunner = (*externalEmbeddedRunner)(nil)
	_ container.StdinRunner  = (*externalEmbeddedRunner)(nil)
)

func TestExternalRunnerImplementsStreamingAndStdinCapabilities(t *testing.T) {
	t.Parallel()
	var runner container.Runner = &externalCapabilityRunner{}
	if _, ok := runner.(container.WriterRunner); !ok {
		t.Fatal("external runner does not satisfy WriterRunner")
	}
	if _, ok := runner.(container.StdinRunner); !ok {
		t.Fatal("external runner does not satisfy StdinRunner")
	}
	stats := container.RunnerOutputStats{
		StdoutBytes:     5,
		StderrBytes:     2,
		StderrTruncated: true,
	}
	if stats.StdoutBytes != 5 || stats.StderrBytes != 2 || !stats.Truncated() {
		t.Fatalf("RunnerOutputStats = %+v, want per-stream counts and truncation", stats)
	}
}
