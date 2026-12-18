package container

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const testReaperLogHelperEnv = "CONTAINERGO_TEST_REAPER_LOG_HELPER"

func parseReaperLogLine(t *testing.T, line string) (time.Time, int, string) {
	t.Helper()
	stamp, rest, ok := strings.Cut(line, " pid=")
	if !ok {
		t.Fatalf("reaper log line lacks PID prefix: %q", line)
	}
	ts, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		t.Fatalf("reaper log timestamp %q: %v", stamp, err)
	}
	pidText, message, ok := strings.Cut(rest, " ")
	if !ok {
		t.Fatalf("reaper log line lacks a message: %q", line)
	}
	pid, err := strconv.Atoi(pidText)
	if err != nil || pid <= 0 {
		t.Fatalf("reaper log PID %q: %v", pidText, err)
	}
	return ts, pid, message
}

func splitReaperLogLines(t *testing.T, data []byte) []string {
	t.Helper()
	if len(data) == 0 {
		return nil
	}
	if data[len(data)-1] != '\n' {
		t.Fatalf("reaper log does not end with a newline: %q", data)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func TestReaperLogLinesIncludeTimestampAndPID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reaper.log")
	t.Setenv(reaperLogEnv, path)
	first := "container-go: reaper budget expired with 1 entries remaining"
	second := "container-go: reaper lock failed; skipping one entry"
	before := time.Now().Add(-time.Second)
	if _, err := (reaperLogWriter{}).Write([]byte(first + "\n")); err != nil {
		t.Fatalf("write report: %v", err)
	}
	if err := appendReaperLog([]byte(second + "\n")); err != nil {
		t.Fatalf("append report: %v", err)
	}
	after := time.Now().Add(time.Second)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := splitReaperLogLines(t, data)
	if len(lines) != 2 {
		t.Fatalf("reaper log lines = %q, want 2", lines)
	}
	for i, want := range []string{first, second} {
		ts, pid, message := parseReaperLogLine(t, lines[i])
		if pid != os.Getpid() {
			t.Fatalf("line %d PID = %d, want %d", i, pid, os.Getpid())
		}
		if ts.Before(before) || ts.After(after) {
			t.Fatalf("line %d timestamp = %v, want within [%v, %v]", i, ts, before, after)
		}
		if message != want {
			t.Fatalf("line %d message = %q, want %q", i, message, want)
		}
	}
}

func TestReaperEnvVarsUseContainergoPrefix(t *testing.T) {
	// Unprefixed variables must not change the reap budget or worker limit.
	t.Setenv("REAPER_BUDGET_SECONDS", "7")
	t.Setenv("REAPER_PARALLEL", "5")
	t.Setenv(reaperBudgetEnv, "")
	t.Setenv(reaperParallelEnv, "")
	if got := reaperBudgetDuration(); got != 120*time.Second {
		t.Fatalf("budget with unprefixed variable = %v, want the 120s default", got)
	}
	if got := reaperParallelLimit(); got != 4 {
		t.Fatalf("parallel with unprefixed variable = %d, want the 4 default", got)
	}

	t.Setenv(reaperBudgetEnv, "7")
	t.Setenv(reaperParallelEnv, "5")
	if got := reaperBudgetDuration(); got != 7*time.Second {
		t.Fatalf("budget with %s = %v, want 7s", reaperBudgetEnv, got)
	}
	if got := reaperParallelLimit(); got != 5 {
		t.Fatalf("parallel with %s = %d, want 5", reaperParallelEnv, got)
	}

	t.Setenv(reaperParallelEnv, "0")
	if got := reaperParallelLimit(); got != 4 {
		t.Fatalf("parallel with non-positive value = %d, want the 4 default", got)
	}
}

func TestReaperLogDestinationIsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reaper.log")
	t.Setenv(reaperLogEnv, path)

	first := "container-go: reaper budget expired with 1 entries remaining\n"
	if _, err := (reaperLogWriter{}).Write([]byte(first)); err != nil {
		t.Fatalf("write report: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(data), first) {
		t.Fatalf("reaper log = %q, want it to end with %q", data, first)
	}

	// A report that would pass the cap discards the old file and retains the
	// newest report.
	filler := strings.Repeat("x", 1024) + "\n"
	for i := 0; i < (reaperLogMaxBytes/len(filler))+2; i++ {
		_, _ = (reaperLogWriter{}).Write([]byte(filler))
	}
	last := "container-go: reaper lock failed; skipping one entry\n"
	_, _ = (reaperLogWriter{}).Write([]byte(last))

	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read bounded reaper log: %v", err)
	}
	if len(data) > reaperLogMaxBytes {
		t.Fatalf("reaper log size = %d, want at most %d", len(data), reaperLogMaxBytes)
	}
	if !strings.HasSuffix(string(data), last) {
		t.Fatalf("reaper log does not end with the newest report: %q", data)
	}
}

func TestReaperLogOversizedReportIsBoundedAndPrefixed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reaper.log")
	t.Setenv(reaperLogEnv, path)
	huge := []byte(strings.Repeat("y", reaperLogMaxBytes*2))
	if _, err := (reaperLogWriter{}).Write(huge); err != nil {
		t.Fatalf("write report: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > reaperLogMaxBytes {
		t.Fatalf("reaper log size = %d, want at most %d", len(data), reaperLogMaxBytes)
	}
	lines := splitReaperLogLines(t, data)
	if len(lines) != 1 {
		t.Fatalf("reaper log lines = %d, want 1", len(lines))
	}
	if _, _, message := parseReaperLogLine(t, lines[0]); message == "" {
		t.Fatal("oversized report lost its message")
	}
}

