package container

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

// publicCapabilityRunner implements Runner, WriterRunner, and StdinRunner
// through the public root aliases. The test exercises the same contract an
// external runner implements.
type publicCapabilityRunner struct {
	*fakeRunner
	stdin             []byte
	runToCalls        int
	runWithStdinCalls int
	execArgs          []string
}

func (r *publicCapabilityRunner) RunTo(_ context.Context, stdout, _ io.Writer, args ...string) (RunnerOutputStats, error) {
	r.runToCalls++
	r.execArgs = append([]string(nil), args...)
	data := []byte("streamed output\n")
	n, err := stdout.Write(data)
	return RunnerOutputStats{StdoutBytes: int64(n)}, err
}

func (r *publicCapabilityRunner) RunWithStdin(_ context.Context, stdin io.Reader, stdout, _ io.Writer, args ...string) (RunnerOutputStats, error) {
	data, readErr := io.ReadAll(stdin)
	r.runWithStdinCalls++
	r.stdin = data
	r.execArgs = append([]string(nil), args...)
	out := append([]byte("echo:"), data...)
	n, writeErr := stdout.Write(out)
	return RunnerOutputStats{StdoutBytes: int64(n)}, errors.Join(readErr, writeErr)
}

func TestCustomRunnerStreamsExecTo(t *testing.T) {
	f := &publicCapabilityRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, f)

	var out bytes.Buffer
	code, stats, err := ctr.ExecTo(context.Background(), []string{"echo", "hi"}, &out)
	if err != nil {
		t.Fatalf("ExecTo: %v", err)
	}
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if got, want := out.String(), "streamed output\n"; got != want {
		t.Fatalf("streamed output = %q, want %q", got, want)
	}
	if got, want := stats.Bytes, int64(len("streamed output\n")); got != want {
		t.Fatalf("stats.Bytes = %d, want %d", got, want)
	}
	if f.runToCalls != 1 {
		t.Fatalf("RunTo calls = %d, want 1", f.runToCalls)
	}
	if call := f.callWith("exec"); call != nil {
		t.Fatalf("ExecTo fell back to Run: %v", call)
	}
}

func TestCustomRunnerStreamsExecToWithLimit(t *testing.T) {
	f := &publicCapabilityRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, f)

	var out bytes.Buffer
	_, stats, err := ctr.ExecTo(context.Background(), []string{"echo", "hi"}, &out, WithExecMaxBytes(4))
	if err != nil {
		t.Fatalf("ExecTo: %v", err)
	}
	if got, want := out.String(), "stre"; got != want {
		t.Fatalf("streamed output = %q, want %q", got, want)
	}
	if got, want := stats.Bytes, int64(len("streamed output\n")); got != want {
		t.Fatalf("stats.Bytes = %d, want %d", got, want)
	}
	if !stats.Truncated {
		t.Fatal("stats.Truncated = false, want true")
	}
}

func TestCustomRunnerSuppliesExecStdin(t *testing.T) {
	f := &publicCapabilityRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, f)

	code, out, err := ctr.Exec(context.Background(), []string{"cat"}, WithExecStdin(strings.NewReader("payload")))
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	data, err := io.ReadAll(out)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if got, want := string(data), "echo:payload"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
	if got, want := string(f.stdin), "payload"; got != want {
		t.Fatalf("stdin = %q, want %q", got, want)
	}
	if f.runWithStdinCalls != 1 {
		t.Fatalf("RunWithStdin calls = %d, want 1", f.runWithStdinCalls)
	}
	if call := f.callWith("exec"); call != nil {
		t.Fatalf("Exec with stdin fell back to Run: %v", call)
	}
}

func TestCustomRunnerStreamsExecToWithStdin(t *testing.T) {
	f := &publicCapabilityRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, f)

	var out bytes.Buffer
	code, stats, err := ctr.ExecTo(context.Background(), []string{"cat"}, &out,
		WithExecStdin(strings.NewReader("stream")), WithExecMaxBytes(5))
	if err != nil {
		t.Fatalf("ExecTo: %v", err)
	}
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if got, want := out.String(), "echo:"; got != want {
		t.Fatalf("streamed output = %q, want %q", got, want)
	}
	if got, want := stats.Bytes, int64(len("echo:stream")); got != want {
		t.Fatalf("stats.Bytes = %d, want %d", got, want)
	}
	if !stats.Truncated {
		t.Fatal("stats.Truncated = false, want true")
	}
	if f.runWithStdinCalls != 1 {
		t.Fatalf("RunWithStdin calls = %d, want 1", f.runWithStdinCalls)
	}
}

// lossyStdinRunner consumes stdin like a custom StdinRunner that returns only
// the command's terminal error and discards the reader's error.
type lossyStdinRunner struct {
	*fakeRunner
	exitErr error
}

func (r *lossyStdinRunner) RunWithStdin(_ context.Context, stdin io.Reader, stdout, _ io.Writer, _ ...string) (RunnerOutputStats, error) {
	data, _ := io.ReadAll(stdin)
	n, _ := stdout.Write(data)
	return RunnerOutputStats{StdoutBytes: int64(n)}, r.exitErr
}

