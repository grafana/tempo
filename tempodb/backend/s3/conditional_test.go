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
	"time"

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
	// modeLoseResponse evaluates the preconditions and stores the object, but responds with an
	// error once, as if the response was lost. Then it switches to modeHonour.
	modeLoseResponse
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
	// failGets makes reading objects fail
	failGets bool
	// probeDelay delays the response to probes, so requests overlap with them
	probeDelay time.Duration
	// noneMatchMode, if set, is how requests with an If-None-Match header are treated, instead of mode
	noneMatchMode *conditionalMode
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

func (f *fakeConditionalS3) setFailGets(fail bool) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.failGets = fail
}

func (f *fakeConditionalS3) setNoneMatchMode(mode conditionalMode) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.noneMatchMode = &mode
}

func (f *fakeConditionalS3) setProbeDelay(delay time.Duration) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	f.probeDelay = delay
}

func (f *fakeConditionalS3) delayProbe(r *http.Request) {
	if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, probeObjectPrefix) {
		return
	}
	f.mtx.Lock()
	delay := f.probeDelay
	f.mtx.Unlock()
	time.Sleep(delay)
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
	f.delayProbe(r)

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
	case r.Method == http.MethodGet && f.failGets:
		writeFakeError(w, http.StatusForbidden, "AccessDenied")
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
		mode := f.mode
		if ifNoneMatch != "" && f.noneMatchMode != nil {
			mode = *f.noneMatchMode
		}
		current, exists := f.objects[key]
		evaluate := mode == modeHonour || mode == modeLoseResponse
		switch {
		case mode == modeNotImplemented:
			writeFakeError(w, http.StatusNotImplemented, "NotImplemented")
			return
		case mode == modeBadRequest:
			writeFakeError(w, http.StatusBadRequest, "InvalidArgument")
			return
		case mode == modeForbidden:
			writeFakeError(w, http.StatusForbidden, "AccessDenied")
			return
		case mode == modeConflict:
			writeFakeError(w, http.StatusConflict, "ConditionalRequestConflict")
			return
		case evaluate && ifNoneMatch == "*" && exists:
			writeFakeError(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		case evaluate && ifMatch != "" && !exists:
			writeFakeError(w, http.StatusNotFound, "NoSuchKey")
			return
		case evaluate && ifMatch != "" && ifMatch != `"`+current.etag+`"`:
			writeFakeError(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
	}

	f.stored++
	etag := fmt.Sprintf("etag-%d", f.stored)
	f.objects[key] = fakeObject{body: body, etag: etag}

	if f.mode == modeLoseResponse {
		f.mode = modeHonour
		writeFakeError(w, http.StatusInternalServerError, "InternalError")
		return
	}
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

// newProbedReaderWriter returns a client that probed the backend, with no requests recorded.
func newProbedReaderWriter(t *testing.T, f *fakeConditionalS3, cfg *Config) *readerWriter {
	t.Helper()

	rw := newTestVersionedReaderWriter(t, cfg)
	rw.probeConditionalWrites(context.Background(), backend.KeyPath{"overrides"})
	f.reset()
	return rw
}

func isProbe(req recordedRequest) bool {
	return strings.Contains(req.key, probeObjectPrefix)
}

// probes returns the number of probes, each with its own probe object.
func probes(f *fakeConditionalS3) int {
	keys := map[string]struct{}{}
	for _, put := range f.recorded(http.MethodPut) {
		if isProbe(put) {
			keys[put.key] = struct{}{}
		}
	}
	return len(keys)
}

func writePuts(f *fakeConditionalS3) []recordedRequest {
	var out []recordedRequest
	for _, put := range f.recorded(http.MethodPut) {
		if !isProbe(put) {
			out = append(out, put)
		}
	}
	return out
}

func TestProbeConditionalWrites(t *testing.T) {
	const (
		ifMatch     = "If-Match"
		ifNoneMatch = "If-None-Match"
	)

	tests := []struct {
		name string
		mode conditionalMode
		// noneMatchMode is how the backend treats If-None-Match, if it differs from mode
		noneMatchMode *conditionalMode
		expected      conditionalWriteSupport
		// expectedPuts is the precondition header of each request of the probe
		expectedPuts  []string
		expectDeletes int
	}{
		{
			name:          "backend honours both preconditions",
			mode:          modeHonour,
			expected:      conditionalWritesSupported,
			expectedPuts:  []string{ifMatch, ifNoneMatch, ifNoneMatch},
			expectDeletes: 1,
		},
		{
			name:          "backend ignores If-Match",
			mode:          modeIgnore,
			expected:      conditionalWritesUnsupported,
			expectedPuts:  []string{ifMatch},
			expectDeletes: 1,
		},
		{
			name:         "backend rejects If-Match with not implemented",
			mode:         modeNotImplemented,
			expected:     conditionalWritesUnsupported,
			expectedPuts: []string{ifMatch},
		},
		{
			name:         "backend rejects If-Match with bad request",
			mode:         modeBadRequest,
			expected:     conditionalWritesUnknown,
			expectedPuts: []string{ifMatch},
		},
		{
			name:         "unexpected error for If-Match",
			mode:         modeForbidden,
			expected:     conditionalWritesUnknown,
			expectedPuts: []string{ifMatch},
		},
		{
			name:          "backend honours If-Match but ignores If-None-Match",
			mode:          modeHonour,
			noneMatchMode: ptrTo(modeIgnore),
			expected:      conditionalWritesUnsupported,
			expectedPuts:  []string{ifMatch, ifNoneMatch, ifNoneMatch},
			expectDeletes: 1,
		},
		{
			name:          "backend honours If-Match but rejects If-None-Match with not implemented",
			mode:          modeHonour,
			noneMatchMode: ptrTo(modeNotImplemented),
			expected:      conditionalWritesUnsupported,
			expectedPuts:  []string{ifMatch, ifNoneMatch},
			expectDeletes: 1,
		},
		{
			name:          "backend honours If-Match but rejects If-None-Match with bad request",
			mode:          modeHonour,
			noneMatchMode: ptrTo(modeBadRequest),
			expected:      conditionalWritesUnknown,
			expectedPuts:  []string{ifMatch, ifNoneMatch},
			expectDeletes: 1,
		},
		{
			// the request that creates the probe object is applied but its response is lost, the
			// retry fails because the object exists
			name:          "response of the request that creates the object is lost",
			mode:          modeLoseResponse,
			expected:      conditionalWritesUnknown,
			expectedPuts:  []string{ifMatch, ifNoneMatch, ifNoneMatch},
			expectDeletes: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, cfg := newFakeConditionalS3(t, tc.mode)
			if tc.noneMatchMode != nil {
				f.setNoneMatchMode(*tc.noneMatchMode)
			}
			rw := newTestVersionedReaderWriter(t, cfg)
			f.reset()

			rw.probeConditionalWrites(context.Background(), backend.KeyPath{"overrides", "tenant"})
			assert.Equal(t, tc.expected, rw.support())

			puts := f.recorded(http.MethodPut)
			require.Len(t, puts, len(tc.expectedPuts))
			prefix := conditionalPrefix + "/overrides/tenant/" + probeObjectPrefix
			assert.True(t, strings.HasPrefix(puts[0].key, prefix), "probe key %q is not next to the written object", puts[0].key)
			for i, header := range tc.expectedPuts {
				assert.Equal(t, puts[0].key, puts[i].key, "the probe uses a single object")
				switch header {
				case ifMatch:
					assert.Regexp(t, `^"[0-9a-f]{32}"$`, puts[i].header.Get(ifMatch), "request %d", i)
					assert.Empty(t, puts[i].header.Get(ifNoneMatch), "request %d", i)
				case ifNoneMatch:
					assert.Equal(t, "*", puts[i].header.Get(ifNoneMatch), "request %d", i)
					assert.Empty(t, puts[i].header.Get(ifMatch), "request %d", i)
				}
			}

			// the probe object is deleted once a request of the probe may have created it
			assert.Len(t, f.recorded(http.MethodDelete), tc.expectDeletes)
			_, exists := f.object(puts[0].key)
			assert.False(t, exists, "probe object was left behind")
		})
	}
}

func ptrTo[T any](v T) *T {
	return &v
}

func TestNewVersionedReaderWriterDoesNotProbe(t *testing.T) {
	f, cfg := newFakeConditionalS3(t, modeHonour)
	rw := newTestVersionedReaderWriter(t, cfg)

	assert.Empty(t, f.recorded(http.MethodPut))
	assert.Equal(t, conditionalWritesUnknown, rw.support())
}

func TestWriteVersionedProbesOnFirstWrite(t *testing.T) {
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

	v1, err := rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, backend.VersionNew)
	require.NoError(t, err)
	assert.Equal(t, conditionalWritesSupported, rw.support())

	puts := f.recorded(http.MethodPut)
	require.NotEmpty(t, puts)
	assert.True(t, strings.HasPrefix(puts[0].key, conditionalPrefix+"/overrides/tenant/"+probeObjectPrefix), "first request is not the probe: %q", puts[0].key)
	assert.Equal(t, 1, probes(f))
	writes := writePuts(f)
	require.Len(t, writes, 1)
	assert.Equal(t, key, writes[0].key)
	assert.Equal(t, "*", writes[0].header.Get("If-None-Match"))

	_, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader(`{"a":1}`), 7, v1)
	require.NoError(t, err)
	assert.Equal(t, 1, probes(f), "the backend is only probed once")
	assert.Len(t, writePuts(f), 2)
}

