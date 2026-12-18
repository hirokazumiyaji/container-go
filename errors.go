package container

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/internal/domain"
	"github.com/hirokazumiyaji/container-go/wait"
)

// CLIError is a non-zero exit from the backend CLI. Its Error method
// redacts diagnostic secrets and escapes control characters; RawError is
// the explicit local-debugging escape hatch. It aliases
// internal/cli.CLIError so callers can use errors.As without importing
// an internal package. The public four-field layout is retained for
// compatibility; classification may use additional bounded diagnostics.
type CLIError = cli.CLIError

// SystemNotRunningError is the structured form of ErrSystemNotRunning: a
// backend CLI command failed and the follow-up liveness probe did not reach
// the backend. The current classification returns a joined error instead of
// this type, so errors.As cannot extract a *SystemNotRunningError from
// classified failures. Detect the condition with errors.Is(err,
// ErrSystemNotRunning), and reach the original CLI failure with errors.As
// using *CLIError.
type SystemNotRunningError = cli.SystemNotRunningError

// ErrSystemNotRunning reports that the selected container backend is
// not answering: the Apple Container system service (start it with
// `container system start`) or the Docker daemon. The value is shared
// by both backends, so a caller cannot tell which one is down from the
// sentinel alone. The classified error retains the backend-specific hint
// and keeps the original CLI and probe errors in the error chain.
var ErrSystemNotRunning = cli.ErrSystemNotRunning

// ErrOutputDelivery reports that CLI output could not be delivered to a
// caller-provided sink. The original writer error remains in the chain
// for errors.Is/errors.As checks.
var ErrOutputDelivery = cli.ErrOutputDelivery

// ErrLogStreamSetup reports that a log stream cannot be started with the
// configured runner or backend executable and will not be retried.
var ErrLogStreamSetup = wait.ErrLogStreamSetup

// ErrInvalidConfiguration reports a wait strategy that cannot run with
// the options supplied to Run.
var ErrInvalidConfiguration = wait.ErrInvalidConfiguration

// ErrInvalidConfig reports an option combination or backend-specific value
// that the selected backend cannot honor. Run returns it as a *ConfigError,
// except for Apple-specific value validation, which reports it through a
// *ValidationError so errors.Is(ErrInvalidConfig) still holds.
var ErrInvalidConfig = errors.New("invalid container configuration")

// ErrReuseMismatch reports creation options that differ from an existing reuse container.
var ErrReuseMismatch = errors.New("reuse configuration mismatch")

// ConfigError describes an invalid option combination before container
// creation. Callers can use errors.As to inspect the backend, network,
// and option involved.
type ConfigError struct {
	Backend string
	Network string
	Option  string
	Detail  string
}

func (e *ConfigError) Error() string {
	scope := "container"
	if e.Backend != "" {
		scope = e.Backend
	}
	message := ErrInvalidConfig.Error() + ": " + scope + " configuration"
	if e.Network != "" {
		message += fmt.Sprintf(" for network %q", e.Network)
	}
	if e.Option != "" {
		message += " (" + e.Option + ")"
	}
	if e.Detail != "" {
		message += ": " + e.Detail
	}
	return message
}

func (e *ConfigError) Unwrap() error { return ErrInvalidConfig }

func (e *ConfigError) asRedacted(target any, r *cli.Redactor) bool {
	ptr, ok := target.(**ConfigError)
	if !ok || e == nil {
		return false
	}
	if r == nil {
		r = cli.NewRedactor()
	}
	*ptr = &ConfigError{Backend: e.Backend, Network: e.Network, Option: e.Option, Detail: r.Text(e.Detail)}
	return true
}

// ErrPortNotExposed reports a port that was not declared via
// WithExposedPorts or WithPublishedPort, or that has no usable host
// binding in the backend's actual network mode.
var ErrPortNotExposed = wait.ErrPortNotExposed

// ErrEndpointUnreachable reports an inspected host binding that cannot
// be reached by this client, such as loopback on a remote Docker daemon.
var ErrEndpointUnreachable = domain.ErrEndpointUnreachable

// ErrNetworkMismatch reports that the network reported by inspect does
// not match the network requested for the handle.
var ErrNetworkMismatch = errors.New("container network mode does not match the requested network")

// ErrNetworkInUse reports that a managed network still has attached
// endpoints. Docker refuses to remove an in-use network; Network.Remove
// wraps this sentinel, and Prune leaves such a network in place.
var ErrNetworkInUse = errors.New("network has attached endpoints")

