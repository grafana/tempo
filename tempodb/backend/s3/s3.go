package s3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/singleflight"

	"github.com/grafana/tempo/v3/tempodb/backend/instrumentation"

	"github.com/cristalhq/hedgedhttp"
	gkLog "github.com/go-kit/log"
	"github.com/go-kit/log/level"
	minio "github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/encrypt"

	"github.com/grafana/tempo/v3/pkg/blockboundary"
	tempo_io "github.com/grafana/tempo/v3/pkg/io"
	"github.com/grafana/tempo/v3/pkg/util/log"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

// readerWriter can read/write from an s3 backend
type readerWriter struct {
	logger            gkLog.Logger
	cfg               *Config
	core              *minio.Core
	hedgedCore        *minio.Core
	sse               encrypt.ServerSide
	conditionalWrites conditionalWrites
	useListV2         atomic.Bool
}

type conditionalWrites struct {
	// support is a conditionalWriteSupport. WriteVersioned probes the backend while it's
	// unknown, and every recheckInterval while it's unsupported. Unless it's supported,
	// WriteVersioned is best-effort.
	support atomic.Int32
	// checkedAt is when the backend was last found not to support conditional writes, in Unix nanoseconds.
	checkedAt       atomic.Int64
	recheckInterval time.Duration
	// probes shares a probe with the requests that wait for it
	probes singleflight.Group
}

var tracer = otel.Tracer("tempodb/backend/s3")

var (
	_ backend.RawReader             = (*readerWriter)(nil)
	_ backend.RawWriter             = (*readerWriter)(nil)
	_ backend.Compactor             = (*readerWriter)(nil)
	_ backend.VersionedReaderWriter = (*readerWriter)(nil)
)

// appendTracker is a struct used to track multipart uploads
type appendTracker struct {
	uploadID   string
	objectName string
	parts      []minio.ObjectPart
	partNum    int
	buffer     []byte // buffer to accumulate data for R2-compliant fixed-size chunks
}

type overrideSignatureVersion struct {
	upstream credentials.Provider
	useV2    bool
}

func (s *overrideSignatureVersion) RetrieveWithCredContext(cc *credentials.CredContext) (credentials.Value, error) {
	v, err := s.upstream.RetrieveWithCredContext(cc)
	if err != nil {
		return v, err
	}

	if s.useV2 && !v.SignerType.IsAnonymous() {
		v.SignerType = credentials.SignatureV2
	}

	return v, nil
}

func (s *overrideSignatureVersion) Retrieve() (credentials.Value, error) {
	v, err := s.upstream.RetrieveWithCredContext(&credentials.CredContext{Client: http.DefaultClient})
	if err != nil {
		return v, err
	}

	if s.useV2 && !v.SignerType.IsAnonymous() {
		v.SignerType = credentials.SignatureV2
	}

	return v, nil
}

func (s *overrideSignatureVersion) IsExpired() bool {
	return s.upstream.IsExpired()
}

// NewNoConfirm gets the S3 backend without testing it
func NewNoConfirm(cfg *Config) (backend.RawReader, backend.RawWriter, backend.Compactor, error) {
	rw, err := internalNew(cfg, false, nil)
	return rw, rw, rw, err
}

// New gets the S3 backend
func New(cfg *Config) (backend.RawReader, backend.RawWriter, backend.Compactor, error) {
	rw, err := internalNew(cfg, true, nil)
	return rw, rw, rw, err
}

// NewVersionedReaderWriter creates a client to perform versioned requests. Its write requests use
// conditional writes, which make them safe against concurrent requests, once it found that the
// backend supports them. For backends that don't, write requests are best-effort.
func NewVersionedReaderWriter(cfg *Config) (backend.VersionedReaderWriter, error) {
	rw, err := internalNew(cfg, true, nil)
	if err != nil {
		return nil, err
	}
	return rw, nil
}

// Backend is the S3 backend, for backends that build on it.
type Backend struct {
	*readerWriter
}

// TransportWrapper wraps next, the transport a client of the S3 backend sends its requests with.
// creds are the credentials the client signs its requests with.
type TransportWrapper func(next http.RoundTripper, creds *credentials.Credentials) http.RoundTripper

// NewWithTransport gets the S3 backend without testing it, like NewNoConfirm, with its clients
// sending their requests through the transports wrap returns.
func NewWithTransport(cfg *Config, wrap TransportWrapper) (*Backend, error) {
	rw, err := internalNew(cfg, false, wrap)
	if err != nil {
		return nil, err
	}
	return &Backend{readerWriter: rw}, nil
}

