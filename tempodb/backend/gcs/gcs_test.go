package gcs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/googleapi"
	raw "google.golang.org/api/storage/v1"

	"github.com/grafana/tempo/v3/tempodb/backend"
)

func TestHedge(t *testing.T) {
	tests := []struct {
		name                   string
		returnIn               time.Duration
		hedgeAt                time.Duration
		expectedHedgedRequests int32
	}{
		{
			name:                   "hedge disabled",
			expectedHedgedRequests: 1,
		},
		{
			name:                   "hedge enabled doesn't hit",
			hedgeAt:                time.Hour,
			expectedHedgedRequests: 1,
		},
		{
			name:                   "hedge enabled and hits",
			hedgeAt:                time.Millisecond,
			returnIn:               100 * time.Millisecond,
			expectedHedgedRequests: 2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			count := int32(0)
			server := fakeServer(t, tc.returnIn, &count)

			r, w, _, err := New(&Config{
				BucketName:        "blerg",
				Insecure:          true,
				Endpoint:          server.URL,
				HedgeRequestsAt:   tc.hedgeAt,
				HedgeRequestsUpTo: 2,
			})
			require.NoError(t, err)

			ctx := context.Background()

			// the first call on each client initiates an extra http request
			// clearing that here
			_, _, _ = r.Read(ctx, "object", []string{"test"}, nil)
			time.Sleep(tc.returnIn)
			atomic.StoreInt32(&count, 0)

			// calls that should hedge
			_, _, _ = r.Read(ctx, "object", []string{"test"}, nil)
			time.Sleep(tc.returnIn)
			assert.Equal(t, tc.expectedHedgedRequests, atomic.LoadInt32(&count))
			atomic.StoreInt32(&count, 0)

			_ = r.ReadRange(ctx, "object", []string{"test"}, 10, []byte{}, nil)
			time.Sleep(tc.returnIn)
			assert.Equal(t, tc.expectedHedgedRequests, atomic.LoadInt32(&count))
			atomic.StoreInt32(&count, 0)

			// calls that should not hedge
			_, _ = r.List(ctx, []string{"test"})
			assert.Equal(t, int32(1), atomic.LoadInt32(&count))
			atomic.StoreInt32(&count, 0)

			_ = w.Write(ctx, "object", []string{"test"}, bytes.NewReader([]byte{}), 0, nil)
			assert.Equal(t, int32(1), atomic.LoadInt32(&count))
			atomic.StoreInt32(&count, 0)
		})
	}
}

func TestReadError(t *testing.T) {
	errA := storage.ErrObjectNotExist
	errB := readError(errA)
	assert.Equal(t, backend.ErrDoesNotExist, errB)

	wups := fmt.Errorf("wups")
	errB = readError(wups)
	assert.Equal(t, wups, errB)
}

// goAwayMsg is the error text observed from the storage front end when it sheds load.
// The HTTP/2 error type in the standard library is unexported, so it can only be matched by text.
const goAwayMsg = `http2: server sent GOAWAY and closed the connection; LastStreamID=465, ErrCode=ENHANCE_YOUR_CALM, debug="dos_requested_immediate_goaway"`

func TestThrottleError(t *testing.T) {
	tooMany := &googleapi.Error{Code: http.StatusTooManyRequests, Body: "<html>429 Too Many Requests</html>"}
	goAway := &url.Error{Op: "Get", URL: "https://storage.googleapis.com/b/o", Err: errors.New(goAwayMsg)}

	tcs := []struct {
		name      string
		in        error
		throttled bool
	}{
		{"nil", nil, false},
		{"429", tooMany, true},
		{"wrapped 429", fmt.Errorf("failed to close: %w", tooMany), true},
		{"goaway enhance your calm", goAway, true},
		{"wrapped goaway", fmt.Errorf("failed to read tenant index proto: %w", goAway), true},
		{"500 is not a throttle", &googleapi.Error{Code: http.StatusInternalServerError}, false},
		{"404 is not a throttle", &googleapi.Error{Code: http.StatusNotFound}, false},
		{"other goaway is not a throttle", errors.New("http2: server sent GOAWAY and closed the connection; LastStreamID=1, ErrCode=NO_ERROR"), false},
		{"plain error", errors.New("wups"), false},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			out := throttleError(tc.in)
			if tc.in == nil {
				require.NoError(t, out)
				return
			}
			assert.Equal(t, tc.throttled, errors.Is(out, backend.ErrThrottled))
			// the original error is never lost, so logs and traces still show the real cause
			assert.ErrorIs(t, out, tc.in)
			if !tc.throttled {
				assert.Equal(t, tc.in, out, "non-throttle errors must pass through unchanged")
			}
		})
	}

	// classification is idempotent
	once := throttleError(tooMany)
	assert.Equal(t, once, throttleError(once))
}

