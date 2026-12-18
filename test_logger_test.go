package container

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type blockingTestLogStream struct {
	closeOnce sync.Once
	closed    chan struct{}
}

func newBlockingTestLogStream() *blockingTestLogStream {
	return &blockingTestLogStream{closed: make(chan struct{})}
}

func (s *blockingTestLogStream) Read([]byte) (int, error) {
	<-s.closed
	return 0, io.EOF
}

func (s *blockingTestLogStream) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

// recordingTestLogTB embeds a real testing.TB so it satisfies the interface,
// and captures Logf output instead of writing it to the test log.
type recordingTestLogTB struct {
	testing.TB
	mu    sync.Mutex
	lines []string
}

func (r *recordingTestLogTB) Logf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
}

func TestForwardTestLogsSanitizesControlCharacters(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f)
	recorder := &recordingTestLogTB{TB: t}
	forwardTestLogs(recorder, ctr, ctr.testLogRedactor(), strings.NewReader("ready\x1b[31m\r\nnext\rline\n"))
	joined := strings.Join(recorder.lines, "\n")
	if strings.Contains(joined, "\x1b") || strings.Contains(joined, "\r") {
		t.Fatalf("forwarded logs = %q, contain terminal controls", joined)
	}
	// A bare CR is a line break for a test logger, so the escape that must
	// survive is the ANSI one; the CR itself never reaches the output as a
	// raw byte, and it must not appear as literal text either.
	for _, want := range []string{"ready", `\x1b`, "next", "line"} {
		if !strings.Contains(joined, want) {
			t.Errorf("forwarded logs = %q, missing %q", joined, want)
		}
	}
}

func TestWithTestLoggerClosesStreamWhenTestEnds(t *testing.T) {
	stream := newBlockingTestLogStream()
	f := &singleStreamRunner{fakeRunner: newTestRunner(), stream: stream}
	t.Run("inner", func(t *testing.T) {
		ctr := runTestContainer(t, f, WithTestLogger(t))
		if ctr == nil {
			t.Fatal("Run returned no container")
		}
	})
	select {
	case <-stream.closed:
	default:
		t.Fatal("test logger did not close its log stream at test end")
	}
}

func TestWithTestLoggerFollowsContainerLogs(t *testing.T) {
	f := &streamRunner{fakeRunner: newTestRunner(), streamData: "ready\n"}
	t.Run("inner", func(t *testing.T) {
		runTestContainer(t, f, WithTestLogger(t))
	})
	if !slices.Equal(f.streamArgs, []string{"logs", "--follow", "myctr"}) {
		t.Errorf("stream args = %v, want logs --follow myctr", f.streamArgs)
	}
}

func TestWithTestLoggerWithoutStreamingRunnerDoesNotFailRun(t *testing.T) {
	f := newTestRunner()
	t.Run("inner", func(t *testing.T) {
		ctr := runTestContainer(t, f, WithTestLogger(t))
		if ctr == nil {
			t.Fatal("Run returned no container")
		}
	})
}

func TestWithTestLoggerRejectsNil(t *testing.T) {
	runner := newCountingRunner(newTestRunner())
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(runner), withEngine(appleEngine{}),
		WithTestLogger(nil))
	if !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("error = %v, want ErrInvalidOption", err)
	}
	if !strings.Contains(err.Error(), "testing.TB must not be nil") {
		t.Fatalf("error = %v, want nil testing.TB validation", err)
	}
	if got := runner.count(); got != 0 {
		t.Fatalf("backend CLI calls = %d, want 0", got)
	}
}

func TestReadTestLogLine(t *testing.T) {
	t.Parallel()
	reader := bufio.NewReader(strings.NewReader("first\nsecond"))
	line, truncated, err := readTestLogLine(reader)
	if line != "first" || truncated || err != nil {
		t.Fatalf("first line = (%q, %v, %v), want (first, false, nil)", line, truncated, err)
	}
	line, truncated, err = readTestLogLine(reader)
	if line != "second" || truncated || !errors.Is(err, io.EOF) {
		t.Fatalf("partial final line = (%q, %v, %v), want (second, false, EOF)", line, truncated, err)
	}
}

