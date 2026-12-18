package container

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func assertPublicValidationError(t *testing.T, err error, option, field string, value any, message string) {
	t.Helper()
	if err == nil {
		t.Fatal("invalid input was accepted")
	}
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("error = %T %v, want *ValidationError", err, err)
	}
	if !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("error = %v, want ErrInvalidOption", err)
	}
	if validationErr.Option != option {
		t.Fatalf("validation option = %q, want %q", validationErr.Option, option)
	}
	if validationErr.Field != field {
		t.Fatalf("validation field = %q, want %q", validationErr.Field, field)
	}
	if !reflect.DeepEqual(validationErr.Value, value) {
		t.Fatalf("validation value = %#v, want %#v", validationErr.Value, value)
	}
	if err.Error() != message {
		t.Fatalf("error = %q, want %q", err, message)
	}
}

func assertRedactedMountValidationError(t *testing.T, err error, message string) {
	t.Helper()
	var validationErr *ValidationError
	if !errors.As(err, &validationErr) || validationErr.Option != "WithMounts" || validationErr.Field != "mount" {
		t.Fatalf("error = %v, want WithMounts mount validation", err)
	}
	if got, ok := validationErr.Value.(Mount); !ok || got.Source != "[REDACTED]" || got.Target != "[REDACTED]" {
		t.Fatalf("validation mount = %#v, want redacted source and target", validationErr.Value)
	}
	if err.Error() != message {
		t.Fatalf("error = %q, want %q", err, message)
	}
}

func TestCopyMethodsRejectInvalidContainerPathAsValidationError(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		option  string
		message string
		call    func(*Container, string) error
	}{
		{
			name:    "copy to",
			path:    "relative/path",
			option:  "CopyToContainer",
			message: `container path "relative/path" must be absolute`,
			call: func(c *Container, path string) error {
				return c.CopyToContainer(context.Background(), t.TempDir(), path)
			},
		},
		{
			name:    "copy from",
			path:    "relative/path",
			option:  "CopyFileFromContainer",
			message: `container path "relative/path" must be absolute`,
			call: func(c *Container, path string) error {
				rc, err := c.CopyFileFromContainer(context.Background(), path)
				if rc != nil {
					_ = rc.Close()
				}
				return err
			},
		},
		{
			name:    "copy to NUL",
			path:    "/bad\x00path",
			option:  "CopyToContainer",
			message: "must be valid UTF-8 without NUL bytes",
			call: func(c *Container, path string) error {
				return c.CopyToContainer(context.Background(), t.TempDir(), path)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newTestRunner()
			ctr := runTestContainer(t, f)
			f.calls = nil

			err := tt.call(ctr, tt.path)
			assertPublicValidationError(t, err, tt.option, "containerPath", tt.path, tt.message)
			if len(f.calls) != 0 {
				t.Fatalf("backend was called despite invalid path: %v", f.calls)
			}
		})
	}
}

func TestCopyToContainerRejectsInvalidHostPathBeforeBackend(t *testing.T) {
	tests := []struct {
		name    string
		host    string
		message string
	}{
		{name: "empty", host: "", message: "host path must not be empty"},
		{name: "nul", host: "bad\x00path", message: "host path must be valid UTF-8 without NUL bytes"},
		{name: "invalid UTF-8", host: "bad" + string([]byte{0xff}) + "path", message: "host path must be valid UTF-8 without NUL bytes"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newTestRunner()
			ctr := runTestContainer(t, f)
			f.calls = nil

			err := ctr.CopyToContainer(context.Background(), tt.host, "/tmp/dst")
			assertPublicValidationError(t, err, "CopyToContainer", "hostPath", tt.host, tt.message)
			if len(f.calls) != 0 {
				t.Fatalf("backend was called despite invalid host path: %v", f.calls)
			}
		})
	}
}

