package container

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

// ExecOption configures Exec.
type ExecOption func(*execConfig) error

// defaultExecTimeout is a var so tests can shorten the public Exec
// deadline without waiting for the production default.
var defaultExecTimeout = 30 * time.Second

type execConfig struct {
	env        map[string]string
	user       string
	workdir    string
	timeout    time.Duration
	timeoutSet bool
	maxBytes   int64
	stderr     io.Writer
	stdin      io.Reader
}

// WithExecTimeout sets an upper bound for one Exec invocation. A
// positive d and the caller's deadline are combined, with the earlier
// deadline winning. The default is 30 seconds. A zero value disables
// only the library default for deliberately long-running commands;
// callers should then pass a cancellable context.
func WithExecTimeout(d time.Duration) ExecOption {
	return func(c *execConfig) error {
		if d < 0 {
			return validationErrorf("WithExecTimeout", d, "exec timeout must not be negative, got %v", d)
		}
		c.timeout = d
		c.timeoutSet = true
		return nil
	}
}

// WithExecMaxBytes caps the combined stdout+stderr retained by Exec or
// forwarded by ExecTo. It keeps the prefix observed from the CLI, not a
// byte tail. When WithExecStderr is also set, the limit bounds only stdout
// because stderr is delivered directly to that writer. The limit must be
// positive; leaving the option unset keeps the historical full-output
// behavior. The two streams are merged in arrival order unless stderr is
// separated.
func WithExecMaxBytes(maxBytes int64) ExecOption {
	return func(c *execConfig) error {
		if maxBytes <= 0 {
			return validationErrorf("WithExecMaxBytes", maxBytes, "exec MaxBytes must be greater than zero, got %d", maxBytes)
		}
		c.maxBytes = maxBytes
		return nil
	}
}

// WithExecStderr delivers the exec'd process's stderr to w instead of
// combining it with stdout. Exec then returns only stdout, so a command that
// writes data to stdout and warnings to stderr can be parsed without stripping
// the warnings. ExecTo streams stdout to its output writer and stderr to w.
// WithExecMaxBytes bounds stdout in this mode. A nil writer is rejected.
//
// When ExecTo's output and w are the same comparable writer value (typically
// the same pointer), writes are serialized so the caller's Write is not called
// concurrently. Distinct wrapper values and non-comparable dynamic types are
// not detected as the same writer and are not serialized.
//
// A write failure from w is returned as ErrOutputDelivery together with the
// command result, following the same sink contract as ExecTo.
func WithExecStderr(w io.Writer) ExecOption {
	return func(c *execConfig) error {
		if nilWriter(w) {
			return validationErrorf("WithExecStderr", nil, "stderr writer cannot be nil")
		}
		c.stderr = w
		return nil
	}
}

// WithExecStdin attaches r to the exec'd process's standard input and adds the
// backend's interactive flag to the exec argv, so commands such as psql,
// mysql, and redis-cli --pipe can read a dump from the caller instead of a
// temporary file. The reader is consumed until EOF or until the command
// exits. A nil or typed-nil reader is rejected as a validation error.
//
// Exec and ExecTo need a runner that implements StdinRunner. ExecRunner
// implements it, wrappers that embed ExecRunner inherit it, and a custom
// runner may implement it directly. A runner without that capability is
// rejected with ErrUnsupportedCapability before the backend is invoked. The
// child process is always terminated and reaped when the command exits or the
// context is cancelled.
//
// A non-EOF failure from r is returned with the command result, even when the
// command still exits successfully, because the command received truncated
// input.
//
// The caller owns the input contract: r must either reach EOF or implement
// io.Closer with a Close that unblocks a pending Read. On completion or
// cancellation the child's stdin pipe and a closable r are closed, and a
// closable reader's copy is awaited for a short grace period. Go cannot
// interrupt a Read
// on a non-closable reader, so a reader that stays blocked leaves its copy
// goroutine until the Read returns; that pending read does not delay Exec's
// result or keep the child alive.
func WithExecStdin(r io.Reader) ExecOption {
	return func(c *execConfig) error {
		if nilReader(r) {
			return validationErrorf("WithExecStdin", nil, "stdin reader cannot be nil")
		}
		c.stdin = r
		return nil
	}
}

