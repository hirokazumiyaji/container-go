package container

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/wait"
)

func TestRunCLIErrorUsesRedactedArgsAndStderr(t *testing.T) {
	const (
		envSecret    = "run-env-password"
		commandToken = "run-command-token"
		labelSecret  = "run-label-password"
		stderrToken  = "run-stderr-token"
	)
	f := newTestRunner()
	f.failPrefix = "run"
	f.failStderr = "password=" + envSecret + " token=" + stderrToken + "\x1b[31m\r\n"

	opts := []Option{
		WithName("myctr"), withRunner(f), withEngine(appleEngine{}),
		WithCmd("server", commandToken),
		WithLabels(map[string]string{"com.example.password": labelSecret}),
	}
	secrets := []string{commandToken, labelSecret, stderrToken}
	if envFileLocksSupported {
		opts = append(opts, WithEnv(map[string]string{"PASSWORD": envSecret}))
		secrets = append(secrets, envSecret)
	}

	_, err := Run(context.Background(), "redis:7-alpine", opts...)
	if err == nil {
		t.Fatal("want CLI error")
	}
	got := err.Error()
	for _, secret := range secrets {
		if strings.Contains(got, secret) {
			t.Errorf("error = %q, contains secret %q", got, secret)
		}
	}
	if strings.ContainsAny(got, "\x1b\r\n") {
		t.Errorf("error = %q, contains terminal control characters", got)
	}
	var cliErr *CLIError
	if !errors.As(err, &cliErr) {
		t.Fatal("errors.As did not find *CLIError")
	}
	if strings.Contains(cliErr.Error(), commandToken) {
		t.Errorf("errors.As CLIError.Error() = %q, contains command secret", cliErr.Error())
	}
	if strings.Contains(cliErr.RawError(), commandToken) {
		t.Errorf("RawError() = %q, contains command secret", cliErr.RawError())
	}
}

func TestRunWaitDiagnosticsRedactCallerSecretsAndControlCharacters(t *testing.T) {
	const (
		envSecret    = "env-password-value"
		commandToken = "cmd-token-value"
		labelSecret  = "label-secret-value"
		stderrSecret = "stderr-secret-value"
	)
	f := newTestRunner()
	logs := &stdoutRunner{
		fakeRunner: f,
		stdout: "starting\n" +
			"PASSWORD=" + envSecret + "\n" +
			"token=" + commandToken + "\x1b[31mred\x1b[0m\r\n" +
			"stderr=" + stderrSecret + "\n" +
			"label=" + labelSecret,
	}
	strategy := &recordingStrategy{err: errors.New("not ready\x1b[2J\r\n")}

	opts := []Option{
		WithName("myctr"), withRunner(logs), withEngine(appleEngine{}),
		WithCmd("server", commandToken),
		WithLabels(map[string]string{"com.example.token": labelSecret}),
		WithWaitStrategy(strategy),
	}
	secrets := []string{commandToken, labelSecret, stderrSecret}
	if envFileLocksSupported {
		opts = append(opts, WithEnv(map[string]string{"PASSWORD": envSecret}))
		secrets = append(secrets, envSecret)
	}

	_, err := Run(context.Background(), "redis:7-alpine", opts...)
	if err == nil {
		t.Fatal("want wait error")
	}
	got := err.Error()
	for _, secret := range secrets {
		if strings.Contains(got, secret) {
			t.Errorf("error = %q, contains secret %q", got, secret)
		}
	}
	if strings.ContainsAny(got, "\x1b\r\n") {
		t.Errorf("error = %q, contains terminal control characters", got)
	}
	if !strings.Contains(got, "container logs") {
		t.Errorf("error = %q, want redacted log tail", got)
	}
}

func TestRunRejectsOptionValuesWithoutEchoingThem(t *testing.T) {
	cases := []struct {
		name   string
		secret string
		option Option
	}{
		{"environment value", "rejected-env-secret", WithEnv(map[string]string{"PASSWORD": "rejected-env-secret\n"})},
		{"memory", "rejected-memory-secret", WithMemory("rejected-memory-secret")},
		{"file path", "rejected-file-secret", WithFiles(File{ContainerPath: "rejected-file-secret"})},
		{"pull policy", "", WithPullPolicy(PullPolicy(99))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newTestRunner()
			_, err := Run(context.Background(), "redis:7-alpine", tc.option, withRunner(f), withEngine(appleEngine{}))
			if err == nil {
				t.Fatal("want validation error")
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Errorf("error = %q, echoes rejected value %q", err, tc.secret)
			}
			var validation *ValidationError
			if !errors.As(err, &validation) || !errors.Is(err, ErrInvalidOption) {
				t.Fatalf("error = %T %v, want typed validation error", err, err)
			}
		})
	}
}

