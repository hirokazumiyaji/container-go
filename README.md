# container-go

日本語版: [README.ja.md](README.ja.md)

A [testcontainers](https://testcontainers.com/)-style Go library for
[Apple Container](https://github.com/apple/container) and Docker: run
throwaway containers from Go tests, with no runtime dependency on a
third-party container client. The library's only non-standard Go module
is `golang.org/x/sys`, used for platform process and file handling; the
rest of the implementation uses the standard library.

## Version scope

The latest tagged release is `v0.3.0` (2026-10-26). This checkout is
development after that tag. The install command below installs the
released API; `v0.3.0` includes the APIs and fixes documented in the
`0.3.0` section of [CHANGELOG.md](CHANGELOG.md).

The root library checkout requires Go 1.26 or later. The nested
`bench/` module used by `make bench-integration` requires Go 1.26 or
later. The `v0.3.0` module requires Go 1.26 or later.

The current checkout still has these deliberate constraints:

- Every supported platform uses the Go-native watchdog reaper: the library
  re-executes its own executable with an internal marker, reaps immutable
  Docker IDs once the parent pipe closes, and reclaims a name-addressed Docker
  create through the immutable ID its inspect reports. There is no `/bin/sh`
  helper. On Windows the reaper child runs in its own hidden console process
  group, so a console Ctrl+C does not take it down with the parent, and it is
  assigned to a Job Object so the reaper and every process it starts share one
  teardown boundary. The reaper starts no backend command before EOF, so this
  is defense in depth rather than an observed leak fix. The job does not set
  `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`, so the kernel closing the parent's
  handle at parent death leaves the watchdog running to reap. A remote daemon
  and a build without self-execution support still rely on explicit
  `Terminate`, `Cleanup`, `TerminateContainer`, `Prune`, and the rollback
  paths. On Windows, `WithEnv` and `WithExecEnv` write the secret env file
  under a current-logon-only DACL, and Docker copy-out requires Go 1.26 or
  newer.
- Network creation and lifecycle management are Docker-only: `Client.NewNetwork`
  creates a labelled user-defined network and `Network.Remove(ctx)` deletes it.
  Apple Container returns `ErrUnsupportedCapability` before invoking its CLI;
  `WithNetwork` attaches an existing network on either backend. Volume creation
  and lifecycle management are out of scope; `WithMounts` accepts bind,
  named-volume, and tmpfs mounts, and the library never creates anonymous
  volumes.
- A bind mount against a remote Docker daemon is rejected with
  `ErrUnsupportedCapability`: the daemon resolves the source path on its own
  host, so a client path cannot be validated. Windows host paths are
  accepted for a local Docker daemon.
- Apple Container cannot honor `PullNever`
  (`ErrPullNeverUnsupported`), has no type-preserving copy-out
  (`CopyFileFromContainer` returns
  `ErrCopyFileFromContainerUnsupported`), and has no `--since` log option
  (`LogsWithOptions` rejects `Since` with `ErrUnsupportedCapability` while
  mapping `Tail` to `-n`). Apple Container also has no healthcheck or wait
  primitive, so readiness is probed client-side.
- Dockerfile builds are out of scope; use `container build` or
  `docker build` directly.

The sections below describe these constraints in context.

## Backends

| OS | Default backend | Requirement |
|---|---|---|
| macOS | Apple Container | macOS 26+, Apple Silicon, [Apple Container](https://github.com/apple/container) CLI 1.2.2 or 1.3.0 with `container system start` done |
| Linux | Docker | docker CLI 29.x (29.7.2 is checked here) + running daemon; copy-out requires client/server 29.7.0+ |
| Windows | Docker | docker CLI 29.x (29.7.2 is checked here) + running daemon; copy-out requires client/server 29.7.0+ (native watchdog reaper for Docker containers, including name-addressed creates via the inspected immutable ID; use `Prune` for a remote daemon, see Cleanup contract) |

The supported runtime targets are macOS (`darwin`), Linux, Windows, FreeBSD,
OpenBSD, NetBSD, DragonFly BSD, Solaris, and illumos. macOS defaults to Apple
Container; every other target defaults to Docker and requires a Docker CLI and
running daemon. CI runs the unit suite natively on Linux, macOS, and Windows,
and cross-builds and vets `solaris/amd64`, `illumos/amd64`, and `aix/ppc64`
without executing their tests. Unix targets without a stopped-state process
identity (the BSDs, Solaris, and illumos) and AIX fall back to terminating the
direct child handle for process-group teardown.

AIX (`aix/ppc64`) is a build-only target: CI builds and vets it but does not
execute its tests or claim runtime support. AIX has no `flock(2)`, so file locks
use non-blocking `fcntl` record locks. Those locks are process-scoped: two
descriptors in the same process can both acquire the lock, and closing or
unlocking either descriptor releases the lock for the whole process. In-process
lock exclusion and the `flock` lifetime guarantees therefore do not hold on
AIX.

Set `CONTAINERGO_BACKEND=docker` to use Docker on macOS (e.g. Docker
Desktop), or `CONTAINERGO_BACKEND=apple` to insist on Apple Container.

The watchdog reaper reclaims Docker containers by immutable ID, including the
ID an inspect reports for a name-addressed create. It is a local child of the
test process, so a remote daemon outlives it, and a build that cannot
self-execute (see the reaper section) has no reaper at all. Schedule `Prune`
from `TestMain` before and after the suite, as described in the Cleanup
contract, rather than relying on the reaper to remove leftovers.

The library shells out to the backend CLI (`container` or `docker`) — no
cgo and no daemon API client. `DOCKER_HOST`, contexts, and registry auth
are handled by the docker CLI itself. The library resolves remote endpoints from
`DOCKER_HOST` or the active/configured Docker context (supporting `tcp://` and `ssh://` transports).

Go 1.26+ is required for the root module. The optional nested
`bench/` benchmark module requires Go 1.26+ because it depends on the
root module and pins a newer testcontainers-go toolchain; see
[bench/README.md](bench/README.md).

Verified backend behavior (the CLI stderr wording and inspect JSON shapes
this library matches against):

| Backend | Evidence used by this repository |
|---|---|
| Apple Container CLI | Source/help and inspect fixtures for 1.2.2 and 1.3.0 |
| Docker Engine / CLI | 29.x; a 29.x-shaped inspect fixture and a local 29.7.2 run; secure copy-out requires client/server 29.7.0+ |

The Apple API-server version is read at runtime from `container system
version` or `container system status`; it is not inferred from the CLI
version. The opt-in live matrix skips when that server version is unavailable
or differs from the CLI version, so this repository does not claim an
unobserved API-server compatibility range. These entries describe repository
evidence, not an exhaustive compatibility claim. Newer CLI releases may change
error text or JSON fields; see the stderr matchers in `engine_apple_errors.go`
and `engine_docker_errors.go` and the fixtures under
`internal/inspect/testdata/` and `testdata/`.

`WithName` and name-addressed reaper entries use the shared library guard
`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$` (one to 63 characters). This is a
conservative safety rule, not a claim about the complete Docker or Apple
name grammar. Apple Container's CLI has the stricter 2–63-character rule
`^[a-zA-Z0-9][a-zA-Z0-9_.-]{1,62}$`, which the Apple backend applies before
resolving an image, so a one-character name is rejected up front rather than
after a pull.

## Installation

To install the latest tagged release:

```text
go get github.com/hirokazumiyaji/container-go@v0.3.0
```

This installs the released API from `v0.3.0`. This checkout may contain
changes after that tag; pin the module version as above for reproducible
builds.

## Quickstart

The code examples are standalone files and are compile-checked by the
repository's documentation test.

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
        container.WithWaitStrategy(wait.ForListeningPort("6379/tcp")),
    )
    container.Cleanup(t, ctr) // nil-safe; removes the container at test end
    if err != nil {
        t.Fatal(err)
    }

    endpoint, err := ctr.Endpoint(ctx, "6379/tcp") // e.g. "192.168.64.3:6379"
    if err != nil {
        t.Fatal(err)
    }
    _ = endpoint // connect your client to endpoint
}
```

## API stability

Pre-1.0: minor releases (0.x) may include breaking API changes. Pin an
explicit module version (`go get ...@v0.3.0`) for reproducible builds.

The root `container` package (`Run`, options, lifecycle helpers) is the
primary integration surface and is kept reasonably stable within a minor
series. The `wait` package is also public, but interfaces intended for
custom strategies — especially [`wait.Target`](wait/wait.go) — may evolve
as backends and probing needs change; prefer the built-in strategies when
possible.

See [CHANGELOG.md](CHANGELOG.md) for release notes. Its `0.3.0` section
describes the tagged release; its `Unreleased` section describes changes
after that tag.

## Copy-out backend capability

`CopyFileFromContainer` is supported only by the Docker backend when the
host provides safe file-open semantics. Docker streams the tar archive from
`docker cp <id>:<path> -`; the single regular-file entry's header is checked
before its body is written to a private bounded file, and the CLI is
terminated as soon as the header reports a size above
`MaxCopyFileFromContainerSize`. Non-regular archive entries are rejected with
`ErrCopyFileNotRegular` without staging them on the host. The configured
runner must implement the streaming `RunTo` extension (`ExecRunner` does); a
custom runner that only implements `Run` fails closed with
`ErrCopyFileFromContainerUnsupported` instead of buffering the copy-out
stream in memory. Apple Container's
`container cp` has no type-preserving/no-follow copy-out mode; it can
dereference or consume links and special files before host-side validation.
On Apple Container, `CopyFileFromContainer` therefore returns
`ErrCopyFileFromContainerUnsupported` without invoking the CLI. Hosts
without no-follow and nonblocking file-open support fail closed with the
same error. On Windows, this includes Go 1.23 through 1.25, whose
`os.OpenFile` does not propagate the required Windows file flags; use Go
1.26 or newer for Docker copy-out there. Use
`CONTAINERGO_BACKEND=docker` on macOS when a safe copy-out is required.
Container paths passed to the copy APIs are absolute POSIX paths using `/`;
backslashes are rejected. Docker copy-out requires both the Docker client
and server to be version 29.7.0 or newer. The method verifies both versions
before creating its private temporary directory or invoking `docker cp`, and
returns `ErrCopyFileFromContainerUnsupported` if the minimum cannot be
verified. CI unit tests run on Linux, macOS, and Windows; Docker integration
jobs run on Linux. Real Windows Docker copy-out requires manual integration
testing with Go 1.26+ and Docker client/server 29.7.0+.

## Output contract

New CLI output paths capture through bounded or caller-owned sinks so a
container cannot make the host allocate an unbounded response:

- `LogsWithOptions{MaxBytes: n}` retains at most `n` combined bytes and
  returns a reader implementing `Truncated() bool`. `Tail` is a
  backend **line-based tail** (`--tail` on Docker, `-n` on Apple); it is applied before the byte
  cap. `MaxBytes` is a **prefix** cap: it retains the first bytes of the
  combined stdout/stderr arrival stream, not the trailing bytes. A
  positive `WithExecMaxBytes(n)` applies the same prefix policy to
  `Exec`. Legacy unbounded readers retain their historical
  stdout-then-stderr concatenation; bounded captures use arrival order
  when the runner implements streaming `RunTo` (a legacy-only runner is
  adapted in that order).
- `ExecTo` and `LogsTo` stream directly to an `io.Writer`; use
  `WithExecMaxBytes` or `LogsOptions.MaxBytes` to drain and discard
  bytes beyond a caller-selected prefix. `OutputStats.Bytes` is the
  total observed, including discarded bytes. These streaming methods
  merge stdout and stderr in arrival order. A writer error is returned
  even when the child exits successfully; it is joined with a terminal
  CLI error when both occur. Use `errors.Is(err,
  container.ErrOutputDelivery)` for the category while retaining the
  original writer error in the chain.
- `WithExecStderr(w)` separates the exec'd process's stderr from stdout.
  `Exec` then returns only stdout, while `ExecTo` streams stdout to its
  output writer and stderr to `w`; `WithExecMaxBytes` bounds stdout in this
  mode. Supplying the same comparable writer value for both streams (typically
  the same pointer) is allowed and writes are serialized; distinct wrappers or
  non-comparable dynamic types are not detected.
- `WithExecStdin(r)` attaches `r` to the exec'd process's stdin and adds
  `exec -i`, so a dump can be piped into `psql`, `mysql`, or
  `redis-cli --pipe` without a temporary file. A nil or typed-nil reader is
  rejected as a `*ValidationError`. The runner must implement `StdinRunner`
  directly or by embedding `ExecRunner`; otherwise `Exec`/`ExecTo` return `ErrUnsupportedCapability`
  before invoking the backend. When the command exits or the context is
  cancelled the child's stdin pipe is closed and a reader that implements
  `io.Closer` is closed too and its copy is awaited for a short grace.
  A non-EOF read failure from `r` is returned with the command result, even
  when the command exits successfully, because the command received truncated
  input. Go cannot interrupt a read on a non-closable reader, so pass input
  that reaches EOF or whose `Close` unblocks a pending read. A reader that
  stays blocked leaves only its copy goroutine until the read returns; the
  child is still terminated and reaped.
- Custom runners can implement the optional `WriterRunner` and `StdinRunner`
  extensions, which declare `RunTo` and `RunWithStdin`; those methods return
  `RunnerOutputStats`, which reports per-stream byte counts and truncation and
  is distinct from `OutputStats`. A runner that implements only `Runner` keeps
  working for buffered operations: `ExecTo` and `LogsTo` fall back to buffering
  `Run`'s returned output, and `WithExecStdin` returns
  `ErrUnsupportedCapability`. `FollowLogs` and the other follow-log methods
  require `Streamer` and fail without it, and `CopyFileFromContainer` fails
  closed with `ErrCopyFileFromContainerUnsupported` for a runner without
  `WriterRunner`. Embedding `ExecRunner` inherits all optional capabilities. The
  library observes reads from the stdin reader it passes, so a non-EOF reader
  failure is preserved even when a custom `StdinRunner` reports only the
  command's terminal error.
- A bounded reader returns `ErrOutputTruncated` as its terminal read
  error, while still returning all retained bytes. Check
  `errors.Is(readErr, container.ErrOutputTruncated)` or the
  `Truncated()` method; truncation is never silent. On a backend,
  cancellation, launch, or missing-container error, bounded APIs still
  return the partial reader and its truncation state.
- `FollowLogs` is intentionally a long-lived stream and has no
  automatic byte limit. The caller owns its lifetime and backpressure.
- `wait.ForExec` discards command output for every poll unless an output
  matcher is configured; the container adapter then retains at most 64 KiB
  for the matcher. Wait-failure diagnostics use a fixed 1 MiB trailing log
  buffer. That diagnostic tail is separate from the public prefix cap. The
  internal ExecRunner `CLIError` keeps a bounded trailing stderr window per
  failed invocation for classification; `Error` redacts that window and
  renders at most the trailing 64 KiB. This diagnostic limit does not bound
  `Run` output or a caller-owned sink.

`Logs`, `Exec` without `WithExecMaxBytes`, and `MaxBytes == 0` retain
the historical full-output behavior for source compatibility. That
compatibility path is deprecated for untrusted or long-lived output;
new code should select a positive limit or use a streaming method.
The legacy path will be reconsidered in a future minor release, but
this change does not silently discard existing output.

`LogsOptions` now has `Tail`, `Since`, `Timestamps`, and `MaxBytes`
fields. Go cannot add a field to a struct without breaking old unkeyed
literals, so this release intentionally requires keyed `LogsOptions`
literals; update existing `LogsOptions{tail, since}` calls to
`LogsOptions{Tail: tail, Since: since}` (leaving `Timestamps` false keeps
the previous output). The repository is pre-1.0 and documents this narrow
source compatibility tradeoff rather than hiding it behind a second option
representation. The large-output integration check verifies bounded
forwarding and draining; it does not measure peak host memory, which
would require an external RSS sampler.

## Connection endpoints

**Apple Container backend**: by default every container gets a real IP
on the `default` vmnet network. When no publish binding is set, this
library uses that IP and assumes the host can reach it:

- `Host` returns the container IP, `MappedPort` returns the container port
  itself, and `Endpoint` combines them.
- No host ports are consumed, so parallel tests never conflict over ports.
- On Apple, `WithExposedPorts` is a handle-side endpoint declaration; the
  backend is not given a separate `--expose` flag.

Prefer `Endpoint` (or `MappedPort` with a known host) when you care about
a specific published port: `Host` reports only the first published
binding's address when several publish host-IPs differ.

If the container starts and application logs show ready, but
`wait.ForListeningPort` still times out (often with `no route to host`),
treat startup and host reachability as separate checks. Confirm readiness
from `Logs` / `FollowLogs`; that only means the process is up inside the
container. Then dial the resolved `Endpoint` from the host. When the
vmnet address is unreachable, publish a free host port on loopback and
use that published `Endpoint`:

```go
package docexample

import (
    "context"
    "testing"

    container "github.com/hirokazumiyaji/container-go"
    "github.com/hirokazumiyaji/container-go/wait"
)

func TestApplePublishedLoopback(t *testing.T) {
    ctx := context.Background()
    ctr, err := container.Run(ctx, "redis:7-alpine",
        container.WithExposedPorts("6379/tcp"),
        container.WithPublishedPort("127.0.0.1:16379:6379/tcp"),
        container.WithWaitStrategy(wait.ForListeningPort("6379/tcp")),
    )
    container.Cleanup(t, ctr)
    if err != nil {
        t.Fatal(err)
    }

    endpoint, err := ctr.Endpoint(ctx, "6379/tcp")
    if err != nil {
        t.Fatal(err)
    }
    _ = endpoint // e.g. "127.0.0.1:16379"
}
```

Replace `16379` with a host port that is free for that run. A fixed host
port shared across concurrent tests will collide; pick a distinct free
port per concurrent test, or serialize the tests that need the same
binding. Keep the `127.0.0.1:` prefix for local tests: omitting the host IP
from `WithPublishedPort` passes the binding through unchanged and binds
all interfaces.

**Docker backend**: the container IP is generally not reachable from the
host (Docker Desktop), so ports declared via `WithExposedPorts` are
automatically published to daemon-assigned ports — the classic
testcontainers model. Locally this binds loopback (`-p
127.0.0.1::<port>`); with a remote `DOCKER_HOST` it binds all interfaces
(`-p 0.0.0.0::<port>`) so the client can reach it. Remote means any
`DOCKER_HOST` that does not name this machine: `tcp://host` (e.g.
`tcp://docker:2375` in CI), `ssh://user@host`, or a scheme-less
`host:port` / hostname, normalized the way the Docker CLI normalizes it
(`tcp://` prepended). `unix://`, `npipe://`, loopback addresses, and an
empty value stay local. Docker CLI client protocols are `unix`, `tcp`,
`npipe`, and `ssh`; other schemes are not usable `DOCKER_HOST` endpoints.
Both `DOCKER_HOST` and Docker contexts (active or explicitly configured
via `WithDockerContext` / `WithClientDockerContext`) are detected and
resolved for remote daemons. `Host` returns `127.0.0.1` (or the remote
hostname) and `MappedPort` returns the assigned port. IPv6 bindings are
canonicalized without changing address family: an unspecified `::`
endpoint resolves to `[::1]`, for example. Assignment happens atomically
in the daemon, so parallel tests do not race over ports here either. For
`ssh://` the remote hostname must be directly dialable: the CLI's SSH
session carries only the Docker API, not published ports, so an alias
reachable only through a ProxyJump or bastion needs a manual `ssh -L`
forward. With a remote daemon, an explicit `WithPublishedPort` bound to
loopback (`127.0.0.1:...`, `[::1]:...`) is rejected, since it would only
listen on the remote machine. Reuse also rejects an existing
remote-daemon loopback binding instead of rewriting it to an unreachable
host address.