// ErrNoReachableHost reports a backend network that has no host endpoint.
var ErrNoReachableHost = domain.ErrNoReachableHost

// ErrInvalidOption identifies an invalid public option, operation argument,
// or option value. Callers can use errors.Is without matching the
// human-readable message, or use errors.As with *ValidationError for field
// metadata.
var ErrInvalidOption = errors.New("invalid option")

// ValidationError describes a public input rejected before a backend
// operation starts.
//
// Option names the public option or operation. Field names the exact input
// field, such as "key", "value", "hostPath", or "containerPath". Value is
// the rejected value supplied by the validating option when one is available;
// values that may contain credentials or other sensitive material are
// constructed with nil. The public diagnostic boundary redacts string and
// Mount values, except container-name and port-specification failures, so a
// value read from a returned error can be "[REDACTED]" or the visible non-secret
// input. Numeric and boolean values remain inspectable. Message is retained
// for source compatibility, but Err is the source of truth for the rendered
// message and the error chain.
type ValidationError struct {
	Option  string
	Field   string
	Value   any
	Message string
	Err     error
}

func (e *ValidationError) Error() string {
	if e == nil {
		return "<nil>"
	}
	// Derive the message from Err so callers cannot make Message and Err
	// disagree by mutating the exported compatibility field.
	if e.Err != nil {
		return e.Err.Error()
	}
	if e.Message != "" {
		return e.Message
	}
	return ErrInvalidOption.Error()
}

