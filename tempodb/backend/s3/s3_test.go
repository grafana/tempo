package s3

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/grafana/dskit/flagext"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/tempodb/backend"
)

const (
	getMethod           = "GET"
	putMethod           = "PUT"
	tagHeader           = "X-Amz-Tagging"
	storageClassHeader  = "X-Amz-Storage-Class"
	sseHeader           = "X-Amz-Server-Side-Encryption"
	sseKMSKeyIDHeader   = "X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id"
	sseKMSContextHeader = "X-Amz-Server-Side-Encryption-Context"

	defaultAccessKey = "AKIAIOSFODNN7EXAMPLE"
	defaultSecretKey = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	user1AccessKey   = "AKIAI44QH8DHBEXAMPLE"
	user1SecretKey   = "je7MtGbClwBF/2Zp9Utk/h3yCo8nvbEXAMPLEKEY"
)

type ec2RoleCredRespBody struct {
	Expiration      time.Time `json:"Expiration"`
	AccessKeyID     string    `json:"AccessKeyId"`
	SecretAccessKey string    `json:"SecretAccessKey"`
	Token           string    `json:"Token"`
	Code            string    `json:"Code"`
	Message         string    `json:"Message"`
	LastUpdated     time.Time `json:"LastUpdated"`
	Type            string    `json:"Type"`
}