Docker's `host` and `none` modes cannot create library-managed port
bindings. Externally isolated networks (`Internal: true` or an isolated
bridge gateway mode) are rejected as well. For an explicitly selected
non-default network, `Run` inspects it before pulling or creating anything
and returns a `*ConfigError` (matching `ErrInvalidConfig`) when either
`WithExposedPorts` or `WithPublishedPort` is combined with one of these
networks. `host` and `none` publish combinations are rejected before any
image or container command.

Host mode remains available without port options. `Host` returns the
client-facing daemon host, but `MappedPort` and `Endpoint` do not invent
a host-namespace service port: they require a port declared and bound by
this library. `none` mode has no reachable host, so `Host` returns an
error matching `ErrNoReachableHost`. If a Docker installation disables
host networking, the backend CLI start error is returned rather than a
fabricated endpoint. Runtime network mismatches match
`ErrNetworkMismatch`.

When `WithNetwork` is omitted, the Docker CLI is left without a
`--network` argument so the daemon chooses its platform default (`bridge`
on Linux, `nat` on native Windows). Endpoint and Host resolution uses the
actual mode and `NetworkSettings.Networks` from inspect; a pre-existing
container reporting Docker's special `default` mode is canonicalized
against that actual network. Compatibility also uses the daemon's
reported server platform to identify its authoritative default, so a
user-defined `bridge` or `nat` is not mistaken for that default. If the
identity is unavailable or ambiguous, the operation fails with
`ErrNetworkMismatch`. `WithReuse` is therefore compatible with a matching
daemon default, but never treats an omitted option as a wildcard for
`host`, `none`, or an arbitrary named network. Docker handles retain
the immutable container ID returned by `run`, and endpoint, Host, lifecycle,
and reuse operations inspect that ID. Endpoint reads can share the short-lived
dynamic snapshot described below; lifecycle and reuse checks refresh it.

For parallel tests that need the same logical name on separate networks,
create a user-defined network per test with
`client.NewNetwork(ctx, name, WithNetworkLabels(...))`, register
`t.Cleanup(func() { _ = network.Remove(ctx) })`, and pass `WithNetwork(name)`
and `WithNetworkAliases("db")` to the containers. Each container then resolves
as `db` inside its own network without colliding with other tests or with
container names. Network aliases require an explicitly selected user-defined
network: Docker's default bridge, `host`, `none`, and `nat` networks do not
resolve them, so `Run` rejects those combinations with a `*ConfigError`
before any backend call. The aliases are part of the reuse compatibility
check, so a reused container that does not carry them is not adopted.
`WithNetwork` still attaches to existing networks; the creation and removal
API is an addition, not a replacement.

`Client.NewNetwork` pins the network to the Client's backend and target and
applies the library's managed, session, and creation labels plus any
`WithNetworkLabels` values. `Network.ID()` is Docker's immutable network ID,
which is what `Network.Remove(ctx)` deletes, so a same-name replacement is
never removed by a stale handle. Removal is idempotent, and a network with
attached endpoints fails with an error matching `ErrNetworkInUse`. Network
names use the same grammar as `WithNetwork`; built-in names (`bridge`, `nat`,
`host`, `none`, and `default`) are rejected. Failed creates clean up only a
network carrying this call's managed and creation labels; a cleanup failure is
reported as `*NetworkCleanupError` (matching `ErrCleanupFailed`).

On Docker, `Prune` also reclaims managed networks that have no attached
endpoints after it has removed eligible containers. Network candidates are
skipped when any remaining container still references them (including a
created container whose network endpoint is not attached yet) and when they
are younger than the default 10-minute minimum prune age, which protects a
network between `Client.NewNetwork` and its first container attach. The
network sweep honors `WithPruneOlderThan`, `WithPruneLabel`, and
`WithPruneDryRun`, verifies the managed and creation labels from fresh
`network inspect`, and appends removed network IDs to the returned slice. A
per-network inspect, container-reference, or remove failure leaves that
network in place; the sweep continues checking remaining candidates, stops
only when the overall prune context ends, and returns collected errors joined
with the removed IDs. The
watchdog reaper tracks a network created by `Client.NewNetwork` under its own
`network rm` registration, using the creation-labelled name while creation is
in flight and Docker's immutable network ID after it completes; `network rm`
retries while attached endpoints are still being removed by the container
reaper. Apple Container has no `container network` lifecycle implementation in
this library; `Client.NewNetwork` returns `ErrUnsupportedCapability` and the
Apple prune path performs no network sweep.