func TestRunCustomOptionErrorIsValueFreeAtPublicBoundary(t *testing.T) {
	const secret = "custom-option-secret-117"
	badOption := Option(func(*config) error { return errors.New("rejected " + secret) })
	f := newTestRunner()
	_, err := Run(context.Background(), "redis:7-alpine", badOption, withRunner(f), withEngine(appleEngine{}))
	if err == nil {
		t.Fatal("want option error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error = %q, contains custom option value", err)
	}
	if !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("error = %v, want ErrInvalidOption", err)
	}
}

func TestRunWaitDiagnosticsCarryHTTPHeaderBasicAuthPatternExecAndPort(t *testing.T) {
	const (
		header   = "wait-header-117"
		password = "wait-password-117"
		pattern  = "wait-pattern-ready-117"
		command  = "wait-command-117"
		port     = "6553/tcp"
	)
	f := newTestRunner()
	logs := &stdoutRunner{fakeRunner: f, stdout: "header=" + header + " password=" + password + " pattern=" + pattern + " command=" + command + " port=" + port + "\n"}
	strategy := wait.ForAll(
		wait.ForHTTP("/private-health").WithPort("8080/tcp").WithHeader("X-Private", header).WithBasicAuth("user", password).WithStartupTimeout(20*time.Millisecond).WithPollInterval(time.Millisecond),
		wait.ForLog(pattern).WithStartupTimeout(20*time.Millisecond).WithPollInterval(time.Millisecond),
		wait.ForExec([]string{"tool", command}).WithStartupTimeout(20*time.Millisecond).WithPollInterval(time.Millisecond),
		wait.ForListeningPort(port).WithStartupTimeout(20*time.Millisecond).WithPollInterval(time.Millisecond),
	)
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("diag-wait-117"), WithExposedPorts("8080/tcp", port), withRunner(logs), withEngine(appleEngine{}), WithWaitStrategy(strategy))
	if err == nil {
		t.Fatal("want wait error")
	}
	got := err.Error()
	for _, secret := range []string{header, password, command} {
		if strings.Contains(got, secret) {
			t.Errorf("error = %q, contains wait context %q", got, secret)
		}
	}
	for _, metadata := range []string{"diag-wait-117", pattern, port} {
		if !strings.Contains(got, metadata) {
			t.Errorf("error = %q, want wait metadata %q", got, metadata)
		}
	}
	if !strings.Contains(got, "container logs") {
		t.Errorf("error = %q, want log tail", got)
	}
}

func TestReuseWaitKeepsLogPatternDiagnostic(t *testing.T) {
	const pattern = "reuse-wait-pattern-117"
	logs := &reuseLogsRunner{
		reuseCreateRunner: newReuseCreateRunner(),
		stdout:            "pattern=" + pattern + "\n",
	}
	strategy := wait.ForLog(pattern).WithStartupTimeout(20 * time.Millisecond).WithPollInterval(time.Millisecond)
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("diag-reuse-117"), WithReuse(), withRunner(logs), withEngine(appleEngine{}), WithWaitStrategy(strategy))
	if err == nil {
		t.Fatal("want reuse wait error")
	}
	if !strings.Contains(err.Error(), `wait for log "`+pattern+`"`) {
		t.Fatalf("reuse error = %q, want the log pattern", err)
	}
}

func TestRunWaitFailureKeepsGeneratedContainerName(t *testing.T) {
	f := newTestRunner()
	logs := &stdoutRunner{fakeRunner: f, stdout: "starting\n"}
	_, err := Run(context.Background(), "redis:7-alpine",
		withRunner(logs), withEngine(appleEngine{}),
		WithWaitStrategy(&recordingStrategy{err: errors.New("not ready")}))
	if err == nil {
		t.Fatal("want wait error")
	}
	runCall := f.callWith("run")
	name := ""
	for i, arg := range runCall {
		if arg == "--name" && i+1 < len(runCall) {
			name = runCall[i+1]
			break
		}
	}
	if !strings.HasPrefix(name, "containergo-") {
		t.Fatalf("generated container name = %q, want a containergo- name", name)
	}
	if !strings.Contains(err.Error(), "container "+name+" failed to become ready") {
		t.Fatalf("error = %q, want the generated container name", err)
	}
}