// TestFetchCreds verifies that fetchCreds() correctly handles individual
// credential sources. Each test only configures the specific source being
// validated.
func TestFetchCreds(t *testing.T) {
	cwd, err := os.Getwd()
	assert.NoError(t, err)

	// Set up mock IAM endpoint once for all tests (for security and efficiency)
	metadataSrv := httptest.NewServer(metadataMockedHandler(t))
	t.Cleanup(metadataSrv.Close)

	tests := []struct {
		name     string
		access   string
		secret   string
		envs     map[string]string
		profile  string
		expected credentials.Value
	}{
		{
			name: "no-creds",
			// anonymous access is the last in the chain of fetchCreds,
			// so we need to set an invalid endpoint to prevent IAM access
			envs: map[string]string{
				"TEST_IAM_ENDPOINT": "http://invalid-endpoint-to-prevent-iam-access:9999",
			},
			expected: credentials.Value{
				SignerType: credentials.SignatureAnonymous,
			},
		},
		{
			name: "aws-env",
			envs: map[string]string{
				"AWS_ACCESS_KEY_ID":     defaultAccessKey,
				"AWS_SECRET_ACCESS_KEY": defaultSecretKey,
			},
			expected: credentials.Value{
				AccessKeyID:     defaultAccessKey,
				SecretAccessKey: defaultSecretKey,
				SignerType:      credentials.SignatureV4,
			},
		},
		{
			name:   "aws-static",
			access: defaultAccessKey,
			secret: defaultSecretKey,
			expected: credentials.Value{
				AccessKeyID:     defaultAccessKey,
				SecretAccessKey: defaultSecretKey,
				SignerType:      credentials.SignatureDefault,
			},
		},
		{
			name: "minio-env",
			envs: map[string]string{
				"MINIO_ACCESS_KEY": defaultAccessKey,
				"MINIO_SECRET_KEY": defaultSecretKey,
			},
			expected: credentials.Value{
				AccessKeyID:     defaultAccessKey,
				SecretAccessKey: defaultSecretKey,
				SignerType:      credentials.SignatureV4,
			},
		},
		{
			name: "aws-config-no-profile",
			envs: map[string]string{
				"AWS_SHARED_CREDENTIALS_FILE": filepath.Join(cwd, "testdata/aws-credentials"),
			},
			expected: credentials.Value{
				AccessKeyID:     defaultAccessKey,
				SecretAccessKey: defaultSecretKey,
				SignerType:      credentials.SignatureV4,
			},
		},
		{
			name: "aws-config-with-profile",
			envs: map[string]string{
				"AWS_SHARED_CREDENTIALS_FILE": filepath.Join(cwd, "testdata/aws-credentials"),
				"AWS_PROFILE":                 "user1",
			},
			expected: credentials.Value{
				AccessKeyID:     user1AccessKey,
				SecretAccessKey: user1SecretKey,
				SignerType:      credentials.SignatureV4,
			},
		},
		{
			name: "minio-config",
			envs: map[string]string{
				"MINIO_SHARED_CREDENTIALS_FILE": filepath.Join(cwd, "testdata/minio-config.json"),
				"MINIO_ALIAS":                   "s3",
			},
			expected: credentials.Value{
				AccessKeyID:     defaultAccessKey,
				SecretAccessKey: defaultSecretKey,
				SignerType:      credentials.SignatureV4,
			},
		},
		{
			name: "aws-iam-irsa-mocked",
			envs: map[string]string{
				"AWS_WEB_IDENTITY_TOKEN_FILE": filepath.Join(cwd, "testdata/iam-token"),
				"AWS_ROLE_ARN":                "arn:aws:iam::123456789012:role/role-name",
				"AWS_ROLE_SESSION_NAME":       "tempo",
			},
			expected: credentials.Value{
				AccessKeyID:     defaultAccessKey,
				SecretAccessKey: defaultSecretKey,
				SignerType:      credentials.SignatureV4,
			},
		},
		{
			name: "aws-iam-imds-mocked",
			envs: map[string]string{
				"AWS_ROLE_ARN": "arn:aws:iam::123456789012:role/role-name",
			},
			expected: credentials.Value{
				AccessKeyID:     defaultAccessKey,
				SecretAccessKey: defaultSecretKey,
				SignerType:      credentials.SignatureV4,
				Expiration:      timeNow().Add(time.Hour),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Clear all credential-related environment variables for isolation
			// because some may exist in the environment
			credentialVars := []string{
				"AWS_ACCESS_KEY_ID",
				"AWS_SECRET_ACCESS_KEY",
				"AWS_SESSION_TOKEN",
				"AWS_PROFILE",
				"AWS_SHARED_CREDENTIALS_FILE",
				"AWS_CONFIG_FILE",
				"MINIO_ACCESS_KEY",
				"MINIO_SECRET_KEY",
				"MINIO_SHARED_CREDENTIALS_FILE",
				"MINIO_ALIAS",
				"AWS_WEB_IDENTITY_TOKEN_FILE",
				"AWS_ROLE_ARN",
				"AWS_ROLE_SESSION_NAME",
			}
			for _, envVar := range credentialVars {
				os.Unsetenv(envVar)
			}

			// Use shared mock IAM endpoint for security (prevents real IAM access if it exists)
			t.Setenv("TEST_IAM_ENDPOINT", metadataSrv.URL)

			// Set test-specific environment variables
			for name, value := range tc.envs {
				t.Setenv(name, value)
			}

			c := &Config{}
			if tc.access != "" {
				c.AccessKey = tc.access
				c.SecretKey = flagext.SecretWithValue(tc.secret)
			}

			creds, err := fetchCreds(c)
			assert.NoError(t, err)

			realCreds, err := creds.GetWithContext(nil)
			assert.NoError(t, err)

			assert.Equal(t, tc.expected, realCreds)
		})
	}
}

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
				Region:            "blerg",
				AccessKey:         "test",
				SecretKey:         flagext.SecretWithValue("test"),
				Bucket:            "blerg",
				Insecure:          true,
				Endpoint:          server.URL[7:], // [7:] -> strip http://
				HedgeRequestsAt:   tc.hedgeAt,
				HedgeRequestsUpTo: 2,
			})
			require.NoError(t, err)

			ctx := context.Background()

			// the first call on each client initiates an extra http request
			// clearing that here
			_, _, _ = r.Read(ctx, "object", backend.KeyPath{"test"}, nil)
			time.Sleep(tc.returnIn)
			atomic.StoreInt32(&count, 0)

			// calls that should hedge
			_, _, _ = r.Read(ctx, "object", backend.KeyPath{"test"}, nil)
			time.Sleep(tc.returnIn)
			assert.Equal(t, tc.expectedHedgedRequests, atomic.LoadInt32(&count))
			atomic.StoreInt32(&count, 0)

			_ = r.ReadRange(ctx, "object", backend.KeyPath{"test"}, 10, []byte{}, nil)
			time.Sleep(tc.returnIn)
			assert.Equal(t, tc.expectedHedgedRequests, atomic.LoadInt32(&count))
			atomic.StoreInt32(&count, 0)

			// calls that should not hedge
			_, _ = r.List(ctx, backend.KeyPath{"test"})
			assert.Equal(t, int32(1), atomic.LoadInt32(&count))
			atomic.StoreInt32(&count, 0)

			_ = w.Write(ctx, "object", backend.KeyPath{"test"}, bytes.NewReader([]byte{}), 0, nil)
			assert.Equal(t, int32(1), atomic.LoadInt32(&count))
			atomic.StoreInt32(&count, 0)
		})
	}
}

