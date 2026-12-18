package wait

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Every static configuration error in this package must carry the same
// sentinel, so a caller can detect the whole class with one errors.Is. Before
// this, only ForListeningPort did.
func TestAllConfigErrorsShareSentinel(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		strategy string
		run      func() error
	}{
		{
			name:     "ForListeningPort udp",
			strategy: "ForListeningPort",
			run: func() error {
				return ForListeningPort("5353/udp").WaitUntilReady(context.Background(), newFakeTarget())
			},
		},
		{
			name:     "ForHTTP udp",
			strategy: "ForHTTP",
			run: func() error {
				return ForHTTP("/").WithPort("5353/udp").
					WithStartupTimeout(50*time.Millisecond).
					WaitUntilReady(context.Background(), newFakeTarget())
			},
		},
		{
			name:     "ForHTTP malformed",
			strategy: "ForHTTP",
			run: func() error {
				return ForHTTP("/").WithPort("not-a-port").
					WithStartupTimeout(50*time.Millisecond).
					WaitUntilReady(context.Background(), newFakeTarget())
			},
		},
		{
			name:     "ForExec empty command",
			strategy: "ForExec",
			run: func() error {
				return ForExec(nil).WaitUntilReady(context.Background(), newFakeTarget())
			},
		},
		{
			name:     "ForExec empty output substring",
			strategy: "ForExec",
			run: func() error {
				return ForExec([]string{"probe"}).WithOutputContains("").
					WaitUntilReady(context.Background(), newFakeTarget())
			},
		},
		{
			name:     "ForFunc nil function",
			strategy: "ForFunc",
			run: func() error {
				return ForFunc(nil).WaitUntilReady(context.Background(), newFakeTarget())
			},
		},
		{
			name:     "ForHTTP invalid status code",
			strategy: "ForHTTP",
			run: func() error {
				return ForHTTP("/").WithStatusCode(600).
					WaitUntilReady(context.Background(), newFakeTarget())
			},
		},
		{
			name:     "ForSQL empty driver",
			strategy: "ForSQL",
			run: func() error {
				return ForSQL("5432/tcp", "", func(string, int) string { return "" }).
					WaitUntilReady(context.Background(), newFakeTarget())
			},
		},
		{
			name:     "ForLog bad regexp",
			strategy: "ForLog",
			run: func() error {
				return ForLog("[unclosed").AsRegexp().WaitUntilReady(context.Background(), newFakeTarget())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.run()
			if err == nil {
				t.Fatal("want a configuration error")
			}
			if !errors.Is(err, ErrInvalidConfiguration) {
				t.Errorf("err = %v, want ErrInvalidConfiguration", err)
			}
			var configErr *ConfigError
			if !errors.As(err, &configErr) {
				t.Fatalf("err = %T, want *ConfigError", err)
			}
			if configErr.Strategy != tt.strategy {
				t.Errorf("Strategy = %q, want %q", configErr.Strategy, tt.strategy)
			}
			// A configuration error must fail immediately, not after the
			// startup budget.
			if strings.Contains(err.Error(), "timed out") {
				t.Errorf("err = %q, want a fail-fast configuration error", err)
			}
		})
	}
}

// The port grammar is shared with the root package through internal/domain,
// so the two cannot drift. A spec the root parser accepts must be accepted
// here, and one it rejects must be rejected here too.
func TestPortSpecGrammarMatchesSharedParser(t *testing.T) {
	t.Parallel()
	shared := []struct {
		port   string
		accept bool
	}{
		{"6379", true},
		{"6379/tcp", true},
		{"", false},
		{"0", false},
		{"65536", false},
		{"not-a-port", false},
		{"6379/sctp", false},
		{"6379/UDP", false}, // the grammar is case-sensitive
	}
	for _, tt := range shared {
		t.Run(tt.port, func(t *testing.T) {
			err := validateTCPPortSpec("ForListeningPort", tt.port)
			if tt.accept && err != nil {
				t.Errorf("validateTCPPortSpec(%q) = %v, want nil", tt.port, err)
			}
			if !tt.accept && err == nil {
				t.Errorf("validateTCPPortSpec(%q) = nil, want an error", tt.port)
			}
		})
	}
}

