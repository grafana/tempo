package s3

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/tempodb/backend"
)

const (
	conditionalBucket = "blerg"
	conditionalPrefix = "a/b"
)

// conditionalMode is how the fake S3 server treats requests with an If-Match or If-None-Match header.
type conditionalMode int

const (
	// modeHonour evaluates the preconditions like S3.
	modeHonour conditionalMode = iota
	// modeIgnore writes the object, as if the header wasn't there.
	modeIgnore
	modeNotImplemented
	modeBadRequest
	modeForbidden
	modeConflict
)

type recordedRequest struct {
	method string
	key    string
	header http.Header
}

type fakeObject struct {
	body []byte
	etag string
}

// fakeConditionalS3 is an S3 server that keeps objects in memory, to test conditional writes.
type fakeConditionalS3 struct {
	mtx     sync.Mutex
	mode    conditionalMode
	objects map[string]fakeObject
	reqs    []recordedRequest
	stored  int
}

func newFakeConditionalS3(t *testing.T, mode conditionalMode) (*fakeConditionalS3, *Config) {
	t.Helper()

	f := &fakeConditionalS3{mode: mode, objects: map[string]fakeObject{}}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)

	return f, &Config{
		Region:    "blerg",
		AccessKey: "test",
		SecretKey: flagext.SecretWithValue("test"),
		Bucket:    conditionalBucket,
		Prefix:    conditionalPrefix,
		Insecure:  true,
		Endpoint:  server.URL[7:], // [7:] -> strip http://
	}
}

func (f *fakeConditionalS3) setMode(mode conditionalMode) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.mode = mode
}

func (f *fakeConditionalS3) reset() {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.reqs = nil
}