// WithExecEnv sets environment variables for the exec'd process, passed via a
// temporary env file. It uses the same key and value validation as WithEnv and
// the same per-platform secret storage (Unix modes, Windows DACL).
func WithExecEnv(env map[string]string) ExecOption {
	return func(c *execConfig) error {
		for _, k := range sortedKeys(env) {
			v := env[k]
			if err := validateEnvironmentEntry("WithExecEnv", "exec environment variable", k, v); err != nil {
				return err
			}
			if len(v) > cli.MaxStreamOverlap || !cli.StreamValueFits(v) {
				return invalidOption("exec environment variable", "value is too large to redact safely from streamed diagnostics")
			}
		}
		for k, v := range env {
			c.env[k] = v
		}
		return nil
	}
}

// WithExecUser sets the user for the exec'd process.
func WithExecUser(u string) ExecOption {
	return func(c *execConfig) error {
		if !userRE.MatchString(u) {
			return validationErrorf("WithExecUser", u, "invalid exec user %q", u)
		}
		c.user = u
		return nil
	}
}

// WithExecWorkDir sets the working directory for the exec'd process.
func WithExecWorkDir(dir string) ExecOption {
	return func(c *execConfig) error {
		if !strings.HasPrefix(dir, "/") || strings.ContainsAny(dir, "\r\n\x00") || !utf8.ValidString(dir) {
			return validationErrorf("WithExecWorkDir", dir,
				"exec working directory %q must be an absolute path without control characters or invalid UTF-8", dir)
		}
		c.workdir = dir
		return nil
	}
}

func withExecTimeout(ctx context.Context, cfg *execConfig) (context.Context, context.CancelFunc) {
	if cfg.timeoutSet {
		if cfg.timeout == 0 {
			return ctx, func() {}
		}
		// WithTimeout preserves the earlier deadline when ctx already
		// has one, while still bounding a caller that supplied a later
		// deadline.
		return context.WithTimeout(ctx, cfg.timeout)
	}
	return withDefaultTimeout(ctx, cfg.timeout)
}

// Exec runs a command in the container and returns its exit code and
// combined output. A non-zero exit code is a result, not an error. When
// the backend or the context fails, the reader still contains whatever
// stdout and stderr the command produced before the failure; callers
// should read it even when err is non-nil. If the CLI reports an exit
// status, that status is returned alongside the classified error.
// When a context error terminates the local CLI, Exec returns an
// ExecTerminationError even if the operating system represents the killed
// process with a normal exit status. The backend-side process may still be
// running because neither supported CLI exposes a common exec-instance kill.
//
// Output is fully retained unless WithExecMaxBytes is supplied. A bounded
// reader holds the prefix of the combined output and reports truncation
// through ErrOutputTruncated and TruncationReporter. WithExecStderr keeps
// stderr out of the returned reader and delivers it to the supplied writer.
// Error messages redact the command arguments and accepted environment values.
func (c *Container) Exec(ctx context.Context, cmd []string, opts ...ExecOption) (int, io.Reader, error) {
	code, output, _, err := c.execute(ctx, cmd, opts, nil, false)
	return code, output, err
}

// ExecTo runs a command and streams its combined stdout+stderr to output
// while the command is running. WithExecMaxBytes applies a hard prefix
// limit to that stream; bytes beyond it are drained and discarded. The
// returned stats count all bytes observed, not just bytes forwarded. A
// sink failure is returned together with the CLI's terminal error, if
// any, and is never reported as a successful exit. Timeout, cancellation,
// and classification behave as they do for Exec. WithExecStderr sends
// stderr to its writer instead; the stats still count both streams.
func (c *Container) ExecTo(ctx context.Context, cmd []string, output io.Writer, opts ...ExecOption) (int, OutputStats, error) {
	if nilWriter(output) {
		return 0, OutputStats{}, validationErrorf("ExecTo", output, "output writer cannot be nil")
	}
	code, _, stats, err := c.execute(ctx, cmd, opts, output, true)
	return code, stats, err
}