func TestReaperLogMultiLineReportKeepsNewestCompleteLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reaper.log")
	t.Setenv(reaperLogEnv, path)
	report := []byte(strings.Repeat("a", reaperLogMaxBytes) + "\n" + strings.Repeat("b", reaperLogMaxBytes) + "\n")
	if _, err := (reaperLogWriter{}).Write(report); err != nil {
		t.Fatalf("write report: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > reaperLogMaxBytes {
		t.Fatalf("reaper log size = %d, want at most %d", len(data), reaperLogMaxBytes)
	}
	lines := splitReaperLogLines(t, data)
	if len(lines) != 1 {
		t.Fatalf("reaper log lines = %d, want only the newest complete line", len(lines))
	}
	if _, _, message := parseReaperLogLine(t, lines[0]); !strings.HasPrefix(message, "bbb") {
		t.Fatalf("reaper log message starts with %q, want the newest line", message[:min(len(message), 8)])
	}
}

func TestReaperGiveUpNoticeIsLoggedAndMirroredToLogFile(t *testing.T) {
	r := newReaper("reaper-binary-test", "delete")
	r.spawnCommand = func() (*exec.Cmd, error) {
		return nil, errors.New("spawn failed")
	}
	logPath := filepath.Join(t.TempDir(), "reaper.log")
	t.Setenv(reaperLogEnv, logPath)
	var buf bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(orig)

	_ = r.register("id1", "")

	if got := strings.Count(buf.String(), "reaper giving up temporarily"); got != 1 {
		t.Fatalf("standard log give-up count = %d, want 1; output: %s", got, buf.String())
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read reaper log: %v", err)
	}
	lines := splitReaperLogLines(t, data)
	if len(lines) != 1 {
		t.Fatalf("reaper log lines = %q, want the give-up notice", lines)
	}
	_, pid, message := parseReaperLogLine(t, lines[0])
	if pid != os.Getpid() {
		t.Fatalf("give-up notice PID = %d, want %d", pid, os.Getpid())
	}
	if !strings.Contains(message, "reaper giving up temporarily") {
		t.Fatalf("reaper log message = %q, want the give-up notice", message)
	}
}

func TestReaperGiveUpNoticeSurvivesUnusableLogFile(t *testing.T) {
	r := newReaper("reaper-binary-test", "delete")
	r.spawnCommand = func() (*exec.Cmd, error) {
		return nil, errors.New("spawn failed")
	}
	logPath := filepath.Join(t.TempDir(), "reaper.log")
	if err := os.WriteFile(logPath, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(reaperLogEnv, logPath)
	var buf bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(orig)

	_ = r.register("id1", "")

	if got := strings.Count(buf.String(), "reaper giving up temporarily"); got != 1 {
		t.Fatalf("standard log give-up count = %d, want 1; output: %s", got, buf.String())
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "keep\n" {
		t.Fatalf("unusable reaper log was modified: %q", data)
	}
}

// TestReaperLogHelperProcess is the child entry point for the multi-process
// contention test below; it is a no-op when run by the normal suite.
func TestReaperLogHelperProcess(t *testing.T) {
	t.Parallel()
	id := os.Getenv(testReaperLogHelperEnv)
	if id == "" {
		t.Skip("helper process")
	}
	payload := strings.Repeat("x", 512)
	for i := 0; i < 64; i++ {
		line := fmt.Sprintf("helper %s report %d %s\n", id, i, payload)
		if err := appendReaperLog([]byte(line)); err != nil {
			t.Fatalf("append report %d: %v", i, err)
		}
	}
}

func TestReaperLogConcurrentProcessesStayBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns helper processes")
	}
	path := filepath.Join(t.TempDir(), "reaper.log")
	t.Setenv(reaperLogEnv, path)
	const helpers = 4
	var wg sync.WaitGroup
	errs := make(chan error, helpers)
	for i := 0; i < helpers; i++ {
		cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestReaperLogHelperProcess$")
		cmd.Env = append(os.Environ(),
			reaperLogEnv+"="+path,
			testReaperLogHelperEnv+"="+strconv.Itoa(i),
		)
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		wg.Add(1)
		go func(cmd *exec.Cmd) {
			defer wg.Done()
			if err := cmd.Run(); err != nil {
				errs <- err
			}
		}(cmd)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("reaper log helper: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > reaperLogMaxBytes {
		t.Fatalf("reaper log size = %d, want at most %d", len(data), reaperLogMaxBytes)
	}
	lines := splitReaperLogLines(t, data)
	if len(lines) == 0 {
		t.Fatal("concurrent writers left an empty reaper log")
	}
	for _, line := range lines {
		_, _, message := parseReaperLogLine(t, line)
		if !strings.HasPrefix(message, "helper ") || !strings.Contains(message, " report ") {
			t.Fatalf("corrupt line after concurrent writes: %q", line)
		}
	}
}

// TestReaperSelfExecReportsToLog pins the production wiring: the self-executed
// reaper writes its diagnostic to the configured log file, not to stderr.
func TestReaperSelfExecReportsToLog(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "reaper.log")
	t.Setenv(reaperLogEnv, logPath)
	// An empty backend binary makes the child reject its configuration without
	// reading stdin or starting a backend.
	cmd := exec.CommandContext(context.Background(), exe,
		reaperInternalCommand, "", "rm", creationLabel, "5", "1")
	cmd.Env = append(os.Environ(), reaperInternalEnv+"=1")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err = cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("reaper child error = %v, want exit status 2", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("reaper child wrote to stderr: %q", stderr.String())
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read reaper log: %v", err)
	}
	if !strings.Contains(string(data), "invalid configuration") {
		t.Fatalf("reaper log = %q, want the configuration diagnostic", data)
	}
}
