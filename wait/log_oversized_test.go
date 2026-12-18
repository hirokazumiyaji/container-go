package wait

import (
	"context"
	"io"
	"regexp"
	"regexp/syntax"
	"strings"
	"testing"
	"time"
)

// A replay of an oversized line already counted on the previous connection
// must not count its retained windows a second time.
func TestScanLogStreamOversizedReplayDoesNotOverCount(t *testing.T) {
	t.Parallel()
	line := "ready" + strings.Repeat("x", maxLogLineSize+1) + "\n"
	match := func(line string) int { return strings.Count(line, "ready") }
	first := scanLogStream(
		context.Background(),
		io.NopCloser(strings.NewReader(line)),
		match,
		2,
		logReplay{},
	)
	if first.err != nil {
		t.Fatalf("first scan: %v", first.err)
	}
	if first.count != 1 || first.found {
		t.Fatalf("first scan = count:%d found:%v, want 1/false", first.count, first.found)
	}
	replay := logReplay{
		previous:      first.lines,
		previousStart: first.lineStart,
		previousLines: first.lineCount,
		count:         first.count,
		partial:       first.partial,
		partialLine:   first.partialLine,
		partialCount:  first.partialCount,
	}
	second := scanLogStream(
		context.Background(),
		io.NopCloser(strings.NewReader(line)),
		match,
		2,
		replay,
	)
	if second.err != nil {
		t.Fatalf("second scan: %v", second.err)
	}
	if second.count != 1 || second.found {
		t.Fatalf("second scan = count:%d found:%v, want replayed oversized line left at 1/false", second.count, second.found)
	}
}

// An unterminated oversized final line can grow on the next connection. Its
// occurrences carry over exactly: the prefix occurrence is counted once and
// the completed line is reconciled against the retained prefix.
func TestForLogReconnectCompletesOversizedPartialLine(t *testing.T) {
	t.Parallel()
	body := "ready" + strings.Repeat("x", maxLogLineSize)
	match := func(line string) int { return strings.Count(line, "ready") }
	first := scanLogStream(
		context.Background(),
		io.NopCloser(strings.NewReader(body)),
		match,
		2,
		logReplay{},
	)
	if first.err != nil {
		t.Fatalf("first scan: %v", first.err)
	}
	if first.count != 1 || first.found || first.partialLine == nil || first.partial != nil || first.partialCount != 1 {
		t.Fatalf("first scan = count:%d found:%v partialLine:%v partialCount:%d, want oversized partial with one occurrence",
			first.count, first.found, first.partialLine != nil, first.partialCount)
	}
	replay := logReplay{
		previous:      first.lines,
		previousStart: first.lineStart,
		previousLines: first.lineCount,
		count:         first.count,
		partial:       first.partial,
		partialLine:   first.partialLine,
		partialCount:  first.partialCount,
	}
	grown := body + "yyyyyyyyyy\n"
	second := scanLogStream(
		context.Background(),
		io.NopCloser(strings.NewReader(grown)),
		match,
		2,
		replay,
	)
	if second.err != nil {
		t.Fatalf("second scan: %v", second.err)
	}
	if second.count != 1 || second.found || second.partialLine != nil || second.lineCount != 1 {
		t.Fatalf("second scan = count:%d found:%v partialLine:%v lines:%d, want completed line counted once",
			second.count, second.found, second.partialLine != nil, second.lineCount)
	}

	target := &stubWaitTarget{logs: []io.ReadCloser{
		io.NopCloser(strings.NewReader(body)),
		io.NopCloser(strings.NewReader(grown + "ready\n")),
	}}
	err := ForLog("ready").
		WithOccurrence(2).
		WithStartupTimeout(time.Second).
		WithPollInterval(time.Millisecond).
		WaitUntilReady(context.Background(), target)
	if err != nil {
		t.Fatalf("WaitUntilReady: %v", err)
	}
	if got := target.followCalls.Load(); got != 2 {
		t.Fatalf("FollowLogs calls = %d, want the split oversized line completed on reconnect", got)
	}
}

