package container

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/internal/domain"
)

// PullPolicy decides when Run fetches the image. PullNever is honored
// strictly by Docker (--pull=never); Apple Container has no equivalent
// run-time switch, so Run rejects PullNever there with
// ErrPullNeverUnsupported.
type PullPolicy int

const (
	// PullMissing fetches the image only when it is not in the
	// backend's local store. This is the default and mirrors the
	// implicit pull Run always did before.
	PullMissing PullPolicy = iota
	// PullAlways fetches the image on every Run, including a
	// WithReuse attach before the shared container is returned.
	PullAlways
	// PullNever never fetches; Run fails before starting when the
	// image is absent. The Docker backend honors this strictly. Apple
	// Container has no run-time switch that can prevent its implicit image
	// resolution, so Run rejects this policy with ErrPullNeverUnsupported;
	// use PullMissing or PullAlways as the documented Apple fallback.
	// Run also fails before starting when a pinned identity is not locally
	// addressable by the backend.
	PullNever
)

// Flight operation kinds keep mandatory pulls from joining an
// inspect-only PullMissing flight for the same image.
const (
	flightPull    = "pull"
	flightMissing = "missing"
)

// pullWaitGrace lets a flight leader observe the error its own fetch
// produces. The wait and execution budgets start from the same duration but
// the wait timer is created first, so without a small grace the leader would
// always return the wait deadline and drop the classified fetch error.
const pullWaitGrace = time.Second

// pullWaitBudget returns the wait deadline for a pull. It clamps the grace
// addition so a caller-supplied maximum duration cannot overflow into an
// already-expired context.
func pullWaitBudget(d time.Duration) time.Duration {
	if d > time.Duration(math.MaxInt64)-pullWaitGrace {
		return time.Duration(math.MaxInt64)
	}
	return d + pullWaitGrace
}

// WithPullPolicy sets when Run fetches the image. The default is
// PullMissing. PullAlways is honored for every WithReuse caller,
// including attach callers.
func WithPullPolicy(policy PullPolicy) Option {
	return func(c *config) error {
		if policy < PullMissing || policy > PullNever {
			return validationErrorf("WithPullPolicy", policy, "invalid pull policy %d", policy)
		}
		c.pullPolicy = policy
		return nil
	}
}

// WithAllowMutableImageTag permits Run to execute the caller's original
// mutable tag when the backend's image-inspect response contains no
// usable immutable identity, or when an Apple-generated synthetic index
// root cannot be addressed locally. It never downgrades a caller-supplied
// name@digest (including name:tag@digest), bare digest, or Docker
// image-ID-shaped value. This is an explicit compatibility escape hatch:
// it does not prevent a mutable tag from being replaced after inspection,
// so it is not an identity guarantee. Without this option Run fails closed
// with ErrImageIdentityUnavailable or ErrImageIdentityNotLocal.
func WithAllowMutableImageTag() Option {
	return func(c *config) error {
		c.allowMutableImageTag = true
		return nil
	}
}

// WithImagePresenceCache reuses the answer to "is this image already in
// the local store?" for up to ttl, so a second Run of the same image does
// not spawn an `image inspect` against the daemon. Each cache holds at most
// 256 image/store/platform entries; inserting at capacity evicts the entry
// that expires earliest, even if its TTL has not elapsed.
//
// Off by default: Run's default PullMissing policy inspects on every
// call, and caching that answer means an image removed out of band (by
// another tool, or by a CI cache prune) would not be re-pulled until the
// entry expired. Enable it when the daemon's store is known to be stable
// for the duration of the test run and the round trip is worth avoiding.
//
// Only "present" answers are cached. A missing image is pulled, and the
// successful pull is recorded, so the next Run of the same image skips
// the inspect too. A cached identity that is not pinned is returned only to
// a Run that opted into WithAllowMutableImageTag; a default Run still fails
// closed instead of inheriting another caller's mutable-tag fallback.
//
// The cache is owned by the returned Option, not process-global: call
// WithImagePresenceCache once and reuse that Option across Runs so
// entries persist. Each Run still builds a fresh config, but applying the
// same Option attaches the same cache. A fresh call to
// WithImagePresenceCache creates a distinct empty cache, so callers that
// do not share Options cannot observe each other's entries. Concurrent
// Runs of the same image in the same process still collapse onto one
// flight; this option removes the inspect cost across sequential Runs.
//
// A ttl of zero disables the cache, which is the same as not passing
// this option. A negative ttl is rejected so a typo cannot silently
// turn the cache off. Run without this option always inspects, so the
// cache is a cost decision the caller makes explicitly.
func WithImagePresenceCache(ttl time.Duration) Option {
	if ttl < 0 {
		return func(*config) error {
			return validationErrorf("WithImagePresenceCache", ttl, "invalid image presence cache ttl %v: must not be negative", ttl)
		}
	}
	cache := newImageCache(ttl)
	return func(c *config) error {
		c.imageCache = cache
		return nil
	}
}

