package container

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

type tarTestEntry struct {
	header tar.Header
	body   []byte
}

func singleFileTarArchive(name string, content []byte) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{
		Name:     name,
		Mode:     0o600,
		Size:     int64(len(content)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(content); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeTestRunnerOutput(stdout, stderr io.Writer, out, errOut []byte, runErr error) (cli.OutputStats, error) {
	var deliveryErr error
	if len(out) > 0 {
		if _, err := stdout.Write(out); err != nil {
			deliveryErr = &cli.OutputError{Stream: "stdout", Err: err}
		}
	}
	if len(errOut) > 0 {
		if _, err := stderr.Write(errOut); err != nil && deliveryErr == nil {
			deliveryErr = &cli.OutputError{Stream: "stderr", Err: err}
		}
	}
	stats := cli.OutputStats{
		StdoutBytes: int64(len(out)),
		StderrBytes: int64(len(errOut)),
	}
	if deliveryErr == nil {
		return stats, runErr
	}
	if runErr == nil {
		return stats, deliveryErr
	}
	return stats, errors.Join(runErr, deliveryErr)
}

func tarTestArchive(t *testing.T, entries ...tarTestEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range entries {
		header := entry.header
		if header.Name == "" {
			header.Name = "payload"
		}
		if header.Typeflag == 0 {
			header.Typeflag = tar.TypeReg
		}
		header.Size = int64(len(entry.body))
		if err := tw.WriteHeader(&header); err != nil {
			t.Fatalf("write tar header %q: %v", header.Name, err)
		}
		if len(entry.body) > 0 {
			if _, err := tw.Write(entry.body); err != nil {
				t.Fatalf("write tar body %q: %v", header.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar archive: %v", err)
	}
	return buf.Bytes()
}

// tarHeaderOnlyArchive returns just the 512-byte header for a declared body.
// Close errors because the body was intentionally not written; the header
// bytes are already in the buffer and exercise a header-only hostile stream.
func tarHeaderOnlyArchive(t *testing.T, header tar.Header) []byte {
	t.Helper()
	if header.Name == "" {
		header.Name = "payload"
	}
	if header.Typeflag == 0 {
		header.Typeflag = tar.TypeReg
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&header); err != nil {
		t.Fatalf("write tar header %q: %v", header.Name, err)
	}
	_ = tw.Close()
	return buf.Bytes()
}

func (c *cpRunner) tarOutput() ([]byte, error) {
	if c.tarStream != nil {
		return c.tarStream, nil
	}
	return singleFileTarArchive("payload", []byte(c.fileContent))
}

// streamingCopyOutRunner exercises the WriterRunner path, where the fake CLI
// pushes the tar stream rather than returning it buffered from Run.
type streamingCopyOutRunner struct {
	*cpRunner
	stream func(context.Context, io.Writer) error
}

func (r *streamingCopyOutRunner) RunTo(ctx context.Context, stdout, stderr io.Writer, args ...string) (cli.OutputStats, error) {
	if len(args) > 0 && args[0] == "cp" {
		r.mu.Lock()
		r.calls = append(r.calls, args)
		r.mu.Unlock()
		if err := r.stream(ctx, stdout); err != nil {
			return cli.OutputStats{}, err
		}
		return cli.OutputStats{}, nil
	}
	out, errOut, err := r.Run(ctx, args...)
	if len(out) > 0 {
		if _, writeErr := stdout.Write(out); writeErr != nil {
			return cli.OutputStats{}, writeErr
		}
	}
	if len(errOut) > 0 {
		if _, writeErr := stderr.Write(errOut); writeErr != nil {
			return cli.OutputStats{}, writeErr
		}
	}
	return cli.OutputStats{
		StdoutBytes: int64(len(out)),
		StderrBytes: int64(len(errOut)),
	}, err
}

func TestCopyFileFromContainerAbortsOversizedTarHeaderBeforeBody(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)

	header := tarHeaderOnlyArchive(t, tar.Header{
		Name:     "big",
		Mode:     0o600,
		Typeflag: tar.TypeReg,
		Size:     MaxCopyFileFromContainerSize + 1,
	})
	chunk := bytes.Repeat([]byte("x"), 32*1024)
	var bodyBytes atomic.Int64
	var aborted atomic.Bool
	runner := &streamingCopyOutRunner{
		cpRunner: &cpRunner{fakeRunner: newTestRunner()},
		stream: func(ctx context.Context, w io.Writer) error {
			if _, err := w.Write(header); err != nil {
				return err
			}
			for i := 0; i < 64; i++ {
				select {
				case <-ctx.Done():
					aborted.Store(true)
					return ctx.Err()
				default:
				}
				n, err := w.Write(chunk)
				bodyBytes.Add(int64(n))
				if err != nil {
					if ctx.Err() != nil {
						aborted.Store(true)
					}
					return err
				}
			}
			return nil
		},
	}
	ctr := runCopyDockerTestContainer(t, runner)

	rc, err := ctr.CopyFileFromContainer(context.Background(), "/out/big")
	if rc != nil {
		_ = rc.Close()
		t.Fatal("oversized tar header returned a reader")
	}
	if !errors.Is(err, ErrCopyFileFromContainerTooLarge) {
		t.Fatalf("error = %v, want ErrCopyFileFromContainerTooLarge", err)
	}
	if got := bodyBytes.Load(); got != 0 {
		t.Errorf("host received %d body bytes before rejecting the tar header", got)
	}
	if !aborted.Load() {
		t.Error("copy-out CLI was not aborted after the tar header exceeded the limit")
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after header rejection", after, before)
	}
}

func TestCopyFileFromContainerRejectsExtraTarEntry(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)

	archive := tarTestArchive(t,
		tarTestEntry{header: tar.Header{Name: "first", Typeflag: tar.TypeReg}, body: []byte("first")},
		tarTestEntry{header: tar.Header{Name: "second", Typeflag: tar.TypeReg}, body: []byte("second")},
	)
	f := &cpRunner{fakeRunner: newTestRunner(), tarStream: archive}
	ctr := runCopyDockerTestContainer(t, f)

	rc, err := ctr.CopyFileFromContainer(context.Background(), "/out/file")
	if rc != nil {
		_ = rc.Close()
		t.Fatal("multi-entry archive returned a reader")
	}
	if err == nil {
		t.Fatal("multi-entry archive was accepted")
	}
	if errors.Is(err, ErrCopyFileFromContainerTooLarge) {
		t.Fatalf("error = %v, want an unexpected-entry error", err)
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after extra-entry rejection", after, before)
	}
}

func TestCopyFileFromContainerRejectsExtraTarEntryWithPlainClosedPipeRunner(t *testing.T) {
	skipIfCopyFileOpenUnsupported(t)
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)

	archive := tarTestArchive(t,
		tarTestEntry{header: tar.Header{Name: "first", Typeflag: tar.TypeReg}, body: []byte("first")},
		tarTestEntry{header: tar.Header{Name: "second", Typeflag: tar.TypeReg}, body: []byte("second")},
	)
	runner := &streamingCopyOutRunner{
		cpRunner: &cpRunner{fakeRunner: newTestRunner()},
		stream: func(_ context.Context, w io.Writer) error {
			// Return the pipe's raw io.ErrClosedPipe rather than wrapping it
			// in cli.OutputError like the built-in writer helpers do.
			_, err := w.Write(archive)
			return err
		},
	}
	ctr := runCopyDockerTestContainer(t, runner)

	rc, err := ctr.CopyFileFromContainer(context.Background(), "/out/file")
	if rc != nil {
		_ = rc.Close()
		t.Fatal("multi-entry archive returned a reader")
	}
	if err == nil {
		t.Fatal("multi-entry archive was accepted")
	}
	if errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("error = %v, want the extra-entry rejection, not the pipe close", err)
	}
	if !strings.Contains(err.Error(), "unexpected extra archive entry") {
		t.Fatalf("error = %v, want an unexpected-extra-entry rejection", err)
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after extra-entry rejection", after, before)
	}
}

func TestCopyFileFromContainerRejectsRunnerWithoutStreamingRunTo(t *testing.T) {
	root := copyStagingTestRoot(t)
	before := copyStagingEntryCount(t, root)
	f := newTestRunner()
	ctr := runCopyDockerTestContainer(t, f)
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()

	rc, err := ctr.CopyFileFromContainer(context.Background(), "/out/file")
	if rc != nil {
		_ = rc.Close()
		t.Fatal("non-streaming runner returned a reader")
	}
	if !errors.Is(err, ErrCopyFileFromContainerUnsupported) {
		t.Fatalf("error = %v, want ErrCopyFileFromContainerUnsupported", err)
	}
	f.mu.Lock()
	calls := len(f.calls)
	f.mu.Unlock()
	if calls != 0 {
		t.Fatalf("non-streaming runner invoked CLI %d times, want 0", calls)
	}
	if after := copyStagingEntryCount(t, root); after != before {
		t.Errorf("staging entries = %d, want %d after non-streaming rejection", after, before)
	}
}
