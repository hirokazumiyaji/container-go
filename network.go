package container

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/internal/domain"
)

const dockerNetworkReaperSubcommand = "network rm"

// NetworkOption configures Client.NewNetwork.
type NetworkOption func(*networkConfig) error

type networkConfig struct {
	labels map[string]string
}

func parseNetworkOptions(name string, opts []NetworkOption) (networkConfig, error) {
	cfg := networkConfig{labels: map[string]string{}}
	for i, opt := range opts {
		if opt == nil {
			return networkConfig{}, validationErrorf(name, i, "option %d is nil", i)
		}
		if err := opt(&cfg); err != nil {
			return networkConfig{}, err
		}
	}
	return cfg, nil
}

// WithNetworkLabels adds caller labels to a network created by
// Client.NewNetwork. The library's managed, session, and creation labels are
// always applied and their keys are reserved; passing one is rejected.
// Label values may carry secrets and are omitted from validation diagnostics.
func WithNetworkLabels(labels map[string]string) NetworkOption {
	return func(c *networkConfig) error {
		for _, key := range sortedKeys(labels) {
			value := labels[key]
			if len(key) > 128 || !labelKeyRE.MatchString(key) {
				return newValidationErrorWithField("WithNetworkLabels", "key", key, fmt.Errorf("invalid label key %q", key))
			}
			if domain.IsReservedLabel(key) {
				return newValidationErrorWithField("WithNetworkLabels", "key", key, fmt.Errorf("label key %q is reserved", key))
			}
			if len(key)+len(value)+1 > 4096 {
				return newValidationErrorWithField("WithNetworkLabels", "value", nil,
					fmt.Errorf("label %q: key=value exceeds 4096 bytes", key))
			}
			if strings.ContainsAny(value, "\x00") {
				return newValidationErrorWithField("WithNetworkLabels", "value", nil,
					fmt.Errorf("label %q: value must not contain NUL", key))
			}
		}
		for key, value := range labels {
			c.labels[key] = value
		}
		return nil
	}
}

// Network is a handle to a user-defined network created through
// Client.NewNetwork. Docker implements network creation and removal; Apple
// Container does not, so Client.NewNetwork returns ErrUnsupportedCapability
// there before invoking its CLI.
type Network struct {
	id           string
	name         string
	labels       map[string]string
	creation     string
	runner       cli.Runner
	eng          engine
	queryTimeout time.Duration
}

// Name returns the logical network name passed to Client.NewNetwork.
func (n *Network) Name() string { return n.name }

// ID returns Docker's immutable network ID. The ID is what Remove deletes,
// so a same-name replacement is not affected by a stale handle.
func (n *Network) ID() string { return n.id }

// Labels returns a copy of the labels applied when the network was created.
// It includes the library's managed, session, and creation labels plus any
// WithNetworkLabels values.
func (n *Network) Labels() map[string]string {
	if n.labels == nil {
		return nil
	}
	return maps.Clone(n.labels)
}

func (n *Network) effectiveQueryTimeout() time.Duration {
	if n.queryTimeout > 0 {
		return n.queryTimeout
	}
	return queryTimeout
}

func validateNewNetworkName(name string) error {
	if !networkNameRE.MatchString(name) {
		return newValidationErrorWithField("NewNetwork", "name", name,
			fmt.Errorf("invalid network name %q: must match %s", name, networkNameRE))
	}
	switch strings.ToLower(name) {
	case dockerNetworkDefault, dockerNetworkBridge, dockerNetworkHost, dockerNetworkNone, dockerNetworkNAT:
		return newValidationErrorWithField("NewNetwork", "name", name,
			fmt.Errorf("network name %q is reserved", name))
	}
	return nil
}

func unsupportedNetworks(eng engine, operation string) error {
	name := "backend"
	if eng != nil {
		name = eng.name()
	}
	return fmt.Errorf("%w: %s backend does not support %s", ErrUnsupportedCapability, name, operation)
}

func networkDiagnosticValues(eng engine, runner cli.Runner, labels map[string]string) []string {
	values := make([]string, 0, len(labels))
	for _, value := range labels {
		values = append(values, value)
	}
	if eng != nil {
		if target := eng.target(); target != nil {
			values = append(values, target.diagnosticTargetValues()...)
			runnerValues, _ := target.runnerDiagnosticValues(runner)
			values = append(values, runnerValues...)
		}
	}
	return uniqueStrings(values)
}

type networkReaperTargetInfo struct {
	binary     string
	subcommand string
	reaperKey  string
	env        []string
}

