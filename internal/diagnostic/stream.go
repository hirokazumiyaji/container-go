package diagnostic

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultStreamOverlap keeps enough unprocessed input for a value or
	// structural assignment split across reads. It is deliberately finite:
	// readers may deliver arbitrarily large lines.
	DefaultStreamOverlap = 64 * 1024
	// MaxStreamOverlap bounds the rolling input window retained by a
	// streaming redactor. A configured value may delay one cut until its
	// bounded match completes, so transient state is at most two windows.
	// Explicit values and their expanded encodings must fit within this window;
	// streams reject a redactor that cannot protect them safely. Oversized
	// structural lines are discarded rather than partially emitted.
	MaxStreamOverlap = 1024 * 1024
	streamChunkSize  = 32 * 1024
	// streamMatchOverlap is the bounded context overlap rescanned between
	// chunks so a structural marker or key-to-separator gap split across a
	// read is still detected.
	streamMatchOverlap       = 256
	maxStreamValueCandidates = 65536
	// maxStreamContinuationLines bounds how many wrapped value lines follow a
	// structural secret before the stream resumes normal output. It matches
	// the one-shot multiline extension limit.
	maxStreamContinuationLines = 64
	// maxStreamBatchBytes bounds how much following input is passed to Text
	// together with a structural line before the overflow discard takes over.
	maxStreamBatchBytes = 2 * MaxStreamOverlap
	streamEncodedProbe  = "zqprobencoded1234567890\n"
	streamFinalProbe    = "zqprobefinal=\n"
)

var errStreamValueTooLarge = errors.New("diagnostic value exceeds stream safety limit")

type streamProcessor struct {
	redactor         *Redactor
	overlap          int
	pending          []byte
	pendingStart     int64
	nextValueScan    int64
	nextShortScan    int64
	valueCandidates  []streamValueCandidate
	valueMatches     []streamValueMatch
	valueOverflow    bool
	index            *valueHashIndex
	limit            int
	output           []byte
	done             bool
	discard          *overflowDiscard
	structuralTail   []byte
	scanBuf          []byte
	structuralLine   int64
	structuralStarts []int64
	structuralHead   int
	probesReady      bool
	probeEncodedOut  string
	probeFinalOut    string
	redactCache      map[string]string
	configErr        error
	emit             func([]byte)
	deferRaw         bool
	deferWindow      int
	deferLimit       int
	deferred         []deferredChunk
	deferredHead     int
	deferredBytes    int
}

type deferredChunk struct {
	data        []byte
	redacted    bool
	streamStart bool
}

type streamContext struct {
	hard    bool
	encoded bool
	final   bool
}

func (c streamContext) closed() bool {
	return !c.hard && !c.encoded
}

func (c streamContext) conditional() bool {
	return !c.hard && c.encoded
}

type streamValueCandidate struct {
	start int64
	value valueHash
}

type streamValueMatch struct {
	start int64
	end   int64
}

func newStreamProcessor(r *Redactor, limit int, emit func([]byte)) *streamProcessor {
	if r == nil {
		r = NewRedactor()
	}
	r = &Redactor{hashes: r.hashes, index: r.index, force: r.force}
	if r.index == nil {
		r.index = newValueHashIndex(r.hashes)
	}
	r.index.initialize()
	overlap := r.streamOverlap()
	p := &streamProcessor{
		redactor: r,
		overlap:  overlap,
		limit:    limit,
		emit:     emit,
		index:    r.index,
	}
	if overlap > MaxStreamOverlap {
		p.configErr = errStreamValueTooLarge
		p.done = true
	}
	return p
}

func (r *Redactor) streamOverlap() int {
	// Keep a full bounded structural window by default. Explicit values and
	// their encodings raise the requirement rather than being silently capped.
	overlap := MaxStreamOverlap
	for _, entry := range r.hashes {
		overlap = max(overlap, entry.length)
	}
	return overlap
}

// StreamValueFits reports whether a value and every common escaped form fit in
// the bounded streaming redaction window.
func StreamValueFits(value string) bool {
	r := &Redactor{source: []string{value}}
	for _, expanded := range r.expandedValues() {
		if len(expanded) > MaxStreamOverlap {
			return false
		}
	}
	return true
}

func (p *streamProcessor) write(input []byte) error {
	if p.configErr != nil {
		return p.configErr
	}
	if p.done {
		return nil
	}
	for len(input) > 0 && !p.done {
		n := len(input)
		if n > streamChunkSize {
			n = streamChunkSize
		}
		p.observe(input[:n])
		p.pending = append(p.pending, input[:n]...)
		if p.discard == nil && !p.valueOverflow {
			p.scanValueMatches()
		}
		input = input[n:]
		p.process(false)
	}
	return nil
}

func (p *streamProcessor) writeString(input string) error {
	if p.configErr != nil {
		return p.configErr
	}
	if p.done {
		return nil
	}
	for len(input) > 0 && !p.done {
		n := len(input)
		if n > streamChunkSize {
			n = streamChunkSize
		}
		p.observe([]byte(input[:n]))
		p.pending = append(p.pending, input[:n]...)
		if p.discard == nil && !p.valueOverflow {
			p.scanValueMatches()
		}
		input = input[n:]
		p.process(false)
	}
	return nil
}