func TestWriteVersionedSharesUnclearProbe(t *testing.T) {
	var (
		ctx     = context.Background()
		keypath = backend.KeyPath{"overrides", "tenant"}
	)

	// the probe can't tell, and the writes overlap with it
	f, cfg := newFakeConditionalS3(t, modeForbidden)
	f.setProbeDelay(time.Second)
	rw := newTestVersionedReaderWriter(t, cfg)

	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := rw.WriteVersioned(ctx, fmt.Sprintf("overrides-%d.json", i), keypath, strings.NewReader("{}"), 2, backend.VersionNew)
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	assert.Equal(t, 1, probes(f), "the writes didn't share the probe")
	assert.Len(t, writePuts(f), 20)
	assert.Equal(t, conditionalWritesUnknown, rw.support())
}

func TestWriteVersionedStopsWaitingForProbe(t *testing.T) {
	f, cfg := newFakeConditionalS3(t, modeHonour)
	f.setProbeDelay(time.Second)
	rw := newTestVersionedReaderWriter(t, cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := rw.WriteVersioned(ctx, "overrides.json", backend.KeyPath{"overrides", "tenant"}, strings.NewReader("{}"), 2, backend.VersionNew)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 500*time.Millisecond, "the write waited for the probe")
	assert.Empty(t, writePuts(f))

	// the probe isn't canceled with the request
	assert.Eventually(t, func() bool {
		return rw.support() == conditionalWritesSupported
	}, 5*time.Second, 10*time.Millisecond)
}

