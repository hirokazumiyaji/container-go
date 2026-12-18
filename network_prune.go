package container

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
	"github.com/hirokazumiyaji/container-go/internal/domain"
)

// networkPruneMinimumAge protects a network created by Client.NewNetwork from
// a concurrent prune between create and its first container attach. A brand
// new empty network has no attached endpoint and would otherwise be
// indistinguishable from a leaked one. The margin covers a slow image pull
// before the first container is created.
var networkPruneMinimumAge = 10 * time.Minute

// pruneNetworksWithConfigIgnoring removes managed user-defined networks that
// are unused. Backends without the network role (Apple Container) have no
// library-managed networks to reclaim, so the sweep is a no-op.
//
// ignoreContainers names container IDs already selected for removal by the
// container pass (including in a dry run), so they do not block the network
// reclaim that a real prune would perform.
func pruneNetworksWithConfigIgnoring(ctx context.Context, r cli.Runner, eng engine, cfg pruneConfig, ignoreContainers map[string]struct{}) (removed []string, resultErr error) {
	netEng, ok := eng.(engineNetworks)
	if !ok {
		return nil, nil
	}
	if cfg.timeout <= 0 {
		cfg.timeout = defaultPruneTimeout
	}
	if cfg.queryTimeout <= 0 {
		cfg.queryTimeout = queryTimeout
	}
	now := time.Now()
	if cfg.now != nil {
		now = cfg.now()
	}
	selection := pruneSelection{
		ages:   newPruneAgeFilter(cfg),
		labels: newPruneLabelFilter(cfg),
		dryRun: cfg.dryRun,
		now:    now,
	}
	redactor := pruneDiagnosticRedactor(eng, r, "", cfg.labels)
	defer func() { resultErr = cli.WithRedactor(resultErr, redactor) }()

	overallCtx, overallCancel := context.WithTimeout(ctx, cfg.timeout)
	defer overallCancel()
	listArgs := pruneListArgs(eng, netEng.networkListArgs(), cfg.labels)
	qCtx, qCancel := context.WithTimeout(overallCtx, cfg.queryTimeout)
	stdout, _, err := r.Run(qCtx, listArgs...)
	if contextErr := commandContextError(qCtx, err); contextErr != nil {
		qCancel()
		return nil, contextErr
	}
	qCancel()
	if err != nil {
		return nil, classifyError(overallCtx, r, err, eng)
	}
	var errs []error
	for _, target := range splitNonEmptyLines(stdout) {
		if overallCtx.Err() != nil {
			errs = append(errs, fmt.Errorf("prune: %w", overallCtx.Err()))
			return removed, errors.Join(errs...)
		}
		id, didRemove, err := pruneNetworkTarget(overallCtx, r, eng, netEng, target, selection, cfg.queryTimeout, ignoreContainers)
		if err != nil {
			errs = append(errs, err)
			if overallCtx.Err() != nil {
				errs = append(errs, fmt.Errorf("prune: %w", overallCtx.Err()))
				return removed, errors.Join(errs...)
			}
			// A per-network failure leaves that network in place; keep
			// checking the remaining candidates until the overall context
			// ends or the list is exhausted.
			continue
		}
		if didRemove {
			removed = append(removed, id)
		}
	}
	return removed, errors.Join(errs...)
}

// networkReferenceError reports that prune could not prove a candidate
// network unused. The network is left in place while other candidates are
// still checked, and the collected errors are returned with the removed IDs.
type networkReferenceError struct {
	network string
	err     error
}

func (e *networkReferenceError) Error() string {
	return fmt.Sprintf("prune network %s: check containers: %v", e.network, e.err)
}

func (e *networkReferenceError) Unwrap() error { return e.err }

func networkCandidateEligible(info *engineNetworkInfo, selection pruneSelection) bool {
	if info == nil || !domain.IsImmutableContainerID(info.id) || info.attachedContainers > 0 {
		return false
	}
	expected := domain.OwnershipExpected{RequireManaged: true, RequireCreation: true}
	if failure := domain.VerifyOwnership(expected, domain.OwnershipObserved{Labels: info.labels}); failure != domain.OwnershipFailureNone {
		return false
	}
	if !selection.labels.admits(info.labels) || !selection.ages.admits(info.createdAt) {
		return false
	}
	if !info.createdAt.IsZero() && networkPruneMinimumAge > 0 {
		now := selection.now
		if now.IsZero() {
			now = time.Now()
		}
		if now.Sub(info.createdAt) < networkPruneMinimumAge {
			return false
		}
	}
	return true
}