// Every validation path must return *ConfigError, not only the strategies
// that build one inline. Before this, invalidConfigf returned a bare
// fmt.Errorf, so errors.As could not recover the type from option and HTTP
// validation failures.
func TestInvalidConfigPathsReturnConfigError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		strategy string
		field    string
		run      func() error
	}{
		{
			name:     "negative startup timeout",
			strategy: "ForLog",
			field:    "startup timeout",
			run: func() error {
				return Validate(ForLog("ready").WithStartupTimeout(-time.Second))
			},
		},
		{
			name:     "negative poll interval",
			strategy: "ForExec",
			field:    "poll interval",
			run: func() error {
				return Validate(ForExec([]string{"true"}).WithPollInterval(-time.Second))
			},
		},
		{
			name:     "empty HTTP method",
			strategy: "ForHTTP",
			field:    "method",
			run: func() error {
				return Validate(ForHTTP("/").WithMethod(""))
			},
		},
		{
			name:     "HTTP path without leading slash",
			strategy: "ForHTTP",
			field:    "path",
			run: func() error {
				return Validate(ForHTTP("health"))
			},
		},
		{
			name:     "HTTP path with control character",
			strategy: "ForHTTP",
			field:    "path",
			run: func() error {
				return Validate(ForHTTP("/health\x01"))
			},
		},
		{
			name:     "invalid HTTP header name",
			strategy: "ForHTTP",
			field:    "header name",
			run: func() error {
				return Validate(ForHTTP("/").WithHeader("X-Test\n", "value"))
			},
		},
		{
			name:     "invalid HTTP header value",
			strategy: "ForHTTP",
			field:    "header value for X-Test",
			run: func() error {
				return Validate(ForHTTP("/").WithHeader("X-Test", "bad\x01value"))
			},
		},
		{
			name:     "empty log pattern",
			strategy: "ForLog",
			field:    "pattern",
			run: func() error {
				return Validate(ForLog(""))
			},
		},
		{
			name:     "zero log occurrence count",
			strategy: "ForLog",
			field:    "occurrence count",
			run: func() error {
				return Validate(ForLog("ready").WithOccurrence(0))
			},
		},
		{
			name:  "nil strategy",
			field: "strategy",
			run: func() error {
				return Validate(nil)
			},
		},
		{
			name:  "declared port spec",
			field: "port specification",
			run: func() error {
				return ValidateWithPorts(ForListeningPort("6379/tcp"), []string{"not-a-port"})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.run()
			if err == nil {
				t.Fatal("want a configuration error")
			}
			if !errors.Is(err, ErrInvalidConfiguration) {
				t.Fatalf("err = %v, want ErrInvalidConfiguration", err)
			}
			var configErr *ConfigError
			if !errors.As(err, &configErr) {
				t.Fatalf("err = %T, want *ConfigError", err)
			}
			if configErr.Strategy != tt.strategy {
				t.Errorf("Strategy = %q, want %q", configErr.Strategy, tt.strategy)
			}
			if configErr.Field != tt.field {
				t.Errorf("Field = %q, want %q", configErr.Field, tt.field)
			}
			if !strings.Contains(err.Error(), configErr.Reason) {
				t.Errorf("err = %q, want reason %q", err, configErr.Reason)
			}
		})
	}
}