func (p *streamProcessor) observe(input []byte) {
	// Scan only the new bytes plus a bounded overlap of the previous chunk.
	// A partial line is not rescanned from its start as it grows.
	p.scanBuf = append(p.scanBuf[:0], p.structuralTail...)
	p.scanBuf = append(p.scanBuf, input...)
	scan := p.scanBuf
	base := p.pendingStart + int64(len(p.pending)) - int64(len(p.structuralTail))
	pos := 0
	if p.structuralLine > base {
		pos = int(p.structuralLine - base)
	}
	for pos < len(scan) {
		next := bytes.IndexByte(scan[pos:], '\n')
		if next < 0 {
			if isStructuralLine(scan[pos:]) {
				p.recordStructuralStart(p.structuralLine)
			}
			break
		}
		if isStructuralLine(scan[pos : pos+next]) {
			p.recordStructuralStart(p.structuralLine)
		}
		p.structuralLine = base + int64(pos+next+1)
		pos += next + 1
	}
	full := scan
	if len(scan) > streamMatchOverlap {
		scan = scan[len(scan)-streamMatchOverlap:]
	}
	p.structuralTail = append(p.structuralTail[:0], scan...)
	p.scanBuf = full[:0]
}

func (p *streamProcessor) recordStructuralStart(start int64) {
	if start < p.pendingStart {
		start = p.pendingStart
	}
	if n := len(p.structuralStarts); n > 0 && p.structuralStarts[n-1] == start {
		return
	}
	p.structuralStarts = append(p.structuralStarts, start)
}

func (p *streamProcessor) trimStructuralStarts() {
	for p.structuralHead < len(p.structuralStarts) && p.structuralStarts[p.structuralHead] < p.pendingStart {
		p.structuralHead++
	}
	if p.structuralHead == len(p.structuralStarts) {
		p.structuralStarts = p.structuralStarts[:0]
		p.structuralHead = 0
		return
	}
	if p.structuralHead >= 1024 && p.structuralHead*2 >= len(p.structuralStarts) {
		n := copy(p.structuralStarts, p.structuralStarts[p.structuralHead:])
		p.structuralStarts = p.structuralStarts[:n]
		p.structuralHead = 0
	}
}

func (p *streamProcessor) nextStructuralStart() (int64, bool) {
	p.trimStructuralStarts()
	if p.structuralHead >= len(p.structuralStarts) {
		return 0, false
	}
	return p.structuralStarts[p.structuralHead], true
}

func (p *streamProcessor) dropStructuralStart() {
	if p.structuralHead < len(p.structuralStarts) {
		p.structuralHead++
	}
}

func (p *streamProcessor) scanValueMatches() {
	pendingEnd := p.pendingStart + int64(len(p.pending))
	if len(p.index.hashes) == 0 {
		p.nextShortScan = pendingEnd
		longEnd := pendingEnd - 3
		if longEnd < p.pendingStart {
			longEnd = p.pendingStart
		}
		p.nextValueScan = longEnd
		return
	}
	if p.nextShortScan < p.pendingStart {
		p.nextShortScan = p.pendingStart
	}
	if p.nextValueScan < p.pendingStart {
		p.nextValueScan = p.pendingStart
	}
	for position := p.nextShortScan; position < pendingEnd; position++ {
		local := int(position - p.pendingStart)
		entries := p.index.byShort[shortPrefixAtBytes(p.pending, local)]
		for _, at := range entries {
			entry := p.index.hashes[at]
			if !p.redactor.force && (entry.length < minimumTokenLength || local > 0 && entry.firstWord && wordByte(p.pending[local-1])) {
				continue
			}
			p.valueCandidates = append(p.valueCandidates, streamValueCandidate{start: position, value: entry})
		}
	}
	p.nextShortScan = pendingEnd

	longEnd := pendingEnd - 3
	if longEnd < p.pendingStart {
		longEnd = p.pendingStart
	}
	for position := p.nextValueScan; position < longEnd; position++ {
		local := int(position - p.pendingStart)
		entries := p.index.byPrefix[valuePrefixAtBytes(p.pending, local)]
		for _, at := range entries {
			entry := p.index.hashes[at]
			if !p.redactor.force && local > 0 && entry.firstWord && wordByte(p.pending[local-1]) {
				continue
			}
			p.valueCandidates = append(p.valueCandidates, streamValueCandidate{start: position, value: entry})
		}
	}
	p.nextValueScan = longEnd
	p.finalizeValueCandidates()
}

func (p *streamProcessor) finalizeValueCandidates() {
	if len(p.valueCandidates) == 0 {
		return
	}
	pendingEnd := p.pendingStart + int64(len(p.pending))
	kept := p.valueCandidates[:0]
	for _, candidate := range p.valueCandidates {
		end := candidate.start + int64(candidate.value.length)
		if end > pendingEnd {
			kept = append(kept, candidate)
			continue
		}
		local := int(candidate.start - p.pendingStart)
		if local < 0 || local+candidate.value.length > len(p.pending) {
			continue
		}
		if hashMatchesAtBytes(p.pending, local, candidate.value, p.redactor.force) {
			p.valueMatches = append(p.valueMatches, streamValueMatch{start: candidate.start, end: end})
		}
	}
	p.valueCandidates = kept
	if len(p.valueCandidates)+len(p.valueMatches) > maxStreamValueCandidates {
		p.valueOverflow = true
		p.valueCandidates = nil
		p.valueMatches = nil
	}
}

func (p *streamProcessor) safeCut(cut int) int {
	if cut <= 0 {
		return cut
	}
	absoluteCut := p.pendingStart + int64(cut)
	delayTo := func(start int64) {
		if start < absoluteCut {
			if cutStart := int(start - p.pendingStart); cutStart < cut {
				cut = cutStart
			}
		}
	}
	for _, match := range p.valueMatches {
		if match.start < absoluteCut && match.end > absoluteCut {
			delayTo(match.start)
		}
	}
	for _, candidate := range p.valueCandidates {
		end := candidate.start + int64(candidate.value.length)
		if candidate.start < absoluteCut && end > absoluteCut {
			delayTo(candidate.start)
		}
	}
	return cut
}

