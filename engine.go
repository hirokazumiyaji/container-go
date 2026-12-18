package container

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/internal/domain"
)

// imageIdentity is the backend's verified image content identity when one
// is available. reference is the exact argument that should be passed to
// run; digest and id record the identities behind that argument. pinned
// records verified content identity.
//
// The value carries only normal identity data. Whether the lookup was
// present, absent, not local, or a mismatch is reported separately by
// imageLookupResult, so callers cannot observe a flag combination the
// backend never produces.
//
// id is intentionally reserved for a verified backend local image ID
// (currently Docker's Id). A caller-supplied sha256:... value is not an
// ID merely because it has that shape: Apple does not use Docker's image
// ID ABI, and a bare digest has no repository provenance.
type imageIdentity struct {
	reference string
	// digest is the root/index identity used for the run reference. When
	// Apple selected a platform variant, variantDigest records the selected
	// manifest separately rather than replacing the root identity.
	digest string
	// rootDigest is kept separately from digest for callers that need to
	// distinguish a backend-selected manifest from the root index. Parsers
	// set both to the same value when no variant is selected.
	rootDigest string
	// repository is the backend-canonical repository identity. It preserves
	// a custom default registry reported by Apple without rewriting it to
	// Docker Hub during comparison.
	repository string
	id         string
	pinned     bool
	// platform and variantDigest describe an explicitly selected image
	// variant. digest/rootDigest remain the root/index descriptor used as
	// the content identity; the variant is validation metadata.
	platform      string
	variantDigest string
	// appleSynthetic marks a root descriptor synthesized by Apple around a
	// single manifest. That root is an implementation detail, not a
	// registry-addressable pull target; the resolver must try its local tag
	// only as an explicit mutable fallback.
	appleSynthetic bool
}

// imageAvailability classifies the outcome of an image lookup.
type imageAvailability uint8

const (
	// imageAbsent means the backend has no record for the reference.
	imageAbsent imageAvailability = iota
	// imageAvailable means the backend returned a record. Its identity may
	// still be unpinned when the backend reported no usable immutable value.
	imageAvailable
	// imageNotLocal means the backend holds the image but not the requested
	// platform variant at a locally addressable reference.
	imageNotLocal
	// imageMismatch means the backend returned an identity for a different
	// image than the one requested. It must never be downgraded to the
	// mutable-tag fallback.
	imageMismatch
	// imageUnreadable means image inspect returned output the parser could
	// not decode. It is not evidence that the image is absent, so identity
	// resolution keeps it unavailable instead of fetching; it is also not
	// evidence that the image is present, so imageExists rejects it.
	imageUnreadable
)

// imageLookupResult is the outcome of one image lookup: the normal identity
// value plus the availability state and, for a not-local result, an
// explanation of which proof was missing.
type imageLookupResult struct {
	identity     imageIdentity
	availability imageAvailability
	reason       string
}

// found reports whether the backend returned an image record. Unreadable
// output counts as found so it cannot trigger a fetch.
func (r imageLookupResult) found() bool {
	return r.availability != imageAbsent
}

// notLocalReason returns the backend's explanation for a not-local result, or
// the generic fallback when the parser did not provide one.
func (r imageLookupResult) notLocalReason() string {
	if r.reason != "" {
		return r.reason
	}
	return "the requested platform variant is not locally addressable"
}

// availableImage builds the result for an inspected record, including records
// whose identity is unusable (an unpinned imageIdentity).
func availableImage(identity imageIdentity) imageLookupResult {
	return imageLookupResult{identity: identity, availability: imageAvailable}
}

// absentImage builds the result for a reference the backend does not know.
func absentImage() imageLookupResult {
	return imageLookupResult{availability: imageAbsent}
}

// notLocalImage builds the result for a record that does not prove the
// requested platform variant is locally addressable.
func notLocalImage(identity imageIdentity, reason string) imageLookupResult {
	return imageLookupResult{identity: identity, availability: imageNotLocal, reason: reason}
}

// mismatchedImage builds the result for a record whose identity belongs to a
// different image than the requested one.
func mismatchedImage() imageLookupResult {
	return imageLookupResult{availability: imageMismatch}
}