// execute implements Exec and ExecTo. When streaming is true, output
// receives the CLI's streams and the returned reader is empty; otherwise
// the output is captured and returned as a reader.
func (c *Container) execute(ctx context.Context, cmd []string, opts []ExecOption, out io.Writer, streaming bool) (exitCode int, output io.Reader, stats OutputStats, retErr error) {
	// Exec command lines and environment values may carry credentials.
	// Every error leaving this method, including verification, environment
	// file, streamed-output, and classification failures, must therefore
	// pass the container's diagnostic redactor with the exec values known
	// at the point of failure. cfg is mutated by the option loop below, so
	// the deferred closure sees exactly the accepted configuration.
	cfg := &execConfig{env: map[string]string{}, timeout: defaultExecTimeout}
	defer func() {
		if retErr != nil {
			values, boundary := execDiagnosticValues(cfg, cmd)
			retErr = c.redactErrorWithBoundary(retErr, boundary, values...)
		}
	}()
	if err := applyExecOptions(cmd, opts, cfg); err != nil {
		return 0, nil, OutputStats{}, err
	}
	// Stdin is an optional runner capability. Reject it before any backend
	// operation so an unsupported custom runner costs no inspect or exec.
	if cfg.stdin != nil {
		if _, ok := c.runner.(cli.StdinRunner); !ok {
			return 0, emptyExecOutput(), OutputStats{}, fmt.Errorf(
				"%w: exec stdin requires a runner that supports stdin", ErrUnsupportedCapability)
		}
	}

	// Exec is a buffered, bounded operation by default. An explicit zero
	// timeout opts out of the library default. A positive custom timeout
	// is combined with the caller's deadline, so the earlier one wins.
	execCtx, cancel := withExecTimeout(ctx, cfg)
	defer cancel()

	// Do not hand an already-finished context to a runner. In particular,
	// exec.CommandContext can otherwise return a plain context error before
	// Start, which must not be reported as an unsupported remote-process
	// termination. Keep the output contract even for this early return.
	if ctxErr := effectiveExecContextErr(ctx, execCtx); ctxErr != nil {
		return 0, emptyExecOutput(), OutputStats{}, ctxErr
	}

	target, err := c.verifiedOperationTarget(execCtx)
	if err != nil {
		return 0, emptyExecOutput(), OutputStats{}, err
	}

	var envFile, envDir string
	if len(cfg.env) > 0 {
		path, dir, err := writeEnvFileContext(execCtx, cfg.env)
		if err != nil {
			if dir != "" {
				// Preserve ownership when a late root-lock error is
				// returned with a published env directory.
				defer func() {
					if retryErr := retryEnvFileCleanupWithError(&dir); retryErr != nil {
						retErr = joinEnvFileCleanupError(retErr, retryErr)
					}
				}()
				return 0, emptyExecOutput(), OutputStats{}, joinEnvFileCleanupError(err, cleanupEnvFileWithRetry(dir))
			}
			return 0, emptyExecOutput(), OutputStats{}, err
		}
		envFile, envDir = path, dir
		defer func() {
			if retryErr := retryEnvFileCleanupWithError(&envDir); retryErr != nil {
				retErr = joinEnvFileCleanupError(retErr, retryErr)
			}
		}()
	}
	// Setup (for example an env-file write) may itself race with
	// cancellation. Recheck immediately before handing control to the
	// runner so that path remains a no-launch result.
	if ctxErr := effectiveExecContextErr(ctx, execCtx); ctxErr != nil {
		return 0, emptyExecOutput(), OutputStats{}, ctxErr
	}

	args := c.eng.execArgs(target, cfg, envFile, cmd)
	stdin := cfg.stdin
	var stdinReads *stdinReadTracker
	if stdin != nil {
		stdin, stdinReads = trackStdinReader(stdin)
	}
	runTo := func(stdout, stderr io.Writer) (cli.OutputStats, error) {
		if cfg.stdin != nil {
			return cli.RunWithStdin(c.runner, execCtx, stdin, stdout, stderr, args...)
		}
		return cli.RunTo(c.runner, execCtx, stdout, stderr, args...)
	}
	output, stats, err = runExecOutput(c, execCtx, cfg, args, stdin, runTo, out, streaming)
	// A stdin read failure is local evidence that must survive the
	// application-result classification below; a successful command may
	// still have received truncated input. The library observes the reader it
	// handed to the runner, so a custom StdinRunner that returns only the
	// command's terminal error does not silently drop the reader failure.
	stdinErr := mergeStdinReadError(cli.StdinError(err), stdinReads)

	// The CLI has finished reading the env file. Remove it before any
	// result classification or caller-visible output processing. Retain
	// envDir for a deferred retry if removal fails, and preserve the error.
	envCleanupErr := cleanupEnvFileAfterUseContext(execCtx, envDir)
	if envCleanupErr == nil {
		envDir = ""
	}

	state := &execResultState{
		ctx:           ctx,
		execCtx:       execCtx,
		originalErr:   err,
		output:        output,
		stats:         stats,
		stdinErr:      stdinErr,
		envCleanupErr: envCleanupErr,
	}
	if err == nil {
		return state.success()
	}
	state.prepareFailure()
	return c.classifyExecFailure(state)
}

