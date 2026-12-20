package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

const (
	// dockerMetadataTTL bounds how long a successful Docker metadata lookup
	// may be reused. The key includes the resolved target, so switching
	// hosts, contexts, or client configuration never reads another daemon's
	// answer; the TTL only bounds a change on the same endpoint.
	dockerMetadataTTL = 30 * time.Second
	// dockerMetadataLimit bounds the number of entries one Client can
	// retain. A Client pins one target, so in practice it needs a handful;
	// the limit keeps a caller that constructs engines directly from
	// growing the map without bound.
	dockerMetadataLimit = 64
	// dockerProcessMetadataTTL bounds how long package-level operations
	// reuse a Docker context or version answer without a Client cache. It is
	// short so an external `docker context use` or config edit becomes visible
	// quickly while repeated Runs and reuse attaches share one lookup.
	dockerProcessMetadataTTL = 5 * time.Second
)

// dockerMetadataEntry is one cached metadata answer. keep pins the runner
// whose identity contributed to the key so an opaque runner's address cannot
// be reused by another runner while its answer is still cached.
type dockerMetadataEntry struct {
	value string
	keep  any
}

// dockerMetadataCache collapses concurrent Docker metadata lookups with the
// same key and briefly reuses their successful results. It caches the daemon
// default network, the Docker context endpoint, and the copy-out version
// capability. A Client owns one cache and carries it to the handles it
// creates; package-level operations share the shorter-lived process cache,
// whose keys include the effective environment and runner identity so
// unrelated targets never observe each other's answers.
//
// The bounded TTL map is the shared ttlCache; this type adds only the flight
// group that collapses a concurrent miss onto one CLI invocation.
//
// Only successful lookups are stored. A failed or canceled lookup removes
// nothing because nothing was stored, and the next caller retries. A joined
// caller's context still bounds its wait; the leader's context bounds the CLI
// invocation itself.
type dockerMetadataCache struct {
	*ttlCache[string, dockerMetadataEntry]
	flights flightGroup[string]
}

func newDockerMetadataCache(ttl time.Duration) *dockerMetadataCache {
	return &dockerMetadataCache{
		ttlCache: newTTLCache[string, dockerMetadataEntry](ttl, dockerMetadataLimit),
	}
}

// dockerProcessMetadata is the short-TTL process-level cache used by
// package-level operations that carry no Client cache. Its keys include the
// effective Docker environment, the runner identity, and the binary, so
// unrelated targets never observe each other's answers.
var dockerProcessMetadata = newDockerMetadataCache(dockerProcessMetadataTTL)

// dockerMetadataFor selects the cache an operation should use. A Client's
// cache stays isolated to that Client; package-level operations share the
// process cache. An opaque runner without a fingerprintable identity bypasses
// the process cache because its target cannot be keyed safely.
func dockerMetadataFor(cache *dockerMetadataCache, runner cli.Runner) *dockerMetadataCache {
	if cache != nil {
		return cache
	}
	if dockerRunnerKey(runner) == "" {
		return nil
	}
	return dockerProcessMetadata
}

// lookup returns a cached successful value for key, or runs fn once for all
// concurrent callers with that key. A nil cache still runs fn directly.
func (c *dockerMetadataCache) lookup(ctx context.Context, key string, timeout time.Duration, fn func(context.Context) (string, error)) (string, error) {
	return c.lookupWithStore(ctx, key, timeout, nil, func(ctx context.Context) (string, bool, error) {
		value, err := fn(ctx)
		return value, err == nil, err
	})
}

// lookupWithStore is lookup for a value that can be usable to its caller
// without being safe to reuse. keep reports whether the value may be cached;
// a rejected value still reaches the caller so it can report its own error.
// Only successful, reusable lookups are stored.
func (c *dockerMetadataCache) lookupWithStore(ctx context.Context, key string, timeout time.Duration, pin any, fn func(context.Context) (value string, keep bool, err error)) (string, error) {
	if c == nil {
		value, _, err := fn(ctx)
		return value, err
	}
	if entry, ok := c.get(key); ok {
		return entry.value, nil
	}
	if timeout <= 0 {
		timeout = queryTimeout
	}
	flightKey := key + "\x00query=" + strconv.FormatInt(int64(timeout), 10)
	return c.flights.do(ctx, flightKey, func() (string, error) {
		// A leader may have populated the entry after this caller missed
		// the unlocked read but before it became the leader.
		if entry, ok := c.get(key); ok {
			return entry.value, nil
		}
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		value, keep, err := fn(lookupCtx)
		if err != nil {
			return "", err
		}
		if !keep {
			return value, nil
		}
		c.store(key, dockerMetadataEntry{value: value, keep: pin})
		return value, nil
	})
}