func TestReadError_Throttled(t *testing.T) {
	out := readError(&googleapi.Error{Code: http.StatusTooManyRequests})
	assert.ErrorIs(t, out, backend.ErrThrottled)
	assert.NotErrorIs(t, out, backend.ErrDoesNotExist)

	// not found stays not found and is never reported as a throttle
	out = readError(storage.ErrObjectNotExist)
	assert.ErrorIs(t, out, backend.ErrDoesNotExist)
	assert.NotErrorIs(t, out, backend.ErrThrottled)
}

// TestWrite_Throttled covers the failure seen in production: the bucket rejects an upload
// with a 429. The client does not retry an upload with no preconditions, so the error
// must reach the caller classified as a throttle.
func TestWrite_Throttled(t *testing.T) {
	var calls int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`<html><body><h1>429 Too Many Requests</h1><p>This bucket has exceeded its individual request rate (QPS) limit.</p></body></html>`))
	}))
	server.StartTLS()
	t.Cleanup(server.Close)

	// New confirms the bucket with a GET, which the client retries on 429 without bound,
	// so skip that and throttle only the upload.
	_, w, _, err := NewNoConfirm(&Config{BucketName: "blerg", Insecure: true, Endpoint: server.URL})
	require.NoError(t, err)

	err = w.Write(context.Background(), "index.pb.zst", backend.KeyPath{"tenant"}, strings.NewReader("data"), 4, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, backend.ErrThrottled)
	var gerr *googleapi.Error
	require.ErrorAs(t, err, &gerr, "the underlying error must stay reachable")
	assert.Equal(t, http.StatusTooManyRequests, gerr.Code)
	assert.GreaterOrEqual(t, atomic.LoadInt32(&calls), int32(1))
}

func TestObjectConfigAttributes(t *testing.T) {
	tests := []struct {
		name           string
		cacheControl   string
		metadata       map[string]string
		expectedObject raw.Object
	}{
		{
			name:           "cache controle enabled",
			cacheControl:   "no-cache",
			expectedObject: raw.Object{Name: "test/object", Bucket: "blerg2", CacheControl: "no-cache"},
		},
		{
			name:           "medata set",
			metadata:       map[string]string{"one": "1"},
			expectedObject: raw.Object{Name: "test/object", Bucket: "blerg2", Metadata: map[string]string{"one": "1"}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rawObject := raw.Object{}
			server := fakeServerWithObjectAttributes(t, &rawObject)

			_, w, _, err := New(&Config{
				BucketName:         "blerg2",
				Endpoint:           server.URL,
				Insecure:           true,
				ObjectCacheControl: tc.cacheControl,
				ObjectMetadata:     tc.metadata,
			})
			require.NoError(t, err)

			ctx := context.Background()

			_ = w.Write(ctx, "object", []string{"test"}, bytes.NewReader([]byte{}), 0, nil)
			assert.Equal(t, tc.expectedObject, rawObject)
		})
	}
}

func TestRetry_MarkBlockCompacted(t *testing.T) {
	var reqCounts sync.Map

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/b/blerg":
			_, _ = w.Write([]byte(`{}`))
		default:
			val, _ := reqCounts.LoadOrStore(r.URL.Path, &atomic.Int32{})
			if atomicCounter, ok := val.(*atomic.Int32); ok {
				atomicCounter.Add(1)
			}

			// First two requests fail, third succeeds for each path.
			if val.(*atomic.Int32).Load() <= 2 {
				w.WriteHeader(503)
				return
			}
			_, _ = w.Write([]byte(`{"done": true}`))
		}
	}))
	server.StartTLS()
	t.Cleanup(server.Close)

	_, _, c, err := New(&Config{
		BucketName: "blerg",
		Insecure:   true,
		Endpoint:   server.URL,
		MaxRetries: 3,
	})
	require.NoError(t, err)

	id, err := uuid.NewUUID()
	require.NoError(t, err)

	require.NoError(t, c.MarkBlockCompacted(id, "tenant"))

	reqCounts.Range(func(key, value any) bool {
		urlPath := key.(string)
		require.Equal(t, int32(3), value.(*atomic.Int32).Load(), "should attempt 3 times for %s", urlPath)
		return true
	})
}

