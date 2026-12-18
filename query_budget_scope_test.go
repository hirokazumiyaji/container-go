package container

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

func TestPayloadAndLifecycleOperationsPreserveLongCallerDeadline(t *testing.T) {
	for name, operation := range map[string]struct {
		command string
		call    func(context.Context, *Container) error
	}{
		"copy": {"cp", func(ctx context.Context, c *Container) error {
			return c.CopyContentToContainer(ctx, []byte("payload"), "/tmp/payload", 0o600)
		}},
		"logs": {"logs", func(ctx context.Context, c *Container) error {
			stream, err := c.Logs(ctx)
			if stream != nil {
				_ = stream.Close()
			}
			return err
		}},
		"start":   {"start", func(ctx context.Context, c *Container) error { return c.Start(ctx) }},
		"stop":    {"stop", func(ctx context.Context, c *Container) error { return c.Stop(ctx, nil) }},
		"restart": {"stop", func(ctx context.Context, c *Container) error { return c.Restart(ctx, nil) }},
		"delete":  {"delete", func(ctx context.Context, c *Container) error { return c.Terminate(ctx) }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTestRunner()
			var observed time.Time
			runner := timeoutTestRunner(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
				if args[0] == operation.command {
					observed, _ = ctx.Deadline()
				}
				return f.Run(ctx, args...)
			})
			ctr := runTestContainer(t, runner, WithQueryTimeout(2*time.Second))
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			want, _ := ctx.Deadline()
			if err := operation.call(ctx, ctr); err != nil {
				t.Fatal(err)
			}
			if !observed.Equal(want) {
				t.Fatalf("%s deadline=%v, want caller deadline %v", operation.command, observed, want)
			}
		})
	}
}

func TestCreatedOwnershipRetryKeepsOperationBudget(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f)
	ctr.queryTimeout = 20 * time.Millisecond
	attempts := 0
	runner := timeoutTestRunner(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		if args[0] == "inspect" {
			attempts++
			if attempts == 1 {
				return nil, nil, errors.New("temporary busy")
			}
		}
		return f.Run(ctx, args...)
	})
	ctr.runner = runner
	cfg := newConfig()
	cfg.eng = appleEngine{}
	cfg.runner = runner
	cfg.queryTimeout = ctr.queryTimeout
	cfg.reusePollInterval = 40 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := verifyCreatedOwnership(ctx, ctr, cfg); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("inspect attempts=%d, want transient attempt followed by success", attempts)
	}
}

func TestTerminateKeepsSuccessfulDeleteAfterCancellation(t *testing.T) {
	f := newTestRunner()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deleted := false
	runner := timeoutTestRunner(func(runCtx context.Context, args ...string) ([]byte, []byte, error) {
		stdout, stderr, err := f.Run(runCtx, args...)
		if args[0] == "delete" {
			deleted = true
			cancel()
		}
		return stdout, stderr, err
	})
	ctr := runTestContainer(t, runner, WithLabels(map[string]string{"purpose": "delete-secret"}))
	ctr.pack().dynamic = &engineInfo{state: StateRunning}
	if err := ctr.Terminate(ctx); err != nil {
		t.Fatalf("successful delete returned %v", err)
	}
	if !deleted {
		t.Fatal("delete did not run")
	}
	if ctr.pack().dynamic != nil || ctr.diagnosticRedactorValue != nil {
		t.Fatal("successful termination retained dynamic or diagnostic state")
	}
}

func TestClientResolutionPreservesLongCallerDeadline(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "long-context")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	want, _ := ctx.Deadline()
	var observed time.Time
	runner := timeoutTestRunner(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		if args[0] == "context" {
			observed, _ = ctx.Deadline()
			return []byte(`[{"Name":"long-context","Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`), nil, nil
		}
		return nil, nil, nil
	})
	if _, err := NewClientContext(ctx, WithClientBackend("docker"), WithClientRunner(runner)); err != nil {
		t.Fatal(err)
	}
	if !observed.Equal(want) {
		t.Fatalf("resolution deadline=%v, want caller deadline=%v", observed, want)
	}
}

