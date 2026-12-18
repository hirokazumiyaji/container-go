package container

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/internal/domain"
)

// keepContainers reports whether CONTAINERGO_KEEP=1 disables all
// automatic cleanup (for debugging).
func keepContainers() bool {
	return os.Getenv("CONTAINERGO_KEEP") == "1"
}

// TerminateContainer removes the container. It is nil-safe so it can be
// deferred before the error check on Run. Shared WithReuse handles are
// left alone; call ctr.Terminate explicitly to remove a reused container.
// The caller's context bounds the complete operation, including the Apple
// name-lock wait. Cleanup and StrictCleanup bound teardown to 30 seconds by
// default.
func TerminateContainer(ctx context.Context, ctr *Container) error {
	if ctr == nil || keepContainers() || ctr.reused {
		return nil
	}
	return ctr.Terminate(ctx)
}

type cleanupTB interface {
	Helper()
	Cleanup(func())
	Logf(string, ...any)
	Errorf(string, ...any)
}

func registerCleanup(tb cleanupTB, ctr *Container, strict bool) {
	tb.Helper()
	tb.Cleanup(func() {
		// Bound the complete teardown, including waiting for another
		// process' name lock, so a stuck peer cannot stall test cleanup.
		ctx, cancel := context.WithTimeout(context.Background(), terminateTimeout)
		defer cancel()
		if err := TerminateContainer(ctx, ctr); err != nil {
			if strict {
				tb.Errorf("container-go: cleanup %s left the container behind: %v", ctr.ID(), err)
				return
			}
			tb.Logf("container-go: cleanup %s: %v", ctr.ID(), err)
		}
	})
}

// Cleanup registers container removal via tb.Cleanup. It is nil-safe,
// so call it right after Run, before checking Run's error.
//
// A removal failure is logged rather than reported, so an existing test that
// does not care about teardown is not turned red by an unrelated backend
// problem. Use StrictCleanup when a leftover container should fail the test.
func Cleanup(tb testing.TB, ctr *Container) {
	tb.Helper()
	registerCleanup(tb, ctr, false)
}

// StrictCleanup registers container removal like Cleanup, but reports a
// removal failure as a test failure instead of logging it. A container that
// outlives its test is a leak, and a green run would otherwise hide it.
// It is nil-safe and otherwise has the same reuse and CONTAINERGO_KEEP
// behavior as Cleanup.
func StrictCleanup(tb testing.TB, ctr *Container) {
	tb.Helper()
	registerCleanup(tb, ctr, true)
}

// PruneOption configures Prune and PruneReuseGroup operations.
type PruneOption func(*pruneConfig) error

type pruneConfig struct {
	timeout      time.Duration
	queryTimeout time.Duration
	parallelism  int
	runner       Runner
	binary       string
	olderThan    time.Duration
	labels       map[string]string
	dryRun       bool
	now          func() time.Time
}

const defaultPruneParallelism = 4

var defaultPruneTimeout = 5 * time.Minute

// WithPruneTimeout sets an overall timeout for the prune operation.
// When omitted, the operation uses a 5-minute timeout unless the caller's
// context already has an earlier deadline.
func WithPruneTimeout(d time.Duration) PruneOption {
	return func(c *pruneConfig) error {
		if d <= 0 {
			return validationErrorf("WithPruneTimeout", d, "timeout must be positive")
		}
		c.timeout = d
		return nil
	}
}

// WithPruneQueryTimeout sets the timeout for listing candidates and for each
// candidate's verification and deletion, including the Apple name-lock wait.
// The default is 30 seconds; Client
// operations inherit WithClientQueryTimeout. The overall prune deadline still applies.
func WithPruneQueryTimeout(d time.Duration) PruneOption {
	return func(c *pruneConfig) error {
		if d <= 0 {
			return validationErrorf("WithPruneQueryTimeout", d, "timeout must be positive")
		}
		c.queryTimeout = d
		return nil
	}
}

// WithPruneOlderThan limits Prune and PruneReuseGroup to candidates the
// backend reports as created before now-d. A non-positive duration is
// rejected. Candidates whose creation time is unknown are retained rather
// than treated as old enough. The Docker network sweep in Prune applies the
// same cutoff to network creation time; networks newer than the default
// 10-minute minimum age are retained even when no older-than cutoff is set.
// Ordinary Prune removes only stopped and created managed containers, so a
// running leftover remains in place.
func WithPruneOlderThan(d time.Duration) PruneOption {
	return func(c *pruneConfig) error {
		if d <= 0 {
			return validationErrorf("WithPruneOlderThan", d, "age must be positive")
		}
		c.olderThan = d
		return nil
	}
}

