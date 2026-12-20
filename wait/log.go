package wait

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxLogLineSize = 1024 * 1024
	// oversizedLogLineWindow is retained from each end of a log line longer
	// than maxLogLineSize. The two windows are disjoint for an oversized line
	// and together stay within the 1 MiB line budget.
	oversizedLogLineWindow = maxLogLineSize / 2
	maxLogReplayLines      = 4096
	// terminalSettleWindow is the idle grace period after the scanner has
	// consumed pending output. maxLogSettleWindow bounds a continuously
	// active live --follow stream so readiness cannot wait forever.
	terminalSettleWindow = 100 * time.Millisecond
	maxLogSettleWindow   = 250 * time.Millisecond
)

// LogStrategy waits until a pattern appears in the container's log
// stream. Patterns are matched per line after the line terminator is
// removed, so a pattern that requires a newline can never match and is
// rejected by Validate. If the stream ends first, readiness is not implied:
// the strategy probes whether the container is stopped and otherwise
// reports the stream ending before the pattern. A match in an unterminated
// final line is provisional while the container runs, because a later
// connection can replay that line grown.
type LogStrategy struct {
	options
	pattern     string
	isRegexp    bool
	occurrences int
}

// ForLog waits for a substring to appear in the logs. Each log line is
// matched separately after its line terminator is removed; a pattern that
// contains a newline is invalid configuration. Patterns are bounded to 1 MiB.
// A log line longer than 1 MiB never ends the wait: the scanner retains its
// first and last 512 KiB, matches each retained window, skips the middle, and
// continues reading. A match that spans the skipped middle is not observed.
func ForLog(pattern string) *LogStrategy {
	return &LogStrategy{pattern: pattern, occurrences: 1}
}

// clone returns a copy of the strategy. Builders derive a new value from the
// receiver so a strategy shared by parallel callers cannot be reconfigured
// through another caller's options.
func (s *LogStrategy) clone() *LogStrategy {
	cloned := *s
	return &cloned
}

// AsRegexp interprets the pattern as a regular expression matched against
// each log line separately. An expression whose every match requires a
// newline (for example \n, an actual line break, or a character class that
// matches only a newline) is invalid configuration; an expression where the
// newline is optional is valid. On a line longer than 1 MiB the expression is
// matched against the retained prefix and suffix windows. A match touching the
// inner edge of a window is ignored only when the expression contains an
// assertion that could depend on the skipped middle: $, \b, or \B at the
// prefix end, and ^, \b, or \B at the suffix start. Leading ^.* and trailing
// .*$ are redundant for a single log line and do not trigger the edge filter.
func (s *LogStrategy) AsRegexp() *LogStrategy {
	cloned := s.clone()
	cloned.isRegexp = true
	return cloned
}

// WithOccurrence requires the pattern to appear n times. Occurrences
// are counted across reconnects after replayed history is de-duplicated.
// A match in an unterminated final line is accepted once the lifecycle probe
// reports a terminal container state; until then the fragment can still grow,
// so it is carried across reconnects and re-evaluated as a complete line.
func (s *LogStrategy) WithOccurrence(n int) *LogStrategy {
	cloned := s.clone()
	cloned.occurrences = n
	return cloned
}

// WithStartupTimeout sets how long the strategy waits before failing. The
// default is 60s; zero restores the default and a negative value is rejected
// as a *ConfigError.
func (s *LogStrategy) WithStartupTimeout(d time.Duration) *LogStrategy {
	cloned := s.clone()
	cloned.startupTimeout = d
	return cloned
}

// WithPollInterval sets the delay before reconnecting a log stream
// that ends before the pattern is found. The default is 100ms; zero restores
// the default and a negative value is rejected as a *ConfigError.
func (s *LogStrategy) WithPollInterval(d time.Duration) *LogStrategy {
	cloned := s.clone()
	cloned.pollInterval = d
	return cloned
}

// DiagnosticValues returns no static values. Log patterns are diagnostic
// context rather than credentials, so they stay visible in wait failures.
func (s *LogStrategy) DiagnosticValues() []string { return nil }

func (s *LogStrategy) validate() error {
	if err := s.options.validate("ForLog"); err != nil {
		return err
	}
	if s.pattern == "" {
		return invalidConfigf("ForLog", "pattern", "", "must not be empty")
	}
	if len(s.pattern) > maxLogLineSize {
		return &ConfigError{Strategy: "ForLog", Field: "pattern", Reason: "must not exceed 1 MiB"}
	}
	if s.occurrences <= 0 {
		return invalidConfigf("ForLog", "occurrence count", strconv.Itoa(s.occurrences), "must be positive")
	}
	if s.isRegexp {
		parsed, err := syntax.Parse(s.pattern, syntax.Perl)
		if err != nil {
			return invalidConfigf("ForLog", "pattern", s.pattern, "%s", err)
		}
		if regexpRequiresNewline(parsed) {
			return invalidConfigf("ForLog", "pattern", s.pattern, "must not require a newline")
		}
		if _, err := regexp.Compile(s.pattern); err != nil {
			return invalidConfigf("ForLog", "pattern", s.pattern, "%s", err)
		}
	} else if strings.ContainsRune(s.pattern, '\n') {
		return invalidConfigf("ForLog", "pattern", s.pattern, "must not contain a newline")
	}
	return nil
}