// ForLog matches each log line after its terminator is removed, so a pattern
// that requires a newline can never match. Validation rejects it up front
// instead of waiting for the startup timeout.
func TestForLogRejectsRequiredNewlinePatterns(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		strategy Strategy
	}{
		{
			name:     "substring trailing newline",
			strategy: ForLog("ready\n"),
		},
		{
			name:     "substring internal newline",
			strategy: ForLog("ready\nmore"),
		},
		{
			name:     "substring CRLF",
			strategy: ForLog("ready\r\n"),
		},
		{
			name:     "regexp escaped newline",
			strategy: ForLog(`ready\n`).AsRegexp(),
		},
		{
			name:     "regexp actual newline",
			strategy: ForLog("ready\nmore").AsRegexp(),
		},
		{
			name:     "regexp hex newline",
			strategy: ForLog(`ready\x0a`).AsRegexp(),
		},
		{
			name:     "regexp only newline class",
			strategy: ForLog(`[\n]+`).AsRegexp(),
		},
		{
			name:     "regexp captured newline",
			strategy: ForLog(`(\n)`).AsRegexp(),
		},
		{
			name:     "regexp repeated newline",
			strategy: ForLog(`\n+`).AsRegexp(),
		},
		{
			name:     "regexp newline with minimum repetition",
			strategy: ForLog(`\n{2,3}`).AsRegexp(),
		},
		{
			name:     "regexp every alternation branch needs newline",
			strategy: ForLog(`\n|\r?\n`).AsRegexp(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Validate(tt.strategy)
			if err == nil {
				t.Fatal("Validate = nil, want a configuration error")
			}
			if !errors.Is(err, ErrInvalidConfiguration) {
				t.Fatalf("err = %v, want ErrInvalidConfiguration", err)
			}
			var configErr *ConfigError
			if !errors.As(err, &configErr) {
				t.Fatalf("err = %T, want *ConfigError", err)
			}
			if configErr.Strategy != "ForLog" || configErr.Field != "pattern" {
				t.Errorf("Strategy, Field = %q, %q, want ForLog, pattern", configErr.Strategy, configErr.Field)
			}
			if !strings.Contains(configErr.Reason, "newline") {
				t.Errorf("Reason = %q, want a newline explanation", configErr.Reason)
			}
		})
	}
}

// Expressions that mention newlines without requiring one, and patterns with
// carriage returns, can still match a log line and must stay valid.
func TestForLogAcceptsLineCompatiblePatterns(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		strategy Strategy
	}{
		{name: "substring", strategy: ForLog("ready")},
		{name: "substring with tab", strategy: ForLog("ready\tnow")},
		{name: "substring carriage return", strategy: ForLog("ready\r")},
		{name: "regexp whitespace", strategy: ForLog(`ready\s+now`).AsRegexp()},
		{name: "regexp anchors", strategy: ForLog(`^ready$`).AsRegexp()},
		{name: "regexp multiline anchors", strategy: ForLog(`(?m)^ready$`).AsRegexp()},
		{name: "regexp negated newline class", strategy: ForLog(`[^\n]+`).AsRegexp()},
		{name: "regexp alternation", strategy: ForLog(`ready|error`).AsRegexp()},
		{name: "regexp escaped carriage return", strategy: ForLog(`ready\r`).AsRegexp()},
		{name: "regexp optional carriage return", strategy: ForLog(`^ready\r?$`).AsRegexp()},
		{name: "regexp optional CRLF", strategy: ForLog(`ready(?:\r?\n)?`).AsRegexp()},
		{name: "regexp newline in one alternation branch", strategy: ForLog(`ready|\n`).AsRegexp()},
		{name: "regexp star of CRLF class", strategy: ForLog(`ready[\r\n]*`).AsRegexp()},
		{name: "regexp optional newline", strategy: ForLog(`ready\n?`).AsRegexp()},
		{name: "regexp star newline", strategy: ForLog(`ready\n*`).AsRegexp()},
		{name: "regexp zero-minimum repeat newline", strategy: ForLog(`ready\n{0,2}`).AsRegexp()},
		{name: "regexp plus of optional branch", strategy: ForLog(`(?:ready|\n)+`).AsRegexp()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := Validate(tt.strategy); err != nil {
				t.Errorf("Validate = %v, want nil", err)
			}
		})
	}
}

