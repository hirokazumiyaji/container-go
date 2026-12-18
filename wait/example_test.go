package wait_test

import (
	"context"
	"net"
	"strconv"
	"time"

	container "github.com/hirokazumiyaji/container-go"
	"github.com/hirokazumiyaji/container-go/wait"
)

// Compile-only examples have no Output comment, so the generated test main
// does not reference them; keep them reachable for the deadcode check.
var _ = []func(){
	ExampleForExec,
	ExampleForExit,
	ExampleForFunc,
	ExampleForHealthcheck,
	ExampleForHTTP,
	ExampleForLog,
	ExampleForListeningPort,
	ExampleForExposedPort,
	ExampleForSQL,
	ExampleForAll,
	ExampleForAny,
}

// The examples in this package are compiled but not executed by go test
// because they need a container backend.

// ExampleForExec waits until a command succeeds inside the container.
func ExampleForExec() {
	ctx := context.Background()
	ctr, err := container.Run(ctx, "redis:7-alpine",
		container.WithWaitStrategy(wait.ForExec([]string{"redis-cli", "ping"})),
	)
	defer container.TerminateContainer(ctx, ctr)
	if err != nil {
		panic(err)
	}
}

// ExampleForExit waits for a one-shot container to stop with exit code 0.
func ExampleForExit() {
	ctx := context.Background()
	ctr, err := container.Run(ctx, "alpine:3.20",
		container.WithCmd("true"),
		container.WithWaitStrategy(wait.ForExit()),
	)
	defer container.TerminateContainer(ctx, ctr)
	if err != nil {
		panic(err)
	}
}

// ExampleForFunc waits until a caller-provided probe succeeds.
func ExampleForFunc() {
	ctx := context.Background()
	strategy := wait.ForFunc(func(ctx context.Context, target wait.Target) error {
		endpoint, err := target.Endpoint(ctx, "6379/tcp")
		if err != nil {
			return err
		}
		conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", endpoint)
		if err != nil {
			return err
		}
		return conn.Close()
	})
	ctr, err := container.Run(ctx, "redis:7-alpine",
		container.WithExposedPorts("6379/tcp"),
		container.WithWaitStrategy(strategy),
	)
	defer container.TerminateContainer(ctx, ctr)
	if err != nil {
		panic(err)
	}
}

// ExampleForHealthcheck waits for Docker's HEALTHCHECK to report healthy.
// Replace the placeholder image with one that defines a HEALTHCHECK; the
// Docker backend is required.
func ExampleForHealthcheck() {
	ctx := context.Background()
	ctr, err := container.Run(ctx, "example.com/app-with-healthcheck:1.0",
		container.WithWaitStrategy(wait.ForHealthcheck()),
	)
	defer container.TerminateContainer(ctx, ctr)
	if err != nil {
		panic(err)
	}
}

// ExampleForHTTP waits for an HTTP endpoint to return a 2xx response.
func ExampleForHTTP() {
	ctx := context.Background()
	ctr, err := container.Run(ctx, "nginx:alpine",
		container.WithExposedPorts("80/tcp"),
		container.WithWaitStrategy(wait.ForHTTP("/").WithPort("80/tcp")),
	)
	defer container.TerminateContainer(ctx, ctr)
	if err != nil {
		panic(err)
	}
}

// ExampleForLog waits for a pattern to appear in the container logs.
func ExampleForLog() {
	ctx := context.Background()
	ctr, err := container.Run(ctx, "redis:7-alpine",
		container.WithWaitStrategy(wait.ForLog("Ready to accept connections")),
	)
	defer container.TerminateContainer(ctx, ctr)
	if err != nil {
		panic(err)
	}
}

// ExampleForListeningPort waits for a declared container port to accept TCP
// connections.
func ExampleForListeningPort() {
	ctx := context.Background()
	ctr, err := container.Run(ctx, "redis:7-alpine",
		container.WithExposedPorts("6379/tcp"),
		container.WithWaitStrategy(
			wait.ForListeningPort("6379/tcp").WithStartupTimeout(30*time.Second),
		),
	)
	defer container.TerminateContainer(ctx, ctr)
	if err != nil {
		panic(err)
	}
}

// ExampleForExposedPort waits for the first port declared with
// WithExposedPorts.
func ExampleForExposedPort() {
	ctx := context.Background()
	ctr, err := container.Run(ctx, "redis:7-alpine",
		container.WithExposedPorts("6379/tcp"),
		container.WithWaitStrategy(wait.ForExposedPort()),
	)
	defer container.TerminateContainer(ctx, ctr)
	if err != nil {
		panic(err)
	}
}

// ExampleForSQL waits for a database/sql probe against a container port.
func ExampleForSQL() {
	// The caller must blank-import the database/sql driver passed by name
	// before calling Run, for example:
	//	_ "github.com/jackc/pgx/v5/stdlib"
	ctx := context.Background()
	dsn := func(host string, port int) string {
		return "postgres://postgres:example@" +
			net.JoinHostPort(host, strconv.Itoa(port)) + "/postgres?sslmode=disable"
	}
	ctr, err := container.Run(ctx, "postgres:17-alpine",
		container.WithEnv(map[string]string{"POSTGRES_PASSWORD": "example"}),
		container.WithExposedPorts("5432/tcp"),
		container.WithWaitStrategy(wait.ForSQL("5432/tcp", "pgx", dsn)),
	)
	defer container.TerminateContainer(ctx, ctr)
	if err != nil {
		panic(err)
	}
}

// ExampleForAll waits for every strategy in sequence.
func ExampleForAll() {
	ctx := context.Background()
	ctr, err := container.Run(ctx, "redis:7-alpine",
		container.WithExposedPorts("6379/tcp"),
		container.WithWaitStrategy(wait.ForAll(
			wait.ForLog("Ready to accept connections"),
			wait.ForListeningPort("6379/tcp"),
		).WithStartupTimeout(2*time.Minute)),
	)
	defer container.TerminateContainer(ctx, ctr)
	if err != nil {
		panic(err)
	}
}

// ExampleForAny waits for the first strategy that succeeds.
func ExampleForAny() {
	ctx := context.Background()
	ctr, err := container.Run(ctx, "redis:7-alpine",
		container.WithExposedPorts("6379/tcp"),
		container.WithWaitStrategy(wait.ForAny(
			wait.ForLog("Ready to accept connections"),
			wait.ForListeningPort("6379/tcp"),
		)),
	)
	defer container.TerminateContainer(ctx, ctr)
	if err != nil {
		panic(err)
	}
}