// Unwrap preserves an underlying parse or validation error when one is
// available. Is classifies every ValidationError as ErrInvalidOption.
func (e *ValidationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func (e *ValidationError) Is(target error) bool {
	if e == nil {
		return false
	}
	if target == ErrInvalidOption {
		return true
	}
	return e.Err != nil && errors.Is(e.Err, target)
}

func (e *ValidationError) asRedacted(target any, r *cli.Redactor) bool {
	ptr, ok := target.(**ValidationError)
	if !ok || e == nil {
		return false
	}
	if r == nil {
		r = cli.NewRedactor()
	}
	var value any
	switch v := e.Value.(type) {
	case Mount:
		value = Mount{Type: v.Type, Source: r.Text(v.Source), Target: r.Text(v.Target), ReadOnly: v.ReadOnly}
	default:
		if e.Value != nil {
			reflected := reflect.ValueOf(e.Value)
			switch reflected.Kind() {
			case reflect.String:
				clone := reflect.New(reflected.Type()).Elem()
				redacted := r.Text(reflected.String())
				clone.SetString(redacted)
				value = clone.Interface()
			case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
				reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
				reflect.Float32, reflect.Float64:
				// Numeric and boolean values are structural input, not
				// secrets, so the redacted clone keeps them inspectable.
				value = e.Value
			default:
				// Other kinds have no redacted clone; value stays nil.
			}
		}
	}
	var cause error
	if e.Err != nil {
		cause = cli.WithRedactor(e.Err, r)
	}
	*ptr = &ValidationError{Option: r.Text(e.Option), Field: r.Text(e.Field), Value: value, Message: r.Text(e.Message), Err: cause}
	return true
}

func newValidationError(option string, value any, err error) error {
	return newValidationErrorWithField(option, option, value, err)
}

func newValidationErrorWithField(option, field string, value any, err error) error {
	if err == nil {
		err = ErrInvalidOption
	}
	var existing *ValidationError
	if errors.As(err, &existing) {
		return err
	}
	return &ValidationError{
		Option:  option,
		Field:   field,
		Value:   value,
		Message: err.Error(),
		Err:     err,
	}
}

func validationErrorf(option string, value any, format string, args ...any) error {
	return newValidationError(option, value, fmt.Errorf(format, args...))
}

// ErrImageNotFound reports that an image is not in the backend's local
// store. Run returns it when the pull policy is PullNever and the image
// is absent on a backend that supports that policy.
var ErrImageNotFound = errors.New("image not found in local store")

// ErrPullNeverUnsupported reports that the selected backend cannot honor
// PullNever without allowing its run command to fetch an image implicitly.
// Apple Container returns this before inspecting or starting a container;
// callers can use PullMissing or PullAlways as the documented fallback.
var ErrPullNeverUnsupported = errors.New("PullNever is unsupported by this backend")

// ErrImageIdentityUnavailable reports that an image inspect completed
// successfully but did not provide a usable immutable identity (a
// repository-bearing digest or a verified local image ID). It is not
// used for transport, permission, or cancellation failures. Run fails
// closed by default; WithAllowMutableImageTag opts into passing the
// original mutable tag to the backend. Apple name@digest references,
// including name:tag@digest, remain immutable and are never downgraded by
// that option.
var ErrImageIdentityUnavailable = errors.New("backend did not report an immutable image identity")

// ErrImageIdentityMismatch reports that image inspect returned an
// identity that does not belong to the requested image. It is never
// downgraded to the mutable-tag fallback.
var ErrImageIdentityMismatch = errors.New("backend reported a different image identity")

// ErrImageIdentityNotLocal reports that a resolved immutable identity
// was successfully checked but is not available from the backend's local
// image store under the selected policy. Apple Container has no run-time
// --pull=never switch; running an unaddressable pinned reference could
// otherwise fetch it, so Run fails before create unless the caller opted
// into the mutable-tag compatibility fallback.
var ErrImageIdentityNotLocal = errors.New("immutable image identity is not available locally under the selected pull policy")

// ErrContainerNotFound reports that the container does not exist.
// Inspect, State, Exec, Logs, and FollowLogs wrap it with %w so callers can use
// errors.Is instead of matching CLI stderr text. For FollowLogs,
// a failure after the stream has started is reported by Read.
var ErrContainerNotFound = wait.ErrContainerNotFound

// ErrExitCodeUnavailable reports that a container has not stopped or its backend
// did not report an exit code.
var ErrExitCodeUnavailable = errors.New("container exit code is unavailable")

// ErrContainerNotStopped reports that a process has not reached StateStopped.
var ErrContainerNotStopped = errors.New("container has not stopped")

// ErrGenerationReplaced reports that a handle's immutable identity or
// generation no longer matches the live container. Read, state, endpoint,
// and destructive operations refuse to act on the replacement.
var ErrGenerationReplaced = errors.New("container was recreated; handle refers to a replaced container")

// ErrExecTerminationUnsupported reports that Exec stopped its local CLI
// process after a context deadline or cancellation, but could not prove
// that the backend-side exec process stopped. Neither supported CLI
// exposes a common exec-instance kill operation.
var ErrExecTerminationUnsupported = errors.New("exec process termination is unsupported by backend")

// ExecTerminationError preserves the context or infrastructure error while
// making the possible daemon-side process leak explicit. Callers should
// terminate the container or use a backend-specific cleanup mechanism when
// this error is returned.
type ExecTerminationError struct {
	// Err is the context or infrastructure error that stopped local Exec.
	Err error
}

func (e *ExecTerminationError) Error() string {
	if e == nil || e.Err == nil {
		return ErrExecTerminationUnsupported.Error()
	}
	return fmt.Sprintf("%s: %v (terminate the container or use backend-specific cleanup)", ErrExecTerminationUnsupported, e.Err)
}

func (e *ExecTerminationError) Unwrap() error { return e.Err }

func (e *ExecTerminationError) asRedacted(target any, r *cli.Redactor) bool {
	ptr, ok := target.(**ExecTerminationError)
	if !ok || e == nil {
		return false
	}
	*ptr = &ExecTerminationError{Err: cli.WithRedactor(e.Err, r)}
	return true
}

func (e *ExecTerminationError) Is(target error) bool {
	return target == ErrExecTerminationUnsupported
}

// ErrSharedContainer reports that Stop, CopyToContainer,
// CopyContentToContainer, or CopyFileFromContainer was called on a WithReuse
// handle. Those operations would disturb peers sharing the container. Use
// Shared to opt in, or Terminate to remove the shared container outright.
// Cleanup and TerminateContainer still skip reused handles even after Shared.
var ErrSharedContainer = errors.New("operation refused on a shared WithReuse handle")

// ErrCopySourceUnsupported reports a host source that is not a regular
// file or directory. CopyToContainer rejects source symlinks and symlink
// entries in source directories rather than copying devices, sockets, or
// FIFOs.
var ErrCopySourceUnsupported = errors.New("copy source must be a regular file or directory")

// ErrCopySourceTooLarge reports a source whose regular-file bytes exceed
// MaxCopyToContainerSize. The limit applies to a directory's total
// snapshot size, to a single file, and to File.Content.
var ErrCopySourceTooLarge = errors.New("copy source exceeds size limit")

// ErrCopySourceTooManyEntries reports a source tree that exceeds
// MaxCopyToContainerEntries, including entries whose files are empty.
var ErrCopySourceTooManyEntries = errors.New("copy source has too many entries")

// ErrCopySourceTooDeep reports a source tree deeper than
// MaxCopyToContainerDepth.
var ErrCopySourceTooDeep = errors.New("copy source is too deep")

// ErrCopySourceMetadataTooLarge reports source path metadata that exceeds
// MaxCopyToContainerMetadataSize while the snapshot tree is traversed.
var ErrCopySourceMetadataTooLarge = errors.New("copy source metadata exceeds limit")

// ErrCopySourceChanged reports that a source disappeared or its opened
// handle changed while the private snapshot was being built. The triggering
// filesystem or context error remains available through errors.Is/errors.As.
var ErrCopySourceChanged = errors.New("copy source changed while staging")

// ErrCopyFileNotRegular reports that a file copied out of a container
// was not a regular file, or that the copied path was replaced after it was
// inspected. Callers should not consume paths that resolve to directories,
// links, or other special files.
var ErrCopyFileNotRegular = errors.New("copied container path is not a regular file")

// ErrCopyFileFromContainerTooLarge reports that a regular file copied out of
// a container exceeds MaxCopyFileFromContainerSize. The CLI stream is aborted
// once the tar header reports the excess, before the body is written to the
// host, and the private staging directory is removed before the error is
// returned.
var ErrCopyFileFromContainerTooLarge = errors.New("copied container file exceeds size limit")

// ErrCopyFileFromContainerUnsupported reports that the selected backend
// or host cannot safely perform a file copy-out. This includes Docker
// client/server versions below the supported copy-out minimum, and runners
// that do not implement the streaming RunTo extension. The method fails
// before invoking `cp` when the backend, host, runner, or version cannot
// preserve and validate file types.
var ErrCopyFileFromContainerUnsupported = errors.New("CopyFileFromContainer is not safely supported by this backend or host")

// ErrUnsupportedCapability reports a configuration that the selected
// backend cannot support safely, such as a bind mount whose source the
// remote daemon would resolve on its own host. Every rejection of that class
// wraps this sentinel, so callers detect it uniformly with errors.Is.
var ErrUnsupportedCapability = errors.New("unsupported capability")

var errInspectTargetNotFound = errors.New("inspect target not found")

type inspectTargetNotFoundError struct {
	target string
	detail string
}

func (e *inspectTargetNotFoundError) Error() string {
	if e.detail == "" {
		return fmt.Sprintf("inspect target %q not found", e.target)
	}
	return fmt.Sprintf("inspect target %q not found: %s", e.target, e.detail)
}

func (e *inspectTargetNotFoundError) Unwrap() error { return errInspectTargetNotFound }

func (e *inspectTargetNotFoundError) Is(target error) bool {
	return target == errInspectTargetNotFound || target == ErrContainerNotFound
}

func newInspectTargetNotFound(target, detail string) error {
	return &inspectTargetNotFoundError{target: target, detail: detail}
}

func wrapInspectTargetNotFound(err error) error {
	return fmt.Errorf("%w: %w", ErrContainerNotFound, err)
}

func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// commandContextError returns a cancellation/deadline error that must veto
// backend-derived success or absence verdicts. The error chain is checked in
// addition to ctx.Err so a joined CommandRunError remains authoritative
// even when a derived operation context has already been detached.
func commandContextError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if err == nil {
			return ctxErr
		}
		if errors.Is(err, ctxErr) {
			return err
		}
		return errors.Join(err, ctxErr)
	}
	if isContextError(err) {
		return err
	}
	return nil
}