// cutPastCompleteMatches advances a cut that safeCut delayed for a completed
// value match, so a value spanning a structural line boundary cannot pin
// pending indefinitely once the match is known.
func (p *streamProcessor) cutPastCompleteMatches(cut int) int {
	absCut := p.pendingStart + int64(cut)
	absEnd := absCut
	found := false
	for _, match := range p.valueMatches {
		if match.start < absCut && match.end > absCut {
			found = true
			if match.end > absEnd {
				absEnd = match.end
			}
		}
	}
	if !found {
		return cut
	}
	for {
		grew := false
		for _, match := range p.valueMatches {
			if match.start < absEnd && match.end > absEnd {
				absEnd = match.end
				grew = true
			}
		}
		if !grew {
			break
		}
	}
	end := int(absEnd - p.pendingStart)
	if end > len(p.pending) {
		end = len(p.pending)
	}
	if end <= cut || p.safeCut(end) < end {
		return cut
	}
	return end
}

func (p *streamProcessor) dropValueState() {
	p.valueCandidates = nil
	p.valueMatches = nil
	p.valueOverflow = false
	p.nextValueScan = p.pendingStart
	p.nextShortScan = p.pendingStart
}

func (p *streamProcessor) advancePending(n int) {
	if n <= 0 {
		return
	}
	p.pendingStart += int64(n)
	if len(p.valueCandidates) > 0 {
		kept := p.valueCandidates[:0]
		for _, candidate := range p.valueCandidates {
			if candidate.start >= p.pendingStart {
				kept = append(kept, candidate)
			}
		}
		p.valueCandidates = kept
	}
	if len(p.valueMatches) > 0 {
		kept := p.valueMatches[:0]
		for _, match := range p.valueMatches {
			if match.start >= p.pendingStart && match.end > p.pendingStart {
				kept = append(kept, match)
			}
		}
		p.valueMatches = kept
	}
	p.trimStructuralStarts()
}

func shortPrefixAtBytes(s []byte, start int) uint32 {
	if start >= len(s) {
		return 0
	}
	return fingerprintBytes(s[start : start+1])
}

func valuePrefixAtBytes(s []byte, start int) uint32 {
	if start >= len(s) {
		return 0
	}
	end := start + 4
	if end > len(s) {
		end = len(s)
	}
	return fingerprintBytes(s[start:end])
}

func fingerprintBytes(value []byte) uint32 {
	const (
		offset = 2166136261
		prime  = 16777619
	)
	hash := uint32(offset)
	for _, c := range value {
		hash ^= uint32(c)
		hash *= prime
	}
	return hash
}

func hashMatchesAtBytes(s []byte, start int, entry valueHash, force bool) bool {
	if entry.length > len(s)-start || (!force && entry.length < minimumTokenLength) {
		return false
	}
	if !force {
		if entry.firstWord && start > 0 && wordByte(s[start-1]) {
			return false
		}
		if entry.lastWord && start+entry.length < len(s) && wordByte(s[start+entry.length]) {
			return false
		}
	}
	return sha256.Sum256(s[start:start+entry.length]) == entry.digest
}

type overflowDiscard struct {
	prevEncoded bool
	lines       int
	lineOpen    bool
	unlimited   bool
}

func (o *overflowDiscard) consume(data []byte) (int, bool) {
	if len(data) == 0 {
		return 0, false
	}
	pos := 0
	for {
		if o.lineOpen {
			lineEnd := bytes.IndexByte(data[pos:], '\n')
			if lineEnd < 0 {
				return len(data), false
			}
			pos += lineEnd + 1
			o.lineOpen = false
		}
		if pos >= len(data) {
			return pos, false
		}
		lineEnd := bytes.IndexByte(data[pos:], '\n')
		if lineEnd < 0 {
			line := data[pos:]
			if !plausibleEncodedPrefix(line) {
				return pos, true
			}
			if len(line) >= streamChunkSize {
				if !o.unlimited && o.lines >= maxStreamContinuationLines {
					return pos, true
				}
				o.lines++
				o.lineOpen = true
				o.prevEncoded = true
				return len(data), false
			}
			return pos, false
		}
		line := data[pos : pos+lineEnd]
		trimmed := strings.TrimSpace(string(line))
		if blankOrAssignmentLine(line) {
			return pos, true
		}
		encoded := isEncodedSecretLine(trimmed)
		final := o.prevEncoded && isFinalEncodedSecretLine(trimmed)
		if (o.unlimited || o.lines < maxStreamContinuationLines) && (encoded || final) {
			o.lines++
			o.prevEncoded = encoded
			pos += lineEnd + 1
			continue
		}
		return pos, true
	}
}

func isStructuralLine(line []byte) bool {
	if !structuralCandidateMarkers.containsNormalizedBytes(line) {
		return false
	}
	if structural, _ := scanSecretLine(line); structural {
		return true
	}
	if pemEndMarker(line) != nil || cookieObjectBrace(line) >= 0 {
		return true
	}
	if secretHeaderLine(line) {
		return true
	}
	return structuralMarkers.containsBytes(line)
}