func applyExecOptions(cmd []string, opts []ExecOption, cfg *execConfig) error {
	for i, opt := range opts {
		if opt == nil {
			return validationErrorf("Exec", i, "option %d is nil", i)
		}
	}
	if len(cmd) == 0 {
		return validationErrorf("Exec", cmd, "exec: command must not be empty")
	}
	if err := validateCommandArguments("Exec", cmd); err != nil {
		return err
	}
	for _, opt := range opts {
		if err := opt(cfg); err != nil {
			return optionBoundaryError(err)
		}
	}
	return nil
}

func runExecOutput(c *Container, execCtx context.Context, cfg *execConfig, args []string, stdin io.Reader, runTo func(stdout, stderr io.Writer) (cli.OutputStats, error), out io.Writer, streaming bool) (output io.Reader, stats OutputStats, err error) {
	switch {
	case streaming:
		var limited *limitedWriter
		var sink io.Writer
		var tracked, stderrTracked *outputTrackingWriter
		if cfg.stderr != nil && sameWriter(out, cfg.stderr) {
			// Both streams write to the same caller writer. Share one
			// serialized wrapper so the caller's Write is never concurrent.
			shared := &serializedWriter{dst: out}
			tracked = newOutputTrackingWriter(shared)
			stderrTracked = newOutputTrackingWriter(shared)
		} else {
			tracked = newOutputTrackingWriter(out)
			if cfg.stderr != nil {
				stderrTracked = newOutputTrackingWriter(cfg.stderr)
			}
		}
		sink, limited = outputSink(tracked, cfg.maxBytes)
		stderrSink := sink
		if stderrTracked != nil {
			stderrSink = stderrTracked
		}
		var runStats cli.OutputStats
		runStats, err = runTo(sink, stderrSink)
		err = preserveOutputDeliveryError(err, tracked)
		err = preserveNamedOutputDeliveryError(err, stderrTracked, "stderr")
		stats = newOutputStats(runStats, limited)
		output = emptyExecOutput()
	case cfg.maxBytes > 0:
		capture := newBoundedBuffer(cfg.maxBytes)
		if cfg.stderr == nil {
			_, err = runTo(capture, capture)
		} else {
			stderrTracked := newOutputTrackingWriter(cfg.stderr)
			_, err = runTo(capture, stderrTracked)
			err = preserveNamedOutputDeliveryError(err, stderrTracked, "stderr")
		}
		output = capture.reader()
	default:
		if cfg.stdin != nil {
			// A stdin-capable runner reports output through writers. Keep
			// the historical stdout-then-stderr concatenation.
			var stdout, stderr bytes.Buffer
			if cfg.stderr == nil {
				_, err = cli.RunWithStdin(c.runner, execCtx, stdin, &stdout, &stderr, args...)
			} else {
				stderrTracked := newOutputTrackingWriter(cfg.stderr)
				_, err = cli.RunWithStdin(c.runner, execCtx, stdin, &stdout, stderrTracked, args...)
				err = preserveNamedOutputDeliveryError(err, stderrTracked, "stderr")
			}
			output = io.MultiReader(bytes.NewReader(stdout.Bytes()), bytes.NewReader(stderr.Bytes()))
			break
		}
		if cfg.stderr == nil {
			var stdout, stderr []byte
			stdout, stderr, err = c.runner.Run(execCtx, args...)
			output = io.MultiReader(bytes.NewReader(stdout), bytes.NewReader(stderr))
			break
		}
		var stdout bytes.Buffer
		stderrTracked := newOutputTrackingWriter(cfg.stderr)
		_, err = cli.RunTo(c.runner, execCtx, &stdout, stderrTracked, args...)
		err = preserveNamedOutputDeliveryError(err, stderrTracked, "stderr")
		output = bytes.NewReader(stdout.Bytes())
	}
	return output, stats, err
}