Both `DOCKER_HOST` and Docker contexts are honored for host reachability;
endpoint hosts resolve to the detected remote endpoint.

For a local Docker daemon, when a client insists on `localhost` (or the
container IP is not reachable in your setup), publish the port
explicitly. The loopback example below is local-only; a non-loopback
`DOCKER_HOST` rejects loopback bindings. Omitting the host IP
(`WithPublishedPort("18080:80")`) also binds all interfaces; include
`127.0.0.1:` for local tests.

```go
package docexample

import (
    "context"
    "testing"

    container "github.com/hirokazumiyaji/container-go"
    "github.com/hirokazumiyaji/container-go/wait"
)

func TestPublishedEndpoint(t *testing.T) {
    ctx := context.Background()
    ctr, err := container.Run(ctx, "nginx:alpine",
        container.WithExposedPorts("80/tcp"),
        container.WithPublishedPort("127.0.0.1:18080:80"),
        container.WithWaitStrategy(wait.ForHTTP("/")),
    )
    container.Cleanup(t, ctr)
    if err != nil {
        t.Fatal(err)
    }

    host, err := ctr.Host(ctx)
    if err != nil {
        t.Fatal(err)
    }
    mapped, err := ctr.MappedPort(ctx, "80/tcp")
    if err != nil {
        t.Fatal(err)
    }
    endpoint, err := ctr.Endpoint(ctx, "80/tcp")
    if err != nil {
        t.Fatal(err)
    }
    _, _, _ = host, mapped, endpoint
}
```

`MappedPort` and `Endpoint` resolve ports declared via
`WithExposedPorts` or explicitly published ports. They return
`ErrPortNotExposed` when a port is undeclared or a declared port has no
usable host binding. `ContainerIP` is a separate diagnostic/API method; it
is not what the wait package uses. Prefer `Endpoint` for clients because
Docker Desktop usually does not make a container IP reachable from the host.

Endpoint-related methods reuse a short (~1s), identity-checked dynamic
inspect snapshot shared with `Shared()` handles, so readiness polling does
not spawn a backend CLI process on every retry. The cached network, IP, and
binding data expires after that TTL; `State` always re-inspects. If Docker
reports multiple networks and no top-level address, the IP comes from the
first network with a non-empty address in lexicographic network-name order.

## Wait strategies

Apple Container has no healthcheck or wait primitive, so readiness is
probed client-side by the `wait` package. The following example uses the
strategies available in `v0.2.0`:

```go
package docexample

import (
    "github.com/hirokazumiyaji/container-go/wait"
)

func ReleasedWaitStrategies() {
    _ = wait.ForLog("Ready to accept connections")
    _ = wait.ForListeningPort("6379/tcp")
    _ = wait.ForExposedPort()
    _ = wait.ForHTTP("/health").WithPort("6379/tcp").
        WithStatusCodeMatcher(func(status int) bool {
            return status >= 200 && status < 300
        })
    _ = wait.ForExec([]string{"pg_isready"})
    _ = wait.ForAll(wait.ForExposedPort())
    _ = wait.ForAny(wait.ForExposedPort())
}
```

Every leaf strategy accepts `WithStartupTimeout` (zero means 60s) and
`WithPollInterval` (zero means 100ms, except `ForExec`, which defaults to
250ms, and `ForExit`, which backs off from 100ms to a 1s cap). For `ForLog`, the poll interval is the delay before reopening a
stream that ends before the pattern is found. `ForAll` and `ForAny` have
no composition-wide timeout by default; a positive `WithStartupTimeout`
bounds the whole composition, while zero or a negative value leaves it
unbounded and lets each child strategy's timeout apply. Builders return a new
strategy and leave the receiver unchanged; assign the result when configuring
an existing value (`s = s.WithHeader("X-Tenant", tenant)`).

The current development checkout also adds `wait.ForHealthcheck()` for
Docker's `HEALTHCHECK` status, `wait.ForFunc` for caller-supplied readiness
callbacks, and `wait.ForSQL` for `database/sql` probes. `ForSQL` registers no
driver itself; the caller imports and registers one and passes its name, and an
unregistered driver is rejected by validation before container work. Each SQL
probe attempt runs under a deadline so a stalled handshake is retried;
`WithAttemptTimeout` sets that per-attempt deadline, and `WithQueryMatcher`
keeps polling until the rows returned by a `WithQuery` statement satisfy the
caller's check. A non-positive attempt timeout and a matcher without a query
are rejected with `*wait.ConfigError`. `HTTPStrategy` gains `WithStatusCode`
for a single accepted code and `WithBody` for request payloads, plus
`WithAllowInsecureTLS` for self-signed certificates in tests (it disables
certificate verification), `WithFollowRedirects` to validate a redirect
response instead of following it, and `WithRequestTimeout` for a per-request
deadline independent of the startup timeout. `ExecStrategy` gains
`WithResponseMatcher` / `WithOutputContains` for command output. An output
matcher needs a target implementing the optional `wait.ExecOutputTarget`
interface; the container adapter retains at most 64 KiB of command output for
it. The same strategy gains `WithUser`, `WithWorkDir`, and `WithEnv` for the
readiness command's execution context; those need the optional
`wait.ExecOptionsTarget` interface, and environment values are registered for
diagnostic redaction. `wait.ForExit()` waits for a one-shot container to stop
and accepts exit code 0 by default, failing immediately for any other result;
`WithExitCode` and `WithExitCodeMatcher` change acceptance. It uses the
optional `wait.ExitCodeTarget` interface and is meant for job-like containers
(migrations, seeders, generated configuration) rather than long-lived
services. The healthcheck strategy is Docker-only; the Apple backend rejects
it before creating a container.

Waiting fails fast when the container is stopping, stopped, or paused.
Created, restarting, unknown, and transient inspect states retry under the
timeout; transient log stream open/EOF failures are reopened, while a
terminal log-stream error is returned. A successful marker is accepted only
after a bounded final lifecycle observation reports `Running`; `ForLog` is for
long-lived services, not one-shot job completion. `ForExit` is the exception:
its success condition is a stopped container, so use it directly rather than
inside `ForAll` or `ForAny`, whose final check requires the container to stay
running. A marker observed on a
still-running follow stream is accepted without an extra settle delay; a
stream whose CLI has already exited is drained first so its terminal error is
not hidden. `ForLog` counts occurrences across reconnects after de-duplicating
the replayed log prefix. A log line longer than 1 MiB does not fail the wait:
`ForLog` matches the line's first and last 512 KiB, skips the middle, and keeps
reading, so a large JSON or base64 line cannot hide a later readiness marker.
A match spanning the skipped middle is not observed. `ForHealthcheck` fails
immediately on `unhealthy` by default; `WithFailOnUnhealthy(false)` treats it
as transient and keeps polling until the check recovers or the wait times out.
A failed wait rolls the container back with a tail of its logs attached to the
error.

For custom strategies, `wait.Target` retains its original `Running` method.
Implement the optional `wait.StateTarget` interface when the target can
distinguish transient startup states; built-in strategies use it automatically
and fall back to `Running` for compatibility. Docker healthcheck waits also
use the optional `wait.HealthTarget` interface; `ForHealthcheck` returns a
`*wait.ConfigError` for targets that do not implement it. `ForExec` output
matchers use the optional `wait.ExecOutputTarget` interface the same way and
fail with a `*wait.ConfigError` when it is missing. `ForExit` uses the optional
`wait.ExitCodeTarget` interface, and `ForExec` execution options use the
optional `wait.ExecOptionsTarget` interface; both fail with a
`*wait.ConfigError` when the target lacks the interface the strategy needs.

On Docker, a successful TCP connection to a published port does not prove
that the container process listens: `docker-proxy` or Docker Desktop's port
forwarder completes the handshake first. `ForListeningPort` and
`ForExposedPort` therefore follow a successful host connection with a
container-side check that the declared container port is in `LISTEN` state,
read from `/proc/net/tcp` and `/proc/net/tcp6` through `exec`. The tables are
scanned incrementally, so a large IPv4 connection table cannot truncate the
IPv6 section. When that check cannot run — Apple Container (which reaches the
VM endpoint directly), an image without `cat` such as distroless, or another
unsupported target — the strategy falls back to the host connection alone. That
fallback is best-effort: it restores the historical host-only behavior because
the container-side check is unavailable, not because the port is known to be
ready. Use `WithHostOnly()` to skip the container-side check explicitly.

`ForListeningPort` and `ForExposedPort` are TCP-only readiness probes.
`ForListeningPort` rejects `/udp` and malformed port specifications with a
`*wait.ConfigError` before probing. `ForExposedPort` selects the first TCP
port declared via `WithExposedPorts`, falling back to the first TCP
published port when there is no exposed TCP declaration. A UDP-only
declaration is therefore never passed to a TCP dial.

| API | TCP | UDP |
|---|---|---|
| `WithExposedPorts` / `WithPublishedPort` | Accepted | Accepted for endpoint/publish configuration |
| `wait.ForListeningPort` | `PORT` or `PORT/tcp` | `*wait.ConfigError` before probing |
| `wait.ForExposedPort` | First TCP exposed port, else first TCP published port | Skipped; no TCP declaration yields `ErrPortNotExposed` |

### Stop timeouts

A nil `Container.Stop` timeout uses the backend CLI's default grace period.
A non-nil timeout must be non-negative; a negative value returns a
`*container.ValidationError` before any CLI call. Both backends accept whole
seconds, so a positive sub-second timeout is rounded up (never down), zero
requests immediate termination, and a value whose rounded seconds exceed the
backend limit (`math.MaxInt32` seconds for both checked CLIs) is rejected
before the CLI is called. The timeout is also added to the operation's
context budget.

The APIs recorded in the `0.3.0` section of [CHANGELOG.md](CHANGELOG.md) are
in this checkout and are not in `v0.2.0`:

```go
package docexample

import (
    "crypto/tls"
    "net/http"
    "time"

    "github.com/hirokazumiyaji/container-go/wait"
)

func ReleasedWaitOptions() {
    _ = wait.ForHTTP("/health").
        WithHeaders(map[string]string{"X-Test": "yes"}).
        WithHeader("X-Other", "yes").
        WithBasicAuth("user", "pass").
        WithTLSConfig(&tls.Config{}).
        WithHTTPClient(&http.Client{}).
        WithStartupTimeout(time.Second).
        WithPollInterval(time.Millisecond)
    _ = wait.ForAll(wait.ForExposedPort()).WithStartupTimeout(time.Second)
    _ = wait.ForAny(wait.ForExposedPort()).WithStartupTimeout(time.Second)
}
```

The current development checkout adds these on top of `v0.3.0`:

```go
package docexample

import (
    "context"
    "database/sql"
    "fmt"
    "net/http"
    "time"

    "github.com/hirokazumiyaji/container-go/wait"
)

func DevelopmentWaitOptions() {
    _ = wait.ForHTTP("/health").
        WithStatusCode(http.StatusNoContent).
        WithBody([]byte(`{"probe":true}`)).
        WithStartupTimeout(time.Second)
    _ = wait.ForHTTP("/health").
        WithAllowInsecureTLS().
        WithFollowRedirects(false).
        WithRequestTimeout(time.Second)
    _ = wait.ForExec([]string{"pg_isready"}).
        WithOutputContains("accepting connections").
        WithUser("app").
        WithWorkDir("/srv/app").
        WithEnv(map[string]string{"PGPASSWORD": "secret"})
    _ = wait.ForExit().WithExitCode(0)
    _ = wait.ForFunc(func(context.Context, wait.Target) error { return nil })
    _ = wait.ForSQL("5432/tcp", "postgres", func(host string, port int) string {
        return fmt.Sprintf(
            "host=%s port=%d user=postgres password=postgres sslmode=disable",
            host, port,
        )
    }).
        WithQuery("SELECT count(*) FROM migrations").
        WithQueryMatcher(func(rows *sql.Rows) (bool, error) {
            if !rows.Next() {
                return false, rows.Err()
            }
            var count int
            if err := rows.Scan(&count); err != nil {
                return false, err
            }
            return count > 0, nil
        }).
        WithAttemptTimeout(time.Second)
}
```