// Growing an oversized partial line shifts its retained suffix. Occurrences
// counted from the old suffix must disappear when the new suffix no longer
// matches.
func TestScanLogStreamOversizedPartialSuffixDisappears(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("x", maxLogLineSize) + "ready"
	match := func(line string) int { return strings.Count(line, "ready") }
	first := scanLogStream(
		context.Background(),
		io.NopCloser(strings.NewReader(body)),
		match,
		2,
		logReplay{},
	)
	if first.err != nil {
		t.Fatalf("first scan: %v", first.err)
	}
	if first.count != 1 || first.found || first.partialLine == nil || first.partialCount != 1 {
		t.Fatalf("first scan = count:%d found:%v partialLine:%v partialCount:%d, want suffix occurrence",
			first.count, first.found, first.partialLine != nil, first.partialCount)
	}
	replay := logReplay{
		previous:      first.lines,
		previousStart: first.lineStart,
		previousLines: first.lineCount,
		count:         first.count,
		partial:       first.partial,
		partialLine:   first.partialLine,
		partialCount:  first.partialCount,
	}
	grown := body + strings.Repeat("y", oversizedLogLineWindow+10) + "\n"
	second := scanLogStream(
		context.Background(),
		io.NopCloser(strings.NewReader(grown)),
		match,
		2,
		replay,
	)
	if second.err != nil {
		t.Fatalf("second scan: %v", second.err)
	}
	if second.count != 0 || second.found || second.partialLine != nil || second.lineCount != 1 {
		t.Fatalf("second scan = count:%d found:%v partialLine:%v lines:%d, want dropped suffix occurrence",
			second.count, second.found, second.partialLine != nil, second.lineCount)
	}
}

// An unterminated oversized line whose suffix matches waits for a terminal
// lifecycle observation instead of treating the match as final, and a stopped
// container accepts that provisional match through the oversized partial path.
func TestForLogOversizedUnterminatedMatchWaitsForStopped(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("x", maxLogLineSize+1) + "ready"
	t.Run("running", func(t *testing.T) {
		target := newLifecycleTarget(StateRunning)
		target.logStreams = []io.ReadCloser{io.NopCloser(strings.NewReader(body))}
		err := ForLog("ready").
			WithStartupTimeout(40*time.Millisecond).
			WithPollInterval(time.Millisecond).
			WaitUntilReady(context.Background(), target)
		if err == nil {
			t.Fatal("want no readiness while the oversized final line can still grow")
		}
	})
	t.Run("stopped", func(t *testing.T) {
		target := newLifecycleTarget(StateStopped)
		target.logStreams = []io.ReadCloser{io.NopCloser(strings.NewReader(body))}
		err := ForLog("ready").
			WithStartupTimeout(time.Second).
			WithPollInterval(time.Millisecond).
			WaitUntilReady(context.Background(), target)
		if err != nil {
			t.Fatalf("WaitUntilReady: %v, want the stopped final line accepted", err)
		}
		if target.logCalls != 1 {
			t.Fatalf("FollowLogs calls = %d, want 1", target.logCalls)
		}
	})
}

func oversizedRegexpCount(t *testing.T, pattern string, prefix, suffix []byte) int {
	t.Helper()
	re, err := regexp.Compile(pattern)
	if err != nil {
		t.Fatalf("regexp.Compile(%q): %v", pattern, err)
	}
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		t.Fatalf("syntax.Parse(%q): %v", pattern, err)
	}
	return oversizedRegexpMatcher(re, regexpEdgeAssertsOf(parsed))(prefix, suffix)
}

func oversizedLineWindows(line string) ([]byte, []byte) {
	return []byte(line[:oversizedLogLineWindow]), []byte(line[len(line)-oversizedLogLineWindow:])
}

// The retained prefix and suffix are not adjacent. A pattern that cannot cross
// the skipped middle must not match by gluing the two windows together.
func TestOversizedRegexpDoesNotGlueRetainedEdges(t *testing.T) {
	t.Parallel()
	window := oversizedLogLineWindow
	line := "ready " + strings.Repeat("x", window) +
		" ERROR startup failed " + strings.Repeat("x", window)
	prefix, suffix := oversizedLineWindows(line)
	for _, pattern := range []string{`^ready x*$`, `^ready [^E]*$`, `ready [^E]*$`} {
		t.Run(pattern, func(t *testing.T) {
			if got := oversizedRegexpCount(t, pattern, prefix, suffix); got != 0 {
				t.Fatalf("match count = %d, want 0: the middle between the retained edges must not match", got)
			}
		})
	}
}