func TestIdleConnectionLimits(t *testing.T) {
	const burst = 50

	tests := []struct {
		name      string
		maxIdle   int
		minRedial int32
		maxRedial int32
	}{
		{
			name:      "limit below burst closes and redials connections",
			maxIdle:   10,
			minRedial: burst - 10 - 5, // allow a few reads to overlap less than the full burst
			maxRedial: burst,
		},
		{
			name:      "limit at or above burst keeps every connection",
			maxIdle:   burst * 2,
			minRedial: 0,
			maxRedial: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			newConns := int32(0)
			server := rangeServer(t, 100*time.Millisecond, &newConns)

			r, _, _, err := New(&Config{
				Region:              "blerg",
				AccessKey:           "test",
				SecretKey:           flagext.SecretWithValue("test"),
				Bucket:              "blerg",
				Insecure:            true,
				Endpoint:            server.URL[7:], // [7:] -> strip http://
				MaxIdleConns:        tc.maxIdle,
				MaxIdleConnsPerHost: tc.maxIdle,
			})
			require.NoError(t, err)

			readBurst := func() {
				var wg sync.WaitGroup
				for range burst {
					wg.Go(func() {
						buf := make([]byte, 10)
						assert.NoError(t, r.ReadRange(context.Background(), "object", backend.KeyPath{"test"}, 0, buf, nil))
					})
				}
				wg.Wait()
			}

			readBurst()
			before := atomic.LoadInt32(&newConns)
			readBurst()
			redialed := atomic.LoadInt32(&newConns) - before
			t.Logf("first burst dialed %d connections, second burst %d", before, redialed)

			assert.GreaterOrEqual(t, redialed, tc.minRedial)
			assert.LessOrEqual(t, redialed, tc.maxRedial)
		})
	}
}

// rangeServer answers range reads with an 11 byte object range (range reads ask for
// len(buffer)+1 bytes), everything else with an empty listing, and counts the connections
// it accepts.
func rangeServer(t *testing.T, returnIn time.Duration, newConns *int32) *httptest.Server {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
		<ListBucketResult>
		</ListBucketResult>`))
			return
		}

		time.Sleep(returnIn)

		w.Header().Set("Content-Length", "11")
		w.Header().Set("Content-Range", "bytes 0-10/100")
		w.Header().Set("ETag", `"etag"`)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("abcdefghijk"))
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			atomic.AddInt32(newConns, 1)
		}
	}
	server.Start()
	t.Cleanup(server.Close)

	return server
}

func TestRetryConfiguration(t *testing.T) {
	tests := []struct {
		name                string
		retryMaxAttempts    int
		retryBackoffInitial time.Duration
		retryBackoffMax     time.Duration
	}{
		{
			name:                "custom retry configuration",
			retryMaxAttempts:    5,
			retryBackoffInitial: 500 * time.Millisecond,
			retryBackoffMax:     10 * time.Second,
		},
		{
			name:                "default retry values when not set",
			retryMaxAttempts:    0,
			retryBackoffInitial: 0,
			retryBackoffMax:     0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origMaxRetry := minio.MaxRetry
			origRetryUnit := minio.DefaultRetryUnit
			origRetryCap := minio.DefaultRetryCap
			defer func() {
				minio.MaxRetry = origMaxRetry
				minio.DefaultRetryUnit = origRetryUnit
				minio.DefaultRetryCap = origRetryCap
			}()

			server := fakeServer(t, 100*time.Millisecond, new(int32))

			cfg := &Config{
				Region:              "blerg",
				AccessKey:           "test",
				SecretKey:           flagext.SecretWithValue("test"),
				Bucket:              "blerg",
				Insecure:            true,
				Endpoint:            server.URL[7:],
				RetryMaxAttempts:    tc.retryMaxAttempts,
				RetryBackoffInitial: tc.retryBackoffInitial,
				RetryBackoffMax:     tc.retryBackoffMax,
			}

			_, _, _, err := New(cfg)
			require.NoError(t, err)

			if tc.retryMaxAttempts != 0 {
				assert.Equal(t, tc.retryMaxAttempts, minio.MaxRetry)
			} else {
				assert.Equal(t, origMaxRetry, minio.MaxRetry)
			}

			if tc.retryBackoffInitial != 0 {
				assert.Equal(t, tc.retryBackoffInitial, minio.DefaultRetryUnit)
			} else {
				assert.Equal(t, origRetryUnit, minio.DefaultRetryUnit)
			}

			if tc.retryBackoffMax != 0 {
				assert.Equal(t, tc.retryBackoffMax, minio.DefaultRetryCap)
			} else {
				assert.Equal(t, origRetryCap, minio.DefaultRetryCap)
			}
		})
	}
}

func TestNilConfig(t *testing.T) {
	_, _, _, err := New(nil)
	require.Error(t, err)

	_, _, _, err = NewNoConfirm(nil)
	require.Error(t, err)
}

func fakeServer(t *testing.T, returnIn time.Duration, counter *int32) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(returnIn)

		atomic.AddInt32(counter, 1)
		// return fake list response b/c it's the only call that has to succeed
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
		<ListBucketResult>
		</ListBucketResult>`))
	}))
	t.Cleanup(server.Close)

	return server
}