// WithPruneLabel limits Prune and PruneReuseGroup to containers carrying the
// given label, and limits the Docker network sweep in Prune to networks
// carrying it. A non-empty value requires an exact match; an empty value
// requires only that the key is present. Repeated options require every label.
// Docker applies the filter in its list queries; Apple Container filters the
// listed candidates client-side. The filter is rechecked against the verified
// candidate before deletion.
func WithPruneLabel(key, value string) PruneOption {
	return func(c *pruneConfig) error {
		if len(key) > 128 || !labelKeyRE.MatchString(key) {
			return newValidationErrorWithField("WithPruneLabel", "key", key, fmt.Errorf("invalid label key %q", key))
		}
		if len(key)+len(value)+1 > 4096 {
			return newValidationErrorWithField("WithPruneLabel", "value", nil,
				fmt.Errorf("label %q: key=value exceeds 4096 bytes", key))
		}
		if strings.ContainsAny(value, "\x00") {
			return newValidationErrorWithField("WithPruneLabel", "value", nil,
				fmt.Errorf("label %q: value must not contain NUL", key))
		}
		if c.labels == nil {
			c.labels = map[string]string{}
		}
		c.labels[key] = value
		return nil
	}
}

// WithPruneDryRun makes Prune and PruneReuseGroup verify and report the
// containers and managed Docker networks they would remove without deleting
// any of them. The returned IDs are the candidates that passed the same
// ownership, state, age, label, and network-reference checks as a real prune.
// Reaper registrations are not changed.
func WithPruneDryRun() PruneOption {
	return func(c *pruneConfig) error {
		c.dryRun = true
		return nil
	}
}

// WithPruneParallelism sets the worker pool size for concurrent container
// deletions during prune. When omitted, 4 concurrent deletions are used; a
// non-positive value is rejected.
func WithPruneParallelism(n int) PruneOption {
	return func(c *pruneConfig) error {
		if n <= 0 {
			return validationErrorf("WithPruneParallelism", n, "parallelism must be positive")
		}
		c.parallelism = n
		return nil
	}
}

// WithPruneRunner sets the runner used for Prune or PruneReuseGroup. Only a
// *ExecRunner is copied when a binary override applies; a custom Runner that
// implements SetBinary, including a type embedding ExecRunner, is rewritten in
// place and must not be shared by concurrent operations.
func WithPruneRunner(r Runner) PruneOption {
	return func(c *pruneConfig) error {
		if runnerIsNil(r) {
			return validationErrorf("WithPruneRunner", nil, "runner must not be nil")
		}
		c.runner = r
		c.runner = runnerWithBinary(c.runner, c.binary)
		return nil
	}
}

// WithPruneBinary sets the executable name or path for the container CLI
// during Prune or PruneReuseGroup. Only a *ExecRunner is copied when the
// override applies; a custom Runner that implements SetBinary, including a
// type embedding ExecRunner, is rewritten in place and must not be shared by
// concurrent operations.
func WithPruneBinary(path string) PruneOption {
	return func(c *pruneConfig) error {
		if path == "" {
			return validationErrorf("WithPruneBinary", path, "binary path must not be empty")
		}
		if strings.ContainsRune(path, 0) || strings.ContainsAny(path, "\r\n") {
			return validationErrorf("WithPruneBinary", path, "invalid binary path %q", path)
		}
		c.binary = path
		c.runner = runnerWithBinary(c.runner, path)
		return nil
	}
}

// runnerFor returns the runner these options select, falling back to a new
// ExecRunner for the engine's default CLI and target environment.
func (c pruneConfig) runnerFor(eng engine) Runner {
	return effectiveRunner(c.runner, c.binary, eng)
}

// parsePruneOptions applies opts over the prune defaults. name labels the
// entry point for a nil option, matching Run and Exec.
func parsePruneOptions(name string, opts []PruneOption) (pruneConfig, error) {
	cfg := pruneConfig{
		timeout:     defaultPruneTimeout,
		parallelism: defaultPruneParallelism,
		now:         time.Now,
	}
	for i, opt := range opts {
		if opt == nil {
			return pruneConfig{}, validationErrorf(name, i, "option %d is nil", i)
		}
		if err := opt(&cfg); err != nil {
			return pruneConfig{}, err
		}
	}
	return cfg, nil
}