func pruneNetworkTarget(ctx context.Context, r cli.Runner, eng engine, netEng engineNetworks, target string, selection pruneSelection, timeout time.Duration, ignoreContainers map[string]struct{}) (string, bool, error) {
	if target == "" || (!networkNameRE.MatchString(target) && !domain.IsImmutableContainerID(target)) {
		return "", false, nil
	}
	inspectCtx, inspectCancel := context.WithTimeout(ctx, timeout)
	stdout, _, err := r.Run(inspectCtx, netEng.networkInspectArgs(target)...)
	if contextErr := commandContextError(inspectCtx, err); contextErr != nil {
		inspectCancel()
		return "", false, fmt.Errorf("prune network %s: verify before delete: %w", target, contextErr)
	}
	inspectCancel()
	if err != nil {
		if netEng.networkMissing(err) {
			if domain.IsImmutableContainerID(target) {
				unregisterNetworkReaper(eng, r, target, "", "")
			}
			return "", false, nil
		}
		return "", false, fmt.Errorf("prune network %s: verify before delete: %w", target, classifyError(ctx, r, err, eng))
	}
	info, err := netEng.parseNetworkInspect(stdout, target)
	if err != nil {
		return "", false, fmt.Errorf("prune network %s: verify before delete: %w", target, err)
	}
	if !networkCandidateEligible(info, selection) {
		return "", false, nil
	}
	referenceName := info.name
	if referenceName == "" {
		referenceName = info.id
	}
	referenced, err := networkReferencedByContainer(ctx, r, eng, netEng, referenceName, ignoreContainers, timeout)
	if err != nil {
		// A failed reference query cannot prove the network is unused. Leave
		// this network for a later sweep without aborting other candidates;
		// the caller collects and returns this error.
		return "", false, &networkReferenceError{network: info.id, err: err}
	}
	if referenced {
		return "", false, nil
	}
	if selection.dryRun {
		return info.id, true, nil
	}
	delCtx, delCancel := context.WithTimeout(ctx, timeout)
	_, _, err = r.Run(delCtx, netEng.networkRemoveArgs(info.id)...)
	if err != nil {
		if contextErr := commandContextError(delCtx, err); contextErr != nil {
			delCancel()
			return "", false, fmt.Errorf("prune network %s: %w", info.id, contextErr)
		}
		delCancel()
		if netEng.networkMissing(err) {
			unregisterNetworkReaper(eng, r, info.id, info.name, info.labels[creationLabel])
			return "", false, nil
		}
		// A network that gained an endpoint between inspect and removal is
		// not eligible; leave it and its reaper record for a later sweep.
		if netEng.networkInUse(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("prune network %s: %w", info.id, classifyError(ctx, r, err, eng))
	}
	delCancel()
	unregisterNetworkReaper(eng, r, info.id, info.name, info.labels[creationLabel])
	return info.id, true, nil
}

// networkReferencedByContainer reports whether any remaining container refers
// to the network. The name-filtered container list includes created
// containers whose network endpoint is not attached yet (a network-ID filter
// would miss those). Containers already selected for removal are ignored so a
// dry run reports the same network candidates as a real prune.
func networkReferencedByContainer(ctx context.Context, r cli.Runner, eng engine, netEng engineNetworks, name string, ignoreContainers map[string]struct{}, timeout time.Duration) (bool, error) {
	refCtx, refCancel := context.WithTimeout(ctx, timeout)
	defer refCancel()
	stdout, _, err := r.Run(refCtx, netEng.networkContainerReferencesArgs(name)...)
	if contextErr := commandContextError(refCtx, err); contextErr != nil {
		return false, contextErr
	}
	if err != nil {
		return false, classifyError(ctx, r, err, eng)
	}
	for _, id := range splitNonEmptyLines(stdout) {
		if _, ok := ignoreContainers[id]; ok {
			continue
		}
		return true, nil
	}
	return false, nil
}