// unreadableImage builds the result for inspect output the parser could not
// decode.
func unreadableImage() imageLookupResult {
	return imageLookupResult{availability: imageUnreadable}
}

// engineInfo is the backend-neutral view of one inspected container.
type engineInfo struct {
	state State
	// health is Docker's HEALTHCHECK status: "starting", "healthy", or
	// "unhealthy". It is empty when the image defines no HEALTHCHECK or
	// the backend does not report one.
	health string
	// healthFailingStreak is Docker's count of consecutive failed
	// health checks reported with health. It is zero when the backend did
	// not report one.
	healthFailingStreak int
	// observedAt is when the backend inspect that produced this info
	// completed. Health waits accept the snapshot only while it is within
	// the lifecycle probe interval; older data must be re-inspected.
	observedAt time.Time
	name       string
	labels     map[string]string
	// uid is the backend-assigned immutable identity (Docker's 64-hex
	// Id). Empty when the backend addresses containers by name only
	// (Apple Container), where operations remain name-based.
	uid string
	// image is the image reference the container was created from. It
	// includes a digest when the backend reports one.
	image string
	// imageID is Docker's immutable local image ID when reported.
	imageID string
	// imageDigest is the OCI root/index digest reported for the container
	// image.
	imageDigest string
	// imageVariantDigest is populated when the backend reports the selected
	// platform manifest separately from the root index.
	imageVariantDigest string
	// platform is the platform reported by inspect, normalized when
	// possible. platformMeta retains whether each component was actually
	// reported so an incomplete value cannot silently become a wildcard.
	platform     string
	platformMeta platformMetadata
	// ip is the container's address on its first network; empty when
	// the backend did not report one.
	ip string
	// networkMode is the backend's reported network mode. Docker uses
	// this to distinguish a real host binding from a request that the
	// daemon discarded (for example, -p with host networking).
	networkMode string
	// networkNames contains the actual attached network names reported by
	// Docker. It resolves the API's special "default" mode to the daemon's
	// concrete default network (bridge on Linux, nat on Windows).
	networkNames []string
	// networkAliases contains the network-scoped DNS aliases and DNS names
	// Docker reports for the container's configured network. Docker is the
	// only backend with network aliases.
	networkAliases []string
	// networkAliasMap carries the same aliases keyed by network name for
	// the public snapshot. The flat list above remains the creation-time
	// compatibility view for the configured network mode.
	networkAliasMap map[string][]string
	// defaultNetwork is the authoritative Docker daemon default identity
	// (bridge on Linux, nat on Windows). It is daemon metadata rather than
	// container identity, so it is not cached with the immutable fields.
	defaultNetwork string
	// bound lists host-side bindings of container ports, as reported
	// by the backend (Docker's randomly assigned ports land here).
	bound            []boundPort
	exitCode         int
	exitCodeReported bool
	// stateError is the backend-reported failure message for the container's
	// last start attempt (Docker's State.Error). Empty when none was reported.
	stateError string
	createdAt  time.Time
	startedAt  time.Time
	finishedAt time.Time
	// runOptions is the creation-time resource and security configuration
	// the backend reported. Reuse compares it with the requested options so
	// an existing container cannot silently differ from what the caller
	// asked for.
	runOptions engineRunOptions
}

// engineRunOptions is the backend-neutral subset of creation-time run options
// that inspect can report. cpusReported and shmSizeReported distinguish a
// backend that did not report a value from one that reported no limit. An
// empty capability, ulimit, or extra-host list is authoritative: both
// backends report the explicit lists they were created with.
type engineRunOptions struct {
	cpus            float64
	cpusReported    bool
	shmSizeBytes    uint64
	shmSizeReported bool
	privileged      bool
	capAdd          []string
	capDrop         []string
	ulimits         []ulimitSpec
	extraHosts      []extraHostSpec
	hostname        string
}

// PortBinding describes a host-to-container port mapping.
type PortBinding struct {
	ContainerPort int
	Proto         string
	HostAddr      string
	HostPort      int
}

type boundPort struct {
	containerPort int
	proto         string
	hostAddr      string
	hostPort      int
}