// networkReaperTarget resolves the reaper registration for a network. It uses
// a key distinct from the container reaper so the child runs `network rm`
// instead of `rm`.
func networkReaperTarget(eng engine, runner cli.Runner) (networkReaperTargetInfo, bool) {
	if keepContainers() || eng == nil {
		return networkReaperTargetInfo{}, false
	}
	er, ok := runner.(cli.ExternalRunner)
	if !ok || !er.External() {
		return networkReaperTargetInfo{}, false
	}
	binary := er.ExternalBinary()
	if binary == "" {
		binary = eng.binary()
	}
	var env []string
	if eenv, ok := runner.(interface{ ExternalEnv() []string }); ok {
		env = eenv.ExternalEnv()
	}
	if len(env) == 0 {
		env = targetPinnedEnv(eng)
	}
	reaperKey := binary + "\x00network"
	if targetID := eng.targetID(); targetID != "" {
		reaperKey = binary + "\x00" + targetID + "\x00network"
	}
	return networkReaperTargetInfo{
		binary:     binary,
		subcommand: dockerNetworkReaperSubcommand,
		reaperKey:  reaperKey,
		env:        env,
	}, true
}

func unregisterNetworkReaper(eng engine, runner cli.Runner, id, name, creation string) {
	target, ok := networkReaperTarget(eng, runner)
	if !ok {
		return
	}
	if id != "" {
		_ = unregisterWithGlobalReaperKey(target.reaperKey, id, "")
	}
	if name != "" {
		_ = unregisterWithGlobalReaperKey(target.reaperKey, name, creation)
	}
}

// NewNetwork creates a Docker user-defined network on this Client's target.
// The network carries the library's managed, session, and creation labels,
// which let Prune and the watchdog reaper reclaim it. The returned handle
// removes the exact immutable network ID Remove deletes, so a same-name
// replacement is left untouched.
//
// Apple Container has no network lifecycle capability in this library, so
// NewNetwork returns ErrUnsupportedCapability before invoking its CLI.
func (c *Client) NewNetwork(ctx context.Context, name string, opts ...NetworkOption) (*Network, error) {
	cfg, err := parseNetworkOptions("NewNetwork", opts)
	if err != nil {
		return nil, safePublicError(err)
	}
	if err := validateNewNetworkName(name); err != nil {
		return nil, safePublicError(err)
	}
	netEng, ok := c.eng.(engineNetworks)
	if !ok {
		return nil, safePublicError(unsupportedNetworks(c.eng, "network creation"))
	}

	creation := newCreationID()
	labels := domain.BuildLabels(domain.LabelConfig{
		Session:  sessionID(),
		Creation: creation,
		Custom:   cfg.labels,
	})
	runner := cloneRunner(c.runner)
	diagnostics := networkDiagnosticValues(c.eng, runner, labels)
	target, hasReaper := networkReaperTarget(c.eng, runner)
	if hasReaper {
		_ = preRegisterWithGlobalReaperTarget(target.reaperKey, target.binary, target.subcommand, nil, target.env, name, creation)
	}

	timeout := c.queryTimeout
	if timeout <= 0 {
		timeout = queryTimeout
	}
	opCtx, cancel := withDefaultTimeout(ctx, timeout)
	defer cancel()
	stdout, _, runErr := runner.Run(opCtx, netEng.networkCreateArgs(name, labels)...)
	if runErr != nil {
		var classified error
		if contextErr := commandContextError(opCtx, runErr); contextErr != nil {
			classified = contextErr
		} else {
			classified = classifyErrorForWithProbe(ctx, runner, runErr, c.eng, 0, "network create", name)
		}
		if cleanupErr := cleanupFailedNetworkCreate(ctx, netEng, runner, name, creation, target, hasReaper, timeout); cleanupErr != nil {
			classified = errors.Join(classified, &NetworkCleanupError{Network: name, Err: cleanupErr})
		}
		return nil, safePublicError(classified, diagnostics...)
	}

	id := netEng.parseNetworkID(stdout)
	if !domain.IsImmutableContainerID(id) {
		createErr := fmt.Errorf("docker network create %q returned no valid immutable network ID", name)
		if cleanupErr := cleanupFailedNetworkCreate(ctx, netEng, runner, name, creation, target, hasReaper, timeout); cleanupErr != nil {
			createErr = errors.Join(createErr, &NetworkCleanupError{Network: name, Err: cleanupErr})
		}
		return nil, safePublicError(createErr, diagnostics...)
	}

	if hasReaper {
		_ = registerWithGlobalReaperTarget(target.reaperKey, target.binary, target.subcommand, nil, target.env, id, "")
		_ = unregisterWithGlobalReaperKey(target.reaperKey, name, creation)
	}
	return &Network{
		id:           id,
		name:         name,
		labels:       labels,
		creation:     creation,
		runner:       runner,
		eng:          c.eng,
		queryTimeout: c.queryTimeout,
	}, nil
}