func TestReadTestLogLineBoundsLongLines(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", maxTestLogLine+32) + "\nnext\n"
	reader := bufio.NewReader(strings.NewReader(long))
	line, truncated, err := readTestLogLine(reader)
	if err != nil {
		t.Fatalf("long line error = %v", err)
	}
	if !truncated || len(line) != maxTestLogLine {
		t.Fatalf("long line = (%d bytes, truncated=%v), want (%d, true)", len(line), truncated, maxTestLogLine)
	}
	line, truncated, err = readTestLogLine(reader)
	if line != "next" || truncated || err != nil {
		t.Fatalf("line after long line = (%q, %v, %v), want (next, false, nil)", line, truncated, err)
	}
}

func TestTestLoggerResumesReusedAttachAtAttachTime(t *testing.T) {
	t.Parallel()
	f := &streamRunner{fakeRunner: newTestRunner(), streamData: "line\n"}
	c := &Container{
		id:      "myctr",
		runner:  f,
		eng:     dockerEngine{},
		sync:    &lockPack{uid: dockerFixtureID},
		reused:  true,
		created: false,
	}
	t.Run("inner", func(t *testing.T) {
		startTestLogger(&config{testLogger: t}, c)
	})
	index := slices.Index(f.streamArgs, "--since")
	if index < 0 || index+1 >= len(f.streamArgs) {
		t.Fatalf("reuse attach stream args = %v, want --since resume", f.streamArgs)
	}
	since, err := time.Parse(time.RFC3339Nano, f.streamArgs[index+1])
	if err != nil {
		t.Fatalf("parse --since %q: %v", f.streamArgs[index+1], err)
	}
	if !since.Before(time.Now()) {
		t.Errorf("--since = %v, want a time in the past", since)
	}
	if time.Since(since) < 500*time.Millisecond {
		t.Errorf("--since = %v, want a small clock-skew margin before attach time", since)
	}
}

func TestTestLoggerKeepsHistoryForCreatedHandle(t *testing.T) {
	t.Parallel()
	f := &streamRunner{fakeRunner: newTestRunner(), streamData: "line\n"}
	c := &Container{
		id:      "myctr",
		runner:  f,
		eng:     dockerEngine{},
		sync:    &lockPack{uid: dockerFixtureID},
		reused:  true,
		created: true,
	}
	t.Run("inner", func(t *testing.T) {
		startTestLogger(&config{testLogger: t}, c)
	})
	if slices.Contains(f.streamArgs, "--since") {
		t.Errorf("created handle stream args = %v, want history replay", f.streamArgs)
	}
}

func TestWithTestLoggerRejectsTypedNilTB(t *testing.T) {
	t.Parallel()
	var typedNil *testing.T
	var tb testing.TB = typedNil
	err := WithTestLogger(tb)(newConfig())
	assertPublicValidationError(t, err, "WithTestLogger", "WithTestLogger", nil,
		"testing.TB must not be nil")
}

func TestWithTestLogOnFailureRejectsTypedNilTB(t *testing.T) {
	t.Parallel()
	var typedNil *testing.T
	var tb testing.TB = typedNil
	err := WithTestLogOnFailure(tb)(newConfig())
	assertPublicValidationError(t, err, "WithTestLogOnFailure", "WithTestLogOnFailure", nil,
		"testing.TB must not be nil")
}

// recordingTestLogSink implements testLogSink so buffering and flush behavior
// can be observed without depending on a real testing.T's output.
type recordingTestLogSink struct {
	mu       sync.Mutex
	logs     []string
	cleanups []func()
	failed   bool
}

func (s *recordingTestLogSink) Logf(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, fmt.Sprintf(format, args...))
}

func (s *recordingTestLogSink) Cleanup(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanups = append(s.cleanups, fn)
}

func (s *recordingTestLogSink) Failed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

func (s *recordingTestLogSink) runCleanups() {
	s.mu.Lock()
	cleanups := append([]func(){}, s.cleanups...)
	s.cleanups = nil
	s.mu.Unlock()
	for i := len(cleanups) - 1; i >= 0; i-- {
		cleanups[i]()
	}
}

func (s *recordingTestLogSink) logged() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.logs...)
}

func newBufferedLogContainer(t *testing.T, data string) *Container {
	t.Helper()
	f := &streamRunner{fakeRunner: newTestRunner(), streamData: data}
	c := &Container{
		id:     "myctr",
		runner: f,
		eng:    dockerEngine{},
		sync:   &lockPack{uid: dockerFixtureID},
	}
	return c
}