// engineTarget is the daemon target scope a backend may own: the child
// environment that pins its CLI, explicit and ambient target configuration,
// implicit target resolution, and the values diagnostics must redact. Apple
// Container has one local service and no externally addressable target, so it
// returns nil from engine.target() and shared code branches on that instead of
// calling no-op implementations.
type engineTarget interface {
	// pinnedTargetEnv returns the child environment that pins this target.
	pinnedTargetEnv() []string
	// configureTarget applies explicit client target overrides.
	configureTarget(target engineTargetOverride) engine
	// freezeTargetEnvironment snapshots ambient target settings so a Client
	// keeps addressing the same target after the process environment changes.
	freezeTargetEnvironment() engine
	// resolveTargetEngine resolves the backend target this operation will
	// address.
	resolveTargetEngine(ctx context.Context, runner cli.Runner) (engine, error)
	// preparePruneTarget resolves the target a prune will address, tolerating
	// an implicit target the runner's own CLI can still resolve.
	preparePruneTarget(ctx context.Context, runner cli.Runner, timeout time.Duration) (engine, error)
	// targetHost, targetContext, and targetConfigDir report configured target
	// components for validation and diagnostics.
	targetHost() string
	targetContext() string
	targetConfigDir() string
	// diagnosticTargetValues returns target components that must be redacted
	// from diagnostics.
	diagnosticTargetValues() []string
	// diagnosticBoundaryValues returns target components that may straddle a
	// bounded streaming window.
	diagnosticBoundaryValues() []string
	// runnerDiagnosticValues returns target components contributed by a
	// runner's own environment.
	runnerDiagnosticValues(runner cli.Runner) (values, boundary []string)
}

// engineLifecycleExtensions is the optional role for lifecycle commands a
// backend supports beyond start, stop, and kill. A backend without it has no
// native restart and cannot pause or unpause; shared code expresses that
// absence with a type assertion instead of calling no-op implementations.
// Docker implements it; Apple Container does not.
type engineLifecycleExtensions interface {
	// restartArgs builds the backend's native restart argv.
	restartArgs(id string, timeout *time.Duration) ([]string, error)
	// pauseArgs builds the backend's pause argv.
	pauseArgs(id string) ([]string, error)
	// unpauseArgs builds the backend's unpause argv.
	unpauseArgs(id string) ([]string, error)
}

// engineCopyOut is the optional role for copying one file out of a container
// by streaming a tar archive from the backend CLI. The presence of the
// interface is the support decision: a backend without it fails copy-out with
// ErrCopyFileFromContainerUnsupported before any CLI call, so no no-op
// capability check method is needed.
type engineCopyOut interface {
	// copyFromArgs builds the backend's copy-out argv that streams a tar
	// archive to stdout ("-").
	copyFromArgs(id, containerPath string) []string
	// checkCopyFileFromContainerVersion verifies backend-specific
	// minimum versions before a copy-out creates a private temp directory.
	checkCopyFileFromContainerVersion(ctx context.Context, runner cli.Runner, timeouts opTimeouts) error
}

// engineImageVerifier is the optional role for proving a pinned image
// identity before run. A backend without it accepts the identity shared code
// parsed and compared without an additional backend-specific check.
type engineImageVerifier interface {
	// imageIdentityComplete reports whether a parsed identity carries every
	// metadata field this backend requires for a pinned reference.
	imageIdentityComplete(identity imageIdentity, platform string) bool
	// verifyPinnedImageIdentity rejects a re-inspected pinned identity the
	// backend cannot prove complete and platform-correct.
	verifyPinnedImageIdentity(pinned, checked imageIdentity, platform string) error
	// reconcileImageIdentity merges the authoritative re-inspected identity
	// back into the caller's pinned spelling.
	reconcileImageIdentity(pinned, checked imageIdentity) imageIdentity
}

// engineNetworkCompat is the optional role for validating that an existing
// container's network configuration can satisfy a reuse request, including
// network mode, aliases, and published endpoints. A backend without a
// configurable network model omits it instead of returning nil from a no-op
// check.
type engineNetworkCompat interface {
	// checkReuseNetworkCompat rejects an existing container whose network
	// configuration cannot satisfy the requested reuse options.
	checkReuseNetworkCompat(info *engineInfo, cfg *config) error
}

