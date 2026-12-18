package container

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeReaperClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeReaperClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeReaperClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type lockedReaperLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedReaperLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedReaperLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func waitForReaperTestCondition(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestReaperShortLivedChildExitsTriggerBoundedBackoff is the regression for a
// child that spawns and replays successfully but exits immediately. Those
// exits must count as spawn failures so the existing retry limit, one-time
// log, and cooldown bound the respawn storm, including monitor respawns.
func TestReaperShortLivedChildExitsTriggerBoundedBackoff(t *testing.T) {
	requirePOSIXShell(t)
	clock := &fakeReaperClock{now: time.Unix(100, 0)}
	const backoff = 5 * time.Second

	var attempts atomic.Int32
	var scriptMu sync.Mutex
	script := "IFS= read -r _; exit 1"
	r := newReaper("unused", "delete")
	t.Cleanup(func() {
		r.killForTest()
		r.closeStdin()
	})
	r.now = clock.Now
	r.retryBackoff = func(int) time.Duration { return backoff }
	r.spawnCommand = func() (*exec.Cmd, error) {
		attempts.Add(1)
		scriptMu.Lock()
		current := script
		scriptMu.Unlock()
		// The child exits only after reading the replay line, so its spawn
		// and the replay write both succeed before the immediate exit.
		return exec.CommandContext(context.Background(), "/bin/sh", "-c", current), nil
	}

	logs := &lockedReaperLog{}
	origOutput := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(origOutput) })

	if err := r.register("ctr-storm", ""); err != nil {
		t.Fatalf("register: %v", err)
	}

	waitForReaperTestCondition(t, "bounded give-up after short-lived children", func() bool {
		r.mu.Lock()
		settled := r.gaveUp && !r.retryPending && !r.retryAt.IsZero()
		r.mu.Unlock()
		return settled && strings.Count(logs.String(), "reaper giving up temporarily") == 1
	})
	if got, want := attempts.Load(), int32(2*maxReaperSpawnFailures); got != want {
		t.Fatalf("spawn attempts before cooldown = %d, want %d", got, want)
	}

	// While the cooldown is active, neither a monitor nor a registration may
	// start another child.
	if err := r.register("ctr-during-cooldown", ""); !errors.Is(err, errReaperSpawnCooldown) {
		t.Fatalf("registration during cooldown error = %v, want cooldown", err)
	}
	if got := attempts.Load(); got != int32(2*maxReaperSpawnFailures) {
		t.Fatalf("registration during cooldown changed spawn attempts to %d", got)
	}

	// Once the fake clock passes the cooldown, a normal registration recovers
	// with a healthy child, replays the retained entries, and clears the
	// failure state without logging give-up again.
	scriptMu.Lock()
	script = "exec cat >/dev/null"
	scriptMu.Unlock()
	clock.Advance(backoff)
	if err := r.register("ctr-recovered", ""); err != nil {
		t.Fatalf("registration after cooldown: %v", err)
	}
	if got, want := attempts.Load(), int32(2*maxReaperSpawnFailures+1); got != want {
		t.Fatalf("spawn attempts after recovery = %d, want %d", got, want)
	}
	if r.gaveUpValue() || r.spawnFailuresValue() != 0 {
		t.Fatalf("failure state after recovery = gaveUp:%v failures:%d", r.gaveUpValue(), r.spawnFailuresValue())
	}
	if got := strings.Count(logs.String(), "reaper giving up temporarily"); got != 1 {
		t.Fatalf("give-up log count after recovery = %d, want 1; output: %s", got, logs.String())
	}
}

