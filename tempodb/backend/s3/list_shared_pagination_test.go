package s3

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/grafana/dskit/flagext"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/tempodb/backend"
)

func TestClearBlockSharedListingPagination(t *testing.T) {
	for _, tc := range []struct {
		name      string
		v2        bool
		lateError bool
	}{
		{name: "V1_pages"},
		{name: "V1_late_unsupported", lateError: true},
		{name: "V2_pages", v2: true},
		{name: "V2_late_authorization_failure", v2: true, lateError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var versions, deleted []string
			id := uuid.New()
			prefix := backend.RootPath(id, "tenant", "root") + "/"

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()

				if r.Method == http.MethodDelete {
					deleted = append(deleted, r.URL.Path)
					w.WriteHeader(http.StatusNoContent)
					return
				}

				q := r.URL.Query()
				v := q.Get("list-type")
				versions = append(versions, v)
				w.Header().Set("Content-Type", "application/xml")

				if tc.v2 && v != "2" {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, "<Error><Code>UnsupportedOperation</Code><Message>UnsupportedOperation</Message></Error>")
					return
				}

				if q.Get("prefix") != prefix || q.Get("delimiter") != "/" {
					t.Errorf("unexpected listing query: %s", r.URL.RawQuery)
				}

				cursor := q.Get("marker")
				next := prefix + "data"
				element := "NextMarker"

				if v == "2" {
					cursor = q.Get("continuation-token")
					next = "opaque-token"
					element = "NextContinuationToken"
				}

				if cursor == "" {
					fmt.Fprintf(w, "<ListBucketResult><IsTruncated>true</IsTruncated><%s>%s</%s><Contents><Key>%sdata</Key></Contents></ListBucketResult>", element, next, element, prefix)
					return
				}

				if cursor != next {
					t.Errorf("unexpected cursor %q", cursor)
				}

				if tc.lateError {
					if v == "2" {
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprint(w, "<Error><Code>AccessDenied</Code><Message>AccessDenied</Message></Error>")
					} else {
						w.WriteHeader(http.StatusBadRequest)
						fmt.Fprint(w, "<Error><Code>UnsupportedOperation</Code><Message>UnsupportedOperation</Message></Error>")
					}
					return
				}

				fmt.Fprintf(w, "<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>%smeta.json</Key></Contents></ListBucketResult>", prefix)
			}))
			defer srv.Close()

			cfg := &Config{
				Region:    "blerg",
				AccessKey: "test",
				SecretKey: flagext.SecretWithValue("test"),
				Bucket:    "blerg",
				Insecure:  true,
				Endpoint:  strings.TrimPrefix(srv.URL, "http://"),
				Prefix:    "root",
			}

			_, _, c, err := NewNoConfirm(cfg)
			require.NoError(t, err)
			err = c.ClearBlock(id, "tenant")

			mu.Lock()
			defer mu.Unlock()

			if tc.lateError {
				require.Error(t, err)
				require.Empty(t, deleted)
			} else {
				require.NoError(t, err)
				require.ElementsMatch(t, []string{
					"/blerg/" + prefix + "data",
					"/blerg/" + prefix + "meta.json",
				}, deleted)
			}

			if tc.v2 {
				require.Equal(t, []string{"", "2", "2"}, versions)
			} else {
				require.Equal(t, []string{"", ""}, versions)
			}
		})
	}
}