type execResultState struct {
	ctx                context.Context
	execCtx            context.Context
	originalErr        error
	output             io.Reader
	stats              OutputStats
	stdinErr           error
	envCleanupErr      error
	deliveryErr        error
	terminationUnknown bool
}

func (s *execResultState) success() (int, io.Reader, OutputStats, error) {
	if ctxErr := effectiveExecContextErr(s.ctx, s.execCtx); ctxErr != nil {
		return 0, s.output, s.stats, joinEnvFileCleanupError(ctxErr, s.envCleanupErr)
	}
	if s.stdinErr != nil {
		return 0, s.output, s.stats, joinEnvFileCleanupError(s.stdinErr, s.envCleanupErr)
	}
	return 0, s.output, s.stats, s.envCleanupErr
}

// prepareFailure records the launch/termination evidence the classification
// needs before the result branches run.
func (s *execResultState) prepareFailure() {
	// A runner call is considered a launch for legacy/custom runners that
	// do not report lifecycle metadata. ExecRunner annotates failures with
	// the authoritative local Start/reap/cancellation result below.
	launched := true
	commandStatus, statusReported := cli.RunStatusOf(s.originalErr)
	if statusReported {
		launched = commandStatus.Started
	}
	// Capture whether cancellation was already present when the command
	// returned. A later deadline consumed by the verification inspect must
	// not be mistaken for a cancellation race with the command itself.
	commandContextErr := isExecContextError(s.originalErr) || effectiveExecContextErr(s.ctx, s.execCtx) != nil
	terminationUnknown := launched && commandContextErr
	if statusReported {
		terminationUnknown = commandStatus.Reaped && commandStatus.TerminatedByCancellation
	}
	// A custom runner may return a plain CLIError when cancellation races
	// with its return. Normalize the effective context into the chain before
	// deciding whether this is a context result.
	if ctxErr := effectiveExecContextErr(s.ctx, s.execCtx); ctxErr != nil && !errors.Is(s.originalErr, ctxErr) {
		s.originalErr = errors.Join(s.originalErr, ctxErr)
	}
	s.terminationUnknown = terminationUnknown
	// An application exit status is a result, but a sink failure joined to
	// it is not: keep delivery errors on every path, including the ones
	// that otherwise discard the CLIError.
	s.deliveryErr = outputDeliveryErrors(s.originalErr)
}