func isBareContainerNotFound(err error) bool {
	if err == nil || !errors.Is(err, ErrContainerNotFound) {
		return false
	}
	found := false
	conflict := false
	var walk func(error)
	walk = func(cur error) {
		if cur == nil || conflict {
			return
		}
		if cur == ErrContainerNotFound || cur == errInspectTargetNotFound { //nolint:errorlint // walks the chain node by node; errors.Is/As would re-traverse it and cross safe facades
			found = true
			return
		}
		if _, ok := cur.(*inspectTargetNotFoundError); ok { //nolint:errorlint // walks the chain node by node; errors.Is/As would re-traverse it and cross safe facades
			found = true
			return
		}
		if joined, ok := cur.(interface{ Unwrap() []error }); ok {
			for _, child := range joined.Unwrap() {
				walk(child)
			}
			return
		}
		if wrapped, ok := cur.(interface{ Unwrap() error }); ok {
			walk(wrapped.Unwrap())
			return
		}
		conflict = true
	}
	walk(err)
	return found && !conflict
}

// isNotFound reports whether a CLI failure means the container does not
// exist. It is retained for callers that do not have an engine context;
// the concrete backend and command still have to pass their own matcher.
func isNotFound(err error) bool {
	return cli.MatchError(err, isNotFoundRaw)
}