func scanSecretLine(line []byte) (structural, open bool) {
	folded := secretHeaderLine(line)
	trimmed := bytes.TrimRight(line, " \t\r")
	endsWithValue := false
	for i := 0; i < len(line); {
		if !isNameStartByte(line[i]) {
			i++
			continue
		}
		quotedKey := i > 0 && (line[i-1] == '"' || line[i-1] == '\'')
		if !quotedKey && i > 0 && isNameByte(line[i-1]) && !flagNamePrefix(line, i) {
			for i < len(line) && isNameByte(line[i]) {
				i++
			}
			continue
		}
		start := i
		i++
		for i < len(line) && isNameByte(line[i]) {
			i++
		}
		name := string(line[start:i])
		if !isSecretName(name) && !isOpaqueName(name) {
			continue
		}
		j := i
		if quotedKey && j < len(line) && (line[j] == '"' || line[j] == '\'') {
			j++
		}
		for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
			j++
		}
		if j >= len(line) || line[j] != '=' && line[j] != ':' {
			continue
		}
		structural = true
		j++
		for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
			j++
		}
		if j >= len(line) {
			return true, true
		}
		if line[j] == '"' || line[j] == '\'' {
			close := closingQuoteIndex(line, j+1, line[j])
			if close < 0 {
				return true, true
			}
			i = close + 1
			endsWithValue = i >= len(trimmed)
			continue
		}
		valueEnd := j
		for valueEnd < len(line) && !valueStopByte(line[valueEnd]) {
			valueEnd++
		}
		if valueEnd == j {
			i = j + 1
			continue
		}
		i = valueEnd
		endsWithValue = valueEnd >= len(trimmed)
	}
	if folded {
		return true, true
	}
	if quotedSecretKeySuffix(line) {
		return true, true
	}
	if endsWithValue {
		return structural, false
	}
	if name, ok := trailingSecretName(line); ok && name != "" {
		return true, true
	}
	return structural, false
}

func quotedSecretKeySuffix(line []byte) bool {
	trimmed := bytes.TrimRight(line, " \t\r")
	if len(trimmed) < 3 {
		return false
	}
	quote := trimmed[len(trimmed)-1]
	if quote != '"' && quote != '\'' {
		return false
	}
	for i := len(trimmed) - 2; i >= 0; i-- {
		if trimmed[i] != quote {
			continue
		}
		content := trimmed[i+1 : len(trimmed)-1]
		if len(content) == 0 || !isNameStartByte(content[0]) {
			return false
		}
		for _, c := range content {
			if !isNameByte(c) {
				return false
			}
		}
		name := string(content)
		return isSecretName(name) || isOpaqueName(name)
	}
	return false
}

// secretHeaderLine mirrors headerRE.FindStringSubmatch followed by
// isSecretHeader without running the regexp engine: it reports whether the
// first header-shaped match in line names a secret header.
func secretHeaderLine(line []byte) bool {
	if bytes.IndexByte(line, ':') < 0 {
		return false
	}
	if hasNonASCIIBytes(line) {
		match := headerRE.FindStringSubmatch(string(line))
		return len(match) == 4 && isSecretHeader(match[2])
	}
	for i := 0; i < len(line); i++ {
		if i > 0 && line[i-1] != ' ' && line[i-1] != '\t' && line[i-1] != '\n' {
			continue
		}
		if !isHeaderNameStartByte(line[i]) {
			continue
		}
		j := i + 1
		for j < len(line) && isHeaderNameByte(line[j]) {
			j++
		}
		k := j
		for k < len(line) && (line[k] == ' ' || line[k] == '\t') {
			k++
		}
		if k >= len(line) || line[k] != ':' {
			continue
		}
		return isSecretHeader(string(line[i:j]))
	}
	return false
}

func hasNonASCIIBytes(s []byte) bool {
	for _, c := range s {
		if c >= utf8.RuneSelf {
			return true
		}
	}
	return false
}

func isHeaderNameStartByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isHeaderNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
}

func flagNamePrefix(line []byte, i int) bool {
	j := i - 1
	for j >= 0 && line[j] == '-' {
		j--
	}
	return j < i-1 && (j < 0 || !isNameByte(line[j]))
}

func valueStopByte(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', ',', ';', '}', ']', ')', '"', '\'':
		return true
	}
	return false
}

func closingQuoteIndex(line []byte, start int, quote byte) int {
	escaped := false
	for i := start; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == quote {
			return i
		}
	}
	return -1
}

func trailingSecretName(line []byte) (string, bool) {
	trimmed := bytes.TrimRight(line, " \t\r")
	start := len(trimmed)
	for start > 0 && isNameByte(trimmed[start-1]) {
		start--
	}
	if start == len(trimmed) {
		return "", false
	}
	run := trimmed[start:]
	if len(run) > 256 {
		run = run[len(run)-256:]
	}
	for i := 0; i < len(run); i++ {
		if !isNameStartByte(run[i]) {
			continue
		}
		name := string(run[i:])
		if isSecretName(name) || isOpaqueName(name) {
			return name, true
		}
	}
	return "", false
}

func blankOrAssignmentLine(line []byte) bool {
	trimmed := strings.TrimSpace(string(line))
	return trimmed == "" || looksLikeAssignmentLine(trimmed)
}

func plausibleEncodedPrefix(line []byte) bool {
	padding := 0
	for i, c := range line {
		if c == '=' {
			if i == 0 || padding >= 2 {
				return false
			}
			padding++
			continue
		}
		if padding > 0 {
			return false
		}
		if !isBase64URLByte(c) && c != '+' && c != '/' {
			return false
		}
	}
	return true
}

func pemEndMarker(line []byte) []byte {
	if bytes.IndexByte(line, '-') < 0 {
		return nil
	}
	lower := strings.ToLower(string(line))
	begin := strings.Index(lower, "-----begin ")
	if begin < 0 {
		return nil
	}
	labelStart := begin + len("-----begin ")
	marker := "private key-----"
	rel := strings.Index(lower[labelStart:], marker)
	if rel < 0 {
		return nil
	}
	labelEnd := labelStart + rel
	label := strings.TrimSpace(string(line[labelStart:labelEnd]))
	if label == "" {
		return []byte("-----end private key-----")
	}
	return []byte("-----end " + label + " private key-----")
}

