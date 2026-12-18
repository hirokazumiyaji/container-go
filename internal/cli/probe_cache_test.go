package cli

import (
	"context"
	"errors"
	"testing"
	"time"
)

type probeCountingRunner struct {
	calls  int
	stdout string
	err    error
}

func (r *probeCountingRunner) Run(context.Context, ...string) ([]byte, []byte, error) {
	r.calls++
	return []byte(r.stdout), nil, r.err
}

func installTestProbeCache(t *testing.T, ttl time.Duration) *time.Time {
	t.Helper()
	now := time.Unix(1_700_000_000, 0)
	cache := newProbeCache(ttl, probeCacheLimit)
	cache.now = func() time.Time { return now }
	previous := probeResults
	probeResults = cache
	t.Cleanup(func() { probeResults = previous })
	return &now
}

func TestClassifySkipsProbeWhenDaemonAnswered(t *testing.T) {
	t.Parallel()
	original := &CLIError{
		Binary: "docker", Args: []string{"inspect", "myctr"}, ExitCode: 1,
		Stderr: "Error response from daemon: No such container: myctr",
	}
	probeErr := &CLIError{
		Binary: "docker", Args: []string{"version"}, ExitCode: 1,
		Stderr: "Cannot connect to the Docker daemon",
	}
	runner := &probeCountingRunner{err: probeErr}
	probe := Probe{
		Args: []string{"version"}, Hint: "start the Docker daemon", Binary: "docker",
		DaemonAnswered: func(err error) bool { return errors.Is(err, original) },
	}

	got := Classify(context.Background(), runner, original, probe)
	if runner.calls != 0 {
		t.Fatalf("probe calls = %d, want 0 when the daemon already answered", runner.calls)
	}
	if !errors.Is(got, original) {
		t.Fatalf("error = %v, want original error", got)
	}
	if errors.Is(got, ErrSystemNotRunning) {
		t.Fatalf("error = %v, daemon response must not be classified as daemon-down", got)
	}
}

func TestClassifyCachesProbeResultUntilTTL(t *testing.T) {
	now := installTestProbeCache(t, probeCacheTTL)
	original := &CLIError{Binary: "docker", Args: []string{"inspect", "myctr"}, ExitCode: 1, Stderr: "command failed"}
	probeErr := &CLIError{
		Binary: "docker", Args: []string{"version"}, ExitCode: 1,
		Stderr: "Cannot connect to the Docker daemon",
	}
	runner := &probeCountingRunner{err: probeErr}
	probe := Probe{
		Args: []string{"version"}, Hint: "start the Docker daemon", Binary: "docker",
		Target: "docker-target-a",
	}

	first := Classify(context.Background(), runner, original, probe)
	if runner.calls != 1 || !errors.Is(first, ErrSystemNotRunning) || !errors.Is(first, probeErr) {
		t.Fatalf("first Classify = %v (calls %d), want daemon-down with one probe", first, runner.calls)
	}
	second := Classify(context.Background(), runner, original, probe)
	if runner.calls != 1 {
		t.Fatalf("probe calls = %d after second Classify, want cached 1", runner.calls)
	}
	if !errors.Is(second, ErrSystemNotRunning) || !errors.Is(second, probeErr) || !errors.Is(second, original) {
		t.Fatalf("second Classify = %v, want cached classification and chains", second)
	}

	// A different target must not reuse the first target's probe result.
	otherTarget := probe
	otherTarget.Target = "docker-target-b"
	Classify(context.Background(), runner, original, otherTarget)
	if runner.calls != 2 {
		t.Fatalf("probe calls = %d after another target, want 2", runner.calls)
	}

	// Still inside the TTL for target-a.
	*now = now.Add(probeCacheTTL - time.Millisecond)
	Classify(context.Background(), runner, original, probe)
	if runner.calls != 2 {
		t.Fatalf("probe calls = %d just before expiry, want cached 2", runner.calls)
	}
	// At the TTL boundary the cached result expires and the probe runs again.
	*now = now.Add(time.Millisecond)
	got := Classify(context.Background(), runner, original, probe)
	if runner.calls != 3 {
		t.Fatalf("probe calls = %d at TTL expiry, want 3", runner.calls)
	}
	if !errors.Is(got, ErrSystemNotRunning) {
		t.Fatalf("error = %v, want refreshed daemon-down classification", got)
	}
}

func TestClassifyCachesSuccessfulProbeResultUntilTTL(t *testing.T) {
	now := installTestProbeCache(t, probeCacheTTL)
	original := &CLIError{Binary: "docker", Args: []string{"inspect", "myctr"}, ExitCode: 1, Stderr: "command failed"}
	runner := &probeCountingRunner{stdout: "29.7.2"}
	probe := Probe{
		Args: []string{"version"}, Hint: "start the Docker daemon", Binary: "docker",
		Target: "docker-target-ok",
	}

	for i := 0; i < 2; i++ {
		got := Classify(context.Background(), runner, original, probe)
		if !errors.Is(got, original) || errors.Is(got, ErrSystemNotRunning) {
			t.Fatalf("Classify call %d = %v, want original error", i+1, got)
		}
	}
	if runner.calls != 1 {
		t.Fatalf("probe calls = %d for repeated successful probes, want 1", runner.calls)
	}
	*now = now.Add(probeCacheTTL)
	if got := Classify(context.Background(), runner, original, probe); !errors.Is(got, original) {
		t.Fatalf("Classify after expiry = %v, want original error", got)
	}
	if runner.calls != 2 {
		t.Fatalf("probe calls = %d after TTL expiry, want 2", runner.calls)
	}
}

func TestClassifyDoesNotCacheWithoutProbeTarget(t *testing.T) {
	installTestProbeCache(t, probeCacheTTL)
	original := &CLIError{Binary: "docker", Args: []string{"inspect", "myctr"}, ExitCode: 1, Stderr: "command failed"}
	runner := &probeCountingRunner{stdout: "29.7.2"}
	probe := Probe{Args: []string{"version"}, Hint: "start the Docker daemon", Binary: "docker"}

	Classify(context.Background(), runner, original, probe)
	Classify(context.Background(), runner, original, probe)
	if runner.calls != 2 {
		t.Fatalf("probe calls = %d without Target, want 2", runner.calls)
	}
}
