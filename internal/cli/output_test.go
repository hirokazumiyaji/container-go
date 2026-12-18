package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

type cappedTestWriter struct {
	data      bytes.Buffer
	max       int
	truncated bool
}

func (w *cappedTestWriter) Write(p []byte) (int, error) {
	if room := w.max - w.data.Len(); room > 0 {
		keep := len(p)
		if keep > room {
			keep = room
		}
		_, _ = w.data.Write(p[:keep])
		if len(p) > keep {
			w.truncated = true
		}
	} else if len(p) > 0 {
		w.truncated = true
	}
	return len(p), nil
}

func (w *cappedTestWriter) Truncated() bool { return w.truncated }

type legacyOutputRunner struct {
	stdout []byte
	stderr []byte
	err    error
}

func (r *legacyOutputRunner) Run(context.Context, ...string) ([]byte, []byte, error) {
	return r.stdout, r.stderr, r.err
}

type failingTestWriter struct {
	err error
}

func (w *failingTestWriter) Write([]byte) (int, error) {
	return 0, w.err
}

type freshWriterError struct {
	cause error
}

func (e *freshWriterError) Error() string { return "fresh writer failure: " + e.cause.Error() }
func (e *freshWriterError) Unwrap() error { return e.cause }

type repeatedlyFailingTestWriter struct {
	cause error
}

func (w *repeatedlyFailingTestWriter) Write([]byte) (int, error) {
	return 0, &freshWriterError{cause: w.cause}
}

func TestRunToAdaptsLegacyRunner(t *testing.T) {
	t.Parallel()
	runner := &legacyOutputRunner{stdout: []byte("out-data"), stderr: []byte("err-data")}
	stdout := &cappedTestWriter{max: 3}
	stderr := &cappedTestWriter{max: 3}

	stats, err := RunTo(runner, context.Background(), stdout, stderr, "logs")
	if err != nil {
		t.Fatalf("RunTo: %v", err)
	}
	if stdout.data.String() != "out" || stderr.data.String() != "err" {
		t.Fatalf("retained output = %q/%q, want out/err", stdout.data.String(), stderr.data.String())
	}
	if stats.StdoutBytes != 8 || stats.StderrBytes != 8 || !stats.Truncated() {
		t.Fatalf("stats = %+v, want full byte counts and truncation", stats)
	}
}

func TestRunToLegacyPreservesTerminalAndWriterErrors(t *testing.T) {
	t.Parallel()
	sinkErr := errors.New("stdout sink failed")
	terminal := &CLIError{Args: []string{"exec"}, ExitCode: 7, Stderr: "command failed"}
	runner := &legacyOutputRunner{stdout: []byte("out"), stderr: []byte("err"), err: terminal}

	stats, err := RunTo(runner, context.Background(), &failingTestWriter{err: sinkErr}, &cappedTestWriter{}, "exec")
	if !errors.Is(err, sinkErr) {
		t.Fatalf("error = %v, want writer error", err)
	}
	var cliErr *CLIError
	if !errors.As(err, &cliErr) || cliErr.ExitCode != 7 {
		t.Fatalf("error = %v, want terminal CLI exit 7", err)
	}
	if stats.StdoutBytes != 3 || stats.StderrBytes != 3 {
		t.Fatalf("stats = %+v, want observed byte counts", stats)
	}
}

func TestExecRunnerRunToWritesLargeOutputDirectlyToBoundedSinks(t *testing.T) {
	r := &ExecRunner{Binary: writeStub(t, `head -c 4194304 /dev/zero; head -c 4194304 /dev/zero >&2`)}
	stdout := &cappedTestWriter{max: 8}
	stderr := &cappedTestWriter{max: 8}

	stats, err := r.RunTo(context.Background(), stdout, stderr, "logs", "id")
	if err != nil {
		t.Fatalf("RunTo: %v", err)
	}
	if stdout.data.Len() != 8 || stderr.data.Len() != 8 {
		t.Fatalf("retained stdout/stderr = %d/%d, want 8/8", stdout.data.Len(), stderr.data.Len())
	}
	if !stats.Truncated() || !stdout.truncated || !stderr.truncated {
		t.Fatalf("truncation not reported: stats=%+v stdout=%v stderr=%v", stats, stdout.truncated, stderr.truncated)
	}
	if stats.StdoutBytes != 4194304 || stats.StderrBytes != 4194304 {
		t.Fatalf("observed bytes = %d/%d, want 4194304/4194304", stats.StdoutBytes, stats.StderrBytes)
	}
}

func TestExecRunnerRunToPreservesWriterAndTerminalErrors(t *testing.T) {
	sinkErr := errors.New("sink rejected output")
	r := &ExecRunner{Binary: writeStub(t, `printf 'stdout data'; printf 'stderr terminal marker' >&2; exit 7`)}

	_, err := r.RunTo(context.Background(), &failingTestWriter{err: sinkErr}, io.Discard, "exec", "ctr")
	if !errors.Is(err, sinkErr) || !errors.Is(err, ErrOutputDelivery) {
		t.Fatalf("error = %v, want writer and output-delivery errors", err)
	}
	var cliErr *CLIError
	if !errors.As(err, &cliErr) || cliErr.ExitCode != 7 {
		t.Fatalf("error = %v, want terminal CLI exit 7", err)
	}
	if cliErr.Stderr != "stderr terminal marker" {
		t.Fatalf("CLIError.Stderr = %q, want stderr diagnostic", cliErr.Stderr)
	}
}

