//go:build darwin || freebsd || linux || netbsd || openbsd

package container

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

func TestCopyFileFromContainerRejectsFIFOWithoutOpeningIt(t *testing.T) {
	copyStagingTestRoot(t)

	archive := tarTestArchive(t, tarTestEntry{header: tar.Header{
		Name:     "fifo",
		Typeflag: tar.TypeFifo,
	}})
	f := &cpRunner{
		fakeRunner: newTestRunner(),
		tarStream:  archive,
	}
	ctr := runCopyDockerTestContainer(t, f)

	result := make(chan error, 1)
	go func() {
		_, err := ctr.CopyFileFromContainer(context.Background(), "/container/fifo")
		result <- err
	}()

	select {
	case err := <-result:
		if err == nil {
			t.Fatal("FIFO was accepted")
		}
		if !errors.Is(err, ErrCopyFileNotRegular) {
			t.Errorf("FIFO error = %v, want ErrCopyFileNotRegular", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CopyFileFromContainer blocked while opening a FIFO")
	}
}

func TestCopyFileFromContainerHonorsCanceledContextBeforeOpen(t *testing.T) {
	f := &cpRunner{fakeRunner: newTestRunner()}
	ctr := runCopyDockerTestContainer(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := make(chan error, 1)
	go func() {
		_, err := ctr.CopyFileFromContainer(ctx, "/container/fifo")
		result <- err
	}()

	select {
	case err := <-result:
		if err == nil {
			t.Fatal("canceled copy unexpectedly succeeded")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("canceled copy error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled copy blocked while opening a FIFO")
	}
}

type cancelAfterCopyRunner struct {
	*cpRunner
	cancel context.CancelFunc
}

func (r *cancelAfterCopyRunner) Run(ctx context.Context, args ...string) ([]byte, []byte, error) {
	stdout, stderr, err := r.cpRunner.Run(ctx, args...)
	if err == nil && len(args) > 0 && args[0] == "cp" {
		r.cancel()
	}
	return stdout, stderr, err
}

func (r *cancelAfterCopyRunner) RunTo(ctx context.Context, stdout, stderr io.Writer, args ...string) (cli.OutputStats, error) {
	out, errOut, err := r.cpRunner.Run(ctx, args...)
	stats, writeErr := writeTestRunnerOutput(stdout, stderr, out, errOut, err)
	if writeErr == nil && len(args) > 0 && args[0] == "cp" {
		r.cancel()
	}
	return stats, writeErr
}

func TestCopyFileFromContainerHonorsCancellationAfterCopy(t *testing.T) {
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &cpRunner{
		fakeRunner:  newTestRunner(),
		fileContent: "data",
	}
	runner := &cancelAfterCopyRunner{cpRunner: f, cancel: cancel}
	ctr := runCopyDockerTestContainer(t, runner)

	result := make(chan struct {
		rc  io.ReadCloser
		err error
	}, 1)
	go func() {
		rc, err := ctr.CopyFileFromContainer(ctx, "/container/fifo")
		result <- struct {
			rc  io.ReadCloser
			err error
		}{rc: rc, err: err}
	}()

	select {
	case got := <-result:
		if got.rc != nil {
			_ = got.rc.Close()
			t.Fatal("canceled copy returned a reader")
		}
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("canceled copy error = %v, want context.Canceled", got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled copy blocked while opening a FIFO after copy")
	}

	call := f.callWith("cp")
	if len(call) < 3 || call[2] != "-" {
		t.Fatalf("copy call = %v", call)
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after cancellation", after, before)
	}
}

func TestCopyFileFromContainerRejectsUnixSocket(t *testing.T) {
	archive := tarTestArchive(t, tarTestEntry{header: tar.Header{
		Name:     "socket",
		Typeflag: 's',
	}})
	f := &cpRunner{
		fakeRunner: newTestRunner(),
		tarStream:  archive,
	}
	ctr := runCopyDockerTestContainer(t, f)

	rc, err := ctr.CopyFileFromContainer(context.Background(), "/container/socket")
	if rc != nil {
		_ = rc.Close()
		t.Fatal("Unix socket returned a reader")
	}
	if err == nil {
		t.Fatal("Unix socket was accepted")
	}
	if !errors.Is(err, ErrCopyFileNotRegular) {
		t.Errorf("Unix socket error = %v, want ErrCopyFileNotRegular", err)
	}
}

func TestCopyFileFromContainerRejectsDeviceTarEntry(t *testing.T) {
	archive := tarTestArchive(t, tarTestEntry{header: tar.Header{
		Name:     "device",
		Typeflag: tar.TypeChar,
	}})
	f := &cpRunner{
		fakeRunner: newTestRunner(),
		tarStream:  archive,
	}
	ctr := runCopyDockerTestContainer(t, f)

	rc, err := ctr.CopyFileFromContainer(context.Background(), "/container/device")
	if rc != nil {
		_ = rc.Close()
		t.Fatal("device node returned a reader")
	}
	if err == nil {
		t.Fatal("device node was accepted")
	}
	if !errors.Is(err, ErrCopyFileNotRegular) {
		t.Errorf("device error = %v, want ErrCopyFileNotRegular", err)
	}
}

func TestCopyFileFromContainerRemovesPrivateDirectoryAfterRejectedTarget(t *testing.T) {
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)

	archive := tarTestArchive(t, tarTestEntry{header: tar.Header{
		Name:     "fifo",
		Typeflag: tar.TypeFifo,
	}})
	f := &cpRunner{
		fakeRunner: newTestRunner(),
		tarStream:  archive,
	}
	ctr := runCopyDockerTestContainer(t, f)

	_, err := ctr.CopyFileFromContainer(context.Background(), "/container/fifo")
	if err == nil {
		t.Fatal("FIFO was accepted")
	}
	if !errors.Is(err, ErrCopyFileNotRegular) {
		t.Errorf("FIFO cleanup error = %v, want ErrCopyFileNotRegular", err)
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after rejection", after, before)
	}
}

func TestOpenCopyFileRejectsSymlinkReplacementAfterLstat(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	payload := filepath.Join(dir, "payload")
	target := filepath.Join(dir, "host-secret")
	if err := os.WriteFile(payload, []byte("safe"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(payload); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(payload); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, payload); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}

	f, err := openCopyFile(payload)
	if f != nil {
		_ = f.Close()
		t.Fatal("open followed a symlink replaced after Lstat")
	}
	if err == nil {
		t.Fatal("open unexpectedly accepted a symlink")
	}
}

func TestOpenCopyFileDoesNotBlockOnFIFOReplacementAfterLstat(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	payload := filepath.Join(dir, "payload")
	if err := os.WriteFile(payload, []byte("safe"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(payload); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(payload); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(payload, 0o600); err != nil {
		t.Fatal(err)
	}

	type result struct {
		file *os.File
		err  error
	}
	resultCh := make(chan result, 1)
	go func() {
		f, err := openCopyFile(payload)
		resultCh <- result{file: f, err: err}
	}()

	select {
	case got := <-resultCh:
		if got.err != nil {
			t.Fatalf("open FIFO: %v", got.err)
		}
		if got.file == nil {
			t.Fatal("open FIFO returned a nil file")
		}
		info, err := got.file.Stat()
		_ = got.file.Close()
		if err != nil {
			t.Fatalf("stat FIFO: %v", err)
		}
		if info.Mode().IsRegular() {
			t.Fatal("FIFO descriptor was reported as a regular file")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("openCopyFile blocked on a FIFO replacement")
	}
}