// PullOption configures Pull.
type PullOption func(*pullConfig) error

type pullConfig struct {
	runner        Runner
	binary        string
	platform      string
	timeout       time.Duration
	dockerHost    *string
	dockerContext *string
}

// parsePullOptions applies opts over the pull defaults. name labels the entry
// point for a nil option, matching Run and Exec.
func parsePullOptions(name string, opts []PullOption) (pullConfig, error) {
	cfg := pullConfig{}
	for i, opt := range opts {
		if opt == nil {
			return pullConfig{}, validationErrorf(name, i, "option %d is nil", i)
		}
		if err := opt(&cfg); err != nil {
			return pullConfig{}, err
		}
	}
	return cfg, nil
}

// daemonTargetOption names the option that set a Docker target override so a
// validation error points at the option the caller must change.
func (c pullConfig) daemonTargetOption() string {
	if c.dockerContext != nil {
		return "WithPullDockerContext"
	}
	return "WithPullDockerHost"
}

// applyDockerTarget applies explicit Docker target options to eng and rejects
// them for a backend without daemon target overrides.
func (c pullConfig) applyDockerTarget(eng engine) (engine, error) {
	if c.dockerHost == nil && c.dockerContext == nil {
		return eng, nil
	}
	target := eng.target()
	if target == nil {
		return eng, validationErrorf(c.daemonTargetOption(), nil, "Docker target options require Docker backend")
	}
	return target.configureTarget(engineTargetOverride{host: c.dockerHost, context: c.dockerContext}), nil
}

// operationConfig builds the config pullWithConfig consumes.
func (c pullConfig) operationConfig(r Runner, eng engine) *config {
	return &config{
		runner:        r,
		eng:           eng,
		platform:      c.platform,
		runTimeout:    c.timeout,
		dockerHost:    c.dockerHost,
		dockerContext: c.dockerContext,
	}
}

// WithPullPlatform selects the image platform, e.g. "linux/amd64".
func WithPullPlatform(platform string) PullOption {
	return func(c *pullConfig) error {
		if !platformRE.MatchString(platform) {
			return validationErrorf("WithPullPlatform", platform, "invalid platform %q", platform)
		}
		c.platform = platform
		return nil
	}
}

// WithPullTimeout sets the timeout budget for the image fetch. Backend target
// resolution is bounded separately by the caller's context and the backend
// query timeout. A caller waiting on a pull another caller started may wait up
// to one second longer than this budget so a flight leader can report the
// classified fetch error rather than a bare deadline. Non-positive durations
// are rejected.
func WithPullTimeout(d time.Duration) PullOption {
	return func(c *pullConfig) error {
		if d <= 0 {
			return validationErrorf("WithPullTimeout", d, "timeout must be positive")
		}
		c.timeout = d
		return nil
	}
}

// WithPullDockerHost overrides the target Docker daemon host (DOCKER_HOST)
// for this pull.
func WithPullDockerHost(host string) PullOption {
	return func(c *pullConfig) error {
		if err := validateDockerTargetValue("WithPullDockerHost", host); err != nil {
			return err
		}
		c.dockerHost = &host
		return nil
	}
}

// WithPullDockerContext overrides the target Docker context (DOCKER_CONTEXT)
// for this pull.
func WithPullDockerContext(context string) PullOption {
	return func(c *pullConfig) error {
		if err := validateDockerContextValue("WithPullDockerContext", context); err != nil {
			return err
		}
		c.dockerContext = &context
		return nil
	}
}

// WithPullRunner sets the runner used for Pull. Only a *ExecRunner is copied
// when a binary override applies; a custom Runner that implements SetBinary,
// including a type embedding ExecRunner, is rewritten in place and must not be
// shared by concurrent operations.
func WithPullRunner(r Runner) PullOption {
	return func(c *pullConfig) error {
		if runnerIsNil(r) {
			return validationErrorf("WithPullRunner", nil, "runner must not be nil")
		}
		c.runner = r
		if c.binary != "" {
			c.runner = runnerWithBinary(c.runner, c.binary)
		}
		return nil
	}
}