// dockerLeaderContextError marks a shared lookup that failed because the
// leading caller's context ended or its query budget expired. A still-live
// joiner retries for cancellation, or when its own budget is longer than the
// leader's, instead of inheriting another caller's outcome.
type dockerLeaderContextError struct {
	err      error
	budget   time.Duration
	retryAll bool
}

func (e *dockerLeaderContextError) Error() string { return e.err.Error() }
func (e *dockerLeaderContextError) Unwrap() error { return e.err }

// dockerContextBudget returns how long the context endpoint query may run for
// this caller: its own deadline when set, otherwise the library query timeout.
func dockerContextBudget(ctx context.Context) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		return time.Until(deadline)
	}
	return queryTimeout
}

// lookupContext resolves a Docker context endpoint through the metadata
// cache. Unlike lookupWithStore, the leading query keeps the caller's own
// deadline so a Run or query budget still bounds the context inspect. A
// caller whose context is still alive retries when a shared flight ended
// because the leader's context was canceled or its shorter budget expired.
func (c *dockerMetadataCache) lookupContext(ctx context.Context, key string, pin any, fn func(context.Context) (string, error)) (string, error) {
	if c == nil || key == "" {
		return fn(ctx)
	}
	if ctx.Err() != nil {
		// A caller that is already canceled still issues its query attempt so
		// the backend sees the caller's context, matching the uncached path.
		return fn(ctx)
	}
	for {
		if entry, ok := c.get(key); ok {
			return entry.value, nil
		}
		budget := dockerContextBudget(ctx)
		value, leader, err := c.flights.doWithLeader(ctx, key, func() (string, error) {
			if entry, ok := c.get(key); ok {
				return entry.value, nil
			}
			value, err := fn(ctx)
			if err != nil {
				switch {
				case ctx.Err() == context.Canceled || errors.Is(err, context.Canceled):
					return "", &dockerLeaderContextError{err: err, retryAll: true}
				case ctx.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded):
					return "", &dockerLeaderContextError{err: err, budget: budget}
				case ctx.Err() != nil:
					return "", &dockerLeaderContextError{err: err, retryAll: true}
				default:
					return "", err
				}
			}
			c.store(key, dockerMetadataEntry{value: value, keep: pin})
			return value, nil
		})
		if err == nil {
			return value, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var leaderErr *dockerLeaderContextError
		if errors.As(err, &leaderErr) {
			if !leader && (leaderErr.retryAll || budget > leaderErr.budget) {
				continue
			}
			return "", leaderErr.err
		}
		return "", err
	}
}

// delete removes a cached answer that a consumer found unusable, so the next
// caller retries the lookup instead of reusing the failure until the TTL.
func (c *dockerMetadataCache) delete(key string) {
	if c == nil {
		return
	}
	c.forget(key)
}

// dockerTargetKey identifies one Docker target: the backend, the resolved
// image-store identity, and the client settings the answer belongs to.
func dockerTargetKey(eng engine, runner cli.Runner) string {
	return eng.name() + "\x00" + eng.imageStoreID() + "\x00" + dockerRunnerKey(runner)
}

// dockerEnvValue returns the effective value of key for the child process
// described by runner: an entry in the runner's own environment overrides the
// process environment, and a bare removal marker unsets it.
func dockerEnvValue(runner cli.Runner, key string) string {
	if entry, ok := runnerEnvEntry(runner, key); ok {
		_, value, _ := strings.Cut(entry, "=")
		return value
	}
	return os.Getenv(key)
}

// dockerContextCacheKey identifies one context-inspect answer. The answer
// depends on the child environment (DOCKER_HOST, DOCKER_CONTEXT,
// DOCKER_CONFIG), the CLI executable, and the requested context name.
func dockerContextCacheKey(runner cli.Runner, contextName string) string {
	runnerKey := dockerRunnerKey(runner)
	if runnerKey == "" {
		return ""
	}
	return "docker-context\x00" +
		dockerEnvValue(runner, "DOCKER_HOST") + "\x00" +
		dockerEnvValue(runner, "DOCKER_CONTEXT") + "\x00" +
		dockerEnvValue(runner, "DOCKER_CONFIG") + "\x00" +
		dockerEnvValue(runner, "HOME") + "\x00" +
		dockerEnvValue(runner, "USERPROFILE") + "\x00" +
		runnerKey + "\x00" +
		contextName
}