func isNotFoundRaw(err error) bool {
	if err == nil || isContextError(err) {
		return false
	}
	if isBareContainerNotFound(err) {
		return true
	}
	branches := backendCLIErrorBranches(err, "")
	for _, branch := range branches {
		eng := engineForCLIError(branch.ctx.err)
		if eng == nil || !eng.containerMissing(branch.ctx.err) {
			continue
		}
		backendBranches := backendCLIErrorBranches(err, eng.binary())
		if definitiveBranchVetoes(err, branch, backendBranches) || hasNonCLIAmbiguousObjectText(err) {
			continue
		}
		return true
	}
	for _, branch := range branches {
		if isAmbiguousApplicationError(engineForCLIError(branch.ctx.err), err) {
			return false
		}
	}
	return false
}

// isNotFoundFor applies the selected backend's classifier. Keeping this
// separate from isNotFound prevents a Docker error from being accepted by
// an Apple operation (and vice versa) when callers do have engine context.
func isNotFoundFor(eng engine, err error) bool {
	return cli.MatchError(err, func(err error) bool { return isNotFoundForRaw(eng, err) })
}

func isNotFoundForRaw(eng engine, err error) bool {
	if err == nil || isContextError(err) {
		return false
	}
	if eng == nil {
		return isNotFound(err)
	}
	if isBareContainerNotFound(err) {
		return true
	}
	branches := backendCLIErrorBranches(err, eng.binary())
	for _, branch := range branches {
		if !eng.containerMissing(branch.ctx.err) {
			continue
		}
		if definitiveBranchVetoes(err, branch, branches) || hasNonCLIAmbiguousObjectText(err) {
			continue
		}
		return true
	}
	if isAmbiguousApplicationError(eng, err) {
		return false
	}
	return false
}

func isNotFoundForOperation(eng engine, err error, operation string, targets ...string) bool {
	return cli.MatchError(err, func(err error) bool { return isNotFoundForOperationRaw(eng, err, operation, targets...) })
}

func isNotFoundForOperationRaw(eng engine, err error, operation string, targets ...string) bool {
	if err == nil || isContextError(err) {
		return false
	}
	if eng == nil {
		return isNotFound(err)
	}
	selected := matchingCLIErrorBranches(err, eng.binary(), operation, targets...)
	if operation == "inspect" {
		found, conflict := inspectAbsenceStatus(eng, err, firstTarget(targets))
		if conflict {
			return false
		}
		if found && len(selected) == 0 {
			return true
		}
	}
	if isBareContainerNotFound(err) {
		return true
	}
	if len(selected) == 0 {
		return false
	}
	parts := make([]error, 0, len(selected)+1)
	for _, branch := range selected {
		parts = append(parts, branch.cause)
	}
	nonCLI := cli.CollectNonCLIErrorBranches(err)
	parts = append(parts, nonCLI...)
	return isNotFoundFor(eng, errors.Join(parts...))
}

func firstTarget(targets []string) string {
	for _, target := range targets {
		if target != "" {
			return target
		}
	}
	return ""
}