// Core returns the client the backend sends its requests with, other than hedged reads.
func (b *Backend) Core() *minio.Core {
	return b.core
}

func internalNew(cfg *Config, confirm bool, wrap TransportWrapper) (*readerWriter, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config is nil")
	}

	l := log.Logger

	// Global minio settings that affect all minio clients in the process
	if cfg.RetryMaxAttempts > 0 {
		minio.MaxRetry = cfg.RetryMaxAttempts
	}

	if cfg.RetryBackoffInitial > 0 {
		minio.DefaultRetryUnit = cfg.RetryBackoffInitial
	}

	if cfg.RetryBackoffMax > 0 {
		minio.DefaultRetryCap = cfg.RetryBackoffMax
	}

	core, err := createCore(cfg, false, wrap)
	if err != nil {
		return nil, fmt.Errorf("unexpected error creating core: %w", err)
	}

	hedgedCore, err := createCore(cfg, true, wrap)
	if err != nil {
		return nil, fmt.Errorf("unexpected error creating hedgedCore: %w", err)
	}

	useListV2 := false
	// try listing objects
	if confirm {
		_, err = core.ListObjects(cfg.Bucket, cfg.Prefix, "", "/", 1)
		if isListV1Unsupported(err) {
			_, err = core.ListObjectsV2(cfg.Bucket, cfg.Prefix, "", "", "/", 1)
			if err != nil {
				return nil, fmt.Errorf("unexpected error from ListObjectsV2 on %s: %w", cfg.Bucket, err)
			}
			useListV2 = true
		}
		if err != nil {
			return nil, fmt.Errorf("unexpected error from ListObjects on %s: %w", cfg.Bucket, err)
		}
	}

	encryption, err := buildSSEConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("returned Error when trying to configure Server Side Encryption: %w", err)
	}

	rw := &readerWriter{
		logger:     l,
		cfg:        cfg,
		core:       core,
		hedgedCore: hedgedCore,
		sse:        encryption,

		conditionalWrites: conditionalWrites{
			recheckInterval: conditionalWritesRecheckInterval,
		},
	}

	rw.useListV2.Store(useListV2)
	return rw, nil
}

func getPutObjectOptions(rw *readerWriter) minio.PutObjectOptions {
	return minio.PutObjectOptions{
		PartSize:             rw.cfg.PartSize,
		UserTags:             rw.cfg.Tags,
		StorageClass:         rw.cfg.StorageClass,
		UserMetadata:         rw.cfg.Metadata,
		ServerSideEncryption: rw.sse,
	}
}

func getObjectOptions(rw *readerWriter) minio.GetObjectOptions {
	return minio.GetObjectOptions{
		ServerSideEncryption: rw.sse,
	}
}

func getPutObjectPartOptions(rw *readerWriter) minio.PutObjectPartOptions {
	return minio.PutObjectPartOptions{
		SSE: rw.sse,
	}
}

// Write implements backend.Writer
func (rw *readerWriter) Write(ctx context.Context, name string, keypath backend.KeyPath, data io.Reader, size int64, _ *backend.CacheInfo) error {
	derivedCtx, span := tracer.Start(ctx, "s3.Write")
	defer span.End()

	span.SetAttributes(attribute.String("object", name))

	_, err := rw.putObject(derivedCtx, name, keypath, data, size, getPutObjectOptions(rw))
	if err != nil {
		span.SetStatus(codes.Error, "error writing object to s3 backend")
		return err
	}

	return nil
}

// putObject writes an object with a single request, or with a multipart upload if it is bigger
// than the part size and options don't disable that.
func (rw *readerWriter) putObject(ctx context.Context, name string, keypath backend.KeyPath, data io.Reader, size int64, options minio.PutObjectOptions) (minio.UploadInfo, error) {
	keypath = backend.KeyPathWithPrefix(keypath, rw.cfg.Prefix)
	objName := backend.ObjectFileName(keypath, name)

	info, err := rw.core.Client.PutObject(
		ctx,
		rw.cfg.Bucket,
		objName,
		data,
		size,
		options,
	)
	if err != nil {
		return minio.UploadInfo{}, fmt.Errorf("error writing object to s3 backend, object %s: %w", objName, err)
	}
	level.Debug(rw.logger).Log("msg", "object uploaded to s3", "objectName", objName, "size", info.Size)

	return info, nil
}

