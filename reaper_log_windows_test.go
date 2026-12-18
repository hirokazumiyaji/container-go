//go:build windows

package container

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestReaperLogCreatesPrivateWindowsDestination(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom.log")
	t.Setenv(reaperLogEnv, path)
	if err := appendReaperLog([]byte("container-go: reaper budget expired with 1 entries remaining\n")); err != nil {
		t.Fatalf("appendReaperLog: %v", err)
	}
	if err := verifyWindowsPrivateFile(path); err != nil {
		t.Fatalf("new reaper log is not private: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := splitReaperLogLines(t, data)
	if len(lines) != 1 {
		t.Fatalf("reaper log lines = %q, want 1", lines)
	}
	if _, pid, message := parseReaperLogLine(t, lines[0]); pid != os.Getpid() || !strings.Contains(message, "reaper budget expired") {
		t.Fatalf("reaper log line = %q, want PID %d and the budget diagnostic", lines[0], os.Getpid())
	}
}

func TestReaperLogAppendsToExistingPrivateWindowsDestination(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.log")
	if err := createWindowsPrivateFile(path, []byte("first\n")); err != nil {
		t.Fatal(err)
	}
	t.Setenv(reaperLogEnv, path)
	if err := appendReaperLog([]byte("second\n")); err != nil {
		t.Fatalf("appendReaperLog: %v", err)
	}
	if err := verifyWindowsPrivateFile(path); err != nil {
		t.Fatalf("existing private reaper log was rejected: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "first\n") || !strings.Contains(string(data), "second") {
		t.Fatalf("reaper log = %q, want existing content followed by the new report", data)
	}
}

func TestReaperLogRejectsInsecureWindowsDestination(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reaper.log")
	if err := createWindowsPrivateFile(path, []byte("keep\n")); err != nil {
		t.Fatal(err)
	}
	f, err := openWindowsPrivateFileHandle(path, windows.GENERIC_READ|windows.WRITE_DAC|windows.READ_CONTROL)
	if err != nil {
		t.Fatal(err)
	}
	setProtectedTestDACL(t, f, "D:P(A;;FA;;;WD)")
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := verifyWindowsPrivateFile(path); err == nil {
		t.Fatal("test setup: permissive DACL was accepted as private")
	}
	t.Setenv(reaperLogEnv, path)
	if err := appendReaperLog([]byte("report\n")); err == nil {
		t.Fatal("appendReaperLog accepted an insecure Windows destination")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "keep\n" {
		t.Fatalf("insecure Windows reaper log was modified: %q", data)
	}
	if err := verifyWindowsPrivateFile(path); err == nil {
		t.Fatal("rejected Windows destination had its DACL rewritten")
	}
}