// A rejected header value is not echoed: the field names the header and the
// value stays empty because the value itself is redacted configuration.
func TestHTTPHeaderValueErrorKeepsNameInField(t *testing.T) {
	t.Parallel()
	err := Validate(ForHTTP("/").WithHeader("X-Test", "bad\x01value"))
	var configErr *ConfigError
	if !errors.As(err, &configErr) {
		t.Fatalf("err = %T, want *ConfigError", err)
	}
	if configErr.Field != "header value for X-Test" {
		t.Errorf("Field = %q, want header value for X-Test", configErr.Field)
	}
	if configErr.Value != "" {
		t.Errorf("Value = %q, want empty for a redacted header value", configErr.Value)
	}
	if strings.Contains(err.Error(), "bad") {
		t.Errorf("err = %q, must not echo the header value", err)
	}
}

// hostileValidationStrategy returns a ConfigError that quotes a secret and a
// terminal escape. Validation must render both through the redacting,
// sanitizing diagnostic boundary.
type hostileValidationStrategy struct{ secret string }

func (hostileValidationStrategy) WaitUntilReady(context.Context, Target) error { return nil }

func (s hostileValidationStrategy) DiagnosticValues() []string { return []string{s.secret} }

func (s hostileValidationStrategy) validate() error {
	return &ConfigError{
		Strategy: "ForTest",
		Field:    "field",
		Value:    s.secret,
		Reason:   "rejected \x1b[31m" + s.secret + "\x1b[0m",
	}
}