// AppendObject implements backend.Writer
func (rw *readerWriter) Append(ctx context.Context, name string, keypath backend.KeyPath, tracker backend.AppendTracker, buffer []byte) (backend.AppendTracker, error) {
	ctx, span := tracer.Start(ctx, "s3.Append", trace.WithAttributes(
		attribute.Int("len", len(buffer)),
	))
	defer span.End()

	var a appendTracker
	keypath = backend.KeyPathWithPrefix(keypath, rw.cfg.Prefix)
	objectName := backend.ObjectFileName(keypath, name)

	putObjOptions := getPutObjectOptions(rw)
	if tracker != nil {
		a = tracker.(appendTracker)
	} else {
		id, err := rw.core.NewMultipartUpload(
			ctx,
			rw.cfg.Bucket,
			objectName,
			putObjOptions,
		)
		if err != nil {
			return nil, err
		}
		a.uploadID = id
		a.objectName = objectName
	}

	// PartSize == 0: Preserve old behavior (immediate upload without buffering)
	// PartSize > 0: Enable R2-compliant chunking with uniform part sizes
	if rw.cfg.PartSize == 0 {
		level.Debug(rw.logger).Log("msg", "appending object to s3", "objectName", objectName)

		a.partNum++
		putObjPartOptions := getPutObjectPartOptions(rw)
		objPart, err := rw.core.PutObjectPart(
			ctx,
			rw.cfg.Bucket,
			objectName,
			a.uploadID,
			a.partNum,
			bytes.NewReader(buffer),
			int64(len(buffer)),
			putObjPartOptions,
		)
		if err != nil {
			return a, fmt.Errorf("error in multipart upload: %w", err)
		}
		a.parts = append(a.parts, objPart)
	} else {
		a.buffer = append(a.buffer, buffer...)

		chunkSize := rw.cfg.PartSize
		putObjPartOptions := getPutObjectPartOptions(rw)
		for uint64(len(a.buffer)) >= chunkSize {
			chunk := a.buffer[:chunkSize]

			level.Debug(rw.logger).Log("msg", "appending object to s3", "objectName", objectName, "partNum", a.partNum+1, "chunkSize", chunkSize)

			a.partNum++
			objPart, err := rw.core.PutObjectPart(
				ctx,
				rw.cfg.Bucket,
				objectName,
				a.uploadID,
				a.partNum,
				bytes.NewReader(chunk),
				int64(chunkSize),
				putObjPartOptions,
			)
			if err != nil {
				return a, fmt.Errorf("error in multipart upload: %w", err)
			}
			a.parts = append(a.parts, objPart)

			a.buffer = a.buffer[chunkSize:]
		}
	}

	return a, nil
}

// CloseAppend implements backend.Writer
func (rw *readerWriter) CloseAppend(ctx context.Context, tracker backend.AppendTracker) error {
	if tracker == nil {
		return nil
	}

	a := tracker.(appendTracker)

	// Only flush buffer if using new chunking behavior (PartSize > 0)
	if rw.cfg.PartSize > 0 && len(a.buffer) > 0 {
		level.Debug(rw.logger).Log("msg", "flushing final chunk to s3", "objectName", a.objectName, "partNum", a.partNum+1, "chunkSize", len(a.buffer))

		a.partNum++
		putObjPartOptions := getPutObjectPartOptions(rw)
		objPart, err := rw.core.PutObjectPart(
			ctx,
			rw.cfg.Bucket,
			a.objectName,
			a.uploadID,
			a.partNum,
			bytes.NewReader(a.buffer),
			int64(len(a.buffer)),
			putObjPartOptions,
		)
		if err != nil {
			return fmt.Errorf("error uploading final part in multipart upload: %w", err)
		}
		a.parts = append(a.parts, objPart)
	}

	completeParts := make([]minio.CompletePart, 0)
	for _, p := range a.parts {
		completeParts = append(completeParts, minio.CompletePart{
			PartNumber: p.PartNumber,
			ETag:       p.ETag,
		})
	}

	uploadInfo, err := rw.core.CompleteMultipartUpload(
		ctx,
		rw.cfg.Bucket,
		a.objectName,
		a.uploadID,
		completeParts,
		minio.PutObjectOptions{
			ServerSideEncryption: rw.sse,
		},
	)
	if err != nil {
		return fmt.Errorf("error completing multipart upload, object: %s, obj etag: %s: %w", a.objectName, uploadInfo.ETag, err)
	}

	return nil
}

