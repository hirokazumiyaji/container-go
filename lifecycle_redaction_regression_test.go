package container

import (
	"context"
	"testing"
)

func TestPublicReadAndLifecycleMethodsRedactHandleSecrets(t *testing.T) {
	const secret = "public-operation-label-secret-530"
	ctx := context.Background()

	type operation struct {
		failPrefix string
		call       func(*Container) error
	}

	appleOps := map[string]operation{
		"State": func() operation {
			return operation{"inspect", func(c *Container) error { _, err := c.State(ctx); return err }}
		}(),
		"Inspect": func() operation {
			return operation{"inspect", func(c *Container) error { _, err := c.Inspect(ctx); return err }}
		}(),
		"Host": func() operation {
			return operation{"inspect", func(c *Container) error { _, err := c.Host(ctx); return err }}
		}(),
		"MappedPort": func() operation {
			return operation{"inspect", func(c *Container) error { _, err := c.MappedPort(ctx, "6379/tcp"); return err }}
		}(),
		"Wait": func() operation {
			return operation{"inspect", func(c *Container) error { _, err := c.Wait(ctx); return err }}
		}(),
		"Start":     {"start", func(c *Container) error { return c.Start(ctx) }},
		"Stop":      {"stop", func(c *Container) error { return c.Stop(ctx, nil) }},
		"Restart":   {"stop", func(c *Container) error { return c.Restart(ctx, nil) }},
		"Kill":      {"kill", func(c *Container) error { return c.Kill(ctx, "SIGKILL") }},
		"Terminate": {"delete", func(c *Container) error { return c.Terminate(ctx) }},
	}
	for name, op := range appleOps {
		t.Run("apple/"+name, func(t *testing.T) {
			f := newTestRunner()
			ctr := runTestContainer(t, f,
				WithExposedPorts("6379/tcp"),
				WithLabels(map[string]string{"purpose": secret}),
			)
			ctr.clearDynamic()
			f.failPrefix = op.failPrefix
			f.failStderr = op.failPrefix + " failed for token " + secret
			assertRedactedCLIError(t, op.call(ctr), secret)
		})
	}

	dockerOps := map[string]operation{
		"State": func() operation {
			return operation{"inspect", func(c *Container) error { _, err := c.State(ctx); return err }}
		}(),
		"Inspect": func() operation {
			return operation{"inspect", func(c *Container) error { _, err := c.Inspect(ctx); return err }}
		}(),
		"Host": func() operation {
			return operation{"inspect", func(c *Container) error { _, err := c.Host(ctx); return err }}
		}(),
		"MappedPort": func() operation {
			return operation{"inspect", func(c *Container) error { _, err := c.MappedPort(ctx, "6379/tcp"); return err }}
		}(),
		"Wait": func() operation {
			return operation{"inspect", func(c *Container) error { _, err := c.Wait(ctx); return err }}
		}(),
		"Start":     {"start", func(c *Container) error { return c.Start(ctx) }},
		"Stop":      {"stop", func(c *Container) error { return c.Stop(ctx, nil) }},
		"Restart":   {"restart", func(c *Container) error { return c.Restart(ctx, nil) }},
		"Kill":      {"kill", func(c *Container) error { return c.Kill(ctx, "SIGKILL") }},
		"Pause":     {"pause", func(c *Container) error { return c.Pause(ctx) }},
		"Unpause":   {"unpause", func(c *Container) error { return c.Unpause(ctx) }},
		"Terminate": {"rm", func(c *Container) error { return c.Terminate(ctx) }},
	}
	for name, op := range dockerOps {
		t.Run("docker/"+name, func(t *testing.T) {
			f := newDockerTestRunner()
			ctr := runTestContainer(t, f,
				withEngine(dockerEngine{}),
				WithExposedPorts("6379/tcp"),
				WithLabels(map[string]string{"purpose": secret}),
			)
			ctr.clearDynamic()
			f.failPrefix = op.failPrefix
			f.failStderr = op.failPrefix + " failed for token " + secret
			assertRedactedCLIError(t, op.call(ctr), secret)
		})
	}
}