func TestReadError(t *testing.T) {
	errA := minio.ErrorResponse{
		Code: minio.NoSuchKey,
	}
	errB := readError(errA)
	assert.Equal(t, backend.ErrDoesNotExist, errB)

	wups := fmt.Errorf("wups")
	errB = readError(wups)
	assert.Equal(t, wups, errB)
}

func fakeServerWithHeader(t *testing.T, httpHeader *http.Header) *httptest.Server {
	require.NotNil(t, httpHeader)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch method := r.Method; method {
		case putMethod:
			*httpHeader = r.Header
		case getMethod:
			// return fake list response b/c it's the only call that has to succeed
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
		<ListBucketResult>
		</ListBucketResult>`))
		}
	}))
	t.Cleanup(server.Close)

	return server
}

func TestObjectBlockTags(t *testing.T) {
	tests := []struct {
		name string
		tags map[string]string
		// expectedObject raw.Object
	}{
		{
			"env", map[string]string{"env": "prod", "app": "thing"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// rawObject := raw.Object{}
			var httpHeaders http.Header

			server := fakeServerWithHeader(t, &httpHeaders)
			_, w, _, err := New(&Config{
				Region:    "blerg",
				AccessKey: "test",
				SecretKey: flagext.SecretWithValue("test"),
				Bucket:    "blerg",
				Insecure:  true,
				Endpoint:  server.URL[7:], // [7:] -> strip http://
				Tags:      tc.tags,
			})
			require.NoError(t, err)

			ctx := context.Background()
			_ = w.Write(ctx, "object", backend.KeyPath{"test"}, bytes.NewReader([]byte{}), 0, nil)

			testedHeaderValue := httpHeaders.Get(tagHeader)
			require.NotEmpty(t, testedHeaderValue)
			headerValue, err := url.ParseQuery(testedHeaderValue)
			require.NoError(t, err)

			for k, v := range tc.tags {
				vv := headerValue.Get(k)
				require.NotEmpty(t, vv)
				require.Equal(t, v, vv)
			}
		})
	}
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
			keyPath:    backend.KeyPath{"test"},
			httpHandler: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.Method == getMethod {
						assert.Equal(t, r.URL.Query().Get("prefix"), "test_storage")

						_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
						<ListBucketResult>
						</ListBucketResult>`))
						return
					}

					assert.Equal(t, "/blerg/test_storage/test/object", r.URL.String())
				}
			},
		},
		{
			name:       "without prefix",
			prefix:     "",
			objectName: "object",
			keyPath:    backend.KeyPath{"test"},
			httpHandler: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.Method == getMethod {
						assert.Equal(t, r.URL.Query().Get("prefix"), "")

						_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
						<ListBucketResult>
						</ListBucketResult>`))
						return
					}

					assert.Equal(t, "/blerg/test/object", r.URL.String())
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := testServer(t, tc.httpHandler(t))
			_, w, _, err := New(&Config{
				Region:    "blerg",
				AccessKey: "test",
				SecretKey: flagext.SecretWithValue("test"),
				Bucket:    "blerg",
				Prefix:    tc.prefix,
				Insecure:  true,
				Endpoint:  server.URL[7:],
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
					if r.Method == getMethod {
						assert.Equal(t, r.URL.Query().Get("prefix"), "")

						_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
						<ListBucketResult>
						</ListBucketResult>`))
						return
					}
					assert.Equal(t, "/blerg/test/object", r.URL.String())
					w.WriteHeader(http.StatusNoContent)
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
					if r.Method == getMethod {
						assert.Equal(t, r.URL.Query().Get("prefix"), "test_storage")

						_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
						<ListBucketResult>
						</ListBucketResult>`))
						return
					}
					assert.Equal(t, "/blerg/test_storage/test/object", r.URL.String())
					w.WriteHeader(http.StatusNoContent)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := testServer(t, tc.httpHandler(t))
			_, w, _, err := New(&Config{
				Region:    "blerg",
				AccessKey: "test",
				SecretKey: flagext.SecretWithValue("test"),
				Bucket:    "blerg",
				Prefix:    tc.prefix,
				Insecure:  true,
				Endpoint:  server.URL[7:],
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
					if r.Method == getMethod {
						assert.Equal(t, "a/b/c/single-tenant/", r.URL.Query().Get("prefix"))

						_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
						<ListBucketResult>
							<Name>blerg</Name>
							<Prefix>a/b/c</Prefix>
							<ContinuationToken></ContinuationToken>
							<KeyCount>2</KeyCount>
							<MaxKeys>100</MaxKeys>
							<EncodingType>url</EncodingType>
							<IsTruncated>false</IsTruncated>
							<Contents>
								<Key>a/b/c/single-tenant/00000000-0000-0000-0000-000000000000/meta.json</Key>
								<LastModified>2024-03-01T00:00:00.000Z</LastModified>
								<ETag>&quot;d42a22ddd183f61924c661b1c026c1ef&quot;</ETag>
								<Size>398</Size>
								<StorageClass>STANDARD</StorageClass>
							</Contents>
							<Contents>
								<Key>a/b/c/single-tenant/00000000-0000-0000-0000-000000000000/nocompact.flg</Key>
								<LastModified>2024-03-01T00:00:00.000Z</LastModified>
								<ETag>&quot;d41d8cd98f00b204e9800998ecf8427e&quot;</ETag>
								<Size>0</Size>
								<StorageClass>STANDARD</StorageClass>
							</Contents>
							
							<Contents>
								<Key>a/b/c/single-tenant/00000000-0000-0000-0000-000000000001/meta.compacted.json</Key>
								<LastModified>2024-03-01T00:00:00.000Z</LastModified>
								<ETag>&quot;d42a22ddd183f61924c661b1c026c1ef&quot;</ETag>
								<Size>398</Size>
								<StorageClass>STANDARD</StorageClass>
							</Contents>
						</ListBucketResult>`))
						return
					}
				}
			},
		},
		{
			name:              "without prefix",
			prefix:            "",
			liveBlockIDs:      []uuid.UUID{uuid.MustParse("00000000-0000-0000-0000-000000000000")},
			compactedBlockIDs: []uuid.UUID{uuid.MustParse("00000000-0000-0000-0000-000000000001")},
			tenant:            "single-tenant",
			httpHandler: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.Method == getMethod {
						assert.Equal(t, "single-tenant/", r.URL.Query().Get("prefix"))

						_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
						<ListBucketResult>
							<Name>blerg</Name>
							<Prefix></Prefix>
							<ContinuationToken></ContinuationToken>
							<KeyCount>2</KeyCount>
							<MaxKeys>100</MaxKeys>
							<EncodingType>url</EncodingType>
							<IsTruncated>false</IsTruncated>
							<Contents>
								<Key>single-tenant/00000000-0000-0000-0000-000000000000/meta.json</Key>
								<LastModified>2024-03-01T00:00:00.000Z</LastModified>
								<ETag>&quot;d42a22ddd183f61924c661b1c026c1ef&quot;</ETag>
								<Size>398</Size>
								<StorageClass>STANDARD</StorageClass>
							</Contents>
							
							<Contents>
								<Key>single-tenant/00000000-0000-0000-0000-000000000001/meta.compacted.json</Key>
								<LastModified>2024-03-01T00:00:00.000Z</LastModified>
								<ETag>&quot;d42a22ddd183f61924c661b1c026c1ef&quot;</ETag>
								<Size>398</Size>
								<StorageClass>STANDARD</StorageClass>
							</Contents>
						</ListBucketResult>`))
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
				Region:                "blerg",
				AccessKey:             "test",
				SecretKey:             flagext.SecretWithValue("test"),
				Bucket:                "blerg",
				Prefix:                tc.prefix,
				Insecure:              true,
				Endpoint:              server.URL[7:],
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

func TestFind(t *testing.T) {
	modified := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name           string
		prefix         string
		expectedPrefix string
	}{
		{name: "without prefix", expectedPrefix: "tenant/"},
		{name: "with prefix", prefix: "a/b/c/", expectedPrefix: "a/b/c/tenant/"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			keys := []string{"index.json.gz", "block-1/meta.json", "block-2/meta.compacted.json"}
			var (
				mtx    sync.Mutex
				tokens []string
			)
			server := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				assert.Equal(t, "2", query.Get("list-type"))
				assert.Equal(t, tc.expectedPrefix, query.Get("prefix"))
				mtx.Lock()
				tokens = append(tokens, query.Get("continuation-token"))
				mtx.Unlock()

				// the first page holds the first two keys, the second page the last one
				page, next := keys[:2], "page-2"
				if query.Get("continuation-token") == "page-2" {
					page, next = keys[2:], ""
				}
				var contents strings.Builder
				for _, key := range page {
					fmt.Fprintf(&contents, "<Contents><Key>%s</Key><LastModified>%s</LastModified></Contents>", tc.expectedPrefix+key, modified.Format(time.RFC3339))
				}
				_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
					<ListBucketResult><IsTruncated>%t</IsTruncated><NextContinuationToken>%s</NextContinuationToken>%s</ListBucketResult>`,
					next != "", next, contents.String())
			})

			r, _, _, err := NewNoConfirm(&Config{
				Region:    "blerg",
				AccessKey: "test",
				SecretKey: flagext.SecretWithValue("test"),
				Bucket:    "blerg",
				Prefix:    tc.prefix,
				Insecure:  true,
				Endpoint:  server.URL[7:],
			})
			require.NoError(t, err)

			var found []string
			err = r.Find(context.Background(), backend.KeyPath{"tenant"}, func(m backend.FindMatch) {
				found = append(found, m.Key)
				assert.True(t, m.Modified.Equal(modified), "unexpected modification time %s", m.Modified)
			})
			require.NoError(t, err)

			// keys are returned without the prefix, from every page
			assert.Equal(t, []string{"tenant/index.json.gz", "tenant/block-1/meta.json", "tenant/block-2/meta.compacted.json"}, found)
			mtx.Lock()
			defer mtx.Unlock()
			assert.Equal(t, []string{"", "page-2"}, tokens)
		})
	}
}