func TestRunWaitValidationErrorKeepsOptionAndValue(t *testing.T) {
	f := newTestRunner()
	_, err := Run(context.Background(), "redis:7-alpine",
		WithName("myctr"), WithPullPolicy(PullNever),
		WithWaitStrategy(wait.ForHTTP("/").WithPort("http")),
		withRunner(f), withEngine(appleEngine{}))
	if err == nil {
		t.Fatal("want wait validation error")
	}
	var validation *ValidationError
	if !errors.As(err, &validation) {
		t.Fatalf("error = %T %v, want *ValidationError", err, err)
	}
	if validation.Option != "WithWaitStrategy" || validation.Field != "WithWaitStrategy" || validation.Value != nil {
		t.Fatalf("validation metadata = %#v, want WithWaitStrategy/nil", validation)
	}
	var configErr *wait.ConfigError
	if !errors.As(err, &configErr) {
		t.Fatalf("error = %v, want *wait.ConfigError", err)
	}
	if configErr.Strategy != "ForHTTP" || configErr.Field != "port specification" || configErr.Value != "http" {
		t.Fatalf("ConfigError = %+v, want the invalid port value", configErr)
	}
	if got := err.Error(); !strings.Contains(got, `"http"`) || !strings.Contains(got, "port must be 1-65535") {
		t.Fatalf("error = %q, want the invalid port and reason", got)
	}
}

func TestConfigDiagnosticShortValuesMatchAtBoundaries(t *testing.T) {
	t.Parallel()
	cfg := newConfig()
	cfg.eng = appleEngine{}
	if err := WithEnv(map[string]string{"DEBUG": "1", "MODE": "on"})(cfg); err != nil {
		t.Fatal(err)
	}
	const text = "connection option 1 on shutdown"
	const want = "connection option [REDACTED] [REDACTED] shutdown"
	if got := cfg.diagnosticRedactor().Text(text); got != want {
		t.Fatalf("config redactor Text() = %q, want %q", got, want)
	}
}