// cleanupFailedNetworkCreate removes a network this call may have created
// before its create result was known. It deletes only a network whose
// managed and creation labels match this call's generation.
func cleanupFailedNetworkCreate(ctx context.Context, netEng engineNetworks, runner cli.Runner, name, creation string, target networkReaperTargetInfo, hasReaper bool, timeout time.Duration) error {
	if keepContainers() {
		return nil
	}
	unregisterName := func() {
		if hasReaper {
			_ = unregisterWithGlobalReaperKey(target.reaperKey, name, creation)
		}
	}
	inspectCtx, inspectCancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer inspectCancel()
	stdout, _, err := runner.Run(inspectCtx, netEng.networkInspectArgs(name)...)
	if err != nil {
		if contextErr := commandContextError(inspectCtx, err); contextErr != nil {
			return fmt.Errorf("inspect: %w", contextErr)
		}
		if netEng.networkMissing(err) {
			unregisterName()
			return nil
		}
		return fmt.Errorf("inspect: %w", err)
	}
	info, err := netEng.parseNetworkInspect(stdout, name)
	if err != nil {
		return fmt.Errorf("inspect: %w", err)
	}
	expected := domain.OwnershipExpected{RequireManaged: true, Creation: creation}
	if failure := domain.VerifyOwnership(expected, domain.OwnershipObserved{Labels: info.labels}); failure != domain.OwnershipFailureNone {
		// The name now belongs to another generation or a foreign network.
		// Drop only this call's pending record and leave the object alone.
		unregisterName()
		return nil
	}
	if !domain.IsImmutableContainerID(info.id) {
		return errors.New("inspect returned no valid immutable network ID")
	}
	delCtx, delCancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer delCancel()
	if _, _, err := runner.Run(delCtx, netEng.networkRemoveArgs(info.id)...); err != nil {
		if contextErr := commandContextError(delCtx, err); contextErr != nil {
			return fmt.Errorf("remove: %w", contextErr)
		}
		if netEng.networkMissing(err) {
			unregisterName()
			if hasReaper {
				_ = unregisterWithGlobalReaperKey(target.reaperKey, info.id, "")
			}
			return nil
		}
		return fmt.Errorf("remove: %w", err)
	}
	unregisterName()
	if hasReaper {
		_ = unregisterWithGlobalReaperKey(target.reaperKey, info.id, "")
	}
	return nil
}

// Remove deletes the network on this handle's backend. It is idempotent: an
// already-absent network succeeds, mirroring Container.Terminate. A network
// with attached endpoints fails with an error matching ErrNetworkInUse.
func (n *Network) Remove(ctx context.Context) error {
	netEng, ok := n.eng.(engineNetworks)
	if !ok {
		return safePublicError(unsupportedNetworks(n.eng, "network removal"),
			networkDiagnosticValues(n.eng, n.runner, n.labels)...)
	}
	diagnostics := networkDiagnosticValues(n.eng, n.runner, n.labels)
	if !domain.IsImmutableContainerID(n.id) {
		return safePublicError(fmt.Errorf("remove network %q: %w", n.name, identityError("network handle has no valid immutable network ID")), diagnostics...)
	}
	opCtx, cancel := withDefaultTimeout(ctx, n.effectiveQueryTimeout())
	defer cancel()
	_, _, err := n.runner.Run(opCtx, netEng.networkRemoveArgs(n.id)...)
	if err != nil {
		if contextErr := commandContextError(opCtx, err); contextErr != nil {
			return safePublicError(contextErr, diagnostics...)
		}
		if netEng.networkMissing(err) {
			unregisterNetworkReaper(n.eng, n.runner, n.id, n.name, n.creation)
			return nil
		}
		classified := classifyErrorForWithProbe(ctx, n.runner, err, n.eng, 0, "network rm", n.id)
		if netEng.networkMissing(classified) {
			unregisterNetworkReaper(n.eng, n.runner, n.id, n.name, n.creation)
			return nil
		}
		if netEng.networkInUse(err) || netEng.networkInUse(classified) {
			return safePublicError(fmt.Errorf("%w: %w", ErrNetworkInUse, classified), diagnostics...)
		}
		return safePublicError(classified, diagnostics...)
	}
	unregisterNetworkReaper(n.eng, n.runner, n.id, n.name, n.creation)
	return nil
}