func (s *execResultState) finish(code int, classified error) (int, io.Reader, OutputStats, error) {
	if s.deliveryErr != nil {
		if classified == nil {
			// Keep the terminal status next to the sink failure.
			classified = s.originalErr
		} else if !errors.Is(classified, cli.ErrOutputDelivery) {
			classified = errors.Join(classified, s.deliveryErr)
		}
	}
	if s.stdinErr != nil && !errors.Is(classified, s.stdinErr) {
		if classified == nil {
			classified = s.stdinErr
		} else {
			classified = errors.Join(classified, s.stdinErr)
		}
	}
	if contextErr, ok := execContextualError(s.ctx, s.execCtx, classified, s.terminationUnknown); ok {
		return code, s.output, s.stats, joinEnvFileCleanupError(contextErr, s.envCleanupErr)
	}
	return code, s.output, s.stats, joinEnvFileCleanupError(classified, s.envCleanupErr)
}

func (c *Container) classifyExecFailure(s *execResultState) (int, io.Reader, OutputStats, error) {
	var cliErr *cli.CLIError
	hasSelected := false
	if c.eng != nil {
		var selected cliErrorBranch
		selected, hasSelected = matchingCLIErrorBranch(s.originalErr, c.eng.binary(), "exec", c.operationTarget(), c.id)
		if hasSelected {
			cliErr = selected.ctx.err
		}
	}
	if !hasSelected {
		_ = errors.As(s.originalErr, &cliErr)
	}

	if isExecContextError(s.originalErr) || effectiveExecContextErr(s.ctx, s.execCtx) != nil {
		code := 0
		if cliErr != nil && cliErr.ExitCode > 0 {
			code = cliErr.ExitCode
		}
		return s.finish(code, s.originalErr)
	}
	if cliErr != nil && cliErr.ExitCode < 0 {
		return s.finish(cliErr.ExitCode, s.originalErr)
	}

	if cliErr == nil {
		return s.finish(0, wrapNotFoundForOperation(c.eng, c.classifyOperation(s.execCtx, s.originalErr, "exec"), "exec", c.operationTarget(), c.id))
	}

	// A timeout-shaped command exit is an operation failure, not an
	// application result. Classify returns it without probing the backend.
	if isExecOperationTimeout(s.originalErr, cliErr) {
		return s.finish(cliErr.ExitCode, c.classifyOperation(s.execCtx, s.originalErr, "exec"))
	}

	if cliErr.ExitCode == 126 || cliErr.ExitCode == 127 {
		return s.finish(cliErr.ExitCode, nil)
	}

	// Exec diagnostics can come from the workload itself. Do not use the
	// broad text-based liveness classifier here: a positive workload exit
	// is still a result even when it says "permission denied" or mentions
	// configuration. Only structured OS and timeout evidence is definitive.
	if isDefinitiveExecError(s.originalErr, cliErr) {
		return s.finish(cliErr.ExitCode, s.originalErr)
	}

	// App stderr alone must not decide infrastructure state. Only
	// ambiguous failures pay for a verification inspect; clear app
	// results return immediately with no extra CLI call.
	if !isNotFoundForOperation(c.eng, s.originalErr, "exec", c.operationTarget(), c.id) &&
		!maybeInfraExecErr(c.eng, s.originalErr, c.operationTarget(), c.id) {
		return s.finish(cliErr.ExitCode, nil)
	}
	return s.finishVerification(c, cliErr)
}