func TestTestLogOnFailureOnlyFlushesFailedTests(t *testing.T) {
	t.Parallel()
	for _, failed := range []bool{false, true} {
		name := "passing"
		if failed {
			name = "failing"
		}
		t.Run(name, func(t *testing.T) {
			ctr := newBufferedLogContainer(t, "ready\r\n")
			sink := &recordingTestLogSink{failed: failed}

			startTestLogger(&config{testLogger: sink, testLogOnFailure: true}, ctr)
			sink.runCleanups()

			logs := sink.logged()
			if !failed {
				if len(logs) != 0 {
					t.Fatalf("passing test logged container output: %v", logs)
				}
				return
			}
			if len(logs) != 1 || !strings.Contains(logs[0], "myctr: ready") {
				t.Fatalf("failing test logs = %v, want the container line", logs)
			}
		})
	}
}

func TestTestLogOnFailureBufferIsBounded(t *testing.T) {
	t.Parallel()
	var data strings.Builder
	for i := 0; i < 3000; i++ {
		fmt.Fprintf(&data, "line-%04d-%s\n", i, strings.Repeat("x", 60))
	}
	ctr := newBufferedLogContainer(t, data.String())
	sink := &recordingTestLogSink{failed: true}

	startTestLogger(&config{testLogger: sink, testLogOnFailure: true}, ctr)
	sink.runCleanups()

	logs := sink.logged()
	joined := strings.Join(logs, "\n")
	total := 0
	for _, line := range logs {
		total += len(line) + 1
	}
	if total >= testLogOnFailureLimit {
		t.Fatalf("buffered logs = %d bytes, want less than the %d-byte ring", total, testLogOnFailureLimit)
	}
	if !strings.Contains(joined, "line-2999") {
		t.Error("missing the most recent line")
	}
	if strings.Contains(joined, "line-0000") {
		t.Error("kept the oldest line instead of a bounded tail")
	}
	if len(logs) == 0 || !strings.HasPrefix(logs[0], "myctr: line-") {
		t.Errorf("first flushed line = %q, want a complete prefixed record", logs[0])
	}
}

func TestTestLogOnFailureSanitizesControlCharacters(t *testing.T) {
	t.Parallel()
	ctr := newBufferedLogContainer(t, "before\x1b[31mred\x1b[0m\rprogress\n")
	sink := &recordingTestLogSink{failed: true}

	startTestLogger(&config{testLogger: sink, testLogOnFailure: true}, ctr)
	sink.runCleanups()

	joined := strings.Join(sink.logged(), "\n")
	if strings.ContainsAny(joined, "\x1b\r") {
		t.Fatalf("flushed logs contain raw terminal controls: %q", joined)
	}
	for _, want := range []string{"red", "progress"} {
		if !strings.Contains(joined, want) {
			t.Errorf("flushed logs = %q, want %q", joined, want)
		}
	}
}

func TestTestLogOnFailureRecordsStreamError(t *testing.T) {
	t.Parallel()
	ctr := newBufferedLogContainer(t, "")
	sink := &recordingTestLogSink{failed: true}
	_, cancel := context.WithCancel(context.Background())

	startTestLogOnFailure(sink, ctr, ctr.testLogRedactor(), cancel, nil, errors.New("stream refused"))
	sink.runCleanups()

	joined := strings.Join(sink.logged(), "\n")
	if !strings.Contains(joined, "stream logs for myctr: stream refused") {
		t.Fatalf("flushed logs = %q, want the stream setup diagnostic", joined)
	}

	passing := &recordingTestLogSink{}
	_, cancel = context.WithCancel(context.Background())
	startTestLogOnFailure(passing, ctr, ctr.testLogRedactor(), cancel, nil, errors.New("stream refused"))
	passing.runCleanups()
	if logs := passing.logged(); len(logs) != 0 {
		t.Fatalf("passing test logged a stream setup error: %v", logs)
	}
}

func TestWithTestLoggerSanitizesForwardedLines(t *testing.T) {
	t.Parallel()
	ctr := newBufferedLogContainer(t, "")
	sink := &recordingTestLogSink{}

	forwardTestLogs(sink, ctr, ctr.testLogRedactor(), strings.NewReader("before\x1b[31mred\x1b[0m\rprogress\n"))

	logs := sink.logged()
	joined := strings.Join(logs, "\n")
	if strings.ContainsAny(joined, "\x1b\r") {
		t.Fatalf("forwarded logs contain raw terminal controls: %q", joined)
	}
	if len(logs) != 2 {
		t.Fatalf("forwarded logs = %v, want two CR-normalized lines", logs)
	}
	if !strings.Contains(logs[0], "red") || !strings.Contains(logs[1], "progress") {
		t.Errorf("forwarded logs = %v", logs)
	}
}

