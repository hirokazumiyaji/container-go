package diagnostic

import (
	"bytes"
	"strings"
	"unicode/utf8"
)

// maxFoldMarkerLength bounds the marker length accepted by foldMarkerSet.
const maxFoldMarkerLength = 64

// foldMarkerSet matches a fixed list of ASCII markers case-insensitively. It
// indexes markers by their first and last byte so a scan visits only markers
// that can match at the current position instead of retrying every marker for
// every input byte.
type foldMarkerSet struct {
	markers [][]byte
	texts   []string
	lowered [][]byte
	byFirst [256][]int
	byLast  [256][]int
	maxLen  int
}

func newFoldMarkerSet(markers ...string) *foldMarkerSet {
	set := &foldMarkerSet{}
	for _, marker := range markers {
		if marker == "" {
			continue
		}
		original := []byte(marker)
		lowered := make([]byte, len(original))
		for i, c := range original {
			lowered[i] = asciiLowerByte(c)
		}
		index := len(set.markers)
		set.markers = append(set.markers, original)
		set.texts = append(set.texts, marker)
		set.lowered = append(set.lowered, lowered)
		set.byFirst[lowered[0]] = append(set.byFirst[lowered[0]], index)
		set.byLast[lowered[len(lowered)-1]] = append(set.byLast[lowered[len(lowered)-1]], index)
		if len(lowered) > set.maxLen {
			set.maxLen = len(lowered)
		}
	}
	return set
}

func asciiLowerByte(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

func matchFoldMarkerAt(s, marker, lowered []byte) bool {
	if len(s) < len(marker) {
		return false
	}
	for i := 0; i < len(marker); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			return bytes.EqualFold(s[:len(marker)], marker)
		}
		if asciiLowerByte(c) != lowered[i] {
			return false
		}
	}
	return true
}

func matchFoldMarkerStringAt(s string, marker string, lowered []byte) bool {
	if len(s) < len(marker) {
		return false
	}
	for i := 0; i < len(marker); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			return strings.EqualFold(s[:len(marker)], marker)
		}
		if asciiLowerByte(c) != lowered[i] {
			return false
		}
	}
	return true
}

func (m *foldMarkerSet) matchUnicodeAt(s []byte) bool {
	for _, marker := range m.markers {
		if len(marker) <= len(s) && bytes.EqualFold(s[:len(marker)], marker) {
			return true
		}
	}
	return false
}

func (m *foldMarkerSet) containsBytes(s []byte) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			if m.matchUnicodeAt(s[i:]) {
				return true
			}
			continue
		}
		for _, index := range m.byFirst[asciiLowerByte(c)] {
			marker := m.lowered[index]
			n := len(marker)
			if n > len(s)-i {
				continue
			}
			if n > 1 && asciiLowerByte(s[i+1]) != marker[1] {
				continue
			}
			if matchFoldMarkerAt(s[i:], m.markers[index], marker) {
				return true
			}
		}
	}
	return false
}

func (m *foldMarkerSet) containsString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			// Unicode case folding can change byte lengths, so a fixed
			// marker scan is not a safe necessary condition here.
			return true
		}
		for _, index := range m.byFirst[asciiLowerByte(c)] {
			marker := m.lowered[index]
			n := len(marker)
			if n > len(s)-i {
				continue
			}
			if n > 1 && asciiLowerByte(s[i+1]) != marker[1] {
				continue
			}
			if matchFoldMarkerStringAt(s[i:], m.texts[index], marker) {
				return true
			}
		}
	}
	return false
}

// containsNormalizedBytes reports whether the ASCII alphanumeric bytes of s,
// lowercased, contain one of the markers. Identifier parsing strips separators
// before comparing names against the marker list, so normalized matching is
// the necessary condition for those comparisons.
func (m *foldMarkerSet) containsNormalizedBytes(s []byte) bool {
	if m.maxLen == 0 {
		return false
	}
	var ring [maxFoldMarkerLength]byte
	head, size := 0, 0
	for _, c := range s {
		if c >= utf8.RuneSelf {
			return true
		}
		if !isIdentifierByte(c) {
			continue
		}
		lower := asciiLowerByte(c)
		ring[head] = lower
		head++
		if head == m.maxLen {
			head = 0
		}
		if size < m.maxLen {
			size++
		}
		if ringMatch(m, ring[:m.maxLen], head, size, lower) {
			return true
		}
	}
	return false
}

func (m *foldMarkerSet) containsNormalizedString(s string) bool {
	if m.maxLen == 0 {
		return false
	}
	var ring [maxFoldMarkerLength]byte
	head, size := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			return true
		}
		if !isIdentifierByte(c) {
			continue
		}
		lower := asciiLowerByte(c)
		ring[head] = lower
		head++
		if head == m.maxLen {
			head = 0
		}
		if size < m.maxLen {
			size++
		}
		if ringMatch(m, ring[:m.maxLen], head, size, lower) {
			return true
		}
	}
	return false
}