func cookieObjectBrace(line []byte) int {
	if !containsFoldASCII(line, []byte("cookie")) {
		return -1
	}
	for offset := 0; offset < len(line); {
		i := indexFoldASCII(line[offset:], []byte("cookie"))
		if i < 0 {
			return -1
		}
		i += offset
		offset = i + 1
		if i > 0 && isNameByte(line[i-1]) {
			continue
		}
		keyEnd := i + len("cookie")
		if keyEnd < len(line) && (line[keyEnd] == 's' || line[keyEnd] == 'S') {
			keyEnd++
		}
		if keyEnd < len(line) && (line[keyEnd] == '\'' || line[keyEnd] == '"') {
			keyEnd++
		}
		for keyEnd < len(line) && (line[keyEnd] == ' ' || line[keyEnd] == '\t' || line[keyEnd] == '\r' || line[keyEnd] == '\n') {
			keyEnd++
		}
		if keyEnd < len(line) && line[keyEnd] == ':' {
			keyEnd++
			for keyEnd < len(line) && (line[keyEnd] == ' ' || line[keyEnd] == '\t' || line[keyEnd] == '\r' || line[keyEnd] == '\n') {
				keyEnd++
			}
			if keyEnd < len(line) && line[keyEnd] == '{' {
				return keyEnd
			}
		}
	}
	return -1
}

func isNameStartByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func (p *streamProcessor) process(final bool) {
	if p.done {
		return
	}
	for {
		if p.done {
			return
		}
		if p.discard != nil {
			guard := p.discard
			consumed, done := guard.consume(p.pending)
			if !done {
				if consumed > 0 {
					p.advancePending(consumed)
					p.pending = append(p.pending[:0], p.pending[consumed:]...)
					if len(p.pending) == 0 {
						return
					}
					continue
				}
				return
			}
			p.advancePending(consumed)
			p.pending = append(p.pending[:0], p.pending[consumed:]...)
			p.discard = nil
			p.scanValueMatches()
			continue
		}
		if p.valueOverflow {
			p.advancePending(len(p.pending))
			p.pending = nil
			p.dropValueState()
			return
		}
		if final {
			streamStart := p.pendingStart == 0
			raw := string(p.pending)
			if pemOpen(p.pending) && (p.pendingStart > 0 || len(p.pending) > p.overlap) {
				raw = stripUnclosedPEM(raw)
			}
			p.advancePending(len(p.pending))
			p.pending = nil
			p.dropValueState()
			p.emitRedacted([]byte(p.redactText(raw, streamStart)))
			return
		}
		limit := len(p.pending) - p.overlap
		if limit <= 0 {
			return
		}
		if start, ok := p.nextStructuralStart(); ok && start < p.pendingStart+int64(limit) {
			if !p.processStructural(start) {
				return
			}
			continue
		}
		cutLimit := limit
		if end := bytes.LastIndexByte(p.pending[:limit], '\n'); end >= 0 {
			cutLimit = end + 1
		}
		cut := p.safeCut(cutLimit)
		if cut < cutLimit {
			if extended := p.cutPastCompleteMatches(cutLimit); extended > cut {
				cut = extended
			}
		}
		if cut <= 0 {
			return
		}
		raw := string(p.pending[:cut])
		p.advancePending(cut)
		p.pending = append(p.pending[:0], p.pending[cut:]...)
		p.emitSafe(raw)
		return
	}
}

// processStructural passes a structural line together with the lines its
// Text rules consume through a single redaction pass. Constructs that outgrow
// the bounded batch are discarded by a compact overflow state.
func (p *streamProcessor) processStructural(start int64) bool {
	s := int(start - p.pendingStart)
	if s < 0 || s >= len(p.pending) {
		p.dropStructuralStart()
		return true
	}
	if s > 0 {
		pre := p.safeCut(s)
		if pre > 0 {
			raw := string(p.pending[:pre])
			p.advancePending(pre)
			p.pending = append(p.pending[:0], p.pending[pre:]...)
			p.emitSafe(raw)
			return true
		}
		if end := p.cutPastCompleteMatches(s); end > s {
			raw := string(p.pending[:end])
			p.advancePending(end)
			p.pending = append(p.pending[:0], p.pending[end:]...)
			p.emitSafe(raw)
			return true
		}
		return false
	}
	firstEnd := bytes.IndexByte(p.pending, '\n')
	if firstEnd < 0 {
		if len(p.pending) > maxStreamBatchBytes {
			unlimited := pemOpen(p.pending)
			p.advancePending(len(p.pending))
			p.pending = nil
			p.discard = &overflowDiscard{lineOpen: true, prevEncoded: true, unlimited: unlimited}
			p.dropValueState()
			return true
		}
		return false
	}
	if firstEnd+1 > maxStreamBatchBytes {
		unlimited := pemOpen(p.pending[:firstEnd+1])
		p.advancePending(firstEnd + 1)
		p.pending = append(p.pending[:0], p.pending[firstEnd+1:]...)
		p.discard = &overflowDiscard{unlimited: unlimited}
		p.dropValueState()
		return true
	}
	end := firstEnd + 1
	grown := 0
	ctx, base := p.structuralContext(p.pending[:end])
	for !ctx.closed() {
		if ctx.conditional() {
			lineEnd := bytes.IndexByte(p.pending[end:], '\n')
			if lineEnd < 0 {
				return p.finishConditionalBatch(end, base, ctx)
			}
			nextEnd := end + lineEnd + 1
			if !p.nextLineInteracts(p.pending[:end], p.pending[end:nextEnd], base) {
				break
			}
			if nextEnd > maxStreamBatchBytes {
				return p.overflowStructural(end, base, ctx)
			}
			end = nextEnd
			ctx, base = p.structuralContext(p.pending[:end])
			continue
		}
		budget := min(len(p.pending), maxStreamBatchBytes)
		from := end
		if grown++; grown > 128 {
			from = min(2*end, budget)
		}
		lineEnd := bytes.IndexByte(p.pending[from:budget], '\n')
		if lineEnd >= 0 {
			lineEnd += from - end
		} else {
			lineEnd = bytes.LastIndexByte(p.pending[end:budget], '\n')
		}
		if lineEnd < 0 {
			if len(p.pending) > maxStreamBatchBytes {
				return p.overflowStructural(end, base, ctx)
			}
			return false
		}
		end += lineEnd + 1
		ctx, base = p.structuralContext(p.pending[:end])
	}
	if p.safeCut(end) < end {
		if extended := p.cutPastCompleteMatches(end); extended > end {
			end = extended
			base = p.redactText(string(p.pending[:end]), p.pendingStart == 0)
		}
	}
	if p.safeCut(end) < end {
		if len(p.pending) > maxStreamBatchBytes {
			return p.overflowStructural(end, base, ctx)
		}
		return false
	}
	p.advancePending(end)
	p.pending = append(p.pending[:0], p.pending[end:]...)
	p.emitRedacted([]byte(base))
	return true
}