// WithPullBinary sets the executable name or path for the container CLI during
// Pull. Only a *ExecRunner is copied when the override applies; a custom
// Runner that implements SetBinary, including a type embedding ExecRunner, is
// rewritten in place and must not be shared by concurrent operations.
func WithPullBinary(path string) PullOption {
	return func(c *pullConfig) error {
		if path == "" {
			return validationErrorf("WithPullBinary", path, "binary path must not be empty")
		}
		if strings.ContainsRune(path, 0) || strings.ContainsAny(path, "\r\n") {
			return validationErrorf("WithPullBinary", path, "invalid binary path %q", path)
		}
		c.binary = path
		c.runner = runnerWithBinary(c.runner, path)
		return nil
	}
}

// Pull fetches the image into the backend's local store. Concurrent
// callers in the same process share one pull of the same image; a
// caller whose context is cancelled stops waiting without affecting
// the others. WithPullDockerHost and WithPullDockerContext select the
// Docker target for this pull; Client.Pull pins its target and rejects
// those options.
func Pull(ctx context.Context, image string, opts ...PullOption) error {
	if err := validateImageReference(image); err != nil {
		return err
	}
	cfg, err := parsePullOptions("Pull", opts)
	if err != nil {
		return err
	}
	// A Docker target option implies the Docker backend when no backend is
	// configured, matching Run and NewClient.
	backend := os.Getenv(backendEnv)
	if backend == "" && (cfg.dockerHost != nil || cfg.dockerContext != nil) {
		backend = "docker"
	}
	eng, err := detectEngineFor(runtime.GOOS, backend)
	if err != nil {
		return safePublicError(err)
	}
	eng, err = cfg.applyDockerTarget(eng)
	if err != nil {
		return err
	}
	opCfg := cfg.operationConfig(effectiveRunner(cfg.runner, cfg.binary, eng), eng)
	if err := pullWithConfig(ctx, opCfg, image); err != nil {
		return opCfg.publicError(err)
	}
	return nil
}

// pullWith is the fake-runner-driven core of Pull. It resolves and validates
// the effective backend configuration before entering the pull flight, so the
// public helper and Run apply the same platform and capability rules.
func pullWith(ctx context.Context, r cli.Runner, eng engine, image string) error {
	return pullWithConfig(ctx, &config{runner: r, eng: eng}, image)
}

// pullWithConfig runs a pull with the supplied operation config. It mutates cfg
// with the resolved engine and runner, matching Run's backend configuration
// step, so a Docker context resolved here also pins the pull's child process.
func pullWithConfig(ctx context.Context, cfg *config, image string) error {
	if err := cfg.eng.checkConfig(ctx, cfg); err != nil {
		return err
	}
	resolvedEng := cfg.eng
	// Bound the wait with this caller's own budget. The leader keeps its own
	// execution budget inside the flight, so a caller that joins a long pull
	// cannot inherit a shorter or longer timeout from whoever started it.
	// context.WithTimeout keeps the earlier of the caller's deadline and this
	// budget, so WithPullTimeout is not dropped when the caller also set one.
	waitCtx, cancel := context.WithTimeout(ctx, pullWaitBudget(cfg.effectiveRunTimeout()))
	defer cancel()
	return doErr(waitCtx, &imageFlights, flightKey(resolvedEng, image, flightPull, cfg.platform), func() error {
		execCtx, execCancel := withDefaultTimeout(context.WithoutCancel(ctx), cfg.effectiveRunTimeout())
		defer execCancel()
		return pullImage(execCtx, cfg.runner, resolvedEng, image, cfg.platform, opTimeouts{probe: cfg.effectiveProbeTimeout()})
	})
}

// flightKey identifies the pull being aggregated: one backend target, one
// image, one operation kind, one platform. Same image with different
// backends, targets, or platforms must not share a flight.
func flightKey(eng engine, image, op, platform string) string {
	target := ""
	if eng != nil {
		target = eng.name() + "\x00" + eng.targetID()
	}
	return target + "\x00" + image + "\x00" + op + "\x00" + platform
}

// imageFlights aggregates concurrent image fetches across the process.
// Entries are always removed on completion, so a failed pull is
// retried on the next call.
var imageFlights flightGroup[struct{}]

// imageResolutionFlights shares the inspect/pull/identity transaction
// for PullMissing callers and the post-pull identity resolution for
// PullAlways callers. The pull itself remains in imageFlights so the
// public Pull API keeps sharing it with PullAlways.
var imageResolutionFlights flightGroup[imageIdentity]

