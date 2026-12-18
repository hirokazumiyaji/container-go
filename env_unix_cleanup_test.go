//go:build !windows

package container

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func requireEnvFileLocks(t *testing.T) {
	t.Helper()
	if !envFileLocksSupported {
		t.Skip("advisory env-file locks are unavailable on this platform")
	}
}

func newCleanupEnvFile(t *testing.T) string {
	t.Helper()
	requireEnvFileLocks(t)
	isolateEnvFileRoot(t)
	_, dir, err := writeEnvFile(map[string]string{"TOKEN": "secret"})
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func setEnvCleanupRetry(t *testing.T, attempts int, interval time.Duration) {
	t.Helper()
	oldAttempts, oldInterval := envCleanupRetryAttempts, envCleanupRetryInterval
	envCleanupRetryAttempts, envCleanupRetryInterval = attempts, interval
	t.Cleanup(func() { envCleanupRetryAttempts, envCleanupRetryInterval = oldAttempts, oldInterval })
}

func waitForScheduledEnvCleanup(t *testing.T, dir string, wantCleared bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, loaded := pendingEnvCleanupRetries.Load(dir); !loaded && (!wantCleared || loadEnvCleanupState(dir) == nil) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("scheduled cleanup for %q did not finish", dir)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCleanupEnvFileWithRetry(t *testing.T) {
	dir := newCleanupEnvFile(t)
	scheduleEnvCleanupRetry("")
	scheduleEnvCleanupRetry(filepath.Join(t.TempDir(), "missing"))
	if err := cleanupEnvFileWithRetry(""); err != nil {
		t.Fatalf("cleanupEnvFileWithRetry(\"\") = %v, want nil", err)
	}
	if err := cleanupEnvFileWithRetry(dir); err != nil {
		t.Fatalf("cleanupEnvFileWithRetry: %v", err)
	}
	if state := loadEnvCleanupState(dir); state != nil {
		t.Fatalf("cleanup ownership remains after retry: %#v", state)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("environment directory remains after retry: %v", err)
	}
}

func TestRetryEnvFileCleanupAtRetriesAfterFailure(t *testing.T) {
	dir := newCleanupEnvFile(t)
	base := filepath.Dir(filepath.Dir(dir))
	calls := 0
	err := retryEnvFileCleanupAt(context.Background(), dir, envFileCleanupOptions{
		base: base,
		removeAll: func(path string) error {
			calls++
			if calls > 1 {
				return os.RemoveAll(path)
			}
			return errors.New("transient removal failure")
		},
	})
	if err != nil || calls != 2 || loadEnvCleanupState(dir) != nil {
		t.Fatalf("retry = %v, removeAll calls = %d, state = %#v", err, calls, loadEnvCleanupState(dir))
	}
}

func TestScheduleEnvCleanupRetryRetainsPendingOnFailure(t *testing.T) {
	dir := newCleanupEnvFile(t)
	setEnvCleanupRetry(t, 2, time.Millisecond)
	extra := filepath.Join(dir, "unexpected")
	if err := os.WriteFile(extra, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	scheduleEnvCleanupRetry(dir)
	waitForScheduledEnvCleanup(t, dir, false)
	if state := loadEnvCleanupState(dir); state == nil {
		t.Fatal("failed scheduled cleanup dropped ownership")
	}
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	if err := cleanupEnvFile(dir); err != nil {
		t.Fatalf("cleanup after scheduled failure: %v", err)
	}
}

func TestScheduleEnvCleanupRetryRetriesAfterTombstoneFailure(t *testing.T) {
	dir := newCleanupEnvFile(t)
	setEnvCleanupRetry(t, 30, 100*time.Millisecond)
	var once sync.Once
	created := make(chan struct{})
	oldHook := envFileBeforeChildUnlinkHook
	envFileBeforeChildUnlinkHook = func(path string) {
		once.Do(func() {
			_ = os.WriteFile(filepath.Join(filepath.Dir(path), "unexpected"), []byte("x"), 0o600)
			close(created)
		})
	}
	defer func() { envFileBeforeChildUnlinkHook = oldHook }()
	scheduleEnvCleanupRetry(dir)
	select {
	case <-created:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not reach child unlink")
	}
	state := loadEnvCleanupState(dir)
	if state == nil {
		t.Fatal("cleanup ownership disappeared during first attempt")
	}
	state.mu.Lock()
	pending, tombstone := state.pending, state.path
	state.mu.Unlock()
	if !pending {
		t.Fatal("first cleanup attempt did not leave pending state")
	}
	if err := os.Remove(filepath.Join(tombstone, "unexpected")); err != nil {
		t.Fatal(err)
	}
	waitForScheduledEnvCleanup(t, dir, true)
	if state := loadEnvCleanupState(dir); state != nil {
		t.Fatalf("cleanup ownership remains after tombstone retry: %#v", state)
	}
	if _, err := os.Stat(tombstone); !os.IsNotExist(err) {
		t.Fatalf("tombstone directory remains after retry: %v", err)
	}
}

func TestRetryEnvFileCleanupWithError(t *testing.T) {
	requireEnvFileLocks(t)
	if err := retryEnvFileCleanupWithError(nil); err != nil {
		t.Fatalf("retryEnvFileCleanupWithError(nil) = %v, want nil", err)
	}
	empty := ""
	if err := retryEnvFileCleanupWithError(&empty); err != nil {
		t.Fatalf("retryEnvFileCleanupWithError(empty) = %v, want nil", err)
	}
	dir := newCleanupEnvFile(t)
	target := dir
	if err := retryEnvFileCleanupWithError(&target); err != nil {
		t.Fatalf("retryEnvFileCleanupWithError: %v", err)
	}
	if target != "" || loadEnvCleanupState(dir) != nil {
		t.Fatalf("cleanup pointer = %q, state = %#v; want cleared", target, loadEnvCleanupState(dir))
	}
}

func TestRetryEnvFileCleanupWithErrorSchedulesBackgroundRetry(t *testing.T) {
	dir := newCleanupEnvFile(t)
	oldHook := envCleanupBeforeAttemptHook
	injected := errors.New("injected deferred cleanup failure")
	envCleanupBeforeAttemptHook = func(string) error { return injected }
	defer func() { envCleanupBeforeAttemptHook = oldHook }()
	target := dir
	err := retryEnvFileCleanupWithError(&target)
	if !errors.Is(err, injected) || target != dir {
		t.Fatalf("retryEnvFileCleanupWithError = (%v, %q), want injected failure and retained %q", err, target, dir)
	}
	waitForScheduledEnvCleanup(t, dir, true)
	if state := loadEnvCleanupState(dir); state != nil {
		t.Fatalf("scheduled retry left cleanup ownership: %#v", state)
	}
}