type failingStdinReader struct {
	data []byte
	err  error
}

func (r *failingStdinReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

func TestCustomStdinRunnerReaderErrorSurvivesNonZeroExit(t *testing.T) {
	readErr := errors.New("stdin source failed")
	cliErr := &cli.CLIError{Binary: "container", Args: []string{"exec", "myctr", "cat"}, ExitCode: 7, Stderr: "command failed"}
	f := &lossyStdinRunner{fakeRunner: newTestRunner(), exitErr: cliErr}
	ctr := runTestContainer(t, f)

	code, out, err := ctr.Exec(context.Background(), []string{"cat"},
		WithExecStdin(&failingStdinReader{data: []byte("partial"), err: readErr}))
	if code != 7 {
		t.Fatalf("exit code = %d, want 7", code)
	}
	if !errors.Is(err, readErr) {
		t.Fatalf("error = %v, want the reader failure alongside the command exit", err)
	}
	data, readOutErr := io.ReadAll(out)
	if readOutErr != nil {
		t.Fatalf("read output: %v", readOutErr)
	}
	if got, want := string(data), "partial"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestCustomStdinRunnerReaderErrorSurvivesNonZeroExitWhileStreaming(t *testing.T) {
	readErr := errors.New("stdin source failed")
	cliErr := &cli.CLIError{Binary: "container", Args: []string{"exec", "myctr", "cat"}, ExitCode: 7, Stderr: "command failed"}
	f := &lossyStdinRunner{fakeRunner: newTestRunner(), exitErr: cliErr}
	ctr := runTestContainer(t, f)

	var out bytes.Buffer
	code, stats, err := ctr.ExecTo(context.Background(), []string{"cat"}, &out,
		WithExecStdin(&failingStdinReader{data: []byte("partial"), err: readErr}))
	if code != 7 {
		t.Fatalf("exit code = %d, want 7", code)
	}
	if !errors.Is(err, readErr) {
		t.Fatalf("error = %v, want the reader failure alongside the command exit", err)
	}
	if got, want := out.String(), "partial"; got != want {
		t.Fatalf("streamed output = %q, want %q", got, want)
	}
	if got, want := stats.Bytes, int64(len("partial")); got != want {
		t.Fatalf("stats.Bytes = %d, want %d", got, want)
	}
}

func TestCustomStdinRunnerReaderErrorSurvivesSuccess(t *testing.T) {
	readErr := errors.New("stdin source failed")
	f := &lossyStdinRunner{fakeRunner: newTestRunner()}
	ctr := runTestContainer(t, f)

	code, _, err := ctr.Exec(context.Background(), []string{"cat"},
		WithExecStdin(&failingStdinReader{data: []byte("partial"), err: readErr}))
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !errors.Is(err, readErr) {
		t.Fatalf("error = %v, want the reader failure despite a successful command", err)
	}
}

type closableStdinSource struct {
	reader *strings.Reader
	closed bool
}

func (r *closableStdinSource) Read(p []byte) (int, error) { return r.reader.Read(p) }

func (r *closableStdinSource) Close() error {
	r.closed = true
	return nil
}

type closabilityRecordingRunner struct {
	*fakeRunner
	sawCloser bool
}

func (r *closabilityRecordingRunner) RunWithStdin(_ context.Context, stdin io.Reader, stdout, _ io.Writer, _ ...string) (RunnerOutputStats, error) {
	closer, ok := stdin.(io.Closer)
	r.sawCloser = ok
	if ok {
		if err := closer.Close(); err != nil {
			return RunnerOutputStats{}, err
		}
	}
	n, err := stdout.Write([]byte("ok"))
	return RunnerOutputStats{StdoutBytes: int64(n)}, err
}

func TestCustomStdinRunnerPreservesReaderClosability(t *testing.T) {
	t.Run("closable", func(t *testing.T) {
		source := &closableStdinSource{reader: strings.NewReader("payload")}
		f := &closabilityRecordingRunner{fakeRunner: newTestRunner()}
		ctr := runTestContainer(t, f)
		if _, _, err := ctr.Exec(context.Background(), []string{"cat"}, WithExecStdin(source)); err != nil {
			t.Fatalf("Exec: %v", err)
		}
		if !f.sawCloser {
			t.Fatal("runner did not receive an io.Closer for a closable reader")
		}
		if !source.closed {
			t.Fatal("closing the reader passed to the runner did not close the source")
		}
	})
	t.Run("non-closable", func(t *testing.T) {
		f := &closabilityRecordingRunner{fakeRunner: newTestRunner()}
		ctr := runTestContainer(t, f)
		if _, _, err := ctr.Exec(context.Background(), []string{"cat"}, WithExecStdin(strings.NewReader("payload"))); err != nil {
			t.Fatalf("Exec: %v", err)
		}
		if f.sawCloser {
			t.Fatal("runner received an io.Closer for a non-closable reader")
		}
	})
}