// Prune removes stopped and created containers created by this library, from
// any session. On Docker it then removes managed user-defined networks that
// have no attached endpoints, are not referenced by any remaining container,
// and are older than the 10-minute minimum prune age. Containers selected for
// removal by the same pass do not block the network sweep, so dry-run IDs
// match a real prune. A per-network inspect, reference, or remove failure
// skips only that network and its error is returned joined with the removed
// IDs while other candidates are still checked; the sweep stops only when the
// overall prune context ends. PruneOption values such as
// WithPruneTimeout, WithPruneOlderThan, WithPruneLabel, and WithPruneDryRun
// apply to containers and, where applicable, to the Docker network sweep. It
// returns the IDs of the containers and networks it removed, or the IDs a dry
// run would remove. The package-level function uses the process backend and
// has no Docker target options; use Client.Prune with WithClientDockerHost or
// WithClientDockerContext to select a target.
func Prune(ctx context.Context, opts ...PruneOption) ([]string, error) {
	cfg, err := parsePruneOptions("Prune", opts)
	if err != nil {
		return nil, safePublicError(err)
	}
	eng, err := detectEngine()
	if err != nil {
		return nil, safePublicError(err)
	}
	overallCtx, overallCancel := context.WithTimeout(ctx, cfg.timeout)
	defer overallCancel()
	runner, eng, err := cfg.prepareTarget(overallCtx, eng, "")
	if err != nil {
		return nil, err
	}
	return pruneWithConfig(overallCtx, runner, eng, cfg)
}

func pruneWith(ctx context.Context, r cli.Runner, eng engine, opts ...PruneOption) ([]string, error) {
	cfg, err := parsePruneOptions("prune", opts)
	if err != nil {
		return nil, safePublicError(err)
	}
	return pruneWithConfig(ctx, r, eng, cfg)
}

func pruneWithConfig(ctx context.Context, r cli.Runner, eng engine, cfg pruneConfig) ([]string, error) {
	if cfg.timeout <= 0 {
		cfg.timeout = defaultPruneTimeout
	}
	overallCtx, cancel := context.WithTimeout(ctx, cfg.timeout)
	defer cancel()
	removed, err := pruneListedWithGroupConfig(overallCtx, r, eng, eng.listArgs(), func(data []byte) ([]string, map[string]pruneCandidate, error) {
		return eng.parsePruneListed(data, "")
	}, "prune", "", cfg)
	// A failed container prune still leaves independent managed networks to
	// reclaim. Skip the network sweep only when the shared overall budget is
	// already exhausted or cancelled.
	if overallCtx.Err() == nil {
		ignoredContainers := make(map[string]struct{}, len(removed))
		for _, id := range removed {
			ignoredContainers[id] = struct{}{}
		}
		netRemoved, netErr := pruneNetworksWithConfigIgnoring(overallCtx, r, eng, cfg, ignoredContainers)
		removed = append(removed, netRemoved...)
		err = errors.Join(err, netErr)
	}
	return removed, err
}

type pruneCandidate struct {
	id        string
	labels    map[string]string
	creation  string
	createdAt time.Time
	state     State
}

// pruneLabelFilter requires every requested label. A requested empty value
// matches any value as long as the key exists, mirroring Docker's
// `--filter label=key` presence form.
type pruneLabelFilter map[string]string

func newPruneLabelFilter(cfg pruneConfig) pruneLabelFilter {
	if len(cfg.labels) == 0 {
		return nil
	}
	filter := make(pruneLabelFilter, len(cfg.labels))
	for key, value := range cfg.labels {
		filter[key] = value
	}
	return filter
}

func (f pruneLabelFilter) admits(labels map[string]string) bool {
	for key, value := range f {
		got, ok := labels[key]
		if !ok {
			return false
		}
		if value != "" && got != value {
			return false
		}
	}
	return true
}