func TestWriteVersionedProbesOnce(t *testing.T) {
	var (
		ctx     = context.Background()
		keypath = backend.KeyPath{"overrides", "tenant"}
	)

	f, cfg := newFakeConditionalS3(t, modeHonour)
	rw := newTestVersionedReaderWriter(t, cfg)

	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := rw.WriteVersioned(ctx, fmt.Sprintf("overrides-%d.json", i), keypath, strings.NewReader("{}"), 2, backend.VersionNew)
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	assert.Equal(t, 1, probes(f))
	assert.Len(t, writePuts(f), 20)
	assert.Equal(t, conditionalWritesSupported, rw.support())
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
	rw := newProbedReaderWriter(t, f, cfg)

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
	_, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader(`{"b":2}`), 7, backend.VersionNew)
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

	assert.Equal(t, conditionalWritesSupported, rw.support())
}

func TestWriteVersionedConflict(t *testing.T) {
	f, cfg := newFakeConditionalS3(t, modeHonour)
	rw := newProbedReaderWriter(t, f, cfg)

	// a concurrent request is modifying the object
	f.setMode(modeConflict)
	_, err := rw.WriteVersioned(context.Background(), "overrides.json", backend.KeyPath{"overrides"}, strings.NewReader("{}"), 2, backend.VersionNew)
	require.ErrorIs(t, err, backend.ErrVersionDoesNotMatch)
	assert.Equal(t, conditionalWritesSupported, rw.support())
}