func TestRetry_ClearBlock(t *testing.T) {
	var reqCounts sync.Map

	type requestInfo struct {
		method string
		count  int32
	}

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/b/blerg":
			_, _ = w.Write([]byte(`{}`))
		default:
			// Increment the request count for this path

			val, _ := reqCounts.LoadOrStore(r.URL.Path, &requestInfo{method: r.Method})
			info := val.(*requestInfo)
			count := atomic.AddInt32(&info.count, 1)

			// First two requests fail, third succeeds for each path.
			if count <= 2 {
				atomic.AddInt32(&count, 1)
				w.WriteHeader(503)
				return
			}

			switch r.Method {
			case http.MethodDelete:
				_, _ = w.Write([]byte(`{"done": true}`))
			case http.MethodGet:
				_, _ = w.Write([]byte(`
				{
            "kind": "storage#objects",
            "items": [
                {"name": "tenant/8d1b6283-ec0c-11f0-b403-c4c6e623a3a3/meta.json", "bucket": "blerg", "size": "123"},
                {"name": "tenant/8d1b6283-ec0c-11f0-b403-c4c6e623a3a3/compacted.meta.json", "bucket": "blerg", "size": "124"}
            ]
        }
				`))

			}
		}
	}))
	server.StartTLS()
	t.Cleanup(server.Close)

	_, _, c, err := New(&Config{
		BucketName: "blerg",
		Insecure:   true,
		Endpoint:   server.URL,
		MaxRetries: 3,
	})
	require.NoError(t, err)

	id, err := uuid.NewUUID()
	require.NoError(t, err)

	require.NoError(t, c.ClearBlock(id, "tenant"))

	reqCounts.Range(func(key, value any) bool {
		urlPath := key.(string)
		info := value.(*requestInfo)

		require.Equal(t, int32(3), atomic.LoadInt32(&info.count), "should attempt 3 times for %s", urlPath)

		if strings.HasSuffix(urlPath, "meta.json") {
			require.Equal(t, http.MethodDelete, info.method, "should be delete method for %s", urlPath)
		} else {
			require.Equal(t, http.MethodGet, info.method, "should be delete method for %s", urlPath)
		}

		return true
	})
}

// CompactedBlockMeta's NotFound path (blocklist/poller.go's pollBlock treats it
// as a benign "block in an intermediate state", not a poll error) has no
// coverage: readError's classification is unit tested in isolation, but
// nothing confirms CompactedBlockMeta actually routes a real 404 through it.
func TestCompactedBlockMeta_NotFound(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/b/blerg":
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error": {"code": 404, "message": "not found"}}`))
		}
	}))
	server.StartTLS()
	t.Cleanup(server.Close)

	_, _, c, err := New(&Config{
		BucketName: "blerg",
		Insecure:   true,
		Endpoint:   server.URL,
	})
	require.NoError(t, err)

	id, err := uuid.NewUUID()
	require.NoError(t, err)

	_, err = c.CompactedBlockMeta(id, "tenant")
	require.Error(t, err)
	require.True(t, errors.Is(err, backend.ErrDoesNotExist))
}

func fakeServer(t *testing.T, returnIn time.Duration, counter *int32) *httptest.Server {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(returnIn)

		atomic.AddInt32(counter, 1)
		_, _ = w.Write([]byte(`{}`))
	}))
	server.StartTLS()
	t.Cleanup(server.Close)

	return server
}

func fakeServerWithObjectAttributes(t *testing.T, o *raw.Object) *httptest.Server {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check that we are making the call to update the attributes before attempting to decode the request body.
		if strings.HasPrefix(r.RequestURI, "/upload/storage/v1/b/blerg2") {

			_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			require.NoError(t, err)

			reader := multipart.NewReader(r.Body, params["boundary"])
			defer r.Body.Close()

			for {
				part, err := reader.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				defer part.Close()

				if part.Header.Get("Content-Type") == "application/json" {
					err = json.NewDecoder(part).Decode(&o)
					require.NoError(t, err)
				}
			}
		}

		_, _ = w.Write([]byte(`{}`))
	}))
	server.StartTLS()
	t.Cleanup(server.Close)

	return server
}

