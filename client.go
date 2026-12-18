package container

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

// Client is a container client configured with pinned backend and target settings.
// Unlike process-global environment reads, a Client's operations (Run, Pull,
// Prune, PruneReuseGroup) consistently target the configured daemon and backend,
// even if process-level environment variables (such as DOCKER_HOST) change later.
type Client struct {
	queryTimeout time.Duration
	eng          engine
	runner       cli.Runner
	// dockerMeta is the Docker metadata cache shared by every operation and
	// handle this Client creates. It is keyed by the resolved target, so it
	// never answers for another daemon.
	dockerMeta *dockerMetadataCache
}

// ClientOption configures a Client.
type ClientOption func(*clientConfig) error

type clientConfig struct {
	queryTimeout    time.Duration
	backend         string
	binary          string
	dockerHost      *string
	dockerContext   *string
	dockerConfigDir *string
	platform        *string
	runner          cli.Runner
}

// diagnosticValues lists the Client target values that must be redacted from
// construction errors. It mirrors config.diagnosticValues for the subset of
// settings a Client can freeze.
func (c *clientConfig) diagnosticValues() []string {
	values := make([]string, 0, 3)
	for _, value := range []*string{c.dockerHost, c.dockerContext, c.dockerConfigDir} {
		if value != nil {
			values = append(values, *value)
		}
	}
	return uniqueStrings(values)
}

// targetDiagnosticValues adds the target an engine resolved from the
// environment to the option values, mirroring config.diagnosticValues for
// Client.Run. A nil target contributes nothing beyond the options.
// Environment values did not pass option validation, so skip any value the
// bounded streaming window cannot redact.
func (c *clientConfig) targetDiagnosticValues(target engineTarget, runner cli.Runner) []string {
	values := c.diagnosticValues()
	if target == nil {
		return uniqueStrings(values)
	}
	for _, value := range []string{target.targetHost(), target.targetContext(), target.targetConfigDir()} {
		if value != "" {
			values = append(values, value)
		}
	}
	// A caller-supplied runner can set the target in its own environment,
	// which the engine does not see until resolveTarget runs. Register those
	// values too: a failed resolution quotes them before a resolved engine
	// exists.
	//
	// This deliberately differs from engineTarget.runnerDiagnosticValues, which
	// the prune redactor uses: a Client construction error may quote the literal
	// "default" context before resolution, so keep it here, while prune drops
	// that common word to avoid redacting unrelated diagnostics.
	for _, key := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG"} {
		if value, ok := runnerEnvLookup(runner, key); ok && value != "" {
			values = append(values, value)
		}
	}
	return uniqueStrings(values)
}

// daemonTargetOption names the option that set a Docker target override so a
// validation error points at the option the caller must change.
func (c *clientConfig) daemonTargetOption() string {
	switch {
	case c.dockerContext != nil:
		return "WithClientDockerContext"
	case c.dockerConfigDir != nil:
		return "WithClientDockerConfig"
	case c.platform != nil:
		return "WithClientPlatform"
	default:
		return "WithClientDockerHost"
	}
}

// WithClientBackend sets the backend engine: "apple" or "docker".
func WithClientBackend(backend string) ClientOption {
	return func(c *clientConfig) error {
		if err := validateBackendEnv(backend); err != nil {
			return newValidationError("WithClientBackend", nil, err)
		}
		c.backend = backend
		return nil
	}
}

// WithClientBinary sets the CLI executable path for the backend.
func WithClientBinary(binary string) ClientOption {
	return func(c *clientConfig) error {
		binary = strings.TrimSpace(binary)
		if binary == "" {
			return validationErrorf("WithClientBinary", binary, "binary must not be empty")
		}
		if strings.ContainsRune(binary, 0) || strings.ContainsAny(binary, "\r\n") {
			return validationErrorf("WithClientBinary", binary, "invalid binary path %q", binary)
		}
		c.binary = binary
		return nil
	}
}