func (p *streamProcessor) finishConditionalBatch(end int, base string, ctx streamContext) bool {
	p.advancePending(end)
	p.pending = append(p.pending[:0], p.pending[end:]...)
	p.emitRedacted([]byte(base))
	p.discard = &overflowDiscard{prevEncoded: ctx.final}
	return true
}

func (p *streamProcessor) overflowStructural(end int, base string, ctx streamContext) bool {
	if ctx.conditional() {
		p.advancePending(end)
		p.pending = append(p.pending[:0], p.pending[end:]...)
		p.emitRedacted([]byte(base))
		p.discard = &overflowDiscard{prevEncoded: ctx.final}
		return true
	}
	unlimited := pemOpen(p.pending[:end])
	firstEnd := bytes.IndexByte(p.pending, '\n')
	drop := len(p.pending)
	if firstEnd >= 0 {
		drop = firstEnd + 1
	}
	p.advancePending(drop)
	p.pending = append(p.pending[:0], p.pending[drop:]...)
	p.discard = &overflowDiscard{
		unlimited: unlimited,
		lineOpen:  bytes.IndexByte(p.pending, '\n') < 0,
	}
	p.dropValueState()
	return true
}

func (p *streamProcessor) structuralContext(segment []byte) (streamContext, string) {
	if pemOpen(segment) {
		return streamContext{hard: true}, ""
	}
	if openCookieBrace(segment) {
		return streamContext{hard: true}, ""
	}
	if quote, _ := quoteState(segment); quote != 0 {
		return streamContext{hard: true}, ""
	}
	rest := p.pending[len(segment):]
	if foldedOpen(segment) && (len(rest) == 0 || rest[0] == ' ' || rest[0] == '\t') ||
		needsHardContext(segment, rest) {
		return streamContext{hard: true}, ""
	}
	if !p.probesReady {
		p.probeEncodedOut = p.redactText(streamEncodedProbe, false)
		p.probeFinalOut = p.redactText(streamFinalProbe, false)
		p.probesReady = true
	}
	text := string(segment)
	atStart := p.pendingStart == 0
	base := p.redactCached(text, atStart)
	ctx := streamContext{}
	if p.redactCached(text+streamEncodedProbe, atStart) != base+p.probeEncodedOut {
		ctx.encoded = true
		if p.redactCached(text+streamFinalProbe, atStart) != base+p.probeFinalOut {
			ctx.final = true
		}
	}
	return ctx, base
}

func needsHardContext(segment, rest []byte) bool {
	trimmed := bytes.TrimRight(segment, "\n")
	if len(trimmed) == 0 {
		return true
	}
	line := trimmed
	if lastNewline := bytes.LastIndexByte(trimmed, '\n'); lastNewline >= 0 {
		line = trimmed[lastNewline+1:]
	}
	if len(bytes.TrimSpace(line)) == 0 {
		return true
	}
	if _, open := scanSecretLine(line); open {
		name, trailing := trailingSecretName(line)
		if (trailing && name != "" || quotedSecretKeySuffix(line)) &&
			!secretHeaderLine(line) {
			next := bytes.TrimLeft(rest, " \t\r\n")
			return len(next) == 0 || next[0] == '=' || next[0] == ':'
		}
		return true
	}
	line = bytes.TrimRight(line, " \t\r")
	switch line[len(line)-1] {
	case '=', ':', '\\':
		return true
	}
	return false
}

func quoteState(segment []byte) (byte, bool) {
	var quote byte
	escaped := false
	for i, c := range segment {
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			if i > 0 && wordByte(segment[i-1]) {
				continue
			}
			quote = c
		}
	}
	return quote, escaped
}

func openCookieBrace(segment []byte) bool {
	offset := 0
	for offset < len(segment) {
		start := cookieObjectBrace(segment[offset:])
		if start < 0 {
			return false
		}
		start += offset
		end := matchingBrace(string(segment), start)
		if end < 0 {
			return true
		}
		offset = end + 1
	}
	return false
}