func (rw *readerWriter) Delete(ctx context.Context, name string, keypath backend.KeyPath, _ *backend.CacheInfo) error {
	keypath = backend.KeyPathWithPrefix(keypath, rw.cfg.Prefix)
	return rw.core.RemoveObject(ctx, rw.cfg.Bucket, backend.ObjectFileName(keypath, name), minio.RemoveObjectOptions{})
}

// List implements backend.Reader
func (rw *readerWriter) List(_ context.Context, keypath backend.KeyPath) ([]string, error) {
	keypath = backend.KeyPathWithPrefix(keypath, rw.cfg.Prefix)
	prefix := path.Join(keypath...)
	if len(prefix) > 0 {
		prefix += "/"
	}

	var objects []string
	err := rw.listObjects(prefix, func(_ []minio.ObjectInfo, prefixes []minio.CommonPrefix) {
		for _, cp := range prefixes {
			objects = append(objects, strings.Split(strings.TrimPrefix(cp.Prefix, prefix), "/")[0])
		}
	})
	if err != nil {
		return nil, fmt.Errorf("error listing blocks in s3 bucket, bucket: %s: %w", rw.cfg.Bucket, err)
	}
	return objects, nil
}

// isListV1Unsupported distinguishes unsupported listing operations from
// permission, authentication, transport and other listing failures.
func isListV1Unsupported(err error) bool {
	if err == nil {
		return false
	}
	switch minio.ToErrorResponse(err).Code {
	case "UnsupportedOperation", "NotImplemented":
		return true
	default:
		return false
	}
}

// listObjects visits delimiter-based listing pages using the supported API.
// Fallback is allowed only before consuming the first V1 page.
func (rw *readerWriter) listObjects(prefix string, onPage func([]minio.ObjectInfo, []minio.CommonPrefix)) error {
	if rw.useListV2.Load() {
		return rw.listObjectsV2(prefix, onPage)
	}

	marker := ""
	seen := make(map[string]struct{})
	for {
		res, err := rw.core.ListObjects(rw.cfg.Bucket, prefix, marker, "/", 0)
		if marker == "" && isListV1Unsupported(err) {
			if err := rw.listObjectsV2(prefix, onPage); err != nil {
				return err
			}
			rw.useListV2.Store(true)
			return nil
		}
		if err != nil {
			return err
		}

		onPage(res.Contents, res.CommonPrefixes)

		if !res.IsTruncated {
			return nil
		}

		next := res.NextMarker
		if _, exists := seen[next]; next == "" || exists {
			return fmt.Errorf("truncated ListObjects response without a new marker")
		}
		seen[next] = struct{}{}
		marker = next
	}
}

func (rw *readerWriter) listObjectsV2(prefix string, onPage func([]minio.ObjectInfo, []minio.CommonPrefix)) error {
	token := ""
	seen := make(map[string]struct{})

	for {
		res, err := rw.core.ListObjectsV2(rw.cfg.Bucket, prefix, "", token, "/", 0)
		if err != nil {
			return fmt.Errorf("ListObjectsV2: %w", err)
		}

		onPage(res.Contents, res.CommonPrefixes)

		if !res.IsTruncated {
			return nil
		}

		next := res.NextContinuationToken
		if _, exists := seen[next]; next == "" || exists {
			return fmt.Errorf("truncated ListObjectsV2 response without a new continuation token")
		}
		seen[next] = struct{}{}
		token = next
	}
}

