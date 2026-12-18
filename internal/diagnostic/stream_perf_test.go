package diagnostic

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestRedactTailMatchesStreamedTailBeyondWindow(t *testing.T) {
	const defaultLimit = 64 * 1024
	largeValue := "start-" + strings.Repeat("V8kQ2mZx", 64*1024)
	unterminatedPEM := "-----BEGIN PRIVATE KEY-----\n" +
		strings.Repeat("QUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB\n", 50_000)
	cases := []struct {
		name     string
		limit    int
		redactor *Redactor
		input    string
		secrets  []string
	}{
		{
			name:     "normal logs",
			redactor: NewRedactor(),
			input:    normalLogInput(3<<20) + "end visible\n",
		},
		{
			name:     "large structural line followed by short tail",
			redactor: NewRedactor(),
			input:    "token=abc " + strings.Repeat("x", 1900*1024) + "\nend visible\n",
		},
		{
			name:     "large structural line followed by logs",
			limit:    1 << 20,
			redactor: NewRedactor(),
			input:    "--label=hidden " + strings.Repeat("x", 1900*1024) + "\n" + normalLogInput(300*1024) + "end visible\n",
		},
		{
			name:     "single long line",
			redactor: NewRedactor(),
			input:    longLineInput(3<<20) + "\n",
		},
		{
			name:     "structural line crossing window",
			redactor: NewRedactor(),
			input:    normalLogInput(2<<20) + "Authorization: Bearer header-secret-value\n" + normalLogInput(1<<20) + "end visible\n",
			secrets:  []string{"header-secret-value"},
		},
		{
			name:     "unterminated PEM before window",
			redactor: NewRedactor(),
			input:    unterminatedPEM + normalLogInput(512<<10) + "end visible\n",
		},
		{
			name:     "known value before window",
			redactor: NewContextRedactor("known-secret-value-1234567890"),
			input:    "known-secret-value-1234567890\n" + normalLogInput(3<<20) + "end visible\n",
			secrets:  []string{"known-secret-value-1234567890"},
		},
		{
			name:     "known value crossing window",
			redactor: NewContextRedactor(largeValue),
			input:    normalLogInput(2<<20) + largeValue + "end visible\n",
			secrets:  []string{strings.Repeat("V8kQ2mZx", 16)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			limit := tc.limit
			if limit == 0 {
				limit = defaultLimit
			}
			var full bytes.Buffer
			if err := tc.redactor.RedactReader(&full, strings.NewReader(tc.input)); err != nil {
				t.Fatalf("RedactReader: %v", err)
			}
			fullOutput := full.String()
			want := fullOutput
			if len(want) > limit {
				want = want[len(want)-limit:]
			}
			tail, err := tc.redactor.RedactTail(strings.NewReader(tc.input), limit)
			if err != nil {
				t.Fatalf("RedactTail: %v", err)
			}
			if len(tail) > limit {
				t.Fatalf("tail length = %d, want <= %d", len(tail), limit)
			}
			if tail != want {
				t.Fatalf("RedactTail differs from trailing RedactReader output (len %d, want %d)", len(tail), len(want))
			}
			for _, secret := range tc.secrets {
				if strings.Contains(tail, secret) {
					t.Fatalf("tail contains secret %q", secret)
				}
			}
		})
	}
}

func TestRedactTailReturnsSafeSuffixWhenRetainedWindowShrinks(t *testing.T) {
	const limit = 64 * 1024
	const password = "ZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZ"
	line := "https://user:" + strings.Repeat(password, 16) + "@example.test\n"
	input := strings.Repeat(line, 4000)
	r := NewRedactor()

	var full bytes.Buffer
	if err := r.RedactReader(&full, strings.NewReader(input)); err != nil {
		t.Fatalf("RedactReader: %v", err)
	}
	fullOutput := full.String()

	tail, err := r.RedactTail(strings.NewReader(input), limit)
	if err != nil {
		t.Fatalf("RedactTail: %v", err)
	}
	if len(tail) > limit {
		t.Fatalf("tail length = %d, want <= %d", len(tail), limit)
	}
	if strings.Contains(tail, password) {
		t.Fatal("tail leaked URL password")
	}
	if !strings.HasSuffix(fullOutput, tail) {
		t.Fatal("tail is not a suffix of the streamed full output")
	}
	if !strings.Contains(tail, "https://user:[REDACTED]@example.test") {
		t.Fatalf("tail lost redacted URL line: %q", tail[max(0, len(tail)-64):])
	}
}