func foldedOpen(segment []byte) bool {
	lines := bytes.Split(bytes.TrimRight(segment, "\n"), []byte("\n"))
	if len(lines) == 0 {
		return false
	}
	last := lines[len(lines)-1]
	if len(last) == 0 || last[0] != ' ' && last[0] != '\t' {
		return false
	}
	for index := len(lines) - 1; index >= 0; index-- {
		line := lines[index]
		if secretHeaderLine(line) {
			return true
		}
		if len(line) == 0 || line[0] != ' ' && line[0] != '\t' {
			return false
		}
	}
	return false
}

func pemOpen(segment []byte) bool {
	if !containsFoldASCII(segment, []byte("-----begin ")) {
		return false
	}
	search := 0
	open := false
	for {
		index := indexFoldASCII(segment[search:], []byte("-----begin "))
		if index < 0 {
			return open
		}
		index += search
		line := segment[index:]
		if lineEnd := bytes.IndexByte(line, '\n'); lineEnd >= 0 {
			line = line[:lineEnd]
		}
		marker := pemEndMarker(line)
		search = index + len("-----begin ")
		if marker == nil {
			continue
		}
		if endIndex := indexFoldASCII(segment[search:], marker); endIndex >= 0 {
			search += endIndex + len(marker)
			open = false
		} else {
			open = true
		}
	}
}

func stripUnclosedPEM(raw string) string {
	search := 0
	openStart := -1
	for {
		index := indexFoldASCII([]byte(raw[search:]), []byte("-----begin "))
		if index < 0 {
			break
		}
		index += search
		line := raw[index:]
		if lineEnd := strings.IndexByte(line, '\n'); lineEnd >= 0 {
			line = line[:lineEnd]
		}
		marker := pemEndMarker([]byte(line))
		search = index + len("-----begin ")
		if marker == nil {
			continue
		}
		if endIndex := indexFoldASCII([]byte(raw[search:]), marker); endIndex >= 0 {
			search += endIndex + len(marker)
			openStart = -1
		} else if openStart < 0 {
			openStart = index
		}
	}
	if openStart < 0 {
		return raw
	}
	lineStart := strings.LastIndexByte(raw[:openStart], '\n') + 1
	var b strings.Builder
	b.WriteString(raw[:lineStart])
	b.WriteString(Redacted)
	b.WriteByte('\n')
	rest := raw[lineStart:]
	first, prevEncoded := true, false
	for len(rest) > 0 {
		lineEnd := strings.IndexByte(rest, '\n')
		line := rest
		next := len(rest)
		if lineEnd >= 0 {
			line = rest[:lineEnd]
			next = lineEnd + 1
		}
		if first {
			first = false
			rest = rest[next:]
			continue
		}
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "-----") &&
			(isEncodedSecretLine(trimmed) || prevEncoded && isFinalEncodedSecretLine(trimmed)) {
			prevEncoded = isEncodedSecretLine(trimmed)
			rest = rest[next:]
			continue
		}
		b.WriteString(stripUnclosedPEM(rest))
		return b.String()
	}
	return b.String()
}

func (p *streamProcessor) nextLineInteracts(segment, next []byte, base string) bool {
	nextText := p.redactCached(string(next), false)
	return p.redactCached(string(segment)+string(next), p.pendingStart == 0) != base+nextText
}

// redactText applies Text with the surrounding stream context. Text's
// non-multiline start anchors only match at the start of the stream, so a
// mid-stream line boundary is represented by a leading newline.
func (p *streamProcessor) redactText(text string, streamStart bool) string {
	if streamStart {
		return p.redactor.Text(text)
	}
	return strings.TrimPrefix(p.redactor.Text("\n"+text), `\n`)
}

func (p *streamProcessor) redactCached(text string, streamStart bool) string {
	if streamStart || len(text) > 512 {
		return p.redactText(text, streamStart)
	}
	if out, ok := p.redactCache[text]; ok {
		return out
	}
	if p.redactCache == nil || len(p.redactCache) >= 256 {
		p.redactCache = make(map[string]string)
	}
	out := p.redactText(text, false)
	p.redactCache[text] = out
	return out
}

func (p *streamProcessor) emitSafe(raw string) {
	if raw == "" {
		return
	}
	start := p.pendingStart - int64(len(raw))
	if p.deferRaw {
		p.appendDeferred([]byte(raw), false, start == 0)
		return
	}
	p.emitRedacted([]byte(p.redactText(raw, start == 0)))
}

func (p *streamProcessor) appendDeferred(data []byte, redacted, streamStart bool) {
	if p.deferWindow <= 0 {
		return
	}
	if len(data) > p.deferWindow {
		if !redacted {
			data = []byte(p.redactText(string(data), streamStart))
		}
		data = data[max(0, len(data)-p.deferWindow):]
		redacted = true
	}
	p.deferred = append(p.deferred, deferredChunk{data: data, redacted: redacted, streamStart: streamStart})
	p.deferredBytes += len(data)
	// Evict only chunks the remaining queue still does not need to cover the
	// window, so one large structural batch does not get dropped for a small
	// following chunk.
	for p.deferredBytes-len(p.deferred[p.deferredHead].data) >= p.deferWindow {
		p.deferredBytes -= len(p.deferred[p.deferredHead].data)
		p.deferred[p.deferredHead] = deferredChunk{}
		p.deferredHead++
	}
	if p.deferredHead > 32 && p.deferredHead*2 >= len(p.deferred) {
		n := copy(p.deferred, p.deferred[p.deferredHead:])
		p.deferred = p.deferred[:n]
		p.deferredHead = 0
	}
}