// imageIdentityNeedsLocalAddressCheck identifies pinned references that
// must be proven addressable before they are passed to a backend without
// a runtime pull-never switch. PullNever always checks. A backend with the
// strict image identity capability has no run-time no-fetch switch, so
// every pinned reference—not only an ID-derived one—is checked for
// PullMissing and PullAlways as well.
func imageIdentityNeedsLocalAddressCheck(eng engine, identity imageIdentity, policy PullPolicy) bool {
	if !identity.pinned || eng == nil {
		return false
	}
	if eng.capabilities().strictImageIdentity {
		return true
	}
	return policy == PullNever
}

// ensureImage brings the image into the backend's local store according
// to the pull policy. It is retained as the error-only helper used by
// existing internal callers; Run uses ensureImageRef so the immutable
// identity is carried into the run command.
//
//nolint:unparam // image is the caller's reference; tests happen to pass one value
func (c *config) ensureImage(ctx context.Context, image string) error {
	if err := c.eng.checkConfig(ctx, c); err != nil {
		return err
	}
	_, err := c.ensureImageRef(ctx, image)
	return err
}

type imageQueryDeadlineError struct{ error }

func (e imageQueryDeadlineError) Unwrap() error { return e.error }

func isImageQueryDeadline(err error) bool {
	var queryErr imageQueryDeadlineError
	return errors.As(err, &queryErr)
}

func (c *config) inspectImage(ctx context.Context, image, platform string) (imageLookupResult, error) {
	return inspectImage(ctx, c.runner, c.eng, image, platform, opTimeouts{query: c.effectiveQueryTimeout(), probe: c.effectiveProbeTimeout()})
}

func (c *config) pullImage(ctx context.Context, image, platform string) error {
	return pullImage(ctx, c.runner, c.eng, image, platform, opTimeouts{probe: c.effectiveProbeTimeout()})
}

func (c *config) ensureImageRef(ctx context.Context, image string) (imageIdentity, error) {
	platform := c.platform
	if c.pullPolicy == PullMissing {
		if id, ok := c.imageCache.get(c.eng, image, platform); ok {
			// An unpinned identity is a mutable tag that only an explicit
			// WithAllowMutableImageTag caller may run. The cache is shared by
			// every Run using one WithImagePresenceCache Option, so a single
			// opt-in Run must not hand that identity to a fail-closed Run.
			if id.pinned || c.allowMutableImageTag {
				return id, nil
			}
		}
	}
	switch c.pullPolicy {
	case PullNever:
		return c.resolveImage(ctx, image, platform)
	case PullAlways:
		if !c.imagePrepared {
			if err := doErr(ctx, &imageFlights, flightKey(c.eng, image, flightPull, platform), func() error {
				execCtx, cancel := withDefaultTimeout(context.WithoutCancel(ctx), c.effectiveRunTimeout())
				defer cancel()
				return c.pullImage(execCtx, image, platform)
			}); err != nil {
				return imageIdentity{}, err
			}
		}
		resolveKey := flightKey(c.eng, image, flightPull, platform) + "\x00resolve" + c.operationBudgetKey()
		if c.allowMutableImageTag {
			resolveKey += "\x00allow-mutable-tag"
		}
		resolved, err := imageResolutionFlights.do(ctx, resolveKey, func() (imageIdentity, error) {
			execCtx, cancel := withDefaultTimeout(context.WithoutCancel(ctx), c.effectiveRunTimeout())
			defer cancel()
			return c.resolveImage(execCtx, image, platform)
		})
		if err != nil {
			return imageIdentity{}, err
		}
		c.imageCache.rememberIdentity(c.eng, image, platform, resolved)
		return resolved, nil
	default:
		key := flightKey(c.eng, image, flightMissing, platform)
		if c.allowMutableImageTag {
			// A fallback-enabled caller must not share a result with a
			// default fail-closed caller (or vice versa).
			key += "\x00allow-mutable-tag"
		}
		for {
			resolved, leader, err := imageResolutionFlights.doWithLeader(ctx, key, func() (imageIdentity, error) {
				execCtx, cancel := withDefaultTimeout(context.WithoutCancel(ctx), c.effectiveRunTimeout())
				defer cancel()
				lookup, err := c.inspectImage(execCtx, image, platform)
				if err != nil {
					return imageIdentity{}, err
				}
				if lookup.found() {
					// A record without a complete requested variant is not
					// proof that PullMissing already has the requested
					// platform. Pull explicitly when that policy permits;
					// PullNever still returns the typed not-local error below.
					if lookup.availability == imageNotLocal && c.pullPolicy == PullMissing {
						if err := c.pullImage(execCtx, image, platform); err != nil {
							return imageIdentity{}, err
						}
						return c.resolveImage(execCtx, image, platform)
					}
					return c.resolveInspectedImage(execCtx, image, platform, lookup)
				}
				if err := c.pullImage(execCtx, image, platform); err != nil {
					return imageIdentity{}, err
				}
				return c.resolveImage(execCtx, image, platform)
			})
			if ctx.Err() != nil {
				return imageIdentity{}, ctx.Err()
			}
			if !leader && isImageQueryDeadline(err) && retryableInspectError(ctx, err) {
				continue
			}
			if err != nil {
				return imageIdentity{}, err
			}
			c.imageCache.rememberIdentity(c.eng, image, platform, resolved)
			return resolved, nil
		}
	}
}