A failed wait on a newly created, non-reused container rolls it back
and, when the bounded log fetch succeeds, attaches a log tail capped at
1 MiB to the error. A reused container is left for the shared lifetime
described below.

## Logs

`Logs` and a supported `LogsWithOptions` call return a finite snapshot
because the CLI process finishes. `Logs` requests all available output and
imposes no byte limit. `LogsWithOptions` imposes a byte limit only when
`LogsOptions.MaxBytes` is positive: it then retains at most that many bytes
of the combined output as a prefix, following the output contract above.
`LogsOptions` is
backend-specific: Docker supports `Tail`, `Since`, and `Timestamps`. The
checked Apple Container CLI versions use `-n` for a tail and have no
`--since` or `--timestamps` option, so the Apple backend maps `Tail` to `-n`
and rejects `Since` and `Timestamps` with `ErrUnsupportedCapability`. A
requested window can still produce output whose size depends on the
container, so pass a positive `MaxBytes` when the output is large or
untrusted. `FollowLogs` returns a streaming `io.ReadCloser`; close it or
cancel its context to stop the backend CLI. `FollowLogsWithOptions` and
`FollowLogsToWithOptions` apply `FollowLogsOptions{Tail, Since,
Timestamps}` to that stream, with the same backend rules: a zero `Tail`
replays all available history. `ForLog` uses `FollowLogs`,
while `Logs` does not follow new output. `LogsOptions` and
`LogsWithOptions` are recorded in the `0.3.0` section of
[CHANGELOG.md](CHANGELOG.md); the `FollowLogsOptions` variants are newer.
`LogsOptions.Tail`/`MaxBytes` and `FollowLogsOptions.Tail` are validated as
non-negative, and `PruneReuseGroup` uses the same reuse-group grammar as
`WithReuseGroup`.


The example below is Docker-specific. It also shows the log stream, exec
options, and public error symbols added after `v0.2.0`; it is not an
Apple `LogsWithOptions` example.

```go
package docexample

import (
    "context"
    "errors"
    "strings"
    "time"

    container "github.com/hirokazumiyaji/container-go"
)

func DockerLogOptions(ctx context.Context, ctr *container.Container) error {
    logs, err := ctr.LogsWithOptions(ctx, container.LogsOptions{
        Tail:       10,
        Since:      time.Now(),
        Timestamps: true,
    })
    if err != nil {
        return err
    }
    defer logs.Close()

    stream, err := ctr.FollowLogsWithOptions(ctx, container.FollowLogsOptions{
        Tail:       10,
        Timestamps: true,
    })
    if err != nil {
        return err
    }
    defer stream.Close()

    _, _, err = ctr.Exec(ctx, []string{"true"},
        container.WithExecStdin(strings.NewReader("SELECT 1;")),
        container.WithExecEnv(map[string]string{"MODE": "test"}),
        container.WithExecUser("test"),
        container.WithExecWorkDir("/tmp"),
    )
    if errors.Is(err, container.ErrContainerNotFound) {
        return err
    }
    if errors.Is(err, container.ErrGenerationReplaced) {
        return err
    }
    var cliErr *container.CLIError
    if errors.As(err, &cliErr) {
        return err
    }
    return err
}
```

These error checks are path-specific: a liveness-classified error keeps the
original `*CLIError` in the `ErrSystemNotRunning` chain, so `errors.As`
still finds it. For Docker, an inspect response that contains no entry
matching the requested ID or name returns `ErrContainerNotFound`; empty
output is also treated as not-found, while malformed output is a decode
error rather than a silent no-match.

`Terminate` treats a recognized backend not-found CLI failure as success,
including an inspect result with no matching target, so its idempotence
claim covers not-found and successful deletion. A malformed inspect response
is an error rather than a silent success, and unrelated delete failures
still propagate.

`ForListeningPort` and port declarations have different protocol support:

| API | TCP | UDP |
|---|---|---|
| `WithExposedPorts` / `WithPublishedPort` | Supported | Supported |
| `wait.ForListeningPort` | `6379` or `6379/tcp` | `*wait.ConfigError` before probing |

`ForListeningPort` also returns `*wait.ConfigError` for malformed port
specifications. Use `errors.Is(err, wait.ErrInvalidConfiguration)` to
classify either configuration error without matching its message.

## Process exit codes

`Container.ExitCode(ctx)` returns a result only after the container stops and
its backend reports an exit code. `ErrContainerNotStopped` identifies a process
that has not stopped; it also matches `ErrExitCodeUnavailable`. `Wait(ctx)` waits
for the stopped state and returns `ErrExitCodeUnavailable` if no code was reported.
For inspect snapshots, check `State()` and `ExitCodeReported()` before treating
`InspectInfo.ExitCode() == 0` as success.

Apple's `status.exitCode` is optional and is absent from the captured CLI 1.2.2
and 1.3.0 inspect fixtures. When omitted, a stopped state cannot establish process
success, so `ExitCode` and `Wait` report `ErrExitCodeUnavailable`. Docker `dead`
containers retain the daemon-reported process exit code; this result does not
claim that daemon teardown succeeded.

Inspect snapshots expose parsed backend metadata without another CLI call:
`InspectInfo.Health()` returns Docker's healthcheck status and failing streak,
`ImageDigest()` reports a digest when the backend exposes one (Docker only when
the run reference is digest-pinned), and `NetworkMode()`, `Networks()`, and
`NetworkAliases()` describe the attached networks. Apple Container reports
networks but has no healthcheck, network mode, or network aliases.

## Exec timeout and long-running commands

`Container.Exec` is a finite, buffered operation. When the caller's
context has no deadline, Exec applies a 30-second default so a hung
backend cannot block a test indefinitely. For a positive
`WithExecTimeout(d)`, the effective deadline is the earlier of `d` and
the caller's deadline. `WithExecTimeout(0)` only disables the library
default; it does not remove a caller deadline. Use zero only for a
deliberately long-running command and pair it with a cancellable
context (prefer a deadline). Long-lived processes should normally be
the container's main command (`WithCmd`) with `FollowLogs` for output
rather than a long-lived `Exec` call.

Exec keeps the existing `(exitCode, output, error)` contract: a
command's non-zero exit is a result, while a backend, timeout, or
cancellation error is returned with the classified error. A CLI-reported
exit status, when available, is retained in `exitCode` even alongside
that error. In either error case, read `output` to retain partial stdout
and stderr produced before the failure.

Cancellation is owned by the local command lifecycle. On Unix-like systems a
best-effort process-group termination is attempted only on targets with a
stable process identity and while the direct child handle still owns the
process. On Linux, a numeric group signal additionally requires a
`waitid(WSTOPPED|WNOWAIT)` stopped-state check; if that ownership proof is lost,
termination uses the pidfd directly and never signals the former PGID. The
direct child is also killed after a successful group signal because it may have
changed process groups. Other Unix targets conservatively use the direct child
handle. Once that child is reaped, no former numeric process-group ID is used.
On Windows, the lifecycle retains an `OpenProcess` handle and terminates only
the direct child with `TerminateProcess`. Detached or reparented descendants
are outside that guarantee. Neither Unix nor Windows claims remote
container-process termination.
Windows-specific lifecycle tests are build-constrained. The development
environment cross-compiles and vets the Windows packages but cannot execute
Windows process-handle runtime tests, including the exit-259 active-child case.

Neither supported backend CLI exposes a common kill operation for an exec
instance. When active-child evidence is available and a context error actually
races with a launched command, Exec returns an `*ExecTerminationError`
(`errors.Is(err, ErrExecTerminationUnsupported)`) instead of claiming that
the container-side process stopped. A conservative direct-handle fallback may
return the context error without that remote-termination claim. A successful
already-finished child termination is not active-process evidence. Classification does not depend on the local exit status: in
particular, Windows `Process.Kill` may report the killed process as exit code
`1`, and that status remains visible without suppressing the typed error. A
deadline consumed later by a verification inspect does not by itself produce
`ExecTerminationError`. The backend-side process may still be running; callers
must terminate the container or use a backend-specific cleanup path.

`FollowLogs` returns startup failures directly. After a stream is returned,
read it to EOF: terminal CLI failures (including a CLI status racing context
cancellation) are reported by `Read`. `Close` and context cancellation are
intentional termination paths and may instead produce EOF or a context error.
If a descendant retains stdout/stderr after the direct child exits, the stream
uses a bounded drain and then closes its endpoints so EOF cannot wait forever.
`ForLog` observes terminal stream errors before accepting a match, preserves
terminal/context errors with `errors.Join`/`%w`, and does not detach a state
probe after cancellation. Timeout classification uses structured context,
`Timeout() bool`, signal, or `CLIError.OperationTimeout` evidence; arbitrary
workload stderr is treated as application output.

### Streaming logs

`FollowLogs` returns an `io.ReadCloser` after the backend CLI starts. Read
until EOF; if the CLI later exits unsuccessfully, the terminal error (and
its `CLIError` details) is returned by `Read`, not by `FollowLogs`. Calling
`Close` or cancelling the context is an intentional termination; a
subsequent `Read` may return EOF or the context error instead. `wait.ForLog`
checks the optional terminal status before treating a matching line as
readiness, so a merged CLI diagnostic cannot mask a terminal failure.

The library always waits for and reaps the direct CLI child. On Unix-like
systems, Close and context cancellation make a best-effort attempt to
`SIGKILL` the CLI's process group after a stopped-state check, then kill
the direct child as well. Helpers that remain in that group can therefore
be terminated; they are not reaped. If the stopped-state check fails,
termination uses the direct child (pidfd on Linux) and never signals the
former PGID. Once the child is reaped, no former numeric process-group ID
is used. On Windows, Close and context cancellation use the retained
process handle for the direct CLI child only; descendants are not
terminated here. Other supported platforms cover only the direct child.
Do not rely on descendant cleanup when a CLI deliberately detaches helpers.

## Image pulls

When `Run` needs to create a container, it applies an explicit pull policy
before starting it:

- `PullMissing` (the default) inspects the local image store and runs an
  explicit pull only when the image is absent.
- `PullAlways` requests an explicit pull for every Run attempt,
  including a `WithReuse` attach before the shared container is returned.
- `PullNever` is a strict no-fetch policy on Docker: it passes
  `--pull=never` and returns `ErrImageNotFound` when the image is absent.
  Apple Container has no equivalent run-time switch, so `Run` rejects the
  policy there with `ErrPullNeverUnsupported`.

Concurrent operations in one process share a pull for the same backend,
image, platform, and operation. A cancelled waiter stops waiting, but the
shared pull continues for the remaining callers. The Docker backend
passes `--pull=never` to `docker run`, so the CLI does not pull a second
time. Apple Container uses the same explicit policy path.

```go
package docexample

import (
    "context"
    "errors"
    "testing"

    container "github.com/hirokazumiyaji/container-go"
)

func PullPolicy(ctx context.Context, t testing.TB) {
    always, err := container.Run(ctx, "redis:7-alpine",
        container.WithPullPolicy(container.PullAlways))
    container.Cleanup(t, always)
    if err != nil {
        t.Fatal(err)
    }

    never, err := container.Run(ctx, "redis:7-alpine",
        container.WithPullPolicy(container.PullNever))
    container.Cleanup(t, never)
    // Docker reports an absent image as ErrImageNotFound; Apple Container
    // rejects PullNever with ErrPullNeverUnsupported.
    if errors.Is(err, container.ErrImageNotFound) ||
        errors.Is(err, container.ErrPullNeverUnsupported) {
        return
    }
    if err != nil {
        t.Fatal(err)
    }

    _ = container.Pull(ctx, "redis:7-alpine")
}
```

