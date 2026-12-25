package s3

import (
	"context"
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

func TestReviewV2Preference(t *testing.T) {
	for _, confirm := range []bool{true, false} {
		t.Run(fmt.Sprintf("confirm=%t", confirm), func(t *testing.T) {
			var mu sync.Mutex
			var versions []string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				v := r.URL.Query().Get("list-type")

				mu.Lock()
				versions = append(versions, v)
				mu.Unlock()

				w.Header().Set("Content-Type", "application/xml")

				if v != "2" {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `<Error><Code>UnsupportedOperation</Code><Message>UnsupportedOperation</Message></Error>`)
					return
				}

				fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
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

			var r backend.RawReader
			var err error

			if confirm {
				r, _, _, err = New(cfg)
			} else {
				r, _, _, err = NewNoConfirm(cfg)
			}

			require.NoError(t, err)

			for i := 0; i < 3; i++ {
				_, err = r.List(context.Background(), backend.KeyPath{})
				require.NoError(t, err)
			}

			mu.Lock()
			defer mu.Unlock()

			expected := []string{"", "2", "2", "2"}
			if confirm {
				expected = append(expected, "2")
			}

			require.Equal(t, expected, versions)
		})
	}
}

func TestReviewClearBlockCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name      string
		v2        bool
		malformed bool
		denied    bool
	}{
		{name: "legacy_V1"},
		{name: "V2_paginated", v2: true},
		{name: "V2_missing_token", v2: true, malformed: true},
		{name: "V1_access_denied", denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var versions []string
			var deleted []string

			blockID := uuid.New()
			tenantID := "tenant"
			prefix := backend.RootPath(blockID, tenantID, "root") + "/"

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")

				if r.Method == http.MethodDelete {
					mu.Lock()
					deleted = append(deleted, r.URL.Path)
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
					return
				}

				q := r.URL.Query()
				v := q.Get("list-type")

				mu.Lock()
				versions = append(versions, v)
				mu.Unlock()

				if tc.denied {
					w.WriteHeader(http.StatusForbidden)
					fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>AccessDenied</Message></Error>`)
					return
				}

				if tc.v2 && v != "2" {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `<Error><Code>UnsupportedOperation</Code><Message>UnsupportedOperation</Message></Error>`)
					return
				}

				if q.Get("prefix") != prefix {
					t.Errorf("unexpected prefix: %q", q.Get("prefix"))
				}

				if q.Get("delimiter") != "/" {
					t.Errorf("unexpected delimiter: %q", q.Get("delimiter"))
				}

				if tc.malformed {
					fmt.Fprintf(w, `<ListBucketResult><IsTruncated>true</IsTruncated><Contents><Key>%sdata</Key></Contents></ListBucketResult>`, prefix)
					return
				}

				if tc.v2 && q.Get("continuation-token") == "" {
					fmt.Fprintf(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>page-two</NextContinuationToken><Contents><Key>%sdata</Key></Contents></ListBucketResult>`, prefix)
					return
				}

				if tc.v2 {
					if q.Get("continuation-token") != "page-two" {
						t.Errorf("unexpected continuation token")
					}

					fmt.Fprintf(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>%smeta.json</Key></Contents></ListBucketResult>`, prefix)
					return
				}

				fmt.Fprintf(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>%sdata</Key></Contents><Contents><Key>%smeta.json</Key></Contents></ListBucketResult>`, prefix, prefix)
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

			_, _, compactor, err := NewNoConfirm(cfg)
			require.NoError(t, err)

			err = compactor.ClearBlock(blockID, tenantID)

			mu.Lock()
			defer mu.Unlock()

			switch {
			case tc.denied:
				require.Error(t, err)
				require.Empty(t, deleted)
				require.Equal(t, []string{""}, versions)

			case tc.malformed:
				require.Error(t, err)
				require.Empty(t, deleted)
				require.Equal(t, []string{"", "2"}, versions)

			default:
				require.NoError(t, err)

				require.ElementsMatch(t, []string{
					"/blerg/" + prefix + "data",
					"/blerg/" + prefix + "meta.json",
				}, deleted)

				if tc.v2 {
					require.Equal(t, []string{"", "2", "2"}, versions)
				} else {
					require.Equal(t, []string{""}, versions)
				}
			}
		})
	}
}

func TestReviewStartupV2Error(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")

		if r.URL.Query().Get("list-type") == "2" {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>AccessDenied</Message></Error>`)
			return
		}

		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `<Error><Code>UnsupportedOperation</Code><Message>UnsupportedOperation</Message></Error>`)
	}))
	defer srv.Close()

	cfg := &Config{
		Region:    "blerg",
		AccessKey: "test",
		SecretKey: flagext.SecretWithValue("test"),
		Bucket:    "blerg",
		Insecure:  true,
		Endpoint:  strings.TrimPrefix(srv.URL, "http://"),
	}

	_, _, _, err := New(cfg)

	require.Error(t, err)
	require.ErrorContains(t, err, "ListObjectsV2")
	require.ErrorContains(t, err, "AccessDenied")
}