// pruneListArgs adds daemon-side label filters for backends whose list command
// supports them. Other backends filter listed candidates from inspect metadata.
func pruneListArgs(eng engine, args []string, labels map[string]string) []string {
	if !eng.capabilities().pruneLabelListFilter || len(labels) == 0 {
		return args
	}
	filtered := append([]string(nil), args...)
	for _, key := range sortedKeys(labels) {
		value := labels[key]
		filter := "label=" + key
		if value != "" {
			filter += "=" + value
		}
		filtered = append(filtered, "--filter", filter)
	}
	return filtered
}

// pruneSelection carries the filters and the dry-run policy through the
// candidate paths. Keeping them together avoids growing the candidate
// signatures for each new prune option.
type pruneSelection struct {
	ages   pruneAgeFilter
	labels pruneLabelFilter
	dryRun bool
	// now is the network sweep's evaluation time. It is set once so the
	// minimum-age guard and age filter agree within a prune.
	now time.Time
}

// pruneAgeFilter limits a prune run to candidates whose backend creation
// time is strictly before cutoff. A zero creation time is unknown and is
// never admitted: a missing timestamp is not evidence that a container is
// old enough to delete.
type pruneAgeFilter struct {
	active bool
	cutoff time.Time
}

func newPruneAgeFilter(cfg pruneConfig) pruneAgeFilter {
	if cfg.olderThan <= 0 {
		return pruneAgeFilter{}
	}
	now := cfg.now
	if now == nil {
		now = time.Now
	}
	return pruneAgeFilter{active: true, cutoff: now().Add(-cfg.olderThan)}
}

func (f pruneAgeFilter) admits(createdAt time.Time) bool {
	if !f.active {
		return true
	}
	return !createdAt.IsZero() && createdAt.Before(f.cutoff)
}

// pruneListed lists candidates and removes each still-current candidate.
// Apple candidates carry list-time ownership/state metadata and are
// revalidated while the per-name lock is held before a name is deleted.
//
//nolint:unparam // errKind names the operation in diagnostics; prune is the only caller today
func pruneListed(ctx context.Context, r cli.Runner, eng engine, listArgs []string, parse func([]byte) ([]string, error), errKind string, opts ...PruneOption) ([]string, error) {
	cfg, err := parsePruneOptions(errKind, opts)
	if err != nil {
		return nil, safePublicError(err)
	}
	return pruneListedWithGroupConfig(ctx, r, eng, listArgs, func(data []byte) ([]string, map[string]pruneCandidate, error) {
		ids, err := parse(data)
		if err != nil {
			return nil, nil, err
		}
		_, listed, err := eng.parsePruneListed(data, "")
		return ids, listed, err
	}, errKind, "", cfg)
}

// pruneListParse decodes one prune list response into the identifiers the
// delete path addresses and, for name-addressed backends, their list-time
// metadata. Backends that need both return them from a single decode.
type pruneListParse func([]byte) ([]string, map[string]pruneCandidate, error)