func TestWriteVersionedLostResponse(t *testing.T) {
	const (
		name = "overrides.json"
		key  = conditionalPrefix + "/overrides/tenant/" + name
	)
	var (
		ctx     = context.Background()
		keypath = backend.KeyPath{"overrides", "tenant"}
	)

	tests := []struct {
		name   string
		update bool
	}{
		{name: "new object"},
		{name: "update", update: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, cfg := newFakeConditionalS3(t, modeHonour)
			rw := newProbedReaderWriter(t, f, cfg)

			version := backend.VersionNew
			if tc.update {
				var err error
				version, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, backend.VersionNew)
				require.NoError(t, err)
			}

			// the write is applied but its response is lost, minio retries it and the retry fails
			// its preconditions
			f.setMode(modeLoseResponse)
			f.reset()
			got, err := rw.WriteVersioned(ctx, name, keypath, strings.NewReader(`{"a":1}`), 7, version)
			require.NoError(t, err)
			assert.Len(t, f.recorded(http.MethodPut), 2, "minio didn't retry the write")

			stored, ok := f.object(key)
			require.True(t, ok)
			assert.Equal(t, `{"a":1}`, string(stored.body))
			assert.Equal(t, stored.etag, string(got))
		})
	}
}

func TestWriteVersionedContentAlreadyStored(t *testing.T) {
	const name = "overrides.json"
	var (
		ctx     = context.Background()
		keypath = backend.KeyPath{"overrides", "tenant"}
	)

	f, cfg := newFakeConditionalS3(t, modeHonour)
	rw := newProbedReaderWriter(t, f, cfg)

	v1, err := rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, backend.VersionNew)
	require.NoError(t, err)
	_, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader(`{"a":1}`), 7, v1)
	require.NoError(t, err)

	// the object already has the content, but the write wasn't retried, so the version mismatch
	// is returned without reading the object
	f.reset()
	_, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader(`{"a":1}`), 7, v1)
	require.ErrorIs(t, err, backend.ErrVersionDoesNotMatch)
	_, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader(`{"a":1}`), 7, backend.VersionNew)
	require.ErrorIs(t, err, backend.ErrVersionDoesNotMatch)
	assert.Empty(t, f.recorded(http.MethodGet))
}

func TestWriteVersionedLostResponseReadFails(t *testing.T) {
	f, cfg := newFakeConditionalS3(t, modeHonour)
	rw := newProbedReaderWriter(t, f, cfg)

	// the retry of the write fails its preconditions, and the object can't be read back to compare
	// it, so it's unknown if the write was applied
	f.setMode(modeLoseResponse)
	f.setFailGets(true)
	_, err := rw.WriteVersioned(context.Background(), "overrides.json", backend.KeyPath{"overrides", "tenant"}, strings.NewReader("{}"), 2, backend.VersionNew)
	require.Error(t, err)
	assert.NotErrorIs(t, err, backend.ErrVersionDoesNotMatch)
	assert.ErrorContains(t, err, "AccessDenied")
	assert.Len(t, f.recorded(http.MethodPut), 2, "minio didn't retry the write")
	assert.NotEmpty(t, f.recorded(http.MethodGet), "the object wasn't read back")
}

