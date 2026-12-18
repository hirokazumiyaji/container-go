// Package container provides a testcontainers-style API for running
// throwaway containers from Go tests.
//
// It shells out to a backend CLI and depends only on the Go standard
// library plus golang.org/x/sys, which supplies the platform syscall,
// ACL, and process primitives. Two backends are supported: Apple Container
// (github.com/apple/container) on macOS 26+ Apple Silicon (`container
// system start`), and Docker on Linux, Windows, and macOS (`docker`,
// selected with CONTAINERGO_BACKEND=docker).
//
// # Quickstart
//
// Run a container from a test, register its removal with [Cleanup] right
// after [Run], and resolve a connection address with [Container.Endpoint]:
//
//	func TestRedis(t *testing.T) {
//		ctx := context.Background()
//		ctr, err := container.Run(ctx, "redis:7-alpine",
//			container.WithExposedPorts("6379/tcp"),
//			container.WithWaitStrategy(wait.ForListeningPort("6379/tcp")),
//		)
//		container.Cleanup(t, ctr) // nil-safe; removes the container at test end
//		if err != nil {
//			t.Fatal(err)
//		}
//		endpoint, err := ctr.Endpoint(ctx, "6379/tcp")
//		if err != nil {
//			t.Fatal(err)
//		}
//		// Connect your client to endpoint (for example "127.0.0.1:49153").
//		_ = endpoint
//	}
//
// See the Example functions in this package and the wait package for more
// usage. See README.md for backend selection, environment validation, and
// endpoint differences.
//
// # Backends
//
// Apple Container is the default on macOS; Docker is the default on other
// platforms. On Windows, secret environment files for [WithEnv] and
// [WithExecEnv] are stored under a current-logon-only DACL. A bind mount
// against a remote Docker daemon is rejected with [ErrUnsupportedCapability]
// because the daemon resolves the source path on its own host.
//
// # Watchdog reaper
//
// The watchdog reaper is a self-executed Go child on every supported
// platform: it reclaims Docker containers by immutable ID, including the ID
// an inspect reports for a name-addressed create, and decodes inspect output
// in memory without /bin/sh. On Windows it is held in a Job Object with every
// process it starts, so stopping it tears down that tree; the loop starts no
// backend command before EOF, so this is defense in depth. The job is not
// configured to terminate the reaper when the parent's handle closes, so the
// watchdog outlives the parent to reap. A build that cannot re-execute itself
// (for example -buildmode=c-shared or c-archive, a setuid/setgid Unix binary,
// or build information that does not name this module) has no reaper:
// registration is a no-op rather than falling back to a shell, so
// abnormal-exit cleanup relies on explicit cleanup and Prune. See
// docs/design.md for the reaper design.
package container