// WithClientDockerHost sets the target DOCKER_HOST for Docker.
func WithClientDockerHost(host string) ClientOption {
	return func(c *clientConfig) error {
		if err := validateDockerTargetValue("WithClientDockerHost", host); err != nil {
			return err
		}
		c.dockerHost = &host
		return nil
	}
}

// WithClientDockerContext sets the target DOCKER_CONTEXT for Docker.
func WithClientDockerContext(context string) ClientOption {
	return func(c *clientConfig) error {
		if err := validateDockerContextValue("WithClientDockerContext", context); err != nil {
			return err
		}
		c.dockerContext = &context
		return nil
	}
}

// WithClientDockerConfig sets the DOCKER_CONFIG directory for Docker.
func WithClientDockerConfig(dir string) ClientOption {
	return func(c *clientConfig) error {
		if err := validateDockerTargetValue("WithClientDockerConfig", dir); err != nil {
			return err
		}
		c.dockerConfigDir = &dir
		return nil
	}
}

// WithClientPlatform sets the target platform for Docker (DOCKER_DEFAULT_PLATFORM).
func WithClientPlatform(platform string) ClientOption {
	return func(c *clientConfig) error {
		if err := validateDockerTargetValue("WithClientPlatform", platform); err != nil {
			return err
		}
		c.platform = &platform
		return nil
	}
}

// WithClientQueryTimeout sets the default timeout for backend queries and control
// operations during construction, Run, Prune, and on containers it creates.
// Short inspection queries always respect this limit. Payload transfers, logs,
// lifecycle changes, and verification retries preserve an existing caller deadline
// and use this value only when the caller has none. Pull fetches use WithPullTimeout;
// Cleanup and StrictCleanup retain their separate 30-second total teardown budget.
// Client target discovery is best-effort without an explicit query timeout.
// WithQueryTimeout and WithPruneQueryTimeout override it for individual operations.
func WithClientQueryTimeout(d time.Duration) ClientOption {
	return func(c *clientConfig) error {
		if d <= 0 {
			return validationErrorf("WithClientQueryTimeout", d, "timeout must be positive")
		}
		c.queryTimeout = d
		return nil
	}
}

// WithClientRunner injects a custom Runner.
func WithClientRunner(runner Runner) ClientOption {
	return func(c *clientConfig) error {
		if runnerIsNil(runner) {
			return validationErrorf("WithClientRunner", nil, "runner must not be nil")
		}
		c.runner = runner
		return nil
	}
}

// NewClient creates a new Client configured with the supplied options.
// Any unspecified settings default to the process environment at the time
// NewClient is called, and are frozen onto the returned Client instance.
func NewClient(opts ...ClientOption) (*Client, error) {
	return newClient(context.Background(), "NewClient", opts...)
}

// NewClientContext creates a Client like NewClient while bounding backend
// target resolution (Docker context and CLI inspection) with ctx. The context
// applies only to construction; the returned Client's operations use the
// context passed to each operation.
func NewClientContext(ctx context.Context, opts ...ClientOption) (*Client, error) {
	return newClient(ctx, "NewClientContext", opts...)
}