func inspectAbsenceStatus(eng engine, err error, target string) (found, conflict bool) {
	if err == nil {
		return false, false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			childFound, childConflict := inspectAbsenceStatus(eng, child, target)
			found = found || childFound
			conflict = conflict || childConflict
		}
		return found, conflict
	}
	if detail, ok := err.(*inspectTargetNotFoundError); ok { //nolint:errorlint // walks the chain node by node; errors.Is/As would re-traverse it and cross safe facades
		if target == "" || sameCLITarget(detail.target, target) {
			return true, false
		}
		return false, true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return inspectAbsenceStatus(eng, wrapped.Unwrap(), target)
	}
	if errors.Is(err, errInspectTargetNotFound) {
		return target == "", target != ""
	}
	if errors.Is(err, ErrContainerNotFound) || errors.Is(err, ErrSystemNotRunning) {
		return false, false
	}
	var cliErr *cli.CLIError
	if errors.As(err, &cliErr) {
		if !cli.BinaryMatches(cliErr.Binary, eng.binary()) {
			return false, true
		}
		operation := cli.CommandOperation(cliErr.Args)
		if operation != "inspect" {
			// Probe or unrelated CLI branches joined after Classify must
			// not veto a confirmed inspect absence.
			return false, false
		}
		if target != "" && !sameCLITarget(commandTarget(cliErr.Args, operation), target) {
			return false, true
		}
		if eng.containerMissing(cliErr) {
			return true, false
		}
		return false, true
	}
	// Unknown non-CLI failures conflict with a confirmed absence so a
	// joined permission/config error cannot collapse into not-found.
	return false, true
}

func engineForCLIError(err *cli.CLIError) engine {
	if err == nil {
		return nil
	}
	if cli.BinaryMatches(err.Binary, "docker") {
		return dockerEngine{}
	}
	return appleEngine{}
}

func definitiveBranchVetoes(err error, candidate cliErrorBranch, branches []cliErrorBranch) bool {
	if hasNonCLIDefinitiveErrorText(err) {
		return true
	}
	for _, branch := range branches {
		if !sameCLIErrorContext(branch, candidate) {
			continue
		}
		if cli.IsDefinitiveNonLivenessError(branch.cause) {
			return true
		}
	}
	return false
}

func sameCLIErrorContext(a, b cliErrorBranch) bool {
	if a.ctx.operation != b.ctx.operation {
		return false
	}
	if strings.TrimSpace(a.ctx.target) == "" && strings.TrimSpace(b.ctx.target) == "" {
		return true
	}
	return sameCLITarget(a.ctx.target, b.ctx.target)
}

func hasNonCLIDefinitiveErrorText(err error) bool {
	for _, branch := range cli.CollectNonCLIErrorBranches(err) {
		if cli.IsDefinitiveNonLivenessError(branch) {
			return true
		}
	}
	return false
}

// cliCommandParts returns the complete argv recorded on a CLI error. Backend
// matchers derive the operation with cli.CommandOperation and pass both to
// commandTarget, so the target grammar has one entry point.
func cliCommandParts(err error) (argv []string, ok bool) {
	branches := backendCLIErrorBranches(err, "")
	if len(branches) == 0 || len(branches[0].ctx.err.Args) == 0 {
		return nil, false
	}
	return branches[0].ctx.err.Args, true
}

func cliErrorBelongsTo(err error, backend string) bool {
	branches := backendCLIErrorBranches(err, "")
	return len(branches) > 0 && cli.BinaryMatches(branches[0].ctx.err.Binary, backend)
}

// commandTarget returns the container or image operand of a CLI operation.
// argv is the full argument list recorded in cli.CLIError.Args, including the
// subcommand words. This is the single argument grammar shared by error
// classification and the lifecycle not-found matchers.
func commandTarget(argv []string, operation string) string {
	words := strings.Fields(strings.ToLower(strings.TrimSpace(operation)))
	if len(words) == 0 || len(argv) < len(words) {
		return ""
	}
	command := strings.Join(words, " ")
	args := argv[len(words):]
	switch command {
	case "run":
		for i, arg := range args {
			if arg == "--name" && i+1 < len(args) {
				return cleanCLITarget(args[i+1])
			}
			if value, ok := strings.CutPrefix(arg, "--name="); ok {
				return cleanCLITarget(value)
			}
		}
	case "image inspect", "image pull":
		return firstPositional(args, "--platform")
	case "network inspect", "network create", "network rm", "network remove":
		return lastPositional(args)
	case "inspect":
		return firstPositional(args, "--format", "--type")
	case "exec":
		return firstPositional(args, "--env-file", "--user", "--workdir")
	case "logs":
		return firstPositional(args, "--tail", "--since", "--until", "-n")
	case "pull":
		return firstPositional(args, "--platform")
	case "stop":
		return firstPositional(args, "--time", "--timeout", "-t")
	case "start", "restart", "kill", "pause", "unpause":
		return firstPositional(args, "--time", "-t", "--signal", "-s")
	case "delete", "rm":
		return lastPositional(args)
	case "cp":
		for _, arg := range args {
			target, path, ok := strings.Cut(arg, ":")
			if !ok || target == "" || !strings.HasPrefix(path, "/") {
				continue
			}
			target = cleanCLITarget(target)
			if strings.ContainsRune(target, os.PathSeparator) || isWindowsDriveLetter(target) {
				continue
			}
			return target
		}
	}
	return ""
}