func (rw *readerWriter) ListBlocks(
	ctx context.Context,
	tenant string,
) ([]uuid.UUID, []uuid.UUID, []uuid.UUID, error) {
	ctx, span := tracer.Start(ctx, "readerWriter.ListBlocks")
	defer span.End()

	var (
		wg                = sync.WaitGroup{}
		mtx               = sync.Mutex{}
		bb                = blockboundary.CreateBlockBoundaries(rw.cfg.ListBlocksConcurrency)
		errChan           = make(chan error, len(bb))
		keypath           = backend.KeyPathWithPrefix(backend.KeyPath{tenant}, rw.cfg.Prefix)
		minID             uuid.UUID
		maxID             uuid.UUID
		blockIDs          = make([]uuid.UUID, 0, 1000)
		compactedBlockIDs = make([]uuid.UUID, 0, 1000)
		noCompactBlockIDs = make([]uuid.UUID, 0)
	)

	prefix := path.Join(keypath...)
	if len(prefix) > 0 {
		prefix += "/"
	}

	for i := 0; i < len(bb)-1; i++ {
		minID = uuid.UUID(bb[i])
		maxID = uuid.UUID(bb[i+1])

		wg.Add(1)
		go func(minUUID, maxUUID uuid.UUID) {
			defer wg.Done()

			var (
				err        error
				res        minio.ListBucketV2Result
				startAfter = prefix + minUUID.String()
			)

			for res.IsTruncated = true; res.IsTruncated; {
				if ctx.Err() != nil {
					return
				}

				res, err = rw.core.ListObjectsV2(rw.cfg.Bucket, prefix, startAfter, res.NextContinuationToken, "", 0)
				if err != nil {
					errChan <- fmt.Errorf("error finding objects in s3 bucket, bucket: %s: %w", rw.cfg.Bucket, err)
					return
				}

				for _, c := range res.Contents {
					// i.e: <blockID>/meta
					parts := strings.Split(strings.TrimPrefix(c.Key, prefix), "/")
					if len(parts) != 2 {
						continue
					}

					switch parts[1] {
					case backend.MetaName:
					case backend.CompactedMetaName:
					case backend.NoCompactFileName:
					default:
						continue
					}

					id, err := uuid.Parse(parts[0])
					if err != nil {
						continue
					}

					if bytes.Compare(id[:], minUUID[:]) < 0 {
						errChan <- fmt.Errorf("block UUID below shard minimum")
						return
					}

					if maxUUID != backend.GlobalMaxBlockID {
						if bytes.Compare(id[:], maxUUID[:]) >= 0 {
							return
						}
					}

					mtx.Lock()
					switch parts[1] {
					case backend.MetaName:
						blockIDs = append(blockIDs, id)
					case backend.CompactedMetaName:
						compactedBlockIDs = append(compactedBlockIDs, id)
					case backend.NoCompactFileName:
						noCompactBlockIDs = append(noCompactBlockIDs, id)
					}
					mtx.Unlock()
				}
			}
		}(minID, maxID)
	}
	wg.Wait()
	close(errChan)

	errs := make([]error, 0, len(errChan))
	for e := range errChan {
		errs = append(errs, e)
	}

	if len(errs) > 0 {
		return nil, nil, nil, errors.Join(errs...)
	}

	level.Debug(rw.logger).Log("msg", "listing blocks complete", "blockIDs", len(blockIDs), "compactedBlockIDs", len(compactedBlockIDs))

	return blockIDs, compactedBlockIDs, noCompactBlockIDs, nil
}

// Find implements backend.Reader
func (rw *readerWriter) Find(ctx context.Context, keypath backend.KeyPath, f backend.FindFunc) (err error) {
	keypath = backend.KeyPathWithPrefix(keypath, rw.cfg.Prefix)
	prefix := path.Join(keypath...)

	if len(prefix) > 0 {
		prefix += "/"
	}

	nextToken := ""
	isTruncated := true
	var res minio.ListBucketV2Result

	for isTruncated {
		select {
		case <-ctx.Done():
			return
		default:
			res, err = rw.core.ListObjectsV2(rw.cfg.Bucket, prefix, "", nextToken, "", 0)
			if err != nil {
				return fmt.Errorf("error finding objects in s3 bucket, bucket: %s: %w", rw.cfg.Bucket, err)
			}

			isTruncated = res.IsTruncated
			nextToken = res.NextContinuationToken

			if len(res.Contents) > 0 {
				for _, c := range res.Contents {
					opts := backend.FindMatch{
						Key:      strings.TrimPrefix(c.Key, rw.cfg.Prefix),
						Modified: c.LastModified,
					}
					f(opts)
				}
			}
		}
	}

	return
}

// Read implements backend.Reader
func (rw *readerWriter) Read(ctx context.Context, name string, keypath backend.KeyPath, _ *backend.CacheInfo) (io.ReadCloser, int64, error) {
	derivedCtx, span := tracer.Start(ctx, "s3.Read")
	defer span.End()

	keypath = backend.KeyPathWithPrefix(keypath, rw.cfg.Prefix)
	b, err := rw.readAll(derivedCtx, backend.ObjectFileName(keypath, name))
	if err != nil {
		return nil, 0, readError(err)
	}

	return io.NopCloser(bytes.NewReader(b)), int64(len(b)), err
}

