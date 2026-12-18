package bench

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	ibench "github.com/hirokazumiyaji/container-go/internal/bench"
	tc "github.com/testcontainers/testcontainers-go"
)

func tcTerminateCleanup(t *testing.T, containers ...tc.Container) func() {
	t.Helper()
	return func() {
		for _, ctr := range containers {
			if ctr == nil {
				continue
			}
			if err := ctr.Terminate(context.Background()); err != nil {
				t.Logf("terminate: %v", err)
			}
		}
	}
}

// verifyTestcontainersRyuk proves the running reaper is the pinned image.
// The reference it was started from may be the mutable tag the dependency
// requests or the pinned reference, so acceptance is decided by content: the
// container identity, the image ID behind that reference, and the repository
// digest all have to be the pinned ones.
func verifyTestcontainersRyuk(b ibench.Backend, sessionID string) error {
	if b.ContainerInspect == nil || b.ImageID == nil || b.ImageDigest == nil {
		return fmt.Errorf("Docker reaper identity operations are required for the benchmark")
	}
	name := "reaper_" + sessionID
	identity, err := b.ContainerInspect(name)
	if err != nil {
		return fmt.Errorf("inspect testcontainers reaper %q: %w", name, err)
	}
	if identity.ID == "" || identity.ImageID == "" {
		return fmt.Errorf("testcontainers reaper %q has no container or image identity", name)
	}
	if identity.Name != name {
		return fmt.Errorf("testcontainers reaper name = %q, want %q", identity.Name, name)
	}
	if !validRyukImageReference(identity.ImageReference) {
		return fmt.Errorf("testcontainers reaper image = %q, want %q", identity.ImageReference, strings.Join(testcontainersRyukImageReferences, " or "))
	}
	if identity.Labels["org.testcontainers.sessionId"] != sessionID ||
		identity.Labels["org.testcontainers.reaper"] != "true" ||
		identity.Labels["org.testcontainers.ryuk"] != "true" {
		return fmt.Errorf("testcontainers reaper labels do not match the generated session")
	}
	currentImageID, err := b.ImageID(identity.ImageReference)
	if err != nil {
		return fmt.Errorf("inspect current Ryuk image identity: %w", err)
	}
	if currentImageID != identity.ImageID {
		return fmt.Errorf("reaper image ID = %q, current tag image ID = %q", identity.ImageID, currentImageID)
	}
	return verifyTestcontainersRyukDigest(b, identity.ImageReference)
}

func verifyTestcontainersRyukDigest(b ibench.Backend, image string) error {
	if b.ImageDigest == nil {
		return fmt.Errorf("Ryuk image digest operation is required")
	}
	digest, err := b.ImageDigest(image)
	if err != nil {
		return fmt.Errorf("verify Ryuk image: %w", err)
	}
	if digest != ibench.TestcontainersRyukImageDigest {
		return fmt.Errorf("Ryuk image digest = %q, want %q", digest, ibench.TestcontainersRyukImageDigest)
	}
	return nil
}

// runTestcontainersMulti keeps cleanup outside the measured region while
// retaining a partial container returned alongside a failed create/start.
func runTestcontainersMulti(t *testing.T, create func() (tc.Container, error)) (func(), error) {
	var containers []tc.Container
	for range 5 {
		ctr, err := create()
		if ctr != nil {
			containers = append(containers, ctr)
		}
		if err != nil {
			return tcTerminateCleanup(t, containers...), err
		}
	}
	return tcTerminateCleanup(t, containers...), nil
}

type partialTestcontainersContainer struct {
	tc.Container
	terminateCalls int
}

func (c *partialTestcontainersContainer) Terminate(context.Context, ...tc.TerminateOption) error {
	c.terminateCalls++
	return nil
}

func TestRunTestcontainersMultiCleansPartialHandleOnError(t *testing.T) {
	previous := &partialTestcontainersContainer{}
	partial := &partialTestcontainersContainer{}
	createErr := errors.New("create failed")
	calls := 0

	cleanup, err := runTestcontainersMulti(t, func() (tc.Container, error) {
		calls++
		if calls == 1 {
			return previous, nil
		}
		return partial, createErr
	})
	if !errors.Is(err, createErr) {
		t.Fatalf("error = %v, want %v", err, createErr)
	}
	if cleanup == nil {
		t.Fatal("multi scenario returned nil cleanup")
	}
	cleanup()

	if previous.terminateCalls != 1 {
		t.Fatalf("previous terminate calls = %d, want 1", previous.terminateCalls)
	}
	if partial.terminateCalls != 1 {
		t.Fatalf("partial terminate calls = %d, want 1", partial.terminateCalls)
	}
}
