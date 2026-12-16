package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-kit/log/level"
	"github.com/google/uuid"
	minio "github.com/minio/minio-go/v7"

	"github.com/grafana/tempo/v3/tempodb/backend"
)

const (
	// probeTimeout bounds the probe, which minio retries on server errors.
	probeTimeout = 10 * time.Second
	// conditionalWritesRecheckInterval is how often a backend that doesn't support conditional
	// writes is probed again, in case it was a transient error.
	conditionalWritesRecheckInterval = 30 * time.Minute
	// probeObjectPrefix is the name of the probe object, without its random suffix.
	probeObjectPrefix = ".tempo-conditional-write-probe-"
)

// errConditionalWritesUnsupported is returned when the backend rejects a request with a precondition.
var errConditionalWritesUnsupported = errors.New("backend does not support conditional writes")

// conditionalWriteSupport is whether the backend honors the preconditions of PutObject.
type conditionalWriteSupport int32

const (
	conditionalWritesUnknown conditionalWriteSupport = iota
	conditionalWritesSupported
	conditionalWritesUnsupported
)

func (rw *readerWriter) support() conditionalWriteSupport {
	return conditionalWriteSupport(rw.conditionalWrites.support.Load())
}

func (rw *readerWriter) setUnsupported() {
	rw.conditionalWrites.checkedAt.Store(time.Now().UnixNano())
	rw.conditionalWrites.support.Store(int32(conditionalWritesUnsupported))
}

// needsProbe returns true if the support of the backend is unknown, or if it's unsupported and
// it's time to check again.
func (rw *readerWriter) needsProbe() bool {
	switch rw.support() {
	case conditionalWritesUnknown:
		return true
	case conditionalWritesUnsupported:
		return time.Since(time.Unix(0, rw.conditionalWrites.checkedAt.Load())) >= rw.conditionalWrites.recheckInterval
	default:
		return false
	}
}

// ensureProbed probes the backend if needed. Concurrent requests share the probe and its result,
// and stop waiting when their context is canceled.
func (rw *readerWriter) ensureProbed(ctx context.Context, keypath backend.KeyPath) error {
	ch := rw.conditionalWrites.probes.DoChan("probe", func() (any, error) {
		// a probe may have finished since the caller checked
		if rw.needsProbe() {
			// not canceled with ctx, other requests wait for the probe, which probeTimeout bounds
			rw.probeConditionalWrites(context.WithoutCancel(ctx), keypath)
		}
		return nil, nil
	})

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// probeConditionalWrites checks if the backend honors the If-Match and If-None-Match headers of
// PutObject, with an object next to the objects at keypath. If it can't tell, the support stays unknown, or stays
// unsupported until the next recheck.
func (rw *readerWriter) probeConditionalWrites(ctx context.Context, keypath backend.KeyPath) {
	result, msg, err := rw.sendProbe(ctx, keypath)

	logArgs := []any{"msg", msg, "bucket", rw.cfg.Bucket}
	if err != nil {
		logArgs = append(logArgs, "err", err)
	}

	switch {
	case result == conditionalWritesSupported:
		rw.conditionalWrites.support.Store(int32(conditionalWritesSupported))
		level.Info(rw.logger).Log(logArgs...)
	case rw.support() == conditionalWritesUnsupported:
		// a recheck that found no support
		rw.setUnsupported()
		level.Debug(rw.logger).Log(logArgs...)
	case result == conditionalWritesUnsupported:
		rw.setUnsupported()
		level.Warn(rw.logger).Log(logArgs...)
	default:
		level.Warn(rw.logger).Log(logArgs...)
	}
}

// sendProbe checks the preconditions WriteVersioned sends with a probe object, and returns whether
// the backend honored them with a message for the logs. It writes the object with an If-Match
// header of an ETag no object has, which must fail. Then it creates the object with an If-None-Match
// header, and writes it again with the same header, which must fail.
func (rw *readerWriter) sendProbe(ctx context.Context, keypath backend.KeyPath) (conditionalWriteSupport, string, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	name := backend.ObjectFileName(backend.KeyPathWithPrefix(keypath, rw.cfg.Prefix), probeObjectPrefix+uuid.NewString())

	// mayExist is set once a request may have created the object, deleting a missing object succeeds
	mayExist := false
	defer func() {
		if !mayExist {
			return
		}
		// the probe may have timed out
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeTimeout)
		defer cancel()
		if err := rw.core.RemoveObject(ctx, rw.cfg.Bucket, name, minio.RemoveObjectOptions{}); err != nil {
			level.Warn(rw.logger).Log("msg", "failed to delete the conditional write probe object", "object", name, "err", err)
		}
	}()

	put := func(precondition func(*minio.PutObjectOptions)) error {
		opts := getPutObjectOptions(rw)
		opts.DisableMultipart = true
		precondition(&opts)

		const body = "probe"
		_, err := rw.core.Client.PutObject(ctx, rw.cfg.Bucket, name, strings.NewReader(body), int64(len(body)), opts)
		if err == nil {
			mayExist = true
		}
		return err
	}
	ifMatch := func(opts *minio.PutObjectOptions) {
		opts.SetMatchETag(strings.ReplaceAll(uuid.NewString(), "-", ""))
	}
	ifNoneMatch := func(opts *minio.PutObjectOptions) {
		opts.SetMatchETagExcept("*")
	}

	const unknown = "could not determine if the s3 backend supports conditional writes, versioned writes are best-effort"

	// the object doesn't exist
	err := put(ifMatch)
	resp, isResponse := errorResponse(err)
	switch {
	case err == nil:
		return conditionalWritesUnsupported, "s3 backend ignores If-Match headers, versioned writes are best-effort", nil
	case isResponse && isNotImplemented(resp):
		return conditionalWritesUnsupported, "s3 backend rejects If-Match headers, versioned writes are best-effort", err
	case !isResponse || !isPreconditionFailure(resp):
		return conditionalWritesUnknown, unknown, err
	}

	// the object doesn't exist, so it's created. If the response is lost, the retry fails.
	mayExist = true
	err = put(ifNoneMatch)
	resp, isResponse = errorResponse(err)
	switch {
	case isResponse && isNotImplemented(resp):
		return conditionalWritesUnsupported, "s3 backend rejects If-None-Match headers, versioned writes are best-effort", err
	case err != nil:
		return conditionalWritesUnknown, unknown, err
	}

	// the object exists
	err = put(ifNoneMatch)
	resp, isResponse = errorResponse(err)
	switch {
	case err == nil:
		return conditionalWritesUnsupported, "s3 backend ignores If-None-Match headers, versioned writes are best-effort", nil
	case isResponse && resp.StatusCode == http.StatusPreconditionFailed:
		return conditionalWritesSupported, "s3 backend supports conditional writes", nil
	case isResponse && isNotImplemented(resp):
		return conditionalWritesUnsupported, "s3 backend rejects If-None-Match headers, versioned writes are best-effort", err
	default:
		return conditionalWritesUnknown, unknown, err
	}
}