func TestObjectWithPrefix(t *testing.T) {
	tests := []struct {
		name        string
		prefix      string
		objectName  string
		keyPath     backend.KeyPath
		httpHandler func(t *testing.T) http.HandlerFunc
	}{
		{
			name:       "with prefix",
			prefix:     "test_storage",
			objectName: "object",
			keyPath:    backend.KeyPath{"test_path"},
			httpHandler: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.Method == "GET" {
						_, _ = w.Write([]byte(`
						{
							"location": "US",
							"storageClass": "STANDARD"
						}
						`))
						return
					}

					assert.Equal(t, "/upload/storage/v1/b/blerg/o", r.URL.Path)
					assert.True(t, r.URL.Query().Get("name") == "test_storage/test_path/object")
					_, _ = w.Write([]byte(`{}`))
				}
			},
		},
		{
			name:       "without prefix",
			objectName: "object",
			keyPath:    backend.KeyPath{"test_path"},
			httpHandler: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.Method == "GET" {
						_, _ = w.Write([]byte(`
						{
							"location": "US",
							"storageClass": "STANDARD"
						}
						`))
						return
					}

					assert.Equal(t, "/upload/storage/v1/b/blerg/o", r.URL.Path)
					assert.True(t, r.URL.Query().Get("name") == "test_path/object")
					_, _ = w.Write([]byte(`{}`))
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := testServer(t, tc.httpHandler(t))
			_, w, _, err := New(&Config{
				BucketName: "blerg",
				Endpoint:   server.URL,
				Insecure:   true,
				Prefix:     tc.prefix,
			})
			require.NoError(t, err)

			ctx := context.Background()
			err = w.Write(ctx, tc.objectName, tc.keyPath, bytes.NewReader([]byte{}), 0, nil)
			assert.NoError(t, err)
		})
	}
}

func TestDelete(t *testing.T) {
	tests := []struct {
		name        string
		prefix      string
		objectName  string
		keyPath     backend.KeyPath
		httpHandler func(t *testing.T) http.HandlerFunc
	}{
		{
			name:       "without prefix",
			prefix:     "",
			objectName: "object",
			keyPath:    backend.KeyPath{"test"},
			httpHandler: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.Method == "GET" {
						_, _ = w.Write([]byte(`
						{
							"location": "US",
							"storageClass": "STANDARD"
						}
						`))
						return
					}
					assert.Equal(t, "/b/blerg/o/test/object", r.URL.Path)
					_, _ = w.Write([]byte(`{}`))
				}
			},
		},
		{
			name:       "with prefix",
			prefix:     "test_storage",
			objectName: "object",
			keyPath:    backend.KeyPath{"test"},
			httpHandler: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.Method == "GET" {
						_, _ = w.Write([]byte(`
						{
							"location": "US",
							"storageClass": "STANDARD"
						}
						`))
						return
					}
					assert.Equal(t, "/b/blerg/o/test_storage/test/object", r.URL.Path)
					_, _ = w.Write([]byte(`{}`))
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := testServer(t, tc.httpHandler(t))
			_, w, _, err := New(&Config{
				BucketName: "blerg",
				Endpoint:   server.URL,
				Insecure:   true,
				Prefix:     tc.prefix,
			})
			require.NoError(t, err)

			ctx := context.Background()
			err = w.Delete(ctx, tc.objectName, tc.keyPath, nil)
			assert.NoError(t, err)
		})
	}
}