// regexpRequiresNewline reports whether every match of the parsed expression
// needs a newline. Log lines never contain one, so such an expression cannot
// match; a newline in an optional part or in only some alternation branches
// does not make it required.
func regexpRequiresNewline(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpLiteral:
		for _, r := range re.Rune {
			if r == '\n' {
				return true
			}
		}
		return false
	case syntax.OpCharClass:
		return charClassOnlyNewline(re.Rune)
	case syntax.OpConcat:
		for _, sub := range re.Sub {
			if regexpRequiresNewline(sub) {
				return true
			}
		}
		return false
	case syntax.OpAlternate:
		for _, sub := range re.Sub {
			if !regexpRequiresNewline(sub) {
				return false
			}
		}
		return true
	case syntax.OpCapture, syntax.OpPlus:
		return regexpRequiresNewline(re.Sub[0])
	case syntax.OpRepeat:
		return re.Min > 0 && regexpRequiresNewline(re.Sub[0])
	default:
		// Star, quest, and the remaining ops can match without a newline.
		return false
	}
}

func charClassOnlyNewline(ranges []rune) bool {
	if len(ranges) == 0 {
		return false
	}
	for i := 0; i < len(ranges); i += 2 {
		for r := ranges[i]; r <= ranges[i+1]; r++ {
			if r != '\n' {
				return false
			}
		}
	}
	return true
}

// logLineContent is one logical log line, or an unterminated fragment of one.
// Lines up to maxLogLineSize keep their full text. A longer line keeps the
// first and last oversizedLogLineWindow bytes and discards the middle.
type logLineContent struct {
	full      []byte
	prefix    []byte
	suffix    []byte
	size      int
	oversized bool
}

func newLogLineContent(line []byte) logLineContent {
	return logLineContent{full: line, size: len(line)}
}