func (p *streamProcessor) deferredTail() string {
	if p.deferLimit <= 0 {
		return ""
	}
	out := make([]byte, 0, min(p.deferLimit, p.deferredBytes))
	for _, chunk := range p.deferred[p.deferredHead:] {
		if chunk.redacted {
			out = append(out, chunk.data...)
			continue
		}
		out = append(out, p.redactText(string(chunk.data), chunk.streamStart)...)
	}
	if len(out) > p.deferLimit {
		out = out[len(out)-p.deferLimit:]
	}
	return string(out)
}

func (p *streamProcessor) emitRedacted(safe []byte) {
	if p.deferRaw {
		p.appendDeferred(safe, true, false)
		return
	}
	if p.limit > 0 && len(p.output) >= p.limit {
		p.done = true
		p.pending = nil
		return
	}
	if p.limit > 0 {
		remaining := p.limit - len(p.output)
		if len(safe) > remaining {
			safe = safe[:remaining]
			p.done = true
			p.pending = nil
		}
	}
	if p.emit != nil {
		p.emit(safe)
	} else {
		p.output = append(p.output, safe...)
	}
}

func (p *streamProcessor) close() error {
	if p.configErr != nil {
		return p.configErr
	}
	if p.done {
		return nil
	}
	for len(p.pending) > 0 {
		before := len(p.pending)
		p.process(true)
		if len(p.pending) == before {
			break
		}
	}
	p.pending = nil
	p.discard = nil
	p.dropValueState()
	return nil
}

// RedactBounded applies a redactor to a string without first creating a
// second full-size redacted copy. The result is capped after redaction.
func (r *Redactor) RedactBounded(value string, limit int) string {
	processor := newStreamProcessor(r, limit, nil)
	if processor.configErr == nil {
		_ = processor.writeString(value)
		_ = processor.close()
		return string(processor.output)
	}
	// A complete value can be redacted safely without streaming. Public
	// callers of this convenience method have no error return, so redact
	// first and only then apply the output cap.
	safe := r.Text(value)
	if limit > 0 && len(safe) > limit {
		safe = safe[:limit]
	}
	return safe
}

// RedactReader streams src through r into dst with bounded overlap and
// bounded intermediate state. A read error is returned after pending bytes
// are flushed, so terminal stream errors are not lost.
func (r *Redactor) RedactReader(dst io.Writer, src io.Reader) error {
	if dst == nil {
		dst = io.Discard
	}
	var writeErr error
	processor := newStreamProcessor(r, 0, func(data []byte) {
		if writeErr != nil {
			return
		}
		var n int
		n, writeErr = dst.Write(data)
		if writeErr == nil && n != len(data) {
			writeErr = io.ErrShortWrite
		}
	})
	buf := make([]byte, streamChunkSize)
	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			if err := processor.write(buf[:n]); err != nil {
				return err
			}
			if writeErr != nil {
				return writeErr
			}
		}
		if readErr != nil {
			_ = processor.close()
			if writeErr != nil {
				return writeErr
			}
			if readErr == io.EOF {
				return nil
			}
			return readErr
		}
	}
}

// TailBuffer is a fixed-size byte ring. It never grows beyond limit and keeps
// the most recently written bytes.
type TailBuffer struct {
	limit int
	data  []byte
	pos   int
	full  bool
}

func NewTailBuffer(limit int) *TailBuffer {
	if limit < 0 {
		limit = 0
	}
	return &TailBuffer{limit: limit, data: make([]byte, limit)}
}

func (t *TailBuffer) Write(p []byte) (int, error) {
	original := len(p)
	if t == nil || t.limit == 0 {
		return original, nil
	}
	for len(p) > 0 {
		space := t.limit - t.pos
		if len(p) < space {
			copy(t.data[t.pos:], p)
			t.pos += len(p)
			break
		}
		copy(t.data[t.pos:], p[:space])
		p = p[space:]
		t.pos = 0
		t.full = true
	}
	return original, nil
}

func (t *TailBuffer) String() string {
	if t == nil || t.limit == 0 {
		return ""
	}
	if !t.full {
		return string(t.data[:t.pos])
	}
	out := make([]byte, t.limit)
	copy(out, t.data[t.pos:])
	copy(out[t.limit-t.pos:], t.data[:t.pos])
	return string(out)
}

// RedactTail streams src through r into a fixed-size safe tail. It never
// retains the complete input and returns any terminal read error separately.
// The complete input still drives the streaming state (redaction context,
// overlap, and value matching), but only the newest limit plus overlap bytes of
// streamed output are redacted and retained. Older chunks are evicted from the
// front only while the chunks behind them still cover that window. If
// redaction of the retained chunks produces fewer than limit bytes, the result
// is a shorter safe suffix of the full streamed output.
func (r *Redactor) RedactTail(src io.Reader, limit int) (string, error) {
	if limit < 0 {
		limit = 0
	}
	processor := newStreamProcessor(r, 0, nil)
	if processor.configErr != nil {
		return "", processor.configErr
	}
	processor.deferRaw = true
	if limit > 0 {
		processor.deferWindow = limit + processor.overlap
	}
	processor.deferLimit = limit
	buf := make([]byte, streamChunkSize)
	var readErr error
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if writeErr := processor.write(buf[:n]); writeErr != nil {
				return "", writeErr
			}
		}
		if err != nil {
			readErr = err
			break
		}
	}
	if err := processor.close(); err != nil {
		return "", err
	}
	tail := processor.deferredTail()
	if readErr == io.EOF {
		readErr = nil
	}
	return tail, readErr
}

var _ io.Writer = (*TailBuffer)(nil)