func ringMatch(m *foldMarkerSet, ring []byte, head, size int, last byte) bool {
	for _, index := range m.byLast[last] {
		marker := m.lowered[index]
		if len(marker) > size {
			continue
		}
		if len(marker) > 1 && ringBefore(ring, head, 2) != marker[len(marker)-2] {
			continue
		}
		if ringEndsWith(ring, head, size, marker) {
			return true
		}
	}
	return false
}

// ringBefore returns the byte offset positions before head in a ring.
func ringBefore(ring []byte, head, positions int) byte {
	index := head - positions
	if index < 0 {
		index += len(ring)
	}
	return ring[index]
}

func ringEndsWith(ring []byte, head, size int, marker []byte) bool {
	if len(marker) > size {
		return false
	}
	index := head - 1
	if index < 0 {
		index += len(ring)
	}
	for i := len(marker) - 1; i >= 0; i-- {
		if ring[index] != marker[i] {
			return false
		}
		index--
		if index < 0 {
			index += len(ring)
		}
	}
	return true
}

// secretNameMarkers is a superset of every substring that can make
// isSecretName or isOpaqueName true after identifier normalization. A false
// result is conclusive; a true result still requires the full name check.
var secretNameMarkers = newFoldMarkerSet(
	"pass", "oauth", "auth", "bearer", "cookie", "session", "sid", "jwt",
	"token", "sig", "hmac", "secret", "api", "access", "private", "client",
	"credential", "signature", "pwd", "env", "label", "mount", "volume",
	"filter", "publish", "entrypoint",
)

// secretShapedMarkers covers every keyword alternative in secretShapedRE.
var secretShapedMarkers = newFoldMarkerSet(
	"pass", "secret", "token", "api", "access", "private", "client",
	"credential", "authorization", "signature", "jwt",
)

// structuralCandidateMarkers is a superset of the markers checked by
// isStructuralLine, including the HTTP authorization and JWT prefixes.
var structuralCandidateMarkers = newFoldMarkerSet(
	"pass", "oauth", "auth", "bearer", "cookie", "session", "sid", "jwt",
	"token", "sig", "hmac", "secret", "api", "access", "private", "client",
	"credential", "signature", "pwd", "env", "label", "mount", "volume",
	"filter", "publish", "entrypoint", "basic", "eyj",
)

// structuralMarkers covers the literals isStructuralLine checks directly.
var structuralMarkers = newFoldMarkerSet(
	"bearer ", "basic ", "eyj",
	"--password", "--token", "--secret", "--env", "--label",
	"cookie:", "set-cookie:",
	"password", "passwd", "secret", "token", "api-key", "api_key", "apikey",
	"access-key", "access_key", "accesskey", "private-key", "private_key",
	"privatekey", "client-secret", "client_secret", "clientsecret",
	"credential", "credentials", "authorization", "signature", "jwt",
)

// indexFoldASCII returns the first index of substr in s using ASCII
// case-insensitive folding and a Unicode fallback at non-ASCII bytes. It
// matches bytes.EqualFold semantics for ASCII markers.
func indexFoldASCII(s, substr []byte) int {
	if len(substr) == 0 {
		return 0
	}
	if len(substr) > len(s) {
		return -1
	}
	first := asciiLowerByte(substr[0])
	limit := len(s) - len(substr) + 1
	for i := 0; i < limit; i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			if bytes.EqualFold(s[i:i+len(substr)], substr) {
				return i
			}
			continue
		}
		if asciiLowerByte(c) != first {
			continue
		}
		if matchFoldMarkerPlainAt(s[i:], substr) {
			return i
		}
	}
	return -1
}

func matchFoldMarkerPlainAt(s, marker []byte) bool {
	for i := 0; i < len(marker); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			return bytes.EqualFold(s[:len(marker)], marker)
		}
		if asciiLowerByte(c) != asciiLowerByte(marker[i]) {
			return false
		}
	}
	return true
}

func containsFoldASCII(s, substr []byte) bool {
	return indexFoldASCII(s, substr) >= 0
}

func containsFoldASCIIString(s, substr string) bool {
	if len(substr) == 0 {
		return true
	}
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			// Unicode case folding is handled by the regexp or EqualFold
			// callers; do not let the ASCII fast path skip them.
			return true
		}
	}
	if len(substr) > len(s) {
		return false
	}
	first := asciiLowerByte(substr[0])
	limit := len(s) - len(substr) + 1
	for i := 0; i < limit; i++ {
		if asciiLowerByte(s[i]) != first {
			continue
		}
		if matchFoldMarkerStringPlainAt(s[i:], substr) {
			return true
		}
	}
	return false
}

func matchFoldMarkerStringPlainAt(s, marker string) bool {
	for i := 0; i < len(marker); i++ {
		if asciiLowerByte(s[i]) != asciiLowerByte(marker[i]) {
			return false
		}
	}
	return true
}