func (l logLineContent) fingerprint() [sha256.Size]byte {
	if !l.oversized {
		return sha256.Sum256(l.full)
	}
	h := sha256.New()
	var size [8]byte
	binary.LittleEndian.PutUint64(size[:], uint64(l.size))
	h.Write(size[:])
	h.Write(l.prefix)
	h.Write(l.suffix)
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

// logLineMatcher counts the occurrences of a pattern in a line. Oversized
// lines only expose their retained prefix and suffix windows.
type logLineMatcher struct {
	full      func(string) int
	oversized func(prefix, suffix []byte) int
}

func newLogLineMatcher(match func(string) int) logLineMatcher {
	return logLineMatcher{
		full: match,
		oversized: func(prefix, suffix []byte) int {
			return match(string(prefix)) + match(string(suffix))
		},
	}
}

func (m logLineMatcher) match(line logLineContent) int {
	if line.oversized {
		return m.oversized(line.prefix, line.suffix)
	}
	return m.full(string(line.full))
}

// regexpEdgeAsserts records zero-width assertions that can depend on the
// bytes just outside a retained window.
type regexpEdgeAsserts struct {
	startAnchor bool
	endAnchor   bool
	word        bool
}

func isAnyCharStar(re *syntax.Regexp) bool {
	for re.Op == syntax.OpCapture && len(re.Sub) == 1 {
		re = re.Sub[0]
	}
	return re.Op == syntax.OpStar && len(re.Sub) == 1 &&
		(re.Sub[0].Op == syntax.OpAnyCharNotNL || re.Sub[0].Op == syntax.OpAnyChar)
}

func regexpEdgeAssertsOf(re *syntax.Regexp) regexpEdgeAsserts {
	var asserts regexpEdgeAsserts
	var walk func(*syntax.Regexp)
	walk = func(r *syntax.Regexp) {
		if r.Op == syntax.OpConcat {
			for i, sub := range r.Sub {
				switch sub.Op {
				case syntax.OpBeginText, syntax.OpBeginLine:
					// Leading ^.* is always true for a single line.
					if i == 0 && i+1 < len(r.Sub) && isAnyCharStar(r.Sub[i+1]) {
						continue
					}
					asserts.startAnchor = true
				case syntax.OpEndText, syntax.OpEndLine:
					// Trailing .*$ is always true for a single line.
					if i == len(r.Sub)-1 && i > 0 && isAnyCharStar(r.Sub[i-1]) {
						continue
					}
					asserts.endAnchor = true
				case syntax.OpWordBoundary, syntax.OpNoWordBoundary:
					asserts.word = true
				default:
					walk(sub)
				}
			}
			return
		}
		switch r.Op {
		case syntax.OpBeginText, syntax.OpBeginLine:
			asserts.startAnchor = true
		case syntax.OpEndText, syntax.OpEndLine:
			asserts.endAnchor = true
		case syntax.OpWordBoundary, syntax.OpNoWordBoundary:
			asserts.word = true
		default:
		}
		for _, sub := range r.Sub {
			walk(sub)
		}
	}
	walk(re)
	return asserts
}

// oversizedRegexpMatcher counts matches in the two windows of an oversized
// line. Matches touching an inner window edge are ignored only when an
// assertion in the expression could make that artificial edge matter. When a
// prefix match reaches the inner edge, or when a leading wildcard lets the
// first suffix match start at the inner edge after a prefix match was already
// counted, that suffix match is skipped because it can describe the same match
// continuing across the skipped middle.
func oversizedRegexpMatcher(re *regexp.Regexp, asserts regexpEdgeAsserts) func(prefix, suffix []byte) int {
	return func(prefix, suffix []byte) int {
		count := 0
		prefixReachedEdge := false
		for _, loc := range re.FindAllIndex(prefix, -1) {
			if loc[1] == len(prefix) && (asserts.endAnchor || asserts.word) {
				continue
			}
			if loc[1] == len(prefix) {
				prefixReachedEdge = true
			}
			count++
		}
		for i, loc := range re.FindAllIndex(suffix, -1) {
			if i == 0 && (prefixReachedEdge || (loc[0] == 0 && count > 0)) {
				continue
			}
			if loc[0] == 0 && (asserts.startAnchor || asserts.word) {
				continue
			}
			count++
		}
		return count
	}
}

type logScanResult struct {
	found        bool
	committed    bool
	err          error
	probeErr     error
	terminalErr  error
	state        State
	count        int
	lines        [][sha256.Size]byte
	lineStart    int
	lineCount    int
	partial      []byte
	partialLine  *logLineContent
	partialCount int
	// finalMatch reports that count reached occurrences while the last
	// committed line was still unterminated. Success waits for the lifecycle
	// probe to prove that the line cannot grow any further.
	finalMatch bool
}

type logReplay struct {
	previous      [][sha256.Size]byte
	previousStart int
	previousLines int
	count         int
	// partial holds the unterminated tail of the last committed line and
	// partialCount the occurrences of it already included in count. A
	// reconnect may replay that line completed, so it must be reconciled
	// instead of counted twice or recorded as a second line. partialLine
	// carries an oversized tail, whose text cannot fit in partial.
	partial      []byte
	partialLine  *logLineContent
	partialCount int
}

func (r logReplay) partialContent() (logLineContent, bool) {
	if r.partialLine != nil {
		return *r.partialLine, true
	}
	if r.partial != nil {
		return newLogLineContent(r.partial), true
	}
	return logLineContent{}, false
}

func partialResultFields(content logLineContent, present bool) ([]byte, *logLineContent) {
	if !present {
		return nil, nil
	}
	if content.oversized {
		stored := content
		return nil, &stored
	}
	if content.full == nil {
		return []byte{}, nil
	}
	return content.full, nil
}

// matchesPrevious reports whether index is in the replayed prefix. Only a
// rolling tail of line fingerprints is retained; older positions are part
// of the replay under FollowLogs' append-only history contract.
func (r logReplay) matchesPrevious(index int, line [sha256.Size]byte) bool {
	if index >= r.previousLines || len(r.previous) == 0 {
		return false
	}
	tailStart := r.previousLines - len(r.previous)
	if index < tailStart {
		return true
	}
	position := (r.previousStart + index - tailStart) % len(r.previous)
	return r.previous[position] == line
}

func appendReplayLine(lines [][sha256.Size]byte, start *int, line [sha256.Size]byte) [][sha256.Size]byte {
	if len(lines) < maxLogReplayLines {
		return append(lines, line)
	}
	lines[*start] = line
	*start = (*start + 1) % maxLogReplayLines
	return lines
}

// scanLogStream reads Scanner-like logical lines unless the requested number
// of occurrences is found. Only a clean EOF commits replay, count, and
// partial state; a non-EOF transport error rolls the scan back.
func scanLogStream(ctx context.Context, stream io.ReadCloser, match func(string) int, occurrences int, replay logReplay) logScanResult {
	return scanLogStreamTarget(ctx, nil, stream, newLogLineMatcher(match), occurrences, replay)
}

func scanLogStreamTarget(ctx context.Context, target Target, stream io.ReadCloser, matcher logLineMatcher, occurrences int, replay logReplay) logScanResult {
	results := make(chan logScanResult, 1)
	var matched atomic.Bool
	go func() {
		reader := bufio.NewReader(stream)
		var lines [][sha256.Size]byte
		partial, partialPresent := replay.partialContent()
		replayPartial, replayHasPartial := replay.partialContent()
		partialCount := replay.partialCount
		lineStart := 0
		observedLines := 0
		lineCount := replay.previousLines
		count := replay.count
		replaying := true
		// A committed unterminated tail may have contributed provisional
		// occurrences to count. Until that tail is resolved on this
		// connection (completed, grown, or discarded), reaching occurrences
		// is not proof of readiness.
		provisionalPending := replayHasPartial
		result := func(found, committed bool, scanErr, terminalErr error) logScanResult {
			partialBytes, partialLine := partialResultFields(partial, partialPresent)
			res := logScanResult{
				found:        found,
				committed:    committed,
				err:          scanErr,
				terminalErr:  terminalErr,
				count:        count,
				lines:        lines,
				lineStart:    lineStart,
				lineCount:    lineCount,
				partial:      partialBytes,
				partialLine:  partialLine,
				partialCount: partialCount,
			}
			if !committed && !found {
				res.count = replay.count
				res.lines = replay.previous
				res.lineStart = replay.previousStart
				res.lineCount = replay.previousLines
				res.partial = replay.partial
				res.partialLine = replay.partialLine
				res.partialCount = replay.partialCount
			}
			return res
		}
		clearPartial := func() {
			partial = logLineContent{}
			partialPresent = false
			partialCount = 0
			provisionalPending = false
		}
		for {
			read := readLogLine(reader)
			line, complete, err := read.line, read.complete, read.err
			if complete {
				hash := line.fingerprint()
				replayed := false
				if replaying {
					switch {
					case replay.matchesPrevious(observedLines, hash):
						replayed = true
						if replayHasPartial && observedLines == replay.previousLines-1 {
							// The committed unterminated tail arrived
							// terminated; its occurrences are already counted.
							clearPartial()
						}
					case replayHasPartial &&
						observedLines == replay.previousLines-1 &&
						hasLogLinePrefix(line, replayPartial):
						// The committed unterminated tail grew into a complete
						// line. It occupies the history slot of the fragment
						// rather than adding a line.
						delta, _ := logMatchProgress(matcher, line, replay.partialCount)
						count += delta
						hash = line.fingerprint()
						clearPartial()
						lineCount = replay.previousLines
						replayed = true
					default:
						replaying = false
						lineCount = observedLines
						// The committed unterminated tail will never be
						// replayed now, so drop the occurrences already
						// counted for it instead of inheriting a stale match.
						// A tail already resolved by a replayed line has
						// no present partial and keeps its occurrences.
						if partialPresent {
							count -= partialCount
							if count < 0 {
								count = 0
							}
						}
						clearPartial()
					}
				}
				if replayed {
					lines = appendReplayLine(lines, &lineStart, hash)
					observedLines++
				} else {
					canCount := replay.count == 0 || observedLines >= replay.previousLines
					if canCount {
						count += matcher.match(line)
						hash = line.fingerprint()
					}
					// Advance the append-only history even when a match is
					// conservatively skipped. Keeping lineCount and the
					// fingerprint ring synchronized prevents a later reconnect
					// from comparing against stale positions.
					lineCount++
					lines = appendReplayLine(lines, &lineStart, hash)
					observedLines++
				}
			}
			if err != nil {
				if isPermanentCheckError(err) || isTerminalStreamError(err) {
					results <- result(false, false, err, nil)
					return
				}
				if errors.Is(err, io.EOF) {
					committed := observedLines >= replay.previousLines
					if read.present && !complete {
						// readLogLine already stripped a trailing CR from
						// this unterminated final fragment (#421).
						switch {
						case replaying &&
							replayHasPartial &&
							observedLines == replay.previousLines-1 &&
							hasLogLinePrefix(line, replayPartial):
							delta, total := logMatchProgress(matcher, line, replay.partialCount)
							count += delta
							partial = line
							partialPresent = true
							partialCount = total
							lines = appendReplayLine(lines, &lineStart, line.fingerprint())
							lineCount = replay.previousLines
							committed = true
						case observedLines >= replay.previousLines:
							partial = line
							partialPresent = true
							partialCount = matcher.match(partial)
							count += partialCount
							lines = appendReplayLine(lines, &lineStart, partial.fingerprint())
							lineCount++
							committed = true
						default:
							// A fragment inside the replayed prefix cannot be
							// classified; retry it on the next connection.
							committed = false
						}
					}
					// The line that satisfied the count (if any) is still
					// unterminated. Keep the match provisional: a reconnect
					// may replay the line grown into text the matcher
					// rejects, so only the lifecycle probe may turn
					// finalMatch into readiness.
					res := result(false, committed, nil, nil)
					res.finalMatch = (res.partial != nil || res.partialLine != nil) && res.count >= occurrences
					results <- res
					return
				}
				results <- result(false, false, err, nil)
				return
			}
			if count >= occurrences && !provisionalPending {
				results <- publishObservedMatch(ctx, &matched, stream, reader, result, false)
				return
			}
		}
	}()

	if result, ok := receiveLogScanResult(ctx, target, results, ctx.Done(), &matched); ok {
		return result
	}
	terminalErr := settledTerminalError(stream)
	return logScanResult{
		err:         joinNonNil(ctx.Err(), terminalErr),
		terminalErr: terminalErr,
	}
}

func settledTerminalError(stream io.ReadCloser) error {
	status, ok := stream.(interface {
		Done() <-chan struct{}
		TerminalError() error
	})
	if !ok {
		return nil
	}
	done := status.Done()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return status.TerminalError()
	default:
		return nil
	}
}