func (f *fakeConditionalS3) recorded(method string) []recordedRequest {
	f.mtx.Lock()
	defer f.mtx.Unlock()

	var out []recordedRequest
	for _, r := range f.reqs {
		if r.method == method {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeConditionalS3) object(key string) (fakeObject, bool) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	o, ok := f.objects[key]
	return o, ok
}

func (f *fakeConditionalS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mtx.Lock()
	defer f.mtx.Unlock()

	key := strings.TrimPrefix(r.URL.Path, "/"+conditionalBucket)
	key = strings.TrimPrefix(key, "/")
	f.reqs = append(f.reqs, recordedRequest{method: r.Method, key: key, header: r.Header.Clone()})

	switch {
	case r.Method == http.MethodGet && key == "":
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult></ListBucketResult>`))
	case r.Method == http.MethodPut:
		f.put(w, r, key)
	case r.Method == http.MethodGet:
		o, ok := f.objects[key]
		if !ok {
			writeFakeError(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", `"`+o.etag+`"`)
		w.Header().Set("Last-Modified", "Fri, 01 Mar 2024 00:00:00 GMT")
		_, _ = w.Write(o.body)
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusOK)
	}
}

func (f *fakeConditionalS3) put(w http.ResponseWriter, r *http.Request, key string) {
	body, err := readBody(r)
	if err != nil {
		writeFakeError(w, http.StatusBadRequest, "IncompleteBody")
		return
	}

	ifMatch, ifNoneMatch := r.Header.Get("If-Match"), r.Header.Get("If-None-Match")
	if ifMatch != "" || ifNoneMatch != "" {
		current, exists := f.objects[key]
		switch {
		case f.mode == modeNotImplemented:
			writeFakeError(w, http.StatusNotImplemented, "NotImplemented")
			return
		case f.mode == modeBadRequest:
			writeFakeError(w, http.StatusBadRequest, "InvalidArgument")
			return
		case f.mode == modeForbidden:
			writeFakeError(w, http.StatusForbidden, "AccessDenied")
			return
		case f.mode == modeConflict:
			writeFakeError(w, http.StatusConflict, "ConditionalRequestConflict")
			return
		case f.mode == modeHonour && ifNoneMatch == "*" && exists:
			writeFakeError(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		case f.mode == modeHonour && ifMatch != "" && !exists:
			writeFakeError(w, http.StatusNotFound, "NoSuchKey")
			return
		case f.mode == modeHonour && ifMatch != "" && ifMatch != `"`+current.etag+`"`:
			writeFakeError(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
	}

	f.stored++
	etag := fmt.Sprintf("etag-%d", f.stored)
	f.objects[key] = fakeObject{body: body, etag: etag}
	w.Header().Set("ETag", `"`+etag+`"`)
}

// readBody reads the body of r, which minio sends in signed chunks over plain HTTP:
// <hex size>;chunk-signature=<signature>\r\n<data>\r\n, ending with a chunk of size 0.
func readBody(r *http.Request) ([]byte, error) {
	if !strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		return io.ReadAll(r.Body)
	}

	var (
		body   []byte
		reader = bufio.NewReader(r.Body)
	)
	for {
		header, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, _, _ := strings.Cut(strings.TrimSpace(header), ";")
		n, err := strconv.ParseInt(size, 16, 64)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return body, nil
		}

		chunk := make([]byte, n+2) // the data and its \r\n
		if _, err := io.ReadFull(reader, chunk); err != nil {
			return nil, err
		}
		body = append(body, chunk[:n]...)
	}
}

func writeFakeError(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

func newTestVersionedReaderWriter(t *testing.T, cfg *Config) *readerWriter {
	t.Helper()

	rw, err := NewVersionedReaderWriter(cfg)
	require.NoError(t, err)
	return rw.(*readerWriter)
}

func TestProbeConditionalWrites(t *testing.T) {
	tests := []struct {
		name          string
		mode          conditionalMode
		supported     bool
		expectDeletes int
	}{
		{name: "backend honours the precondition", mode: modeHonour, supported: true},
		{name: "backend ignores the precondition", mode: modeIgnore, expectDeletes: 1},
		{name: "backend returns not implemented", mode: modeNotImplemented},
		{name: "backend returns bad request", mode: modeBadRequest},
		{name: "unexpected error", mode: modeForbidden},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, cfg := newFakeConditionalS3(t, tc.mode)

			rw, err := internalNew(cfg, true, nil)
			require.NoError(t, err)
			f.reset()

			rw.probeConditionalWrites(context.Background())
			assert.Equal(t, tc.supported, rw.conditionalWrites.Load())

			puts := f.recorded(http.MethodPut)
			require.Len(t, puts, 1)
			assert.True(t, strings.HasPrefix(puts[0].key, conditionalPrefix+"/"), "probe key %q is not under the prefix", puts[0].key)
			assert.Regexp(t, `^"[0-9a-f]{32}"$`, puts[0].header.Get("If-Match"))
			assert.Empty(t, puts[0].header.Get("If-None-Match"))

			// the probe object only exists when the backend ignored the precondition, and is cleaned up
			assert.Len(t, f.recorded(http.MethodDelete), tc.expectDeletes)
			_, exists := f.object(puts[0].key)
			assert.False(t, exists, "probe object was left behind")
		})
	}
}

func TestNewVersionedReaderWriterProbes(t *testing.T) {
	_, cfg := newFakeConditionalS3(t, modeHonour)
	assert.True(t, newTestVersionedReaderWriter(t, cfg).conditionalWrites.Load())

	_, _, _, err := New(cfg)
	require.NoError(t, err)
	rw, err := internalNew(cfg, true, nil)
	require.NoError(t, err)
	assert.False(t, rw.conditionalWrites.Load(), "only versioned clients probe")
}

func TestWriteVersionedConditional(t *testing.T) {
	const (
		name = "overrides.json"
		key  = conditionalPrefix + "/overrides/tenant/" + name
	)
	var (
		ctx     = context.Background()
		keypath = backend.KeyPath{"overrides", "tenant"}
	)

	f, cfg := newFakeConditionalS3(t, modeHonour)
	rw := newTestVersionedReaderWriter(t, cfg)
	f.reset()

	// create
	v1, err := rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, backend.VersionNew)
	require.NoError(t, err)
	puts := f.recorded(http.MethodPut)
	require.Len(t, puts, 1)
	assert.Equal(t, key, puts[0].key)
	assert.Equal(t, "*", puts[0].header.Get("If-None-Match"))
	assert.Empty(t, puts[0].header.Get("If-Match"))
	assert.Empty(t, f.recorded(http.MethodGet), "a conditional write doesn't read the object first")
	stored, ok := f.object(key)
	require.True(t, ok)
	assert.Equal(t, stored.etag, string(v1), "the version is the ETag of the PUT response")

	// the object exists, so it isn't new anymore
	_, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, backend.VersionNew)
	require.ErrorIs(t, err, backend.ErrVersionDoesNotMatch)

	// update
	f.reset()
	v2, err := rw.WriteVersioned(ctx, name, keypath, strings.NewReader(`{"a":1}`), 7, v1)
	require.NoError(t, err)
	assert.NotEqual(t, v1, v2)
	puts = f.recorded(http.MethodPut)
	require.Len(t, puts, 1)
	assert.Equal(t, `"`+string(v1)+`"`, puts[0].header.Get("If-Match"))
	assert.Empty(t, puts[0].header.Get("If-None-Match"))
	assert.Empty(t, f.recorded(http.MethodGet))

	// stale version
	_, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, v1)
	require.ErrorIs(t, err, backend.ErrVersionDoesNotMatch)
	stored, _ = f.object(key)
	assert.Equal(t, `{"a":1}`, string(stored.body), "a failed write doesn't change the object")

	// the object was deleted since the version was read
	require.NoError(t, rw.Delete(ctx, name, keypath, nil))
	_, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, v2)
	require.ErrorIs(t, err, backend.ErrVersionDoesNotMatch)

	// a version that is no ETag is rejected without sending a request
	f.reset()
	for _, version := range []backend.Version{"", "*", `"quoted"`} {
		_, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, version)
		require.ErrorIs(t, err, backend.ErrVersionInvalid, "version %q", version)
	}
	assert.Empty(t, f.recorded(http.MethodPut))

	assert.True(t, rw.conditionalWrites.Load())
}

func TestWriteVersionedConflict(t *testing.T) {
	f, cfg := newFakeConditionalS3(t, modeHonour)
	rw := newTestVersionedReaderWriter(t, cfg)

	// a concurrent request is modifying the object
	f.setMode(modeConflict)
	_, err := rw.WriteVersioned(context.Background(), "overrides.json", backend.KeyPath{"overrides"}, strings.NewReader("{}"), 2, backend.VersionNew)
	require.ErrorIs(t, err, backend.ErrVersionDoesNotMatch)
	assert.True(t, rw.conditionalWrites.Load())
}

func TestWriteVersionedFallsBackWhenProbeFails(t *testing.T) {
	tests := []struct {
		name string
		mode conditionalMode
	}{
		{name: "backend ignores the precondition", mode: modeIgnore},
		{name: "backend returns not implemented", mode: modeNotImplemented},
		{name: "unexpected error", mode: modeForbidden},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			const name = "overrides.json"
			var (
				ctx     = context.Background()
				keypath = backend.KeyPath{"overrides", "tenant"}
			)

			f, cfg := newFakeConditionalS3(t, tc.mode)
			rw := newTestVersionedReaderWriter(t, cfg)
			require.False(t, rw.conditionalWrites.Load())
			f.reset()

			v1, err := rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, backend.VersionNew)
			require.NoError(t, err)

			// the object exists, so it isn't new anymore
			_, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, backend.VersionNew)
			require.ErrorIs(t, err, backend.ErrVersionDoesNotMatch)

			v2, err := rw.WriteVersioned(ctx, name, keypath, strings.NewReader(`{"a":1}`), 7, v1)
			require.NoError(t, err)
			assert.NotEqual(t, v1, v2)

			_, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, v1)
			require.ErrorIs(t, err, backend.ErrVersionDoesNotMatch)

			for _, put := range f.recorded(http.MethodPut) {
				assert.Empty(t, put.header.Get("If-Match"))
				assert.Empty(t, put.header.Get("If-None-Match"))
			}
		})
	}
}

func TestWriteVersionedFallsBackWhenRejected(t *testing.T) {
	const name = "overrides.json"
	var (
		ctx     = context.Background()
		keypath = backend.KeyPath{"overrides", "tenant"}
		key     = conditionalPrefix + "/overrides/tenant/" + name
	)

	t.Run("seekable data is written by the fallback", func(t *testing.T) {
		f, cfg := newFakeConditionalS3(t, modeHonour)
		rw := newTestVersionedReaderWriter(t, cfg)
		require.True(t, rw.conditionalWrites.Load())

		// the backend stops accepting preconditions after startup
		f.setMode(modeNotImplemented)
		version, err := rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, backend.VersionNew)
		require.NoError(t, err)
		assert.NotEmpty(t, version)
		assert.False(t, rw.conditionalWrites.Load())

		stored, ok := f.object(key)
		require.True(t, ok)
		assert.Equal(t, "{}", string(stored.body))
	})

	t.Run("data that can't be rewound fails the request", func(t *testing.T) {
		f, cfg := newFakeConditionalS3(t, modeHonour)
		rw := newTestVersionedReaderWriter(t, cfg)

		f.setMode(modeNotImplemented)
		_, err := rw.WriteVersioned(ctx, name, keypath, struct{ io.Reader }{strings.NewReader("{}")}, 2, backend.VersionNew)
		require.ErrorIs(t, err, errConditionalWritesUnsupported)
		assert.False(t, rw.conditionalWrites.Load())

		// the next request uses the fallback
		_, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, backend.VersionNew)
		require.NoError(t, err)
	})
}
