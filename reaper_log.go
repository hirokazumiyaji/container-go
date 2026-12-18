package container

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// reaperLogEnv overrides the reaper diagnostic destination. An empty value
	// selects the private file under the per-user cache directory.
	reaperLogEnv      = "CONTAINERGO_REAPER_LOG"
	reaperLogFileName = "reaper.log"
	reaperLogFilePerm = 0o600
	// reaperLogMaxBytes bounds the diagnostic file. A report that would pass
	// the bound truncates the file first, discarding all earlier reports, so
	// only the newest report remains.
	reaperLogMaxBytes = 64 << 10

	// A report append holds an advisory file lock across its size check,
	// truncation, and write. The lock is held only for that short sequence.
	reaperLogLockTimeout = time.Second
	reaperLogLockRetry   = time.Millisecond
)

var reaperLogMu sync.Mutex

// reaperLogWriter appends reaper diagnostics to the private log file. Write
// failures are swallowed because diagnostics are best effort and the reaper
// must not write to stderr: a child wired to an inherited stderr pipe could
// keep that pipe open after the parent exits and block go test.
type reaperLogWriter struct{}

func (reaperLogWriter) Write(p []byte) (int, error) {
	_ = appendReaperLog(p)
	return len(p), nil
}

// reaperLogf writes one report line to the configured reaper log destination.
func reaperLogf(format string, args ...any) {
	_ = appendReaperLog([]byte(fmt.Sprintf(format, args...) + "\n"))
}

// reaperLogPath returns the configured destination or the default private
// <UserCacheDir>/containergo/reaper.log path.
func reaperLogPath() (string, error) {
	if override := os.Getenv(reaperLogEnv); override != "" {
		path, err := filepath.Abs(override)
		if err != nil {
			return "", fmt.Errorf("resolve reaper log path %q: %w", override, err)
		}
		return path, nil
	}
	return reaperDefaultLogPath()
}

// formatReaperLog prefixes every report line with a UTC timestamp and the PID
// of the writing process, so reports from different reaper children sharing
// the default log remain distinguishable.
func formatReaperLog(data []byte) []byte {
	prefix := fmt.Sprintf("%s pid=%d ", time.Now().UTC().Format(time.RFC3339Nano), os.Getpid())
	maxLine := reaperLogMaxBytes - len(prefix) - 1
	if maxLine < 0 {
		maxLine = 0
	}
	trimmed := strings.TrimSuffix(string(data), "\n")
	lines := strings.Split(trimmed, "\n")
	var b strings.Builder
	b.Grow(len(data) + len(lines)*(len(prefix)+1))
	for _, line := range lines {
		if len(line) > maxLine {
			line = line[:maxLine]
		}
		b.WriteString(prefix)
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// trimReaperLogRecord keeps the newest complete lines that fit within the
// bound. Every line is already shorter than the bound, so a report with many
// lines still ends at a line boundary.
func trimReaperLogRecord(record []byte) []byte {
	if len(record) <= reaperLogMaxBytes {
		return record
	}
	cut := len(record) - reaperLogMaxBytes
	if cut > 0 && record[cut-1] == '\n' {
		return record[cut:]
	}
	if index := bytes.IndexByte(record[cut:], '\n'); index >= 0 && cut+index+1 < len(record) {
		return record[cut+index+1:]
	}
	return record[len(record)-reaperLogMaxBytes:]
}

// appendReaperLog appends data as one bounded report. Opening and validating
// the file happens on every report so the destination is not created until
// there is something to record and a replaced path is revalidated. An advisory
// file lock serializes the size check, truncation, and write across processes.
func appendReaperLog(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	record := trimReaperLogRecord(formatReaperLog(data))
	path, err := reaperLogPath()
	if err != nil {
		return err
	}
	reaperLogMu.Lock()
	defer reaperLogMu.Unlock()
	f, err := openReaperLogFile(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	unlock, err := lockReaperLogFile(f)
	if err != nil {
		return err
	}
	defer unlock()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size()+int64(len(record)) > reaperLogMaxBytes {
		if err := f.Truncate(0); err != nil {
			return err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
	} else if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	_, err = f.Write(record)
	return err
}