func receiveLogScanResult(ctx context.Context, target Target, results <-chan logScanResult, done <-chan struct{}, matched *atomic.Bool) (logScanResult, bool) {
	// Prefer a result queued before the context became ready. This keeps
	// a terminal CLI error visible when EOF and a deadline race.
	select {
	case result := <-results:
		return result, true
	default:
	}

	var tickerChan <-chan time.Time
	if target != nil {
		ticker := time.NewTicker(stateCheckInterval)
		defer ticker.Stop()
		tickerChan = ticker.C
	}

	// Retain the latest non-context probe cause so a wait that ends while the
	// stream is still open can report why the lifecycle probe kept failing.
	var lastProbeErr error
	for {
		select {
		case result := <-results:
			return result, true
		case <-tickerChan:
			probeCtx, probeCancel := context.WithTimeout(ctx, lifecycleProbeTimeout)
			state, err := targetState(probeCtx, target)
			probeCancel()
			if ctx.Err() != nil {
				// The caller ended while the probe ran; the Done case
				// publishes the cancellation cause and retains any settled
				// terminal diagnostic.
				continue
			}
			if err != nil {
				if filtered := nonContextCause(err); filtered != nil {
					lastProbeErr = filtered
				}
				// A stream that never closes must not hold the wait until
				// the startup timeout when the target is gone for good
				// (for example an externally removed container). The
				// predicate matches the caller's permanent-error handling,
				// and the cause stays attributed to the state probe rather
				// than to the log stream.
				if isPermanentCheckError(err) {
					return logScanResult{probeErr: err}, true
				}
				continue
			}
			if terminalWaitState(state) {
				return logScanResult{state: state}, true
			}
		case <-done:
			result, ok := receiveLogScanResultAfterCancel(results, matched)
			if !ok || result.probeErr == nil {
				result.probeErr = lastProbeErr
			}
			return result, ok
		}
	}
}

