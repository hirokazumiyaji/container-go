# container-go Design Document

日本語版: [design.ja.md](design.ja.md)

Created: 2026-08-18 (v0.2 backend section added 2026-08-19)
Last synchronized: 2026-10-26
Targets: Apple Container CLI 1.2.2 and 1.3.0 (macOS 26+, Apple Silicon;
the versions represented by repository evidence), Docker 29.x (29.7.2
local run and a v29 inspect fixture; Linux, Windows, macOS), root module
Go 1.26+; nested `bench/` module Go 1.26+

This document describes the current implementation in this checkout.
The **Implementation phases** section is retained as a historical plan;
it is not a promise that every phase is still a current API or roadmap.
The public API and behavior described in the current sections come from
the implementation and its tests. Backend capabilities that do not exist
(for example, Apple Container's missing `--since` log option) are described
as current behavior, not as pending work. Release history belongs in
CHANGELOG.md.

The latest tagged release is `v0.3.0` (2026-10-26). This checkout is
development after that tag. The `v0.3.0` module requires Go 1.26 or
later; the nested `bench/` module requires Go 1.26 or later. The APIs
documented in the `CHANGELOG`'s `0.3.0` section — `LogsOptions` /
`LogsWithOptions`, the additional `wait.ForHTTP` setters, exported
`wait.AllStrategy` / `AnyStrategy` with composite `WithStartupTimeout`,
and the root `CLIError`, `ErrContainerNotFound`, and
`ErrGenerationReplaced` symbols — are part of that release. The core
`Run`, options, lifecycle, endpoints, `Exec`, `Logs`, `FollowLogs`,
copy, pull policies, reuse, cleanup, backend selection, and original
wait strategies were present in `v0.2.0`.

## Purpose

**container-go** is a testcontainers-style Go library backed by Apple
Container ([apple/container](https://github.com/apple/container)).
It starts throwaway containers from Go tests, hands out connection
endpoints, and provides normal and best-effort orphan cleanup for the
containers it creates.

[shiguredo/container-rs](https://github.com/shiguredo/container-rs) is
prior art for Rust. This library covers the same problem space in Go,
but with a different implementation strategy, described below.

Three constraints shape the design.

- **Minimal dependencies**: the standard library plus `golang.org/x/sys`
  for platform process and file handling; no third-party container-client module.
- **Security**: subprocess argv prevents injection. The watchdog reaper
  decodes inspect output in memory and does not stage raw JSON. Legacy
  staging files from older versions can still contain
  environment data; the cleanup notes in the Security design section apply
  to deployments that ran those versions.
- **Performance**: container (VM) startup dominates test suite time;
  the library's own overhead must stay negligible against that, and it
  must never serialize parallel startups.

## Apple Container facts the design relies on

The design decisions below rest on properties of Apple Container's CLI and
source (fixtures cover 1.2.2 and 1.3.0). The API-server version is queried at
runtime when a live check needs it; it is not inferred from the CLI version,
and an unavailable server version is reported as unavailable rather than
treated as verified. This is not an exhaustive compatibility claim for every
1.2.x or 1.3.x release.

- Host requirement: macOS 26 or later on Apple Silicon.
- By default, each container boots as a lightweight VM with a real IP on
  a vmnet bridge (network `default`, `192.168.64.0/24`). The host can
  reach that IP directly, so port publishing (`--publish`) is optional.
- Everything is operable through the `container` CLI. `ls --format json`
  and `inspect` emit machine-readable JSON (additive fields are ignored
  by `internal/inspect`).
- The CLI talks XPC to `container-apiserver` under launchd. Commands
  fail while the service is down; `container system status` reports
  its state.
- The container name is the container ID. Names must match
  `^[a-zA-Z0-9][a-zA-Z0-9_.-]+$` and stay within 63 characters;
  the leading character plus at least one following character is required.
- The run/create path runs Linux images only. Its platform grammar requires
  `os/arch[/variant]`; bare `linux` and variants not defined for the chosen
  architecture are rejected. On Apple, `CONTAINER_DEFAULT_PLATFORM` is
  resolved into the effective config platform when no explicit option is
  supplied, so the same platform reaches image inspection, pull flights,
  pulls, and run. The
  resource and forwarding checks require at least 200 MiB of memory,
  published ports 2–65535, and no more than 64 publish descriptors. Network
  names are lowercase, 1–63 characters, and may use dots, hyphens, or
  underscores only between alphanumerics.
- Several Docker features do not exist: healthchecks, a `wait`
  command, an event stream, label filters on `ls`, and re-attaching to
  a running container. Their behavior must be reproduced client-side.
- `--label` exists, but filtering by label means filtering the JSON
  output client-side. Label keys are restricted to lowercase
  Docker/OCI-style keys.
- `container cp` only works on running containers. Its copy-out operation
  has no type-preserving/no-follow mode: observed versions can dereference
  or consume symlinks, FIFOs, and device nodes before the host can inspect
  the result. `CopyFileFromContainer` therefore fails closed on Apple
  Container with `ErrCopyFileFromContainerUnsupported`; Docker requires
  client and server versions >=29.7.0 and streams the copy-out tar archive
  to stdout, rejecting non-regular entries and over-limit headers before
  writing the body to a private bounded file, then retains the host-side
  Lstat/open checks where the host supports the required flags, and
  otherwise fails closed.
- `--rm` removal leaves anonymous volumes behind.
- Error classification depends on the backend binary, command, and
  anchored CLI stderr forms owned by `engine_apple_errors.go` and
  `engine_docker_errors.go` (name conflict, image/container missing). Those
  matchers are regression-tested against recorded 1.2/1.3 and Docker 29
  fixtures and a live CLI in `cli_compat_integration_test.go`. The Apple
  capability matrix additionally requires `CONTAINERGO_BACKEND=apple` and
  `CONTAINERGO_APPLE_LIVE=1`, and skips when the API-server version cannot be
  established.
- Apple Container's `run` and `create` commands resolve the image as part of
  their normal path and expose no `--pull=never` equivalent. A strict
  `PullNever` guarantee is therefore unavailable on Apple; the backend
  rejects it with `ErrPullNeverUnsupported` before any CLI call and documents
  `PullMissing`/`PullAlways` as fallbacks. Docker remains the strict no-fetch
  backend.

## Choosing the implementation strategy

Two candidate strategies exist.

- **CLI wrapper**: spawn the `container` CLI via `os/exec` and decode
  its JSON output.
- **Direct XPC**: what container-rs does — call the
  `container-apiserver` XPC services through a C bridge.

This library adopts the CLI wrapper, for three reasons.

First, the minimal-dependency constraint. Direct XPC needs cgo and a
hand-written C bridge, dragging the macOS SDK into the build. The CLI
wrapper is pure Go apart from `golang.org/x/sys` for platform process
handling and builds with `CGO_ENABLED=0`.

Second, stability. XPC route names and message shapes are Apple
Container's internal implementation with no compatibility promise. The
CLI is the user-facing public interface, and its JSON schema can be
verified against the public Swift sources.

Third, the performance difference does not matter. Spawning a child
process costs tens of milliseconds per call against seconds of
container (VM) startup; for test workloads the XPC saving is
imperceptible.

The CLI wrapper's weaknesses are output-format drift across CLI
versions and features the CLI does not expose (label filters, for
example). The implementation uses JSON for inspect and Apple list data, and
parses the documented machine-oriented Docker name and run-ID output
where the backend provides it. It never parses human-readable tables.
Features that the CLI does not expose are worked around with
client-side filtering.

## Public API

The API shape follows testcontainers-go (v0.44 line) so that existing
testcontainers users need no relearning.

Module path `github.com/hirokazumiyaji/container-go`, root package
`container`.

### Basic usage

```go
package docexample

import (
    "context"
    "testing"

    container "github.com/hirokazumiyaji/container-go"
    "github.com/hirokazumiyaji/container-go/wait"
)

func TestRedis(t *testing.T) {
    ctx := context.Background()

    ctr, err := container.Run(ctx, "redis:7-alpine",
        container.WithExposedPorts("6379/tcp"),
        container.WithEnv(map[string]string{"REDIS_ARGS": "--appendonly yes"}),
        container.WithWaitStrategy(wait.ForListeningPort("6379/tcp")),
    )
    container.Cleanup(t, ctr) // nil-safe; registers Terminate via t.Cleanup
    if err != nil {
        t.Fatal(err)
    }

    endpoint, err := ctr.Endpoint(ctx, "6379/tcp") // e.g. "192.168.64.3:6379"
    if err != nil {
        t.Fatal(err)
    }
    _ = endpoint
}
```

### Run and options

The following is a signature inventory, not an executable source file:

```text
func Run(ctx context.Context, image string, opts ...Option) (*Container, error)
```

When `Run` needs to create a container, it resolves the image according to
the selected pull policy before starting it and then completes the wait
strategy. The default `PullMissing` policy inspects the local image store and
issues an explicit pull only when the image is absent. `PullAlways` issues an
explicit pull for every new-container attempt. `PullNever` is
strict on Docker, which passes `--pull=never` and returns `ErrImageNotFound`
when the image is absent; Apple Container has no equivalent run-time switch,
so `Run` rejects `PullNever` there with `ErrPullNeverUnsupported`. If a post-start
operation or wait fails on the non-reuse path, `Run` rolls back the
container it created before returning the error. Reuse has the separate
shared-lifetime contract described below.

Options use the functional options pattern. The following inventory
describes the current development checkout. The core options listed here
were already available in `v0.2.0`; the `0.3.0` section of `CHANGELOG.md`
records `LogsOptions` / `LogsWithOptions`, the additional HTTP setters, and
the exported `AllStrategy` / `AnyStrategy` composite `WithStartupTimeout`.
Items this text marks as current-development additions are newer than that
changelog section.

- `WithExposedPorts(ports ...string)`: declare the container ports
  (`"6379/tcp"` form) that `MappedPort` and `Endpoint` may resolve.
  Docker automatically publishes these ports; Apple Container resolves
  them through the container IP by default. On Apple, this is a
  handle-side endpoint declaration rather than a separate backend
  `--expose` flag.
- `WithEnv(env map[string]string)`: environment variables, passed
  through a temporary file rather than command-line values.
- `WithCmd(cmd ...string)` / `WithEntrypoint(entrypoint string)`:
  command and entrypoint overrides. Entrypoint is a single token per
  `docker run --entrypoint` semantics; pass multi-token commands via
  `WithCmd`.
- `WithWaitStrategy(s wait.Strategy)`: readiness detection.
- `WithName(name string)`: container name (default
  `containergo-<random hex>`). It uses the shared 1–63-character guard;
  Apple's stricter 2–63-character rule is enforced by the Apple backend's
  preflight before image resolution.
- `WithLabels(labels map[string]string)`: extra labels. The library's
  managed labels are reserved.
- `WithMounts(mounts ...Mount)`: bind, named-volume, and tmpfs mounts.
  Bind sources use host-OS path syntax, so Windows host paths are accepted
  for a local Docker daemon; a bind mount against a remote Docker daemon is
  rejected with `ErrUnsupportedCapability` because the daemon resolves the
  source path on its own host.
- `WithFiles(files ...File)`: host files and directories copied into the
  running container after start; a copy failure rolls back `Run`. Each `File`
  sets exactly one of `HostPath` or `Content`; `Mode` optionally overrides the
  Unix permission bits on the private staged copy. A symlink or special file
  root is rejected at option evaluation; a directory is snapshotted tree-wise
  when the copy runs and a symlink or special file inside it fails the copy.
  A directory root copies its contents into `ContainerPath` instead of adding
  the source basename, so repeated reuse attaches do not nest. Docker defines
  the `<staged>/.` source form used for this. Apple receives the same form and
  is covered by the Apple integration suite, which skips when that backend is
  unavailable; Apple behavior is verified only where that test has run.
  `Mode` must be zero for a directory root. `ContainerPath` values must not
  overlap (exact duplicate or cleaned directory-prefix relationship such as
  `/config` and `/config/config.json`); copies run concurrently, so rejecting
  overlap keeps results deterministic while independent destinations stay
  parallel.
  On `WithReuse`, files are copied for every caller, including attach callers;
  an attach copy failure returns an error without deleting the shared container.
- `WithPostReadyHook(fn func(context.Context, *Container) error)`: run setup
  after readiness and before `Run` returns. An ordinary create is rolled back
  on failure; a creating `WithReuse` caller discards its generation. Attach
  callers also run the hook, but are not synchronized with the creator, so
  cross-caller initialization must be idempotent or detected through readiness.
- `WithTestLogger(t testing.TB)`: stream the container's logs into `t.Logf`
  for the test's lifetime. New containers replay available history; Docker
  reuse attaches resume slightly before attach time to tolerate clock skew.
  Lines redact structural secret patterns and configured values matched at
  token boundaries (very short values are left alone), suppress multi-line PEM
  private key blocks, and are CR/CRLF-normalized with terminal control
  characters escaped.
  `WithTestLogOnFailure(t testing.TB)` is the bounded alternative: it keeps
  the latest 64 KiB in a ring buffer and emits the redacted lines at
  `t.Cleanup` only when the test failed.
- `WithPublishedPort(spec string)`: explicit host-side port publishing.
  Omitting host-ip binds the port on all interfaces (Docker's default is
  `0.0.0.0` and `::`), so local tests should include `127.0.0.1:`.
  Apple normally uses the container's direct IP, while Docker
  auto-publishes ports declared with `WithExposedPorts` to
  daemon-assigned host ports. Use an explicit binding when a caller
  needs a specific host port.
- `WithPullPolicy(policy PullPolicy)`: choose `PullMissing` (default),
  `PullAlways`, or `PullNever` (Docker only; Apple returns
  `ErrPullNeverUnsupported`). `PullAlways` fetches before attach on
  `WithReuse` as well as on create.
- `WithReuse()`: make a named `Run` a get-or-create operation. Attach
  callers apply `WithFiles` and `PullAlways`. CPU, shm, capability,
  ulimit, extra-host, and hostname options are part of the reuse
  compatibility identity and must match an existing container.
  Capabilities use a requested-subset rule: every requested
  `--cap-add`/`--cap-drop` value must be present, while an empty request
  accepts any inspected capability set. Memory, user, working directory,
  entrypoint, command, mounts, custom labels, read-only root filesystem,
  init process, DNS server list, and stop signal must exactly match the
  creation fingerprint, including omitted values. Environment differences
  are ignored on attach unless `WithReuseEnvFingerprint` is also set.
- `WithReuseGroup(group string)`: label a reused container for
  `PruneReuseGroup`; it requires `WithReuse` and an exact group match
  when attaching. The group is also part of the shared-flight key. `PruneReuseGroup` applies the same group grammar as
  `WithReuseGroup`.
- `WithReuseEnvFingerprint()`: opt into environment matching for
  `WithReuse`. The library stores a SHA-256 digest of the sorted
  environment key/value pairs in a reserved label and never writes raw
  values to labels or argv. An attach caller that sets the option must
  find the same digest and otherwise returns `ErrReuseMismatch`; a
  container created without the label must be recreated. Without the
  option, environment differences remain ignored on attach. The option
  requires `WithReuse`.
- `WithCPUs(v float64)` / `WithMemory(size string)`: resource limits.
  `WithCPUs` accepts fractional values such as `0.5` and rejects
  non-positive or non-finite values; Apple Container requires a whole
  number and rejects a fractional value with `ErrUnsupportedCapability`.
  `WithMemory` and `WithShmSize` share the integer with an optional
  `K`/`M`/`G`/`T`/`P` suffix grammar and reject zero and overflow.
- `WithShmSize(size string)`: set the size of `/dev/shm` (for example
  `64M`); Docker and Apple Container both pass it as `--shm-size`.
- `WithPrivileged()`: Docker's `--privileged`. Apple Container has no
  equivalent capability and rejects it with `ErrUnsupportedCapability`.
- `WithCapAdd(caps ...string)` / `WithCapDrop(caps ...string)`: add or
  drop Linux capabilities. Names are uppercase with an optional `CAP_`
  prefix or the special value `ALL`; duplicates are ignored regardless
  of prefix, and the caller's spelling is passed through. Both backends
  accept `--cap-add` / `--cap-drop` in either form.
- `WithUlimit(name string, soft, hard int64)`: set a resource limit in
  Docker's `name=soft:hard` form. Names are Docker's lowercase set
  (`nofile`, `memlock`, `nproc`, and so on). The value `-1` means unlimited;
  values below `-1`, a soft limit above the hard limit, and duplicate names
  are rejected.
- `WithExtraHost(host, ip string)`: Docker's `--add-host host:ip`.
  `host-gateway` is accepted as the IP, and duplicate or conflicting
  host entries are rejected. Apple Container has no extra-host
  capability and rejects it with `ErrUnsupportedCapability`.
- `WithHostname(name string)`: Docker's `--hostname`, validated as an
  RFC 1123 hostname within the 63-byte UTS nodename limit. Apple
  Container has no `--hostname` flag and rejects it with
  `ErrUnsupportedCapability`.
- `WithReadOnlyRootFS()`: mount the container's root filesystem read-only
  (`--read-only` on Docker and Apple Container). Writable paths must be
  supplied with `WithMounts`.
- `WithInit()`: run a lightweight init process that forwards signals and
  reaps orphaned children (`--init` on Docker and Apple Container).
- `WithDNS(servers ...string)`: add custom DNS nameservers as repeatable
  `--dns` flags. Every value must be a literal IPv4 or IPv6 address;
  empty, malformed, and flag-shaped values are rejected before any backend
  call. Docker and Apple Container both accept repeated `--dns`.
- `WithStopSignal(signal string)`: Docker's `--stop-signal`. The value is
  validated as a Linux signal number in 1–64, a standard uppercase signal
  name such as `SIGTERM` or `TERM`, or a realtime spelling such as
  `SIGRTMIN+3` or `SIGRTMAX-1`; lowercase, unknown, out-of-range, and
  flag-shaped values are rejected. Apple Container has no run-time
  stop-signal flag and rejects it with `ErrUnsupportedCapability`.
- `WithUser(u string)` / `WithWorkDir(dir string)`: process user
  and working directory.
- `WithNetwork(name string)`: attach to an existing named network; when
  omitted, Docker keeps its daemon-selected default (`bridge` on Linux,
  `nat` on native Windows).
- `WithNetworkAliases(aliases ...string)`: add network-scoped DNS aliases
  for Docker (`--network-alias`). Requires an explicitly selected
  user-defined `WithNetwork`; the default bridge (`bridge`/`nat`), `host`,
  and `none` are rejected with `*ConfigError`, and Apple returns
  `ErrUnsupportedCapability`. Aliases are DNS labels and participate in
  reuse compatibility.
- `Client.NewNetwork(ctx, name, opts...)` / `Network.Remove(ctx)`:
  Docker-only creation and removal of user-defined networks. The network
  carries the library's managed, session, and creation labels plus optional
  `WithNetworkLabels` values. `Network` exposes `Name`, `ID`, `Labels`, and
  `Remove`; removal deletes Docker's immutable network ID, is idempotent for
  an already-absent network, and reports `ErrNetworkInUse` while endpoints
  remain attached. Names use the shared network grammar and reject the
  built-in names. A failed-create cleanup failure is reported as
  `*NetworkCleanupError` (matching `ErrCleanupFailed`). Apple Container returns
  `ErrUnsupportedCapability` before any CLI call. See the cleanup section for
  Prune and reaper integration.
- `WithPlatform(p string)`: select an image platform such as
  `linux/amd64` (including Rosetta use on Apple Container).

Options outside the backend-neutral CLI surface are intentionally
omitted. `WithTestLogger` and `WithTestLogOnFailure` are the supported test
loggers; for general log consumers, `FollowLogs`/`FollowLogsWithOptions`
return streams and `Logs`/`LogsWithOptions` return snapshots.

### Public input validation

Public calls reject invalid inputs before starting a backend operation. An
input that is known to be invalid returns an error matching
`ErrInvalidOption`; callers that need details can declare a
`*container.ValidationError` and pass its address to `errors.As`.
`ValidationError.Option` identifies the public option or operation, and
`Field` identifies the exact
field such as `key`, `value`, `hostPath`, or `containerPath`. `Value`
carries the rejected value supplied by the validating option when one is
available; the public diagnostic boundary redacts string and `Mount` values,
so a string value read from a returned error can be `[REDACTED]`, while
container-name and port-specification failures keep their non-secret value
visible and numeric and boolean values remain inspectable. Environment and
label values are never copied into the typed error or rendered diagnostic
when they are rejected. Built-in wait validation failures are reported as
`ValidationError` values with `Option: "WithWaitStrategy"` and keep the
underlying `wait.ConfigError` detail.

`ValidationError.Err` is the source of truth for the rendered message and
unwrap chain. The exported `Message` field remains for source compatibility
but does not override `Err`. `Run` validates its image before invoking any
`Option`; `WithFiles` rejects a file that sets both or neither of `HostPath`
and `Content`, rejects non-permission `Mode` bits, rejects overlapping
`ContainerPath` destinations, and resolves and checks each host path is a
regular file or directory before image or container work. A `Content` slice is
bounded by `MaxCopyToContainerSize` at option evaluation.
Docker applies its complete local-volume-name grammar in `checkConfig` while Apple keeps its
backend-specific name rules. Copy paths are interpreted as POSIX paths with
the `path` package, and a negative `Container.Stop` timeout is rejected before
the CLI is called.

### The Container handle

The following signature inventory includes current-development methods. It is
not an executable source file:

```text
type Container struct {
    // unexported fields omitted
}

func (c *Container) ID() string
func (c *Container) Host(ctx context.Context) (string, error)
func (c *Container) MappedPort(ctx context.Context, port string) (int, error)
func (c *Container) Endpoint(ctx context.Context, port string) (string, error)
func (c *Container) ContainerIP(ctx context.Context) (string, error)
func (c *Container) State(ctx context.Context) (State, error)
func (c *Container) Exec(ctx context.Context, cmd []string, opts ...ExecOption) (int, io.Reader, error)
func (c *Container) ExecTo(ctx context.Context, cmd []string, output io.Writer, opts ...ExecOption) (int, OutputStats, error)
func (c *Container) Logs(ctx context.Context) (io.ReadCloser, error)
func (c *Container) LogsWithOptions(ctx context.Context, opts LogsOptions) (io.ReadCloser, error)
func (c *Container) LogsTo(ctx context.Context, output io.Writer, opts LogsOptions) (OutputStats, error)
func (c *Container) FollowLogs(ctx context.Context) (io.ReadCloser, error)
func (c *Container) FollowLogsWithOptions(ctx context.Context, opts FollowLogsOptions) (io.ReadCloser, error)
func (c *Container) FollowLogsToWithOptions(ctx context.Context, output io.Writer, opts FollowLogsOptions) error
func (c *Container) CopyToContainer(ctx context.Context, hostPath, containerPath string) error
func (c *Container) CopyContentToContainer(ctx context.Context, content []byte, containerPath string, mode fs.FileMode) error
func (c *Container) CopyFileFromContainer(ctx context.Context, containerPath string) (io.ReadCloser, error)
func (c *Container) Shared() *Container
func (c *Container) Created() bool
func (c *Container) Reused() bool
func (c *Container) Stop(ctx context.Context, timeout *time.Duration) error
func (c *Container) Terminate(ctx context.Context) error
```

`Stop` accepts a duration. A non-nil timeout must be non-negative; a
negative value is rejected before the CLI call. Both backends accept whole
seconds, so a positive sub-second timeout is rounded up, zero requests
immediate termination, and a value whose rounded seconds exceed the backend
limit (`math.MaxInt32` seconds for the checked CLIs) is rejected. The
timeout is added to the operation's query budget.

`Exec` is a finite, buffered operation. It returns the exit code with
combined stdout+stderr (a non-zero exit is a result, not an error);
this is kept for v1 compatibility. `WithExecStderr(w)` separates stderr:
`Exec` then returns only stdout and `ExecTo` streams stderr to `w`;
`WithExecMaxBytes` bounds stdout in that mode. If both streams use the same
comparable writer value (typically the same pointer), writes are serialized;
distinct wrappers and non-comparable dynamic types are not detected.
`WithExecStdin(io.Reader)` attaches the reader to the command's standard input
and adds `exec -i`; a nil or typed-nil reader is a `*ValidationError`. The
runner must implement `StdinRunner` directly or by embedding `ExecRunner`;
otherwise Exec/ExecTo return `ErrUnsupportedCapability` before invoking the
backend. Command completion and cancellation close the child's stdin pipe and
a closable reader, then await that copy for a bounded grace. Go cannot
interrupt a read on a non-closable reader: such a copy can outlive the run
until the caller's reader returns, while the child is still terminated and
reaped. A non-EOF read failure is returned with the command result even when
the command exits successfully. Callers must supply input that reaches EOF or
whose Close unblocks a pending read. When the
caller's context has no deadline, Exec applies a 30-second default. For a positive
`WithExecTimeout(d)`, the effective deadline is the earlier of `d` and
the caller's deadline. `WithExecTimeout(0)` only disables the library
default for a deliberately long-running command; it does not remove a
caller deadline. Start persistent processes as the container's main
command (`WithCmd`) and use `FollowLogs` for their output rather than
holding an Exec call open.

On backend, timeout, or cancellation errors, Exec retains partial
stdout+stderr in its reader and returns the classified error; a
CLI-reported exit status, when available, remains in the first return
value. A context error that actually races with a launched command is
classified independently of that status. This matters on Windows, where
`Process.Kill` can report the killed process with exit code `1`; the
status remains observable but does not suppress the typed error. A
later verification inspect that consumes the deadline does not by itself
produce `ExecTerminationError`.
Cancellation is owned by the local command lifecycle. On Unix targets with a
stable process identity, process-group termination is attempted only while the
direct child handle still owns the process. On Linux, the numeric group signal
also requires `waitid(WSTOPPED|WNOWAIT)` to confirm the stopped state; if that
ownership proof is lost, the pidfd is used directly and the former PGID is
never signaled. The direct child is also killed after a successful group signal
because it may have changed process groups. Unix targets without that identity
use the direct child handle conservatively. After
the child is reaped, no former numeric group ID is used. Windows retains an
`OpenProcess` handle and terminates only the direct child with
`TerminateProcess`; detached or reparented descendants are outside that
guarantee.
The supported backend CLIs do not expose a common exec-instance kill
operation, so when active-child evidence is available Exec returns
`*ExecTerminationError` (also `errors.Is(..., ErrExecTerminationUnsupported)`)
rather than claiming that the daemon-side process stopped. A conservative
direct-handle fallback may return only the context error. A successful
already-finished-child termination is not treated as
active-process evidence. Callers must terminate the container or use
backend-specific cleanup. Callers must read the output reader even when the
error is non-nil. On Linux the stable identity is a pidfd-backed process
reference; kernels without pidfd support use the same conservative direct-handle
fallback as other Unix targets.
Windows-specific lifecycle tests are build-constrained and run in the
`windows-latest` unit job, including the exit-259 active-child case.
`LogsWithOptions{Tail, Since}` bounds snapshots for long-lived reuse
containers; `MaxBytes` can additionally cap the response. `Terminate` is generation-guarded: it refuses to delete a
name recycled by another process (see Reuse below).

### Output policy

CLI-backed output has two explicit modes. The historical snapshot and
reader APIs (`Exec` without `WithExecMaxBytes`, `Logs`, and a zero
`LogsOptions.MaxBytes`) keep their complete-output behavior during the
compatibility period. They are retained for existing callers but are
deprecated for output that is not trusted; a future minor release may
change their default. New code should use a positive
`WithExecMaxBytes` or `LogsOptions.MaxBytes`, or stream directly with
`ExecTo` / `LogsTo`.

`LogsOptions.Tail` is a backend line-based tail (`--tail` on Docker, `-n` on Apple) and
`Since` is a backend timestamp filter. `MaxBytes` is applied after
that selection and is a **prefix** cap: it retains the first bytes of
the combined stdout/stderr arrival stream, not a byte tail. The same
prefix policy applies to `WithExecMaxBytes` and to `LogsTo`. The wait
failure log path is intentionally different: it keeps a trailing
1 MiB of the backend's bounded log tail (`--tail` on Docker, `-n` on Apple) so the latest diagnostic
survives. Legacy unbounded readers
retain stdout-then-stderr concatenation; bounded and streaming captures
use observed arrival order when the runner implements `RunTo`, while the
compatibility adapter for a legacy-only runner writes stdout then stderr.

A positive byte limit applies to combined stdout and stderr. The child
process is drained after the retained prefix is full, so truncation
cannot leave it blocked on a pipe. Bounded readers expose
`Truncated() bool` and return `ErrOutputTruncated` as their terminal
read error after yielding the retained prefix. `OutputStats` reports
both total observed bytes and whether a limit discarded data.
`FollowLogs` is deliberately an uncapped long-lived stream; its caller
controls the reader and backpressure. A sink failure is never converted
into a successful result: `RunTo`, `ExecTo`, and `LogsTo` preserve a
writer error alongside any CLI terminal error, and bounded snapshot
APIs return a partial reader on infrastructure, cancellation, launch,
and missing-container failures.

The wait adapter does not buffer `ForExec` output by default: it sends
both streams to `io.Discard` through `ExecTo`. When a strategy configures
an output matcher, the adapter exposes `ExecCommandOutput` through the
optional `wait.ExecOutputTarget` interface and caps the retained prefix
at 64KiB through `WithExecMaxBytes`. Failure diagnostics keep the
trailing 1 MiB of the backend's bounded log tail and redact it before it
is attached. The CLI runner exposes direct streaming through `RunTo` for
`ExecTo` and `LogsTo`; runners implementing only the historical `Run`
interface are adapted for those methods by buffering their returned output,
but such adapters cannot provide a hard peak-memory bound before their own
`Run` returns. The large-output
integration check verifies bounded forwarding and draining, not peak
host memory; RSS measurement would require an external sampler.

`LogsOptions` now contains `Tail`, `Since`, `Timestamps`, and
`MaxBytes`. Go cannot extend a struct without breaking old unkeyed
literals, so this pre-1.0 release makes the source break explicit:
callers must use keyed `LogsOptions` literals. This is preferable to
maintaining a second, subtly different options representation. The
internal ExecRunner diagnostic is separate again: each failed
invocation keeps a bounded trailing stderr window for `CLIError`
classification, and `Error` redacts that window before rendering at most
the trailing 64 KiB. `Run` and caller-owned `RunTo` sinks retain their
own documented behavior.

`Exec` returns the exit code and combined stdout+stderr. A command
that runs in a running container and exits non-zero is a result rather
than an infrastructure error; a stopped or unreachable container can
still return an error. `WithExecEnv`, `WithExecUser`, and
`WithExecWorkDir` configure an individual exec invocation; environment
values use the same temporary-file mechanism as `WithEnv`. `Logs` and
a supported `LogsWithOptions` call return a finite snapshot because the
backend command finishes, but neither imposes a byte limit by itself.
`Logs` requests all output. `LogsOptions` is backend-specific: Docker
supports `Tail`, `Since`, and `Timestamps`, while the checked Apple Container
CLI versions use `-n` for a tail and have no `--since` or `--timestamps`
option. The Apple backend maps `Tail` to `-n` and rejects `Since` and
`Timestamps` with `ErrUnsupportedCapability`. A requested window's size still
depends on the container output. `FollowLogs` is intentionally an unbounded
stream and continues until its reader is closed or its context is cancelled;
`FollowLogsWithOptions`/`FollowLogsToWithOptions` apply the same fields to that
stream through `FollowLogsOptions`, where a zero `Tail` replays all available
history. `LogsOptions` and `LogsWithOptions` are recorded in the `0.3.0`
section of `CHANGELOG.md`; the `FollowLogsOptions` variants are newer.
`Terminate` is generation-guarded: Apple name deletion requires a valid
creation generation, Docker deletion uses the immutable UID, and the reuse
and failed-create paths require those ownership facts before deleting.


`Terminate` maps to `container delete --force` on Apple Container and
`docker rm --force` on Docker. It treats a recognized backend not-found
CLI failure as success, including an inspect response that does not contain
the requested target, so its idempotence claim covers not-found and
successful deletion. A malformed inspect response is an error rather than a
silent success, and unrelated delete failures still propagate.
`Cleanup(t, ctr)` and `TerminateContainer(ctx, ctr)` are nil-safe
helpers preserving the testcontainers-go idiom of registering cleanup
before checking `Run`'s error. `TerminateContainer` uses the caller's
context; `Cleanup` and `StrictCleanup` pass a context bounded by
`terminateTimeout` (30 seconds by default) so the previous default teardown
budget is retained.

`CopyFileFromContainer` is a Docker-only copy-out operation that requires
safe host file-open semantics. Docker streams the tar archive from `docker
cp <id>:<path> -` to stdout. The archive must contain one regular-file entry;
its header is checked before any body bytes reach the host, and the CLI is
terminated as soon as the header reports a size above
`MaxCopyFileFromContainerSize`. The body is copied through a bounded writer
into a private 0600 file, so an over-limit or non-regular entry is rejected
without staging its bytes on the host. After extraction the private file is
checked with Lstat and opened without following links, and the opened
descriptor must identify the inspected file. Apple Container's CLI cannot
preserve or reject all source file types before the host opens the result
and does not implement the streaming copy-out, so the method returns
`ErrCopyFileFromContainerUnsupported` without invoking `container cp`.
The configured runner must implement the streaming `RunTo` extension
(`ExecRunner` does); a custom runner that only implements `Run` fails closed
with the same error instead of buffering the copy-out stream in memory.
Docker copy-out requires both the client and server to be at least 29.7.0;
the method verifies those versions before creating its private temporary
directory or invoking `docker cp`, and fails closed with the same error if
verification fails. Hosts without no-follow/nonblocking file-open support
fail closed with the same error. On Windows, Go 1.23 through 1.25 do not
propagate the required Windows file flags through `os.OpenFile`, so Docker
copy-out requires Go 1.26 or newer. The returned reader remains bounded by
`MaxCopyFileFromContainerSize` if the staged file grows after the copy.
`CopyToContainer` remains available on both backends.

`CopyToContainer` accepts a regular file or directory and opens every
source entry once without following a final link; directory children are
opened relative to the already-open parent handle. It copies from those
handles into a current-user-only staging root before invoking either CLI.
`CopyToContainer` keeps the backend `cp` convention: a directory source can
nest under the basename of an existing `ContainerPath`. `WithFiles` uses the
same snapshot path and accepts a file or directory; a symlink or special file
root is rejected when the option is applied, before any backend call, and a
symlink or special file inside a directory fails the snapshot. A directory
root passes the `<staged>/.` source form so the contents land in
`ContainerPath` instead of nesting under the source basename; repeated reuse
attaches therefore do not stack directories. Docker documents this source
form; Apple receives the same form and is covered by the Apple integration
suite, which skips when that backend is unavailable. Concurrent `WithFiles`
copies require non-overlapping `ContainerPath` values: an exact duplicate or a
cleaned directory-prefix relationship is rejected at option evaluation so the
same input cannot yield completion-order-dependent contents. Separate staging
and CLI deadlines prevent filesystem work from consuming the CLI budget, while a
caller deadline remains authoritative for both. Directory snapshots are
bounded by file bytes, entry count, depth, and aggregate source-path metadata. They intentionally preserve only names, bytes,
and Unix permission bits; timestamps, ownership, setuid/setgid bits, ACLs,
extended attributes, alternate data streams, sparse layout, and hardlink
identity are not preserved.

`File.Content` and `CopyContentToContainer` write in-memory bytes as one
regular file through the same current-user-only staging root. The staged file
is created at `0600`, then changed to `File.Mode` (or the `mode` argument)
when that is non-zero; zero preserves a host file's permissions and defaults
content to `0600`. Non-permission bits are rejected, and zero therefore
cannot request mode `0000`. Content has the same `MaxCopyToContainerSize`
bound, uses a fixed staging name that is not derived from the container path,
and is never included in argv, errors, or diagnostics. Staging is removed on
success, failure, and cancellation, including a failure during the backend
copy.

## Connection endpoints

testcontainers' Docker implementation publishes container ports to
random host ports and connects to `localhost:<mapped>`. On Apple
Container this is not the default.

For Apple Container, `Host` returns the container's real IP (from
inspect's first `status.networks[].ipv4Address`, CIDR suffix stripped),
and `MappedPort` returns the container port unchanged. Docker uses a
published host endpoint by default instead: local daemons publish on
loopback, while detected remote daemons use a remote-safe binding.
Three reasons for the Apple direct-IP default:

- Apple Container has no random port assignment; grabbing a free host
  port up front races between "find free port" and "start container"
  (container-rs documents the same race as a known limitation). Direct
  IP connection consumes no host ports, so the race does not exist.
- With no host-port collisions, parallel test runs scale without
  limit.
- No port-forwarding proxy is involved, avoiding its failure modes
  (silently truncated large transfers have been reported).

For a local Docker daemon, when a client demands a `localhost` endpoint
(or the container IP is unreachable in a given setup), publish explicitly
with `WithPublishedPort("127.0.0.1:15432:5432")`. This loopback example
is local-only; a non-loopback `DOCKER_HOST` rejects loopback bindings.
Omitting the host IP passes the spec through unchanged, so the daemon
binds the port on all interfaces; include a loopback host IP for local
tests.
For a detected non-loopback `DOCKER_HOST` daemon, use a remote-safe
binding and endpoint instead. `Host`, `Endpoint`, `MappedPort`, and
`ContainerIP` resolve through an identity-checked dynamic inspect with a
short (~1s) TTL shared across `Shared()` handles so readiness polling
does not re-inspect on every 100ms retry, while stale network and port
data are still not retained indefinitely. Incomplete results (no
usable IP on direct-IP backends, or no host binding on published-port
backends) are not treated as cache hits. `State` always re-inspects so
lifecycle fail-fast paths stay immediate.

`MappedPort` and `Endpoint` return `ErrPortNotExposed` for ports that
are neither declared via `WithExposedPorts` nor explicitly published, or
for a declared port with no usable host binding. The declarations also
feed wait strategies: `ForExposedPort` uses the first exposed TCP port,
falling back to the first published TCP port. An empty `Target.Endpoint`
port selects the same TCP declaration.

Immutable identity (UID, image, labels) is cached after validation;
dynamic network, IP, and port-binding data use the short TTL above on
endpoint reads, while `State` refreshes on every call. For Docker with
multiple networks and no top-level address, the IP comes from the first
network with a non-empty address in lexicographic network-name order.
Docker's `host` and `none` network modes cannot create
library-managed port bindings.
Externally isolated networks (`Internal: true` or an isolated bridge
gateway mode) are rejected for the same endpoint contract.
For an explicitly selected non-default network, `Run` inspects it before
any image or container command and returns `*ConfigError` when either
`WithExposedPorts` or `WithPublishedPort` is combined with an incompatible
network. `host` and `none` publish combinations are rejected before
startup.

Host mode without port declarations remains available.
`Host` returns the client-facing daemon host, while `MappedPort` and
`Endpoint` refuse to infer a service port from the host namespace.
None mode has no reachable host, so `Host` returns an error matching
`ErrNoReachableHost`. Endpoint resolution verifies both the requested and
actual network mode and the inspected binding instead of trusting the
publish string; mismatches match `ErrNetworkMismatch`.

When `WithNetwork` is omitted, Docker receives no synthesized
`--network bridge` flag. The daemon chooses its platform default
(`bridge` on Linux, `nat` on native Windows). Inspect's special
`HostConfig.NetworkMode == "default"` is matched against the concrete
names in `NetworkSettings.Networks`, so a pre-existing default container
can be reused without treating omission as a wildcard for `host`, `none`,
or arbitrary named networks. The daemon server OS is also queried for the
authoritative platform default; a user-defined `bridge` on Windows or
`nat` on Linux is rejected, and an unavailable identity fails closed with
`ErrNetworkMismatch`.

Docker handles retain the immutable ID printed by `docker run --detach`.
Inspect for Host, Endpoint, lifecycle operations, and reuse targets that
ID and validates the returned identity. Network, IP, and port-binding
fields are dynamic and are refreshed for every operation; only immutable
identity (UID, image, and labels) is cached.

IP addresses are canonicalized with `netip`, so expanded IPv6 loopback
and `::` compare correctly with Docker inspect output.
An unspecified IPv6 bind resolves to `::1`, preserving its address
family.
On a remote daemon, an inspected loopback binding returns
`ErrEndpointUnreachable`; rewriting it to the remote host would not
reach the daemon's loopback listener.

`MappedPort` and `Endpoint` error with `ErrPortNotExposed` for ports
not declared via `WithExposedPorts` or `WithPublishedPort`, and for
declared ports without a usable host binding.
The declarations also feed wait strategies (the default port of
ForListeningPort, for example).

## Wait strategies

Apple Container has neither healthchecks nor a wait command, so
readiness is decided entirely client-side. The `wait` subpackage
provides:

- `wait.ForLog(pattern)`: read the `FollowLogs` stream until a
  substring (or a regular expression via `AsRegexp`) appears. Matching
  is per line; `WithOccurrence(n)` changes the required count. This
  strategy is stream-based rather than poll-based. A line longer than
  1 MiB never ends the wait: the scanner retains its first and last
  512 KiB, matches each window, skips the middle, and keeps reading. A
  match spanning the skipped middle is not observed. For a regular
  expression, a match touching the inner edge of a window is ignored only
  when the expression contains an assertion that could depend on the
  skipped middle (`$`, `\b`, or `\B` at the prefix end; `^`, `\b`, or `\B`
  at the suffix start). Leading `^.*` and trailing `.*$` are redundant for a
  single log line and do not trigger the edge filter. A prefix match that
  reaches the inner edge consumes the first suffix match so one match is not
  counted twice.
- `wait.ForListeningPort(port)`: poll a TCP connection to the resolved
  endpoint and, when supported, verify the container-side LISTEN state.
  `WithHostOnly` skips the container-side check.
- `wait.ForExposedPort()`: use the first exposed TCP port, falling back to
  the first published TCP port when no exposed TCP port is declared.
- `wait.ForHTTP(path)`: send an HTTP request to the resolved endpoint
  until its status matches (2xx by default; change it with
  `WithStatusCodeMatcher` or a single accepted code with
  `WithStatusCode`). `WithPort` and `WithMethod` select the target, and
  `WithBody` sends a request payload with every poll. The `0.3.0` section of
  `CHANGELOG.md` records `WithHeaders`, `WithHeader`, `WithBasicAuth`,
  `WithTLS`, `WithTLSConfig`, and `WithHTTPClient`; these setters are not in
  `v0.2.0`.
  `WithResponseMatcher(func(io.Reader) bool)` checks up to 64KiB of an
  accepted response body, and a false verdict is retried.
  `WithAllowInsecureTLS` is for tests only: it sets
  `TLSClientConfig.InsecureSkipVerify` and therefore disables certificate
  verification. `WithFollowRedirects(false)` installs a `CheckRedirect`
  returning `http.ErrUseLastResponse`, so the redirect response itself is
  validated; `WithRequestTimeout` bounds one request independently of the
  startup timeout.
- `wait.ForHealthcheck()`: wait until Docker reports the image's
  `HEALTHCHECK` as healthy. `starting` keeps polling and `unhealthy` is
  terminal by default; `WithFailOnUnhealthy(false)` treats `unhealthy` as
  transient and keeps polling until the check recovers or the wait times out.
  An image without a HEALTHCHECK fails immediately with a `*wait.ConfigError`,
  and the Apple backend rejects the strategy before creating a container.
- `wait.ForExec(cmd)`: run a command through the backend CLI until it
  exits with an accepted code (0 by default). Each attempt has a timeout
  derived from the poll interval (1–5s); `WithExecTimeout` overrides it.
  `WithResponseMatcher(func([]byte) bool)` and `WithOutputContains` also
  require the command output to match, after the exit code is accepted.
  They use the optional `wait.ExecOutputTarget` interface; a target
  without it fails immediately with a `*wait.ConfigError`, and the
  container adapter retains at most 64KiB of output. Without a matcher
  the output is discarded as before. `WithUser`, `WithWorkDir`, and
  `WithEnv` set the readiness command's execution context and use the
  optional `wait.ExecOptionsTarget` interface; a target without it fails
  immediately with a `*wait.ConfigError`, and environment values are
  registered for diagnostic redaction.
- `wait.ForExit()`: wait for a one-shot container to stop. Exit code 0 is
  accepted by default and any other result fails immediately;
  `WithExitCode` accepts one code and `WithExitCodeMatcher` replaces the
  check. The strategy polls the optional `wait.ExitCodeTarget` interface,
  so a custom target must implement it (the container adapter reports one
  fresh inspect's state and exit code). A stopped container without a
  backend-reported exit code fails immediately instead of assuming zero.
  `ForExit` is for jobs such as migrations and seeders, not long-lived
  services; `ForAll` and `ForAny` require the container to be running
  after every child succeeds, so use it outside a composite.
- `wait.ForFunc(fn)`: call `fn(ctx, target)` once per poll and accept nil.
  Non-nil errors retry and the latest one is reported on timeout; an
  error wrapping `context.Canceled` or one classified as permanent (for
  example `ErrInvalidConfiguration`) ends the wait immediately;
  per-attempt deadline errors are retried. `WithExitCheck(false)`
  disables the stopped container guard for callbacks that intentionally
  wait for container exit, but only for the ForFunc poll: `ForAll` and
  `ForAny` run their own lifecycle monitor and final check against the
  real target, so a composite still fails when the container exits. A
  callback that observes container exit must be used outside a
  composite.
- `wait.ForSQL(port, driver, dsn)`: poll `database/sql` with
  `db.PingContext` (or a `WithQuery` readiness statement) against the
  resolved host and port. Each attempt runs under a 3s deadline, so a
  stalled handshake is retried instead of consuming the startup budget;
  `WithAttemptTimeout` overrides that per-attempt deadline. `WithQueryMatcher`
  validates the rows returned by `WithQuery`: a false result or a retryable
  matcher error starts another poll, while a permanent error such as one
  wrapping `ErrInvalidConfiguration` ends the wait immediately.
  The package imports no driver; the caller registers one and passes its
  name, and an unregistered driver is rejected by `Validate` (and so by
  `WithWaitStrategy` before container work) as well as at the start of
  the wait. `dsn(host, port)` builds the connection string per attempt;
  host has no IPv6 brackets, so URL-style DSNs should use
  `net.JoinHostPort`. The strategy keeps no per-wait state, so one value
  can be reused for concurrent waits. The DSN and its password-derived
  forms are registered for redaction of that wait's error only; a log
  tail attached later by a higher-level helper is outside that
  redaction.
- `wait.ForAll(strategies...)` / `wait.ForAny(strategies...)`:
  composition. Child strategies keep their own settings. The exported
  `AllStrategy` and `AnyStrategy` types, recorded in the `0.3.0` section of
  `CHANGELOG.md`, expose `WithStartupTimeout` to bound the whole composition;
  they do not expose `WithPollInterval`. The `v0.2.0` functions return
  an interface without a composite timeout setter. Zero or a negative
  composition timeout leaves the composition unbounded; child timeouts
  still apply.

Every leaf strategy carries `WithStartupTimeout` (zero means 60s) and
`WithPollInterval` (zero means 100ms, except `ForExec`, which defaults to
250ms, and `ForExit`, which backs off from 100ms to a 1s cap). For `ForLog`, the poll interval is the delay before reopening a
stream that ends before the pattern is found. A stopping, stopped, or
paused container fails the wait without burning the remaining timeout.
Created, restarting, unknown, and transient inspect states remain
retryable; transient log-stream open and EOF failures reopen the stream,
while a terminal log-stream error is returned. A marker match is accepted
only after a bounded final lifecycle observation reports `Running`; `ForLog`
therefore targets long-lived services rather than one-shot job completion.
`ForLog` counts occurrences across reconnects after de-duplicating the
replayed log prefix, including oversized lines matched through their retained
edge windows. A failed
non-reuse `Run` wait rolls the container back and, when the bounded log
fetch succeeds, attaches a log tail capped at 1MiB to the error; a reuse
wait leaves the shared container in place.

`ForListeningPort` and `ForExposedPort` are TCP-only probes.
`ForListeningPort` rejects `/udp` and malformed specifications with a
`*wait.ConfigError` before probing. `ForExposedPort` selects the first TCP
port declared via `WithExposedPorts`, falling back to the first TCP
published port when there is no exposed TCP declaration; a UDP-only
declaration is never used as a TCP probe.

| API | TCP | UDP |
|---|---|---|
| `WithExposedPorts` / `WithPublishedPort` | Accepted | Accepted for endpoint/publish configuration |
| `wait.ForListeningPort` | `PORT` or `PORT/tcp` | `*wait.ConfigError` before probing |
| `wait.ForExposedPort` | First TCP exposed port, else first TCP published port | Skipped; no TCP port yields `ErrPortNotExposed` |

The strategy contract is:

```text
type Strategy interface {
    WaitUntilReady(ctx context.Context, target Target) error
}
```

`Target` is a small interface exposing `Endpoint`, `Running`,
`FollowLogs`, and `ExecCommand`. `*container.Container` is adapted to
it. `Target` does not expose `ContainerIP`; connection strategies use the
resolved endpoint, which is the right abstraction for both direct-IP
Apple Container and published-port Docker. `Target` keeps its original `Running`
method for custom-strategy compatibility. Targets that distinguish startup
transitions also implement the optional `StateTarget` interface; built-in
strategies prefer `State` and fall back to `Running`. Port strategies use
optional `PortListenTarget` checks to confirm the container-side LISTEN
state; unsupported targets use the host connection alone. Docker healthcheck
waits use the optional `HealthTarget` interface; `ForHealthcheck` returns a
`*wait.ConfigError` for targets that do not implement it. `ForExec` output
matchers use the optional `ExecOutputTarget` interface and return a
`*wait.ConfigError` when the target does not report command output. `ForExit`
uses the optional `ExitCodeTarget` interface and returns a `*wait.ConfigError`
when the target cannot report completion. `ForExec` execution options use the
optional `ExecOptionsTarget` interface and return a `*wait.ConfigError` when a
configured user, working directory, or environment is unsupported.
`container.Run` adapts `*container.Container` to these interfaces. The
dependency points from `container` to `wait`, never back, avoiding an
import cycle.

## Cleanup

The library has separate normal, rollback, failed-create, and
best-effort abnormal-exit paths. Their error visibility is intentionally
different.

**Normal path**: `Cleanup(t, ctr)` registers `Terminate` via
`t.Cleanup`. `TerminateContainer(ctx, ctr)` is the nil-safe deferred-style
helper. It uses the caller's context; `Cleanup` and `StrictCleanup` bound
the complete teardown with `terminateTimeout` (30 seconds by default). A
termination error from `Cleanup` is sent to the test log;
`TerminateContainer` returns its error to the caller.

`Container.Kill(ctx, signal string)` takes exactly one signal. An empty
string selects the default SIGKILL; a non-empty signal must be a positive
number or an uppercase signal name, and is passed to the backend unchanged.
A flag-shaped, lowercase, or control-character spelling is rejected as a
validation error before the backend runs.

**Post-create rollback**: when a non-reuse `Run` fails while copying
files or waiting for readiness, it calls `Terminate` for the handle it
created. If that deletion fails, the returned error includes the
original failure and a message saying that the container was left
behind. A wait error also includes a log tail when the bounded log fetch
succeeds.

**Failed create**: if the backend `run` command itself fails,
`cleanupFailedCreate` makes a separate best-effort attempt. It skips
name conflicts, and only inspects and deletes a container carrying this
process's managed and session labels. The creation label must be present
and match this run; an absent or mismatched label is never deleted. This
is a best-effort replacement guard, not a transactional guarantee. Errors
from its lock, inspect, or delete operations are not joined to the
returned `Run` error.

**Abnormal exit**: when the parent process exits and its reaper pipe
closes, a self-executed Go watchdog attempts force-deletion. An
uncaught process-terminating panic, `SIGKILL`, and `os.Exit` close the
pipe; a recovered panic does not. The reaper accumulates registrations
while the parent is alive and only deletes after EOF. It is insurance,
not a transactional guarantee, and a host that cannot self-execute has
no reaper at all: registration is a no-op instead of falling back to a
shell. Registration and per-entry delete errors are not returned to
`Run`; repeated spawn failures are logged once after the retry limit,
and delete failures are ignored. Each backend call is bounded with an
`exec.CommandContext` timeout, and the whole reap has an overall budget
past which no new backend calls are issued. A bounded worker pool starts
the next entry as soon as any worker finishes. If the budget expires with
entries still queued, the reaper reports the unstarted count without
naming container IDs.

**Reaper reports** are appended to
`<UserCacheDir>/containergo/reaper.log` (a private user-owned `0600`
regular file on Unix, or a current-logon-only DACL on Windows), bounded to
64 KiB. Each line starts with a UTC timestamp and the writing PID. A report
that would pass the bound truncates the file first, discarding all earlier
reports, so only the newest report remains and the file never grows past
the cap. `CONTAINERGO_REAPER_LOG` selects another destination path. Each
report validates the destination as a regular file owned by the current
user with private permissions; an unusable destination drops the file
report instead of falling back to stderr. The self-executed child does not
write to stderr (its stderr is the null device), so it cannot hold an
inherited stderr pipe open. A file lock serializes the size check,
truncation, and append across reaper processes. The log is created on the
first report and covers the budget-expired count and lock timeout/failure
notices; the spawn give-up notice is written once to the standard logger
and also mirrored to the reaper log. The reap budget and worker-pool size
are read from `CONTAINERGO_REAPER_BUDGET_SECONDS` (default 120) and
`CONTAINERGO_REAPER_PARALLEL` (default 4); malformed or non-positive values
fall back to the defaults, and the unprefixed `REAPER_BUDGET_SECONDS` and
`REAPER_PARALLEL` names are ignored.

**Recovering leftovers**: the watchdog cannot help after the local
process tree or runner VM is destroyed (for example on CI cancellation or
`go test -timeout`), on a host that cannot self-execute, or for containers
that outlive the local environment on a remote Docker daemon. The supported
recovery pattern is to call `Prune(ctx)` from `TestMain` before and after the
suite. `Prune` removes stopped and created managed containers from any session;
running containers remain. On Docker it also removes managed networks as
described below. `WithPruneOlderThan(d)` restricts
a sweep to candidates the backend reports as created before now-d and
leaves candidates whose creation time is unknown, so a shared or remote
daemon does not lose another job's recent containers. `WithPruneLabel`
adds exact-or-presence label filtering (daemon-side on Docker, client-side
on Apple) and rechecks the inspected candidate. `WithPruneDryRun` returns
the candidates a real prune would remove without deleting them or changing
reaper state. This is recovery, not a replacement watchdog.

The reaper is started lazily for a real CLI container on the non-reuse
path. Every created container is pre-registered under its name and
creation generation before the backend create starts. After a successful
create, the library verifies the managed/session/creation labels and then
registers Docker's full 64-hex immutable ID as an additional entry.
Name-addressed entries (Apple always, and Docker until `run` returns its
ID) are inspected and deleted under the same per-name `flock` as ordinary
generation-checked deletion, and the reaper checks the creation label
before deleting. An external CLI delete/recreate does not take that lock
and remains outside the guarantee.

Docker ID entries are deleted by ID without a name lookup. If a backend
returns no parseable ID, the name-and-generation path remains the deletion
target.

**Managed networks**: `Client.NewNetwork` pre-registers the network name and
creation generation before `network create` and, after success, replaces that
entry with Docker's immutable network ID. Network entries live
under a separate global reaper key with the `network rm` subcommand, inspect
with `network inspect`, verify the creation label, and delete by the
inspected immutable ID. `Network.Remove` and a successful prune sweep
unregister both the name/generation and ID records. A network create failure
inspects the name and removes only a network whose managed and creation
labels match that call; cleanup failures are joined as
`*NetworkCleanupError` (matching `ErrCleanupFailed`). The container and network
reapers are separate children that start together at EOF, so the network child
retries `network rm` while Docker reports active endpoints until the container
child finishes or the overall reap budget expires. Retries run on later passes
with exponential backoff after every worker slot is released, and duplicate
network entries are deduplicated by the immutable network ID so in-use
networks cannot starve unrelated entries. Apple Container creates no managed
networks and therefore has no network reaper entries.

**Reaper staging exposure (legacy)**: the current reaper decodes inspect
output in memory and does not write raw JSON to disk. Versions before that
change used an un-namespaced `mktemp` file;
a reaper killed during inspect could therefore leave a file containing
environment data. Those names are not safely attributable to this library.
Before cleanup, stop container-go and reaper processes, then use a
metadata-only listing of regular files owned by the user in the effective
`TMPDIR`, restricted to the affected time window. Do not print or grep file
contents, follow symlinks, or run a broad recursive delete. Remove only
files positively tied to the affected run, and rotate credentials that may
have appeared in inspect output. The current reaper does not create these
files, but old installations are not covered by a no-leak guarantee.

**Session labels**: every created container carries

- `com.github.hirokazumiyaji.container-go`: `true` (managed-by marker)
- `com.github.hirokazumiyaji.container-go.session`: a per-process
  random ID
- a creation generation label, and, for reuse, the reuse/group labels

Managed Docker networks carry the same managed, session, and creation labels
(without reuse labels); their custom labels come from `WithNetworkLabels`.

The Apple CLI has no label filter, so orphan sweeps filter
`container ls -a --format json` client-side. `Prune(ctx)` removes the
containers selected by the active backend's managed filter. Apple selects
the stopped and created states. Docker selects the exited, dead, and created
states; running containers are not selected. On Apple, each candidate is
re-inspected and re-verified (generation, session, managed/reuse/group
labels, stopped or created state) under the stable per-name lock before
deletion.
On Docker, after the container pass, `Prune` lists managed networks, inspects
each candidate, verifies the managed and creation labels, skips networks with
attached endpoints, skips networks referenced by any remaining container
(including a created container whose endpoint is not attached yet, queried
with `ps --all --filter network=<name>`), and retains networks newer than the
default minimum prune age (10 minutes) so a network between create and its
first container attach is not reclaimed. A container already selected for
removal by the same prune pass is ignored for this reference check, so a dry
run reports the same network candidates as a real prune. It then deletes the
rest by immutable ID. The network pass honors `WithPruneOlderThan`,
`WithPruneLabel`, and `WithPruneDryRun` and appends removed network IDs to the
returned slice. A per-network inspect, container-reference, or remove failure
leaves only that network in place; the sweep keeps checking remaining
candidates until the overall prune context ends, and returns the collected
errors joined with the removed IDs.

Package-level `Prune` intentionally accepts only backend-neutral
`PruneOption` values and no Docker target options. A caller that needs a
specific Docker daemon or context creates a `Client` with
`WithClientDockerHost` or `WithClientDockerContext` and uses
`Client.Prune`. `Pull` keeps its pull-specific target options
(`WithPullDockerHost`, `WithPullDockerContext`); `Client.Pull` rejects them
because the Client already pins its target.

Setting `CONTAINERGO_KEEP=1` is a process-wide diagnostic switch. It disables
automatic deletion by `Cleanup` and `TerminateContainer`, skips reaper
registration, and suppresses automatic rollback on failed creates, `WithFiles`
copies, and wait strategy failures, leaving containers in place for
inspection. It does not suppress explicit `Container.Terminate` or
`Network.Remove`, and `Prune` or `PruneReuseGroup` can still delete containers
and managed networks. `WithReuse` also keeps its replacement behavior, so a
matching stopped or stale created reuse container can still be deleted and
recreated. Treat the variable as a debugging aid, not a global deletion lock.

Anonymous volumes survive `--rm`, so the library never creates one;
volumes must be named, and their lifecycle belongs to the caller.

## Reuse

`WithReuse` turns `Run` into a get-or-create for a stable `WithName`
(shared across processes on the same host). An existing container
must carry the current `WithReuse` marker, and every caller reruns its
readiness strategy. Image compatibility uses the resolved image identity
(digest or local image ID) rather than the original mutable tag.
A newly-created reuse container that fails its post-create identity or port
validation is removed before the error is returned.
Port compatibility is backend-specific. Docker compares auto-published
bindings for `WithExposedPorts` and checks explicit `WithPublishedPort`
bindings. Apple checks explicit published bindings, but the library's
Apple inspect model does not retain `WithExposedPorts` declarations, so
those declarations cannot be compared. Each Apple caller uses its own
exposed-port declaration against the shared container IP; use distinct
names when those declarations must be isolated. `WithFiles` is
copied for every caller, and `PullAlways` fetches the image before
attach; a failed attach copy returns an error without deleting the
shared container.
The compatibility check compares the image reference, declared and
published ports, and the Docker network identity.
An omitted Docker `WithNetwork` means the daemon-selected default. Docker's
special `default` inspect mode is resolved against the actual network names
(`bridge` on Linux, `nat` on native Windows), rather than being assumed to
be `bridge`; omission is not a wildcard for `host`, `none`, or a named
network.
Reuse checks compatibility against an inspect observation (the flight leader
reuses the ensure observation; waiters refresh their own) and re-verifies
before returning the handle. The final check accepts an identity-checked
observation no older than the ~1-second dynamic inspect TTL: after a wait,
that may be the wait's final lifecycle observation or an earlier probe within
the same window; without a wait, the ensure observation is accepted only when
no `WithFiles` copy ran and it is within that window. Otherwise reuse inspects
again by immutable Docker UID (or Apple creation generation), so a replacement
during a wait or a slow pull or copy is rejected.
A loopback binding inspected on a remote daemon fails with
`ErrEndpointUnreachable`.
`WithMemory`, user, working directory, entrypoint, command, mounts, custom
labels, the read-only root filesystem, init, DNS servers, and stop signal
must match the creation fingerprint stored in a reserved label on both
backends. A missing or different fingerprint returns `ErrReuseMismatch`, including when
all these options are omitted. The reuse group must also match exactly.
Recreate older containers before attaching.
Environment differences still attach unless `WithReuseEnvFingerprint` is
set; use distinct names when they matter.

`Container.Created()` reports whether the call owns creation of the
generation; `Container.Reused()` is its inverse, including through `Shared()`.
For `WithReuse`, creation ownership belongs to the flight leader when it
receives the shared result; if the leader is canceled before the flight
finishes, the first remaining caller that receives the generation claims that
ownership and reports `Created`, and callers that attach report `Reused`. If a
leader leaves after the flight finished while creation is still unclaimed, or
the flight finishes with no caller left to receive the generation, the library
discards a created generation with `cleanupReuseCreate` before removing the
flight entry, so a later `Run` creates a new generation and reports `Created`.
A creating owner whose context is canceled before `Run` returns a handle also
discards its generation on a best-effort basis. `CONTAINERGO_KEEP=1` leaves
these generations in place for debugging, and a failed discard is reported as
a `CleanupError` to a caller that observes it.
`WithPostReadyHook` runs after readiness for every caller. A hook failure
discards a generation created by that caller; an attach caller leaves the
shared container alone. The creator's hook is not a barrier for concurrent or
later attach callers, which can observe `ErrGenerationReplaced` if the
creator's hook fails; make cross-caller initialization idempotent or detect
completion through readiness. `WithTestLogger` follows container logs into
the test; a Docker reuse attach resumes slightly before attach time to tolerate
clock skew, while Apple has no `--since` and replays history.

Each creation carries a `creationLabel` (16-hex). Reuse requires the
managed marker, the `WithReuse` marker, a valid creation generation, and
(on Docker) a valid immutable UID before it adopts or recycles an existing
container. A stopped container, or a created container whose start is reported failed
(a non-zero exit code or Docker's `State.Error`) or whose creation time is
older than the 30-second grace period, is considered for deletion and
recreation only after ownership and image identity check pass; a fresh
created container is polled until it starts. A created container with an
empty or invalid generation is rejected rather than reaching a name-based
delete. `Terminate` also
requires a valid generation for Apple name deletion and a valid immutable
UID for Docker. `reuseRun` re-runs the ownership and compatibility checks
against the latest observation after the readiness strategy returns,
inspecting by immutable identity unless a fresh identity-checked observation
(at most about 1 second old) is available, so a replacement during the wait
is not adopted. Without a wait, the ensure observation is reused only while
it is within that window and no `WithFiles` copy ran; otherwise `reuseRun`
inspects again. `CONTAINERGO_KEEP=1` does not change these reuse rules: a
matching stopped or stale created reuse container can still be deleted and
recreated, and
`PruneReuseGroup` can still remove the group.

For Apple, inspect plus delete runs under a per-name `flock` in a persistent
lock directory at `<UserCacheDir>/containergo/locks`. The container name selects
one of a fixed set of hash buckets, so the lock directory cannot accumulate one
inode per name and is not a fixed path in a world-writable temporary directory.
A bucket collision only serializes unrelated names; it does not weaken the
exclusion, but a reaper that hits a collision waits behind the unrelated
creation and its bounded lock wait can leave that deletion for a later pass. That protects the ordinary
generation-checked `Terminate` and failed-create cleanup paths from
cooperating library processes on the same host, and the same per-name lock
covers Apple `Prune` and `PruneReuseGroup` candidate deletion. The reaper
uses the same lock and rejects a lock file that is not a regular file owned by
the current user with mode 0600. Processes that resolve a different cache
directory (for example a different `HOME` or `XDG_CACHE_HOME`) must set
`CONTAINERGO_LOCK_DIR` to the same path to share the lock namespace. An
external `container delete` plus re-create in the same window remains outside
the guarantee.
A Docker handle deletes by the immutable `Id` printed by `docker run` or
verified by inspect, so a same-name replacement does not share the
deletion target. Every Docker backend operation on the handle uses that
immutable ID; the inspect parser matches the requested ID or name and
rejects a mismatched object. These are different protections, but reuse
is not a general fail-closed guarantee against an untrusted process that
uses the backend CLI directly.

The watchdog reaper registers name-addressed containers by name and
generation, decodes the creation label from the backend's inspect JSON
(never a substring match), and skips deletion on mismatch. Docker's
immutable ID is registered as an additional ID entry and does not need a
name lookup. Each backend call carries a 10-30s context timeout so one
hung daemon call cannot wedge the rest. The leader's own pull/create uses
an independent
`runTimeout` budget; `reuseAttachTimeout` bounds only attach polling for
another process's container.

The pull flight collapses *concurrent* callers only: an entry is removed
when it completes, so a `Run` that happens after the previous one has
finished inspects the image again. That is the safe default, since an
image can be removed from the store between two `Run`s. `Run` therefore
pays one daemon round trip for the existence check every time, which
`WithImagePresenceCache(ttl)` can remove for callers whose store is
stable for the length of the run. The returned Option owns the cache, so
callers must reuse that Option across `Run`s; a fresh call creates an
empty cache. The cache holds only "present" answers - a cached absence
would have to be invalidated by the pull it triggered - and is keyed by
backend, image store (Docker client-config env for Docker), image, and
platform, since those stores are independent. Each cache holds at most 256
entries. At capacity a new entry evicts the earliest-expiring answer, so
TTL is an upper bound on retention rather than a guaranteed cache lifetime.
On Docker, `PullNever` always inspects: its contract is to fail when the image is
absent, so a cached answer must not stand in for the check.

## Security design

As a library that spawns subprocesses, these rules describe the intended
security boundary. The current reaper decodes inspect output in memory
and does not stage raw JSON; legacy staging files from older versions are
covered by the cleanup note below.

**No shell involvement**. Every CLI call passes an argv array to
`exec.Command`; no shell string is ever assembled. Container IDs enter the
watchdog only as validated stdin data, and the self-executed child decodes
that stream in memory. Name-addressed
entries must match the shared generic `nameRE` form
`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`; full Docker IDs must be lowercase
64-character hexadecimal strings matching `^[0-9a-f]{64}$`. The shared guard is
intentionally not the complete Apple contract: `appleEngine.checkConfig`
applies Apple's stricter 2–63-character `appleContainerNameRE` before a
container is created. The two layers together leave no command injection
through IDs.

**No environment variables on argv**. `--env key=value` exposes values
to every user via `ps`. Because environment variables are the main
channel for secrets, Unix writes them to a 0600 file in a 0700,
current-user-owned directory under the canonical `os.UserCacheDir()` path
and passes `--env-file`. Existing symlinked ancestors are resolved once;
`..`, symlinked storage roots, and writable untrusted ancestors are
rejected, and `TMPDIR` is not trusted. A version marker, owner/mode
checks, an expected-child allowlist, and a writer lock held for the
whole backend call bound crash cleanup. A staging directory becomes
eligible for cleanup after 24 hours. Marker-before-lock and tombstoned
partial-removal states are self-healing, while an unmarked, replaced, or
unexpected entry fails closed and requires manual inspection. Cleanup
errors are returned and retried. Windows uses different primitives and
does not share the Unix staging/tombstone machinery. The root, every
environment directory, and every file are created directly with a
protected DACL granted only to the current logon (plus Administrators and
LOCAL SYSTEM), every component is rejected if it is a reparse point, and
`LockFileEx` provides the root and writer locks. There is no staging name,
no tombstone hand-off, and no pending-cleanup state: the owner removes the
env file and marker while still holding the writer lock, deletes the lock
file last, and only then removes the empty directory. A stale scan treats
a free writer lock as a dead owner, revalidates the DACL, marker, and
expected children, and reclaims the directory while holding that lock.
Directories that never got a writer lock (a crash during creation) cannot
contain the env file and are reclaimed only after the same 24-hour age
gate; a partially written marker is treated as removable. Removal is
sequential and stops at the first failure, so a transient failure on the
env file leaves the marker and writer lock in place. The owner keeps that
writer lock across retries and releases it when cleanup gives up (a
non-retryable failure or an exhausted budget), leaving the directory in
its normal shape (a valid marker whenever the env file remains) for the
next scan in this or another process. A scan that hits a transient failure skips the entry for a later
scan instead of failing the Run. Cleanup retries transient sharing and
access violations with a bounded exponential backoff.

**Validate inputs**. Container names (name rule above), label keys
(the CLI's Docker/OCI form), ports (numeric range and `tcp`/`udp`),
and copy paths (absolute POSIX paths with `/` separators, no backslashes,
valid UTF-8) are validated before reaching the CLI. Env keys are valid
non-empty UTF-8 without `=`, Unicode whitespace/controls, a leading `#`, or
a leading BOM. Env values are valid UTF-8 without Unicode controls, NUL,
CR/LF, U+2028, or U+2029; other non-control Unicode, spaces, and `=` remain
valid. Rejecting controls (including tab) and invalid UTF-8 is intentional
even if a particular backend accepts such a value, because the library will
not place it in a line-delimited env file. The CLI validates too, but
first-party validation gives clearer errors and independence from future CLI
changes. `appleEngine.checkConfig` applies backend-specific platform, name,
network, memory, and publish limits before image resolution;
`WithExposedPorts` remains a library-side declaration and is not converted
into an Apple `--publish` flag. The same check runs for the public `Pull`
path. Docker keeps its own backend-specific checks.

**Handle no credentials**. Registry authentication is delegated to
the backend CLI: use `container registry login` for Apple Container or
`docker login` for Docker. The library has no credential input path.

**No logger injection API**. The public API does not expose a logger
hook. `CLIError` exposes the failed command arguments and bounded stderr
for diagnostics, while environment values remain in the temporary env
file rather than appearing in argv. The watchdog writes its reports,
including the spawn give-up notice, to the private reaper log file
described in the Cleanup section and emits the spawn give-up notice once
through the standard logger as well.

**Diagnostic redaction stays useful**. Redaction is deliberately scoped
to credentials and caller secrets. Container names (including generated
`containergo-<hex>` names), port specifications, HTTP request metadata,
`ForLog` patterns, and built-in `wait.ConfigError` values remain visible
so a failure identifies the container, probe, and configuration that
failed. Environment values, label values, headers, query values of
secret-named parameters, request bodies, usernames and passwords, mount
and file paths, and Docker target settings are registered as secrets;
environment and credential values use forced replacement. Exec argv,
container command arguments, entrypoint, user, working directory, network,
and values shorter than the four-byte token minimum are matched only at
token boundaries, so a value such as `sh`, `node`, or `1` does not rewrite
`shutdown`, `nodejs`, or `connection` in a backend message. Client target
redaction and Docker endpoint-resolution errors apply the same short-value
boundary rule. The tradeoff is explicit: a secret embedded inside a longer
token without a delimiter, or a short value adjacent to word characters, may
remain visible, and values shorter than four bytes are ignored by the
boundary-only test logger. `WithWaitStrategy` validation failures are
`ValidationError` values with `Option: "WithWaitStrategy"` so callers can
distinguish them and the underlying `wait.ConfigError` value is rendered
instead of treating the whole error text as a secret.

**Legacy reaper staging files**. The current reaper decodes inspect output
in memory and does not create a raw inspect file.
Versions before that change used an un-namespaced `mktemp` file; a reaper
killed during inspect could therefore leave a file containing environment
values. Those names are not safely attributable to this library. An
operator handling legacy files must first stop all container-go and reaper
processes, use a metadata-only listing in the effective per-user `TMPDIR`
restricted to regular files owned by that user and the affected time window,
avoid printing file contents, avoid following symlinks, and remove only files
positively tied to the affected run. A broad temp-directory cleanup is unsafe.
Credentials that may have appeared in inspect output should be rotated;
deletion does not revoke them.

**Image identity is resolved before create**. After `PullMissing` or
`PullAlways` prepares the local store, `Run` inspects the image again and
passes the reported immutable identity to the backend. Docker prefers a
matching registry digest and falls back to the inspected local image ID;
a local alias with a foreign `RepoDigests` entry also uses that ID, while
an explicit pinned repository/digest conflict is an error. Apple Container
uses the root image descriptor as the run and reuse identity and keeps the
selected platform variant as separate validation metadata. When Apple
resolves an unqualified input to a custom default registry, the reported
canonical repository is retained in the run reference and identity
comparison. An ID-only image record is normalized to a digest reference
when a repository and descriptor prove that identity. This prevents a later local tag
reassignment from changing that create, but it does not make a mutable
tag's pull-to-inspect operation atomic. Caller-supplied Apple
`name@digest` and `name:tag@digest` references remain pinned, including
when `WithAllowMutableImageTag` is set. If a backend version reports no
usable identity, the default policy fails closed with
`ErrImageIdentityUnavailable`. A digest without repository provenance is
not identity proof; a bare Docker image ID is accepted only when the
backend inspect verifies that exact local ID.

Apple Container has no `--pull=never` run flag. Before a pinned Apple
reference is passed to `container run`, the library verifies that exact
reference locally for every pull policy. If it is absent and the policy
allows fetching, the library performs an explicit exact-digest pull and
inspects it again; `container run` is never allowed to perform an
implicit fetch. A confirmed local absence returns
`ErrImageIdentityNotLocal`; a successful inspect that cannot report a
repository-bearing digest or verified local ID returns
`ErrImageIdentityUnavailable`. Transport, permission, and cancellation
errors from the addressability check remain operational errors and never
authorize the mutable fallback. `WithAllowMutableImageTag` is an
explicit compatibility escape hatch for a mutable input whose identity
is unavailable or whose resolved reference is not locally addressable;
it carries no identity guarantee and never downgrades a caller-supplied
repository digest, a bare digest, or a Docker image-ID-shaped value.
Locally built Apple images may therefore require the explicit
mutable-tag fallback when no local digest reference is available.

Apple can synthesize a local index around a single manifest. That index
root is content-addressed in the local store but is not necessarily
registry-addressable by `name@digest`. The resolver therefore does not
blindly exact-pull a synthetic root. It requires a locally addressable
tag or alias, or the explicit mutable-tag fallback. A newly-created Apple
container is inspected again after `container run`; a root, platform, or
selected-variant mismatch rolls the container back before `Run` or reuse
returns it.

## Performance design

**Minimize subprocess count**. Create+start is one backend
`run --detach` call. The immutable UID, image, and label identity
is cached after validation. Endpoint, Host, MappedPort, and ContainerIP
reuse a short (~1s) dynamic inspect snapshot—aligned with the wait
package's once-per-second lifecycle probe cadence—so connection readiness
retries do not spawn a CLI process every 100ms. Incomplete Created data
(no usable IP or host binding) is not treated as a cache hit. The verified
post-create inspect seeds that snapshot. Initial wait probes and composite
monitors can reuse a recent Running lifecycle observation for a bounded
(~100ms) window. A leaf's final check always re-inspects; the composite
final check reuses only a recent Running observation recorded by the child's
own final check and re-inspects otherwise, so a stop during a successful
readiness probe is observed. `State` always re-inspects. Post-reuse
verification reuses an identity-checked observation only within the same
~1-second window: after a wait that can be the wait's final lifecycle
observation (or an earlier probe within the window), and without a wait only
when no `WithFiles` copy ran; otherwise it inspects again. Reuse's flight
leader also reuses the ensure image resolution and inspect observation, so
an attach without a wait needs one container inspect and one image inspect
(plus Apple's pinned-reference addressability inspect); waiters re-resolve
and re-inspect. This limits subprocess fan-out without retaining stale
network or port data indefinitely or treating published ports as immutable.

**Wait via connections where possible**. `ForListeningPort` and
`ForHTTP` use the resolved endpoint directly. `ForExec` and state
queries invoke the backend CLI; `ForLog` uses the streaming logs API.
The default polling intervals are 100ms for connection probes and
250ms for exec probes; `ForExit` backs off from 100ms to a 1s cap because
every check is a lifecycle inspect. Ongoing lifecycle queries are limited
to once per second, while a log-stream failure is classified immediately.

**Never serialize parallel startups**. The library holds no global
lock for container creation (reaper ID registration takes a mutex for
a one-line write). Apple Container consumes no host ports by default;
Docker's daemon assigns published ports atomically.

**Bound snapshots only when requested**. `Logs` and a supported
`LogsWithOptions` call finish a finite CLI snapshot, but `Logs` can buffer
all available output. `LogsOptions{Tail, Since, Timestamps}` is backend-specific:
Docker accepts all three options, while the checked Apple Container CLI
versions use `-n` for Tail and have no Since or Timestamps option. The Apple
backend maps Tail to `-n` and rejects Since and Timestamps with
`ErrUnsupportedCapability`. `FollowLogsOptions` exposes Tail, Since, and
Timestamps for the streaming variants under the same rules. None of these
options adds a byte cap; `LogsOptions.MaxBytes`, `WithExecMaxBytes`,
`ExecTo`, and `LogsTo` provide a prefix cap or a caller-owned sink, and
bounded captures report truncation through `Truncated` and
`ErrOutputTruncated`. `ForExec` discards its output unless an output
matcher needs a bounded prefix. `FollowLogs` is intentionally an
unbounded stream;
closing its `io.ReadCloser` or cancelling its context terminates the CLI
process. The wait-failure diagnostic tail is capped at 1MiB.

**Keep streams finite**. `FollowLogs` returns the `container logs --follow`
child as an `io.ReadCloser`. `Close` or context cancellation terminates
and reaps the direct CLI child. Unix makes a best-effort `SIGKILL` of the
CLI process group after a stopped-state check, then kills the direct child
as well; helpers that remain in the group may be terminated but are not
reaped. If that check fails, termination uses the direct child (pidfd on
Linux) and never signals the former PGID. After the child is reaped, no
former numeric group ID is used. Windows uses the retained process handle
for the direct CLI child only; descendants are not terminated here. Other
supported platforms cover only the direct child. ForLog's diagnostic
buffer caps at 1MiB.

A stream has two error phases. `Stream` (and the public `FollowLogs`
wrapper) returns startup errors. Once a stream has been returned, a
terminal CLI failure is delivered by `Read`; callers must read the stream
to observe `CLIError` details. `Close` and context cancellation are
intentional terminal paths and may instead produce EOF or a context error.

**Apply operation-specific deadlines**. Short inspection queries use a 30-second
limit (or `WithQueryTimeout`) even inside a longer caller or Run budget. Prune
also caps each candidate's lock, verification, and deletion with its query budget.
Payload transfers, snapshot logs, lifecycle changes, deletion, and verification
retry loops preserve an existing caller deadline and apply the query default only
when no deadline exists. Public `Exec` uses a 30-second default without a caller deadline. `Run` and explicit image
fetches use a 10-minute pull/create budget. A shared pull leader is
intentionally detached from an individual caller's cancellation so one
caller cannot abort the pull for other waiters; each waiter still stops
waiting when its own context is cancelled. `FollowLogs` passes the caller's context through
without adding a library deadline; `Exec` applies a 30-second default when the caller
has no deadline, and an `Exec` infrastructure check may use a bounded
follow-up context. `WithExecTimeout(0)` is the explicit escape hatch for an intentional
long-running command. An existing caller deadline remains authoritative for the overall operation;
individual short inspection queries may have an earlier query limit. Client
construction preserves best-effort implicit target discovery when no query timeout
is explicitly configured; caller cancellation or an explicit query-budget expiry
fails construction. Verification and reuse loops retry a per-query deadline only
while their outer operation context remains live. `Wait` requires an overall caller
deadline to retry individual query expiries. PullMissing keeps one shared fetch
across execution budgets; joiners retry a leader deadline with their own budget.
Reuse flights separate query, probe, run, and attach budgets as applicable.
Docker metadata flights use the configured query limit instead of a fixed detached
30-second cap, while successful cache entries remain independent of that limit.
Timeout classification uses structured context,
`Timeout() bool`, or signal evidence; arbitrary workload stderr is never
interpreted as a timeout. On cancellation the direct CLI child is killed
and reaped. Unix may also best-effort `SIGKILL` descendants that remain in
the CLI process group while that child is owned; they are not reaped, and
a former numeric PGID is never signaled after the child is reaped or when
the stopped-state check fails. Windows terminates only the direct child
through the retained process handle. Descendant cleanup is not claimed.

## Process exit codes

`Container.ExitCode(ctx)` requires `StateStopped` and a backend-reported exit
code. A non-stopped container returns `ErrContainerNotStopped`, which also
matches `ErrExitCodeUnavailable`. `Wait(ctx)` waits for `StateStopped` and
returns `ErrExitCodeUnavailable` if the backend omitted the code. Callers that
previously treated `0, nil` as success must handle these errors.

`InspectInfo.ExitCode()` retains the backend value, defaulting to zero when
omitted. Snapshot callers must check `State()` and `ExitCodeReported()` before
interpreting zero as a successful process exit.

The same snapshot exposes already-parsed backend metadata without another
CLI call: `Health()` (Docker healthcheck status and failing streak),
`ImageDigest()`, `NetworkMode()`, `Networks()`, and `NetworkAliases()`.
Docker reports an image digest only for a digest-pinned run reference; Apple
reports the inspected descriptor digest. Apple has no healthcheck, network
mode, or network aliases but does report its attached networks.

Apple's optional `status.exitCode` is absent from the captured CLI 1.2.2 and
1.3.0 fixtures. Actual process exit reporting has not been verified against a
running Apple service; absent data returns an unavailable error. Docker `dead`
containers retain their reported process exit code, which does not establish
that daemon teardown succeeded.

## Error handling

Root and backend errors are discriminable with `errors.Is`/`errors.As`.
`Classify` keeps the original CLI error and probe error in the
`ErrSystemNotRunning` chain. A successful inspect response with no matching
target returns `ErrContainerNotFound`; for Docker, empty output is also a
not-found result, malformed output is a decode error, and a valid but
mismatched object is rejected because the parser matches the requested ID
or name. Built-in wait strategies preserve context errors for their timeout
and cancellation paths.

- `ErrSystemNotRunning`: after a CLI failure, the backend-specific
  liveness probe reports that the Apple Container service or Docker
  daemon is unavailable. The original CLI error and probe error stay
  in the error chain; permission, configuration, and caller
  cancellation failures are not relabeled. A Docker failure that is
  itself a daemon response or a definitive not-found such as
  `Error response from daemon: No such container: ...` proves the
  daemon answered, so the probe is skipped; daemon-response text that
  matches the Docker daemon-down liveness diagnostics (for example
  `Docker Desktop is unable to start` or `connection refused`) is not
  treated as proof of reachability. Probe results are cached per
  target for one second, so repeated failures in a wait loop do not
  spawn a probe for every attempt.
- `ErrContainerNotFound`: a classified CLI-reported missing-container
  failure, or an inspect response that contains no entry matching the
  requested ID or name. Malformed inspect output is a decode error rather
  than this sentinel.
- `ErrImageNotFound`: the Docker `PullNever` precheck found no local
  image.
- `ErrPullNeverUnsupported`: the backend (Apple Container) cannot honor
  `PullNever` without an implicit fetch; `Run` and `Pull` reject it before any
  CLI call. Use `PullMissing` or `PullAlways`.
- `ErrReuseMismatch`: incompatible reuse creation settings, image, platform,
  network, ports, or reuse group. Temporarily missing Docker port bindings are
  retried; if the attach budget expires, the error also matches
  `context.DeadlineExceeded`. Missing Apple publications fail immediately.
  Caller cancellation and ownership/generation
  errors are not configuration mismatches.
- `ErrPortNotExposed`: a port was neither declared nor published, or
  the declared port had no usable host binding.
- `ErrGenerationReplaced`: a delete-time generation check found a
  same-name replacement. Reuse rejects a replacement observed by its
  windowed pre-return verification rather than returning the handle; that
  verification re-inspects after a wait unless a fresh identity-checked
  observation is available, and without a wait unless the ensure observation
  is fresh and no `WithFiles` copy ran.
- `*CLIError`: a backend CLI exited non-zero. It carries the binary,
  arguments, exit code, and a bounded trailing stderr window for
  classification; the rendered diagnostic is redacted and capped at
  64KiB. The root `CLIError` alias is recorded in the `0.3.0` section of
  `CHANGELOG.md` and is not part of `v0.2.0`.
- `ErrContainerNotFound` and `ErrGenerationReplaced` are also recorded in the
  `0.3.0` section.
- `ErrOutputDelivery`: a caller-owned output sink rejected CLI output;
  the original writer error remains in the chain
- `ErrImageIdentityUnavailable`: a successful image inspect returned no
  repository-bearing digest or verified local image ID, and the caller
  did not opt into the mutable-tag fallback
- `ErrImageIdentityNotLocal`: a pinned reference was confirmed absent
  from the backend's local store under the selected policy; Apple does
  not let `container run` perform an implicit fetch
- `ErrImageIdentityMismatch`: inspect returned an identity for a
  different image; the mutable-tag fallback is not used
- `ErrCopyFileNotRegular`: a Docker copy-out archive entry is not a regular
  file, or the staged copy was replaced before it was opened
- `ErrCopyFileFromContainerUnsupported`: the selected backend or host
  cannot perform a type-safe copy-out (Apple Container, Docker client or
  server below 29.7.0, hosts without the required open flags, or Windows
  Go 1.23 through 1.25)
- `ErrInvalidConfig` / `*ConfigError`: a backend-incompatible option
  combination rejected before creation
- `ErrEndpointUnreachable`: an inspected binding, notably remote-daemon
  loopback, cannot be reached by the client
- `*ExecTerminationError` / `ErrExecTerminationUnsupported`: context
  expiry or cancellation terminated the local CLI, regardless of any
  reported local exit status; the backend-side exec process may still be
  running

When a non-reuse `Run` fails after a successful backend `run`, the
post-create rollback error is returned. If rollback deletion fails, its
message says that the container was left behind. A failed backend `run`
uses the separate best-effort `cleanupFailedCreate` path; its cleanup
errors are not joined to the original classified error. Reaper
registration and deletion errors are likewise not returned. Reuse
reports the wait failure while leaving the shared container in place.

The library never runs `container system start` itself: the command
can prompt interactively for a kernel install, which a test library
must not trigger implicitly.

## Package layout

The following is the core layout, not an exhaustive file listing. The
root package contains the public API and backend-neutral lifecycle
code. Backend implementations own argv assembly and inspect
normalization. Shared lifecycle code asks `engine.capabilities()`, the
optional `engineTarget` scope returned by `engine.target()`, and the
engine's image-identity and network-compatibility methods for backend
policy instead of asserting a concrete backend type or comparing backend
names.

```
container-go/
├── run.go            // Container type, Run, rollback, and state accessors
├── lifecycle.go      // lifecycle, wait, exit-code, and attached-stream methods
├── inspect.go        // State, inspect cache, and identity verification
├── endpoint.go       // Host, Port, and Endpoint
├── options.go        // config validation, timeouts, runner, and Docker target wiring
├── options_reuse.go  // WithReuse, reuse-group, naming, environment, command, label, and platform options
├── options_resources.go // CPU, memory, privileges, init, DNS, signals, capabilities, ulimits, user, and working directory
├── options_network.go   // ports, network, aliases, hostname, and extra hosts
├── options_mounts.go    // bind, volume, and tmpfs mounts
├── network.go         // Network handle, Client.NewNetwork, Network.Remove, and network reaper registration
├── network_prune.go   // managed network sweep performed by Prune
├── wait_adapter.go   // adaptation from Container to wait.Target
├── pull.go           // pull policies and in-process pull aggregation
├── reuse.go          // ensure/attach flow and reuse error values
├── reuse_create.go   // resolved create path, copy, wait, and inspect retries
├── reuse_compat.go   // ownership, image, config, and port compatibility
├── reuse_rollback.go // deletion and rollback
├── reuse_prune.go    // PruneReuseGroup
├── cleanup.go        // Cleanup, TerminateContainer, Prune
├── reaper.go         // watchdog reaper registration, spawn, and replay
├── reaper_native.go  // self-executed watchdog loop and delete gate
├── exec.go           // Exec, ExecTo, and ExecOption
├── logs.go           // Logs, LogsWithOptions, LogsTo, FollowLogs
├── output.go         // bounded readers, sinks, and truncation errors
├── copy_validate.go  // copy preflight validation and path normalization
├── copy_stage.go     // archive staging and extraction
├── copy_exec.go      // copy execution control
├── env.go            // environment file coordination
├── env_unix*.go      // Unix env file creation, cleanup, GC, root locking, and validation
├── env_windows.go    // Windows env file lifecycle
├── errors.go         // public error values
├── backend.go        // backend selection
├── engine.go         // backend interface, target scope, and normalized info
├── engine_capabilities.go // backend capability contract and target-scope helpers
├── engine_apple.go   // Apple Container engine type, config validation, and platform helpers
├── engine_docker.go  // Docker engine type, config validation, default host, and network helpers
├── engine_docker_network.go // Docker network argv, inspect parsing, and absence/in-use matching
├── engine_*_args.go     // backend argv builders
├── engine_*_parse.go    // inspect, image, list, and reuse-group JSON parsing
├── engine_*_errors.go   // backend stderr classification
├── engine_*_runtime.go  // probe and version metadata
├── engine_docker_resolve.go // Docker endpoint and context resolution
├── engine_*_target.go   // backend target scope and diagnostics policy
├── engine_*_identity.go // backend image identity and network-compat policy
├── namelock.go       // cooperating-process name lock
├── flight.go         // in-process single-flight helper
├── internal/cli/     // CLI runner, streaming, and error classification
├── internal/inspect/ // inspect JSON models and decoding
└── wait/             // public readiness strategies
```

The `internal/cli` runner is an interface; tests inject a fake. It is
an internal package, so external users should depend on the public
root and `wait` packages rather than importing it. The root package
exports the public aliases `Runner`, `WriterRunner`, `StdinRunner`, and
`RunnerOutputStats`.

The runner contract is:

```text
type Runner interface {
    Run(ctx context.Context, args ...string) (stdout []byte, stderr []byte, err error)
}

type WriterRunner interface {
    Runner
    RunTo(ctx context.Context, stdout, stderr io.Writer, args ...string) (RunnerOutputStats, error)
}

type StdinRunner interface {
    Runner
    RunWithStdin(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) (RunnerOutputStats, error)
}

type RunnerOutputStats struct {
    StdoutBytes     int64
    StderrBytes     int64
    StdoutTruncated bool
    StderrTruncated bool
}

func (s RunnerOutputStats) Truncated() bool
```

A runner that implements only `Runner` remains valid: `ExecTo` and `LogsTo`
fall back to buffering its returned output, and `WithExecStdin` returns
`ErrUnsupportedCapability`. `FollowLogs` and the other follow-log methods
require `Streamer` and fail without it, and `CopyFileFromContainer` fails
closed with `ErrCopyFileFromContainerUnsupported` when the runner does not
implement `WriterRunner`. A custom runner can implement `WriterRunner` and
`StdinRunner` directly, or embed `ExecRunner` to inherit all optional
capabilities.

## Testing strategy

**Unit tests** inject a fake `Runner` returning canned JSON and verify
argv assembly, JSON decoding, error classification, and wait strategy
logic without a real backend. Dependencies that production code assumes
non-nil receive real fakes in tests, never nil. The non-integration
`examples/compile_test.go` extracts every fenced code block from both
language versions of the README and both design documents, compares the
paired blocks after removing comments, parses the `go` blocks, and compiles
them in a temporary module with a quoted local `replace` to this checkout.
The `text` signature inventories are intentionally not executable.

**Integration tests** use the `integration` build tag and run against real
backends. The root suite contains Apple Container and Docker lifecycle,
connection, exec, copy, cleanup, reuse, and watchdog cases. Apple tests
require macOS 26 with Apple Container running; Docker tests require a
running Docker daemon. Each backend-specific helper checks its CLI/service
first and skips cleanly when it is unavailable. The Apple watchdog test is
Darwin-only, and Windows runtime integration is not run by the repository's
Linux-only Docker integration jobs; Windows copy-out must be verified manually with Go 1.26+
and Docker client/server 29.7.0+. `make integration` runs both backends and
skips the pull-heavy bench and single-flight scenarios;
`make integration-docker` selects Docker; `make bench-integration` runs the
pull-heavy scenarios and the separate benchmark module (the nested `bench/`
module requires Go 1.26+).

**CI**: `.github/workflows/ci.yml` runs unit and race tests on
`ubuntu-latest` with Go 1.26.0 and the stable Go release, plus lint,
`govulncheck`, and the Docker integration matrix. Apple Container
integration remains local because its service and host requirements are
not available in those runners. The cross-platform job also runs unit tests
and tagged vet on `windows-latest` and `macos-latest`. The cross-build job
builds and vets `solaris/amd64`, `illumos/amd64`, and `aix/ppc64` on
`ubuntu-latest` without running their tests. AIX (`aix/ppc64`) is build-only:
the package compiles and vets there, but its tests are not executed and runtime
support is not claimed. AIX has no `flock(2)`, so the build uses process-scoped
non-blocking `fcntl` record locks: two descriptors in one process can both
acquire the lock, and closing or unlocking either releases the lock for the
whole process. Reaper teardown on AIX falls back to terminating the direct
child.
`CONTAINERGO_BACKEND=apple` or `CONTAINERGO_BACKEND=docker` can select one
backend locally.

## Backends (v0.2 and current development)

v0.1 was Apple Container only. v0.2 adds a Docker backend so the same
API works on Linux and Windows.

**Selection**: the environment variable `CONTAINERGO_BACKEND` wins,
accepting `apple` or `docker`. Unset, the OS decides: macOS gets Apple
Container; Linux and Windows get Docker. macOS users wanting Docker
Desktop set `CONTAINERGO_BACKEND=docker`.

**Strategy**: Docker is also a CLI wrapper (`docker` via `os/exec`).
container-rs talks to the Docker Engine API directly; this library
does not. A direct API client means hand-implementing tar packing, log
stream demultiplexing, registry auth, and Windows named pipes, while a
CLI wrapper shares the existing runner layer (argv execution,
timeouts, streaming) unchanged. `DOCKER_HOST`, contexts, and auth
resolution stay the docker CLI's job.

**Internal structure**: a backend is an internal interface owning only
argv assembly and inspect normalization. Process execution (the
runner), wait strategies, cleanup, and validation are shared. The
normalized record holds lifecycle state (created, running, restarting,
stopping, stopped, paused, or unknown), labels, image reference, a backend ID
when available, container IP, and host-side port bindings (container port
→ host address and port). The backend ID is the stable identity; IP
addresses and bindings are dynamic and may be reused only for the short
dynamic-inspect TTL on endpoint reads.

**Image handling**: both backends implement the pull policy through
explicit image inspection and pull commands. The Docker run argv adds
`--pull=never`; Apple Container uses the same explicit policy path.
Concurrent pulls are aggregated only within the current process and
for the same backend, image, platform, and operation.

**Apple capability differences**: `appleEngine.checkConfig` rejects
non-Linux or malformed Apple platforms (including bare `linux` and invalid
variants), Apple-invalid container/network names, memory below 200 MiB,
published port 1, overlapping publishes, and more than 64 publish descriptors
before invoking the CLI. Malformed and overflowing memory sizes are rejected
by option validation before `checkConfig` runs. `WithPrivileged`,
`WithExtraHost`, `WithHostname`, and `WithStopSignal` are rejected with
`ErrUnsupportedCapability`, and a fractional `WithCPUs` is rejected the same
way because Apple's `--cpus` takes an integer. `WithShmSize`, `WithCapAdd`,
`WithCapDrop`, `WithUlimit`, `WithReadOnlyRootFS`, `WithInit`, `WithDNS`,
and whole-number CPU values are supported and passed to Apple's
`--shm-size`, `--cap-add`, `--cap-drop`, `--ulimit`, `--read-only`,
`--init`, `--dns`, and `--cpus` flags. `PullNever` is also rejected
with `ErrPullNeverUnsupported`, because Apple has no run-time no-fetch flag;
`PullMissing` and `PullAlways` are the explicit documented fallbacks. The
public `Pull` helper applies the same platform and capability validation.

**Endpoint differences**: Docker Desktop (macOS / Windows) does not
route to container IPs from the host, so the Docker backend defaults
to the published-port model testcontainers uses.
Ports declared via `WithExposedPorts` are automatically published to
random ports: locally `-p 127.0.0.1::<port>`, on a remote daemon
`-p 0.0.0.0::<port>` so the client can reach it. Remote means any
`DOCKER_HOST` that does not name this machine — `tcp://host`,
`ssh://user@host`, or a scheme-less `host:port` / hostname
— while `unix://`, `npipe://`, loopback addresses, and an
empty value stay local. Docker CLI client protocols are `unix`,
`tcp`, `npipe`, and `ssh`; other schemes are not usable
`DOCKER_HOST` endpoints. Both `DOCKER_HOST` and Docker contexts (active or
explicitly configured) are resolved for remote daemons. `Host` returns
`127.0.0.1` (or the remote hostname) and `MappedPort` the assigned host
port. Unspecified binds resolve through loopback while preserving
IPv4/IPv6 family; explicit IPv6 addresses are canonicalized through
`netip`. For `ssh://` that hostname must be directly dialable; the CLI's
SSH session carries only the Docker API, so an alias behind a ProxyJump
or bastion needs a manual `ssh -L` forward. An explicit `WithPublishedPort`
loopback bind on a remote daemon is rejected by `Run`, since Docker would
listen on the remote machine's loopback. An existing loopback binding
inspected on a remote daemon fails closed with `ErrEndpointUnreachable`
instead of being rewritten to an unreachable host.
The daemon assigns ports atomically at start, so the free-port race
avoided on Apple Container does not reappear.
The Apple backend's direct-IP default is unchanged.

**Cleanup differences**: the watchdog reaper switches its delete
subcommand per backend (`delete --force` for Apple, `rm --force` for
Docker) and runs the same Go loop on every supported platform. A build
that cannot self-execute (`c-shared`, `c-archive`, setuid/setgid, or build
information that does not name this module) has no reaper; abnormal-exit
cleanup then relies on the normal cleanup paths (`Cleanup`, rollback) and
`Prune`. `Prune` uses
daemon-side filters on
Docker (`--filter label=... --filter status=exited --filter
status=dead --filter status=created`; `dead` is a stopped container the
daemon can no longer reap, so listing only `exited` would miss it, and
`created` covers starts abandoned in the created state). Output is full
container IDs via `--no-trunc --format {{.ID}}`.

**Liveness detection**: the probe command switches per backend
(`system status` for Apple, `version --format {{.Server.Version}}` for
Docker).

## Out of scope

- Dockerfile builds via `container build` / `docker build`.
- Network creation and management on Apple Container. Docker supports
  user-defined network creation and removal through `Client.NewNetwork` and
  `Network.Remove`; the Apple backend returns `ErrUnsupportedCapability`
  before any CLI call, and `WithNetwork` still attaches a container to an
  existing named network on either backend.
- Volume creation and lifecycle management. `WithMounts` can use bind,
  named-volume, or tmpfs mounts, but their lifecycle belongs to the
  caller. A bind mount against a remote Docker daemon is rejected with
  `ErrUnsupportedCapability`; Windows host paths are accepted for a local
  Docker daemon.
- High-level packages equivalent to testcontainers modules (postgres
  and the like; revisit once the core is stable).
- A direct Docker Engine API client. The CLI wrapper is the current
  transport; a direct client remains a future decision, not a hidden
  fallback.

## Unresolved product decisions

These are deliberately recorded rather than implied by the current API:

- **Apple name-based deletion**: a non-empty, matching creation-generation
  check and per-name `flock` protect the generation-checked
  `Terminate`/failed-create paths, `Prune`, `PruneReuseGroup`, and reaper
  entries that address a name, on one host. The current base cannot
  distinguish an external CLI delete/recreate in the same window; closing
  that race requires an immutable identity or an atomic conditional delete
  from the backend.
- **Reuse errors**: `ErrReuseMismatch` identifies incompatible creation settings,
  images, ports, platforms, networks, and reuse groups.
- **Remote Docker detection**: remote endpoints are resolved from
  both `DOCKER_HOST` and Docker contexts (supporting `tcp://` and `ssh://` transports).
- **Reuse compatibility**: image is checked on both backends. Docker
  also checks published port bindings; Apple cannot compare
  `WithExposedPorts` declarations because they are not retained in its
  inspect data. Memory, user, working directory, entrypoint, command,
  mounts, custom labels, read-only root filesystem, init, DNS servers, and
  stop signal are compared through a creation fingerprint.
  Environment differences still attach unless `WithReuseEnvFingerprint`
  is set; use distinct names when they matter.
- **Logger injection**: no general logger hook exists. `WithTestLogger` is
  test-only and forwards redacted container logs to `t.Logf`; a general hook
  would require a separate API and a decision about what command data may be
  exposed.
- **Remote bind mounts**: a bind mount against a remote Docker daemon is
  rejected because the daemon resolves the source on its own host. Whether
  to support remote bind mounts is unresolved; Windows host paths are
  accepted for a local Docker daemon.
- **UDP readiness**: `ForListeningPort` and `ForExposedPort` are TCP-only,
  and UDP declarations are endpoint configuration only. Whether to add UDP
  probing is unresolved.
- **Stop timeout precision**: the public option accepts a duration but both
  backends take whole seconds, so positive sub-second values are rounded up
  and backend limits are enforced. Whether to preserve sub-second precision
  is unresolved.
- **Reaper registration**: registration is best-effort. A registration
  failure is ignored and normal cleanup remains the fallback.
- **Direct Docker Engine API**: the current benchmark decision defers
  it; revisit only if CLI latency or another requirement crosses the
  agreed threshold.

## Historical implementation phases

The following list records the original implementation order. It is
kept for design history, not as a current API or roadmap contract.

1. Project foundation: go.mod, CI, Makefile
2. CLI runner layer: `internal/cli`, timeouts, error classification,
   `ErrSystemNotRunning` detection
3. inspect JSON models: `internal/inspect`
4. Core API: `Run`, options, `Container` lifecycle (start, Stop,
   Terminate, rollback)
5. Connection info API: `Host`, `MappedPort`, `Endpoint`,
   `ContainerIP`, `WithPublishedPort`
6. Wait strategies: the `wait` package
7. Exec, Logs, Copy
8. Cleanup: `Cleanup`, `Prune`, session labels, the watchdog reaper
9. Security pass: env-file environment variables, exhaustive input
   validation, log masking
10. Integration tests and runbook
11. Documentation and examples: README, usage samples

v0.2 (Docker backend) proceeded as:

12. Backend abstraction: interface over argv assembly and inspect
    normalization; carve the Apple implementation out with tests green
13. Docker engine: argv and JSON parsing for run / inspect / lifecycle
    / exec / logs / copy
14. Docker connection info: random published ports, `Host` /
    `MappedPort`, `DOCKER_HOST`
15. Backend selection and surroundings: `CONTAINERGO_BACKEND`, OS
    defaults, reaper / Prune / probe switching
16. Docker integration tests and documentation updates

## References

- [apple/container](https://github.com/apple/container) v1.2.2 and v1.3.0
  command/source references and `ContainerResource` sources
- [shiguredo/container-rs](https://github.com/shiguredo/container-rs):
  the direct-XPC prior art; its watchdog reaper, cleanup contract, and
  catalog of macOS-specific constraints (port races, forwarding
  truncation) informed this design
- [testcontainers-go](https://github.com/testcontainers/testcontainers-go)
  v0.44.0: source of the API shapes (functional options, wait
  strategies, nil-safe cleanup)