func TestStoppedReuseDeletePreservesCallerBudget(t *testing.T) {
	t.Parallel()
	cfg := newConfig()
	cfg.eng = appleEngine{}
	cfg.name = "shared"
	cfg.queryTimeout = 2 * time.Second
	var observed time.Time
	cfg.runner = timeoutTestRunner(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		if args[0] == "inspect" {
			return []byte(reuseInspectJSONForCreation("shared", "stopped", "redis:7-alpine", "0123456789abcdef")), nil, nil
		}
		if args[0] == "delete" {
			observed, _ = ctx.Deadline()
		}
		return nil, nil, nil
	})
	info := &engineInfo{state: StateStopped, labels: map[string]string{managedLabel: "true", reuseLabel: "true", creationLabel: "0123456789abcdef"}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	want, _ := ctx.Deadline()
	deleted, err := deleteReuseGenerationResult(ctx, cfg, info)
	if err != nil || !deleted {
		t.Fatalf("deleted=%v err=%v", deleted, err)
	}
	if !observed.Equal(want) {
		t.Fatalf("delete deadline=%v, want caller deadline=%v", observed, want)
	}
}

func TestPullResolutionPreservesLongCallerDeadline(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	want, _ := ctx.Deadline()
	var observed time.Time
	runner := timeoutTestRunner(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		if args[0] == "context" {
			observed, _ = ctx.Deadline()
			return []byte(`[{"Name":"default","Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`), nil, nil
		}
		return nil, nil, nil
	})
	if err := pullWith(ctx, runner, dockerEngine{}, "redis:7-alpine"); err != nil {
		t.Fatal(err)
	}
	if !observed.Equal(want) {
		t.Fatalf("resolution deadline=%v, want caller deadline=%v", observed, want)
	}
}

func TestReusePullRunDeadlineIsTerminal(t *testing.T) {
	for name, policy := range map[string]PullPolicy{"missing": PullMissing, "always": PullAlways} {
		t.Run(name, func(t *testing.T) {
			f := newTestRunner()
			pulls := 0
			runner := timeoutTestRunner(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
				if args[0] == "inspect" {
					return nil, nil, &cli.CLIError{Binary: "container", Args: args, ExitCode: 1, Stderr: `Error: notFound: "container not found: myctr"`}
				}
				if len(args) > 1 && args[0] == "image" && args[1] == "pull" {
					pulls++
					<-ctx.Done()
					return nil, nil, ctx.Err()
				}
				return f.Run(ctx, args...)
			})
			cfg := newConfig()
			cfg.eng = appleEngine{}
			cfg.runner = runner
			cfg.name = "myctr"
			cfg.pullPolicy = policy
			cfg.runTimeout = 10 * time.Millisecond
			cfg.reusePollInterval = time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			_, err := reuseEnsure(ctx, "redis:7-alpine", cfg)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err=%v, want run deadline", err)
			}
			if pulls != 1 {
				t.Fatalf("pulls=%d, want one terminal fetch", pulls)
			}
		})
	}
}