func publishObservedMatch(
	ctx context.Context,
	matched *atomic.Bool,
	stream io.ReadCloser,
	reader *bufio.Reader,
	result func(found, committed bool, scanErr, terminalErr error) logScanResult,
	committed bool,
) logScanResult {
	// Counted after the wait context ended: do not treat this as readiness.
	// A custom Target may unblock Read on cancel and then emit a buffered
	// matching line that was never observed before the deadline.
	if ctx.Err() != nil {
		return result(false, committed, ctx.Err(), nil)
	}
	matched.Store(true)
	return result(true, committed, nil, settleLogMatch(ctx, stream, reader))
}

func receiveLogScanResultAfterCancel(results <-chan logScanResult, matched *atomic.Bool) (logScanResult, bool) {
	if matched == nil || !matched.Load() {
		// No pre-cancel match. A match published after cancellation is not
		// readiness, because a custom reader can unblock on cancel and then
		// emit a buffered line that was never observed in time. A settled
		// diagnostic is still worth waiting for: the scanner may have been
		// about to publish the stream cause the caller needs to explain the
		// deadline. Bound the wait so a reader that never unblocks cannot
		// hold WaitUntilReady open.
		select {
		case result := <-results:
			return cancelLogScanResult(result), true
		default:
		}
		timer := time.NewTimer(terminalSettleWindow)
		defer timer.Stop()
		select {
		case result := <-results:
			return cancelLogScanResult(result), true
		case <-timer.C:
			return logScanResult{}, false
		}
	}
	// The pattern was counted before cancel; settlement watches the same
	// context and should publish promptly. Keep a safety bound so a stuck
	// Read still cannot hold WaitUntilReady after the deadline.
	timer := time.NewTimer(maxLogSettleWindow)
	defer timer.Stop()
	select {
	case result := <-results:
		return result, true
	case <-timer.C:
		select {
		case result := <-results:
			return result, true
		default:
			return logScanResult{}, false
		}
	}
}

// cancelLogScanResult keeps a settled diagnostic but never a post-cancel
// match: readiness has to be observed before the caller's deadline.
func cancelLogScanResult(result logScanResult) logScanResult {
	if result.found {
		result.found = false
		if result.err == nil {
			result.err = context.Canceled
		}
	}
	return result
}

// logMatchProgress returns how many occurrences a completed line adds to or
// removes from those already counted for its unterminated fragment, together
// with the line's full occurrence count for the next reconnect. The delta can
// be negative: a pattern such as "foo$" matches the fragment but not the
// eventual "foobar" line.
func logMatchProgress(matcher logLineMatcher, line logLineContent, counted int) (delta, total int) {
	total = matcher.match(line)
	return total - counted, total
}

// logLineBuilder frames one logical line while retaining at most
// maxLogLineSize bytes. Once a line exceeds that budget it keeps the first and
// last oversizedLogLineWindow bytes, which are disjoint because the line is
// then longer than 2*window.
type logLineBuilder struct {
	full      []byte
	prefix    []byte
	suffix    []byte
	size      int
	oversized bool
}

func (b *logLineBuilder) append(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	if !b.oversized {
		if b.size+len(chunk) <= maxLogLineSize {
			b.full = append(b.full, chunk...)
			b.size += len(chunk)
			return
		}
		total := b.size + len(chunk)
		b.prefix = make([]byte, oversizedLogLineWindow)
		copied := copy(b.prefix, b.full)
		copy(b.prefix[copied:], chunk)
		b.suffix = make([]byte, oversizedLogLineWindow)
		fromChunk := len(chunk)
		if fromChunk > oversizedLogLineWindow {
			fromChunk = oversizedLogLineWindow
		}
		copy(b.suffix[oversizedLogLineWindow-fromChunk:], chunk[len(chunk)-fromChunk:])
		remaining := oversizedLogLineWindow - fromChunk
		fromFull := len(b.full)
		if fromFull > remaining {
			fromFull = remaining
		}
		copy(b.suffix[remaining-fromFull:remaining], b.full[len(b.full)-fromFull:])
		b.size = total
		b.oversized = true
		b.full = nil
		return
	}
	b.size += len(chunk)
	if len(chunk) >= oversizedLogLineWindow {
		copy(b.suffix, chunk[len(chunk)-oversizedLogLineWindow:])
		return
	}
	shift := len(chunk)
	copy(b.suffix, b.suffix[shift:])
	copy(b.suffix[oversizedLogLineWindow-shift:], chunk)
}

func (b *logLineBuilder) build() logLineContent {
	if b.oversized {
		return logLineContent{
			prefix:    b.prefix,
			suffix:    b.suffix,
			size:      b.size,
			oversized: true,
		}
	}
	return logLineContent{full: b.full, size: b.size}
}

type readLogLineResult struct {
	line     logLineContent
	complete bool
	present  bool
	err      error
}