// ReadRange implements backend.Reader
func (rw *readerWriter) ReadRange(ctx context.Context, name string, keypath backend.KeyPath, offset uint64, buffer []byte, _ *backend.CacheInfo) error {
	derivedCtx, span := tracer.Start(ctx, "s3.ReadRange", trace.WithAttributes(
		attribute.Int("len", len(buffer)),
		attribute.Int64("offset", int64(offset)),
	))
	defer span.End()

	keypath = backend.KeyPathWithPrefix(keypath, rw.cfg.Prefix)
	return readError(rw.readRange(derivedCtx, backend.ObjectFileName(keypath, name), int64(offset), buffer))
}

// Shutdown implements backend.Reader
func (rw *readerWriter) Shutdown() {
}

// WriteVersioned writes the object if it has the version, with a conditional write when the
// backend supports it. Otherwise the request is best-effort.
func (rw *readerWriter) WriteVersioned(ctx context.Context, name string, keypath backend.KeyPath, data io.Reader, size int64, version backend.Version) (backend.Version, error) {
	if rw.needsProbe() {
		if err := rw.ensureProbed(ctx, keypath); err != nil {
			return "", err
		}
	}
	if rw.support() != conditionalWritesSupported {
		return rw.writeVersionedBestEffort(ctx, name, keypath, data, size, version)
	}

	derivedCtx, span := tracer.Start(ctx, "s3.WriteVersioned", trace.WithAttributes(
		attribute.String("object", name),
	))
	defer span.End()

	options := getPutObjectOptions(rw)
	// send the object in a single request, which carries the preconditions
	options.DisableMultipart = true
	if err := applyPreconditions(&options, version); err != nil {
		return "", err
	}

	// keep the content, to compare it with the object if the preconditions fail
	body, err := tempo_io.ReadAllWithEstimate(data, size)
	if err != nil {
		span.SetStatus(codes.Error, "error reading object content")
		return "", fmt.Errorf("error reading object content: %w", err)
	}

	// putObject doesn't hedge requests, a hedged copy would fail its preconditions
	putCtx, attempts := withAttemptCounter(derivedCtx)
	info, err := rw.putObject(putCtx, name, keypath, bytes.NewReader(body), int64(len(body)), options)
	if err == nil {
		return backend.Version(info.ETag), nil
	}

	err = conditionalWriteError(err, version)
	switch {
	case errors.Is(err, backend.ErrVersionDoesNotMatch):
		// a retry fails its preconditions if an earlier attempt was applied
		if attempts.Load() > 1 {
			current, ok, confirmErr := rw.confirmWrite(derivedCtx, name, keypath, body)
			if ok {
				return current, nil
			}
			if confirmErr != nil {
				err = confirmErr
			}
		}
	case errors.Is(err, errConditionalWritesUnsupported):
		// The backend supported preconditions when it was probed but doesn't anymore. This
		// request fails, the following ones are best-effort until a recheck finds support again.
		rw.setUnsupported()
		level.Warn(rw.logger).Log("msg", "s3 backend rejected a conditional write, versioned writes are best-effort", "bucket", rw.cfg.Bucket, "err", err)
	}
	span.SetStatus(codes.Error, "error writing object to s3 backend")
	return "", err
}

func (rw *readerWriter) writeVersionedBestEffort(ctx context.Context, name string, keypath backend.KeyPath, data io.Reader, size int64, version backend.Version) (backend.Version, error) {
	// Note there is a potential data race here because the backend doesn't support conditional
	// headers. If another process writes to the same object in between ReadVersioned and Write its
	// changes will be overwritten.
	// TODO use rw.hedgedCore.GetObject, don't download the full object
	_, currentVersion, err := rw.ReadVersioned(ctx, name, keypath)
	if err != nil && !errors.Is(err, backend.ErrDoesNotExist) {
		return "", err
	}

	level.Info(rw.logger).Log("msg", "WriteVersioned - fetching data", "currentVersion", currentVersion, "err", err, "version", version)

	// object does not exist - supplied version must be "0"
	if errors.Is(err, backend.ErrDoesNotExist) && version != backend.VersionNew {
		return "", backend.ErrVersionDoesNotMatch
	}
	if !errors.Is(err, backend.ErrDoesNotExist) && version != currentVersion {
		return "", backend.ErrVersionDoesNotMatch
	}

	// TODO use rw.putObject, which returns the ETag of the object, saves us a GetObject request
	err = rw.Write(ctx, name, keypath, data, size, nil)
	if err != nil {
		return "", err
	}

	_, currentVersion, err = rw.ReadVersioned(ctx, name, keypath)
	return currentVersion, err
}