func TestCopyToContainerValidatesHostPathBeforeTarget(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f)
	// An invalid target makes verifiedOperationTarget fail; the host path
	// validation must still win because it runs before target resolution.
	ctr.creation = ""
	f.calls = nil

	err := ctr.CopyToContainer(context.Background(), "", "/tmp/dst")
	assertPublicValidationError(t, err, "CopyToContainer", "hostPath", "", "host path must not be empty")
	if len(f.calls) != 0 {
		t.Fatalf("backend was called despite invalid host path: %v", f.calls)
	}
}

func TestCopyFileFromContainerRejectsRootAndTrailingSlashAsValidationError(t *testing.T) {
	for _, path := range []string{"/", "/foo/", "/foo/bar/"} {
		t.Run(path, func(t *testing.T) {
			f := newTestRunner()
			ctr := runTestContainer(t, f)
			f.calls = nil

			rc, err := ctr.CopyFileFromContainer(context.Background(), path)
			if rc != nil {
				_ = rc.Close()
			}
			want := fmt.Sprintf("copy file from container %q: cannot copy directory or root as a single file", path)
			assertPublicValidationError(t, err, "CopyFileFromContainer", "containerPath", path, want)
			if len(f.calls) != 0 {
				t.Fatalf("backend was called despite invalid copy path: %v", f.calls)
			}
		})
	}
}

func TestCopyToContainerFilesystemErrorIsNotValidationError(t *testing.T) {
	f := newTestRunner()
	ctr := runTestContainer(t, f)
	f.calls = nil

	err := ctr.CopyToContainer(context.Background(), filepath.Join(t.TempDir(), "missing"), "/x")
	if err == nil {
		t.Fatal("missing host path was accepted")
	}
	if errors.Is(err, ErrInvalidOption) {
		t.Fatalf("error = %v, want filesystem error without validation wrapping", err)
	}
	var validationErr *ValidationError
	if errors.As(err, &validationErr) {
		t.Fatalf("error = %T, want no *ValidationError", err)
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want os.ErrNotExist", err)
	}
}

func TestCopyFileFromContainerFilesystemErrorIsNotValidationError(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	f := &cpRunner{
		fakeRunner:  newTestRunner(),
		fileContent: "data",
	}
	ctr := runCopyDockerTestContainer(t, f)
	f.calls = nil

	_, err := ctr.copyFileFromContainer(context.Background(), "/missing", copyOutHooks{
		openFile: func(string) (*os.File, error) { return nil, os.ErrNotExist },
	})
	if err == nil {
		t.Fatal("filesystem error was accepted")
	}
	if errors.Is(err, ErrInvalidOption) {
		t.Fatalf("error = %v, want filesystem error without validation wrapping", err)
	}
	var validationErr *ValidationError
	if errors.As(err, &validationErr) {
		t.Fatalf("error = %T, want no *ValidationError", err)
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want os.ErrNotExist", err)
	}
}

func TestMappedPortAndEndpointRejectInvalidPortAsValidationError(t *testing.T) {
	const port = "not-a-port"
	tests := []struct {
		name   string
		option string
		call   func(*Container) error
	}{
		{
			name:   "mapped port",
			option: "MappedPort",
			call: func(c *Container) error {
				_, err := c.MappedPort(context.Background(), port)
				return err
			},
		},
		{
			name:   "endpoint",
			option: "Endpoint",
			call: func(c *Container) error {
				_, err := c.Endpoint(context.Background(), port)
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newTestRunner()
			ctr := runTestContainer(t, f)
			f.calls = nil

			err := tt.call(ctr)
			message := fmt.Sprintf("invalid port %q: port must be 1-65535", port)
			assertPublicValidationError(t, err, tt.option, "port", port, message)
			if len(f.calls) != 0 {
				t.Fatalf("backend was called despite invalid port: %v", f.calls)
			}
		})
	}
}