func TestConfigMetadataValuesMatchAtTokenBoundaries(t *testing.T) {
	t.Parallel()
	cfg := newConfig()
	cfg.eng = appleEngine{}
	for _, opt := range []Option{
		WithEntrypoint("node"),
		WithUser("root"),
		WithWorkDir("/srv/app"),
		WithNetwork("host"),
	} {
		if err := opt(cfg); err != nil {
			t.Fatalf("option: %v", err)
		}
	}
	redactor := cfg.diagnosticRedactor()
	for _, tc := range []struct {
		input string
		want  string
	}{
		{"nodejs node", "nodejs [REDACTED]"},
		{"rootless root", "rootless [REDACTED]"},
		{"/srv/application /srv/app", "/srv/application [REDACTED]"},
		{"localhost host", "localhost [REDACTED]"},
	} {
		if got := redactor.Text(tc.input); got != tc.want {
			t.Errorf("Text(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestReuseWaitFailureRedactsDeclaredEnvSecrets(t *testing.T) {
	if !envFileLocksSupported {
		t.Skip("secure environment files are unavailable on this platform")
	}
	const secret = "reuse-env-7f3a9c234"
	f := &reuseLogsRunner{
		reuseCreateRunner: newReuseCreateRunner(),
		stdout:            "starting\n" + secret + "\n",
	}
	cfg := newConfig()
	for _, opt := range []Option{
		WithName("diag-reuse-env-234"), WithReuse(),
		WithEnv(map[string]string{"PASSWORD": secret}),
		withRunner(f), withEngine(appleEngine{}),
		WithWaitStrategy(&recordingStrategy{err: errors.New("never became ready")}),
	} {
		if err := opt(cfg); err != nil {
			t.Fatalf("option: %v", err)
		}
	}
	// Call the reuse path directly: Run's deferred boundary redacts every
	// creation error, which would hide a handle that lost its matcher.
	_, err := reuseRun(context.Background(), "redis:7-alpine", cfg)
	if err == nil {
		t.Fatal("want reuse wait error")
	}
	got := err.Error()
	if strings.Contains(got, secret) {
		t.Fatalf("reuse wait error = %q, contains declared environment secret", got)
	}
	if !strings.Contains(got, "container logs") {
		t.Fatalf("reuse wait error = %q, want log tail", got)
	}
	if !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("reuse wait error = %q, want the log tail redacted", got)
	}
}

// reuseLogsRunner creates a reuse container like reuseCreateRunner and
// answers log-tail reads with fixed output.
type reuseLogsRunner struct {
	*reuseCreateRunner
	stdout string
}

func (r *reuseLogsRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	if args[0] == "logs" {
		r.mu.Lock()
		r.calls = append(r.calls, args)
		r.mu.Unlock()
		return []byte(r.stdout), nil, nil
	}
	return r.reuseCreateRunner.Run(ctx, args...)
}

func TestLogTailRedactsBeforeFinalTruncation(t *testing.T) {
	t.Parallel()
	const secret = "tail-boundary-secret-117"
	data := strings.Repeat("a", logTailLimit-4) + secret + strings.Repeat("b", 128)
	runner := &fixedTailRunner{data: []byte(data)}
	ctr := &Container{id: "diag-tail", runner: runner, eng: appleEngine{}, creation: "0123456789abcdef", diagnosticRedactorValue: newDiagnosticMatcher([]string{secret})}
	got, err := ctr.logTailWithError(context.Background())
	if err != nil {
		t.Fatalf("logTailWithError: %v", err)
	}
	if len(got) > logTailLimit {
		t.Fatalf("tail length = %d, want <= %d", len(got), logTailLimit)
	}
	if strings.Contains(got, secret) || strings.Contains(got, secret[4:]) {
		t.Fatalf("tail = %q, contains a split secret", got)
	}
}

func TestContainerUsesBoundedHashedDiagnosticMatcher(t *testing.T) {
	const secret = "handle-lifetime-secret-117"
	// Use a label rather than WithEnv so the handle-lifetime check also runs
	// on Windows, where secure environment files are unsupported.
	ctr := runTestContainer(t, newTestRunner(), WithLabels(map[string]string{"com.example.token": secret}))
	if ctr.diagnosticRedactorValue == nil {
		t.Fatal("handle did not retain a diagnostic matcher")
	}
	if strings.Contains(ctr.diagnosticRedactor().Text(secret), secret) {
		t.Fatal("hashed handle matcher failed to redact its value")
	}
	if err := ctr.Terminate(context.Background()); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if ctr.diagnosticRedactorValue != nil {
		t.Fatal("Terminate did not clear diagnostic matcher references")
	}
}

func TestRunProbeFailureRetainsTypedChains(t *testing.T) {
	f := &classifiedRunner{fakeRunner: newTestRunner()}
	_, err := Run(context.Background(), "redis:7-alpine", WithName("diag-system-117"), WithAllowMutableImageTag(), withRunner(f), withEngine(appleEngine{}))
	if errors.Is(err, ErrSystemNotRunning) {
		t.Fatalf("error = %v, probe did not prove backend unavailability", err)
	}
	var cliErr *CLIError
	if !errors.As(err, &cliErr) {
		t.Fatal("errors.As did not find original CLIError")
	}
	if strings.Contains(cliErr.Error(), "original-secret") || strings.Contains(cliErr.Stderr, "original-secret") {
		t.Fatalf("errors.As CLIError is not redacted: %q", cliErr.Error())
	}
	if strings.Contains(cliErr.RawError(), "original-secret") {
		t.Fatalf("RawError() = %q, contains raw original", cliErr.RawError())
	}
}

type classifiedRunner struct{ *fakeRunner }

func (r *classifiedRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	switch args[0] {
	case "image":
		return []byte(`[{"reference":"redis:7-alpine"}]`), nil, nil
	case "run":
		return nil, nil, &cli.CLIError{Args: args, Stderr: "original-secret", ExitCode: 1}
	case "system":
		return nil, nil, &cli.CLIError{Args: args, Stderr: "probe-secret", ExitCode: 1}
	default:
		return r.fakeRunner.Run(ctx, args...)
	}
}

type fixedTailRunner struct{ data []byte }

func (r *fixedTailRunner) Run(context.Context, ...string) ([]byte, []byte, error) {
	return r.data, nil, nil
}