// dockerDefaultNetworkKey identifies one daemon default-network answer. The
// effective query timeout changes how long a lookup may take, not what a
// successful answer means, so cache entries omit it; flights append the
// timeout separately to isolate callers with different budgets.
func dockerDefaultNetworkKey(eng engine, runner cli.Runner) string {
	return dockerTargetKey(eng, runner)
}

// dockerVersionJSONKey identifies the raw `docker version --format
// '{{json .}}'` answer shared by the default-network and copy-out probes, so
// one CLI invocation per target serves both.
func dockerVersionJSONKey(eng engine, runner cli.Runner) string {
	return "docker-version\x00" + dockerTargetKey(eng, runner)
}

// dockerVersionJSON runs one `docker version --format '{{json .}}'` query.
// The raw output is cached and parsed by both metadata users instead of each
// running its own version query.
func dockerVersionJSON(ctx context.Context, runner cli.Runner, timeouts opTimeouts) (string, error) {
	qTimeout := timeouts.query
	if qTimeout <= 0 {
		qTimeout = queryTimeout
	}
	qCtx, cancel := context.WithTimeout(ctx, qTimeout)
	defer cancel()
	stdout, _, err := runner.Run(qCtx, "version", "--format", "{{json .}}")
	if err != nil {
		if ctxErr := qCtx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			return "", errors.Join(err, ctxErr)
		}
		return "", err
	}
	if ctxErr := qCtx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	return string(stdout), nil
}

// dockerVersionJSONCached shares one raw version response through the
// optional Client cache. Only a response carrying the metadata both consumers
// need (a decodable server OS) is stored, so a successful but unusable query
// is not reused. A caller that rejects the response for another reason (for
// example an unsupported client version) deletes it so the next call retries
// instead of serving the failure until the TTL.
func dockerVersionJSONCached(ctx context.Context, cache *dockerMetadataCache, runner cli.Runner, eng engine, timeouts opTimeouts) (string, error) {
	fetch := func(ctx context.Context) (string, bool, error) {
		raw, err := dockerVersionJSON(ctx, runner, timeouts)
		if err != nil {
			return "", false, err
		}
		return raw, dockerVersionResponseUsable(raw), nil
	}
	cache = dockerMetadataFor(cache, runner)
	if cache == nil {
		raw, _, err := fetch(ctx)
		return raw, err
	}
	return cache.lookupWithStore(ctx, dockerVersionJSONKey(eng, runner), timeouts.query, runner, fetch)
}

// dockerVersionResponseUsable reports whether raw carries the metadata the
// shared consumers need: a decodable version response naming a server OS the
// library understands. Version policy is left to the copy-out check, which
// drops the entry when the reported versions are rejected.
func dockerVersionResponseUsable(raw string) bool {
	var output dockerVersionOutput
	if err := json.Unmarshal([]byte(raw), &output); err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(output.Server.Os)) {
	case "linux", "windows":
		return true
	default:
		return false
	}
}

// dockerVersionServerArch returns the daemon architecture reported by a
// docker version JSON response, when present.
func dockerVersionServerArch(raw string) (string, bool) {
	var output dockerVersionOutput
	if err := json.Unmarshal([]byte(raw), &output); err != nil {
		return "", false
	}
	arch := strings.TrimSpace(output.Server.Arch)
	if arch == "" {
		return "", false
	}
	return arch, true
}

// bigEndianArchitecture reports whether arch is a big-endian Linux kernel
// architecture and whether it is a known Go architecture name.
func bigEndianArchitecture(arch string) (bigEndian, known bool) {
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "s390x", "ppc64", "mips", "mips64":
		return true, true
	case "386", "amd64", "arm", "arm64", "loong64", "mipsle", "mips64le", "ppc64le", "riscv64":
		return false, true
	default:
		return false, false
	}
}

// dockerRunnerKey distinguishes CLI executables, their child environment and
// effective PATH, and opaque pointer runners. A custom runner owns its
// environment and has no binary to fingerprint, so its identity is its
// pointer; a non-pointer custom runner returns "" and bypasses process-level
// caching.
func dockerRunnerKey(runner cli.Runner) string {
	er, ok := runner.(*cli.ExecRunner)
	if ok {
		return "exec\x00" + er.Binary + "\x00" + er.Identity + "\x00" +
			dockerEnvValue(runner, "PATH") + "\x00" + strings.Join(er.Env, "\x00")
	}
	value := reflect.ValueOf(runner)
	if value.Kind() != reflect.Pointer {
		return ""
	}
	return fmt.Sprintf("%T\x00%x", runner, value.Pointer())
}

