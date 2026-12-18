package container

import (
	"context"
	"fmt"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/domain"
)

// reuseCreatedStale reports whether a created reuse generation can no longer
// be expected to reach running. A backend-reported start failure (a non-zero
// exit code or Docker's State.Error) marks it immediately; otherwise it must
// outlive the startup grace period since its backend-reported creation time.
func reuseCreatedStale(info *engineInfo, now time.Time) bool {
	if info.state != StateCreated {
		return false
	}
	if info.stateError != "" || (info.exitCodeReported && info.exitCode != 0) {
		return true
	}
	return !info.createdAt.IsZero() && now.Sub(info.createdAt) > reuseCreatedStaleAfter
}

// reuseGenerationReplaceable reports whether a verified reuse generation may
// be deleted and recreated: it is stopped or it is a stale created generation.
func reuseGenerationReplaceable(info *engineInfo, now time.Time) bool {
	return info.state == StateStopped || reuseCreatedStale(info, now)
}

// deleteReuseGeneration removes a stopped or stale created reuse container
// only after a fresh ownership/state check. Docker binds the delete to the
// original immutable UID; Apple holds the cooperating-process name lock
// across the fresh inspect and delete. A same-generation running replacement
// is therefore never deleted.
func deleteReuseGeneration(ctx context.Context, cfg *config, info *engineInfo) error {
	_, err := deleteReuseGenerationResult(ctx, cfg, info)
	return err
}

func deleteReuseGenerationResult(ctx context.Context, cfg *config, info *engineInfo) (bool, error) {
	if info == nil {
		return false, fmt.Errorf("reuse %s: missing inspected container", cfg.name)
	}
	// A container carrying neither ownership marker is not a reuse
	// generation, so it is left untouched; pre-library Docker containers
	// can otherwise look like a stopped reuse result. Once either marker
	// is present the object claims ownership of this namespace, and a
	// partial claim fails closed instead of being silently skipped. This
	// helper is reached only after checkReuseOwnedIdentity or a create this
	// library owns, so skipping a markerless container changes no production
	// deletion path.
	if info.labels[managedLabel] != "true" && info.labels[reuseLabel] != "true" {
		return false, nil
	}
	expected := domain.OwnershipExpected{
		RequireManaged:  true,
		RequireReuse:    true,
		RequireCreation: true,
	}
	switch domain.VerifyOwnership(expected, ownershipObserved(info)) {
	case domain.OwnershipFailureNone:
	case domain.OwnershipFailureManaged:
		return false, fmt.Errorf("reuse %s: managed ownership label is missing", cfg.name)
	case domain.OwnershipFailureCreation:
		return false, fmt.Errorf("reuse %s: creation ownership label is missing or invalid", cfg.name)
	default:
		return false, nil
	}
	creation := info.labels[creationLabel]
	if !reuseGenerationReplaceable(info, time.Now()) {
		return false, nil
	}
	if cfg.eng.capabilities().immutableID && !validImmutableID(cfg.eng, info.uid) {
		return false, fmt.Errorf("reuse %s: stopped container has no verified immutable ID", cfg.name)
	}

	target := cfg.name
	guardCtx, cancel := withDefaultTimeout(ctx, cfg.effectiveQueryTimeout())
	defer cancel()
	unlock := func() {}
	if !requiresImmutableID(cfg.eng) {
		var err error
		unlock, err = lockName(guardCtx, cfg.name)
		if err != nil {
			return false, fmt.Errorf("reuse %s: lock name: %w", cfg.name, err)
		}
	}
	defer unlock()

	freshContainer := namedContainer(cfg, cfg.name)
	fresh, err := freshContainer.inspectFreshLocked(guardCtx)
	if isNotFoundFor(cfg.eng, err) {
		unregisterContainerReaper(cfg, cfg.name, creation, target)
		return false, nil
	}
	if err != nil {
		protectReuseReaper(cfg)
		return false, fmt.Errorf("reuse %s: verify reusable generation: %w", cfg.name, err)
	}
	if !sameReuseGeneration(info, fresh) {
		unregisterContainerReaper(cfg, cfg.name, creation, info.uid)
		return false, nil
	}
	if !reuseGenerationReplaceable(fresh, time.Now()) {
		protectReuseReaper(cfg)
		return false, nil
	}
	if cfg.eng.capabilities().immutableID {
		if !validImmutableID(cfg.eng, fresh.uid) || fresh.uid != info.uid {
			unregisterContainerReaper(cfg, cfg.name, creation, info.uid)
			return false, nil
		}
		target = info.uid
	} else if fresh.uid != "" {
		unregisterContainerReaper(cfg, cfg.name, creation, "")
		return false, fmt.Errorf("reuse %s: %s inspect returned an unexpected immutable ID", cfg.name, cfg.eng.name())
	}
	_, _, err = cfg.runner.Run(guardCtx, cfg.eng.deleteArgs(target)...)
	if err != nil && !isNotFoundFor(cfg.eng, err) {
		return false, fmt.Errorf("reuse %s: delete reusable generation: %w", cfg.name, err)
	}
	unregisterContainerReaper(cfg, cfg.name, creation, target)
	return true, nil
}

func sameReuseGeneration(before, after *engineInfo) bool {
	if before == nil || after == nil {
		return false
	}
	return domain.SameOwnershipLabels(before.labels, after.labels)
}