func TestRunKeepsNameAndPortSpecValidationValues(t *testing.T) {
	tests := []struct {
		name       string
		optionName string
		option     Option
		value      string
		message    string
	}{
		{
			name:       "container name",
			optionName: "WithName",
			option:     WithName("bad name"),
			value:      "bad name",
			message:    `invalid container name "bad name"`,
		},
		{
			name:       "exposed port",
			optionName: "WithExposedPorts",
			option:     WithExposedPorts("http"),
			value:      "http",
			message:    `invalid port "http": port must be 1-65535`,
		},
		{
			name:       "published port",
			optionName: "WithPublishedPort",
			option:     WithPublishedPort("not-an-ip:80:8080/tcp"),
			value:      "not-an-ip:80:8080/tcp",
			message:    "invalid publish spec",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newTestRunner()
			_, err := Run(context.Background(), "redis:7-alpine", tt.option, withRunner(f), withEngine(appleEngine{}))
			if err == nil {
				t.Fatal("want validation error")
			}
			var validation *ValidationError
			if !errors.As(err, &validation) {
				t.Fatalf("error = %T %v, want *ValidationError", err, err)
			}
			if validation.Option != tt.optionName || validation.Value != tt.value {
				t.Fatalf("validation metadata = %#v, want %s/%q", validation, tt.optionName, tt.value)
			}
			got := err.Error()
			if !strings.Contains(got, tt.value) || !strings.Contains(got, tt.message) {
				t.Fatalf("error = %q, want value %q and message %q", got, tt.value, tt.message)
			}
			if len(f.calls) != 0 {
				t.Fatalf("backend was called for invalid option: %v", f.calls)
			}
		})
	}
}

func TestMappedPortAndEndpointLeaveUndeclaredPortErrorUnwrapped(t *testing.T) {
	const port = "5432/tcp"
	tests := []struct {
		name string
		call func(*Container) error
	}{
		{
			name: "mapped port",
			call: func(c *Container) error {
				_, err := c.MappedPort(context.Background(), port)
				return err
			},
		},
		{
			name: "endpoint",
			call: func(c *Container) error {
				_, err := c.Endpoint(context.Background(), port)
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newTestRunner()
			ctr := runTestContainer(t, f)
			f.calls = nil

			err := tt.call(ctr)
			if !errors.Is(err, ErrPortNotExposed) {
				t.Fatalf("error = %v, want ErrPortNotExposed", err)
			}
			if errors.Is(err, ErrInvalidOption) {
				t.Fatalf("error = %v, want no validation wrapping", err)
			}
			var validationErr *ValidationError
			if errors.As(err, &validationErr) {
				t.Fatalf("error = %T, want no *ValidationError", err)
			}
			if len(f.calls) != 0 {
				t.Fatalf("backend was called for undeclared port: %v", f.calls)
			}
		})
	}
}

func TestMountValidationPreservesLegacyDelimiterErrors(t *testing.T) {
	for _, bad := range []string{",", "=", "\x00"} {
		t.Run(fmt.Sprintf("source-%q", bad), func(t *testing.T) {
			mount := Mount{Type: MountBind, Source: "/host" + bad + "data", Target: "/data"}
			f := newTestRunner()
			_, err := Run(context.Background(), "redis:7-alpine",
				WithMounts(mount), withRunner(f), withEngine(appleEngine{}))
			want := `mount "[REDACTED]" -> "[REDACTED]": paths must not contain ',' or '='`
			assertRedactedMountValidationError(t, err, want)
			if len(f.calls) != 0 {
				t.Fatalf("backend was called despite invalid mount: %v", f.calls)
			}
		})
	}
}

func TestMountValidationRejectsCRLFSeparately(t *testing.T) {
	for _, bad := range []string{"\r", "\n"} {
		t.Run(fmt.Sprintf("source-%q", bad), func(t *testing.T) {
			mount := Mount{Type: MountBind, Source: "/host" + bad + "data", Target: "/data"}
			f := newTestRunner()
			_, err := Run(context.Background(), "redis:7-alpine",
				WithMounts(mount), withRunner(f), withEngine(appleEngine{}))
			want := `mount "[REDACTED]" -> "[REDACTED]": paths must not contain control characters`
			assertRedactedMountValidationError(t, err, want)
			if len(f.calls) != 0 {
				t.Fatalf("backend was called despite invalid mount: %v", f.calls)
			}
		})
	}
}