func newClient(ctx context.Context, name string, opts ...ClientOption) (*Client, error) {
	cfg := &clientConfig{}
	for i, opt := range opts {
		if opt == nil {
			return nil, validationErrorf(name, i, "option %d is nil", i)
		}
		if err := opt(cfg); err != nil {
			return nil, err
		}
	}

	backend := cfg.backend
	if backend == "" {
		if cfg.dockerHost != nil || cfg.dockerContext != nil || cfg.dockerConfigDir != nil || cfg.platform != nil {
			backend = "docker"
		} else {
			backend = os.Getenv(backendEnv)
		}
	}
	eng, err := detectEngineFor(runtime.GOOS, backend)
	if err != nil {
		return nil, safePublicError(err)
	}

	dockerOptionsSet := cfg.dockerHost != nil || cfg.dockerContext != nil || cfg.dockerConfigDir != nil || cfg.platform != nil
	if dockerOptionsSet && eng.target() == nil {
		return nil, validationErrorf(cfg.daemonTargetOption(), nil, "Docker target options require Docker backend")
	}
	eng = configuredTarget(eng, engineTargetOverride{
		host:      cfg.dockerHost,
		context:   cfg.dockerContext,
		configDir: cfg.dockerConfigDir,
		platform:  cfg.platform,
	})
	eng = frozenTarget(eng)

	binary := cfg.binary
	if binary == "" {
		binary = eng.binary()
	}

	runner := cfg.runner
	if runner == nil {
		runner = &cli.ExecRunner{Binary: binary, Env: targetPinnedEnv(eng)}
	} else if er, ok := runner.(*cli.ExecRunner); ok {
		cloned := &cli.ExecRunner{
			Binary: er.Binary,
			Env:    append([]string(nil), er.Env...),
		}
		if cloned.Binary == "" {
			cloned.Binary = binary
		}
		runner = pinRunnerTargetEnv(eng.target(), cloned)
	}

	queryCtx := ctx
	queryCancel := func() {}
	if cfg.queryTimeout > 0 {
		queryCtx, queryCancel = context.WithTimeout(ctx, cfg.queryTimeout)
	}
	resolved, err := resolvedTarget(queryCtx, eng, runner)
	queryErr := queryCtx.Err()
	queryCancel()
	if err != nil {
		// Caller cancellation and explicitly configured query budgets are
		// terminal; implicit target discovery remains best-effort by default.
		if ctx.Err() != nil || cfg.queryTimeout > 0 && queryErr != nil {
			return nil, safePublicError(err, cfg.targetDiagnosticValues(eng.target(), runner)...)
		}
		if target := eng.target(); target != nil && (target.targetContext() != "" || target.targetHost() != "") {
			return nil, safePublicError(err, cfg.targetDiagnosticValues(target, runner)...)
		}
		var configErr *ConfigError
		if errors.As(err, &configErr) {
			return nil, safePublicError(err, cfg.targetDiagnosticValues(eng.target(), runner)...)
		}
	} else {
		eng = resolved
		runner = pinRunnerTargetEnv(resolved.target(), runner)
	}

	return &Client{
		queryTimeout: cfg.queryTimeout,
		eng:          eng,
		runner:       runner,
		dockerMeta:   newDockerMetadataCache(dockerMetadataTTL),
	}, nil
}

// Run creates and starts a container using this Client's target configuration.
func (c *Client) Run(ctx context.Context, image string, opts ...Option) (*Container, error) {
	clientOpts := []Option{
		withEngine(c.eng),
		withRunner(cloneRunner(c.runner)),
		withClientPinned(),
		withClientDockerMeta(c.dockerMeta),
	}
	if c.queryTimeout > 0 {
		clientOpts = append(clientOpts, WithQueryTimeout(c.queryTimeout))
	}
	allOpts := append(append([]Option{}, clientOpts...), opts...)
	return Run(ctx, image, allOpts...)
}

// cloneRunner copies an *cli.ExecRunner so per-Run options such as WithBinary
// cannot mutate the runner pinned on the Client.
func cloneRunner(r cli.Runner) cli.Runner {
	er, ok := r.(*cli.ExecRunner)
	if !ok {
		return r
	}
	cloned := *er
	cloned.Env = append([]string(nil), er.Env...)
	return &cloned
}