type putAttemptsKey struct{}

// withAttemptCounter counts the PutObject requests sent with ctx, which minio retries. Only
// requests that reached the backend count, see attemptCountingTransport.
func withAttemptCounter(ctx context.Context) (context.Context, *atomic.Int32) {
	attempts := &atomic.Int32{}
	return context.WithValue(ctx, putAttemptsKey{}, attempts), attempts
}

// attemptCountingTransport counts the PutObject requests of contexts from withAttemptCounter. It
// wraps the transport that sends requests to the network, so it doesn't count requests that
// transports above it send with the same context, like S3 Express sessions.
type attemptCountingTransport struct {
	next http.RoundTripper
}

func (t attemptCountingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	attempts, ok := req.Context().Value(putAttemptsKey{}).(*atomic.Int32)
	if !ok || req.Method != http.MethodPut {
		return t.next.RoundTrip(req)
	}

	ctx := httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		WroteHeaders: func() { attempts.Add(1) },
	})
	return t.next.RoundTrip(req.WithContext(ctx))
}

// confirmWrite returns the version of the object if it has the content of body. When a write is
// applied but its response is lost, minio retries it, and the retry fails its preconditions. It
// returns an error if the object can't be read, then it's unknown if the write was applied.
func (rw *readerWriter) confirmWrite(ctx context.Context, name string, keypath backend.KeyPath, body []byte) (backend.Version, bool, error) {
	rc, version, err := rw.ReadVersioned(ctx, name, keypath)
	if errors.Is(err, backend.ErrDoesNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("error reading the object after a failed conditional write: %w", err)
	}
	defer rc.Close()

	stored, err := io.ReadAll(rc)
	if err != nil {
		return "", false, fmt.Errorf("error reading the object after a failed conditional write: %w", err)
	}
	if !bytes.Equal(stored, body) {
		return "", false, nil
	}

	level.Debug(rw.logger).Log("msg", "conditional write failed but the object has its content, it was applied by an earlier attempt or another request", "object", name)
	return version, true, nil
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