`PullNever` is a strict no-fetch contract only on the Docker backend. Apple
Container's `container run` has no switch that prevents its own image
resolution, so this library rejects the policy before any CLI call rather than
silently allowing a registry fetch. Use `PullMissing` (the default) or
`PullAlways` as the documented Apple fallback; `PullMissing` may still pull an
absent image and is not a no-network guarantee.

The image-existence check is a daemon round trip on every `Run`. When the
backend's store is known to be stable for the length of the test run,
`WithImagePresenceCache` reuses a "present" answer for a TTL so later
`Run`s of the same image skip it. Create the option once and reuse it —
each call to `WithImagePresenceCache` owns a distinct cache. Each cache holds
at most 256 image/store/platform entries and evicts the earliest-expiring
entry at capacity, so an answer can be re-inspected before its TTL expires:

```go
package docexample

import (
    "context"
    "time"

    container "github.com/hirokazumiyaji/container-go"
)

func ImagePresenceCache(ctx context.Context) {
    presence := container.WithImagePresenceCache(5 * time.Minute)
    _, _ = container.Run(ctx, "redis:7-alpine", presence)
    _, _ = container.Run(ctx, "redis:7-alpine", presence) // skips image inspect
}
```

It is off by default, and only "present" answers are cached: caching an
absence would have to be invalidated by the pull it triggered. An image
removed out of band is not re-pulled until the entry expires, so callers
who need certainty on every `Run` should leave it off. On Docker,
`PullNever` always inspects regardless, since its contract is to fail when
the image is absent.

## Run options

`WithCPUs(v float64)` accepts a fractional CPU quota such as `0.5` or
`1.25` and passes it to Docker as `--cpus`. Non-positive and non-finite
values are rejected while options are evaluated. Apple Container's
`--cpus` takes an integer, so a fractional value is rejected with
`ErrUnsupportedCapability` while whole numbers keep working.

`WithMemory(size string)` and `WithShmSize(size string)` share the same
integer with an optional `K`/`M`/`G`/`T`/`P` suffix grammar and reject
zero, malformed, and overflowing values before any backend call.
`WithShmSize` passes Docker and Apple Container `--shm-size`.

The other options map directly to run flags: `WithPrivileged`
(`--privileged`), `WithCapAdd` / `WithCapDrop` (`--cap-add` /
`--cap-drop`; names are uppercase with an optional `CAP_` prefix or
`ALL`, the caller's spelling is passed through, and duplicates are
ignored regardless of prefix),
`WithUlimit(name, soft, hard)` (`--ulimit name=soft:hard` with Docker's
lowercase name set; `-1` means unlimited), `WithExtraHost(host, ip)` (`--add-host host:ip`,
with `host-gateway` accepted and duplicate or conflicting hosts
rejected), and `WithHostname` (`--hostname`, an RFC 1123 hostname of at
most 63 bytes). String values that start with `-` or contain control characters
are rejected.

The remaining options map to security- and process-related run flags.
`WithReadOnlyRootFS()` passes `--read-only` to mount the container's root
filesystem read-only. `WithInit()` passes `--init` to run a lightweight
init process that forwards signals and reaps orphaned children.
`WithDNS(servers ...string)` passes one `--dns` flag per server; every
server must be a literal IPv4 or IPv6 address, and empty, malformed, or
flag-shaped values are rejected while the option is evaluated.
`WithStopSignal(signal string)` passes `--stop-signal` and accepts a
Linux signal number from 1 to 64, a standard uppercase signal name such
as `SIGTERM` or `TERM`, or a realtime spelling such as `SIGRTMIN+3` or
`SIGRTMAX-1`; lowercase, unknown, out-of-range, and flag-shaped values
are rejected. Docker supports all four options.

Apple Container supports `--shm-size`, `--cap-add`, `--cap-drop`, and
`--ulimit` and receives the same flags. It also supports `--read-only`,
`--init`, and repeatable `--dns`, so `WithReadOnlyRootFS`, `WithInit`, and
`WithDNS` pass through. It has no equivalent for privileged containers,
extra hosts, `--hostname`, or a run-time stop signal, so `WithPrivileged`,
`WithExtraHost`, `WithHostname`, and `WithStopSignal` return
`ErrUnsupportedCapability` before any image or container command.

These options are part of the `WithReuse` compatibility identity: a
reused container must report matching CPU, shm, privilege, ulimit,
extra-host, and hostname settings. Capabilities use a requested-subset
rule: every capability the caller asked to add or drop must be present,
while a caller that requests no capability changes accepts any inspected
set. The read-only root filesystem, init process, DNS server list, and
stop signal are recorded in the creation fingerprint, so an existing
container created with a different value, or without the option, returns
`ErrReuseMismatch`. Environment values are handled separately by
`WithReuseEnvFingerprint`. `Run` refuses to attach when these checks fail.

### Apple capability validation

The Apple backend checks the CLI's static limits before it resolves an image or
creates a container. Apple runs Linux images only. `WithPlatform` must use
Apple's `os/arch[/variant]` grammar: bare `linux` and variants not defined for
the selected architecture are rejected. A bare `armel` selector means
`v6`, matching `linux/armel/v6`; bare `arm`/`armhf` mean `v7`. When no platform option is supplied,
`CONTAINER_DEFAULT_PLATFORM` is resolved into the effective platform and used
consistently for image inspection, pull flights, pulls, and `run`; an explicit
`WithPlatform` value takes precedence. This is Apple CLI configuration, so
Docker does not consume it; the Apple-only grammar is not applied there either.

The opt-in live matrix requires both `CONTAINERGO_BACKEND=apple` and
`CONTAINERGO_APPLE_LIVE=1`; it uses unique names and ownership labels and
never deletes a container whose label does not match. Run it with:

```sh
CONTAINERGO_BACKEND=apple CONTAINERGO_APPLE_LIVE=1 \
  go test -tags integration -run TestIntegrationAppleCapabilityMatrix ./...
```

Apple container names must be 2–63 characters and match
`^[a-zA-Z0-9][a-zA-Z0-9_.-]{1,62}$`. Network names are lowercase
1–63-character names (the public `WithNetwork` option
intentionally does not accept comma-separated MAC/MTU properties). Memory is at
least 200 MiB and uses the same integer with an optional `K`/`M`/`G`/`T`/`P`
suffix as `WithMemory`; invalid units and overflow are rejected. Published
ports must be 2–65535, and Apple accepts at most 64 published-port descriptors.
`WithExposedPorts` remains a library-side declaration and is not turned into an
Apple `--publish` flag.

Apple supports `--shm-size`, `--cap-add`, `--cap-drop`, `--ulimit`,
`--read-only`, `--init`, repeatable `--dns`, and integer `--cpus`, so
`WithShmSize`, `WithCapAdd`, `WithCapDrop`, `WithUlimit`,
`WithReadOnlyRootFS`, `WithInit`, `WithDNS`, and whole-number `WithCPUs`
values are passed through. `WithPrivileged`, `WithExtraHost`,
`WithHostname`, `WithStopSignal`, and a fractional `WithCPUs` value are
rejected with `ErrUnsupportedCapability` before the CLI runs.

## Image resolution and pinning

After the inspect (and after a pull, when needed), `Run` resolves the
image identity and passes that identity to the backend instead of the
caller's mutable tag. Docker prefers a matching `RepoDigests` entry and
falls back to the inspected local image `Id`. A local Docker tag whose
`RepoDigests` belong to another repository is treated as a local alias
and safely uses that `Id`; only an explicit `image@digest` whose
repository or digest conflicts is rejected as
`ErrImageIdentityMismatch`. Apple Container uses the root image
descriptor as the run/reuse identity, validates the selected platform
variant separately, and normalizes an ID-only record to a digest
reference when the descriptor is available. When Apple resolves an
unqualified input to a custom default registry, `Run` preserves that
canonical repository in the pinned reference and reuse comparison.
Reuse compares the resolved digest/ID identity, not the original tag,
and removes a newly-created reused container if its post-create identity
or port validation fails.

Apple has no runtime `--pull=never` switch. Before `Run` passes any
pinned Apple reference to `container run`, it verifies that exact
reference in the local store for `PullMissing` and `PullAlways`
(`PullNever` is rejected earlier with `ErrPullNeverUnsupported`). If it is
missing, the library performs an explicit exact-digest pull and verifies it again;
`container run` is never allowed to perform that implicit fetch. A
successful inspect that cannot provide a repository-bearing digest or a
verified local image ID returns `ErrImageIdentityUnavailable`; a
confirmed local absence returns `ErrImageIdentityNotLocal`. Transport,
permission, and cancellation failures from the addressability check are
returned as operational errors and do not trigger the mutable fallback.
`WithAllowMutableImageTag` is the explicit escape hatch for a mutable
input when identity is unavailable or the resolved reference is not
locally addressable:

```go
package docexample

import (
    "context"

    container "github.com/hirokazumiyaji/container-go"
)

func AllowMutableImageTag(ctx context.Context) {
    _, _ = container.Run(ctx, "redis:7-alpine",
        container.WithAllowMutableImageTag())
}
```

With that option, a mutable input may run the original tag; this
deliberately retains the tag-replacement window and is not an identity
guarantee. Apple `image@sha256:...` (including `image:tag@sha256:...`)
is a pinned address and is never downgraded by this option. The option
never downgrades a bare digest or a Docker image-ID-shaped value.
Pinning cannot make a mutable registry
tag's pull-to-inspect resolution atomic when another actor can modify
the shared backend. Prefer a caller-supplied `image@sha256:...` when
the backend provides an atomic address and treat its identity metadata
as the compatibility boundary. Locally built Apple images may require
`WithAllowMutableImageTag` when no locally addressable digest reference
exists.

## Cleanup contract

The normal, rollback, failed-create, and abnormal-exit paths have
different error visibility.

1. **Normal cleanup**: `container.Cleanup(t, ctr)` registers
   `TerminateContainer` through `t.Cleanup`. A termination error is sent to
   the test's log. `container.TerminateContainer(ctx, ctr)` is the
   deferred-style variant and returns its error to the caller. It uses the
   caller's context; `Cleanup` and `StrictCleanup` bound the complete
   teardown, including the name-lock wait, with a `terminateTimeout`
   context (30 seconds by default). Both helpers are nil-safe.
2. **Post-create rollback**: if a non-reuse `Run` fails while copying files
   or waiting for readiness, `Run` calls `Terminate`. If that deletion
   fails, the returned error includes the original failure and a message
   saying that the container was left behind. If a post-create
   environment-file cleanup still fails, `Run` returns the usable handle
   together with the joined error; the caller must inspect or explicitly
   terminate that handle.
3. **Failed create**: if the backend `run` command itself fails, the
   best-effort `cleanupFailedCreate` path only inspects and deletes a
   container carrying this process's managed/session labels. The creation
   label must be present and match this run; an absent or mismatched label
   is never deleted. That is a best-effort replacement guard, not a general
   transactional guarantee. Its lock, inspect, and delete errors are not
   joined to the returned `Run` error. A name conflict is never cleaned up
   this way.
4. **Abnormal exit**: when the parent process exits and its reaper pipe
   closes, a best-effort watchdog attempts force-deletion. An uncaught
   process-terminating panic, `SIGKILL`, and `os.Exit` close the pipe; a
   recovered panic does not. The reaper does nothing while the parent is
   alive. It is not a transactional guarantee, and registration or per-entry
   deletion errors are not returned to `Run`.

The reaper is started lazily only for a real CLI container on the non-reuse
path. It is the Go-native loop on every supported platform: the library
re-executes its own executable with an internal marker, and the child decodes
inspect output with the library's strict JSON and inspect parsers instead of
`sed` or `awk`. There is no `/bin/sh` implementation and no feature flag.