func (rw *readerWriter) DeleteVersioned(ctx context.Context, name string, keypath backend.KeyPath, version backend.Version) error {
	// Note there is a potential data race here because the minio client can't send a precondition
	// with a delete request, even though S3 supports If-Match for DeleteObject. If another process
	// writes to the same object in between ReadVersioned and Delete its changes will be deleted.
	// TODO use rw.hedgedCore.GetObject, don't download the full object
	// ReadVersioned and Delete both add the configured prefix; pre-prefixing here would double it.
	_, currentVersion, err := rw.ReadVersioned(ctx, name, keypath)
	if err != nil && !errors.Is(err, backend.ErrDoesNotExist) {
		return err
	}
	if !errors.Is(err, backend.ErrDoesNotExist) && currentVersion != version {
		return backend.ErrVersionDoesNotMatch
	}

	return rw.Delete(ctx, name, keypath, nil)
}

func (rw *readerWriter) ReadVersioned(ctx context.Context, name string, keypath backend.KeyPath) (io.ReadCloser, backend.Version, error) {
	derivedCtx, span := tracer.Start(ctx, "s3.ReadVersioned")
	defer span.End()

	keypath = backend.KeyPathWithPrefix(keypath, rw.cfg.Prefix)
	b, objectInfo, err := rw.readAllWithObjInfo(derivedCtx, backend.ObjectFileName(keypath, name))
	if err != nil {
		return nil, "", readError(err)
	}

	return io.NopCloser(bytes.NewReader(b)), backend.Version(objectInfo.ETag), nil
}

func (rw *readerWriter) readAll(ctx context.Context, name string) ([]byte, error) {
	options := getObjectOptions(rw)
	reader, info, _, err := rw.hedgedCore.GetObject(ctx, rw.cfg.Bucket, name, options)
	if err != nil {
		// do not change or wrap this error
		// we need to compare the specific err message
		return nil, err
	}
	defer reader.Close()

	return tempo_io.ReadAllWithEstimate(reader, info.Size)
}

func (rw *readerWriter) readAllWithObjInfo(ctx context.Context, name string) ([]byte, minio.ObjectInfo, error) {
	options := getObjectOptions(rw)
	reader, info, _, err := rw.hedgedCore.GetObject(ctx, rw.cfg.Bucket, name, options)
	if err != nil && minio.ToErrorResponse(err).Code == minio.NoSuchKey {
		return nil, minio.ObjectInfo{}, backend.ErrDoesNotExist
	} else if err != nil {
		return nil, minio.ObjectInfo{}, fmt.Errorf("error fetching object from s3 backend: %w", err)
	}
	defer reader.Close()

	buf, err := tempo_io.ReadAllWithEstimate(reader, info.Size)
	if err != nil {
		return nil, minio.ObjectInfo{}, fmt.Errorf("error reading response from s3 backend: %w", err)
	}
	return buf, info, nil
}

func (rw *readerWriter) readRange(ctx context.Context, objName string, offset int64, buffer []byte) error {
	options := getObjectOptions(rw)
	end := offset + int64(len(buffer)) - 1
	if len(buffer) == 0 {
		end = offset
	}
	err := options.SetRange(offset, end)
	if err != nil {
		return fmt.Errorf("error setting headers for range read in s3: %w", err)
	}
	reader, _, _, err := rw.hedgedCore.GetObject(ctx, rw.cfg.Bucket, objName, options)
	if err != nil {
		return fmt.Errorf("error in range read from s3 backend, bucket: %s, objName: %s: %w", rw.cfg.Bucket, objName, err)
	}
	defer reader.Close()

	/* bytes read == len(buffer) if and only if err == nil */
	_, err = io.ReadFull(reader, buffer)

	if err == nil {
		/* read EOF so connection can be reused */
		var dummy [1]byte
		_, _ = reader.Read(dummy[:])
		return nil
	}

	return err
}

