//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package container

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestReaperLogDefaultPathIsPrivate(t *testing.T) {
	cache, _ := isolateUserCacheBase(t, true)
	t.Setenv(reaperLogEnv, "")

	path, err := reaperLogPath()
	if err != nil {
		t.Fatalf("reaperLogPath: %v", err)
	}
	want := filepath.Join(cache, "containergo", "reaper.log")
	if path != want {
		t.Fatalf("reaper log path = %q, want %q", path, want)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reaper log exists before the first report: %v", err)
	}

	report := "container-go: reaper budget expired with 2 entries remaining\n"
	if _, err := (reaperLogWriter{}).Write([]byte(report)); err != nil {
		t.Fatalf("write report: %v", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat reaper log: %v", err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("reaper log is not a regular file: %v", info.Mode())
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("reaper log permissions = %04o, want 0600", info.Mode().Perm())
	}
	if err := checkLockOwner(info, "reaper log"); err != nil {
		t.Fatal(err)
	}
	assertPrivateDir(t, filepath.Dir(path))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(data), report) {
		t.Fatalf("reaper log = %q, want it to end with %q", data, report)
	}
	lines := splitReaperLogLines(t, data)
	if len(lines) != 1 {
		t.Fatalf("reaper log lines = %q, want 1", lines)
	}
	if _, pid, message := parseReaperLogLine(t, lines[0]); pid != os.Getpid() || message != strings.TrimSuffix(report, "\n") {
		t.Fatalf("reaper log line = %q, want PID %d and %q", lines[0], os.Getpid(), strings.TrimSuffix(report, "\n"))
	}
}

func TestReaperLogOverrideDestinationIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom.log")
	t.Setenv(reaperLogEnv, path)
	if _, err := (reaperLogWriter{}).Write([]byte("report\n")); err != nil {
		t.Fatalf("write report: %v", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("override reaper log permissions = %04o, want 0600", info.Mode().Perm())
	}
}

func TestReaperLogRejectsInsecureDestination(t *testing.T) {
	t.Run("mode", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "reaper.log")
		if err := os.WriteFile(path, []byte("keep\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv(reaperLogEnv, path)
		if err := appendReaperLog([]byte("report\n")); err == nil {
			t.Fatal("appendReaperLog accepted a 0644 log file")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "keep\n" {
			t.Fatalf("insecure log was modified: %q", data)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.log")
		if err := os.WriteFile(target, []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "reaper.log")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		t.Setenv(reaperLogEnv, link)
		if err := appendReaperLog([]byte("report\n")); err == nil {
			t.Fatal("appendReaperLog followed a symlink destination")
		}
		data, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "keep\n" {
			t.Fatalf("symlink target was modified: %q", data)
		}
	})
}

func TestReaperLogAppendWaitsForFileLock(t *testing.T) {
	if runtime.GOOS == "aix" {
		t.Skip("AIX record locks are per process")
	}
	path := filepath.Join(t.TempDir(), "reaper.log")
	t.Setenv(reaperLogEnv, path)
	if err := appendReaperLog([]byte("first report\n")); err != nil {
		t.Fatalf("initial append: %v", err)
	}
	f, err := openReaperLogFile(path)
	if err != nil {
		t.Fatalf("open reaper log: %v", err)
	}
	defer func() { _ = f.Close() }()
	if err := flockFile(int(f.Fd()), lockExclusiveNonBlocking); err != nil {
		t.Fatalf("lock reaper log: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- appendReaperLog([]byte("second report\n"))
	}()
	select {
	case err := <-done:
		t.Fatalf("append completed while the log file was locked: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := flockFile(int(f.Fd()), lockUnlock); err != nil {
		t.Fatalf("unlock reaper log: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("append after unlock: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("append did not complete after the log lock was released")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "second report") {
		t.Fatalf("reaper log = %q, want the unlocked report", data)
	}
}