// TestRunTimeoutBoundsDockerPreflightQueries ensures WithRunTimeout starts
// before Docker checkConfig I/O. A short run budget plus a longer query
// timeout must leave context/network inspect with at most the run remaining
// time; an existing caller deadline and a shorter query timeout keep their
// precedence. Deadlines come from the fake runner — no daemon wait.
func TestRunTimeoutBoundsDockerPreflightQueries(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")

	const (
		runBudget   = time.Second
		queryBudget = 30 * time.Second
		networkName = "budget-net"
		contextName = "budget-ctx"
	)
	contextBody := `[{"Name":"` + contextName + `","Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`
	networkBody := `[{"Name":"` + networkName + `","Driver":"bridge","Internal":false,"Options":{}}]`

	t.Run("run budget caps long query timeout", func(t *testing.T) {
		var contextDeadline, networkDeadline time.Time
		base := &dockerRunner{fakeRunner: newDockerTestRunner()}
		base.imagePresent = true
		base.contextJSON = contextBody
		base.networkInspectJSON = []byte(networkBody)
		runner := timeoutTestRunner(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
			switch {
			case len(args) > 0 && args[0] == "context":
				contextDeadline, _ = ctx.Deadline()
			case len(args) > 1 && args[0] == "network" && args[1] == "inspect":
				networkDeadline, _ = ctx.Deadline()
			}
			return base.Run(ctx, args...)
		})

		start := time.Now()
		ctr, err := Run(context.Background(), "redis:7-alpine",
			WithName("myctr"),
			WithDockerContext(contextName),
			WithNetwork(networkName),
			WithExposedPorts("6379/tcp"),
			WithRunTimeout(runBudget),
			WithQueryTimeout(queryBudget),
			WithPullPolicy(PullNever),
			withRunner(runner),
			withEngine(dockerEngine{}),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		t.Cleanup(func() { _ = ctr.Terminate(context.Background()) })

		for name, deadline := range map[string]time.Time{
			"context inspect": contextDeadline,
			"network inspect": networkDeadline,
		} {
			if deadline.IsZero() {
				t.Fatalf("%s did not run", name)
			}
			remaining := deadline.Sub(start)
			if remaining > runBudget+50*time.Millisecond {
				t.Fatalf("%s deadline is %v away, want at most run budget %v (query timeout was %v)",
					name, remaining, runBudget, queryBudget)
			}
			if remaining < runBudget/2 {
				t.Fatalf("%s deadline is %v away, want roughly the run budget %v", name, remaining, runBudget)
			}
		}
	})

	t.Run("caller deadline wins over run timeout", func(t *testing.T) {
		callerBudget := 500 * time.Millisecond
		ctx, cancel := context.WithTimeout(context.Background(), callerBudget)
		defer cancel()
		want, _ := ctx.Deadline()

		var observed time.Time
		base := &dockerRunner{fakeRunner: newDockerTestRunner()}
		base.imagePresent = true
		base.contextJSON = contextBody
		runner := timeoutTestRunner(func(runCtx context.Context, args ...string) ([]byte, []byte, error) {
			if len(args) > 0 && args[0] == "context" {
				observed, _ = runCtx.Deadline()
			}
			return base.Run(runCtx, args...)
		})

		ctr, err := Run(ctx, "redis:7-alpine",
			WithName("myctr"),
			WithDockerContext(contextName),
			WithRunTimeout(time.Minute),
			WithPullPolicy(PullNever),
			withRunner(runner),
			withEngine(dockerEngine{}),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		t.Cleanup(func() { _ = ctr.Terminate(context.Background()) })
		if !observed.Equal(want) {
			t.Fatalf("context inspect deadline=%v, want caller deadline=%v", observed, want)
		}
	})

	t.Run("shorter query timeout wins over run budget", func(t *testing.T) {
		shortQuery := 200 * time.Millisecond
		var observed time.Time
		base := &dockerRunner{fakeRunner: newDockerTestRunner()}
		base.imagePresent = true
		base.contextJSON = contextBody
		runner := timeoutTestRunner(func(ctx context.Context, args ...string) ([]byte, []byte, error) {
			if len(args) > 0 && args[0] == "context" {
				observed, _ = ctx.Deadline()
			}
			return base.Run(ctx, args...)
		})

		start := time.Now()
		ctr, err := Run(context.Background(), "redis:7-alpine",
			WithName("myctr"),
			WithDockerContext(contextName),
			WithRunTimeout(time.Minute),
			WithQueryTimeout(shortQuery),
			WithPullPolicy(PullNever),
			withRunner(runner),
			withEngine(dockerEngine{}),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		t.Cleanup(func() { _ = ctr.Terminate(context.Background()) })
		if observed.IsZero() {
			t.Fatal("context inspect did not run")
		}
		remaining := observed.Sub(start)
		if remaining > shortQuery+50*time.Millisecond {
			t.Fatalf("context inspect deadline is %v away, want at most query timeout %v", remaining, shortQuery)
		}
		if remaining < shortQuery/2 {
			t.Fatalf("context inspect deadline is %v away, want roughly the query timeout %v", remaining, shortQuery)
		}
	})
}
