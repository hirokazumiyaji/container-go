package wait

import (
	"context"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"
)

// A follow stream can end between the bytes and the newline of a line. The
// reconnect replays the completed line, which must be counted once instead of
// being dropped behind the committed fragment.
func TestForLogReconnectCompletesSplitOccurrence(t *testing.T) {
	t.Parallel()
	target := newLifecycleTarget(StateRunning)
	target.logStreams = []io.ReadCloser{
		io.NopCloser(strings.NewReader("ready\nrea")),
		io.NopCloser(strings.NewReader("ready\nready\n")),
	}

	err := ForLog("ready").
		WithOccurrence(2).
		WithStartupTimeout(time.Second).
		WithPollInterval(time.Millisecond).
		WaitUntilReady(context.Background(), target)
	if err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
	if got := target.logCalls; got != 2 {
		t.Fatalf("FollowLogs calls = %d, want the split line completed on reconnect", got)
	}
}

func TestForLogReconnectCompletesOnlyPartialLine(t *testing.T) {
	t.Parallel()
	target := newLifecycleTarget(StateRunning)
	target.logStreams = []io.ReadCloser{
		io.NopCloser(strings.NewReader("rea")),
		io.NopCloser(strings.NewReader("ready\n")),
	}

	err := ForLog("ready").
		WithStartupTimeout(time.Second).
		WithPollInterval(time.Millisecond).
		WaitUntilReady(context.Background(), target)
	if err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
	if got := target.logCalls; got != 2 {
		t.Fatalf("FollowLogs calls = %d, want the fragment completed on reconnect", got)
	}
}

// A rewritten history can diverge before the committed length. Every observed
// line still advances the append-only history, so the replay line count must
// never fall below the retained fingerprint ring.
func TestScanLogStreamKeepsReplayLineCountConsistent(t *testing.T) {
	t.Parallel()
	first := scanLogStream(
		context.Background(),
		io.NopCloser(strings.NewReader("ready\none\ntwo\n")),
		func(line string) int { return strings.Count(line, "ready") },
		2,
		logReplay{},
	)
	if first.err != nil {
		t.Fatalf("first scan: %v", first.err)
	}
	if first.count != 1 || first.lineCount != 3 || len(first.lines) != 3 {
		t.Fatalf("first scan = count:%d lines:%d fingerprints:%d, want 1/3/3", first.count, first.lineCount, len(first.lines))
	}
	replay := logReplay{
		previous:      first.lines,
		previousStart: first.lineStart,
		previousLines: first.lineCount,
		count:         first.count,
		partial:       first.partial,
		partialCount:  first.partialCount,
	}

	second := scanLogStream(
		context.Background(),
		io.NopCloser(strings.NewReader("x\ny\nz\n")),
		func(string) int { return 0 },
		2,
		replay,
	)
	if second.err != nil {
		t.Fatalf("second scan: %v", second.err)
	}
	if !second.committed {
		t.Fatal("full-length rewritten history was not committed")
	}
	if second.lineCount < len(second.lines) {
		t.Fatalf("line count = %d, fingerprints = %d: replay ring outgrew the history", second.lineCount, len(second.lines))
	}
	if second.lineCount != 3 {
		t.Fatalf("line count = %d, want 3 observed lines", second.lineCount)
	}
}

// A matcher such as "foo$" can accept a fragment at clean EOF while the
// eventual terminated line is "foobar" and must be rejected. The wait must
// reconnect and re-evaluate the grown line instead of reporting readiness.
func TestForLogReevaluatesGrownUnterminatedFragment(t *testing.T) {
	t.Parallel()
	target := newLifecycleTarget(StateRunning)
	target.logStreams = []io.ReadCloser{
		io.NopCloser(strings.NewReader("foo")),
		io.NopCloser(strings.NewReader("foobar\nfoo\n")),
	}

	err := ForLog("foo$").AsRegexp().
		WithStartupTimeout(time.Second).
		WithPollInterval(time.Millisecond).
		WaitUntilReady(context.Background(), target)
	if err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
	if got := target.logCalls; got != 2 {
		t.Fatalf("FollowLogs calls = %d, want the grown line re-evaluated before readiness", got)
	}
}

// A stopped container cannot extend its final line, so a provisional match on
// the unterminated tail is accepted as readiness.
func TestForLogAcceptsUnterminatedFinalLineWhenStopped(t *testing.T) {
	t.Parallel()
	target := newLifecycleTarget(StateStopped)
	target.logStreams = []io.ReadCloser{io.NopCloser(strings.NewReader("ready"))}

	err := ForLog("ready").
		WithStartupTimeout(time.Second).
		WaitUntilReady(context.Background(), target)
	if err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
	if got := target.logCalls; got != 1 {
		t.Fatalf("FollowLogs calls = %d, want the final unterminated line accepted", got)
	}
}

// A follow stream that ends mid-CRLF leaves a trailing CR on the committed
// fragment. The reconnect replays the completed CRLF line without that CR;
// both split points must still count the line once (#421).
func TestForLogReconnectCompletesMidCRLFOccurrence(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		first string
	}{
		"split before CR": {first: "ready\nready"},
		"split after CR":  {first: "ready\nready\r"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			target := newLifecycleTarget(StateRunning)
			target.logStreams = []io.ReadCloser{
				io.NopCloser(strings.NewReader(tc.first)),
				io.NopCloser(strings.NewReader("ready\nready\r\n")),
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
				t.Fatalf("FollowLogs calls = %d, want the CRLF line completed on reconnect", got)
			}
		})
	}
}

// Replaying the same terminated history must not add occurrences already
// counted on the previous connection (#421).
func TestScanLogStreamIdenticalHistoryDoesNotOverCount(t *testing.T) {
	t.Parallel()
	re := regexp.MustCompile(`ready$`)
	match := func(line string) int { return len(re.FindAllString(line, -1)) }

	first := scanLogStream(
		context.Background(),
		io.NopCloser(strings.NewReader("ready\nready\r\n")),
		match,
		3,
		logReplay{},
	)
	if first.err != nil {
		t.Fatalf("first scan: %v", first.err)
	}
	if first.count != 2 || first.found || first.partial != nil {
		t.Fatalf("first scan = count:%d found:%v partial:%q, want 2/false/nil", first.count, first.found, first.partial)
	}
	replay := logReplay{
		previous:      first.lines,
		previousStart: first.lineStart,
		previousLines: first.lineCount,
		count:         first.count,
		partial:       first.partial,
		partialCount:  first.partialCount,
	}

	second := scanLogStream(
		context.Background(),
		io.NopCloser(strings.NewReader("ready\nready\r\n")),
		match,
		3,
		replay,
	)
	if second.err != nil {
		t.Fatalf("second scan: %v", second.err)
	}
	if second.count != 2 || second.found {
		t.Fatalf("second scan = count:%d found:%v, want replayed history left at 2", second.count, second.found)
	}
}