func fetchCreds(cfg *Config) (*credentials.Credentials, error) {
	wrapCredentialsProvider := func(p credentials.Provider) credentials.Provider {
		if cfg.SignatureV2 {
			return &overrideSignatureVersion{useV2: cfg.SignatureV2, upstream: p}
		}
		return p
	}

	chain := []credentials.Provider{
		wrapCredentialsProvider(&credentials.Static{
			Value: credentials.Value{
				AccessKeyID:     cfg.AccessKey,
				SecretAccessKey: cfg.SecretKey.String(),
				SessionToken:    cfg.SessionToken.String(),
			},
		}),
		wrapCredentialsProvider(&credentials.EnvAWS{}),
		wrapCredentialsProvider(&credentials.EnvMinio{}),
		wrapCredentialsProvider(&credentials.FileAWSCredentials{}),
		wrapCredentialsProvider(&credentials.FileMinioClient{}),
		wrapCredentialsProvider(&credentials.IAM{
			Client: &http.Client{
				Transport: http.DefaultTransport,
			},
			Endpoint: os.Getenv("TEST_IAM_ENDPOINT"),
		}),
	}

	creds := credentials.NewChainCredentials(chain)

	// error early if we cannot obtain credentials
	if _, err := creds.GetWithContext(&credentials.CredContext{Client: http.DefaultClient}); err != nil {
		return nil, fmt.Errorf("failed to get credentials: %w", err)
	}

	return creds, nil
}

func createCore(cfg *Config, hedge bool, wrap TransportWrapper) (*minio.Core, error) {
	creds, err := fetchCreds(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch credentials: %w", err)
	}

	customTransport, err := minio.DefaultTransport(!cfg.Insecure)
	if err != nil {
		return nil, fmt.Errorf("create minio.DefaultTransport: %w", err)
	}

	// Idle connections beyond these limits are closed when a request finishes, and the next
	// burst of requests has to dial and TLS handshake new ones. minio's per-host default is 16.
	customTransport.MaxIdleConns = valueOrDefault(cfg.MaxIdleConns, defaultMaxIdleConns)
	customTransport.MaxIdleConnsPerHost = valueOrDefault(cfg.MaxIdleConnsPerHost, defaultMaxIdleConns)
	instrumentation.CountDials(customTransport, "s3")

	tlsConfig, err := cfg.GetTLSConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to create TLS config: %w", err)
	}

	if tlsConfig != nil {
		customTransport.TLSClientConfig = tlsConfig
	}

	var base http.RoundTripper = attemptCountingTransport{next: customTransport}
	if wrap != nil {
		base = wrap(base, creds)
	}

	// add instrumentation
	transport := instrumentation.NewTransport(base)
	var stats *hedgedhttp.Stats
	if hedge && cfg.HedgeRequestsAt != 0 {
		transport, stats, err = hedgedhttp.NewRoundTripperAndStats(cfg.HedgeRequestsAt, cfg.HedgeRequestsUpTo, transport)
		if err != nil {
			return nil, err
		}
		instrumentation.PublishHedgedMetrics(stats)
	}

	opts := &minio.Options{
		Region:    cfg.Region,
		Secure:    !cfg.Insecure,
		Creds:     creds,
		Transport: transport,
	}

	if cfg.ForcePathStyle {
		opts.BucketLookup = minio.BucketLookupPath
	} else {
		opts.BucketLookup = minio.BucketLookupType(cfg.BucketLookupType)
	}

	core, err := minio.NewCore(cfg.Endpoint, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to create minio client: %w", err)
	}

	core.SetS3EnableDualstack(cfg.UseDualStack)
	return core, err
}

func valueOrDefault(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

func readError(err error) error {
	if err != nil && minio.ToErrorResponse(err).Code == minio.NoSuchKey {
		return backend.ErrDoesNotExist
	}
	return err
}

func parseKMSEncryptionContext(data string) (map[string]string, error) {
	if data == "" {
		return nil, nil
	}

	decoded := map[string]string{}
	err := json.Unmarshal([]byte(data), &decoded)
	return decoded, err
}

func buildSSEConfig(cfg *Config) (encrypt.ServerSide, error) {
	switch cfg.SSE.Type {
	case "":
		return nil, nil
	case SSEKMS:
		if cfg.SSE.KMSKeyID == "" {
			return nil, errors.New("KMSKeyID is missing")
		}

		encryptionCtx, err := parseKMSEncryptionContext(cfg.SSE.KMSEncryptionContext)
		if err != nil {
			return nil, err
		}
		if encryptionCtx == nil {
			// To overcome a limitation in Minio which checks interface{} == nil.
			return encrypt.NewSSEKMS(cfg.SSE.KMSKeyID, nil)
		}
		return encrypt.NewSSEKMS(cfg.SSE.KMSKeyID, encryptionCtx)

	case SSES3:
		return encrypt.NewSSE(), nil
	case SSEC:
		key := cfg.SSE.CustomerEncryptionKey.String()
		if key == "" {
			return nil, errors.New("SSE-C EncryptionKey is missing")
		}
		return encrypt.NewSSEC([]byte(key))
	default:
		return nil, errUnsupportedSSEType
	}
}