Stopping a live reaper (for example, after the last entry is unregistered, or
when a failed pipe write forces a replacement) tears down the tree it owns.
Unix signals the reaper's process group after confirming the reaper stopped.
Windows assigns the reaper to a Job Object and calls `TerminateJobObject`
before the direct kill, so the reaper and every process it started are
terminated as one tree. The native loop starts no backend command until EOF,
and the stop path only runs while the parent is alive, so no `docker.exe` is in
flight there today: this is defense in depth for a reaper that reports before
EOF, and it replaces the direct-child-only limitation on Windows. The job
deliberately does not set `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`: the only job
handle belongs to the parent, and the kernel closes it when the parent dies, so
that limit would kill the watchdog exactly when it has to survive and reap. The
existing hidden console and new process group are unchanged. If the job cannot
be created or the reaper cannot be assigned to it (for example, an environment
that does not allow nested jobs), the reaper still runs, and the stop path
falls back to terminating the direct child only.

Self-execution requires a main-package executable that contains this package.
The reaper is disabled for `-buildmode=c-shared` and `c-archive`, which carry
their own Go runtime, and, on Unix, for setuid/setgid binaries. It also
requires this module (`github.com/hirokazumiyaji/container-go`) to appear as
the main module or a dependency in the build information. There is no
`/bin/sh` fallback: on such a host the library creates no watchdog and
registration is a no-op, so abnormal-exit cleanup is unavailable and explicit
`Terminate`, `Cleanup`, `Prune`, and the rollback paths are the only cleanup.
`-buildmode=plugin` and `shared` may report the host executable's build
information, so the build-mode check cannot reliably detect them; the module
check keeps a plugin host that did not link this package from being
re-executed, while a host that did link it can run the reaper safely. Those
build modes remain unsupported. Re-executing also means a respawn starts
whatever binary now occupies the executable path, so replacing the binary on
disk mid-run changes the reaper version. On Windows the running reaper keeps
the executable image open until it exits, so a reap can briefly outlive the
process that spawned it; a test that starts one should let it finish before
the test binary exits.

Every created container is pre-registered under its name and creation
generation before the backend create starts; after a successful create, the
library verifies the managed/session/creation labels and then retains
Docker's full 64-hex immutable ID as an additional reaper entry.
Name-addressed entries (Apple always, and a Docker create until `run` returns
its ID) are inspected and deleted under the same per-name `flock` as ordinary
generation-checked
deletion when the entry carries a lock. A Docker generation delete is bound
to the immutable ID the inspect reports, so a name-addressed Docker entry
without a lock (the Windows case) is still safe and is reclaimed by that ID;
an Apple name delete always requires the lock. Docker ID entries are deleted
by ID without a name lookup. If a backend returns no parseable ID, the
name-and-generation path remains the deletion target.

Managed Docker networks created by `Client.NewNetwork` use a separate reaper
registration that runs `network rm` instead of container `rm`. The network name
and creation generation are pre-registered before create; after success the
reaper replaces that record with the immutable network ID. A generation entry
inspects with `network inspect`, verifies the creation label, and deletes by
the inspected immutable ID; the network reaper is also unregistered when
`Network.Remove` or a successful `Prune` sweep deletes the network. Because
the container and network reaper children start together at EOF, the network
child retries `network rm` while Docker reports active endpoints until the
container child finishes or the overall reap budget expires. Retries happen on
later passes with backoff after releasing the worker slot, and are deduplicated
per network by immutable ID so an in-use network cannot starve unrelated
entries. Apple Container has no network reaper entries because network creation
is unsupported.

Repeated reaper spawn failures are logged once after the retry limit through
the standard logger and mirrored to the reaper log; delete failures are
ignored by the reaper. Reports from the watchdog (budget expiry with the
unstarted count, lock timeout, and lock failure) are appended to
`<UserCacheDir>/containergo/reaper.log`: a private user-owned regular file
bounded to 64 KiB. Each line starts with a UTC timestamp and the writing
PID. When a new report would pass the bound, the file is truncated first and
all earlier reports are discarded, leaving only the newest report. The file
is created with mode `0600` on Unix and a current-logon-only DACL on Windows.
`CONTAINERGO_REAPER_LOG` selects a different destination path instead. The
destination is validated on every report (regular file, current-user owner,
private permissions) and an unusable destination drops the file report,
while the spawn give-up notice still reaches the standard logger. The reaper
child does not write to stderr (its stderr is the null device), so a report
cannot hold an inherited stderr pipe open. The log is not created until the
first report. Do not use reaper behavior as a cleanup acknowledgement.

The reaper reads `CONTAINERGO_REAPER_BUDGET_SECONDS` (default 120) for the
overall reap budget after EOF and `CONTAINERGO_REAPER_PARALLEL` (default 4)
for the bounded worker-pool size. Malformed or non-positive values fall
back to the defaults. The unprefixed `REAPER_BUDGET_SECONDS` and
`REAPER_PARALLEL` names are not read.

`CONTAINERGO_KEEP=1` is a process-wide diagnostic switch. It disables
automatic deletion by `Cleanup` and `TerminateContainer`, skips reaper
registration, and suppresses automatic rollback on failed creates, `WithFiles`
copies, and wait strategy failures, leaving containers in place for
inspection. It does not suppress explicit `Container.Terminate` or
`Network.Remove`, and `Prune` or `PruneReuseGroup` can still delete containers
and managed networks. `WithReuse` also keeps its reuse replacement behavior, so
a matching stopped or stale created reuse container can still be deleted and
recreated. Treat the variable as a debugging aid, not a global deletion lock.

`container.Prune(ctx)` removes containers this library created that are
selected by the active backend's filter. Apple selects managed containers
in the stopped and created states. Docker selects managed containers in the
exited, dead, and created states. The filter does not select running
containers. On Apple, each candidate is re-inspected and re-verified
(generation, session, managed label, and stopped or created state) under the
stable per-name lock before deletion. On Docker, after the container pass,
`Prune` also removes managed networks with no attached endpoints or remaining
container references, re-verifying their managed and creation labels from a
fresh inspect and retaining networks newer than the 10-minute minimum prune
age. The network pass uses the same `WithPruneOlderThan`, `WithPruneLabel`,
and `WithPruneDryRun` selection rules and returns network IDs alongside
container IDs. Apple has no managed network lifecycle and performs no network
sweep. Per-network failures skip only the affected network and are returned
joined with the removed IDs while remaining candidates are still checked.

Package-level `Prune` intentionally takes only backend-neutral
`PruneOption` values and has no Docker target options. To prune a specific
Docker daemon or context, construct a `Client` with `WithClientDockerHost`
or `WithClientDockerContext` and call `Client.Prune`. `Pull` is different:
package-level `Pull` accepts its own `WithPullDockerHost` and
`WithPullDockerContext` options for a single fetch, while `Client.Pull`
rejects them because the Client pins its target.

`Container.Kill(ctx, signal string)` takes exactly one signal. An empty
string selects the default SIGKILL. A non-empty signal must be a positive
signal number or an uppercase signal name such as `SIGTERM`; any other
spelling is rejected as a validation error before the backend runs.

```go
package docexample

import (
    "context"
    "testing"

    container "github.com/hirokazumiyaji/container-go"
)

func Lifecycle(ctx context.Context, t testing.TB, ctr *container.Container) {
    // The caller's context bounds TerminateContainer.
    defer container.TerminateContainer(ctx, ctr)

    if err := ctr.Kill(ctx, "SIGTERM"); err != nil {
        t.Fatal(err)
    }
    if err := ctr.Kill(ctx, ""); err != nil { // empty string means SIGKILL
        t.Fatal(err)
    }
}
```

`WithPruneQueryTimeout(d)` caps listing and each candidate's lock, verification,
and deletion. It overrides the Client default from `WithClientQueryTimeout(d)`.
The cap is 30 seconds if neither option is set. `WithPruneTimeout(d)` caps the
complete prune. The Client query timeout also caps construction and short
inspection queries, and `WithQueryTimeout(d)` overrides it for an individual Run.
Payload transfers, snapshot logs, lifecycle changes, and verification retries use
the caller deadline when set and the query timeout otherwise. Image fetches use
`WithPullTimeout`.
`Cleanup` and `StrictCleanup` retain their independent 30-second teardown budget.

`container.WithPruneOlderThan(d)` narrows that selection to candidates the
backend reports as created before now-d. It is useful for a sweep on a
shared or remote daemon because a concurrent job's recently stopped
containers are left alone. A candidate whose creation time the backend
does not report is also left in place. Ordinary `Prune` still selects only
stopped and created managed containers, so a running leftover is not removed
until it stops.

`container.WithPruneLabel(key, value)` limits `Prune` and `PruneReuseGroup` to
containers carrying the label, and limits the Docker network sweep in `Prune`
to networks carrying it. A non-empty value requires an exact match; an empty
value requires only that the key is present. Repeated options require every
label. Docker applies the filter in its `ps` and `network ls` queries and
rechecks it on the verified candidate; Apple Container filters the listed
containers client-side. `container.WithPruneDryRun()` performs the same
ownership, state, age, label, minimum-age, and remaining-container-reference checks
for containers and networks and returns the IDs a real prune would remove,
without deleting them or touching reaper state. Containers selected for
removal by the same pass do not block network candidates, so dry-run IDs match
a real prune.

### Remote-daemon and unsupported-host cleanup

The reaper is a local child process (the library executable itself). It cannot
act after the local process tree or runner VM is destroyed, for example when
CI cancels a job or `go test -timeout` kills the process. Containers on a
remote Docker daemon also outlive that local environment. A build where
self-execution is unavailable has no reaper at all. Registration and deletion
are best effort even when the reaper runs; do not treat the reaper as a
cleanup acknowledgement.

For those environments, sweep stopped and created managed containers from `TestMain`
before and after the suite. Call the helper below from `TestMain` and exit
with its result (`func TestMain(m *testing.M) { os.Exit(pruneAndRun(m)) }`):

```go
package docexample

import (
	"context"
	"testing"
	"time"

	container "github.com/hirokazumiyaji/container-go"
)

func pruneAndRun(m *testing.M) int {
	ctx := context.Background()
	// Reap leftovers that are old enough not to belong to a concurrent run.
	_, _ = container.Prune(ctx, container.WithPruneOlderThan(6*time.Hour))
	code := m.Run()
	// Remove this run's stopped and created containers.
	_, _ = container.Prune(ctx)
	return code
}
```

`Prune` removes only stopped and created managed containers, from any session;
running containers are left alone. On Docker it also reclaims managed networks
as described above. On a shared or remote daemon, keep
the age filter for the pre-suite sweep so another job's recently stopped
containers survive, and use plain `Prune` after the suite only when the
daemon is dedicated to this job. The same calls work against a remote
daemon through the process environment or a `Client` pinned to that daemon.

## Reuse (shared containers across tests/processes)

`WithReuse` turns `Run` into a get-or-create for a stable `WithName`.
Concurrent callers in the same process, and parallel `go test` packages
in other processes on the same host, share one container:

```go
package docexample

import (
    "context"
    "testing"

    container "github.com/hirokazumiyaji/container-go"
    "github.com/hirokazumiyaji/container-go/wait"
)

func TestReuse(t *testing.T) {
    ctx := context.Background()
    ctr, err := container.Run(ctx, "redis:7-alpine",
        container.WithName("it-redis"),
        container.WithReuse(),
        container.WithReuseGroup("integration"),
        container.WithExposedPorts("6379/tcp"),
        container.WithWaitStrategy(wait.ForListeningPort("6379/tcp")),
    )
    container.Cleanup(t, ctr) // no-op for reused handles
    if err != nil {
        t.Fatal(err)
    }
    _ = ctr
}
```

Contract:

- `WithName` is required; readiness strategies always re-run.
- An existing container must carry the managed marker, the `WithReuse`
  marker, a valid creation generation, and (on Docker) a valid immutable
  UID. Its image must be compatible. Name conflicts from a racing create
  are treated as success and attach.
