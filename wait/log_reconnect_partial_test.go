package wait

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

// A trailing line without a newline is only provisionally matched. Replaying
// the confirmed prefix on reconnect must not turn that provisional count into
// readiness before the trailing line itself is resolved.
func TestForLogReconnectRejectsStaleProvisionalMatch(t *testing.T) {
	t.Parallel()
	target := newLifecycleTarget(StateRunning)
	target.logStreams = []io.ReadCloser{
		io.NopCloser(strings.NewReader("ready\nready")),
		io.NopCloser(strings.NewReader("ready\nreadyish")),
		io.NopCloser(strings.NewReader("ready\nreadyish\n")),
	}

	err := ForLog("ready$").AsRegexp().
		WithOccurrence(2).
		WithStartupTimeout(150*time.Millisecond).
		WithPollInterval(time.Millisecond).
		WaitUntilReady(context.Background(), target)
	if err == nil {
		t.Fatal("WaitUntilReady succeeded even though only one complete line matched ready$")
	}
	if got := target.logCalls; got < 2 {
		t.Fatalf("FollowLogs calls = %d, want at least the reconnect that rewrote the tail", got)
	}
}

func TestForLogReconnectAcceptsConfirmedProvisionalMatch(t *testing.T) {
	t.Parallel()
	target := newLifecycleTarget(StateRunning)
	target.logStreams = []io.ReadCloser{
		io.NopCloser(strings.NewReader("ready\nready")),
		io.NopCloser(strings.NewReader("ready\nready\n")),
	}

	err := ForLog("ready$").AsRegexp().
		WithOccurrence(2).
		WithStartupTimeout(time.Second).
		WithPollInterval(time.Millisecond).
		WaitUntilReady(context.Background(), target)
	if err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
	if got := target.logCalls; got != 2 {
		t.Fatalf("FollowLogs calls = %d, want 2", got)
	}
}

func TestForLogReconnectCountsReplacementLineAfterGrowth(t *testing.T) {
	t.Parallel()
	target := newLifecycleTarget(StateRunning)
	target.logStreams = []io.ReadCloser{
		io.NopCloser(strings.NewReader("ready\nready")),
		io.NopCloser(strings.NewReader("ready\nreadyish")),
		io.NopCloser(strings.NewReader("ready\nreadyish\nready\n")),
	}

	err := ForLog("ready$").AsRegexp().
		WithOccurrence(2).
		WithStartupTimeout(time.Second).
		WithPollInterval(time.Millisecond).
		WaitUntilReady(context.Background(), target)
	if err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
	if got := target.logCalls; got != 3 {
		t.Fatalf("FollowLogs calls = %d, want 3", got)
	}
}