// engineNetworkInfo is the backend-neutral view of one inspected
// user-defined network.
type engineNetworkInfo struct {
	id        string
	name      string
	labels    map[string]string
	createdAt time.Time
	// attachedContainers is the number of endpoints currently attached to
	// the network. Non-zero means removal cannot succeed and prune must
	// leave the network in place.
	attachedContainers int
}

// engineNetworks is the optional role for backends that can create and
// remove user-defined networks. A backend without it rejects network
// creation with ErrUnsupportedCapability. Docker implements it; Apple
// Container does not.
type engineNetworks interface {
	// networkCreateArgs builds the argv that creates one labelled network.
	networkCreateArgs(name string, labels map[string]string) []string
	// parseNetworkID extracts the immutable network ID from create output.
	parseNetworkID(stdout []byte) string
	// networkInspectArgs builds the argv that inspects one network.
	networkInspectArgs(target string) []string
	// parseNetworkInspect decodes one network inspect response.
	parseNetworkInspect(data []byte, target string) (*engineNetworkInfo, error)
	// networkListArgs lists managed network identifiers for prune.
	networkListArgs() []string
	// networkContainerReferencesArgs lists containers that reference the
	// network. Docker's network inspect Containers map omits created
	// containers, so prune queries the container list before deletion.
	networkContainerReferencesArgs(name string) []string
	// networkRemoveArgs builds the argv that removes one verified network.
	networkRemoveArgs(id string) []string
	// networkMissing reports whether a failed network command means the
	// target network is absent.
	networkMissing(err error) bool
	// networkInUse reports whether a failed network remove means endpoints
	// are still attached.
	networkInUse(err error) bool
}