- A stopped container, or a created container whose start is reported failed
  (a non-zero exit code or Docker's `State.Error`) or whose creation time is
  older than the 30-second grace period, is considered for deletion and
  recreation only after those ownership checks and the image check pass. A
  fresh created container is polled until it starts. A running container that
  never becomes ready is left alone and returns an error.
- Image compatibility uses the resolved digest or image ID (never the
  original mutable tag). Docker also requires the requested network identity
  to match; omitted `WithNetwork` means the daemon default, and inspect's
  `default` mode is resolved against `NetworkSettings.Networks` (`bridge` on
  Linux, `nat` on native Windows). `host`, `none`, and named networks are
  not wildcards. Reuse re-verifies before returning the handle: Docker uses
  the immutable UID and Apple re-checks the creation generation, so a
  replacement during a wait returns an error instead of being adopted. The
  final verification reuses an identity-checked inspect observation only
  while it is within the existing ~1-second dynamic inspect window: after a
  wait, any fresh observation (which may precede a custom strategy's last
  probe by up to that window) is accepted; without a wait, the ensure
  observation is reused only when no `WithFiles` copy ran and it is younger
  than that window. Otherwise reuse inspects again, so a slow image pull or
  file copy cannot return a stopped or replaced container.
- Port compatibility is backend-specific: Docker compares auto-published
  exposed-port bindings and explicit publications. Apple compares explicit
  published bindings, but cannot compare `WithExposedPorts` declarations
  because the library's Apple inspect model does not retain them. On Apple,
  each new handle uses its own exposed-port declaration against the shared
  container IP, so use distinct names when those declarations must be
  isolated.
- `WithMemory`, `WithUser`, `WithWorkDir`, `WithEntrypoint`,
  `WithCmd`, `WithMounts`, custom labels, `WithReadOnlyRootFS`,
  `WithInit`, `WithDNS`, and `WithStopSignal` must match the creation
  fingerprint stored on the container, or Run returns `ErrReuseMismatch`.
  Omitted options must also match, and the reuse group must match exactly.
  Existing containers without a fingerprint must be recreated before
  attaching. Environment differences still attach unless
  `WithReuseEnvFingerprint` is set; use distinct names when they matter.
  `WithFiles` is copied for every reuse
  caller, including attach callers; a failed attach copy returns an error
  without deleting the shared container. `PullAlways` fetches the image for
  every caller before attach.
- `WithReuseEnvFingerprint()` opts into environment matching for a
  `WithReuse` caller. The library stores a SHA-256 digest of the sorted
  environment key/value pairs in a reserved label and never writes raw
  values to labels or argv. An attach caller that sets the option must
  find the same digest and otherwise returns `ErrReuseMismatch`; an
  existing container without the label must be recreated. Without the
  option, environment differences are ignored on attach, as before.
  The option requires `WithReuse`.
- `Container.Created()` reports whether the `Run` call owns creation of the
  container; `Container.Reused()` is its inverse. A `WithReuse` caller that
  attaches to an existing generation reports `Reused`, while the creating
  caller reports `Created`. When the creating caller is canceled before the
  flight finishes, the first remaining caller that receives that generation
  reports `Created`. When the generation is abandoned without a receiver, the
  library discards it so the next `Run` creates a fresh one and reports
  `Created`.
- `WithPostReadyHook(fn)` runs after readiness and before `Run` returns.
  A hook failure rolls back an ordinary create, and a creating `WithReuse`
  caller discards its generation. Hooks also run for attach callers, but they
  are not a cross-caller barrier: make initialization idempotent or have peers
  detect completion through a wait strategy or application-level signal.
- `WithFiles` directory roots copy the directory contents into
  `ContainerPath`, not the source basename, so repeated reuse attaches do not
  nest. Docker defines the `<staged>/.` source form this relies on. Apple
  Container receives the same form and is covered by the Apple integration
  suite, which skips when that backend is unavailable, so Apple behavior is
  verified only on hosts where that test ran. Overlapping `ContainerPath`
  destinations (exact duplicates or a cleaned directory-prefix relationship
  such as `/config` and `/config/config.json`) are rejected at option
  evaluation so concurrent copies cannot leave completion-order-dependent
  contents; independent destinations still copy in parallel.
  `WithTestLogger(t)` forwards a
  container's logs to `t.Logf` for the test's lifetime; new containers replay
  history and Docker reuse attaches resume just before attach time to tolerate
  clock skew (Apple has no `--since` and replays history). Both test loggers
  redact structural secret patterns and configured values matched at token
  boundaries (very short values are left alone), suppress multi-line PEM
  private key blocks, normalize CR/CRLF to line breaks, and escape terminal
  control characters.
  `WithTestLogOnFailure(t)` is the bounded alternative: it keeps the most
  recent 64 KiB in a ring buffer and emits the redacted lines at `t.Cleanup`
  only when `t.Failed()` is true.
- Each creation carries a generation label; `Terminate`, the
  stopped/stale-created recreate path, and the watchdog reaper refuse to
  delete a replaced generation. Docker handles delete by the immutable ID printed by
  `docker run` (or verified from inspect), so a same-name replacement is not
  the deletion target. Apple name-addressed deletion requires the generation
  and runs inspect plus delete under the per-name `flock`.
- `Cleanup`, `TerminateContainer`, and the watchdog reaper skip reused
  handles so other packages keep working. Explicit `ctr.Terminate` still
  removes the shared container — only do that when nothing else needs it.
- A reused handle rejects lifecycle and copy operations that would change what
  a peer observes with `ErrSharedContainer`: `Start`, `Stop`, `Restart`,
  `Kill`, `Pause`, `Unpause`, `CopyToContainer`, `CopyContentToContainer`, and
  `CopyFileFromContainer`. Without that guard a single package's `Stop` would
  stop a container another package is using, and the damage would surface
  there as an unexplained connection failure. Other methods such as `Endpoint`,
  `State`, `Exec`, `Logs`, and `Inspect` are permitted on a reused handle;
  `Exec` still changes container state, so coordinate it with peers the way
  you would any other shared process. When this process owns the shared
  container's lifecycle, obtain a handle with the refusal lifted by calling
  `ctr.Shared()`. `Cleanup` and `TerminateContainer` still never delete a
  reused handle. `WithFiles` is not guarded because it runs as part of `Run`:
  files are staged at create time and copied again by every caller that
  attaches, so a peer can observe a later caller overwriting them.
- `CONTAINERGO_KEEP=1` does not change this reuse contract: a matching
  stopped or stale created reuse container can still be deleted and
  recreated, and `PruneReuseGroup` can still remove the group.
- The per-name `flock` protects the generation-checked ordinary
  `Terminate`/failed-create cleanup paths, Apple `Prune` and
  `PruneReuseGroup`, and reaper entries that address a name. Docker reaper
  entries that use the full immutable ID are not name-addressed and need no
  lock. Treat external uncoordinated CLI operations as uncoordinated.
- `container.PruneReuseGroup(ctx, "integration")` force-removes every
  container tagged with that group (CI teardown). The group is a label and
  part of reuse compatibility and the shared-flight key; attachment requires
  an exact match. On Apple Container, it applies the same fresh
  candidate inspection (generation, session, managed/reuse/group labels,
  running/stopped/created state) under the per-name lock before deletion.
  Ordinary `Prune` uses the backend filter described above; on Docker that
  means exited, dead, and created containers.

This library does not reset application data between tests. Prefer a
per-test key prefix, separate DB schemas/namespaces, or an `Exec` setup
step (`FLUSHALL`, `TRUNCATE`, …) before assertions.

## Security notes

- Every CLI call is an argv vector; no shell is involved anywhere. The reaper
  receives container IDs only as validated stdin data and decodes them in
  memory. Name-addressed entries use the shared `nameRE` token rule, while
  Docker's full 64-hex immutable IDs are accepted separately; Apple's
  stricter 2–63-character name check runs before container creation.
- `CopyToContainer` opens regular files and directories without following
  final links, then snapshots the opened handles into a per-user private
  staging path before invoking the backend. `WithFiles` accepts regular files
  and directories; it rejects a symlink or special file root when the option
  is applied, before any backend call, and rejects a symlink, reparse point, or
  special file inside a directory while building the snapshot. Snapshots are
  bounded by `MaxCopyToContainerSize` (64 MiB of file bytes),
  `MaxCopyToContainerEntries` (10,000 entries), `MaxCopyToContainerDepth`
  (128), and `MaxCopyToContainerMetadataSize` (8 MiB of visited source
  paths). The snapshot intentionally preserves names, bytes, and Unix
  permission bits only; timestamps, ownership, setuid/setgid bits, ACLs,
  extended attributes, alternate data streams, sparse layout, and hardlink
  identity are not preserved.
- `WithFiles` accepts exactly one of `HostPath` or a non-nil `Content` byte
  slice; setting both or neither is a `ValidationError` when the option is
  applied. An empty non-nil slice copies an empty file. `File.Mode` overrides
  the Unix permission bits on the private staged copy: zero preserves host
  permissions and defaults content to `0600`, while a non-zero value must
  contain only permission bits (type, setuid, setgid, and sticky bits are
  rejected). Overlapping `ContainerPath` values across one or more
  `WithFiles` calls are also a `ValidationError`, because copies run
  concurrently. `CopyContentToContainer` applies the same staging and mode
  rules to an existing handle. Content never appears in argv, errors, or
  diagnostics, and its staging file is removed with the staging directory on
  success, failure, and cancellation.
- On Unix, environment variables are passed through a `0600` file in a
  validated, current-user-owned `0700` directory under the canonical
  `os.UserCacheDir()` path. The library resolves existing symlinked ancestors
  once, rejects `..` and untrusted writable ancestors, and never uses
  `TMPDIR`. The root marker is created with an exclusive, locked hand-off;
  a partially written marker is repaired only while the private root is empty.
- Stale cleanup removes only exact, owned library children. A staging
  directory is eligible after `24h`; marker-before-lock and tombstoned
  partial-removal states are self-healing. An initialized directory is never
  aged out: its unlocked writer lock is the liveness proof. If an entry is
  unmarked, replaced, or contains an unexpected child, cleanup fails closed
  and leaves it for manual inspection and removal. Cleanup failures are
  returned and retried before `Run`, reuse creation, or `Exec` returns.
- On Windows the env file is stored under `%LocalAppData%\containergo-env-v1`
  with a protected DACL granted only to the current logon (plus
  Administrators and LOCAL SYSTEM), the same allowlist used by copy staging.
  The root, each directory, and every file are revalidated before use and
  before removal, and reparse points at any component fail closed. `LockFileEx`
  serializes creation and crash cleanup instead of POSIX advisory locks.
  Because reparse points in the `%LocalAppData%` ancestors are rejected, a
  profile redirected through a junction fails closed with `Run`/`Exec` rather
  than writing the secret through the link. Cleanup removes the env file,
  marker, and lock file in that order and stops at the first failure, so a
  transient sharing violation leaves the marker and writer lock in place for
  the retry. When cleanup gives up (a non-retryable failure or an exhausted
  budget) the writer lock is released, and the next scan reclaims the
  directory instead of leaving an unrecoverable one.
- Env keys must be valid, non-empty UTF-8 without `=`, Unicode whitespace or
  controls, a leading `#`, or a leading BOM. Values must be valid UTF-8
  without Unicode controls, NUL, CR/LF, U+2028, or U+2029. Other non-control
  Unicode, spaces, and `=` remain valid values. Rejecting controls (including
  tab) and invalid UTF-8 is an intentional compatibility change: a backend may
  accept a value that the library refuses to put in a line-delimited env file.
- Registry credentials are never handled by this library; use
  `container registry login` for Apple Container or `docker login` for
  Docker. The backend CLI owns the resulting credentials and registry
  context.
- `Run` passes the verified identity returned by image inspect (or a
  Docker image ID) to the backend, so a later local tag reassignment
  does not change that create. Apple descriptor-backed references are
  checked for local addressability before create and the resulting
  container identity is verified before return. Caller-supplied
  `name@digest` references remain pinned; `WithAllowMutableImageTag`
  applies only to mutable tags and explicitly authorized compatibility
  fallbacks. `container run` is never
  used as an implicit fetch. This is a backend/API guarantee, not a
  claim that every tag-to-registry operation is atomic: a mutable tag
  can still be replaced before the post-pull inspect, and an
  identity-less backend requires the explicit compatibility fallback.

### Legacy reaper staging files

The current watchdog decodes inspect output in memory and never writes the
raw output to disk. Older versions used an un-namespaced `mktemp` file, so a
reaper killed during inspect can leave a file containing container environment
data. Those legacy names cannot be safely attributed
to this library. To investigate or clean them up, first stop all
container-go and watchdog processes, inspect the per-user temporary directory
(the effective `TMPDIR`, not an assumed `/tmp`) using a metadata-only listing
restricted to regular files owned by that user and the affected time window.
Do not grep file contents into a terminal, follow symlinks, or run a broad
recursive delete. Remove only files that you can positively attribute to the
affected run. Treat any credentials that may have appeared in inspect output
as exposed and rotate them; deleting a stale file does not revoke a secret.


## Public API index

The sections above explain behavior. This index lists the exported API so every
symbol is findable from the README; symbols without a section of their own are
described here.

**Constructors and package functions** — `Run` creates, starts, waits for, and
returns a handle. `Pull` fetches an image without creating a container.
`Prune` removes this library's stopped and created containers without force,
so a container that restarted after inspection is retained. `PruneReuseGroup`
force-removes every container tagged with the given `WithReuseGroup` value,
running, stopped, or created, for CI teardown. `NewClient` and `NewClientContext` pin the backend, target, and
runner settings used by `Client.Run`, `Client.Pull`, `Client.Prune`, and
`Client.PruneReuseGroup`; they read the process environment once and freeze it.
`Cleanup` and `StrictCleanup` register test teardown, and `StrictCleanup` fails
the test when teardown fails. `TerminateContainer` is the nil-safe helper for
deferred teardown.

**Container** — `ID`, `Image`, `State`, `Inspect`, `Created`, `Reused`,
`Shared`, `TargetHost` (the effective backend host chosen for this handle),
`Start`, `Stop`, `Restart`, `Kill`, `Pause`, `Unpause`, `Terminate`, `Wait`,
`ExitCode`, `Endpoint`, `Host`, `MappedPort`, `ContainerIP`, `Exec`, `ExecTo`,
`Logs`, `LogsWithOptions`, `LogsTo`, `FollowLogs`, `FollowLogsTo`, the copy
methods, and the attachment accessors `StopAttached`, `AttachedDone`, and
`AttachedError`. `WithAttachOutput` starts a writer during creation;
`StopAttached` stops the log stream but does not close the writer, which the
caller owns, `AttachedDone` reports when the stream finished, and
`AttachedError` reports its error.

**Run options** — `Option` with the container options described under
[Run options](#run-options), including `WithWaitStrategy`, `WithPullPolicy`,
`WithLabels`, `WithMounts`, and the reuse options.

**Exec options** — `ExecOption` with `WithExecEnv`, `WithExecUser`,
`WithExecWorkDir`, `WithExecMaxBytes`, `WithExecStderr`, and
`WithExecTimeout`.

**Client** — `Client`, `ClientOption`, and the options `WithClientBackend`,
`WithClientBinary`, `WithClientDockerHost`, `WithClientDockerContext`,
`WithClientDockerConfig`, `WithClientPlatform`, `WithClientRunner`, and
`WithClientQueryTimeout`. Its accessors are `Client.Backend`,
`Client.DefaultHost`, and `Client.IsRemote`.

**Pull** — `PullOption` with `WithPullBinary`, `WithPullRunner`,
`WithPullPlatform`, `WithPullTimeout`, `WithPullDockerHost`, and
`WithPullDockerContext`.

**Prune** — `PruneOption` with `WithPruneBinary`, `WithPruneRunner`,
`WithPruneLabel`, `WithPruneParallelism`, `WithPruneTimeout`,
`WithPruneOlderThan`, and `WithPruneDryRun`.

**Networks** — `Network` with `Name`, `ID`, `Labels`, and `Remove`;
`Client.NewNetwork`, `NetworkOption`, and `WithNetworkLabels`. Network
creation and removal are Docker-only; Apple returns `ErrUnsupportedCapability`.
Failed-create cleanup failures are reported as `*NetworkCleanupError`.

**Mounts** — `Mount`, `MountType`, `WithMounts`, and the constructors
`BindMount`, `TmpfsMount`, and `VolumeMount`.

**Files and copy** — `File`, `FileFromHost`, `FileFromContent`, `WithFiles`,
`CopyContentToContainer`, `CopyToContainer`, `CopyFileFromContainer`, and
`MaxCopyToContainerSize`.

**Bounded and streaming output** — `ExecTo`, `LogsTo`, `FollowLogsTo`,
`LogsWithOptions`, `OutputStats`, `TruncationReporter`, `Streamer`, and
`ErrOutputTruncated`; see [Output contract](#output-contract).

**Runners and CLI injection** — `Runner`, `WriterRunner`, `StdinRunner`,
`RunnerOutputStats`, `ExecRunner`, `ExternalRunner`, `WithRunner`,
`WithBinary`, `WithRunTimeout`, `WithProbeTimeout`, `WithDockerHost`,
`WithDockerConfig`, `WithAttachOutput`, `WithReuseAttachTimeout`, and
`WithReusePollInterval`.

**Inspection** — `InspectInfo` and the `PortBinding` values it returns.

**Errors** — `CLIError`, `ConfigError`, `ValidationError`, `CleanupError`,
`ErrCleanupFailed`, `ExecTerminationError`, `ErrExecTerminationUnsupported`,
`SystemNotRunningError`, `ErrSystemNotRunning`, `ErrContainerNotFound`,
`ErrGenerationReplaced`, `ErrSharedContainer`, `ErrReuseMismatch`,
`ErrUnsupportedCapability`, `ErrInvalidOption`, `ErrInvalidConfiguration`,
`ErrOutputTruncated`, `ErrImageIdentityUnavailable`,
`ErrImageIdentityMismatch`, `ErrImageIdentityNotLocal`, `ErrImageNotFound`,
`ErrPullNeverUnsupported`, `ErrContainerNotStopped`, `ErrExitCodeUnavailable`,
`ErrPortNotExposed`, `ErrEndpointUnreachable`, `ErrNoReachableHost`,
`ErrNetworkMismatch`, `ErrNetworkInUse`, `ErrOutputDelivery`,
`NetworkCleanupError`,
`ErrLogStreamSetup`, `ErrCopySourceUnsupported`, `ErrCopySourceChanged`,
`ErrCopySourceTooLarge`, `ErrCopySourceTooManyEntries`, `ErrCopySourceTooDeep`,
`ErrCopySourceMetadataTooLarge`, `ErrCopyFileNotRegular`,
`ErrCopyFileFromContainerTooLarge`, and
`ErrCopyFileFromContainerUnsupported`.

The first example pins a target with a `Client`, pulls an image, runs a
container, resolves an endpoint, and prunes:

```go
package docexample

import (
    "context"
    "fmt"

    container "github.com/hirokazumiyaji/container-go"
)

func UsingClient(ctx context.Context) error {
    client, err := container.NewClient(
        container.WithClientBackend("docker"),
        container.WithClientDockerHost("unix:///var/run/docker.sock"),
    )
    if err != nil {
        return err
    }
    if err := client.Pull(ctx, "redis:7-alpine",
        container.WithPullPlatform("linux/amd64")); err != nil {
        return err
    }
    ctr, err := client.Run(ctx, "redis:7-alpine",
        container.WithExposedPorts("6379/tcp"),
    )
    if err != nil {
        return err
    }
    defer func() { _ = ctr.Terminate(ctx) }()
    endpoint, err := ctr.Endpoint(ctx, "6379/tcp")
    if err != nil {
        return err
    }
    fmt.Println(endpoint)
    removed, err := client.Prune(ctx,
        container.WithPruneDryRun(),
        container.WithPruneParallelism(2),
    )
    fmt.Println(removed)
    return err
}
```

The second example pins the Docker backend, mounts host, tmpfs, and volume
sources, stages a file, copies a directory in and a file out, and bounds the
captured logs. Copy-out needs a Docker client and server 29.7 or newer; Apple
Container returns `ErrCopyFileFromContainerUnsupported`.

```go
package docexample

import (
    "bytes"
    "context"
    "io"
    "os"

    container "github.com/hirokazumiyaji/container-go"
)

func UsingMountsAndCopy(ctx context.Context, dir string) error {
    client, err := container.NewClient(container.WithClientBackend("docker"))
    if err != nil {
        return err
    }
    ctr, err := client.Run(ctx, "alpine:3.20",
        container.WithCmd("sh", "-c", "sleep 60"),
        container.WithMounts(
            container.BindMount(dir, "/host", true),
            container.TmpfsMount("/scratch"),
            container.VolumeMount("data", "/data"),
        ),
        container.WithFiles(
            container.FileFromContent("/etc/motd", []byte("hello\n"), 0o644),
        ),
    )
    if err != nil {
        return err
    }
    defer func() { _ = ctr.Terminate(ctx) }()

    if err := ctr.CopyToContainer(ctx, dir, "/copied"); err != nil {
        return err
    }
    reader, err := ctr.CopyFileFromContainer(ctx, "/etc/motd")
    if err != nil {
        return err
    }
    defer func() { _ = reader.Close() }()

    var logs bytes.Buffer
    if _, err := ctr.LogsTo(ctx, &logs, container.LogsOptions{MaxBytes: 4096}); err != nil {
        return err
    }
    _, err = io.Copy(os.Stdout, reader)
    return err
}
```

## Differences from testcontainers-go

Not supported (Apple Container has no equivalent, or out of scope):

| testcontainers-go | Here |
|---|---|
| `wait.ForHealthCheck` | Docker only (`wait.ForHealthcheck`); Apple Container has no healthcheck |
| Building from a Dockerfile | Out of scope (use `container build` / `docker build` yourself) |
| Ryuk reaper container | Replaced by the local watchdog reaper process, with the limitations described above |
| Random host port mapping | Apple backend connects to the container IP directly; Docker backend auto-publishes to random loopback ports |
| Network/volume creation and lifecycle management | Docker supports user-defined networks through `Client.NewNetwork` and `Network.Remove` (managed labels, `Prune`, and reaper reclaim); Apple returns `ErrUnsupportedCapability` for network creation/removal. `WithNetwork` still attaches an existing network, and `WithMounts` accepts bind, named-volume, and tmpfs mounts. Volume lifecycle management remains out of scope. A bind mount against a remote Docker daemon is rejected with `ErrUnsupportedCapability`; Windows host paths are accepted for local Docker. |
| `GenericContainerRequest.Reuse` | `WithReuse` + `WithName`: cross-process get-or-create with mandatory re-wait and no Cleanup/reaper ownership |

## Development

```text
make test                # unit tests (no backend needed)
make vet
make integration         # integration tests (skips bench/singleflight); each backend skips if unavailable
make integration-docker  # Docker-backend integration tests only
make bench-integration   # pull-heavy bench and singleflight (bench module needs Go 1.26+)
```

Integration tests pull library images via `public.ecr.aws/docker/library/...`
to avoid anonymous Docker Hub rate limits. Set `CONTAINERGO_BACKEND=apple`
or `docker` to skip the other backend.

GitHub Actions runs unit tests and race tests on `ubuntu-latest` with Go
1.26.0 and the stable Go release, then runs lint and `govulncheck`. It
also runs the Docker integration matrix on `ubuntu-latest`; Apple
Container integration remains a local test because the hosted runners do
not provide that service. The non-integration documentation test extracts
all fenced code blocks from both language versions of this README and the
design document, compares paired blocks after removing comments, and
compiles the Go blocks in a temporary module with a quoted local
`replace`. The tagged examples under `examples/` exercise a real backend.

The cross-platform job also runs unit tests and tagged vet on macOS and
Windows, including Windows-specific environment-file and process tests.
The cross-build job builds and vets `solaris/amd64`, `illumos/amd64`, and
`aix/ppc64` on `ubuntu-latest`.

Design document: [docs/design.md](docs/design.md) (日本語版:
[docs/design.ja.md](docs/design.ja.md)). The implementation phases in that
document are historical; the current API and behavior are maintained in
the source and tests.

Contributing: [CONTRIBUTING.md](CONTRIBUTING.md). Security reports:
[SECURITY.md](SECURITY.md).

## License

MIT