func TestWithTestLoggerRedactsDiagnosticSecrets(t *testing.T) {
	t.Parallel()
	const (
		secret   = "s3cr3t-minio-root-pass"
		ordinary = "2026-01-02T15:04:05Z postgresql latest testing"
	)
	ctr := newBufferedLogContainer(t, "")
	ctr.diagnosticRedactorValue = newDiagnosticMatcher([]string{"1", "postgres", "test", secret})
	sink := &recordingTestLogSink{}

	forwardTestLogs(sink, ctr, ctr.testLogRedactor(), strings.NewReader(ordinary+"\nRootPass: "+secret+"\npassword="+secret+"\n"))

	logs := sink.logged()
	if len(logs) != 3 {
		t.Fatalf("forwarded logs = %v, want three lines", logs)
	}
	if logs[0] != "myctr: "+ordinary {
		t.Fatalf("ordinary log line = %q, want readable text %q", logs[0], ordinary)
	}
	joined := strings.Join(logs, "\n")
	if strings.Contains(joined, secret) {
		t.Fatalf("forwarded logs = %q, contain the configured secret", joined)
	}
	if !strings.Contains(logs[1], "RootPass: [REDACTED]") || !strings.Contains(logs[2], "password=[REDACTED]") {
		t.Fatalf("forwarded logs = %q, want both the configured value and structural assignment redacted", logs)
	}
}

func TestTestLogOnFailureRedactsDiagnosticSecrets(t *testing.T) {
	t.Parallel()
	const (
		secret   = "s3cr3t-minio-root-pass"
		ordinary = "2026-01-02T15:04:05Z postgresql latest testing"
	)
	ctr := newBufferedLogContainer(t, ordinary+"\nRootPass: "+secret+"\npassword="+secret+"\n")
	ctr.diagnosticRedactorValue = newDiagnosticMatcher([]string{"1", "postgres", "test", secret})
	sink := &recordingTestLogSink{failed: true}

	startTestLogger(&config{testLogger: sink, testLogOnFailure: true}, ctr)
	sink.runCleanups()

	logs := sink.logged()
	if len(logs) != 3 {
		t.Fatalf("flushed logs = %v, want three lines", logs)
	}
	if logs[0] != "myctr: "+ordinary {
		t.Fatalf("ordinary log line = %q, want readable text %q", logs[0], ordinary)
	}
	joined := strings.Join(logs, "\n")
	if strings.Contains(joined, secret) {
		t.Fatalf("flushed logs = %q, contain the configured secret", joined)
	}
	if !strings.Contains(logs[1], "RootPass: [REDACTED]") || !strings.Contains(logs[2], "password=[REDACTED]") {
		t.Fatalf("flushed logs = %q, want both the configured value and structural assignment redacted", logs)
	}
}

func TestWithTestLoggerSuppressesMultilinePrivateKey(t *testing.T) {
	t.Parallel()
	const keyBody = "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"
	ctr := newBufferedLogContainer(t, "")
	sink := &recordingTestLogSink{}

	forwardTestLogs(sink, ctr, ctr.testLogRedactor(), strings.NewReader(
		"before\n-----BEGIN PRIVATE KEY-----\n"+keyBody+"\n-----END PRIVATE KEY-----\nafter\n",
	))

	logs := sink.logged()
	joined := strings.Join(logs, "\n")
	for _, leak := range []string{keyBody, "BEGIN PRIVATE KEY", "END PRIVATE KEY"} {
		if strings.Contains(joined, leak) {
			t.Fatalf("forwarded logs = %q, contain private key material %q", joined, leak)
		}
	}
	if len(logs) != 3 || !strings.Contains(logs[0], "before") || !strings.Contains(logs[1], "[REDACTED]") || !strings.Contains(logs[2], "after") {
		t.Fatalf("forwarded logs = %q, want before, redaction marker, and after", logs)
	}
}

func TestTestLogOnFailureSuppressesMultilinePrivateKey(t *testing.T) {
	t.Parallel()
	const keyBody = "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"
	ctr := newBufferedLogContainer(t, "before\n-----BEGIN RSA PRIVATE KEY-----\n"+keyBody+"\n-----END RSA PRIVATE KEY-----\nafter\n")
	sink := &recordingTestLogSink{failed: true}

	startTestLogger(&config{testLogger: sink, testLogOnFailure: true}, ctr)
	sink.runCleanups()

	logs := sink.logged()
	joined := strings.Join(logs, "\n")
	for _, leak := range []string{keyBody, "BEGIN RSA PRIVATE KEY", "END RSA PRIVATE KEY"} {
		if strings.Contains(joined, leak) {
			t.Fatalf("flushed logs = %q, contain private key material %q", joined, leak)
		}
	}
	if len(logs) != 3 || !strings.Contains(logs[0], "before") || !strings.Contains(logs[1], "[REDACTED]") || !strings.Contains(logs[2], "after") {
		t.Fatalf("flushed logs = %q, want before, redaction marker, and after", logs)
	}
}