func TestNewWithTransport(t *testing.T) {
	var requests atomic.Int32
	server := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "true", r.Header.Get("X-Wrapped"), "expected the request to go through the wrapper")
		requests.Add(1)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult></ListBucketResult>`))
	})

	var wrapped atomic.Int32
	b, err := NewWithTransport(&Config{
		Region:    "blerg",
		AccessKey: "test",
		SecretKey: flagext.SecretWithValue("test"),
		Bucket:    "blerg",
		Insecure:  true,
		Endpoint:  server.URL[7:],
	}, func(next http.RoundTripper, creds *credentials.Credentials) http.RoundTripper {
		wrapped.Add(1)
		value, err := creds.GetWithContext(&credentials.CredContext{Client: http.DefaultClient})
		assert.NoError(t, err)
		assert.Equal(t, "test", value.AccessKeyID)

		return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			req = req.Clone(req.Context())
			req.Header.Set("X-Wrapped", "true")
			return next.RoundTrip(req)
		})
	})
	require.NoError(t, err)
	// the client Core returns and the one for hedged reads
	assert.Equal(t, int32(2), wrapped.Load())

	_, err = b.Core().ListObjectsV2("blerg", "", "", "", "/", 0)
	require.NoError(t, err)
	_, err = b.List(context.Background(), nil)
	require.NoError(t, err)
	assert.Positive(t, requests.Load())
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestObjectStorageClass(t *testing.T) {
	tests := []struct {
		name         string
		StorageClass string
		// expectedObject raw.Object
	}{
		{
			"Standard", "STANDARD",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// rawObject := raw.Object{}
			var httpHeader http.Header

			server := fakeServerWithHeader(t, &httpHeader)
			_, w, _, err := New(&Config{
				Region:       "blerg",
				AccessKey:    "test",
				SecretKey:    flagext.SecretWithValue("test"),
				Bucket:       "blerg",
				Insecure:     true,
				Endpoint:     server.URL[7:], // [7:] -> strip http://
				StorageClass: tc.StorageClass,
			})
			require.NoError(t, err)

			ctx := context.Background()
			_ = w.Write(ctx, "object", backend.KeyPath{"test"}, bytes.NewReader([]byte{}), 0, nil)
			require.Equal(t, tc.StorageClass, httpHeader.Get(storageClassHeader))
		})
	}
}

func TestReadRangeRequestsExactBytes(t *testing.T) {
	tests := []struct {
		name          string
		offset        uint64
		length        int
		expectedRange string
	}{
		{
			name:          "from start",
			offset:        0,
			length:        10,
			expectedRange: "bytes=0-9",
		},
		{
			name:          "with offset",
			offset:        10,
			length:        5,
			expectedRange: "bytes=10-14",
		},
		{
			name:          "single byte",
			offset:        0,
			length:        1,
			expectedRange: "bytes=0-0",
		},
		{
			name:          "empty buffer",
			offset:        10,
			length:        0,
			expectedRange: "bytes=10-10",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var capturedRange string
			server := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/object") {
					capturedRange = r.Header.Get("Range")
					w.Header().Set("Last-Modified", "Fri, 01 Mar 2024 00:00:00 GMT")
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(make([]byte, tc.length))
					return
				}
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult></ListBucketResult>`))
			})

			r, _, _, err := New(&Config{
				Region:    "blerg",
				AccessKey: "test",
				SecretKey: flagext.SecretWithValue("test"),
				Bucket:    "blerg",
				Insecure:  true,
				Endpoint:  server.URL[7:], // [7:] -> strip http://
			})
			require.NoError(t, err)

			err = r.ReadRange(context.Background(), "object", backend.KeyPath{"test"}, tc.offset, make([]byte, tc.length), nil)
			require.NoError(t, err)
			require.Equal(t, tc.expectedRange, capturedRange)
		})
	}
}