// engine encapsulates what differs between container backends: how CLI
// argv vectors are built and how inspect output is read. Process
// execution, waiting, validation, and cleanup are shared. A backend may
// additionally implement the optional role interfaces declared above.
type engine interface {
	name() string
	binary() string
	probe() cli.Probe
	// checkConfig rejects option combinations this backend cannot
	// honor before anything is created.
	checkConfig(ctx context.Context, cfg *config) error
	runArgs(cfg *config, image, envFile string) []string
	// parseRunID extracts the immutable container ID from run output;
	// empty when the backend has none (Apple Container prints the name).
	parseRunID(stdout []byte) string
	inspectArgs(id string) []string
	parseInspect(data []byte, id string) (*engineInfo, error)
	startArgs(id string) []string
	killArgs(id string, signal string) []string
	stopArgs(id string, timeout *time.Duration) ([]string, error)
	deleteArgs(id string) []string
	copyToArgs(id, hostPath, containerPath string) []string
	execArgs(id string, cfg *execConfig, envFile string, cmd []string) []string
	// logsFollowArgs builds the streaming follow argv. It replays the
	// backend's available history before following new output.
	logsFollowArgs(id string) []string
	// logsFollowArgsWithOptions builds the streaming follow argv for caller
	// options and rejects options the backend cannot honor.
	logsFollowArgsWithOptions(id string, opts FollowLogsOptions) ([]string, error)
	// logsFollowResumeArgs builds the streaming follow argv for a
	// replacement attach stream. Docker retains logs across a restart, so
	// it must be told to start at since; replaying from the beginning
	// would duplicate output the previous stream already delivered. Apple
	// truncates stdio.log when a container starts, so its ordinary follow
	// argv already contains only the new run's output.
	//
	// since comes from the client clock, while Docker compares it with the
	// daemon's log timestamps. A remote daemon with a different clock can
	// therefore drop new output or replay delivered output near the
	// boundary; hosts using a remote daemon must keep their clocks
	// synchronized (for example with NTP).
	logsFollowResumeArgs(id string, since time.Time) []string
	// logsArgsWithOptions builds snapshot args and rejects options the
	// backend cannot honor.
	logsArgsWithOptions(id string, opts LogsOptions) ([]string, error)
	// logsTailArgs fetches a bounded tail for diagnostics without
	// pulling the full log stream.
	logsTailArgs(id string) []string
	listArgs() []string
	// listReuseGroupArgs lists every container tagged with the reuse
	// group label, including running ones.
	listReuseGroupArgs(group string) []string
	// nameConflict reports whether a failed run means the container
	// name is already taken by another create.
	nameConflict(err error) bool
	nameConflictForTarget(err error, target string) bool
	// containerMissing reports whether a backend error specifically means
	// that the requested container is absent. It must use the CLI operation
	// and target rather than matching arbitrary "not found" text.
	containerMissing(err error) bool
	// reaperSubcommand is the delete subcommand the watchdog reaper
	// runs as `<binary> <subcommand> --force [backend flags] <id>`.
	reaperSubcommand() string
	// reaperDeleteFlags returns backend-specific delete options passed
	// after --force and before the container ID.
	reaperDeleteFlags() []string
	// directIP reports whether clients connect straight to the
	// container IP (Apple Container) instead of published host ports
	// (Docker).
	directIP() bool
	// defaultHost is the client-facing host in published-port mode.
	defaultHost() string
	// imageInspectArgs inspects an image reference in the backend's
	// local store; failure with imageMissing means the image is absent.
	// When platform is set, the inspect targets that variant.
	imageInspectArgs(image, platform string) []string
	// pullImageArgs fetches the image into the local store. When
	// platform is set, only that variant is fetched.
	pullImageArgs(image, platform string) []string
	// imageMissing reports whether a failed image inspect means the
	// image is not in the local store.
	imageMissing(err error) bool
	imageMissingForTarget(err error, target string) bool
	// platformCompatible compares a requested platform selector with the
	// platform this backend reports from container inspect.
	platformCompatible(selector, actual string) bool
	// imageStoreID identifies the backend's image store so a presence
	// cache entry recorded against one daemon or default platform is not
	// reused against another (for Docker: DOCKER_HOST, DOCKER_CONTEXT,
	// DOCKER_CONFIG, DOCKER_DEFAULT_PLATFORM).
	imageStoreID() string
	// targetID returns a string distinguishing this backend target
	// (backend name and daemon endpoint/context) from others.
	targetID() string
	// isRemote reports whether the target daemon lives on another machine.
	isRemote() bool

	// capabilities declares the backend behaviour shared policy branches on.
	// Shared code consults these flags instead of asserting a concrete engine
	// type or comparing name().
	capabilities() engineCapabilities

	// target returns the backend's daemon target scope, or nil when the
	// backend has no externally addressable target. A wrapper that embeds a
	// backend and changes target behavior must override target() itself:
	// shared code calls the scope this method returns, so an override of an
	// individual scope method on the wrapper is not consulted.
	target() engineTarget

	// parseImageIdentity extracts the image lookup result from image inspect
	// output.
	parseImageIdentity(data []byte, image, platform string) imageLookupResult
	// imageReferencesCompatible compares a requested reference with the
	// reference inspect reported.
	imageReferencesCompatible(requested, actual string) bool
	// defaultRunPlatform reports the platform the backend selects when the
	// caller chose none, or "" when the backend leaves the default implicit.
	defaultRunPlatform() string
	// parsePruneListed decodes one prune list response into the identifiers
	// the delete path addresses and, for backends that delete by name, their
	// list-time metadata. reuseGroup is empty for ordinary Prune. The value
	// is whatever the backend's own deleteArgs accepts: Apple returns
	// container IDs, and Docker returns full IDs from --no-trunc --format
	// {{.ID}}. A backend without candidate metadata returns a nil map.
	parsePruneListed(data []byte, reuseGroup string) ([]string, map[string]pruneCandidate, error)
}

// unsupportedLifecycle reports that eng lacks the optional lifecycle
// extension for operation, preserving the error the backend's former method
// returned.
func unsupportedLifecycle(eng engine, operation string) error {
	return fmt.Errorf("%w: %s backend does not support %s", ErrUnsupportedCapability, eng.name(), operation)
}

