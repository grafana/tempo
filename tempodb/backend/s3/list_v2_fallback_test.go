package s3

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/tempodb/backend"
)

func TestListV1CompatibilityFallback(t *testing.T) {
	for _, tc := range []struct {
		name         string
		v1Error      string
		v2Mode       string
		startupError bool
		listError    bool
		wantV2       bool
	}{
		{name: "legacy V1 preserved"},
		{name: "V2 only", v1Error: "UnsupportedOperation", wantV2: true},
		{name: "not implemented", v1Error: "NotImplemented", wantV2: true},
		{name: "access denied", v1Error: "AccessDenied", startupError: true, listError: true},
		{name: "V2 access denied", v1Error: "UnsupportedOperation", v2Mode: "denied", startupError: true, listError: true, wantV2: true},
		{name: "missing continuation", v1Error: "UnsupportedOperation", v2Mode: "missing", listError: true, wantV2: true},
		{name: "repeated continuation", v1Error: "UnsupportedOperation", v2Mode: "repeat", listError: true, wantV2: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var versions []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				v := q.Get("list-type")
				mu.Lock()
				versions = append(versions, v)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/xml")
				writeError := func(code string) {
					status := http.StatusBadRequest
					if code == "AccessDenied" {
						status = http.StatusForbidden
					}
					if code == "NotImplemented" {
						status = http.StatusNotImplemented
					}
					w.WriteHeader(status)
					fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
				}
				if v != "2" && tc.v1Error != "" {
					writeError(tc.v1Error)
					return
				}
				if v == "2" && tc.v2Mode == "denied" {
					writeError("AccessDenied")
					return
				}
				if q.Get("max-keys") == "1" {
					fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
					return
				}
				if q.Get("delimiter") != "/" || q.Get("prefix") != "root/" {
					t.Errorf("unexpected listing query: %s", r.URL.RawQuery)
				}
				if v != "2" {
					if q.Get("marker") == "root/alpha/" {
						fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated><CommonPrefixes><Prefix>root/beta/</Prefix></CommonPrefixes></ListBucketResult>`)
					} else {
						fmt.Fprint(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextMarker>root/alpha/</NextMarker><CommonPrefixes><Prefix>root/alpha/</Prefix></CommonPrefixes></ListBucketResult>`)
					}
					return
				}
				cursor := q.Get("continuation-token")
				switch {
				case tc.v2Mode == "missing":
					fmt.Fprint(w, `<ListBucketResult><IsTruncated>true</IsTruncated></ListBucketResult>`)
				case cursor == "" || tc.v2Mode == "repeat":
					fmt.Fprint(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>opaque-token</NextContinuationToken><CommonPrefixes><Prefix>root/alpha/</Prefix></CommonPrefixes></ListBucketResult>`)
				default:
					if cursor != "opaque-token" {
						t.Errorf("unexpected continuation token: %q", cursor)
					}
					fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated><CommonPrefixes><Prefix>root/beta/</Prefix></CommonPrefixes></ListBucketResult>`)
				}
			}))
			defer srv.Close()
			cfg := &Config{Region: "blerg", AccessKey: "test", SecretKey: flagext.SecretWithValue("test"), Bucket: "blerg", Insecure: true, Endpoint: strings.TrimPrefix(srv.URL, "http://"), Prefix: "root"}
			_, _, _, err := New(cfg)
			if tc.startupError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			// Also exercise the no-confirm construction independently of startup.
			r, _, _, err := NewNoConfirm(cfg)
			require.NoError(t, err)
			got, err := r.List(context.Background(), backend.KeyPath{})
			if tc.listError {
				require.Error(t, err)
				require.Nil(t, got)
			} else {
				require.NoError(t, err)
				require.Equal(t, []string{"alpha", "beta"}, got)
			}
			mu.Lock()
			defer mu.Unlock()
			require.NotEmpty(t, versions)
			require.Equal(t, "", versions[0], "V1 remains the first attempt")
			if tc.wantV2 {
				require.Contains(t, versions, "2")
			} else {
				require.NotContains(t, versions, "2")
			}
		})
	}
}