func TestWithTestLoggerPrivateKeyTrackerHandlesInvalidUTF8(t *testing.T) {
	t.Parallel()
	const keyBody = "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"
	for _, tc := range []struct {
		name  string
		input string
	}{
		{
			name:  "around markers",
			input: "\xff\xfe -----BEGIN PRIVATE KEY-----\n" + keyBody + "\n-----END PRIVATE KEY-----\xff\nafter\n",
		},
		{
			name:  "inside label",
			input: "-----BEGIN \xff RSA PRIVATE KEY-----\n" + keyBody + "\n-----END \xff RSA PRIVATE KEY-----\nafter\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctr := newBufferedLogContainer(t, "")
			sink := &recordingTestLogSink{}
			forwardTestLogs(sink, ctr, ctr.testLogRedactor(), strings.NewReader(tc.input))
			joined := strings.Join(sink.logged(), "\n")
			for _, leak := range []string{keyBody, "BEGIN", "END"} {
				if strings.Contains(joined, leak) {
					t.Fatalf("forwarded logs = %q, contain %q", joined, leak)
				}
			}
			if !strings.Contains(joined, "after") {
				t.Fatalf("forwarded logs = %q, want the line after the private-key block", joined)
			}
		})
	}
}

func TestCollectTestLogsRedactsAndSuppressesPrivateKey(t *testing.T) {
	t.Parallel()
	const (
		secret  = "collect-secret-value"
		keyBody = "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"
	)
	ctr := newBufferedLogContainer(t, "")
	ctr.diagnosticRedactorValue = newDiagnosticMatcher([]string{secret})
	buffer := newTestLogBuffer()

	collectTestLogs(buffer, ctr, ctr.testLogRedactor(), strings.NewReader(
		"password="+secret+"\n-----BEGIN PRIVATE KEY-----\n"+keyBody+"\n-----END PRIVATE KEY-----\n",
	))

	got := buffer.String()
	for _, leak := range []string{secret, keyBody, "PRIVATE KEY"} {
		if strings.Contains(got, leak) {
			t.Fatalf("collected logs = %q, contain %q", got, leak)
		}
	}
	if !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("collected logs = %q, want redaction markers", got)
	}
}

func TestTestLoggerCapturesRedactorBeforeHandleClearsSecrets(t *testing.T) {
	t.Parallel()
	const secret = "captured-handle-value-117"
	reader, writer := io.Pipe()
	ctr := &Container{
		id:                      "myctr",
		runner:                  &singleStreamRunner{fakeRunner: newTestRunner(), stream: reader},
		eng:                     dockerEngine{},
		sync:                    &lockPack{uid: dockerFixtureID},
		created:                 true,
		diagnosticRedactorValue: newDiagnosticMatcher([]string{secret}),
	}
	sink := &recordingTestLogSink{}
	startTestLogger(&config{testLogger: sink}, ctr)
	ctr.clearDiagnosticSecrets()
	if _, err := io.WriteString(writer, "leak "+secret+"\n"); err != nil {
		t.Fatalf("write stream: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close stream: %v", err)
	}
	sink.runCleanups()

	joined := strings.Join(sink.logged(), "\n")
	if strings.Contains(joined, secret) {
		t.Fatalf("forwarded logs = %q, contain secret cleared from the handle", joined)
	}
	if !strings.Contains(joined, "[REDACTED]") {
		t.Fatalf("forwarded logs = %q, want the captured redactor to apply", joined)
	}
}

func TestWithTestLogOnFailureRejectsNil(t *testing.T) {
	runner := newCountingRunner(newTestRunner())
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), withRunner(runner), withEngine(appleEngine{}),
		WithTestLogOnFailure(nil))
	if !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("error = %v, want ErrInvalidOption", err)
	}
	if !strings.Contains(err.Error(), "testing.TB must not be nil") {
		t.Fatalf("error = %v, want nil testing.TB validation", err)
	}
	if got := runner.count(); got != 0 {
		t.Fatalf("backend CLI calls = %d, want 0", got)
	}
}