func (s *execResultState) finishVerification(c *Container, cliErr *cli.CLIError) (int, io.Reader, OutputStats, error) {
	verification := c.verifyExecContainer(s.execCtx)
	if verification.err == nil && verification.state == StateRunning {
		return s.finish(cliErr.ExitCode, nil)
	}
	if verification.err != nil {
		joined := errors.Join(s.originalErr, verification.err)
		// Only a verified inspect absence (or an already-wrapped sentinel)
		// may promote the exec failure to ErrContainerNotFound. TLS,
		// permission, parse, and application inspect failures stay joined
		// without that sentinel even when the exec branch looked missing.
		if isNotFoundForOperation(c.eng, verification.err, "inspect", c.operationTarget(), c.id) ||
			errors.Is(verification.err, ErrContainerNotFound) {
			return s.finish(cliErr.ExitCode, wrapNotFoundForOperation(c.eng, joined, "exec", c.operationTarget(), c.id))
		}
		return s.finish(cliErr.ExitCode, joined)
	}
	return s.finish(cliErr.ExitCode, errors.Join(s.originalErr, &execInspectionStateError{state: verification.state}))
}

func emptyExecOutput() io.Reader {
	return io.MultiReader(bytes.NewReader(nil), bytes.NewReader(nil))
}

// stdinReadTracker records the first non-EOF failure from the caller's stdin
// reader while an exec invocation owns it. The library wraps the reader it
// passes to a StdinRunner so a custom runner that reports only the command's
// terminal error cannot silently drop the reader failure.
type stdinReadTracker struct {
	mu     sync.Mutex
	err    error
	closed bool
}

func (t *stdinReadTracker) record(err error) {
	if err == nil || errors.Is(err, io.EOF) {
		return
	}
	t.mu.Lock()
	if !t.closed && t.err == nil {
		t.err = err
	}
	t.mu.Unlock()
}

func (t *stdinReadTracker) markClosed() {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
}

func (t *stdinReadTracker) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

// trackedStdinReader observes reads while forwarding them unchanged. The
// closable wrapper is used only for a caller reader that already implements
// io.Closer, so ExecRunner's feed stop path can still close it and a
// non-closable reader is not presented as closable.
type trackedStdinReader struct {
	reader  io.Reader
	tracker *stdinReadTracker
}

func (r *trackedStdinReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if err != nil {
		r.tracker.record(err)
	}
	return n, err
}

type trackedStdinReadCloser struct {
	*trackedStdinReader
	closer io.Closer
}

func (r *trackedStdinReadCloser) Close() error {
	r.tracker.markClosed()
	return r.closer.Close()
}

func trackStdinReader(reader io.Reader) (io.Reader, *stdinReadTracker) {
	tracker := &stdinReadTracker{}
	tracked := &trackedStdinReader{reader: reader, tracker: tracker}
	if closer, ok := reader.(io.Closer); ok {
		return &trackedStdinReadCloser{trackedStdinReader: tracked, closer: closer}, tracker
	}
	return tracked, tracker
}

// mergeStdinReadError keeps a runner-reported stdin error and adds the
// reader failure observed by the library when the runner did not include it.
func mergeStdinReadError(runnerErr error, tracker *stdinReadTracker) error {
	if tracker == nil {
		return runnerErr
	}
	observed := tracker.Err()
	if observed == nil {
		return runnerErr
	}
	if runnerErr == nil {
		return observed
	}
	if errors.Is(runnerErr, observed) {
		return runnerErr
	}
	return errors.Join(runnerErr, observed)
}

func isExecContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func effectiveExecContextErr(ctx, execCtx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return execCtx.Err()
}

func execContextualError(ctx, execCtx context.Context, err error, terminationUnknown bool) (error, bool) {
	ctxErr := effectiveExecContextErr(ctx, execCtx)
	if ctxErr == nil && !isExecContextError(err) {
		return nil, false
	}
	if ctxErr != nil && !errors.Is(err, ctxErr) {
		err = errors.Join(err, ctxErr)
	}
	err = wrapNotFound(err)
	// The command may have completed before a later diagnostic inspect
	// consumed the deadline. Only a cancellation observed at runner return
	// leaves the remote exec termination unknown.
	if terminationUnknown {
		err = &ExecTerminationError{Err: err}
	}
	return err, true
}

func isExecOperationTimeout(err error, cliErr *cli.CLIError) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var timeoutErr interface{ Timeout() bool }
	if errors.As(err, &timeoutErr) && timeoutErr.Timeout() {
		return true
	}
	return cliErr != nil && cliErr.ExitCode < 0
}