func pruneListedWithGroupConfig(ctx context.Context, r cli.Runner, eng engine, listArgs []string, parse pruneListParse, errKind, reuseGroup string, cfg pruneConfig) (removedIDs []string, resultErr error) {
	// Parsed entry points always supply positive defaults. Keep this helper
	// fail-safe for direct internal callers: zero parallelism would silently
	// remove nothing, and a non-positive timeout would expire immediately.
	if cfg.parallelism < 1 {
		cfg.parallelism = 1
	}
	if cfg.timeout <= 0 {
		cfg.timeout = defaultPruneTimeout
	}
	if cfg.queryTimeout <= 0 {
		cfg.queryTimeout = queryTimeout
	}
	ages := newPruneAgeFilter(cfg)
	selection := pruneSelection{
		ages:   ages,
		labels: newPruneLabelFilter(cfg),
		dryRun: cfg.dryRun,
	}
	listArgs = pruneListArgs(eng, listArgs, cfg.labels)

	redactor := pruneDiagnosticRedactor(eng, r, reuseGroup, cfg.labels)
	defer func() { resultErr = cli.WithRedactor(resultErr, redactor) }()
	overallCtx, overallCancel := context.WithTimeout(ctx, cfg.timeout)
	defer overallCancel()

	qCtx, cancel := context.WithTimeout(overallCtx, cfg.queryTimeout)
	defer cancel()
	stdout, _, err := r.Run(qCtx, listArgs...)
	if contextErr := commandContextError(qCtx, err); contextErr != nil {
		return nil, contextErr
	}
	if err != nil {
		return nil, classifyError(overallCtx, r, err, eng)
	}
	ids, listed, err := parse(stdout)
	if contextErr := commandContextError(qCtx, err); contextErr != nil {
		return nil, contextErr
	}
	if err != nil {
		return nil, err
	}

	if len(ids) == 0 {
		return nil, nil
	}

	// parsePruneOptions rejects a non-positive parallelism, so cfg.parallelism
	// is always at least one here.
	concurrency := cfg.parallelism
	if len(ids) < concurrency {
		concurrency = len(ids)
	}

	type pruneJob struct {
		index int
		id    string
	}

	jobs := make(chan pruneJob, len(ids))
	for i, id := range ids {
		jobs <- pruneJob{index: i, id: id}
	}
	close(jobs)

	var (
		wg          sync.WaitGroup
		mu          sync.Mutex
		didRemoveAt = make([]bool, len(ids))
		errAt       = make([]error, len(ids))
		attemptedAt = make([]bool, len(ids))
	)

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				if overallCtx.Err() != nil {
					return
				}
				var didRemove bool
				var opErr error
				if eng.capabilities().pruneCandidateMetadata {
					candidate, ok := listed[job.id]
					if !ok {
						opErr = fmt.Errorf("%s %s: list candidate metadata missing", errKind, job.id)
					} else {
						didRemove, opErr = pruneNamedCandidateWithMetadata(overallCtx, r, eng, candidate, errKind, reuseGroup, selection, cfg.queryTimeout)
					}
				} else {
					didRemove, opErr = pruneIDAddressedCandidate(overallCtx, r, eng, job.id, errKind, reuseGroup, selection, cfg.queryTimeout)
				}
				mu.Lock()
				attemptedAt[job.index] = true
				didRemoveAt[job.index] = didRemove
				errAt[job.index] = opErr
				mu.Unlock()
			}
		}()
	}

	wg.Wait()

	var removed []string
	var errs []error
	for i, id := range ids {
		if didRemoveAt[i] {
			removed = append(removed, id)
		}
		if errAt[i] != nil {
			errs = append(errs, errAt[i])
		}
	}

	if overallCtx.Err() != nil {
		unattempted := 0
		for i := range ids {
			if !attemptedAt[i] {
				unattempted++
			}
		}
		// Only remaining work makes the overall deadline a failure. When every
		// candidate was attempted, the per-candidate results already say what
		// happened, and a deadline that expired after the last one completed
		// must not turn a fully applied prune into an error.
		if unattempted > 0 {
			errs = append(errs, fmt.Errorf("%s: %d container(s) remaining: %w", errKind, unattempted, overallCtx.Err()))
		}
	}

	return removed, errors.Join(errs...)
}

func pruneIDAddressedCandidate(ctx context.Context, r cli.Runner, eng engine, id, errKind, reuseGroup string, selection pruneSelection, timeout time.Duration) (bool, error) {
	if !domain.IsImmutableContainerID(id) {
		return false, nil
	}
	// Verification and deletion share one budget so a hung inspect cannot
	// consume the overall prune deadline before deletion is attempted.
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	inspectContainer := &Container{id: id, runner: r, eng: eng, sync: &lockPack{uid: id}, queryTimeout: timeout}
	fresh, err := inspectContainer.inspectFresh(ctx)
	if contextErr := commandContextError(ctx, err); contextErr != nil {
		return false, fmt.Errorf("%s %s: verify before delete: %w", errKind, id, contextErr)
	}
	if isNotFoundFor(eng, err) {
		unregisterContainerReaper(&config{runner: r, eng: eng}, "", "", id)
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%s %s: verify before delete: %w", errKind, id, err)
	}
	candidate := pruneCandidate{
		id:        id,
		labels:    fresh.labels,
		creation:  fresh.labels[creationLabel],
		createdAt: fresh.createdAt,
		state:     fresh.state,
	}
	if !pruneCandidateEligible(candidate, reuseGroup) || !selection.labels.admits(candidate.labels) || !selection.ages.admits(candidate.createdAt) {
		// In particular, ordinary prune never force-deletes a candidate
		// that became running after the daemon-side list.
		return false, nil
	}
	if selection.dryRun {
		return true, nil
	}
	deleteArgs := pruneDeleteArgs(eng, id, reuseGroup)
	stdout, _, err := r.Run(ctx, deleteArgs...)
	if err != nil {
		if contextErr := commandContextError(ctx, err); contextErr != nil {
			return false, fmt.Errorf("%s %s: %w", errKind, id, contextErr)
		}
	}
	if err != nil && !isNotFoundForOperation(eng, err, cli.CommandOperation(deleteArgs), id) {
		if reuseGroup == "" {
			skip, absent, raceErr := pruneDeleteRace(ctx, eng, inspectContainer.inspectFresh)
			if raceErr != nil {
				return false, fmt.Errorf("%s %s: %w", errKind, id, errors.Join(err, raceErr))
			}
			if skip {
				if absent {
					unregisterContainerReaper(&config{runner: r, eng: eng, name: fresh.name, creation: candidate.creation}, fresh.name, candidate.creation, id)
				}
				return false, nil
			}
		}
		return false, fmt.Errorf("%s %s: %w", errKind, id, err)
	}
	unregisterContainerReaper(&config{runner: r, eng: eng, name: fresh.name, creation: candidate.creation}, fresh.name, candidate.creation, id)
	return err == nil && (reuseGroup == "" || strings.TrimSpace(string(stdout)) != ""), nil
}