// TestReaperBrokenChildEscalatesBackoffAcrossCooldowns keeps a child broken
// across several cooldowns. Each recovery burst must extend the existing
// streak: attempts stay bounded, the one-time give-up log is not repeated,
// and the cooldown level grows instead of restarting at level 1.
func TestReaperBrokenChildEscalatesBackoffAcrossCooldowns(t *testing.T) {
	requirePOSIXShell(t)
	clock := &fakeReaperClock{now: time.Unix(100, 0)}
	backoffForLevel := func(level int) time.Duration {
		return time.Duration(level) * 5 * time.Second
	}

	var attempts atomic.Int32
	var backoffMu sync.Mutex
	var levels []int
	r := newReaper("unused", "delete")
	t.Cleanup(func() {
		r.killForTest()
		r.closeStdin()
	})
	r.now = clock.Now
	r.retryBackoff = func(level int) time.Duration {
		backoffMu.Lock()
		levels = append(levels, level)
		backoffMu.Unlock()
		return backoffForLevel(level)
	}
	r.spawnCommand = func() (*exec.Cmd, error) {
		attempts.Add(1)
		return exec.CommandContext(context.Background(), "/bin/sh", "-c", "IFS= read -r _; exit 1"), nil
	}

	logs := &lockedReaperLog{}
	origOutput := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(origOutput) })

	if err := r.register("ctr-broken", ""); err != nil {
		t.Fatalf("register: %v", err)
	}
	waitForCooldown := func(level int, wantAttempts int32) {
		t.Helper()
		waitForReaperTestCondition(t, fmt.Sprintf("cooldown level %d", level), func() bool {
			r.mu.Lock()
			settled := r.gaveUp && !r.retryPending && !r.retryAt.IsZero() && r.retryLevel == level
			retryAt := r.retryAt
			r.mu.Unlock()
			if !settled || !retryAt.Equal(clock.Now().Add(backoffForLevel(level))) {
				return false
			}
			backoffMu.Lock()
			recorded := append([]int(nil), levels...)
			backoffMu.Unlock()
			if len(recorded) != level {
				return false
			}
			for i, got := range recorded {
				if got != i+1 {
					return false
				}
			}
			return attempts.Load() == wantAttempts && strings.Count(logs.String(), "reaper giving up temporarily") == 1
		})
	}

	waitForCooldown(1, int32(2*maxReaperSpawnFailures))
	const cycles = 3
	for cycle := 1; cycle <= cycles; cycle++ {
		clock.Advance(backoffForLevel(cycle))
		if err := r.register(fmt.Sprintf("ctr-broken-%d", cycle), ""); err != nil {
			t.Fatalf("recovery registration %d: %v", cycle, err)
		}
		waitForCooldown(cycle+1, int32(2*maxReaperSpawnFailures+cycle*maxReaperSpawnFailures))
	}
}

// TestReaperLongLivedChildExitClearsFailureState starts with two short-lived
// exits, then lets a child outlive the threshold and kills it. That exit must
// clear the accumulated failures: the next failed spawn starts a new streak at
// one instead of immediately reaching the limit.
func TestReaperLongLivedChildExitClearsFailureState(t *testing.T) {
	t.Parallel()
	requirePOSIXShell(t)
	clock := &fakeReaperClock{now: time.Unix(100, 0)}
	var attempts atomic.Int32
	r := newReaper("unused", "delete")
	t.Cleanup(func() {
		r.killForTest()
		r.closeStdin()
	})
	r.now = clock.Now
	r.spawnCommand = func() (*exec.Cmd, error) {
		n := attempts.Add(1)
		switch {
		case n <= 2:
			return exec.CommandContext(context.Background(), "/bin/sh", "-c", "IFS= read -r _; exit 1"), nil
		case n == 3:
			return exec.CommandContext(context.Background(), "/bin/sh", "-c", "IFS= read -r _; exec cat >/dev/null"), nil
		case n == 4:
			return nil, errors.New("synthetic spawn failure after a long-lived exit")
		default:
			return exec.CommandContext(context.Background(), "/bin/sh", "-c", "exec cat >/dev/null"), nil
		}
	}
	if err := r.register("ctr-long-lived", ""); err != nil {
		t.Fatalf("register: %v", err)
	}

	waitForReaperTestCondition(t, "third spawn after two short-lived exits", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return attempts.Load() == 3 && r.cmd != nil
	})
	// Wait for the third child's replay write before inspecting and killing it.
	r.opMu.Lock()
	r.mu.Lock()
	current := r.cmd
	r.mu.Unlock()
	r.opMu.Unlock()
	if current == nil {
		t.Fatal("no current reaper child after two short-lived exits")
	}
	if got := r.spawnFailuresValue(); got != 2 {
		t.Fatalf("spawnFailures after two short-lived exits = %d, want 2", got)
	}

	clock.Advance(minReaperChildLifetime)
	if err := current.Process.Kill(); err != nil {
		t.Fatalf("kill long-lived reaper child: %v", err)
	}
	waitForReaperTestCondition(t, "recovery spawn after long-lived exit", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.gaveUp || (attempts.Load() == 5 && r.cmd != nil && r.cmd != current)
	})
	r.opMu.Lock()
	r.mu.Lock()
	failures := r.spawnFailures
	gaveUp := r.gaveUp
	r.mu.Unlock()
	r.opMu.Unlock()
	if gaveUp {
		t.Fatal("spawn failure after a long-lived exit hit the retry limit; the long-lived exit did not clear the failure count")
	}
	if got := attempts.Load(); got != 5 {
		t.Fatalf("spawn attempts after long-lived exit = %d, want 5", got)
	}
	if failures != 1 {
		t.Fatalf("spawnFailures after one failed spawn past the long-lived exit = %d, want 1", failures)
	}
}