func TestListBlocksWithPrefix(t *testing.T) {
	tests := []struct {
		name              string
		prefix            string
		tenant            string
		liveBlockIDs      []uuid.UUID
		compactedBlockIDs []uuid.UUID
		noCompactBlockIDs []uuid.UUID
		httpHandler       func(t *testing.T) http.HandlerFunc
	}{
		{
			name:              "with prefix",
			prefix:            "a/b/c/",
			tenant:            "single-tenant",
			liveBlockIDs:      []uuid.UUID{uuid.MustParse("00000000-0000-0000-0000-000000000000")},
			compactedBlockIDs: []uuid.UUID{uuid.MustParse("00000000-0000-0000-0000-000000000001")},
			noCompactBlockIDs: []uuid.UUID{uuid.MustParse("00000000-0000-0000-0000-000000000000")},
			httpHandler: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.Method == "GET" {
						assert.Equal(t, "a/b/c/single-tenant/", r.URL.Query().Get("prefix"))

						_, _ = w.Write([]byte(`
						{
							"kind": "storage#objects",
							"items": [{
								"kind": "storage#object",
								"id": "1",
								"name": "a/b/c/single-tenant/00000000-0000-0000-0000-000000000000/meta.json",
								"bucket": "blerg",
								"storageClass": "STANDARD",
								"size": "1024",
								"timeCreated": "2024-03-01T00:00:00.000Z",
								"updated": "2024-03-01T00:00:00.000Z"
							}, {
								"kind": "storage#object",
								"id": "3",
								"name": "a/b/c/single-tenant/00000000-0000-0000-0000-000000000000/nocompact.flg",
								"bucket": "blerg",
								"storageClass": "STANDARD",
								"size": "0",
								"timeCreated": "2024-03-01T00:00:00.000Z",
								"updated": "2024-03-01T00:00:00.000Z"
							}, {
								"kind": "storage#object",
								"id": "2",
								"name": "a/b/c/single-tenant/00000000-0000-0000-0000-000000000001/meta.compacted.json",
								"bucket": "blerg",
								"storageClass": "STANDARD",
								"size": "1024",
								"timeCreated": "2024-03-01T00:00:00.000Z",
								"updated": "2024-03-01T00:00:00.000Z"
							}]
						}
						`))
						return
					}
				}
			},
		},
		{
			name:              "without prefix",
			prefix:            "",
			tenant:            "single-tenant",
			liveBlockIDs:      []uuid.UUID{uuid.MustParse("00000000-0000-0000-0000-000000000000")},
			compactedBlockIDs: []uuid.UUID{uuid.MustParse("00000000-0000-0000-0000-000000000001")},
			httpHandler: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.Method == "GET" {
						assert.Equal(t, "single-tenant/", r.URL.Query().Get("prefix"))

						_, _ = w.Write([]byte(`
						{
							"kind": "storage#objects",
							"items": [{
								"kind": "storage#object",
								"id": "1",
								"name": "single-tenant/00000000-0000-0000-0000-000000000000/meta.json",
								"bucket": "blerg",
								"storageClass": "STANDARD",
								"size": "1024",
								"timeCreated": "2024-03-01T00:00:00.000Z",
								"updated": "2024-03-01T00:00:00.000Z"
							}, {
								"kind": "storage#object",
								"id": "2",
								"name": "single-tenant/00000000-0000-0000-0000-000000000001/meta.compacted.json",
								"bucket": "blerg",
								"storageClass": "STANDARD",
								"size": "1024",
								"timeCreated": "2024-03-01T00:00:00.000Z",
								"updated": "2024-03-01T00:00:00.000Z"
							}]
						}
						`))
						return
					}
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := testServer(t, tc.httpHandler(t))
			r, _, _, err := NewNoConfirm(&Config{
				BucketName:            "blerg",
				Endpoint:              server.URL,
				Insecure:              true,
				Prefix:                tc.prefix,
				ListBlocksConcurrency: 1,
			})
			require.NoError(t, err)

			ctx := context.Background()
			blockIDs, compactedBlockIDs, noCompactBlockIDs, err := r.ListBlocks(ctx, tc.tenant)
			assert.NoError(t, err)

			assert.ElementsMatchf(t, tc.liveBlockIDs, blockIDs, "Block IDs did not match")
			assert.ElementsMatchf(t, tc.compactedBlockIDs, compactedBlockIDs, "Compacted block IDs did not match")
			assert.ElementsMatchf(t, tc.noCompactBlockIDs, noCompactBlockIDs, "Nocompact block IDs did not match")
		})
	}
}

func testServer(t *testing.T, httpHandler http.HandlerFunc) *httptest.Server {
	t.Helper()
	assert.NotNil(t, httpHandler)
	server := httptest.NewServer(httpHandler)
	t.Cleanup(server.Close)
	return server
}
