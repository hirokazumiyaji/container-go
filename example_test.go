package container_test

import (
	"context"
	"net"
	"testing"

	container "github.com/hirokazumiyaji/container-go"
	"github.com/hirokazumiyaji/container-go/wait"
)

// Compile-only examples have no Output comment, so the generated test main
// does not reference them; keep them reachable for the deadcode check.
var _ = []func(){
	Example,
	ExampleRun,
	ExampleContainer_Endpoint,
	ExampleCleanup,
	ExampleWithReuse,
}

// Example shows the minimal test flow: run a container, register cleanup,
// and resolve a connection endpoint. The examples in this package are
// compiled but not executed by go test because they need a container backend.
func Example() {
	// Inside a test function:
	_ = func(t *testing.T) {
		ctx := context.Background()

		ctr, err := container.Run(ctx, "redis:7-alpine",
			container.WithExposedPorts("6379/tcp"),
			container.WithWaitStrategy(wait.ForListeningPort("6379/tcp")),
		)
		container.Cleanup(t, ctr) // nil-safe; removes the container at test end
		if err != nil {
			t.Fatal(err)
		}

		endpoint, err := ctr.Endpoint(ctx, "6379/tcp")
		if err != nil {
			t.Fatal(err)
		}
		// Connect your client to endpoint (for example "127.0.0.1:49153").
		_ = endpoint
	}
}

// ExampleRun creates and starts a container, waiting for its port to listen.
func ExampleRun() {
	ctx := context.Background()

	ctr, err := container.Run(ctx, "redis:7-alpine",
		container.WithExposedPorts("6379/tcp"),
		container.WithWaitStrategy(wait.ForListeningPort("6379/tcp")),
	)
	// In a test, call container.Cleanup(t, ctr) right after Run instead.
	defer container.TerminateContainer(ctx, ctr)
	if err != nil {
		panic(err)
	}
}

// ExampleContainer_Endpoint resolves an exposed container port to a dialable
// "host:port" address.
func ExampleContainer_Endpoint() {
	ctx := context.Background()

	ctr, err := container.Run(ctx, "redis:7-alpine",
		container.WithExposedPorts("6379/tcp"),
		container.WithWaitStrategy(wait.ForListeningPort("6379/tcp")),
	)
	defer container.TerminateContainer(ctx, ctr)
	if err != nil {
		panic(err)
	}

	endpoint, err := ctr.Endpoint(ctx, "6379/tcp")
	if err != nil {
		panic(err)
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", endpoint)
	if err != nil {
		panic(err)
	}
	conn.Close()
}

// ExampleCleanup registers container removal with testing.TB.Cleanup. Call
// Cleanup right after Run, before checking Run's error, so a failed Run still
// removes any container it created.
func ExampleCleanup() {
	// Inside a test function:
	_ = func(t *testing.T) {
		ctr, err := container.Run(context.Background(), "redis:7-alpine",
			container.WithExposedPorts("6379/tcp"),
			container.WithWaitStrategy(wait.ForListeningPort("6379/tcp")),
		)
		container.Cleanup(t, ctr) // nil-safe; removes the container at test end
		if err != nil {
			t.Fatal(err)
		}
	}
}

// ExampleWithReuse shares one container between Run calls that use the same
// name and compatible options. Cleanup leaves reused containers in place;
// terminate the shared container explicitly when nothing else needs it.
func ExampleWithReuse() {
	ctx := context.Background()
	run := func() (*container.Container, error) {
		return container.Run(ctx, "redis:7-alpine",
			container.WithName("redis-shared"),
			container.WithReuse(),
			container.WithExposedPorts("6379/tcp"),
			container.WithWaitStrategy(wait.ForListeningPort("6379/tcp")),
		)
	}

	first, err := run()
	if err != nil {
		panic(err)
	}
	second, err := run()
	if err != nil {
		panic(err)
	}
	if first.ID() != second.ID() {
		panic("WithReuse attached to a different container")
	}
	// Other processes may still use the shared container; only terminate it
	// when this test owns its teardown.
	if err := second.Terminate(ctx); err != nil {
		panic(err)
	}
}