// resolveImage requires a successful inspect and turns the backend's
// reported identity into the argument that Run must use. A caller may
// explicitly opt into the old mutable-tag behavior, but the default is
// fail closed when the backend cannot identify the inspected image.
func (c *config) resolveImage(ctx context.Context, image, platform string) (imageIdentity, error) {
	lookup, err := c.inspectImage(ctx, image, platform)
	if err != nil {
		return imageIdentity{}, err
	}
	if !lookup.found() {
		if platform != "" {
			return imageIdentity{}, fmt.Errorf("%w: %s for platform %s", ErrImageNotFound, image, platform)
		}
		return imageIdentity{}, fmt.Errorf("%w: %s", ErrImageNotFound, image)
	}
	return c.resolveInspectedImage(ctx, image, platform, lookup)
}

func (c *config) resolveInspectedImage(ctx context.Context, image, platform string, lookup imageLookupResult) (imageIdentity, error) {
	pinned, err := c.pinImage(image, lookup)
	if err != nil {
		return imageIdentity{}, err
	}
	complete := true
	if verifier, ok := c.eng.(engineImageVerifier); ok {
		complete = verifier.imageIdentityComplete(pinned, platform)
	}
	if !imageIdentityNeedsLocalAddressCheck(c.eng, pinned, c.pullPolicy) ||
		(pinned.reference == image && pinned.pinned && !pinned.appleSynthetic && complete) {
		return pinned, nil
	}

	// Apple Container resolves a missing reference during `container run`
	// because it has no --pull=never switch. Check the pinned reference
	// first, and explicitly pull it when the current policy permits a
	// fetch. This keeps a descriptor- or ID-derived reference from
	// silently becoming a registry lookup during create. Even when the
	// caller's reference already contains a digest, an identity-less
	// inspect must not be treated as proof of the descriptor identity.
	checked, err := c.inspectImage(ctx, pinned.reference, platform)
	if err != nil {
		// A transport, permission, or cancellation failure is an
		// operational error, not evidence that identity is unavailable.
		// Preserve it for errors.Is/errors.As and never fall back to a
		// mutable tag on this path.
		return imageIdentity{}, fmt.Errorf("inspect locally addressable image %s: %w", pinned.reference, err)
	}
	if !checked.found() && c.pullPolicy != PullNever {
		// Apple creates a local synthetic index around a single manifest.
		// Pulling that generated root by name@digest asks the registry for
		// an object it cannot name. Try the exact root only when it is
		// already addressable; otherwise require the caller's explicit
		// mutable-tag fallback (or fail with ErrImageIdentityNotLocal).
		if pinned.appleSynthetic {
			if c.canUseMutableFallback(image) {
				return mutableImageReference(image, pinned), nil
			}
			return imageIdentity{}, fmt.Errorf("%w: synthetic index %s is not locally addressable", ErrImageIdentityNotLocal, pinned.reference)
		}
		pullErr := c.pullImage(ctx, pinned.reference, platform)
		if pullErr != nil {
			// A known not-found result means the exact reference is not
			// locally addressable and may use the explicit compatibility
			// escape hatch. Other failures (transport, permission, or
			// cancellation) must be returned unchanged and must not be
			// hidden by a mutable fallback.
			if c.canUseMutableFallback(image) && imageAddressMissing(c.eng, pullErr) {
				return mutableImageReference(image, lookup.identity), nil
			}
			if imageAddressMissing(c.eng, pullErr) {
				return imageIdentity{}, fmt.Errorf("%w: %s could not be made locally addressable: %w", ErrImageIdentityNotLocal, pinned.reference, pullErr)
			}
			return imageIdentity{}, fmt.Errorf("pull locally addressable image %s: %w", pinned.reference, pullErr)
		}
		checked, err = c.inspectImage(ctx, pinned.reference, platform)
		if err != nil {
			return imageIdentity{}, fmt.Errorf("verify locally addressable image %s: %w", pinned.reference, err)
		}
	}
	if !checked.found() {
		if c.canUseMutableFallback(image) {
			return mutableImageReference(image, pinned), nil
		}
		return imageIdentity{}, fmt.Errorf("%w: %s cannot run %s without fetching it", ErrImageIdentityNotLocal, c.eng.name(), pinned.reference)
	}
	if checked.availability == imageNotLocal {
		return imageIdentity{}, fmt.Errorf("%w: pinned reference %s (%s)", ErrImageIdentityNotLocal, pinned.reference, checked.notLocalReason())
	}
	if checked.availability == imageMismatch {
		return imageIdentity{}, fmt.Errorf("%w: pinned reference %s resolves to another image", ErrImageIdentityMismatch, pinned.reference)
	}
	if !checked.identity.pinned {
		if c.canUseMutableFallback(image) {
			return mutableImageReference(image, checked.identity), nil
		}
		return imageIdentity{}, fmt.Errorf("%w: pinned reference %s did not report an immutable identity", ErrImageIdentityUnavailable, pinned.reference)
	}
	verifier, hasVerifier := c.eng.(engineImageVerifier)
	if hasVerifier {
		if err := verifier.verifyPinnedImageIdentity(pinned, checked.identity, platform); err != nil {
			return imageIdentity{}, err
		}
	}
	if !requestedImageIdentitiesCompatible(pinned, checked.identity) {
		return imageIdentity{}, fmt.Errorf("%w: pinned reference %s changed before run", ErrImageIdentityMismatch, pinned.reference)
	}
	if hasVerifier {
		return verifier.reconcileImageIdentity(pinned, checked.identity), nil
	}
	return pinned, nil
}