func TestExecRunnerRunToPreservesStderrWriterError(t *testing.T) {
	sinkErr := errors.New("stderr sink rejected output")
	r := &ExecRunner{Binary: writeStub(t, `printf 'stderr terminal marker' >&2; exit 7`)}

	_, err := r.RunTo(context.Background(), io.Discard, &failingTestWriter{err: sinkErr}, "exec")
	if !errors.Is(err, sinkErr) {
		t.Fatalf("error = %v, want stderr writer error", err)
	}
	var cliErr *CLIError
	if !errors.As(err, &cliErr) || cliErr.ExitCode != 7 {
		t.Fatalf("error = %v, want terminal CLI exit 7", err)
	}
	if cliErr.Stderr != "stderr terminal marker" {
		t.Fatalf("CLIError.Stderr = %q, want independent diagnostic", cliErr.Stderr)
	}
}

func TestExecRunnerRunToReportsWriterErrorAfterSuccess(t *testing.T) {
	sinkErr := errors.New("sink rejected successful output")
	r := &ExecRunner{Binary: writeStub(t, `printf output`)}

	_, err := r.RunTo(context.Background(), &failingTestWriter{err: sinkErr}, io.Discard, "exec")
	if !errors.Is(err, sinkErr) {
		t.Fatalf("error = %v, want writer error", err)
	}
	var cliErr *CLIError
	if errors.As(err, &cliErr) {
		t.Fatalf("successful command was reported as CLI exit: %v", cliErr)
	}
}

func TestCountingWriterRetainsOneRepeatedWriterError(t *testing.T) {
	t.Parallel()
	cause := errors.New("sink is closed")
	writer := &countingWriter{dst: &repeatedlyFailingTestWriter{cause: cause}}
	for range 4096 {
		n, err := writer.Write([]byte("output"))
		if n != len("output") || err != nil {
			t.Fatalf("Write = %d/%v, want %d/nil", n, err, len("output"))
		}
	}

	_, err := writer.snapshot()
	if !errors.Is(err, cause) {
		t.Fatalf("error = %v, want writer cause", err)
	}
	if count := strings.Count(err.Error(), "fresh writer failure"); count != 1 {
		t.Fatalf("repeated writer failures in error = %d, want one representative", count)
	}
}

func TestExecRunnerRunToKeepsFailureDiagnosticBounded(t *testing.T) {
	r := &ExecRunner{Binary: writeStub(t, `printf 'FIRST_DIAGNOSTIC_MARKER\n'; head -c 131072 /dev/zero >&2; printf '\nLAST_DIAGNOSTIC_MARKER\n' >&2; exit 7`)}

	_, err := r.RunTo(context.Background(), io.Discard, io.Discard, "exec")
	var cliErr *CLIError
	if !errors.As(err, &cliErr) {
		t.Fatalf("error = %v, want *CLIError", err)
	}
	if cliErr.ExitCode != 7 {
		t.Errorf("ExitCode = %d, want 7", cliErr.ExitCode)
	}
	if len(cliErr.Stderr) > maxStderrContext {
		t.Errorf("len(CLIError.Stderr) = %d, want <= %d", len(cliErr.Stderr), maxStderrContext)
	}
	if !strings.Contains(cliErr.Stderr, "LAST_DIAGNOSTIC_MARKER") {
		t.Errorf("CLIError.Stderr does not retain the terminal diagnostic")
	}
	if strings.Contains(cliErr.Stderr, "FIRST_DIAGNOSTIC_MARKER") {
		t.Errorf("CLIError.Stderr retained the discarded prefix")
	}
}

type countingTestWriter struct {
	calls int
}

func (w *countingTestWriter) Write([]byte) (int, error) {
	w.calls++
	return 0, errors.New("sink failed")
}

func TestCountingWriterStopsWritingAfterSinkError(t *testing.T) {
	t.Parallel()
	dst := &countingTestWriter{}
	writer := &countingWriter{dst: dst}
	for range 3 {
		n, err := writer.Write([]byte("output"))
		if n != len("output") || err != nil {
			t.Fatalf("Write = %d/%v, want %d/nil", n, err, len("output"))
		}
	}

	if dst.calls != 1 {
		t.Fatalf("sink Write calls = %d, want 1 after the first failure", dst.calls)
	}
	count, err := writer.snapshot()
	if count != int64(3*len("output")) {
		t.Fatalf("counted bytes = %d, want %d", count, 3*len("output"))
	}
	if err == nil {
		t.Fatal("snapshot error = nil, want first sink error")
	}
}

type cancelAfterStderrLimit struct {
	cancel context.CancelFunc
	bytes  int
}

func (w *cancelAfterStderrLimit) Write(p []byte) (int, error) {
	w.bytes += len(p)
	if w.bytes > maxStderr {
		w.cancel()
	}
	return len(p), nil
}

func TestExecRunnerRunToCancellationOmitsTruncatedRawStderr(t *testing.T) {
	r := &ExecRunner{Binary: writeStub(t, `printf 'password=' >&2; head -c 131072 /dev/zero | tr '\000' S >&2; exec sleep 10`)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stderr := &cancelAfterStderrLimit{cancel: cancel}
	stats, err := r.RunTo(ctx, io.Discard, stderr, "exec", "target")
	if stats.StderrBytes <= maxStderr {
		t.Fatalf("stderr bytes = %d, want truncated capture", stats.StderrBytes)
	}
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), strings.Repeat("S", 32)) {
		t.Fatalf("unsafe cancellation diagnostic: %.200v", err)
	}
}