// unsupportedCopyOut reports that eng lacks the optional copy-out role,
// preserving the sentinel the backend's former capability check returned.
func unsupportedCopyOut(eng engine) error {
	return fmt.Errorf("%w: %s backend does not support type-preserving copy-out", ErrCopyFileFromContainerUnsupported, eng.name())

}

// startArgsFor builds the shared start argv. Both backends start by name or
// verified ID with the same subcommand.
func startArgsFor(id string) []string { return []string{"start", id} }

// killArgsFor builds the shared kill argv. The signal flag is identical for
// both backends.
func killArgsFor(id, signal string) []string {
	if signal != "" {
		return []string{"kill", "--signal", signal, id}
	}
	return []string{"kill", id}
}

// copyToArgsFor builds the shared copy-in argv.
func copyToArgsFor(id, hostPath, containerPath string) []string {
	return []string{"cp", hostPath, id + ":" + containerPath}
}

// copyFromArgsFor builds the shared copy-out argv that streams a tar archive
// to stdout instead of extracting it to a host path.
func copyFromArgsFor(id, containerPath string) []string {
	return []string{"cp", id + ":" + containerPath, "-"}
}

// execArgsFor builds the shared exec argv. Both backends accept -i to keep the
// remote process's stdin open and attached to the CLI's stdin.
func execArgsFor(id string, cfg *execConfig, envFile string, cmd []string) []string {
	args := []string{"exec"}
	if cfg.stdin != nil {
		args = append(args, "-i")
	}
	if envFile != "" {
		args = append(args, "--env-file", envFile)
	}
	if cfg.user != "" {
		args = append(args, "--user", cfg.user)
	}
	if cfg.workdir != "" {
		args = append(args, "--workdir", cfg.workdir)
	}
	args = append(args, id)
	return append(args, cmd...)
}

// logsFollowArgsFor builds the shared log-follow argv.
func logsFollowArgsFor(id string) []string {
	return []string{"logs", "--follow", id}
}

// pullImageArgsFor builds a pull argv for backends whose pull subcommand
// differs.
func pullImageArgsFor(subcommand []string, image, platform string) []string {
	args := append([]string(nil), subcommand...)
	if platform != "" {
		args = append(args, "--platform", platform)
	}
	return append(args, image)
}

// imageInspectArgsFor builds an image-inspect argv. platformAware backends
// accept --platform; the others inspect the reference alone.
func imageInspectArgsFor(image, platform string, platformAware bool) []string {
	args := []string{"image", "inspect"}
	if platformAware && platform != "" {
		args = append(args, "--platform", platform)
	}
	return append(args, image)
}

// materializeRunPlatform records the platform the backend will select when
// the caller chose none. A backend whose default stays implicit reports an
// empty platform and the selector is left unset.
func materializeRunPlatform(cfg *config) {
	if cfg.platform != "" {
		return
	}
	cfg.platform = cfg.eng.defaultRunPlatform()
}

// stopArgsFor builds the stop argv using the backend's timeout flag. Docker
// accepts -t/--timeout and deprecated --time. Apple Container 1.x accepts
// -t/--time but not --timeout, so Apple keeps --time intentionally.
func stopArgsFor(id string, timeout *time.Duration, maxSeconds int64, timeoutFlag string) ([]string, error) {
	args := []string{"stop"}
	if timeout != nil {
		seconds, err := stopTimeoutSeconds(*timeout, maxSeconds)
		if err != nil {
			return nil, err
		}
		args = append(args, timeoutFlag, strconv.FormatInt(seconds, 10))
	}
	return append(args, id), nil
}

// stopTimeoutSeconds rounds up so the backend never grants less grace than
// the caller requested, then checks the rounded value against the backend's
// seconds limit. The result is int64 so the validation does not depend on the
// host architecture's native int width.
func stopTimeoutSeconds(timeout time.Duration, maxSeconds int64) (int64, error) {
	if timeout < 0 {
		return 0, fmt.Errorf("stop timeout must be non-negative: %s", timeout)
	}
	seconds := int64(timeout / time.Second)
	if timeout%time.Second != 0 {
		seconds++
	}
	if seconds > maxSeconds {
		return 0, fmt.Errorf("stop timeout %s exceeds backend limit of %d seconds", timeout, maxSeconds)
	}
	return seconds, nil
}