func TestDeleteVersioned_DoesNotDoublePrefix(t *testing.T) {
	const (
		prefix             = "a/b/c"
		name               = "overrides.json"
		etag               = `"etag123"`
		body               = `{}`
		expectedDeletePath = "/blerg/a/b/c/overrides/tenant-1/" + name
	)

	var capturedDeletePath string
	server := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			// New() probes the bucket with a list; ReadVersioned fetches the object body.
			if strings.HasSuffix(r.URL.Path, "/"+name) {
				w.Header().Set("ETag", etag)
				w.Header().Set("Last-Modified", "Fri, 01 Mar 2024 00:00:00 GMT")
				_, _ = w.Write([]byte(body))
				return
			}
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult></ListBucketResult>`))
		case http.MethodDelete:
			capturedDeletePath = r.URL.Path
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
		}
	})

	rw, err := NewVersionedReaderWriter(&Config{
		Region:    "blerg",
		AccessKey: "test",
		SecretKey: flagext.SecretWithValue("test"),
		Bucket:    "blerg",
		Prefix:    prefix,
		Insecure:  true,
		Endpoint:  server.URL[7:],
	})
	require.NoError(t, err)

	// minio strips the surrounding quotes from the ETag in the response.
	require.NoError(t, rw.DeleteVersioned(context.Background(), name, backend.KeyPath{"overrides", "tenant-1"}, backend.Version("etag123")))
	assert.Equal(t, expectedDeletePath, capturedDeletePath,
		"DELETE wire path must contain the configured prefix exactly once")
}

func testServer(t *testing.T, httpHandler http.HandlerFunc) *httptest.Server {
	t.Helper()
	assert.NotNil(t, httpHandler)
	server := httptest.NewServer(httpHandler)
	t.Cleanup(server.Close)
	return server
}

const letterBytes = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
const (
	letterIdxBits = 6                    // 6 bits to represent a letter index
	letterIdxMask = 1<<letterIdxBits - 1 // All 1-bits, as many as letterIdxBits
	letterIdxMax  = 63 / letterIdxBits   // # of letter indices fitting in 63 bits
)

var src = rand.NewSource(time.Now().UnixNano())

func RandStringBytesMaskImprSrc(n int) string {
	b := make([]byte, n)
	// A src.Int63() generates 63 random bits, enough for letterIdxMax characters!
	for i, cache, remain := n-1, src.Int63(), letterIdxMax; i >= 0; {
		if remain == 0 {
			cache, remain = src.Int63(), letterIdxMax
		}
		if idx := int(cache & letterIdxMask); idx < len(letterBytes) {
			b[i] = letterBytes[idx]
			i--
		}
		cache >>= letterIdxBits
		remain--
	}

	return string(b)
}

func metadataMockedHandler(t *testing.T) http.HandlerFunc {
	cwd, err := os.Getwd()
	require.NoError(t, err)

	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.String() {
		case "/":
			err := r.ParseForm()
			require.NoError(t, err)

			if r.Form.Get("Action") != "AssumeRoleWithWebIdentity" {
				w.WriteHeader(400)
			}

			token, err := os.ReadFile(filepath.Join(cwd, "testdata/iam-token"))
			require.NoError(t, err)
			if r.Form.Get("WebIdentityToken") != string(token) {
				w.WriteHeader(400)
			}

			type xmlCreds struct {
				AccessKey    string    `xml:"AccessKeyId" json:"accessKey,omitempty"`
				SecretKey    string    `xml:"SecretAccessKey" json:"secretKey,omitempty"`
				Expiration   time.Time `xml:"Expiration" json:"expiration,omitempty"`
				SessionToken string    `xml:"SessionToken" json:"sessionToken,omitempty"`
			}

			assumeResponse := credentials.AssumeRoleWithWebIdentityResponse{
				Result: credentials.WebIdentityResult{
					Credentials: xmlCreds{
						AccessKey: defaultAccessKey,
						SecretKey: defaultSecretKey,
					},
				},
			}

			err1 := xml.NewEncoder(w).Encode(assumeResponse)
			require.NoError(t, err1)
		case "/latest/api/token":
			// Check for X-aws-ec2-metadata-token-ttl-seconds request header
			if r.Header.Get("X-aws-ec2-metadata-token-ttl-seconds") == "" {
				w.WriteHeader(400)
			}

			// Check X-aws-ec2-metadata-token-ttl-seconds is an integer
			secondsInt, err := strconv.Atoi(r.Header.Get("X-aws-ec2-metadata-token-ttl-seconds"))
			if err != nil {
				w.WriteHeader(400)
			}

			// Generate a token, 40 character string, base64 encoded
			token := base64.StdEncoding.EncodeToString([]byte(RandStringBytesMaskImprSrc(40)))

			w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", strconv.Itoa(secondsInt))
			if _, err := w.Write([]byte(token)); err != nil {
				require.NoError(t, err)
			}
		case "/latest/meta-data/iam/security-credentials/":
			if _, err := w.Write([]byte("role-name\n")); err != nil {
				require.NoError(t, err)
			}
		case "/latest/meta-data/iam/security-credentials/role-name":
			creds := ec2RoleCredRespBody{
				LastUpdated:     timeNow(),
				Expiration:      timeNow().Add(1 * time.Hour),
				AccessKeyID:     defaultAccessKey,
				SecretAccessKey: defaultSecretKey,
				Type:            "AWS-HMAC",
				Code:            "Success",
			}

			err := json.NewEncoder(w).Encode(creds)
			require.NoError(t, err)
		}
	}
}

func timeNow() time.Time { return time.Date(2024, 5, 12, 16, 21, 24, 42, time.UTC) }

func TestReadError_Throttled(t *testing.T) {
	for name, err := range map[string]error{
		"SlowDown":          minio.ErrorResponse{Code: "SlowDown", StatusCode: http.StatusServiceUnavailable},
		"429":               minio.ErrorResponse{Code: "Whatever", StatusCode: http.StatusTooManyRequests},
		"RequestLimit":      minio.ErrorResponse{Code: "RequestLimitExceeded"},
		"TooManyRequests":   minio.ErrorResponse{Code: "TooManyRequests"},
		"wrapped":           fmt.Errorf("wrap: %w", minio.ErrorResponse{Code: "SlowDown"}),
		"doubly wrapped":    fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", minio.ErrorResponse{StatusCode: http.StatusTooManyRequests})),
		"already throttled": fmt.Errorf("%w: x", backend.ErrThrottled),
	} {
		t.Run(name, func(t *testing.T) {
			got := readError(err)
			assert.ErrorIs(t, got, backend.ErrThrottled)
			var resp minio.ErrorResponse
			if !errors.Is(err, backend.ErrThrottled) {
				assert.ErrorAs(t, got, &resp, "cause stays wrapped")
			}
		})
	}

	assert.NotErrorIs(t, readError(minio.ErrorResponse{Code: "InternalError", StatusCode: http.StatusInternalServerError}), backend.ErrThrottled)
	assert.NotErrorIs(t, readError(fmt.Errorf("wups")), backend.ErrThrottled)
	assert.Equal(t, backend.ErrDoesNotExist, readError(minio.ErrorResponse{Code: minio.NoSuchKey}))
}

// A throttled PUT must surface as ErrThrottled, since the poller's index write relies on it.
func TestWrite_Throttled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == putMethod {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>SlowDown</Code><Message>Reduce your request rate.</Message></Error>`))
			return
		}
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult></ListBucketResult>`))
	}))
	t.Cleanup(server.Close)

	_, w, _, err := New(&Config{
		Region:           "blerg",
		AccessKey:        "test",
		SecretKey:        flagext.SecretWithValue("test"),
		Bucket:           "blerg",
		Insecure:         true,
		Endpoint:         server.URL[7:],
		RetryMaxAttempts: 1,
	})
	require.NoError(t, err)

	err = w.Write(context.Background(), "obj", backend.KeyPath{"t"}, bytes.NewReader([]byte("x")), 1, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, backend.ErrThrottled)
}