// readLogLine returns Scanner-compatible line content: a line terminator is
// removed and CRLF drops its carriage return. A trailing CR on an unterminated
// EOF fragment is dropped so a reconnect that replays the finished CRLF line
// can match it (#421). Lines longer than maxLogLineSize are not errors; their
// middle is skipped by logLineBuilder.
func readLogLine(reader *bufio.Reader) readLogLineResult {
	var builder logLineBuilder
	// pending keeps the last few raw bytes so a terminator split across reads
	// (for example a CRLF boundary) is stripped before the content is framed.
	var pending []byte
	sawData := false
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(fragment) > 0 {
			sawData = true
			pending = append(pending, fragment...)
			if over := len(pending) - 3; over > 0 {
				builder.append(pending[:over])
				copy(pending, pending[over:])
				pending = pending[:3]
			}
		}
		if err == nil {
			if n := len(pending); n > 0 && pending[n-1] == '\n' {
				pending = pending[:n-1]
				if n := len(pending); n > 0 && pending[n-1] == '\r' {
					pending = pending[:n-1]
				}
			}
			builder.append(pending)
			return readLogLineResult{line: builder.build(), complete: true, present: sawData}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if !sawData {
				return readLogLineResult{err: err}
			}
			if n := len(pending); n > 0 && pending[n-1] == '\r' {
				pending = pending[:n-1]
			}
			builder.append(pending)
			return readLogLineResult{line: builder.build(), present: true, err: err}
		}
		if !sawData {
			return readLogLineResult{err: err}
		}
		builder.append(pending)
		return readLogLineResult{line: builder.build(), present: true, err: err}
	}
}

// hasLogLinePrefix reports whether partial is a prefix of observed. Only the
// retained windows are available for oversized content.
func hasLogLinePrefix(observed, partial logLineContent) bool {
	if partial.size == 0 {
		return true
	}
	if !partial.oversized {
		if !observed.oversized {
			return len(observed.full) >= len(partial.full) &&
				bytes.Equal(observed.full[:len(partial.full)], partial.full)
		}
		if observed.size < partial.size {
			return false
		}
		if len(partial.full) <= len(observed.prefix) {
			return bytes.Equal(observed.prefix[:len(partial.full)], partial.full)
		}
		return bytes.Equal(observed.prefix, partial.full[:len(observed.prefix)])
	}
	if !observed.oversized || observed.size < partial.size {
		return false
	}
	if observed.size == partial.size {
		return bytes.Equal(observed.prefix, partial.prefix) &&
			bytes.Equal(observed.suffix, partial.suffix)
	}
	return bytes.Equal(observed.prefix, partial.prefix)
}

type logSettleRead struct {
	n   int
	err error
}

func nextReadyLogSettle(readResults <-chan logSettleRead, done <-chan struct{}) (logSettleRead, bool, bool) {
	select {
	case read := <-readResults:
		return read, true, false
	default:
	}
	select {
	case <-done:
		return logSettleRead{}, false, true
	default:
	}
	return logSettleRead{}, false, false
}

// settleLogMatch decides whether a readiness match may be published before
// the follow CLI exits. A still-running terminal-status stream has no
// terminal result to observe yet, so it returns immediately and the caller
// closes the stream. A stream whose Done is already closed, or one without
// a terminal-status channel, is drained instead: a single delayed read
// leaves a public io.Pipe blocked, which can prevent the follow process
// from exiting and hide its terminal diagnostic. A status-less drain stops
// when the stream returns a terminal error, the caller ends, or the bounded
// settle windows expire; a settled stream stops when its Done or terminal
// evidence arrives.
func settleLogMatch(ctx context.Context, stream io.ReadCloser, reader *bufio.Reader) error {
	status, hasStatus := stream.(interface {
		Done() <-chan struct{}
		TerminalError() error
	})
	var done <-chan struct{}
	if hasStatus {
		done = status.Done()
	}

	// A follow process that is still running has no terminal result to
	// observe: Done stays open until the CLI exits, and TerminalError would
	// block waiting for that exit. The matched line has already established
	// readiness, so draining here could only add the idle grace period
	// (100-250ms) to every successful ForLog wait on a live container.
	// Streams without a terminal-status channel keep the drain below:
	// settlement is the only way to release a pipe-backed reader that has no
	// Done signal, and the caller's context still bounds it.
	if done != nil {
		select {
		case <-done:
			// The process has settled. Fall through to drain its terminal
			// diagnostic before readiness is accepted.
		default:
			if err := ctx.Err(); err != nil {
				return err
			}
			return nil
		}
	}

	boundedWindow := func(max time.Duration) time.Duration {
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return 0
			}
			if remaining < max {
				return remaining
			}
		}
		return max
	}
	idleWindow := boundedWindow(terminalSettleWindow)
	maxWindow := boundedWindow(maxLogSettleWindow)
	if idleWindow <= 0 {
		return ctx.Err()
	}
	if maxWindow < idleWindow {
		maxWindow = idleWindow
	}
	idleTimer := time.NewTimer(idleWindow)
	maxTimer := time.NewTimer(maxWindow)
	defer idleTimer.Stop()
	defer maxTimer.Stop()
	resetIdle := func() {
		if !idleTimer.Stop() {
			select {
			case <-idleTimer.C:
			default:
			}
		}
		idleTimer.Reset(idleWindow)
	}

	readResults := make(chan logSettleRead, 1)
	buf := make([]byte, 32*1024)
	startRead := func() {
		go func() {
			n, err := reader.Read(buf)
			readResults <- logSettleRead{n: n, err: err}
		}()
	}
	startRead()

	settleTerminal := func() error {
		var drainErr error
		if drainer, ok := stream.(interface{ Drain(context.Context) error }); ok {
			drainErr = drainer.Drain(ctx)
		}
		return joinNonNil(status.TerminalError(), drainErr)
	}

	handleRead := func(read logSettleRead) (bool, error) {
		if read.err != nil {
			if isTerminalStreamError(read.err) && hasStatus {
				return true, settleTerminal()
			}
			if isPermanentCheckError(read.err) || isTerminalStreamError(read.err) {
				return true, read.err
			}
			if errors.Is(read.err, io.EOF) {
				if hasStatus {
					select {
					case <-done:
						return true, settleTerminal()
					default:
					}
				}
				return true, nil
			}
			return true, read.err
		}
		if read.n == 0 {
			startRead()
			return false, nil
		}
		resetIdle()
		startRead()
		return false, nil
	}

	idleExpired := false
	maxExpired := false
	for {
		// Before accepting either timer, consume evidence that is already
		// queued. This closes the select race where a ready terminal read
		// could lose to an idle/max timer and incorrectly report success.
		if read, hasRead, doneReady := nextReadyLogSettle(readResults, done); hasRead {
			terminal, err := handleRead(read)
			if terminal {
				return err
			}
			// Consume at most one queued read before entering the select.
			// Falling through is important: a continuously readable stream
			// can otherwise keep this priority path busy forever and starve
			// the idle/max timers and caller context.
		} else if doneReady {
			return settleTerminal()
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			// A queued read or a settled process can become ready in the
			// same turn as caller cancellation. Drain the evidence already
			// queued before returning the context cause, so a terminal CLI
			// error is not hidden by a scheduling race.
			for attempts := 0; attempts < 4; attempts++ {
				select {
				case <-done:
					return joinNonNil(settleTerminal(), ctxErr)
				default:
				}
				read, hasRead, doneReady := nextReadyLogSettle(readResults, done)
				if doneReady {
					return joinNonNil(settleTerminal(), ctxErr)
				}
				if !hasRead {
					break
				}
				terminal, err := handleRead(read)
				if terminal {
					return joinNonNil(err, ctxErr)
				}
			}
			return ctxErr
		}
		if idleExpired || maxExpired {
			return nil
		}

		select {
		case read := <-readResults:
			terminal, err := handleRead(read)
			if terminal {
				return err
			}
		case <-done:
			return settleTerminal()
		case <-idleTimer.C:
			if err := ctx.Err(); err != nil {
				return err
			}
			idleExpired = true
		case <-maxTimer.C:
			if err := ctx.Err(); err != nil {
				return err
			}
			maxExpired = true
		case <-ctx.Done():
			// Stream completion and caller cancellation can become ready in
			// the same scheduling turn. Recheck settled evidence once so a
			// terminal exit remains visible beside the context cause.
			if read, hasRead, doneReady := nextReadyLogSettle(readResults, done); hasRead {
				terminal, err := handleRead(read)
				if terminal {
					return joinNonNil(err, ctx.Err())
				}
			} else if doneReady {
				return joinNonNil(settleTerminal(), ctx.Err())
			}
			return ctx.Err()
		}
	}
}