// commandOptionValue returns the value of a backend option in the operation's
// argument tail. Both the separate "--option value" and joined
// "--option=value" forms are accepted so a recorded argv is parsed the same
// way the CLI consumes it.
func commandOptionValue(argv []string, operation, option string) string {
	words := strings.Fields(strings.ToLower(strings.TrimSpace(operation)))
	if len(words) == 0 || len(argv) < len(words) {
		return ""
	}
	args := argv[len(words):]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return ""
		}
		if arg == option {
			if i+1 < len(args) {
				return cleanCLITarget(args[i+1])
			}
			return ""
		}
		if value, ok := strings.CutPrefix(arg, option+"="); ok {
			return cleanCLITarget(value)
		}
	}
	return ""
}

func cleanCLITarget(value string) string {
	return strings.Trim(strings.TrimSpace(value), `"'`)
}

// firstPositional returns the first operand, skipping options and the values
// of the options named in valueOptions. A "--" terminator makes the next
// argument the operand even when it starts with a dash.
func firstPositional(args []string, valueOptions ...string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				return cleanCLITarget(args[i+1])
			}
			return ""
		}
		if strings.HasPrefix(arg, "-") {
			if strings.Contains(arg, "=") {
				continue
			}
			for _, valueOption := range valueOptions {
				if arg == valueOption {
					i++
					break
				}
			}
			continue
		}
		return cleanCLITarget(arg)
	}
	return ""
}

// lastPositional returns the final non-option argument. Docker and Apple
// delete commands name exactly one container, and emitted argv places any
// options before or after it.
func lastPositional(args []string) string {
	for i := len(args) - 1; i >= 0; i-- {
		if strings.HasPrefix(args[i], "-") && args[i] != "-" {
			continue
		}
		return cleanCLITarget(args[i])
	}
	return ""
}

// isWindowsDriveLetter reports whether s is the drive of a Windows host path
// such as C:\tmp. Container names and IDs are never a single letter.
func isWindowsDriveLetter(s string) bool {
	return len(s) == 1 && ('a' <= s[0] && s[0] <= 'z' || 'A' <= s[0] && s[0] <= 'Z')
}

// cliErrorLines returns normalized, non-empty stderr lines. Only wrappers
// verified for the selected binary and operation are removed. In
// particular, Docker exec never treats a workload's generic "Error: " line
// as backend evidence; arbitrary application/configuration prefixes remain
// visible and cannot satisfy an anchored backend matcher.
func cliErrorLines(err error) ([]string, bool) {
	branches := backendCLIErrorBranches(err, "")
	if len(branches) == 0 {
		return nil, false
	}
	cliErr := branches[0].ctx.err
	allowGenericError := genericErrorWrapperAllowed(cliErr)
	var lines []string
	for _, line := range splitCLIErrorLines(cliErr.Stderr) {
		line = normalizeCLIErrorLine(line, cliErr, allowGenericError)
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines, true
}

func hasCLIErrorLine(err error, match func(string) bool) bool {
	lines, ok := cliErrorLines(err)
	if !ok {
		return false
	}
	for _, line := range lines {
		if match(line) {
			return true
		}
	}
	return false
}

// wrapNotFound converts a classified CLI not-found failure into
// ErrContainerNotFound so errors.Is works from the root package.
func wrapNotFound(err error) error {
	return wrapNotFoundFor(nil, err)
}

// wrapNotFoundFor applies the selected backend before converting a
// classified CLI not-found failure into ErrContainerNotFound.
func wrapNotFoundFor(eng engine, err error) error {
	if err == nil || !isNotFoundFor(eng, err) || errors.Is(err, ErrContainerNotFound) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrContainerNotFound, err)
}

// preserveError keeps the original failure in a classified chain. A
// classifier may add context or a sentinel, but it must not erase a CLI
// exit, cancellation, or caller-sink error that led to the classification.
func preserveError(classified, original error) error {
	if original == nil {
		return classified
	}
	if classified == nil {
		return original
	}
	if errors.Is(classified, original) {
		return classified
	}
	return errors.Join(classified, original)
}