// verifyStrictCreatedImage closes the final addressability window for a
// backend with strict image identity. A pinned image reference can disappear
// or be replaced after the last pre-create inspect; the container's own
// inspect must therefore report the same root identity and, when known, the
// selected platform variant. Any mismatch is returned before the new
// container is exposed to the caller; Run/reuse then roll it back.
//
// inspected is an inspect that already verified the created generation.
// When nil, this function performs the inspect itself.
func verifyStrictCreatedImage(ctx context.Context, c *Container, expected imageIdentity, inspected *engineInfo) error {
	if !c.eng.capabilities().strictImageIdentity || !expected.pinned {
		return nil
	}
	info := inspected
	if info == nil {
		gen := c.dynamicGeneration()
		var err error
		info, err = c.inspectFresh(ctx)
		if err != nil {
			return fmt.Errorf("verify created image: %w", err)
		}
		if !c.nameInspect {
			// The post-create image verification is a fresh inspect of the
			// created generation. Publish it as the dynamic snapshot so wait
			// strategies can reuse its lifecycle state and endpoint data.
			c.storeDynamic(info, gen)
		}
	}
	actual := imageFromInfo(info)
	if !actual.pinned || !imageRootsCompatible(expected, actual) {
		return fmt.Errorf("%w: container created from a different image identity", ErrImageIdentityMismatch)
	}
	if expected.platform != "" {
		if actual.platform == "" || !platformMetadataCompatible(expected.platform, actual.platform) {
			return fmt.Errorf("%w: container created for a different platform", ErrImageIdentityMismatch)
		}
	}
	if expected.variantDigest != "" {
		variantDigest := actual.variantDigest
		if variantDigest == "" {
			imageReference := actual.reference
			if imageReference == "" {
				imageReference = expected.reference
			}
			checked, inspectErr := inspectImage(ctx, c.runner, c.eng, imageReference, actual.platform, opTimeouts{query: c.effectiveQueryTimeout(), probe: c.effectiveProbeTimeout()})
			if inspectErr != nil {
				return fmt.Errorf("verify created image variant: %w", inspectErr)
			}
			if !checked.found() || !checked.identity.pinned || !imageRootsCompatible(expected, checked.identity) {
				return fmt.Errorf("%w: container did not retain the requested image variant", ErrImageIdentityMismatch)
			}
			variantDigest = checked.identity.variantDigest
		}
		if !validImageDigest(variantDigest) || !strings.EqualFold(expected.variantDigest, variantDigest) {
			return fmt.Errorf("%w: container created from a different image variant", ErrImageIdentityMismatch)
		}
	}
	return nil
}

