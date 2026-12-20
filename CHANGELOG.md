# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Security

- Open environment files with `O_CLOEXEC` so a concurrent fork or exec cannot
  inherit descriptors to secret environment files or their locks, and with
  `O_NONBLOCK` so a FIFO swapped in at the path cannot block the open. File
  ownership is checked against the effective UID, matching the kernel's owner
  for setuid processes.
- Move the cross-process name lock from a fixed `/tmp/container-go-<uid>` path
  into the per-user cache directory, and require a private directory that this
  user owns. Another local user can no longer pre-create the lock directory to
  deny every locked operation. Cooperating processes that resolve a different
  cache directory (for example a different `HOME` or `XDG_CACHE_HOME`) must set
  `CONTAINERGO_LOCK_DIR` to the same path. A cache base that is group- or
  world-writable, or that cannot be created, now fails the locked operation with
  a hint to set `CONTAINERGO_LOCK_DIR`; processes running an older release use
  the previous `/tmp` lock and therefore do not share the namespace during an
  upgrade.
- Validate the reaper lock file with the same owner, mode, and regular-file
  checks as `lockName`, and open it with `O_NONBLOCK`. A substituted FIFO or
  non-private file is rejected instead of blocking a delete.
- Redact structural secrets in CLI diagnostics before trimming them. `CLIError`
  keeps a bounded trailing stderr window so a password prefix or private-key PEM
  header outside the rendered 64 KiB tail still reaches the redaction rules, and
  `Run`, `RunTo`, and streaming terminal errors all render the redacted tail.
- Redact caller values in `Exec` and `ExecTo` failures, including verification,
  environment-file, classification, and streaming errors, so exec environment
  values and command arguments do not survive in `CLIError.Args`/`Stderr`.
- Redact handle secrets in `Logs`, `LogsWithOptions`, `LogsTo`, `FollowLogs`, and
  `FollowLogsTo` errors, including follower startup failures and terminal stream
  errors returned by `Read` and `TerminalError`. A follower keeps the handle's
  redaction from when it started, so a terminal error read after `Terminate`
  is still redacted.
- Redact sensitive argv in `internal/cli` stream setup, cancellation, and terminal
  wait diagnostics instead of embedding the raw command line.