// isDefinitiveExecError identifies client-side failures that are
// represented by structured evidence rather than workload output. Exec
// forwards the workload's stderr through CLIError, so diagnostic phrases
// alone cannot establish that the backend or the CLI invocation failed.
func isDefinitiveExecError(err error, _ *cli.CLIError) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrPermission) || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrInvalid) {
		return true
	}
	var timeoutErr interface{ Timeout() bool }
	if errors.As(err, &timeoutErr) && timeoutErr.Timeout() {
		return true
	}
	return false
}

// maybeInfraExecErr reports whether an exec CLIError could be about the
// execution substrate rather than the app process. Generic app output
// returns false so normal non-zero exits cost no extra probe.
func maybeInfraExecErr(eng engine, err error, targets ...string) bool {
	if cli.IsOperationTimeoutError(err) {
		return true
	}
	if eng == nil {
		return false
	}
	for _, branch := range matchingCLIErrorBranches(err, eng.binary(), "exec", targets...) {
		stderr, _ := branchLines(branch, false)
		if len(stderr) == 0 {
			return true
		}
		for _, line := range stderr {
			for _, sub := range []string{
				"daemon", "cannot connect", "connection refused", "xpc",
				"backend", "socket", "system is not running", "is not running",
				"stopped", "paused", "restarting", "removing",
			} {
				if strings.Contains(line, sub) {
					return true
				}
			}
		}
	}
	return false
}

type execInspection struct {
	state State
	err   error
}

type execInspectionStateError struct {
	state State
}

type execInspectEmptyError struct {
	target string
}

func (e *execInspectEmptyError) Error() string {
	return fmt.Sprintf("exec verification: empty inspect output for %q", e.target)
}

func (e *execInspectionStateError) Error() string {
	return fmt.Sprintf("exec verification: container state is %s", e.state)
}

// verifyExecContainer returns both the verified state and the precise
// verification error. A false state is not enough to turn a failure into
// ErrContainerNotFound: only a structured backend absence is wrapped as
// such. Parse, empty-output, cancellation, permission, configuration, and
// transport failures remain visible to the caller.
func (c *Container) verifyExecContainer(ctx context.Context) execInspection {
	qCtx, cancel := context.WithTimeout(ctx, c.effectiveQueryTimeout())
	defer cancel()
	target := c.operationTarget()
	stdout, _, err := c.runner.Run(qCtx, c.eng.inspectArgs(target)...)
	if contextErr := commandContextError(qCtx, err); contextErr != nil {
		return execInspection{state: StateUnknown, err: contextErr}
	}
	if err != nil {
		classified := err
		// Configuration/TLS inspect failures are already precise. Do not
		// spend a liveness probe that the caller must not observe.
		if !cli.IsProbeConfigurationError(err) && !cli.IsDefinitiveNonLivenessError(err) {
			classified = c.classifyOperation(qCtx, err, "inspect")
		}
		return execInspection{
			state: StateUnknown,
			err:   wrapNotFoundForOperation(c.eng, classified, "inspect", target, c.id),
		}
	}
	if len(bytes.TrimSpace(stdout)) == 0 {
		return execInspection{
			state: StateUnknown,
			err:   &execInspectEmptyError{target: target},
		}
	}
	info, err := c.eng.parseInspect(stdout, target)
	if err != nil {
		if errors.Is(err, errInspectTargetNotFound) {
			return execInspection{state: StateUnknown, err: wrapInspectTargetNotFound(err)}
		}
		return execInspection{state: StateUnknown, err: err}
	}
	if info == nil {
		return execInspection{
			state: StateUnknown,
			err:   fmt.Errorf("exec verification: inspect returned no state"),
		}
	}
	if c.immutableIDGenerationMatches(info) {
		c.setImmutableUID(info.uid)
	}
	return execInspection{state: info.state}
}