func imageRootsCompatible(a, b imageIdentity) bool {
	if !a.pinned || !b.pinned {
		return false
	}
	aID, aHasID := canonicalDockerImageID(a.id)
	bID, bHasID := canonicalDockerImageID(b.id)
	if aHasID || bHasID {
		return aHasID && bHasID && strings.EqualFold(aID, bID)
	}
	aroot, broot := a.rootDigest, b.rootDigest
	if aroot == "" {
		aroot = a.digest
	}
	if broot == "" {
		broot = b.digest
	}
	if !validImageDigest(aroot) || !validImageDigest(broot) || !strings.EqualFold(aroot, broot) {
		return false
	}
	if a.repository != "" && b.repository != "" {
		return imageRepositoriesCompatible(a.repository, b.repository)
	}
	abase, bbase := domain.ImageReferenceBase(a.reference), domain.ImageReferenceBase(b.reference)
	return abase != "" && bbase != "" && domain.ImageRepositoryPathsCompatible(abase, bbase)
}

// imageAddressMissing reports only a backend-confirmed absence. Other
// failures must remain visible to the caller and must never authorize a
// mutable-tag fallback.
func imageAddressMissing(eng engine, err error) bool {
	return imageMissingError(eng, err)
}

// imageMissingError applies the backend's not-found matcher without
// allowing a broad "not found" substring to hide permission, transport,
// or cancellation failures.
func imageMissingError(eng engine, err error) bool {
	if eng == nil || err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, ErrImageNotFound) {
		return true
	}
	var cliErr *cli.CLIError
	if !errors.As(err, &cliErr) {
		return false
	}
	// Delegate to the backend matcher, which is deliberately anchored to a
	// reason phrase. Do not search the whole stderr or CLIError.Error():
	// both include the requested image name, so a name such as
	// `permission-denied` or `not-found` must not change classification.
	return eng.imageMissing(err)
}

func (c *config) pinImage(image string, lookup imageLookupResult) (imageIdentity, error) {
	if lookup.availability == imageMismatch {
		return imageIdentity{}, fmt.Errorf("%w: %s", ErrImageIdentityMismatch, image)
	}
	identity := lookup.identity
	if lookup.availability == imageNotLocal {
		if !identity.pinned && c.canUseMutableFallback(image) {
			return mutableImageReference(image, identity), nil
		}
		return imageIdentity{}, fmt.Errorf("%w: %s (%s)", ErrImageIdentityNotLocal, image, lookup.notLocalReason())
	}
	// An unreadable result carries no identity, so it falls through the
	// unpinned path and fails closed unless the explicit compatibility
	// fallback applies.
	requestedDigest := domain.ImageDigest(image)
	if identity.pinned {
		if !imageIdentityIsVerified(identity) {
			return imageIdentity{}, fmt.Errorf("%w: %s (%s returned an identity without repository provenance or a verified local ID)", ErrImageIdentityUnavailable, image, c.eng.name())
		}
		if validImageDigest(requestedDigest) && !identityHasDigest(identity, requestedDigest) {
			return imageIdentity{}, fmt.Errorf("%w: %q changed during resolution: requested %s, inspected %s", ErrImageIdentityMismatch, image, requestedDigest, identity.digest)
		}
		return identity, nil
	}
	// A successful identity-less inspect on a backend with strict image
	// identity cannot establish that a caller-pinned digest is the local
	// image. Mutable tags remain
	// available through the explicit compatibility option below; pinned
	// inputs are verified by resolveInspectedImage before they can run.
	immutableRequest := domain.IsBareImageReference(image) || isRepositoryDigestReference(image)
	if c.pullPolicy == PullNever && c.eng.capabilities().strictImageIdentity && immutableRequest {
		return imageIdentity{}, fmt.Errorf("%w: %s (%s image inspect did not confirm the pinned identity)", ErrImageIdentityUnavailable, image, c.eng.name())
	}
	// A caller-supplied digest is usable only with repository provenance.
	// A bare sha256:... is Docker's image-ID syntax, not proof that the
	// requested image exists; only a parser that inspected a matching
	// verified local ID may use that form (handled above).
	if requestedDigest := domain.ImageDigest(image); validImageDigest(requestedDigest) && domain.ImageReferenceBase(image) != "" {
		return imageIdentity{reference: image, digest: requestedDigest, pinned: true}, nil
	}
	if c.canUseMutableFallback(image) {
		return mutableImageReference(image, identity), nil
	}
	return imageIdentity{}, fmt.Errorf("%w: %s (%s image inspect did not report a usable digest or verified local ID)", ErrImageIdentityUnavailable, image, c.eng.name())
}