- Bound the watchdog reaper's `flock` acquisition with a 30-second timeout and
  confirm the reaper process has stopped before signaling its process group, so a
  wedged lock holder cannot stall later cleanup and an in-flight backend child
  cannot race the group teardown (#332). An entry skipped by a lock timeout is
  reported to the reaper log. Where stop observation is unavailable (BSD, Solaris, or
  Linux without pidfd), only the direct reaper process is terminated, so helper
  processes in its group may survive.
- Write watchdog reaper reports (budget expiry with the unstarted count and
  lock timeout/failure) to a bounded private log file under the per-user cache
  directory (`containergo/reaper.log`, mode 0600, 64 KiB cap) or to the path
  in `CONTAINERGO_REAPER_LOG`, instead of the child's stderr, which was
  attached to the null device and never observed. Each line carries a UTC
  timestamp and PID, file-locked appends serialize size checks and writes
  across processes, and a report that would pass the cap truncates the file so
  only the newest report remains. An unusable destination drops the file
  report. The spawn give-up notice stays on the standard logger and is also
  mirrored to the reaper log. Rename the undocumented `REAPER_BUDGET_SECONDS`
  and `REAPER_PARALLEL` tuning variables to `CONTAINERGO_REAPER_BUDGET_SECONDS`
  and `CONTAINERGO_REAPER_PARALLEL` and document them (#471).
- `CopyFileFromContainer` verifies that the opened file is the one it
  inspected and reports a replacement as `ErrCopyFileNotRegular`. On Windows
  the file ID is read from the inspecting no-follow handle rather than resolved
  from the path later. Reparse points are rejected before a Windows handle is
  returned, and reads are bounded at `MaxCopyFileFromContainerSize` so a file
  that grows after inspection cannot escape the limit. The returned reader now
  provides only `Read` and `Close`; it no longer exposes `*os.File` methods
  such as `Seek` or `ReadAt` through type assertions.
- Stream `CopyFileFromContainer` from `docker cp <id>:<path> -` and inspect the
  tar header before writing the body to the host, aborting the CLI as soon as
  the header reports a size above `MaxCopyFileFromContainerSize`. An oversized
  file can no longer fill the private staging directory before it is rejected.
  A custom runner that only implements `Run` now fails closed with
  `ErrCopyFileFromContainerUnsupported` instead of buffering the whole copy-out
  stream in memory before the header can be rejected.
- Windows copy staging requires an allow ACE for the current user in the
  staging DACL; Administrators or SYSTEM entries alone no longer pass.
- Remove a one-off fallback staging parent together with the operation's
  private staging directory instead of leaking it on every copy, and remove it
  when its ownership or DACL cannot be verified.
- Match secret field names by identifier components during diagnostic
  redaction, so ordinary log lines such as `signal=SIGTERM`, `passed=true`, and
  `stdout: ...` are no longer redacted, while unseparated names such as
  `PGPASSWORD` and qualified ones such as `MYSQL_PWD` still are. Multi-line
  continuation follows only credential-named fields and only across lines that
  look like a wrapped base64 or PEM body, so following log lines and stack
  traces stay visible.
- Register only secret values from HTTP wait strategies: request method, path
  without a query, port, and header names are no longer treated as secrets.
  Values of secret-named query parameters are redacted everywhere; other query
  values are redacted only as whole tokens and are skipped when shorter than
  four characters or `true`/`false`. Dotted `Bearer` tokens are redacted whole.
- Keep non-secret diagnostic metadata visible: generated and explicit
  container names, port specifications, HTTP request metadata, and `ForLog`
  patterns are no longer registered as secrets; built-in wait validation
  failures carry `ValidationError.Option` `"WithWaitStrategy"` and retain
  their `wait.ConfigError` values. Container-name and port-specification
  validation errors keep their visible values. Exec argv, container command
  arguments, entrypoint, user, working directory, network, and values shorter
  than four bytes are matched only at token boundaries in diagnostic, client,
  and Docker endpoint-resolution redactors so short values such as a context
  name no longer corrupt unrelated words. Environment and credential values
  remain force-redacted, and userinfo passwords in malformed HTTP wait paths
  are registered as secrets; the boundary-matching tradeoff is documented in
  `docs/design.md` (#455).
- Redact `WithTestLogger` and `WithTestLogOnFailure` container log output before
  it reaches `t.Logf`: structural secret patterns are applied, configured
  values are matched at token boundaries while very short values are left
  readable, and multi-line PEM private key blocks are suppressed (#458).
- On macOS, process-stop detection passes `P_PID` instead of `P_ALL` and
  confirms `siginfo_t.si_pid` names the process being observed, so an unrelated
  stopped child can no longer satisfy the process-group teardown barrier (#385).
- Enforce Docker's context-name grammar for `DOCKER_CONTEXT`,
  `WithDockerContext`, `WithClientDockerContext`, and `WithPullDockerContext`;
  run `docker context inspect -- <name>` and require the inspected context to
  report the requested name, so a flag-shaped value cannot spoof a local
  endpoint (#385).
- On Windows, compare `DOCKER_HOST`, `DOCKER_CONTEXT`, and `DOCKER_CONFIG`
  case-insensitively when pinning the runner environment and preparing prune
  targets, matching `cli.MergeEnv`, so a lowercase key cannot bypass target
  pinning or the removal marker (#385).
- A cached image identity that is not pinned is returned only to a `Run` that
  opted into `WithAllowMutableImageTag`; a default fail-closed `Run` re-inspects
  and returns `ErrImageIdentityUnavailable` instead of inheriting another
  caller's mutable-tag fallback from the shared image-presence cache (#386).
- `waitError` implements `Unwrap() []error` so every retained child error and
  the `ForSQL` runtime redactor stay reachable, and `ForAll` no longer extracts
  a single primary cause. `wait.Validate` and `ValidateWithPorts` redact and
  sanitize `*ConfigError` values, and `WithWaitStrategy` records diagnostic
  secrets before validation can fail (#386).
- `wait.ForHTTP` diagnostics decompose `Authorization` and
  `Proxy-Authorization` into Bearer/Basic tokens and decoded credentials, and
  filter strategy, log, and exec values that cannot fit the streaming redaction
  window (#386).
- `wait.ForSQL` DSN redaction uses a driver-aware tokenizer covering URL
  userinfo and secret-named query parameters (case-insensitive), scheme-less
  MySQL `user:pass@proto(addr)/db` values, semicolon-separated ADO/ODBC fields
  with braced escapes, and libpq quoted values with backslash escapes; malformed
  URLs still yield their query secrets. `ForSQL` no longer registers static
  diagnostic values, so only DSN credentials are redacted and the driver, port,
  and query stay readable (#386, #391).
- Diagnostic parsing treats `--network-alias` as consuming its value so the
  image positional is no longer redacted; configuration diagnostics include
  Docker target boundary values, and prune diagnostics register `WithPruneLabel`
  values (#386).
- CLI timeout, cancellation, launch-failure, and `ErrWaitDelay` errors keep
  redacted command context and `errors.Is` support; timeout and `ErrWaitDelay`
  context errors omit captured raw stderr, whose bounded tail could drop a
  structural secret prefix, and cancellation racing a concrete exit preserves
  the CLI failure and context error without duplicating the command or stderr
  (#303).
- Prune errors redact reuse groups, explicit Docker target settings, and
  resolved remote endpoints for package and `Client` operations. Explicit local
  sockets and loopback tunnels remain protected and implicit default local
  endpoints stay readable; parsed remote hostnames are matched at token
  boundaries including short private names, and the hostname `docker` remains
  visible while its raw endpoint URL is masked (#304).
- URL credential redaction uses the whole authority up to `/` or whitespace,
  splits userinfo at the last `@` and the password at the first `:`, and handles
  `@`, `:`, `#`, `?`, quotes, angle brackets, and backticks inside passwords
  without leaking (#457).
- `Container.State`, `Inspect`, `Host`, `MappedPort`, `Wait`, `Start`, `Stop`,
  `Restart`, `Kill`, `Pause`, `Unpause`, and `Terminate` now return CLI errors
  redacted with the handle's diagnostic values, matching the existing
  `ExitCode`, `Endpoint`, `Logs`, and `Exec` boundaries. Redacted error facades
  keep `errors.As` support for `net.Error`/`Timeout` through a wrapped context
  deadline (#530).

### Performance

- Make streaming diagnostic redaction scale linearly with long lines: scan
  structural markers as new chunks arrive with a bounded overlap instead of
  re-matching every marker across the chunk, and gate each regexp redaction pass
  on the literal it needs. `RedactTail` still tracks streaming state over the
  complete input but redacts and retains only the newest `limit + overlap` bytes
  of streamed output, evicting older chunks from the front only while the chunks
  behind them still cover that window; if redaction of the retained chunks
  produces fewer than `limit` bytes, it returns a shorter safe suffix of the
  full output. A 2 MiB single-line `RedactTail` drops from multi-second work to
  tens of milliseconds (#466).
- Reuse flight leaders reuse the image resolution and inspect observation from
  ensure, so attaching to an existing container without a wait needs one
  container inspect and one image inspect (plus Apple's pinned-reference
  addressability check), while waiters still re-resolve and re-inspect. The
  pre-return verification now reuses an identity-checked observation only
  within the existing ~1-second dynamic inspect window: after a wait, any
  fresh observation (which may precede a custom strategy's final probe by up
  to that window) is accepted; without a wait, the ensure observation is
  reused only when no `WithFiles` copy ran and it is still within the window.
  Otherwise reuse inspects again, so a slow pull, copy, or wait cannot return
  a stopped or replaced container (#464).
- Consolidate duplicate container inspects during waits: publish the verified
  post-create inspect as the dynamic snapshot, and share one lifecycle
  observation for a bounded window across a child's final check, the
  composite's final check, and the next child's initial probe while a leaf's
  final check still re-inspects. `ForExit` now backs off from 100ms to a 1s cap
  by default because each check is a lifecycle inspect (#463).
- Reclaim abandoned environment-file directories at most once per 30 seconds per
  cache root instead of on every `WithEnv`/`WithExecEnv` write, keeping the
  root-lock critical section to the staging directory. A failed scan is not
  recorded, so an entry the scan found keeps failing writes until it is
  removed; a new entry is detected by the next due scan or Run preflight.
- Stage copied files through a pooled 32 KiB buffer off the kernel zero-copy
  path, and use bounded `copy_file_range` chunks on Linux and FreeBSD so large
  copies no longer fall back to a userspace read/write loop or allocate a fresh
  buffer per file.
- Decode inspect platform objects in one pass, and skip the null-field map decode
  for inspect entries whose bytes contain no JSON null.
- Reuse the composed diagnostic redactor for a handle when no per-call values are
  supplied, and avoid rebuilding unchanged assignment, JWT, and sanitized text.
- Track the earliest expiry in the image-presence and Docker metadata caches so
  inserts no longer sweep the whole map while no entry can be stale.
- Accept a `ForLog` match from a still-running follow stream immediately instead
  of waiting out the 100-250ms settlement idle window on every successful wait.
  A stream whose CLI has already exited still drains and reports its terminal
  error before readiness is accepted.
- Stream and scan `/proc/net/tcp` and `/proc/net/tcp6` incrementally for
  `ForListeningPort` and `ForExposedPort`: the parser allocates nothing per line,
  returns at the first match, and no longer relies on a 1MiB capture that could
  truncate the IPv6 table behind a large IPv4 connection table.
- Skip the Docker liveness probe when the failed command already carries a
  daemon response or a definitive not-found diagnostic (while still probing
  daemon-down responses), and cache probe results per target for one second so
  repeated failures in a wait loop no longer spawn a probe for every attempt
  (#467).
- Derive the Docker default network from the inspected container platform and
  cache package-level Docker metadata for up to five seconds, keyed by the
  effective `DOCKER_HOST`, `DOCKER_CONTEXT`, `DOCKER_CONFIG`,
  `HOME`/`USERPROFILE`, runner binary, and runner environment. Repeated and
  parallel package-level `Run` and `WithReuse` attaches no longer spawn
  `docker context inspect` or `docker version` for every operation; an external
  context switch or config edit may be observed up to five seconds late by
  package-level operations (#465).
- Skip diagnostic value collection and redactor construction on successful
  wait paths, decode required inspect and reaper fields with
  `strictjson.NonNull` in one typed pass instead of an extra map pass, and read
  health state without cloning engine info (#390).
- Decode Apple's `container ls --all --format json` once for both prune IDs and
  candidate metadata, cache one `docker version` result for the daemon-OS and
  copy-out version checks (only usable responses are cached, and a copy-policy
  rejection removes the entry), floor the exec-based port probe interval at
  250 ms reusing the last closed result, reuse one `*sql.DB` for a whole
  `ForSQL` wait, hash and copy `ForLog` lines once, and throttle Windows stale
  env-directory cleanup to the 30-second Unix interval (#390).
- `WithReuse` port compatibility converts inspect bindings once per observation
  instead of once per declared port, avoiding P×B copies on large port sets and
  attach retries (#426).

### Added

- Add `Client.NewNetwork` and `Network.Remove` for Docker user-defined test
  networks, with `Network` (`Name`, `ID`, `Labels`, `Remove`), `NetworkOption`,
  `WithNetworkLabels`, `ErrNetworkInUse`, and `NetworkCleanupError`. Networks
  carry managed/session/creation labels, are registered with the watchdog
  reaper, and are reclaimed by `Prune`; Apple returns
  `ErrUnsupportedCapability` (#479).
- `wait.DiagnosticBoundaryValues` returns the strategy values that are redacted
  only at token boundaries, so a caller that composes the wait strategies into a
  handle can apply the same boundary-aware redaction.
- `ErrCleanupFailed` classifies a `*CleanupError`, including when the cleanup
  cause itself is unavailable.
- `ErrReuseMismatch` identifies incompatible reuse configuration, image, network,
  platform, and port settings.
- `ErrExitCodeUnavailable`, `ErrContainerNotStopped`, and `InspectInfo.ExitCodeReported`
  distinguish unavailable process status from a reported zero exit code.
- Add `WithClientQueryTimeout` for Client construction, Run queries, container
  control operations, and prune defaults, and `WithPruneQueryTimeout` for an
  individual prune's listing and candidate budgets.
- Support `WithEnv` and `WithExecEnv` on Windows: the env file lives under
  `%LocalAppData%\containergo-env-v1` and is created with a protected DACL
  limited to the current logon, with `LockFileEx`-based crash cleanup.
- Expose already-parsed inspect metadata through `InspectInfo.Health`
  (healthcheck status and failing streak), `InspectInfo.ImageDigest`,
  `InspectInfo.NetworkMode`, `InspectInfo.Networks`, and
  `InspectInfo.NetworkAliases`.
- Add `Container.Created` and `Container.Reused` so a `WithReuse` caller can
  tell whether its call created the container or attached to an existing one.
- Add `WithPostReadyHook` for setup that runs after readiness and before `Run`
  returns; a failed hook rolls back an ordinary create and discards a
  `WithReuse` generation created by that call. Add `WithTestLogger` for
  forwarding container logs to a test while it runs.
- `WithFiles` now accepts a host directory and copies its validated contents
  into `ContainerPath`, so repeated reuse attaches do not nest a basename
  level; symlinks and special files inside the tree are still rejected (#344).
- Add `WithExecStderr` to keep the exec'd process's stderr out of `Exec`'s
  stdout and deliver it to a separate writer.
- Add `WithExecStdin` to attach a caller reader to an exec'd process's stdin
  with `exec -i`. `ExecRunner` implements the optional internal stdin
  extension so the existing `Runner` interface stays compatible, a typed-nil
  reader is a `*ValidationError`, and command completion or cancellation
  closes the stdin pipe and a closable reader. A reader failure is returned
  as an error even when the command exits successfully. The child is always
  reaped; because Go cannot interrupt a read on a non-closable reader, a
  permanently blocked reader can leave only its copy goroutine until the read
  returns.
- Expose `WriterRunner`, `StdinRunner`, and `RunnerOutputStats` in the root
  package so a custom `Runner` can implement streaming output and stdin support
  without naming internal types or embedding `ExecRunner`. `RunnerOutputStats`
  reports per-stream byte counts and truncation and is distinct from the
  `OutputStats` returned by `ExecTo` and `LogsTo` (#478).
- Add `FollowLogsOptions`, `FollowLogsWithOptions`, and
  `FollowLogsToWithOptions`, and add `LogsOptions.Timestamps`. Docker emits
  `--tail`, `--since`, and `--timestamps`; the Apple backend maps `Tail` to
  `-n` and rejects `Since` and `Timestamps` with `ErrUnsupportedCapability`.
- Add `WithTestLogOnFailure`, which retains the latest 64 KiB of container logs
  in a ring buffer and emits them at `t.Cleanup` only when the test failed.
  `WithTestLogger` and `WithTestLogOnFailure` both normalize CR/CRLF and escape
  terminal control characters.
- Add `WithPruneLabel` to limit `Prune` and `PruneReuseGroup` to containers
  carrying a label, and `WithPruneDryRun` to report candidates without deleting
  them.
- Add `FileFromContent` and `FileFromHost` smart constructors for `File`;
  `FileFromContent` normalizes a nil content slice, so an empty in-memory file
  is no longer mistaken for an unset source. Add `BindMount`, `VolumeMount`,
  and `TmpfsMount` smart constructors for `Mount`.
- Add `WithReadOnlyRootFS` (`--read-only`), `WithInit` (`--init`),
  `WithDNS(servers ...string)` (repeatable `--dns` with literal-IP validation),
  `WithStopSignal(signal string)` (`--stop-signal`, validated Linux signal
  names, numbers, and realtime spellings; Apple Container returns
  `ErrUnsupportedCapability`), and `WithReuseEnvFingerprint()` (opt-in SHA-256
  digest of sorted environment pairs in a reserved label; a mismatch returns
  `ErrReuseMismatch`, raw values never reach labels or argv, and the option
  requires `WithReuse`). The new options participate in the `WithReuse`
  compatibility fingerprint and flight key, and the new label is reserved
  against `WithLabels` (#392).
- Add `wait.ForFunc` for callback-based readiness probes and `wait.ForSQL` for
  `database/sql` probes that need no driver dependency. Add
  `ExecStrategy.WithResponseMatcher` / `WithOutputContains` (backed by the
  optional `wait.ExecOutputTarget`) and `HTTPStrategy.WithStatusCode` /
  `WithBody`. Add `HealthcheckStrategy.WithFailOnUnhealthy(false)` so an
  unhealthy Docker `HEALTHCHECK` can be retried until it recovers to healthy
  instead of ending the wait immediately; the default remains fail-on-unhealthy
  (#486).
- Add `wait.ForExit` for one-shot containers: exit code 0 succeeds, any other
  exit fails immediately, and the wait retries only while the container is
  running. `WithExitCode` and `WithExitCodeMatcher` change acceptance, and the
  optional `wait.ExitCodeTarget` interface with `wait.ExitStatus` reports state,
  reported flag, and code from one snapshot (#391).
- Add `ExecStrategy.WithUser`, `WithWorkDir`, and `WithEnv` for a readiness
  command's execution context; they need the optional
  `wait.ExecOptionsTarget` interface, environment values are registered for
  diagnostic redaction, and a target without the interface returns a
  `*wait.ConfigError` (#391).
- Add `wait.ForSQL` `WithQueryMatcher` for result validation after
  `WithQuery` and `WithAttemptTimeout` for a per-attempt deadline, plus
  `wait.ForHTTP` `WithAllowInsecureTLS` (test-only certificate verification
  bypass on a clone), `WithFollowRedirects` (`false` validates the redirect
  response itself), and `WithRequestTimeout`. A matcher without a query and a
  non-positive attempt timeout return `*wait.ConfigError` (#391).
- Add a Go-native watchdog reaper that re-executes the library executable with
  an internal marker instead of starting `/bin/sh`, reads the same stdin event
  stream, and reaps pending entries after EOF. It decodes inspect output with
  `internal/strictjson` and the existing Apple/Docker inspect models, so no
  `sed` or `awk` is involved. The native loop is the reaper on every supported
  platform.

### Removed

- **Breaking:** remove `wait.DiagnosticProvider` and
  `wait.DiagnosticSecretProvider`; custom strategies register diagnostic
  values through `wait.DiagnosticContext` (`DiagnosticValues() []string`),
  and `wait.DiagnosticValues` no longer falls back to `DiagnosticSecrets()`.
  Remove the deprecated `ErrEnvFileUnsupported` sentinel, which was never
  returned (#475).
- Remove the `/bin/sh` watchdog reaper implementation and the
  `CONTAINERGO_REAPER_NATIVE` feature flag; the Go-native loop is now the
  default on Unix and remains the only implementation on Windows. A host that
  cannot self-execute (`-buildmode=c-shared`, `c-archive`, setuid/setgid Unix
  binaries, or build information that does not name this module) has no
  reaper: registration is a no-op and abnormal-exit cleanup relies on explicit
  `Terminate`, `Cleanup`, and `Prune` instead of a shell fallback. A
  `-buildmode=plugin` or `shared` host may report the host executable's build
  information, so the build-mode check cannot reliably detect it; the module
  check keeps a host that did not link this package from being re-executed,
  and those build modes remain unsupported (#381).

### Fixed

- `WithRunTimeout` now also bounds the work `Run` performs after creating the
  container: image verification, `WithFiles` copies, readiness waits (the
  failure log tail gets a short bounded grace once the budget is spent), and
  post-ready hooks. Reuse leaders apply the same run budget to post-create
  verification, network checks, and file copies (#531).
- Retry background environment-file cleanup after a directory has been renamed
  to its tombstone: each attempt now re-reads the pending state's path instead
  of checking the stale pre-rename path, so a failed attempt no longer gives up
  silently and leaves the secret environment file behind (#484).
- Bound each `wait.ForExit` exit-status observation so a single hung inspect
  cannot consume the whole startup budget. Each attempt gets at most five
  seconds, shrinks to half of the remaining startup budget when that is
  shorter, and a timed-out attempt is retried until the startup or caller
  context ends (#535).
- `/proc/net/tcp` loopback detection now honors the container kernel's byte
  order. Local daemons use the host Go architecture and remote Docker daemons
  use the cached `Server.Arch` from `docker version`, so a loopback-only
  listener on big-endian Linux (s390x/ppc64/mips/mips64) is no longer
  misclassified as an externally reachable listener (#538).
- Recover `WithReuse` generations left in the created state: a created
  container whose ownership and image identity match is recreated when inspect
  reports a start failure (a non-zero exit code or Docker `State.Error`) or
  its creation time is older than the 30-second grace period, instead of
  waiting for the attach timeout on every call. `Prune` and `PruneReuseGroup`
  now also remove created managed containers, and Docker's list filter includes
  `status=created`, so abandoned starts can be cleaned up (#452).
- `wait.ForLog` no longer aborts the whole wait when a log line exceeds
  1 MiB. A longer line is matched against its retained first and last 512 KiB
  windows, its middle is skipped, and the wait keeps reading later lines, so a
  large JSON or base64 log line cannot hide a readiness marker that follows
  (#486).
- `wait.ForHTTP` bounds the time spent draining a rejected response body for
  connection reuse (250ms). A stalling or streaming 503/redirect body is
  canceled so the next poll starts on schedule instead of consuming the
  request or startup timeout; small trickling bodies still reuse the
  connection (#533).
- `wait.ForExec` now validates command arguments, user, working directory,
  and environment options in `Validate` and `WaitUntilReady`, returning a
  `*ConfigError` before a container is created. Exec argument, user, workdir,
  and environment grammar moved to `internal/domain` and is shared with the
  root `WithExec*`/`WithCmd` options so both paths reject the same values
  (#534).
- Fix Docker `WithReuse` + `WithPlatform` reuse checks on Docker 29's containerd
  image store: compare platform-pinned image identities by their index root
  digest instead of unrelated local image IDs, and report the full
  os/architecture/variant platform (including the default arm64 `v8` variant)
  from `ImageManifestDescriptor.platform` in `InspectInfo.Platform` (#447).
- Build for Solaris, illumos, and AIX (`aix/ppc64`). Environment-file and reaper
  locks use the shared name-lock `flock` helpers, with a non-blocking `fcntl`
  record-lock fallback on AIX; reaper process handling matches the Unix targets
  `internal/cli` supports and falls back to killing only the direct child on
  other targets, including AIX; and tests use `unix.Mkfifo` where
  `syscall.Mkfifo` is unavailable. AIX is build-only: its `fcntl` locks are
  process-scoped, so in-process exclusion is not guaranteed, and CI
  cross-builds and vets `solaris/amd64`, `illumos/amd64`, and `aix/ppc64`
  without running their tests (#472).
- Bound watchdog reaper respawns when a child exits shortly after startup: a
  child that dies before establishing itself counts as a spawn failure and
  keeps the existing retry limit, one-time log, and escalating backoff across
  monitor- and registration-triggered respawns (#469).
- Preserve `Created` ownership when a `WithReuse` creating caller is canceled:
  a waiter can claim creation only after the leader leaves before the flight
  finishes, and a generation abandoned by its leader or left without a receiver
  is discarded so the next `Run` creates a fresh one and reports `Created` (#451).
- `WithTestLogOnFailure` rejects a typed-nil `testing.TB` with
  `ErrInvalidOption` instead of panicking in `Cleanup` (#458).
- Include the caller's pull policy and mutable-tag opt-in in the `WithReuse`
  shared flight key so concurrent callers with different image resolution
  policies do not share one leader's result (#453).
- Keep streaming diagnostic redaction (`RedactTail` and `RedactReader`) from
  discarding trailing output after structural secret lines when more than 1 MiB
  follows, redact values that begin on the line after their key, and pass a
  structural line with its following context through one bounded redaction pass
  instead of discarding trailing lines (#456).
- Reject overlapping `WithFiles` `ContainerPath` destinations (exact duplicates
  or cleaned directory-prefix relationships such as `/config` and
  `/config/config.json`) at option evaluation so concurrent copies cannot leave
  completion-order-dependent container contents (#420). Independent,
  non-overlapping destinations still copy in parallel.
- Report a verified reuse platform mismatch as a mismatch instead of an
  unverifiable platform, treat an explicitly reported zero CPU or shm limit as
  reported rather than missing, and stop treating malformed image inspect JSON as
  proof that the image is present locally.
- Bound name lock files to a fixed set of hash buckets. Creating containers with
  new names no longer leaves one `.lock` inode per name behind, so a test suite
  that generates random names stops leaking lock files.
- Reject carriage returns, NUL bytes, and invalid UTF-8 in working directories,
  entrypoints, and command arguments with a `*ValidationError` before backend work,
  and fail wait probes immediately instead of retrying an invalid argument.
- Preserve `float64` and `float32` validation values through redaction so a
  rejected `WithCPUs` value remains inspectable on `ValidationError.Value`.
- Drop a watchdog reaper entry before writing its removal event so a failed pipe
  write cannot replay a container that was already deleted (#332).
- Project reaper inspect output by JSON object depth and string boundaries, so
  compact one-line output and nested `Id` fields cannot hide or misattribute the
  delete target (#332).
- Preserve non-CLI configuration and ambiguous-object vetoes at any wrapper depth
  when classifying CLI absence errors.
- Retry inspection-query deadlines while the enclosing verification or reuse
  budget remains live, and isolate shared query work across different budgets.
- Honor configured long Docker metadata query budgets without a separate fixed
  30-second leader cap.
- Honor short inspection-query timeouts inside a longer Run or caller deadline,
  while payload transfers, logs, lifecycle changes, deletion, and verification
  retries retain the caller's overall operation budget.
- Preserve successful prune and container deletions when cancellation arrives just
  after the backend command completes.
- Retain best-effort implicit Client target discovery without an explicitly
  configured query timeout; configured budget expiry and caller cancellation
  still fail construction.
- Return a `*wait.ConfigError` from every wait validation path, including
  startup/poll options and HTTP/header checks.
- Report Apple `checkConfig` failures and a negative `WithImagePresenceCache`
  TTL as `*ValidationError` instead of bare errors. Apple value validation
  matches both `ErrInvalidConfig` and `ErrInvalidOption`; Apple capability
  errors keep their sentinel and match `ErrInvalidOption` but not
  `ErrInvalidConfig`, unlike Docker's bare capability sentinels.
- Make `CleanupError` safe to render and classify when no cleanup cause is
  recorded.
- Extract CLI targets with one implementation and parse Apple
  `ContainerizationError` envelopes with one depth-bounded parser.
- Accept benchmark documents that cover both Docker and Apple, and keep a
  legitimate zero-nanosecond minimum in `Summarize`.
- Concurrent `WithReuse` callers that request the same `/dev/shm` size in
  different spellings (for example `64M` and `67108864`) now join one shared
  flight instead of racing separate creates.
- Image references that carry both a tag and a digest (for example
  `redis:7@sha256:...`) keep both parts during normalization instead of reading
  the digest as a tag. References naming the same digest are compatible even
  when one omits a redundant tag.
- Align the `copy_open_unix.go` build constraints with `copy_open_posix.go` so
  every host that builds the POSIX copy helpers also defines `openCopyFile`.
  DragonFly BSD and illumos now build.
- Reuse a running dynamic inspect snapshot for Docker `--network=host` and
  port-less containers. Host networking reports no container IP or host
  binding, so the 1-second cache previously never hit and every `Host`,
  `Endpoint`, `MappedPort`, or `ContainerIP` read spawned another `inspect`
  subprocess.
- Apply `WithBinary`, `WithPullBinary`, and `WithPruneBinary` to a
  per-operation copy of a caller-supplied `*ExecRunner` instead of rewriting
  it, removing a data race between concurrent operations that share one runner.
  Only `*ExecRunner` is copied: a custom `Runner` that implements `SetBinary`,
  including a type embedding `ExecRunner`, is still rewritten in place and must
  not be shared between concurrent operations.
- End a `ForLog` wait at the next lifecycle probe when that probe reports a
  permanent error, such as an externally removed container, instead of keeping
  a follow stream that never closes until the startup timeout.
- `WithAttachOutput` and `FollowLogsTo` reject nil and typed-nil writers with a
  `*ValidationError` before any stream starts; `LogsTo` and `ExecTo` reject nil
  and typed-nil writers the same way.
- Fix attach teardown reporting: `Stop` and a terminating `Kill` mark the attach
  stream for cancellation before the backend command returns; teardown outcomes
  are tracked per stream so overlapping commands share one outcome, a teardown
  only cancels the stream it marked, and a replacement stream keeps its own
  failure; a held `AttachedDone` closes only after the teardown outcome
  resolves; and a replacement stream that cannot take the output gate reports
  `ErrOutputDelivery`.
- A `classifyingStream` no longer caches forever when `TerminalError` observes a
  nil status: the error from `Read` is kept, the status stream can settle later,
  and reads are mutex-guarded. `Container.Image` reads its image under the
  handle lock, including the `Shared()` copy, and deep-copies
  `engineInfo.networkAliasMap` (#389).
- `Stop` and `Restart` saturate duration addition before creating the operation
  context, so `math.MaxInt64`-scale timeouts no longer wrap negative and fail as
  `context.DeadlineExceeded` (#389).
- The native reaper propagates one deadline context through the semaphore wait,
  workers, name-lock wait, pending-retry sleep, and inspect/delete commands
  (#389).
- `WithTestLogger` rejects a typed-nil `testing.TB`; `WithExecTimeout(-1)`
  returns a `*ValidationError` naming `WithExecTimeout`; and Docker target
  errors name the option actually set (`WithDockerHost`, `WithDockerContext`,
  or `WithDockerConfig`) (#389).
- `WithReuse` creation-side and cancellation failures are discarded through
  `cleanupReuseCreate`, which honors `CONTAINERGO_KEEP` and wraps failures as
  `*CleanupError` so `errors.Is(err, ErrCleanupFailed)` and `errors.As` work;
  creation-side copy and inspect failures no longer use the state-less rollback
  path (#389, #454).
- `wait.ForAll` always derives a cancelable wait context, cancels and joins the
  lifecycle monitor before returning on success or failure, cancels in-flight
  child strategies when the lifecycle probe fails, and bounds initial and
  periodic lifecycle probes. Typed-nil wait strategy pointers return a
  `*wait.ConfigError` from validation and diagnostics instead of panicking
  (#387).
- `wait.ForSQL` calls `rows.Next()` before checking `rows.Err()` and closes rows
  so deferred driver errors surface (#387).
- The exec-based container-side port probe discards `cat /proc/net/tcp*` stderr,
  parses `local_address`, and treats loopback-only listeners (`127/8`, `::1`,
  and IPv4-compatible addresses) as not externally ready unless the container
  uses host networking; wildcard and container-IP listeners remain ready (#387).
- `wait.ForLog` keeps an unterminated EOF tail as a committed partial line
  across reconnects, reconciles replayed lines without double counting,
  preserves the `lineCount >= len(lines)` ring-buffer invariant, normalizes a
  trailing CR on committed fragments so a match split across a mid-CRLF
  reconnect is not lost, classifies pre-probe termination, and carries
  transient state-probe causes into timeout diagnostics (#387, #421).
- `wait.ForHTTP` canonicalizes header keys, clones a caller-supplied
  `*tls.Config`, preserves an explicit `Host` header across same-origin
  redirects, and snapshots `CipherSuites`, `NextProtos`, `CurvePreferences`,
  `EncryptedClientHelloConfigList`, and the `Certificates` slice header after
  cloning (`WithTLSConfig`), so mutating those slices after building the
  strategy cannot break the wait handshake. Callbacks, certificate pools,
  nested certificate material, and other references remain shared and must be
  synchronized by the caller (#387, #422).
- Apple `WithReuse` platform checking normalizes architecture aliases and
  default variants (`aarch64`, `arm64/v8`, `armel`, `x86_64`, and others), so a
  platform spelled differently from inspect no longer returns
  `ErrReuseMismatch` (#388).
- Harden reference and parser edge cases: digest-only references no longer gain
  an implicit `:latest`, trailing `:` and `@` are rejected, registry hosts are
  compared case-insensitively, and `ParsePublishSpec` rejects empty or
  flag-shaped hosts, bracketed IPv4 addresses, zone IDs, and leading `+` ports.
  Docker network aliases resolve after the network-mode fallback and are
  deduplicated, port output is sorted deterministically, `HostPort` is bounded,
  negative `ShmSize` is ignored, `strictjson` image and context inspect uses
  array decoding and case-insensitive required-field lookup with
  null-intermediate rejection, and the `inspectDockerNetwork` query timeout is
  honored (#388).
- Stop the Docker name-conflict substring fallback, require the exact pull
  target for Apple image-not-found classification, isolate Apple branch stderr
  before classification, and reject unescaped or trailing garbage in Apple
  envelopes (#388).
- Published, exposed, and TCP wait port parsing now share one decimal parser;
  signed spellings such as `+1` and other out-of-range or non-decimal numbers
  return a validation error everywhere, while in-range strings with leading
  zeroes still work (#427).
- `internal/domain.IsRegistry` matches `localhost` case-insensitively, so
  `LocalHost/redis:7` normalizes as a registry reference and is compatible with
  `localhost/redis:7` during reuse checks (#425).
- `WithExecStdin` records a non-EOF source `Read` error observed while the feed
  is live even when the same call's write to the child's closed stdin pipe
  fails, so a truncated source remains matchable with `errors.Is`; EOF and
  post-teardown errors stay unclassified (#423).
- `WithRunTimeout` now starts before Docker `checkConfig`, so context and
  network preflight queries inherit the run budget; caller deadlines and
  per-query timeouts still take the earlier bound (#419).
- `WithReuse` snapshots `WithFiles` `Content` before joining the shared create
  flight, so a canceled leader can reuse or mutate its buffer while waiters
  still stage the original bytes (#416).
- `Stop` failures are wrapped through the not-found classifier so a missing
  container returns `ErrContainerNotFound` on Docker and Apple; Docker 29's
  `cannot kill container: <id>: No such container: <id>` wording is recognized
  for `Kill` when both target IDs match the argv target (#449).
- Docker 29's `image inspect` response saying the image was found but does not
  provide the specified platform is classified as image absence for a matching
  target/platform, enabling `PullMissing` pulls and `PullNever`
  `ErrImageNotFound`; Docker platform aliases and numeric variants are
  normalized (#448).
- The reaper no longer requires the Unix name lock for Docker name entries;
  only Apple delete entries attach a lock path. A pending retry releases the
  name-lock bucket while sleeping and reacquires it before each inspect or
  delete while keeping generation rechecks (#470).
- A caller whose context is canceled while a shared flight completes now
  observes its own context error instead of the flight's success value.
- Package `Prune` resolves its target under the same overall deadline used for
  listing and deletion and treats implicit discovery failures as best-effort
  based on the selected target's provenance, including an unavailable
  `docker context` command with an ambient context; explicit target failures
  and caller cancellation remain terminal. Docker target discovery preserves
  last-entry semantics for duplicate environment entries and distinguishes an
  empty `DOCKER_CONTEXT=` assignment from a bare removal marker; package `Prune`
  discovery does not change the runner's child environment, `Pull` keeps its
  ambient target, and `Client` keeps its frozen target (#304).
- `wait.ForLog` no longer reports readiness from a provisional match on an
  unterminated trailing log line while a reconnect is still replaying the
  confirmed history. The provisional occurrences are only accepted after the
  tail is confirmed, grows into a matching line, or is discarded (#532).
- `Validate` and `WaitUntilReady` now reject `nil` matcher callbacks for
  `ForExec.WithExitCodeMatcher`, `ForExec.WithResponseMatcher`,
  `ForHTTP.WithStatusCodeMatcher`, `ForHTTP.WithResponseMatcher`, and
  `ForSQL.WithQueryMatcher` with a `*ConfigError` instead of silently
  reverting to default acceptance (#536).
- `WithLabels` validates label keys in sorted order so the first reported
  invalid entry is deterministic. `wait.ForHTTP.WithHeaders` rejects a single
  map containing differently-cased spellings of the same header with a
  `*ConfigError` instead of choosing the value by Go map iteration order;
  successive header calls keep deterministic last-call-wins behavior (#537).

### Changed

- Docker `Prune` now also removes unused managed user-defined networks after
  its container pass. Network candidates must be older than the default
  10-minute minimum prune age, have no attached endpoint or remaining
  container reference (including created containers), and match
  `WithPruneOlderThan`, `WithPruneLabel`, and `WithPruneDryRun`; containers
  already selected for removal do not block network candidates so dry-run IDs
  match a real prune. Removed network IDs are returned with container IDs, and
  a per-network inspect, container-reference, or remove failure skips only that
  network while its error is joined with the removed IDs and later candidates
  are still checked; the network reaper retries `network rm` in later
  backoff passes while
  attached endpoints are being torn down (#479).
- **Breaking:** unify working-directory option names on `WorkDir`.
  `WithWorkingDir` is now `WithWorkDir`, matching `WithExecWorkDir`,
  `wait.ExecStrategy.WithWorkDir`, and `wait.ExecOptions.WorkDir` (#475).
- `wait.Validate` now rejects `wait.ForLog` patterns that require a newline,
  including regular expressions whose every match needs one, because log lines
  are matched individually after their terminators are removed. Newlines that
  are optional or limited to some alternation branches remain valid (#461).
- Share the `<UserCacheDir>/containergo` base validation and creation between
  copy staging and the cross-process name lock. The name lock now rejects a
  symlinked cache base, a substituted `containergo` directory, and a group- or
  world-writable non-sticky ancestor that copy staging already refused. Both
  paths also verify the cache base's immediate parent before creating a missing
  base, so copy staging no longer creates it below an unsafe parent and the
  name lock no longer creates a missing parent chain. The default lock
  directory uses the same private-directory validation and mode repair as the
  cache root. An explicit `CONTAINERGO_LOCK_DIR` remains a separate path.
- `Exec`, `ExecTo`, and the `Logs` family now return errors across the
  redaction boundary, which narrows `errors.As`. `*CLIError`,
  `*ValidationError`, `*ExecTerminationError`, and `*exec.Error` resolve to
  redacted clones rather than the original values, and other raw causes such as
  `*json.SyntaxError` from target verification are no longer reachable through
  `errors.As`. `errors.Is` classification is unchanged. A writer error behind
  `ErrOutputDelivery` stays reachable through `errors.As`, as documented, from
  `ExecTo`, `LogsTo`, `FollowLogsTo`, and `AttachedError`.
- Docker metadata and image-presence caches evict the earliest-expiring entry at
  capacity instead of an arbitrary one, so a just-stored hot answer survives.
- Reuse requires matching creation fingerprints and reuse groups, including when
  fingerprinted options are omitted. Recreate existing reuse containers before
  attaching with this version; environment values retain their attach semantics.
- **Breaking:** Ordinary prune uses non-force deletion so candidates restarted
  after inspection are retained. A verified restart is skipped without an error;
  other deletion failures are still returned. Reuse-group prune remains forceful.
- Prune results exclude candidates already removed by another actor, including
  Docker force-delete no-ops with empty successful output.
- Classify redacted CLI errors using their original command and target identities.
  Wait, prune, and terminate now recognize confirmed container absence, and
  returned diagnostics stay redacted.
- `Run` and `Exec` no longer return `ErrEnvFileUnsupported` on Windows for a
  non-empty environment map; the deprecated error has been removed. Secret
  environment files are protected by a current-logon-only DACL.

- Publish backend behaviour through an engine capability contract instead of
  asserting `dockerEngine` or comparing backend names in the shared lifecycle,
  reuse, pull, prune, diagnostics, and wait layers. Target scope, image
  identity, and network compatibility are now engine-declared policy; the
  identity error messages now name the backend through `eng.name()` instead of
  hard-coding Docker or Apple, so string-matched diagnostics can change; the
  duplicated CLI argv builders, pull/prune runner selection, and probe
  unavailability classification are shared.
- Separate the engine target scope into an `engineTarget` sub-interface returned
  by `engine.target()`. Docker implements it; Apple Container has no externally
  addressable target and returns nil, so shared code expresses the unsupported
  target by a type check instead of eleven no-op methods. The internal refactor
  leaves the public API unchanged.

- **Breaking:** `Container.ExitCode` and `Wait` no longer assume success when the backend omits
  an exit code. `ExitCode` also rejects containers that have not stopped. Callers
  relying on `0, nil` must handle these errors; snapshot users must check
  `ExitCodeReported` and `State` before interpreting `InspectInfo.ExitCode`.
- Apple CLI versions that omit `status.exitCode` report `ErrExitCodeUnavailable`;
  a stopped state alone does not establish whether the process succeeded.
- Bound image-presence caches to 256 image/store/platform entries, evicting
  the earliest-expiring entry when inserting at capacity.
- Build diagnostic value indexes once when first used and share them with
  streams. Streams retain their explicit-value protection when the source
  redactor is closed.
- Centralize ownership and generation verification in the pure
  `internal/domain.VerifyOwnership` policy so create verification,
  failed-create cleanup, reuse adoption and rollback, terminate, and prune
  share one rule set. A handle-identity check also rejects a generation label
  that matches the handle but is not a well-formed generation ID; handle
  generations are validated when created, so this only tightens corrupted
  inspect responses.
- Split backend configuration checks into a pure validation core and an
  imperative runtime probe. Option errors are decided without spawning a
  backend CLI process; normalization and daemon probes stay in the shell.
- Remove the never-set `imageIdentity.mutableAlias` field and validate creation
  and immutable container IDs through `internal/domain`.
- Split image lookups into a normal `imageIdentity` value and an
  `imageLookupResult` carrying one availability state and an optional reason.
  Image resolution, reuse, and post-create verification now branch on that
  result instead of the former `notLocal`/`notLocalReason`/`unreadable`/
  `mismatch` flag combinations; behavior and the public API are unchanged.
- **Breaking:** `wait.State` is now the same type as `container.State`. A type
  switch that lists both types, an `any`-keyed map that distinguishes them, and
  `%T`/`reflect` output now see one type; `wait.StateTarget` implementations and
  explicit conversions still compile.
- Reuse the verified post-create inspect for Apple image-identity checks and
  reuse compatibility instead of spawning duplicate serial `inspect`
  subprocesses during `Run` and `WithReuse`.
- Resolve lifecycle, copy, exec, and log operation targets from immutable
  handle state without taking the inspect lock, so they no longer wait behind
  an in-flight inspect.
- Back off `Container.Wait` lifecycle polling from 100 ms to a 1 s cap to
  bound the CLI subprocesses spawned while a long-running container exits.
- **Breaking:** `wait` strategy builders return a new strategy instead of
  rewriting the receiver, and `ForAll`/`ForAny` copy their child slice. Fluent
  chains are unchanged, but a discarded result no longer configures the
  strategy. Migrate `s.WithHeader("X-Tenant", tenant)` to
  `s = s.WithHeader("X-Tenant", tenant)` (the same applies to every builder,
  including `WithStartupTimeout` and `WithPollInterval`).
- **Breaking:** `wait.Validate` rejects a zero-child `ForAny`, and rejects
  `ForExit` and `ForFunc` with `WithExitCheck(false)` inside `ForAll` or
  `ForAny` at any nesting depth. These configurations now return a
  `*wait.ConfigError` instead of having an empty `ForAny` succeed immediately
  or an exit-waiting composite child fail at runtime after the composite
  lifecycle check requires the container to stay running.
- Extract the reuse state machine and compatibility decision into the pure
  `internal/domain.DecideReuse` and `DecideReuseCompat` functions. `reuse.go`
  gathers inspect, ownership, image-identity, network, and port facts first,
  then only executes the selected create, attach, wait, recreate, or failure
  step. The decision table is unit-tested without a container backend; reuse
  behavior and the public API are unchanged.
- Extract the address and port resolution behind `Host`, `MappedPort`, and
  `Endpoint` into the pure `internal/domain.ResolveEndpoint` function. The
  handle now performs only the identity-checked inspect, default-network
  check, and result handoff; the resolver decides direct-IP addressing, Docker
  host and none networking, published-over-exposed priority, and
  loopback/unspecified normalization. The resolution table is unit-tested
  without a container backend. The public API and resolution behavior are
  unchanged; the resolver's default host stays pinned to the handle's
  creation-time target, and `Endpoint` / `MappedPort` apply the handle's
  diagnostic redactor consistently to resolver failures.
- Split `engine_apple.go` and `engine_docker.go` by responsibility into
  `engine_*_args.go` (argv builders), `engine_*_parse.go` (inspect, image,
  list, and reuse-group JSON parsing), `engine_*_errors.go` (stderr
  classification), and `engine_*_runtime.go` (probe, version, copy-out, and
  target resolution), matching the existing `engine_*_target.go` and
  `engine_*_identity.go` split. This is an internal move with no public API
  change.
- The Windows watchdog reaper is no longer a no-op: `Run`, `WithReuse`, and
  cleanup register containers with the native loop, which reaps immutable
  Docker IDs after the parent pipe closes and reclaims a name-addressed Docker
  create through the immutable ID its inspect reports. The reaper child runs
  in its own hidden console process group, so a console Ctrl+C no longer kills
  it together with the parent. A build that cannot self-execute has no
  Windows reaper; use `Prune` for those leftovers and remote daemons.
- Move Docker's `dockerStderr*` constants into `engine_docker_errors.go`,
  `parseDockerNetworkInspect` into `engine_docker_parse.go`, and the endpoint
  parsing helpers into `engine_docker_runtime.go`, completing the
  responsibility split from #377. This is an internal move with no behavior
  or public API change.
- Assign the Windows watchdog reaper to a Job Object, so stopping a live
  reaper terminates the reaper and every process it started as one tree
  instead of only the direct child. The current native loop starts no backend
  command before EOF and the stop path runs while the parent is alive, so this
  is defense in depth for a loop that reports earlier rather than a fix for an
  observed orphan. The job is created without
  `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`: the only handle belongs to the parent,
  so enabling that limit would make the kernel kill the watchdog when the
  parent dies, exactly when it has to survive and reap. The hidden console and
  new process group are unchanged, and a job that cannot be created or
  assigned falls back to terminating the direct child as before (#380).
- **Breaking:** `Container.Kill` validates a non-empty signal against a positive
  number or an uppercase signal name, including realtime spellings
  (`SIGRTMIN+3`); flag-shaped, lowercase, control-character, and `0` values now
  return a `*ValidationError` before any backend call and never reach argv
  (#385).
- A `Client` created by `NewClient` or `NewClientContext` freezes `DOCKER_HOST`,
  `DOCKER_CONTEXT`, `DOCKER_CONFIG`, and `DOCKER_DEFAULT_PLATFORM` at
  construction, so later environment changes no longer retarget it.
  `WithDockerHost("")` and `WithClientDockerHost("")` clear `DOCKER_HOST`,
  resolve and validate the active Docker context endpoint, and pin that context
  instead of assuming a local socket (#388).
- Docker `stop` uses `-t` instead of the deprecated `--time` flag, matching
  `restartArgs`; Apple Container keeps `--time`. CLI error classification skips
  the stop timeout value after `-t`, `--timeout`, or `--time` (#450).


## [0.3.0] - 2026-10-26

This section describes only the tagged `v0.3.0` release. The root
module requires Go 1.26 or later; the nested `bench/` module requires
Go 1.26 or later. The previous release, `v0.2.0`, requires Go 1.27 or
later.

### Security

Users of `v0.2.0` should upgrade to `v0.3.0`. This release contains
secret-redaction, env-file, reaper, image-identity, and copy hardening
fixes that are not in `v0.2.0`: CLI and wait errors redact secrets and
control characters, env files no longer stage secrets in a shared
temporary location, the reaper no longer leaves inspect output on disk,
image identity is verified so a mutable tag cannot be swapped between
inspection and run, and container copy operations fail closed on unsafe
file types and host APIs. No GitHub Security Advisory has been published
for these fixes; the entries below list the changes.

### Added

- Add `WithShmSize`, `WithPrivileged`, `WithCapAdd` / `WithCapDrop`,
  `WithUlimit`, `WithExtraHost`, and `WithHostname` run options. Values are
  validated while options are evaluated, emitted as Docker's `--shm-size`,
  `--privileged`, `--cap-add` / `--cap-drop`, `--ulimit`, `--add-host`, and
  `--hostname` flags, and included in the `WithReuse` compatibility
  identity. Reuse only requires requested capabilities to be present in the
  inspected configuration, so an empty capability request accepts any
  inspected set. Apple Container accepts the shm, capability, and ulimit flags
  and rejects `WithPrivileged`, `WithExtraHost`, and `WithHostname` with
  `ErrUnsupportedCapability`.
- Add in-memory copy sources. `File.Content` and `File.Mode` extend
  `WithFiles`, and `CopyContentToContainer` copies bytes into a running
  handle. Content uses the existing per-user private staging tree at `0600`
  by default, never appears in argv, errors, or diagnostics, and is removed
  with the staging directory. `HostPath` and `Content` are mutually exclusive,
  and non-permission mode bits are rejected (#263).
- Add `WithNetworkAliases` to expose Docker's network-scoped DNS aliases
  (`--network-alias`). Aliases require an explicitly selected user-defined
  network, participate in reuse compatibility, and fail before any backend
  call when combined with the default bridge, `host`, `none`, or `nat`;
  Apple Container returns `ErrUnsupportedCapability` (#261).
- Add `InspectInfo.ContainerID()` for the backend's immutable container ID
  (Docker's 64-character hexadecimal ID). `InspectInfo.ID()` keeps returning
  the logical container name and `Name()` returns the backend-reported name,
  so existing callers are unaffected; name-addressed backends such as Apple
  Container return an empty `ContainerID()` (#239).
- Add `NewClientContext` and `WithPullPlatform`, `WithPullTimeout`,
  `WithPullDockerHost`, and `WithPullDockerContext`. `Client.Pull` now accepts
  `PullOption` values, `Client.Prune` and `Client.PruneReuseGroup` accept
  `PruneOption` values, and Client option validation returns typed
  `ErrInvalidOption` errors (#243).
- Add `WithPruneOlderThan` so `Prune` and `PruneReuseGroup` can restrict
  deletion to containers the backend reports as created before a cutoff.
  Document the missing Windows watchdog reaper and the recommended
  `TestMain` `Prune` sweep for Windows and remote daemons (#267).
- Validate Apple Container's platform, name, network, port, and memory
  capabilities before image resolution; reject unsupported `PullNever` with
  `ErrPullNeverUnsupported` and document `PullMissing`/`PullAlways` fallbacks.
- Document Apple Container CLI source/help and inspect fixtures for 1.2.2
  and 1.3.0, plus Docker 29.x CLI behavior. The live Apple matrix is
  explicitly opt-in, reports an unavailable or mismatched API-server version
  as a skip, and uses ownership-checked cleanup.
- Resolve Apple Container's `CONTAINER_DEFAULT_PLATFORM` into the effective
  platform across image inspection, pull flights, pulls, and runs; apply the
  same capability checks to public `Pull`.
- Bare Apple `linux/armel` selectors default to `v6`, matching
  `linux/armel/v6`; bare `arm`/`armhf` remain `v7`.
- Add bounded and streaming CLI output paths: `LogsOptions.MaxBytes`,
  `WithExecMaxBytes`, `ExecTo`, `LogsTo`, `OutputStats`, and the
  `ErrOutputTruncated` / `Truncated` observability contract. The CLI
  runner now exposes direct `RunTo` writers, and wait exec probes discard
  output instead of buffering it.
- Document the compatibility policy: legacy full-output calls remain
  available, while callers handling untrusted output should opt into a
  positive limit or streaming sink. The new `LogsOptions.MaxBytes` field
  intentionally requires keyed struct literals.
- Add bounded `Exec` timeouts, partial-output retention, and typed
  unsupported-termination errors for canceled or timed-out calls (#116).
- Resolve inspected image digests or Docker image IDs before create, retain
  the identity on the handle, compare reuse by that identity, verify
  Apple-created image identity before returning, and remove newly-created
  containers when post-create validation fails.
  Expose `WithAllowMutableImageTag` plus identity-related errors for
  explicit fallback and fail-closed policies; handle foreign Docker
  RepoDigests with the inspected local ID, require Apple pinned references
  to be locally addressable, and keep operational addressability errors
  distinct from successful identity-unavailable results. Treat Apple
  `name@digest` and `name:tag@digest` references as pinned, validate
  selected platform variants while retaining the root index digest, and
  accept verified unprefixed Docker image IDs in canonical `sha256:`
  form.
- Add `LogsOptions` and `LogsWithOptions` for requesting a snapshot
  window with `Tail` and `Since`. Docker supports both options. Apple
  Container maps `Tail` to `-n` and rejects `Since` with
  `ErrUnsupportedCapability` because its CLI has no `--since` option.
- Add `wait.ForHTTP` header, basic-auth, TLS, TLS-config, and custom
  HTTP-client setters.
- Add `wait.ForHealthcheck()` for Docker's `HEALTHCHECK` status, with
  `wait.HealthTarget` as the optional target extension; the Apple backend
  rejects the strategy before creating a container. Add
  `wait.HTTPStrategy.WithResponseMatcher` for up to 64KiB of response-body
  matching after the status matcher accepts (#260).
- Export `wait.AllStrategy` and `wait.AnyStrategy` and add
  `WithStartupTimeout` to bound a composite wait.
- Expose the root `CLIError` alias and add `ErrContainerNotFound` and
  `ErrGenerationReplaced`.
- Document the repository evidence for Apple Container CLI 1.2.2 and 1.3.0
  and a Docker 29.x-shaped inspect fixture with a local 29.7.2 run; centralize
  stderr matchers on each engine with source comments; add live CLI
  compatibility integration tests; add an Apple inspect fixture for 1.3.0.
- Add `ErrEnvFileUnsupported` for Windows operations that would need a
  per-user secret env file.

- Preserve output-delivery errors alongside CLI terminal errors, retain
  bounded partial readers on backend failures, and make the large-output
  integration check deadline-bounded with explicit stderr/wait coverage.
  `CLIError` diagnostics now retain the trailing 64 KiB of stderr; full
  `Run` output remains unchanged.

### Changed

- **Breaking:** align public signatures before v1.0. Redaction methods on
  `ConfigError`, `ValidationError`, `ExecTerminationError`, `CleanupError`,
  `wait.ConfigError`, `CLIError`, and `SystemNotRunningError` are now
  unexported, so neither godoc nor API tooling exposes
  `internal/cli.Redactor`; `errors.As` still returns redacted clones.
  `TerminateContainer` now takes a `context.Context` first; `Cleanup` and
  `StrictCleanup` retain the previous 30-second default by passing a
  `terminateTimeout`-bounded context. `Container.Kill` takes one
  `signal string` instead of a variadic argument; the empty string keeps the
  SIGKILL default. Calls using `Kill(ctx)` must now pass `""`, and multiple
  signals no longer compile. An explicit empty signal now selects SIGKILL
  instead of returning a validation error. Remove the
  `wait.DiagnosticSecrets` and `wait.SecretValues` aliases in favor of
  `wait.DiagnosticValues`. Package-level `Prune` intentionally has no Docker
  target options; use a `Client` configured with `WithClientDockerHost` or
  `WithClientDockerContext` and call `Client.Prune`. `Pull` keeps its
  pull-specific target options (`WithPullDockerHost`,
  `WithPullDockerContext`) (#265).
- `WithCPUs` now takes a `float64` and Docker receives the value through
  `strconv.FormatFloat(..., 'f', -1, 64)`, so fractional quotas such as
  `0.5` are supported. Non-positive and non-finite values are rejected.
  Apple Container requires a whole number and rejects a fractional value
  with `ErrUnsupportedCapability`; integer values remain accepted.
- `Client.Pull`, `Client.Prune`, and `Client.PruneReuseGroup` are variadic.
  Existing calls remain source-compatible, but method values and interface
  implementations that use the old fixed signatures must be updated. Docker
  target options on `Pull` now imply the Docker backend, and a Client prunes
  through a runner pinned to the Client target (#243).
- Raise the root module Go floor from 1.23.0 to 1.26.0 so
  `golang.org/x/sys` v0.49.0 can be used. CI older-Go legs now run
  1.26.0 instead of 1.23.0. The nested `bench/` module matches the
  same floor.
- Apply `WithFiles` and `WithPullPolicy(PullAlways)` for every
  `WithReuse` caller, including attach callers (#94). Pull failures and
  post-pull image mismatches are returned without replacing a running
  shared container; creation-only options remain intentionally ignored
  on attach.

- Synchronize the English and Japanese README/design documents with the
  current pull policies, `Logs`/`FollowLogs` split, operation-specific
  timeouts, reaper limits, backend selection, and CI matrix. Separate the
  released `v0.2.0` API from current-development APIs, remove nonexistent
  logger API references, and mark implementation phases as historical.
- Add a non-backend documentation test that extracts and compiles the
  actual standalone Go examples in both language versions of the README and
  design documents. The test compares all paired fenced blocks after removing
  comments and quotes the local `replace` path in its temporary module.
- Document verified Apple Container (1.2.x–1.3.x) and Docker (29.x;
  copy-out requires 29.7.0+) CLI versions; centralize stderr matchers on
  each engine with source comments; add live CLI compatibility integration
  tests; add Apple inspect fixture for 1.3.0.
- Add `ConfigError` / `ErrInvalidConfig` for backend-incompatible options,
  `ErrEndpointUnreachable` for unusable inspected bindings, and
  `ErrNetworkMismatch` / `ErrNoReachableHost` for runtime network failures.
- `StrictCleanup`, which reports a container-teardown failure as a test
  failure instead of logging it. `Cleanup` still logs, so an unrelated
  backend problem does not turn an unrelated test red.
- `internal/integrationtest`, the shared backend preflight for the tagged
  suites: a required CI run fails when the backend is unavailable or when
  `CONTAINERGO_BACKEND` names the other backend, a `CONTAINERGO_BACKEND`
  typo always fails, and a cross-process helper enforces its deadline while
  blocked and returns the child's partial output on timeout.
- `internal/releasecheck`, the release invariants as a test: the README
  install lines, the `SECURITY.md` support matrix, and the newest dated
  `CHANGELOG` release must name the same version.
- A `release-check` workflow and a `make release-check` target that run the
  full gate — build, vet, test, `go mod verify`, a `go mod tidy` check, and
  the separate `bench` module. `make release-check` and the pull-request
  run are the pre-tag gate. The tag-push run is a post-push safety net: the
  tag already exists, and a failing run means a maintainer must delete it
  and retag.

- Reject invalid UTF-8 and Unicode control/line-separator characters in env
  values, and invalid Unicode whitespace/control characters in keys. This is
  an intentional compatibility tightening; printable Unicode, spaces, and
  `=` remain valid values.
- Store Unix env files under a marked, current-user-owned cache root instead
  of `TMPDIR`; make stale cleanup marker/mode/owner/child aware, protect
  live calls with locks, and return plus retry cleanup failures.
- Canonicalize Unix cache paths once, repair only provable staging/root-marker
  crash states, use transactional tombstones for partial removal, and retain
  cleanup ownership across late close/release errors. A successful reuse
  create now returns its handle with a joined cleanup error instead of
  orphaning the container.
- Validate wait strategies and declared ports before image pulls, classify
  terminal log-stream errors, retry transient state probes, preserve exposed-port
  declaration order, and bound replay de-duplication state.
- Clarify streaming log behavior: startup failures are returned by
  `FollowLogs`, terminal CLI failures are delivered by `Read`, and the
  direct CLI child is the process this package always reaps.
- Give each CLI invocation one lifecycle owner for Start/Wait/termination.
  Unix makes a best-effort process-group `SIGKILL` while the direct child
  is owned; Windows retains a process handle and terminates that direct
  child only. Descendants are not reaped.
- Serialize stream endpoint ownership and stop process-tree signaling
  after the direct child is reaped, so delayed cancellation cannot target a
  reused PID or process-group ID.
- Reject Docker host, none, internal, and isolated networks before
  published endpoint creation; leave omitted `WithNetwork` to the
  daemon default and resolve Docker's `default` mode from actual
  `NetworkSettings.Networks` and the daemon's authoritative platform
  default; user-defined `bridge`/`nat` names no longer impersonate an
  omitted default. Refresh dynamic inspect data through the immutable
  Docker UID for endpoint, Host, lifecycle, and reuse operations.
- Canonicalize IPv6 bindings and preserve address family in endpoint
  resolution, including fail-closed remote-daemon loopback handling.
- Accept full lowercase Docker UIDs in the reaper while retaining strict
  logical-name validation.
- Share Apple/Docker `runArgs` common flags via `config.commonRunArgs` and
  call `allLabels()` once.
- Consolidate image and reuse single-flight state in the generic
  `flightGroup[T]` helper in `flight.go`.
- Deduplicate reuse/cleanup helpers (including `inspectNamed`, prune loops,
  and Docker line splitting), hoist `memoryRE`, and document `Host` vs
  `Endpoint` when publish host-IPs differ.
- Clarify `WithPublishedPort` and `ErrPortNotExposed` documentation for
  Docker auto-publishing and missing host bindings.
- Route `cp` through engine `copyToArgs`/`copyFromArgs`; include the CLI
  binary name in `CLIError` and neutralize `internal/cli` package docs.
- Public input validation now consistently returns `ErrInvalidOption` and
  a typed `*ValidationError`. `Run` validates the image before applying
  options, `WithFiles` preflights and resolves host paths, Docker validates
  its complete volume-name grammar, and negative `Stop` timeouts are
  rejected before a backend call. POSIX container copy paths are normalized
  independently of the host OS.
- `ValidationError` uses field-specific metadata and does not retain
  potentially sensitive environment or label values; its rendered message
  is derived from `Err`. The redundant `OptionError` and
  `InvalidOptionError` aliases were removed; use `ValidationError`.
- Make `CopyFileFromContainer` fail closed on Apple Container, whose CLI
  has no type-preserving/no-follow copy-out mode, and on Windows Go
  1.23 through 1.25, whose `os.OpenFile` silently ignores the required
  Windows file flags. On supported hosts, Docker retains the host-side
  regular-file and no-follow checks; unsupported host open APIs also
  fail closed.
- Reject backslashes in container paths so Windows Docker path
  normalization cannot reinterpret a literal path component.
- Require Docker client and server 29.7.0 or newer for safe
  `CopyFileFromContainer`; older or unverifiable versions fail closed before
  temporary-directory creation or `docker cp`.

### Fixed

- Populate the Docker inspect name so `InspectInfo.Name()` returns the
  container name and `Prune`/`PruneReuseGroup` unregister the name-based
  reaper record after deleting a container (#239).
- Include Docker `status=dead` in `Prune` daemon-side listing so stopped
  containers the daemon can no longer reap are deleted alongside
  `exited` ones (#113).
- Classify `Exec` cancellation and timeout independently of local exit
  status, including exit code `1` used by Windows `Process.Kill` (#116).
- Remove anonymous Docker volumes from every managed deletion path while
  preserving named volumes (#81).
- Cleanup failures are no longer discarded. A failed-create, reuse
  inspect/copy rollback, or public `Cleanup` that could not remove the
  container now joins the cleanup failure onto the operation error, so
  `errors.Is` still matches the operation error and `errors.As` reaches the
  new exported `CleanupError` to learn that a container was left behind. An
  already-absent container and a name conflict remain idempotent successes,
  and a successful inspect that lists no container is treated as proof of
  absence rather than reported as a leak (#86).
- The Docker integration CI job can no longer report success with zero tests
  run: a missing backend, a misconfigured backend, or a `-run` pattern that
  selects nothing all fail the job (#106).

## [0.2.0] - 2026-09-02

This section describes only the tagged `v0.2.0` release. The
`0.3.0` APIs above are not available from that tag. The release
module requires Go 1.27 or later.

First tagged release. Covers the Apple Container backend (v0.1 development)
plus the v0.2 backend and lifecycle work.

### Added

- Apple Container backend: `Run`, functional options, lifecycle (`Stop`,
  `Terminate`), connection endpoints (`Host`, `MappedPort`, `Endpoint`),
  `Exec`, `Logs`, `FollowLogs`, and file copy.
- `wait` package: log, port, HTTP, exec, and composite strategies.
  Connection/HTTP strategies check stopped state while polling, while
  `ForExec` checks stopped state when its wait deadline expires; a failed
  non-reuse wait rolls back and includes a bounded log tail when available.
- Cleanup: `Cleanup` / `TerminateContainer`, session labels, `Prune`, and a
  best-effort watchdog reaper for orphaned containers (not available on
  Windows). Reaper registration and per-entry delete failures are not
  returned by `Run`.
- Docker backend via CLI wrapper with OS-default selection on Linux and
  Windows; `CONTAINERGO_BACKEND` overrides on any OS.
- Automatic loopback port publishing on Docker for declared exposed ports.
- Image pull aggregation across concurrent `Run` calls; `Pull`, `PullAlways`,
  `PullNever`, and `PullMissing` policies.
- `WithReuse` get-or-create for named containers shared across tests and
  processes, with `WithReuseGroup` and `PruneReuseGroup`.
- Deferred first `inspect` until `Endpoint` or `State` is needed.
- CI: `workflow_dispatch`, `go test -race`, and Docker integration tests on
  `ubuntu-latest`.

### Changed

- English is the primary documentation language (`README.md`, `docs/design.md`).