func pruneCandidateEligible(candidate pruneCandidate, reuseGroup string) bool {
	if candidate.id == "" || (!nameRE.MatchString(candidate.id) && !domain.IsImmutableContainerID(candidate.id)) ||
		candidate.state == "" || candidate.state == StateUnknown {
		return false
	}
	expected := domain.OwnershipExpected{RequireManaged: true, RequireCreation: true}
	if reuseGroup != "" {
		expected.RequireReuse = true
		expected.ReuseGroup = reuseGroup
	}
	if failure := domain.VerifyOwnership(expected, domain.OwnershipObserved{Labels: candidate.labels}); failure != domain.OwnershipFailureNone {
		return false
	}
	if reuseGroup == "" {
		return candidate.state == StateStopped || candidate.state == StateCreated
	}
	// A group label alone does not prove that an object is a reusable
	// generation owned by this library. Settled running/stopped/created
	// generations are eligible; transitional states remain untouched.
	return candidate.state == StateRunning || candidate.state == StateStopped || candidate.state == StateCreated
}

func pruneCandidateStillCurrent(candidate pruneCandidate, fresh *engineInfo, reuseGroup string) bool {
	if fresh == nil {
		return false
	}
	freshCandidate := pruneCandidate{
		id:       candidate.id,
		labels:   fresh.labels,
		creation: fresh.labels[creationLabel],
		state:    fresh.state,
	}
	if !pruneCandidateEligible(freshCandidate, reuseGroup) || freshCandidate.state != candidate.state || freshCandidate.creation != candidate.creation {
		return false
	}
	// Compare ownership-bearing labels captured at list time. This catches
	// a replacement that reuses the name/generation but changes the object
	// selected by the list query.
	return domain.SameOwnershipLabels(candidate.labels, fresh.labels)
}