// imageReferenceWithDigest builds the immutable reference used for run.
// A backend may report a canonical registry name, so the caller's name
// is retained as the base whenever possible. A bare digest or Docker
// image-ID-shaped value is not allowed to manufacture repository
// provenance; only a verified backend ID may stand alone.
func imageReferenceWithDigest(requested, reported, digest, id string) imageIdentity {
	digest = strings.TrimSpace(digest)
	id = strings.TrimSpace(id)
	if canonicalID, ok := canonicalDockerImageID(id); ok {
		id = canonicalID
	}
	if digest != "" {
		base := domain.ImageReferenceBase(requested)
		if base == "" {
			base = domain.ImageReferenceBase(reported)
		}
		if base == "" {
			// A verified backend ID may stand alone. This is the only
			// exception to the repository-provenance rule.
			if isImageID(id) && ((isImageID(requested) && strings.EqualFold(requested, id)) || strings.EqualFold(id, digest)) {
				return imageIdentity{reference: id, id: id, pinned: true, rootDigest: digest}
			}
			return imageIdentity{}
		}
		if !validImageDigest(digest) || !imageRE.MatchString(base+"@"+digest) {
			return imageIdentity{}
		}
		return imageIdentity{reference: base + "@" + digest, digest: digest, rootDigest: digest, id: id, pinned: true}
	}
	if requestedDigest := domain.ImageDigest(requested); validImageDigest(requestedDigest) {
		if domain.ImageReferenceBase(requested) == "" {
			return imageIdentity{}
		}
		return imageIdentity{reference: requested, digest: requestedDigest, rootDigest: requestedDigest, id: id, pinned: true}
	}
	if isImageID(id) {
		return imageIdentity{reference: id, id: id, pinned: true}
	}
	return imageIdentity{}
}

// imageIdentitiesCompatible compares only immutable identities. A
// mutable name or tag is not identity proof: a container can retain the
// tag it was created with after that tag is reassigned. A bare digest
// without repository provenance is also not proof; it is accepted only
// when both sides carry the same verified backend image ID.
func imageIdentitiesCompatible(a, b imageIdentity) bool {
	if !a.pinned || !b.pinned {
		return false
	}

	// A Docker local ID is a stronger identity than a registry digest. If
	// either side reports one, a missing or different ID is not compatible;
	// equal content digests must not hide a known-different local image.
	aID, aHasID := canonicalDockerImageID(a.id)
	bID, bHasID := canonicalDockerImageID(b.id)
	if aHasID || bHasID {
		if aHasID && bHasID && strings.EqualFold(aID, bID) {
			return true
		}
		// Docker's platform-specific image inspect reports the selected
		// variant's manifest digest as Id, while container inspect reports
		// the index digest. When both sides describe a selected platform and
		// carry the repository root digest, compare that root and the
		// platform metadata instead of the two unrelated ID namespaces.
		if a.platform == "" || b.platform == "" ||
			!validImageDigest(imageRootDigest(a)) || !validImageDigest(imageRootDigest(b)) {
			return false
		}
	}

	if !platformMetadataCompatible(a.platform, b.platform) {
		return false
	}
	if a.variantDigest != "" && !validImageDigest(a.variantDigest) {
		return false
	}
	if b.variantDigest != "" && !validImageDigest(b.variantDigest) {
		return false
	}
	if a.variantDigest != "" || b.variantDigest != "" {
		if a.variantDigest == "" || b.variantDigest == "" || !strings.EqualFold(a.variantDigest, b.variantDigest) {
			return false
		}
	}

	aroot, broot := imageRootDigest(a), imageRootDigest(b)
	if !validImageDigest(aroot) || !validImageDigest(broot) || !strings.EqualFold(aroot, broot) {
		return false
	}
	// A digest is content-addressed, but a reference also names the
	// repository from which that content was resolved. Do not accept a
	// same-digest identity from a different registry or namespace, and do
	// not accept a bare digest with no repository provenance.
	abase := domain.ImageReferenceBase(a.reference)
	bbase := domain.ImageReferenceBase(b.reference)
	if abase == "" || bbase == "" {
		return false
	}
	if a.repository != "" && b.repository != "" {
		return imageRepositoriesCompatible(a.repository, b.repository)
	}
	if a.repository != "" || b.repository != "" {
		// One side may be a caller spelling while the other carries the
		// backend's canonical registry. Compare the repository paths and
		// tags without accepting a bare digest as a wildcard.
		return domain.ImageRepositoryPathsCompatible(abase, bbase)
	}
	return imageRepositoriesCompatible(domain.ImageRepository(abase), domain.ImageRepository(bbase))
}