func (s *LogStrategy) WaitUntilReady(ctx context.Context, target Target) (retErr error) {
	return s.waitUntilReady(ctx, target, nil)
}

func (s *LogStrategy) waitUntilReady(ctx context.Context, target Target, observation *finalObservation) (retErr error) {
	defer func() { retErr = safeDiagnosticError(retErr) }()
	if err := s.validate(); err != nil {
		return err
	}

	timeout, interval := s.effective()
	callerCtx := ctx
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	what := fmt.Sprintf("wait for log %q", s.pattern)

	var matcher logLineMatcher
	if s.isRegexp {
		re, err := regexp.Compile(s.pattern)
		if err != nil {
			return &ConfigError{
				Strategy: "ForLog",
				Field:    "pattern",
				Value:    s.pattern,
				Reason:   err.Error(),
			}
		}
		parsed, err := syntax.Parse(s.pattern, syntax.Perl)
		if err != nil {
			return &ConfigError{
				Strategy: "ForLog",
				Field:    "pattern",
				Value:    s.pattern,
				Reason:   err.Error(),
			}
		}
		matcher = logLineMatcher{
			full:      func(line string) int { return len(re.FindAllString(line, -1)) },
			oversized: oversizedRegexpMatcher(re, regexpEdgeAssertsOf(parsed)),
		}
	} else {
		matcher = logLineMatcher{
			full: func(line string) int { return strings.Count(line, s.pattern) },
			oversized: func(prefix, suffix []byte) int {
				return strings.Count(string(prefix), s.pattern) +
					strings.Count(string(suffix), s.pattern)
			},
		}
	}

	var replay logReplay
	// Keep one latest cause for each independent source. A newer cause
	// replaces the retained one instead of being appended, so a noisy follow
	// stream cannot grow an unbounded error tree until the caller's deadline
	// and one source never contributes twice to a single error.
	var lastStreamErr, lastProbeErr error
	record := func(streamErr, probeErr error) {
		// Retain only structured non-context causes. A mixed context branch
		// must not reach diagnostics, and a later context-only observation
		// must not erase an already retained typed cause.
		if filtered := nonContextCause(streamErr); filtered != nil {
			lastStreamErr = filtered
		}
		if filtered := nonContextCause(probeErr); filtered != nil {
			lastProbeErr = filtered
		}
	}
	for {
		if terminalErr := waitContextTerminationError(callerCtx, waitCtx, what, timeout, lastStreamErr, lastProbeErr); terminalErr != nil {
			return terminalErr
		}

		finalMatch := false
		stream, err := target.FollowLogs(waitCtx)
		if err != nil {
			record(err, nil)
			if terminalErr := waitContextTerminationError(callerCtx, waitCtx, what, timeout, lastStreamErr, lastProbeErr); terminalErr != nil {
				return terminalErr
			}
			if isPermanentCheckError(err) || isTerminalStreamError(err) {
				if filtered := nonContextCause(err); filtered != nil {
					return wrapWaitCause(what, filtered, lastProbeErr)
				}
				// Context-only permanent/terminal wrapper while the wait is
				// still active: reconnect like a transient stream failure.
			}
		} else {
			result := scanLogStreamTarget(waitCtx, target, stream, matcher, s.occurrences, replay)
			finalMatch = result.finalMatch
			if terminalWaitState(result.state) {
				_ = stream.Close()
				return waitStoppedStateError(what, result.state, lastStreamErr, lastProbeErr)
			}
			terminalStreamErr := result.terminalErr
			record(terminalStreamErr, result.probeErr)
			_ = stream.Close()
			if result.found {
				if cause := nonContextCause(terminalStreamErr); cause != nil {
					if terminalErr := waitContextTerminationError(callerCtx, waitCtx, what, timeout, lastStreamErr, lastProbeErr); terminalErr != nil {
						return terminalErr
					}
					return wrapWaitCause(what, cause, lastProbeErr)
				}
				// The pattern was observed before settlement. A diagnostic
				// settle delay, or a deadline that fires during that delay,
				// must not turn the match into a timeout.
				if callerCtx.Err() == nil && waitCtx.Err() == nil {
					if err := finalLifecycleError(callerCtx, waitCtx, target, what, timeout, interval, lastStreamErr, lastProbeErr, observation); err != nil {
						return err
					}
				}
				return nil
			}

			if result.committed {
				replay = logReplay{
					previous:      result.lines,
					previousStart: result.lineStart,
					previousLines: result.lineCount,
					count:         result.count,
					partial:       result.partial,
					partialLine:   result.partialLine,
					partialCount:  result.partialCount,
				}
			}
			if result.err != nil {
				record(result.err, nil)
				if terminalErr := waitContextTerminationError(callerCtx, waitCtx, what, timeout, lastStreamErr, lastProbeErr); terminalErr != nil {
					return terminalErr
				}
				if isPermanentCheckError(result.err) || isTerminalStreamError(result.err) {
					if filtered := nonContextCause(result.err); filtered != nil {
						return wrapWaitCause(what, filtered, lastProbeErr)
					}
					// Context-only: reconnect rather than return canceled.
				}
			}
			if result.probeErr != nil {
				// The scan aborted on a permanent state probe. Keep the
				// cause attributed to the probe, not to the log stream.
				if terminalErr := waitContextTerminationError(callerCtx, waitCtx, what, timeout, lastStreamErr, lastProbeErr); terminalErr != nil {
					return terminalErr
				}
				if filtered := nonContextCause(result.probeErr); filtered != nil {
					return wrapWaitCause(what, filtered, lastStreamErr, lastProbeErr)
				}
			}
		}
		if terminalErr := waitContextTerminationError(callerCtx, waitCtx, what, timeout, lastStreamErr, lastProbeErr); terminalErr != nil {
			return terminalErr
		}

		// A clean EOF (and a transient stream read error) may be
		// reconnectable. The probe is bounded by the existing wait context;
		// it never detaches from or extends the caller's budget.
		probeCtx, probeCancel := boundedProbeContext(waitCtx, lifecycleProbeTimeout)
		if err := probeCtx.Err(); err != nil {
			probeCancel()
			// Classify through the same caller/startup-timeout path as the
			// final probe instead of reporting a bare context cause.
			if terminalErr := waitContextTerminationError(callerCtx, waitCtx, what, timeout, lastStreamErr, lastProbeErr); terminalErr != nil {
				return terminalErr
			}
			return waitContextError(what, err, lastStreamErr, lastProbeErr)
		}
		state, probeErr := targetState(probeCtx, target)
		probeCtxErr := probeCtx.Err()
		probeCancel()
		if probeCtxErr != nil {
			probeErr = joinNonNil(probeErr, probeCtxErr)
		}
		record(nil, probeErr)
		if terminalErr := waitContextTerminationError(callerCtx, waitCtx, what, timeout, lastStreamErr, lastProbeErr); terminalErr != nil {
			return terminalErr
		}
		if probeErr != nil {
			// A CLIError here came from the independent state probe, not
			// from the log stream. Only typed permanent state errors stop
			// the wait; transient daemon/inspect failures remain causes and
			// are retried with the next log connection.
			if isPermanentCheckError(probeErr) {
				if filtered := nonContextCause(probeErr); filtered != nil {
					return wrapWaitCause(what, filtered, lastStreamErr, lastProbeErr)
				}
				// Context-only permanent probe wrapper: retry.
			}
		} else if terminalWaitState(state) {
			// A terminal state proves an unterminated final line can no
			// longer grow, so a provisional match on it is real readiness.
			// Any other match in a terminal container remains a failure.
			if finalMatch {
				return nil
			}
			return waitStoppedStateError(what, state, lastStreamErr, lastProbeErr)
		}

		if err := waitForReconnect(waitCtx, interval); err != nil {
			return waitContextTerminationError(callerCtx, waitCtx, what, timeout, lastStreamErr, lastProbeErr)
		}
	}
}

func boundedProbeContext(ctx context.Context, max time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return context.WithCancel(ctx)
		}
		if remaining < max {
			max = remaining
		}
	}
	return context.WithTimeout(ctx, max)
}

func waitForReconnect(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
