//go:build integration

package container_test

import (
	"context"
	"errors"
	"io"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	container "github.com/hirokazumiyaji/container-go"
)

// assertIntegrationCopyOutRejectsSpecialFiles exercises the Docker-only
// copy-out safety contract; Apple is tested separately for fail-closed behavior.
// Windows may reject or skip materializing Unix links and FIFOs on the host,
// so those cases are skipped when the host cannot complete the copy safely.
func assertIntegrationCopyOutRejectsSpecialFiles(t *testing.T, ctx context.Context, ctr *container.Container) {
	t.Helper()

	// Unix socket and device-node behavior is covered by the Unix-only
	// copy_security_unix_test.go tests. Device creation is intentionally not
	// added to the image integration table because mknod permissions and
	// Windows representation vary by host.
	setup := []struct {
		name string
		cmd  string
		path string
	}{
		{name: "symlink", cmd: "ln -s /tmp/hello.txt /tmp/containergo-copy-link", path: "/tmp/containergo-copy-link"},
		{name: "fifo", cmd: "mkfifo /tmp/containergo-copy-fifo", path: "/tmp/containergo-copy-fifo"},
		{name: "directory", cmd: "mkdir /tmp/containergo-copy-dir", path: "/tmp/containergo-copy-dir"},
	}

	for _, tc := range setup {
		t.Run(tc.name, func(t *testing.T) {
			setupCtx, setupCancel := context.WithTimeout(ctx, 30*time.Second)
			code, out, err := ctr.Exec(setupCtx, []string{"sh", "-c", tc.cmd})
			if err != nil || code != 0 {
				var data []byte
				if out != nil {
					data, _ = io.ReadAll(out)
				}
				setupCancel()
				t.Fatalf("create %s: code=%d err=%v output=%q", tc.name, code, err, data)
			}
			setupCancel()

			copyCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			result := make(chan struct {
				rc  io.ReadCloser
				err error
			}, 1)
			go func() {
				rc, err := ctr.CopyFileFromContainer(copyCtx, tc.path)
				result <- struct {
					rc  io.ReadCloser
					err error
				}{rc: rc, err: err}
			}()

			select {
			case got := <-result:
				if got.rc != nil {
					_ = got.rc.Close()
					if got.err == nil {
						t.Fatalf("CopyFileFromContainer accepted %s", tc.name)
					}
					t.Fatalf("CopyFileFromContainer returned a reader with an error for %s: %v", tc.name, got.err)
				}
				if got.err == nil {
					t.Fatalf("CopyFileFromContainer accepted %s", tc.name)
				}
				// Docker's Windows archive extractor can omit a Unix
				// link/FIFO instead of materializing it. This is the only
				// copy-stage platform skip; all other errors must be typed.
				if runtime.GOOS == "windows" && (tc.name == "symlink" || tc.name == "fifo") && errors.Is(got.err, os.ErrNotExist) {
					t.Skipf("Windows host cannot represent or inspect Unix %s: %v", tc.name, got.err)
				}
				if !errors.Is(got.err, container.ErrCopyFileNotRegular) {
					t.Errorf("%s error = %v, want ErrCopyFileNotRegular", tc.name, got.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("CopyFileFromContainer blocked on %s", tc.name)
			}
		})
	}
}

// assertIntegrationCopyOutRejectsOversizedFile verifies that a real Docker
// CLI copy-out streams a tar header for a file above
// MaxCopyFileFromContainerSize and is rejected with the typed error.
func assertIntegrationCopyOutRejectsOversizedFile(t *testing.T, ctx context.Context, ctr *container.Container) {
	t.Helper()

	const bigPath = "/tmp/containergo-copy-big"
	setupCtx, setupCancel := context.WithTimeout(ctx, 30*time.Second)
	code, out, err := ctr.Exec(setupCtx, []string{
		"truncate", "-s", strconv.FormatInt(container.MaxCopyFileFromContainerSize+1, 10), bigPath,
	})
	if err != nil || code != 0 {
		var data []byte
		if out != nil {
			data, _ = io.ReadAll(out)
		}
		setupCancel()
		t.Fatalf("create oversized file: code=%d err=%v output=%q", code, err, data)
	}
	setupCancel()

	copyCtx, copyCancel := context.WithTimeout(ctx, 5*time.Second)
	defer copyCancel()
	rc, err := ctr.CopyFileFromContainer(copyCtx, bigPath)
	if rc != nil {
		_ = rc.Close()
		t.Fatalf("oversized copy returned a reader with error %v", err)
	}
	if !errors.Is(err, container.ErrCopyFileFromContainerTooLarge) {
		t.Fatalf("oversized copy error = %v, want ErrCopyFileFromContainerTooLarge", err)
	}

	cleanupCtx, cleanupCancel := context.WithTimeout(ctx, 10*time.Second)
	defer cleanupCancel()
	code, _, err = ctr.Exec(cleanupCtx, []string{"rm", "-f", bigPath})
	if err != nil || code != 0 {
		t.Fatalf("remove oversized file: code=%d err=%v", code, err)
	}
}