// A single regexp match spanning the retained edges must not be counted once
// per window.
func TestOversizedRegexpMatchesBothEdgesCountOnce(t *testing.T) {
	t.Parallel()
	line := "server ready " + strings.Repeat("x", maxLogLineSize) + " server ready"
	prefix, suffix := oversizedLineWindows(line)
	for _, pattern := range []string{`.*ready.*`, `ready.*`, `.*server ready`, `^.*server ready`} {
		t.Run(pattern, func(t *testing.T) {
			if got := oversizedRegexpCount(t, pattern, prefix, suffix); got != 1 {
				t.Fatalf("match count = %d, want 1 for a match spanning both retained edges", got)
			}
		})
	}
}

func TestOversizedRegexpWordBoundaryAtPrefixEdge(t *testing.T) {
	t.Parallel()
	window := oversizedLogLineWindow
	edgeLine := func(prefix, next string) ([]byte, []byte) {
		line := strings.Repeat("a", window-len(prefix)) + prefix + next + strings.Repeat("x", window)
		return oversizedLineWindows(line)
	}
	tests := map[string]struct {
		pattern string
		prefix  string
		next    string
	}{
		// The next byte is a word character, so ready\b is false at the
		// prefix edge even though end-of-window looks like a boundary.
		"word boundary false after word character": {pattern: `ready\b`, prefix: "ready", next: "x"},
		// The next byte is a word character, so ready-\B is false after the
		// non-word hyphen even though end-of-window looks non-word.
		"non-word boundary false after non-word to word": {pattern: `ready-\B`, prefix: "ready-", next: "x"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			prefix, suffix := edgeLine(tc.prefix, tc.next)
			if got := oversizedRegexpCount(t, tc.pattern, prefix, suffix); got != 0 {
				t.Fatalf("match count = %d, want 0 at the prefix edge", got)
			}
		})
	}
	// A word boundary at the real line end still matches in the suffix.
	suffixLine := strings.Repeat("x", maxLogLineSize) + "ready"
	prefix, suffix := oversizedLineWindows(suffixLine)
	if got := oversizedRegexpCount(t, `ready\b`, prefix, suffix); got != 1 {
		t.Fatalf("match count = %d, want 1 at the real line end", got)
	}
}

func TestOversizedRegexpWordBoundaryAtSuffixEdge(t *testing.T) {
	t.Parallel()
	window := oversizedLogLineWindow
	suffixEdgeLine := func(suffixStart string) ([]byte, []byte) {
		line := strings.Repeat("x", window+10) + suffixStart +
			strings.Repeat("y", window-len(suffixStart))
		return oversizedLineWindows(line)
	}
	tests := map[string]struct {
		pattern     string
		suffixStart string
	}{
		// The preceding byte in the line is a word character, so \bready is
		// false at the suffix edge even though start-of-window looks like a
		// boundary.
		"word boundary false after word character": {pattern: `\bready`, suffixStart: "ready"},
		// The preceding byte is a word character and "-" is non-word, so
		// \B-ready is false even though start-of-window looks non-word.
		"non-word boundary false after word character": {pattern: `\B-ready`, suffixStart: "-ready"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			prefix, suffix := suffixEdgeLine(tc.suffixStart)
			if got := oversizedRegexpCount(t, tc.pattern, prefix, suffix); got != 0 {
				t.Fatalf("match count = %d, want 0 at the suffix edge", got)
			}
		})
	}
	// A word boundary at the real line start still matches in the prefix.
	prefixLine := "ready" + strings.Repeat("x", maxLogLineSize)
	prefix, suffix := oversizedLineWindows(prefixLine)
	if got := oversizedRegexpCount(t, `\bready`, prefix, suffix); got != 1 {
		t.Fatalf("match count = %d, want 1 at the real line start", got)
	}
}