func wrapNotFoundForOperation(eng engine, err error, operation string, targets ...string) error {
	if err == nil || !isNotFoundForOperation(eng, err, operation, targets...) || errors.Is(err, ErrContainerNotFound) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrContainerNotFound, err)
}

// classifyError applies the backend liveness contract, while refusing to
// probe an ambiguous application message such as a generic "container not
// found" from a run/exec process. The original CLIError is then returned
// unchanged even if a runner would report its probe as unavailable.
func classifyError(ctx context.Context, r cli.Runner, err error, eng engine) error {
	return classifyErrorWithProbe(ctx, r, err, eng, 0)
}

func classifyErrorWithProbe(ctx context.Context, r cli.Runner, err error, eng engine, probeTimeout time.Duration) error {
	if err == nil {
		return commandContextError(ctx, nil)
	}
	if contextErr := commandContextError(ctx, err); contextErr != nil {
		return contextErr
	}
	if eng == nil {
		return wrapNotFound(err)
	}
	if isAmbiguousApplicationError(eng, err) {
		return err
	}
	probe := eng.probe()
	if probeTimeout > 0 {
		probe.Timeout = probeTimeout
	}
	probe.Target = probeTargetCacheKey(eng, r)
	return cli.Classify(ctx, r, err, probe)
}

// probeTargetCacheKey identifies the daemon target and backend CLI a probe
// result belongs to. Repeated failures against the same target share the
// short-lived probe result; another target or runner never reads it. An empty
// result disables caching because a runner without a stable identity must not
// share an entry with a different runner value.
func probeTargetCacheKey(eng engine, runner cli.Runner) string {
	key := eng.name() + "\x00" + eng.targetID()
	if er, ok := runner.(*cli.ExecRunner); ok {
		return key + "\x00exec\x00" + er.Binary + "\x00" + er.Identity + "\x00" + strings.Join(er.Env, "\x00")
	}
	value := reflect.ValueOf(runner)
	if value.Kind() != reflect.Pointer || value.IsNil() {
		return ""
	}
	return key + fmt.Sprintf("\x00%T\x00%x", runner, value.Pointer())
}

func classifyErrorFor(ctx context.Context, r cli.Runner, err error, eng engine, operation string, targets ...string) error {
	return classifyErrorForWithProbe(ctx, r, err, eng, 0, operation, targets...)
}

func classifyErrorForWithProbe(ctx context.Context, r cli.Runner, err error, eng engine, probeTimeout time.Duration, operation string, targets ...string) error {
	if err == nil || eng == nil || operation == "" {
		return classifyErrorWithProbe(ctx, r, err, eng, probeTimeout)
	}
	if contextErr := commandContextError(ctx, err); contextErr != nil {
		return contextErr
	}
	branch, ok := matchingCLIErrorBranch(err, eng.binary(), operation, targets...)
	if !ok {
		return classifyErrorWithProbe(ctx, r, err, eng, probeTimeout)
	}
	allBranches := backendCLIErrorBranches(err, "")
	selected := branch.cause
	nonCLI := cli.CollectNonCLIErrorBranches(err)
	parts := make([]error, 0, len(allBranches)+len(nonCLI))
	parts = append(parts, selected)
	for _, related := range allBranches {
		if related.ctx.err == branch.ctx.err || !cli.BinaryMatches(related.ctx.err.Binary, eng.binary()) ||
			!sameCLIErrorContext(related, branch) {
			continue
		}
		if cli.IsDefinitiveNonLivenessError(related.cause) {
			parts = append(parts, related.cause)
		}
	}
	parts = append(parts, nonCLI...)
	if len(parts) > 1 {
		selected = errors.Join(parts...)
	}
	if isAmbiguousApplicationError(eng, selected) {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(selected, ctxErr) {
			selected = errors.Join(selected, ctxErr)
		}
		if len(allBranches) == 1 && len(nonCLI) == 0 {
			return selected
		}
		return errors.Join(selected, err)
	}
	probe := eng.probe()
	if probeTimeout > 0 {
		probe.Timeout = probeTimeout
	}
	probe.Target = probeTargetCacheKey(eng, r)
	classified := cli.Classify(ctx, r, selected, probe)
	if classified == nil {
		return err
	}
	if len(allBranches) == 1 && len(nonCLI) == 0 {
		return classified
	}
	return errors.Join(classified, err)
}
