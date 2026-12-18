package container

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/hirokazumiyaji/container-go/internal/cli"
)

// copyOutRunnerStreams reports whether the runner can expose copy-out stdout
// directly. The legacy cli.RunTo fallback buffers the entire child output in
// memory, which would defeat the oversized-header abort, so copy-out fails
// closed for runners without RunTo.
func copyOutRunnerStreams(runner cli.Runner) bool {
	_, ok := runner.(cli.WriterRunner)
	return ok
}

// streamCopyFileFromContainer runs the backend's streaming copy-out command
// and reads its tar archive from stdout. The archive header is inspected
// before the body is written to dst, so an over-limit entry is rejected and
// the CLI is terminated without staging its bytes on the host.
func (c *Container) streamCopyFileFromContainer(ctx, qCtx context.Context, target, containerPath, requestedPath, dst string, copyOut engineCopyOut) error {
	runCtx, cancel := context.WithCancel(qCtx)
	defer cancel()

	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := cli.RunTo(c.runner, runCtx, pw, io.Discard, copyOut.copyFromArgs(target, containerPath)...)
		_ = pw.Close()
		done <- err
	}()

	extractErr := extractCopyFileFromTar(qCtx, pr, dst, requestedPath)
	if extractErr != nil {
		cancel()
		_ = pr.Close()
	} else {
		// tar.Reader stops at the archive trailer. Drain the remaining bytes
		// so the CLI's stdout writer finishes instead of blocking on the pipe.
		_, _ = io.Copy(io.Discard, pr)
		_ = pr.Close()
	}
	runErr := <-done

	if err := qCtx.Err(); err != nil {
		return c.publicError(err)
	}
	if extractErr == nil {
		if runErr != nil {
			return c.classifyCopyOutError(ctx, target, containerPath, runErr)
		}
		return nil
	}
	if isCopyOutTarRejection(extractErr) {
		return c.publicError(extractErr)
	}
	if runErr != nil && !copyOutAbortArtifact(runErr) {
		return c.classifyCopyOutError(ctx, target, containerPath, runErr)
	}
	return c.publicError(extractErr)
}

func (c *Container) classifyCopyOutError(ctx context.Context, target, containerPath string, err error) error {
	classified := wrapNotFoundForOperation(c.eng, c.classifyOperation(ctx, err, "cp"), "cp", target, c.id)
	return c.redactError(classified, target, containerPath)
}

func isCopyOutTarRejection(err error) bool {
	return errors.Is(err, ErrCopyFileFromContainerTooLarge) || errors.Is(err, ErrCopyFileNotRegular)
}

// copyOutAbortArtifact reports whether err was produced by this function
// terminating the stream after it rejected the archive, rather than by the
// backend CLI failing on its own.
func copyOutAbortArtifact(err error) bool {
	return cli.IsOutputError(err) || errors.Is(err, context.Canceled) || errors.Is(err, io.ErrClosedPipe)
}

// extractCopyFileFromTar writes the single regular-file entry of a tar stream
// to dst. It rejects non-regular entries and oversized headers before creating
// dst, and copies the body with the same bound in case the stream lies about
// the advertised size.
func extractCopyFileFromTar(ctx context.Context, stream io.Reader, dst, requestedPath string) error {
	tr := tar.NewReader(stream)
	var header *tar.Header
	for {
		next, err := tr.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return fmt.Errorf("copy file from container %q: archive is empty", requestedPath)
			}
			return fmt.Errorf("copy file from container %q: read archive header: %w", requestedPath, err)
		}
		if next.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		header = next
		break
	}
	// archive/tar promotes legacy TypeRegA entries to TypeReg before
	// returning the header.
	if header.Typeflag != tar.TypeReg {
		return copyFileNotRegularError(requestedPath, tarHeaderFileMode(header))
	}
	if header.Size < 0 {
		return fmt.Errorf("copy file from container %q: archive header has negative size %d", requestedPath, header.Size)
	}
	if header.Size > MaxCopyFileFromContainerSize {
		return copyFileFromContainerTooLargeError(requestedPath, header.Size)
	}

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("copy file from container %q: create private file: %w", requestedPath, err)
	}
	written, copyErr := copySnapshotLimited(ctx, out, tr, header.Size)
	closeErr := out.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return fmt.Errorf("copy file from container %q: stream archive body: %w", requestedPath, copyErr)
	}
	if written != header.Size {
		return fmt.Errorf("copy file from container %q: archive body ended after %d of %d bytes: %w", requestedPath, written, header.Size, io.ErrUnexpectedEOF)
	}
	next, err := tr.Next()
	if err == nil {
		return fmt.Errorf("copy file from container %q: unexpected extra archive entry %q", requestedPath, next.Name)
	}
	if !errors.Is(err, io.EOF) {
		return fmt.Errorf("copy file from container %q: read archive trailer: %w", requestedPath, err)
	}
	return nil
}

func tarHeaderFileMode(header *tar.Header) fs.FileMode {
	switch header.Typeflag {
	case tar.TypeDir:
		return fs.ModeDir | 0o700
	case tar.TypeSymlink, tar.TypeLink:
		return fs.ModeSymlink | 0o777
	case tar.TypeChar:
		return fs.ModeDevice | fs.ModeCharDevice
	case tar.TypeBlock:
		return fs.ModeDevice
	case tar.TypeFifo:
		return fs.ModeNamedPipe
	case 's':
		return fs.ModeSocket
	default:
		return 0
	}
}