// Pull fetches an image into this Client's target store. PullOption values
// such as WithPullPlatform and WithPullTimeout apply to this pull. Docker
// target options are rejected because the Client pins its target.
func (c *Client) Pull(ctx context.Context, image string, opts ...PullOption) error {
	if err := validateImageReference(image); err != nil {
		return err
	}
	cfg, err := parsePullOptions("Client.Pull", opts)
	if err != nil {
		return err
	}
	if cfg.dockerHost != nil || cfg.dockerContext != nil {
		return validationErrorf(cfg.daemonTargetOption(), nil, "cannot override Docker target options on Client.Pull")
	}
	opCfg := cfg.operationConfig(c.operationRunner(cfg.runner, cfg.binary), c.eng)
	if err := pullWithConfig(ctx, opCfg, image); err != nil {
		return opCfg.publicError(err)
	}
	return nil
}

// Prune removes stopped and created containers managed by this library on
// this Client's target. On Docker it also removes managed user-defined
// networks with no attached endpoints or remaining container references,
// preserving recently created networks. PruneOption values such as
// WithPruneTimeout, WithPruneOlderThan, WithPruneLabel, and WithPruneDryRun
// apply to containers and, where applicable, to the network sweep. The
// returned slice contains the container and network IDs removed, or the IDs a
// dry run would remove. A per-network inspect, reference, or remove failure
// skips only that network and its error is returned joined with the removed
// IDs while remaining candidates are still checked.
func (c *Client) Prune(ctx context.Context, opts ...PruneOption) ([]string, error) {
	cfg, err := c.parsePrune("Client.Prune", opts)
	if err != nil {
		return nil, safePublicError(err)
	}
	return pruneWithConfig(ctx, pinRunnerTargetEnv(c.eng.target(), c.operationRunner(cfg.runner, cfg.binary)), c.eng, cfg)
}

// PruneReuseGroup force-removes every container tagged with the given reuse group
// on this Client's target. PruneOption values such as WithPruneTimeout,
// WithPruneOlderThan, WithPruneLabel, and WithPruneDryRun apply to this prune.
func (c *Client) PruneReuseGroup(ctx context.Context, group string, opts ...PruneOption) ([]string, error) {
	if err := validateReuseGroupFor("PruneReuseGroup", group); err != nil {
		return nil, err
	}
	cfg, err := c.parsePrune("Client.PruneReuseGroup", opts)
	if err != nil {
		return nil, safePublicError(err)
	}
	return pruneReuseGroupWithConfig(ctx, pinRunnerTargetEnv(c.eng.target(), c.operationRunner(cfg.runner, cfg.binary)), c.eng, group, cfg)
}

// operationRunner selects the runner for one Client operation. A runner
// supplied through the operation options wins; otherwise the Client's pinned
// runner is cloned so a binary option cannot mutate it. cloneRunner only
// copies *cli.ExecRunner, so a custom pinned runner that implements SetBinary
// is mutated by an operation-level binary option; pass a per-call runner
// instead when isolation is required.
func (c *Client) operationRunner(runner Runner, binary string) Runner {
	if runner == nil && binary == "" {
		return c.runner
	}
	base := runner
	if base == nil {
		base = cloneRunner(c.runner)
	}
	return effectiveRunner(base, binary, c.eng)
}

// Backend returns the backend engine name ("docker" or "apple").
func (c *Client) Backend() string {
	if c.eng != nil {
		return c.eng.name()
	}
	return ""
}

// DefaultHost returns the client-facing default host for this Client's target.
func (c *Client) DefaultHost() string {
	if c.eng != nil {
		return c.eng.defaultHost()
	}
	return "127.0.0.1"
}

// IsRemote reports whether this Client targets a remote daemon.
func (c *Client) IsRemote() bool {
	if c.eng != nil {
		return c.eng.isRemote()
	}
	return false
}

func (c *Client) parsePrune(name string, opts []PruneOption) (pruneConfig, error) {
	cfg, err := parsePruneOptions(name, opts)
	if err != nil {
		return cfg, err
	}
	if cfg.queryTimeout == 0 {
		cfg.queryTimeout = c.queryTimeout
	}
	return cfg, nil
}