// dockerDefaultNetworkCached resolves the daemon default network from the
// shared version response. A nil cache uses the process metadata cache when
// the runner is fingerprintable.
func dockerDefaultNetworkCached(ctx context.Context, cache *dockerMetadataCache, runner cli.Runner, eng engine, timeouts opTimeouts) (string, error) {
	raw, err := dockerVersionJSONCached(ctx, cache, runner, eng, timeouts)
	if err != nil {
		return "", dockerDefaultNetworkQueryError(ctx, runner, eng, timeouts, err)
	}
	return dockerDefaultNetworkFromJSON(raw)
}

// dockerDefaultNetworkQueryError classifies a failed version query the way
// the default-network probe reports it.
func dockerDefaultNetworkQueryError(ctx context.Context, runner cli.Runner, eng engine, timeouts opTimeouts, err error) error {
	if contextErr := commandContextError(ctx, err); contextErr != nil {
		return fmt.Errorf("inspect Docker server platform: %w", contextErr)
	}
	classified := classifyErrorWithProbe(ctx, runner, err, eng, timeouts.probe)
	return fmt.Errorf("inspect Docker server platform: %w", classified)
}

// dockerDefaultNetworkFromJSON derives the daemon's default network from one
// version response. The client OS is not authoritative for a remote daemon,
// and the name "bridge" or "nat" alone does not prove that a user-defined
// network is the daemon default.
func dockerDefaultNetworkFromJSON(raw string) (string, error) {
	var output dockerVersionOutput
	if err := json.Unmarshal([]byte(raw), &output); err != nil {
		return "", fmt.Errorf("inspect Docker server platform: decode Docker version output: %w", err)
	}
	serverOS := strings.ToLower(strings.TrimSpace(output.Server.Os))
	switch serverOS {
	case "linux":
		return dockerNetworkBridge, nil
	case "windows":
		return dockerNetworkNAT, nil
	default:
		return "", fmt.Errorf("%w: unsupported Docker server OS %q", ErrNetworkMismatch, serverOS)
	}
}

// dockerDefaultNetworkForInfo derives the default network from the container
// inspect platform. Docker's default network is selected by the daemon OS,
// which matches a runnable container's platform OS (linux -> bridge, windows
// -> nat). It reports false when the inspected platform does not name a
// supported OS so the caller can fall back to the version probe.
func dockerDefaultNetworkForInfo(info *engineInfo) (string, bool) {
	osName := ""
	if info.platformMeta.valid && info.platformMeta.osSet {
		osName = info.platformMeta.os
	} else if first, _, _ := strings.Cut(info.platform, "/"); first != "" {
		osName = first
	}
	switch strings.ToLower(strings.TrimSpace(osName)) {
	case "linux":
		return dockerNetworkBridge, true
	case "windows":
		return dockerNetworkNAT, true
	default:
		return "", false
	}
}

// dockerCopyVersionError classifies a failed version query the way the
// copy-out capability check reports it.
func dockerCopyVersionError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: Docker version query timed out: %w", ErrCopyFileFromContainerUnsupported, err)
	}
	return fmt.Errorf("%w: cannot verify Docker client/server version: %w", ErrCopyFileFromContainerUnsupported, err)
}

// dockerCopyFileFromContainerVersionCached verifies Docker's copy-out
// client/server versions from the shared version response. Only a successful
// query is stored, so a failed probe never poisons the next caller. A nil
// cache uses the process metadata cache when the runner is fingerprintable.
func dockerCopyFileFromContainerVersionCached(ctx context.Context, cache *dockerMetadataCache, runner cli.Runner, eng engine, timeouts opTimeouts) error {
	cache = dockerMetadataFor(cache, runner)
	raw, err := dockerVersionJSONCached(ctx, cache, runner, eng, timeouts)
	if err != nil {
		return dockerCopyVersionError(ctx, err)

	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkDockerCopyVersion(raw); err != nil {
		// The daemon answer is cached for the default-network probe; do not
		// let a version policy rejection become sticky for copy-out callers.
		cache.delete(dockerVersionJSONKey(eng, runner))
		return err
	}
	return nil
}