// imageIdentityIsVerified rejects a digest-shaped identity that has no
// repository provenance and no verified backend image ID.
func imageIdentityIsVerified(identity imageIdentity) bool {
	if !identity.pinned || !imageRE.MatchString(identity.reference) {
		return false
	}
	if imageID, ok := canonicalDockerImageID(identity.id); ok {
		return strings.EqualFold(identity.reference, imageID) || domain.ImageReferenceBase(identity.reference) != ""
	}
	root := identity.rootDigest
	if root == "" {
		root = identity.digest
	}
	return validImageDigest(root) && domain.ImageReferenceBase(identity.reference) != ""
}

func identityHasDigest(identity imageIdentity, requested string) bool {
	if !validImageDigest(requested) {
		return true
	}
	for _, candidate := range []string{identity.digest, identity.rootDigest, identity.variantDigest} {
		if validImageDigest(candidate) && strings.EqualFold(candidate, requested) {
			return true
		}
	}
	return false
}

func (c *config) canUseMutableFallback(image string) bool {
	return c.allowMutableImageTag && !domain.IsBareImageReference(image) && !strings.Contains(image, "@")
}

func mutableImageReference(image string, identity imageIdentity) imageIdentity {
	identity.reference = image
	identity.pinned = false
	identity.appleSynthetic = false
	return identity
}

// opTimeouts carries the optional query and probe budgets for an image
// operation. A zero query uses the package default; a zero probe leaves
// error classification without a probe budget.
type opTimeouts struct {
	query time.Duration
	probe time.Duration
}

func inspectImage(ctx context.Context, r cli.Runner, eng engine, image, platform string, timeouts opTimeouts) (imageLookupResult, error) {
	qTimeout := timeouts.query
	if qTimeout <= 0 {
		qTimeout = queryTimeout
	}
	qCtx, cancel := context.WithTimeout(ctx, qTimeout)
	defer cancel()
	args := eng.imageInspectArgs(image, platform)
	stdout, _, err := r.Run(qCtx, args...)
	if contextErr := commandContextError(qCtx, err); contextErr != nil {
		if ctx.Err() == nil && errors.Is(qCtx.Err(), context.DeadlineExceeded) && !cli.IsProbeConfigurationError(contextErr) {
			contextErr = imageQueryDeadlineError{contextErr}
		}
		return imageLookupResult{}, contextErr
	}
	if err != nil {
		if eng.imageMissingForTarget(err, image) || imageMissingError(eng, err) {
			return absentImage(), nil
		}
		return imageLookupResult{}, classifyErrorForWithProbe(ctx, r, err, eng, timeouts.probe, cli.CommandOperation(args), image)
	}
	return eng.parseImageIdentity(stdout, image, platform), nil
}

// imageExists reports whether the image (and requested platform
// variant, when set) is in the backend's store.
func imageExists(ctx context.Context, r cli.Runner, eng engine, image, platform string) (bool, error) {
	lookup, err := inspectImage(ctx, r, eng, image, platform, opTimeouts{})
	if err != nil {
		return false, err
	}
	// A known-different identity still proves the reference resolved in the
	// local store. Unreadable output and a not-local variant do not.
	switch lookup.availability {
	case imageAvailable, imageMismatch:
		return true, nil
	default:
		return false, nil
	}
}

// pullImage fetches the image (and requested platform variant, when
// set) through the backend CLI.
func pullImage(ctx context.Context, r cli.Runner, eng engine, image, platform string, timeouts opTimeouts) error {
	args := eng.pullImageArgs(image, platform)
	_, _, err := r.Run(ctx, args...)
	if err != nil {
		return classifyErrorForWithProbe(ctx, r, err, eng, timeouts.probe, cli.CommandOperation(args), image)
	}
	return nil
}

func (c *config) operationBudgetKey() string {
	return fmt.Sprintf("\x00query=%d;run=%d;probe=%d", c.effectiveQueryTimeout(), c.effectiveRunTimeout(), c.effectiveProbeTimeout())
}