func TestSecretHeaderLineMatchesHeaderRegex(t *testing.T) {
	lines := []string{
		"Authorization: Bearer value",
		"proxy-authorization: value",
		"Cookie: session=value",
		"Set-Cookie: session=value",
		"x-auth-token: value",
		"password: value",
		"foo: bar",
		"foo: bar Authorization: Bearer value",
		" foo: bar",
		"  Authorization : value",
		"first\nAuthorization: Bearer value",
		"foo\r\nAuthorization: Bearer value",
		"--authorization: value",
		"Authorization_x: value",
		"x_authorization: value",
		"Author: value",
		"authorization-token: value",
		"tokenizer: value",
		"plain line",
		"no colon",
		"Set-Cookie",
		"a b Authorization : value",
		"Authorization :\tvalue",
		"\tCookie: value",
	}
	for _, line := range lines {
		match := headerRE.FindStringSubmatch(line)
		want := len(match) == 4 && isSecretHeader(match[2])
		if got := secretHeaderLine([]byte(line)); got != want {
			t.Errorf("secretHeaderLine(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestRedactTailLongLinePerformance(t *testing.T) {
	if testing.Short() {
		t.Skip("performance regression guard skipped in short mode")
	}
	const limit = 1 << 20
	const budget = 1500 * time.Millisecond
	for _, tc := range []struct {
		name  string
		input string
	}{
		{"2 MiB single line", longLineInput(2 << 20)},
		{"2 MiB normal logs", normalLogInput(2 << 20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var best time.Duration
			for run := 0; run < 3; run++ {
				start := time.Now()
				tail, err := NewRedactor().RedactTail(strings.NewReader(tc.input), limit)
				elapsed := time.Since(start)
				if err != nil {
					t.Fatalf("RedactTail: %v", err)
				}
				if len(tail) != limit {
					t.Fatalf("tail length = %d, want %d", len(tail), limit)
				}
				if best == 0 || elapsed < best {
					best = elapsed
				}
			}
			if best > budget {
				t.Fatalf("RedactTail took %v for %s, budget %v", best, tc.name, budget)
			}
		})
	}
}

func TestLongLineSecretNearEndIsRedacted(t *testing.T) {
	const secret = "longline-secret-value"
	for _, prefix := range []int{
		streamChunkSize - 8, streamChunkSize, streamChunkSize + 8,
		2*streamChunkSize - 8, 2 * streamChunkSize,
	} {
		input := strings.Repeat("A", prefix) + " password=" + secret + "\nend visible\n"
		r := NewRedactor()
		var full bytes.Buffer
		if err := r.RedactReader(&full, strings.NewReader(input)); err != nil {
			t.Fatalf("prefix %d: RedactReader: %v", prefix, err)
		}
		if strings.Contains(full.String(), secret) {
			t.Fatalf("prefix %d: streamed output leaked secret", prefix)
		}
		tail, err := r.RedactTail(strings.NewReader(input), 64*1024)
		if err != nil {
			t.Fatalf("prefix %d: RedactTail: %v", prefix, err)
		}
		if strings.Contains(tail, secret) {
			t.Fatalf("prefix %d: tail leaked secret", prefix)
		}
		if !strings.Contains(tail, "end visible") {
			t.Fatalf("prefix %d: tail lost the final visible line", prefix)
		}
	}
}

func newDeferredTailProcessor(t *testing.T, r *Redactor, limit int) *streamProcessor {
	t.Helper()
	p := newStreamProcessor(r, 0, nil)
	if p.configErr != nil {
		t.Fatalf("newStreamProcessor: %v", p.configErr)
	}
	p.deferRaw = true
	p.deferWindow = limit + p.overlap
	p.deferLimit = limit
	return p
}

// TestRedactTailDeferredRawChunkShrinksBelowWindow covers the production
// 1 MiB case: a raw chunk larger than the deferred window is redacted down to
// fewer bytes than the window. Slicing it without clamping panicked inside
// appendDeferred.
func TestRedactTailDeferredRawChunkShrinksBelowWindow(t *testing.T) {
	const limit = 1 << 20
	// 768 KiB secret; its base64 form is exactly 1 MiB and sets the stream
	// overlap, so a raw chunk over 2 MiB is larger than the defer window.
	secret := strings.Repeat("0123456789abcdef", 48*1024)
	encoded := base64.StdEncoding.EncodeToString([]byte(secret))
	if len(encoded) != limit {
		t.Fatalf("base64 secret length = %d, want %d", len(encoded), limit)
	}
	p := newDeferredTailProcessor(t, NewContextRedactor(secret), limit)
	if p.overlap != limit {
		t.Fatalf("stream overlap = %d, want %d", p.overlap, limit)
	}
	raw := encoded + strings.Repeat("x", 1200*1024)
	if len(raw) <= p.deferWindow {
		t.Fatalf("raw chunk length = %d, want > defer window %d", len(raw), p.deferWindow)
	}
	p.emitSafe(raw)
	tail := p.deferredTail()
	if len(tail) != limit {
		t.Fatalf("tail length = %d, want %d", len(tail), limit)
	}
	if strings.Contains(tail, encoded[:64]) || strings.Contains(tail, secret[:64]) {
		t.Fatal("tail leaked the registered secret")
	}
}

// TestRedactTailDeferredSmallLimitURLCredentials covers a small limit with a
// large raw URL-credential chunk whose redacted form is shorter than the
// deferred window.
func TestRedactTailDeferredSmallLimitURLCredentials(t *testing.T) {
	const limit = 1024
	const password = "ZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZ"
	line := "https://user:" + strings.Repeat(password, 16) + "@example.test\n"
	raw := strings.Repeat(line, 2000)
	p := newDeferredTailProcessor(t, NewRedactor(), limit)
	if len(raw) <= p.deferWindow {
		t.Fatalf("raw chunk length = %d, want > defer window %d", len(raw), p.deferWindow)
	}
	p.emitSafe(raw)
	tail := p.deferredTail()
	if len(tail) != limit {
		t.Fatalf("tail length = %d, want %d", len(tail), limit)
	}
	if strings.Contains(tail, password) {
		t.Fatal("tail leaked URL password")
	}
	if !strings.Contains(tail, "https://user:[REDACTED]@example.test") {
		t.Fatalf("tail lost redacted URL line: %q", tail[max(0, len(tail)-64):])
	}
}