func TestValidateRedactsAndSanitizesConfigError(t *testing.T) {
	t.Parallel()
	const secret = "validate-secret-value"
	err := Validate(hostileValidationStrategy{secret: secret})
	if err == nil {
		t.Fatal("want a configuration error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("err = %q, must not echo the rejected value", err)
	}
	if strings.ContainsAny(err.Error(), "\x1b\r\n") {
		t.Fatalf("err = %q, contains terminal controls", err)
	}
	var configErr *ConfigError
	if !errors.As(err, &configErr) {
		t.Fatalf("err = %T, want *ConfigError", err)
	}
	if strings.Contains(configErr.Value, secret) || strings.Contains(configErr.Reason, secret) {
		t.Fatalf("ConfigError = %+v, must not expose the rejected value", configErr)
	}
}

func TestValidateRedactsSecretShapedLogPattern(t *testing.T) {
	t.Parallel()
	const secret = "token=validate-regexp-secret["
	err := Validate(ForLog(secret).AsRegexp())
	if err == nil {
		t.Fatal("want a configuration error")
	}
	if strings.Contains(err.Error(), "validate-regexp-secret") {
		t.Fatalf("err = %q, must not echo the rejected pattern", err)
	}
	var configErr *ConfigError
	if !errors.As(err, &configErr) {
		t.Fatalf("err = %T, want *ConfigError", err)
	}
	if strings.Contains(configErr.Value, "validate-regexp-secret") {
		t.Fatalf("ConfigError.Value = %q, must not echo the rejected pattern", configErr.Value)
	}
}

func TestValidateShowsNonSecretLogPattern(t *testing.T) {
	t.Parallel()
	const pattern = "not-a-regexp["
	err := Validate(ForLog(pattern).AsRegexp())
	if err == nil {
		t.Fatal("want a configuration error")
	}
	if !strings.Contains(err.Error(), pattern) {
		t.Fatalf("err = %q, want the rejected pattern", err)
	}
	var configErr *ConfigError
	if !errors.As(err, &configErr) {
		t.Fatalf("err = %T, want *ConfigError", err)
	}
	if configErr.Value != pattern {
		t.Fatalf("ConfigError.Value = %q, want %q", configErr.Value, pattern)
	}
}

// ForAll and ForAny require the container to be running after every child
// succeeds, so a child that waits for the container to stop can never satisfy
// the composite. Validate must reject it statically, at any depth.
func TestValidateRejectsExitWaitStrategiesInComposites(t *testing.T) {
	t.Parallel()
	noop := func(context.Context, Target) error { return nil }
	noExitCheck := ForFunc(noop).WithExitCheck(false)
	tests := []struct {
		name     string
		strategy Strategy
		want     string
	}{
		{
			name:     "ForAll ForExit",
			strategy: ForAll(ForExit()),
			want:     "ForExit",
		},
		{
			name:     "ForAny ForExit",
			strategy: ForAny(ForExit()),
			want:     "ForExit",
		},
		{
			name:     "ForAll nested ForAny ForExit",
			strategy: ForAll(ForAny(ForExit())),
			want:     "ForExit",
		},
		{
			name:     "ForAny nested ForAll ForExit",
			strategy: ForAny(ForAll(ForExit())),
			want:     "ForExit",
		},
		{
			name:     "ForAll ForExit after another child",
			strategy: ForAll(ForHTTP("/"), ForExit()),
			want:     "ForExit",
		},
		{
			name:     "ForAll ForFunc without exit check",
			strategy: ForAll(noExitCheck),
			want:     "ForFunc",
		},
		{
			name:     "ForAny ForFunc without exit check",
			strategy: ForAny(noExitCheck),
			want:     "ForFunc",
		},
		{
			name:     "ForAll nested ForAny ForFunc without exit check",
			strategy: ForAll(ForAny(noExitCheck)),
			want:     "ForFunc",
		},
		{
			name:     "ForAny nested ForAll ForFunc without exit check",
			strategy: ForAny(ForAll(noExitCheck)),
			want:     "ForFunc",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			check := func(t *testing.T, err error) {
				t.Helper()
				if err == nil || !errors.Is(err, ErrInvalidConfiguration) {
					t.Fatalf("error = %v, want ErrInvalidConfiguration", err)
				}
				var configErr *ConfigError
				if !errors.As(err, &configErr) {
					t.Fatalf("error = %T, want *ConfigError", err)
				}
				if configErr.Strategy != tt.want {
					t.Errorf("Strategy = %q, want %q", configErr.Strategy, tt.want)
				}
			}

			check(t, Validate(tt.strategy))

			target := newFakeTarget()
			check(t, tt.strategy.WaitUntilReady(context.Background(), target))
			if got := target.stateCalls.Load(); got != 0 {
				t.Errorf("State calls = %d, want no lifecycle probe", got)
			}
		})
	}
}

func TestValidateAllowsForFuncWithExitCheckInComposite(t *testing.T) {
	t.Parallel()
	noop := func(context.Context, Target) error { return nil }
	for name, strategy := range map[string]Strategy{
		"direct":       ForFunc(noop),
		"explicit":     ForAll(ForFunc(noop).WithExitCheck(true)),
		"nested":       ForAny(ForAll(ForFunc(noop).WithExitCheck(true))),
		"empty ForAll": ForAll(),
	} {
		t.Run(name, func(t *testing.T) {
			if err := Validate(strategy); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
	}
}

// ForAny with no children used to succeed immediately, which hid a slice
// that became empty while a composition was assembled. It is invalid
// configuration, like the other statically broken Wait calls.
func TestValidateRejectsEmptyForAny(t *testing.T) {
	t.Parallel()
	err := Validate(ForAny())
	if err == nil || !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("Validate error = %v, want ErrInvalidConfiguration", err)
	}
	var configErr *ConfigError
	if !errors.As(err, &configErr) {
		t.Fatalf("error = %T, want *ConfigError", err)
	}
	if configErr.Strategy != "ForAny" {
		t.Errorf("Strategy = %q, want ForAny", configErr.Strategy)
	}
	if !strings.Contains(err.Error(), "at least one strategy") {
		t.Errorf("error = %q, want a missing-child reason", err)
	}
}