func pruneNamedCandidateWithMetadata(ctx context.Context, r cli.Runner, eng engine, candidate pruneCandidate, errKind, reuseGroup string, selection pruneSelection, timeout time.Duration) (bool, error) {
	if !eng.capabilities().pruneCandidateMetadata || !pruneCandidateEligible(candidate, reuseGroup) || !selection.labels.admits(candidate.labels) {
		return false, nil
	}
	// The list-time timestamp can keep a known-recent candidate from taking
	// the name lock at all. Unknown list metadata is checked again against
	// the fresh inspect below.
	if selection.ages.active && !candidate.createdAt.IsZero() && !selection.ages.admits(candidate.createdAt) {
		return false, nil
	}
	guardCtx, guardCancel := context.WithTimeout(ctx, timeout)
	defer guardCancel()
	unlock, err := lockName(guardCtx, candidate.id)
	if err != nil {
		return false, fmt.Errorf("%s %s: lock name: %w", errKind, candidate.id, err)
	}
	defer unlock()

	inspectContainer := &Container{id: candidate.id, runner: r, eng: eng, nameInspect: true, queryTimeout: timeout}
	fresh, err := inspectContainer.inspectFreshLocked(guardCtx)
	if contextErr := commandContextError(guardCtx, err); contextErr != nil {
		return false, fmt.Errorf("%s %s: verify before delete: %w", errKind, candidate.id, contextErr)
	}
	if isNotFoundFor(eng, err) {
		unregisterContainerReaper(&config{runner: r, eng: eng, name: candidate.id, creation: candidate.creation}, candidate.id, candidate.creation, "")
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%s %s: verify before delete: %w", errKind, candidate.id, err)
	}
	if !pruneCandidateStillCurrent(candidate, fresh, reuseGroup) || fresh.uid != "" ||
		!selection.labels.admits(fresh.labels) || !selection.ages.admits(fresh.createdAt) {
		return false, nil
	}
	if selection.dryRun {
		return true, nil
	}
	deleteArgs := pruneDeleteArgs(eng, candidate.id, reuseGroup)
	_, _, err = r.Run(guardCtx, deleteArgs...)
	if err != nil {
		if contextErr := commandContextError(guardCtx, err); contextErr != nil {
			return false, fmt.Errorf("%s %s: %w", errKind, candidate.id, contextErr)
		}
	}
	if err != nil && !isNotFoundForOperation(eng, err, cli.CommandOperation(deleteArgs), candidate.id) {
		if reuseGroup == "" {
			skip, absent, raceErr := pruneDeleteRace(guardCtx, eng, inspectContainer.inspectFreshLocked)
			if raceErr != nil {
				return false, fmt.Errorf("%s %s: %w", errKind, candidate.id, errors.Join(err, raceErr))
			}
			if skip {
				if absent {
					unregisterContainerReaper(&config{runner: r, eng: eng, name: candidate.id, creation: candidate.creation}, candidate.id, candidate.creation, "")
				}
				return false, nil
			}
		}
		return false, fmt.Errorf("%s %s: %w", errKind, candidate.id, err)
	}
	unregisterContainerReaper(&config{runner: r, eng: eng, name: candidate.id, creation: candidate.creation}, candidate.id, candidate.creation, "")
	return err == nil, nil
}

func pruneDeleteArgs(eng engine, id, reuseGroup string) []string {
	args := eng.deleteArgs(id)
	if reuseGroup == "" {
		args = slices.DeleteFunc(args, func(arg string) bool { return arg == "--force" })
	}
	return args
}

func pruneDeleteRace(ctx context.Context, eng engine, inspect func(context.Context) (*engineInfo, error)) (skip, absent bool, err error) {
	current, inspectErr := inspect(ctx)
	if contextErr := commandContextError(ctx, inspectErr); contextErr != nil {
		return false, false, contextErr
	}
	if isNotFoundFor(eng, inspectErr) {
		return true, true, nil
	}
	if inspectErr != nil {
		return false, false, inspectErr
	}
	switch current.state {
	case StateRunning, StateRestarting, StatePaused:
		return true, false, nil
	default:
		return false, false, nil
	}
}

func pruneDiagnosticRedactor(eng engine, runner cli.Runner, reuseGroup string, labels map[string]string) *cli.Redactor {
	cfg := &config{eng: eng, reuseGroup: reuseGroup}
	values := cfg.diagnosticValues()
	boundaryValues := cfg.diagnosticBoundaryValues()
	// A WithPruneLabel value can be echoed by the backend in a filter or
	// verification error, so it is registered the same way a WithLabels
	// value is.
	for _, label := range labels {
		values = append(values, label)
	}
	if target := eng.target(); target != nil {
		runnerValues, runnerBoundary := target.runnerDiagnosticValues(runner)
		for _, value := range runnerValues {
			if len(value) <= cli.MaxStreamOverlap && cli.StreamValueFits(value) {
				values = append(values, value)
			}
		}
		// Boundary values are intentionally not filtered by the stream window
		// above. They only extend redaction and a boundary value that never
		// appears changes nothing, so keeping them can never weaken redaction.
		boundaryValues = append(boundaryValues, runnerBoundary...)
	}
	return cli.NewHashedContextRedactor(values...).WithBoundaryValues(boundaryValues...).WithShortBoundaryValues()
}

func (cfg pruneConfig) prepareTarget(ctx context.Context, eng engine, reuseGroup string) (Runner, engine, error) {
	runner := cfg.runnerFor(eng)
	resolved, err := preparedPruneTarget(ctx, eng, runner, cfg.timeout)
	if err != nil {
		return nil, nil, cli.WithRedactor(err, pruneDiagnosticRedactor(eng, runner, reuseGroup, cfg.labels))
	}
	return runner, resolved, nil
}