// imageRootDigest returns the repository root/index digest carried by the
// identity, falling back to digest when rootDigest was left unset.
func imageRootDigest(identity imageIdentity) string {
	if identity.rootDigest != "" {
		return identity.rootDigest
	}
	return identity.digest
}

// requestedImageIdentitiesCompatible compares a resolved request with an
// inspected result. The request may omit platform metadata when the caller
// did not select a platform; metadata reported only by the inspected
// container is then additional information. Conversely, an explicit request
// must not be accepted when the actual result omits that metadata.
func requestedImageIdentitiesCompatible(requested, actual imageIdentity) bool {
	actualForComparison := actual
	if requested.platform == "" {
		actualForComparison.platform = ""
	}
	if requested.variantDigest == "" {
		actualForComparison.variantDigest = ""
	}
	return imageIdentitiesCompatible(requested, actualForComparison)
}

func platformMetadataCompatible(a, b string) bool {
	if a == "" && b == "" {
		return true
	}
	if a == "" || b == "" {
		// A requested platform is not verifiable from metadata that omits
		// the selected platform. Fail closed rather than attaching an
		// unknown variant under a known root index.
		return false
	}
	ap, aok := parseApplePlatformSelector(a)
	bp, bok := parseApplePlatformSelector(b)
	return aok && bok && applePlatformsEqual(ap, bp)
}

// isImageID recognizes Docker's content-addressed local image ID. The
// backend controls this value, but keeping it to a single safe token
// prevents malformed inspect output from becoming an image argument.
// It is not a general image-reference parser: sha256:<64hex> is also a
// valid bare digest, and Apple must not infer an ID from that shape.
func isImageID(ref string) bool {
	const prefix = "sha256:"
	return strings.HasPrefix(ref, prefix) && len(ref) == len(prefix)+64 &&
		domain.IsHex(strings.TrimPrefix(ref, prefix)) && imageRE.MatchString(ref)
}
func isRepositoryDigestReference(ref string) bool {
	return domain.ImageReferenceBase(ref) != "" && validImageDigest(domain.ImageDigest(ref))
}

// canonicalDockerImageID normalizes Docker's accepted 64-hex and
// sha256:<64hex> ID spellings to the canonical run argument. It returns
// false for any other reference.
func canonicalDockerImageID(ref string) (string, bool) {
	ref = strings.TrimSpace(ref)
	if isImageID(ref) {
		return ref, true
	}
	if domain.IsBareImageID(ref) {
		return "sha256:" + ref, true
	}
	return "", false
}
func validImageDigest(digest string) bool {
	i := strings.IndexByte(digest, ':')
	if i <= 0 || i == len(digest)-1 {
		return false
	}
	algorithm := strings.ToLower(digest[:i])
	encoded := digest[i+1:]
	var wantLength int
	switch algorithm {
	case "sha256":
		wantLength = 64
	case "sha384":
		wantLength = 96
	case "sha512":
		wantLength = 128
	default:
		return false
	}
	return len(encoded) == wantLength && domain.IsHex(encoded)
}

// parseInspectTime decodes a backend timestamp. The backends express "not
// set" as an empty string or the Go zero-value form; both map to the zero
// time, which is the documented unknown marker on InspectInfo. A value that
// does not match RFC 3339 is reported the same way: a cosmetic field must not
// fail an otherwise usable Inspect, and the library never fabricates an
// instant from a value it cannot read. RFC3339Nano also accepts timestamps
// without fractional seconds, so one layout covers both backend forms.
func parseInspectTime(s string) time.Time {
	switch s {
	case "", "0001-01-01T00:00:00Z":
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}