func TestWriteVersionedFallsBackWhenProbeFails(t *testing.T) {
	tests := []struct {
		name         string
		mode         conditionalMode
		expected     conditionalWriteSupport
		expectProbes int
	}{
		{name: "backend ignores the precondition", mode: modeIgnore, expected: conditionalWritesUnsupported, expectProbes: 1},
		{name: "backend returns not implemented", mode: modeNotImplemented, expected: conditionalWritesUnsupported, expectProbes: 1},
		// the backend is probed again by every write until the probe can tell
		{name: "backend returns bad request", mode: modeBadRequest, expected: conditionalWritesUnknown, expectProbes: 4},
		{name: "unexpected error", mode: modeForbidden, expected: conditionalWritesUnknown, expectProbes: 4},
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

			assert.Equal(t, tc.expected, rw.support())
			assert.Equal(t, tc.expectProbes, probes(f))
			for _, put := range writePuts(f) {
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

	f, cfg := newFakeConditionalS3(t, modeHonour)
	rw := newProbedReaderWriter(t, f, cfg)
	require.Equal(t, conditionalWritesSupported, rw.support())

	// the backend stops accepting preconditions after the probe, the request fails
	f.setMode(modeNotImplemented)
	_, err := rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, backend.VersionNew)
	require.ErrorIs(t, err, errConditionalWritesUnsupported)
	assert.Equal(t, conditionalWritesUnsupported, rw.support())

	// the next request uses the fallback, without probing the backend again
	v1, err := rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, backend.VersionNew)
	require.NoError(t, err)
	assert.Zero(t, probes(f))

	stored, ok := f.object(key)
	require.True(t, ok)
	assert.Equal(t, "{}", string(stored.body))

	// the backend accepts preconditions again, which a recheck finds
	f.setMode(modeHonour)
	f.reset()
	rw.conditionalWrites.recheckInterval = 0
	_, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader(`{"a":1}`), 7, v1)
	require.NoError(t, err)
	assert.Equal(t, conditionalWritesSupported, rw.support())

	assert.Equal(t, 1, probes(f))
	writes := writePuts(f)
	require.Len(t, writes, 1)
	assert.Equal(t, `"`+string(v1)+`"`, writes[0].header.Get("If-Match"))
}

func TestWriteVersionedRechecksUnsupported(t *testing.T) {
	const name = "overrides.json"
	var (
		ctx     = context.Background()
		keypath = backend.KeyPath{"overrides", "tenant"}
	)

	f, cfg := newFakeConditionalS3(t, modeNotImplemented)
	rw := newTestVersionedReaderWriter(t, cfg)

	version, err := rw.WriteVersioned(ctx, name, keypath, strings.NewReader("{}"), 2, backend.VersionNew)
	require.NoError(t, err)
	require.Equal(t, conditionalWritesUnsupported, rw.support())
	require.Equal(t, 1, probes(f))

	write := func(body string) {
		t.Helper()
		version, err = rw.WriteVersioned(ctx, name, keypath, strings.NewReader(body), int64(len(body)), version)
		require.NoError(t, err)
	}

	// the backend isn't probed again within the interval
	f.setMode(modeHonour)
	write(`{"a":1}`)
	assert.Equal(t, 1, probes(f))
	assert.Equal(t, conditionalWritesUnsupported, rw.support())

	// a recheck that can't tell keeps the backend unsupported until the next recheck
	rw.conditionalWrites.recheckInterval = 0
	f.setMode(modeForbidden)
	checkedAt := rw.conditionalWrites.checkedAt.Load()
	write(`{"b":2}`)
	assert.Equal(t, 2, probes(f))
	assert.Equal(t, conditionalWritesUnsupported, rw.support())
	assert.Greater(t, rw.conditionalWrites.checkedAt.Load(), checkedAt)

	rw.conditionalWrites.recheckInterval = time.Hour
	f.setMode(modeHonour)
	write(`{"c":3}`)
	assert.Equal(t, 2, probes(f))

	// a recheck finds the backend supports conditional writes
	rw.conditionalWrites.recheckInterval = 0
	write(`{"d":4}`)
	assert.Equal(t, 3, probes(f))
	assert.Equal(t, conditionalWritesSupported, rw.support())
	puts := writePuts(f)
	assert.NotEmpty(t, puts[len(puts)-1].header.Get("If-Match"))
}
