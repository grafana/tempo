package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-kit/log/level"
	"github.com/google/uuid"
	minio "github.com/minio/minio-go/v7"

	"github.com/grafana/tempo/v3/tempodb/backend"
)

// probeTimeout bounds the startup probe, which minio retries on server errors.
const probeTimeout = 30 * time.Second

// errConditionalWritesUnsupported is returned when the backend rejects a request with a precondition.
var errConditionalWritesUnsupported = errors.New("backend does not support conditional writes")

// probeConditionalWrites checks if the backend honours the If-Match header of PutObject. S3 has no
// API to ask, and S3-compatible backends either reject the header or silently ignore it, in which
// case the write succeeds and overwrites the object. So the probe puts an object that doesn't
// exist with an ETag that matches nothing. A backend that honours the header has to refuse, which
// leaves nothing behind. If the object is created the backend ignored the header, and the probe
// deletes it.
//
// Only a refusal enables conditional writes. Anything else, including errors that don't tell if
// the header is supported, leaves WriteVersioned on its best-effort implementation.
func (rw *readerWriter) probeConditionalWrites(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	name := backend.ObjectFileName(backend.KeyPathWithPrefix(nil, rw.cfg.Prefix), ".tempo-conditional-write-probe-"+uuid.NewString())

	opts := getPutObjectOptions(rw)
	opts.DisableMultipart = true
	opts.SetMatchETag(strings.ReplaceAll(uuid.NewString(), "-", ""))

	const body = "probe"
	_, err := rw.core.Client.PutObject(ctx, rw.cfg.Bucket, name, strings.NewReader(body), int64(len(body)), opts)

	resp, isResponse := errorResponse(err)
	switch {
	case isResponse && isPreconditionFailure(resp):
		rw.conditionalWrites.Store(true)
		level.Debug(rw.logger).Log("msg", "s3 backend supports conditional writes", "bucket", rw.cfg.Bucket)
	case err == nil:
		level.Warn(rw.logger).Log("msg", "s3 backend ignores conditional write headers, versioned writes are best-effort", "bucket", rw.cfg.Bucket)
		if err := rw.core.RemoveObject(ctx, rw.cfg.Bucket, name, minio.RemoveObjectOptions{}); err != nil {
			level.Warn(rw.logger).Log("msg", "failed to delete the conditional write probe object", "object", name, "err", err)
		}
	case isResponse && (resp.StatusCode == http.StatusBadRequest || isNotImplemented(resp)):
		level.Warn(rw.logger).Log("msg", "s3 backend rejects conditional write headers, versioned writes are best-effort", "bucket", rw.cfg.Bucket, "err", err)
	default:
		level.Warn(rw.logger).Log("msg", "could not determine if the s3 backend supports conditional writes, versioned writes are best-effort", "bucket", rw.cfg.Bucket, "err", err)
	}
}

// applyPreconditions makes the write fail unless the object has the version. A version is the ETag
// of the object, which is never empty and has no quotes. Wildcards would match any object.
func applyPreconditions(opts *minio.PutObjectOptions, version backend.Version) error {
	if version == "" || strings.ContainsAny(string(version), `*"`) {
		return backend.ErrVersionInvalid
	}

	if version == backend.VersionNew {
		opts.SetMatchETagExcept("*")
		return nil
	}
	opts.SetMatchETag(string(version))
	return nil
}

// conditionalWriteError converts the error of a write with preconditions.
func conditionalWriteError(err error, version backend.Version) error {
	resp, ok := errorResponse(err)
	if !ok {
		return err
	}

	switch {
	case isPreconditionFailure(resp) && (version != backend.VersionNew || resp.StatusCode != http.StatusNotFound):
		return fmt.Errorf("%w: %w", backend.ErrVersionDoesNotMatch, err)
	case resp.StatusCode == http.StatusConflict:
		// a concurrent request is modifying the object
		return fmt.Errorf("%w: %w", backend.ErrVersionDoesNotMatch, err)
	case isNotImplemented(resp):
		return fmt.Errorf("%w: %w", errConditionalWritesUnsupported, err)
	}
	return err
}

// errorResponse returns the response of the backend that err wraps.
func errorResponse(err error) (minio.ErrorResponse, bool) {
	var resp minio.ErrorResponse
	if err == nil || !errors.As(err, &resp) {
		return minio.ErrorResponse{}, false
	}
	return resp, true
}

// isPreconditionFailure returns true if the backend refused a write because of its preconditions.
// S3 returns 412 when the ETag doesn't match, and 404 when the object doesn't exist for If-Match.
func isPreconditionFailure(resp minio.ErrorResponse) bool {
	return resp.StatusCode == http.StatusPreconditionFailed ||
		(resp.StatusCode == http.StatusNotFound && resp.Code == minio.NoSuchKey)
}

func isNotImplemented(resp minio.ErrorResponse) bool {
	return resp.StatusCode == http.StatusNotImplemented || resp.StatusCode == http.StatusMethodNotAllowed
}

// rewinder returns a func to seek data back to where it is now, or nil if data can't be rewound.
func rewinder(data io.Reader) func() error {
	seeker, ok := data.(io.Seeker)
	if !ok {
		return nil
	}
	start, err := seeker.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil
	}
	return func() error {
		_, err := seeker.Seek(start, io.SeekStart)
		return err
	}
}
