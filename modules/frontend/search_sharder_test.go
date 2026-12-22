package frontend

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/gogo/protobuf/jsonpb"
	"github.com/google/uuid"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/modules/frontend/combiner"
	"github.com/grafana/tempo/v3/modules/frontend/jobcost"
	"github.com/grafana/tempo/v3/modules/frontend/pipeline"
	"github.com/grafana/tempo/v3/modules/frontend/shardtracker"
	"github.com/grafana/tempo/v3/modules/overrides"
	"github.com/grafana/tempo/v3/pkg/api"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/blocklist"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

var _ tempodb.Reader = (*mockReader)(nil)

// implements tempodb.Reader interface
type mockReader struct {
	metas   []*backend.BlockMeta
	tenants []string
	// returned by TraceByIDBlockMetas only, like recently compacted blocks
	compactedMetas []*backend.BlockMeta
}

func (m *mockReader) SearchTags(context.Context, *backend.BlockMeta, *tempopb.SearchTagsBlockRequest, common.SearchOptions) (*tempopb.SearchTagsV2Response, error) {
	return nil, nil
}

func (m *mockReader) SearchTagValues(context.Context, *backend.BlockMeta, *tempopb.SearchTagValuesBlockRequest, common.SearchOptions) (*tempopb.SearchTagValuesResponse, error) {
	return nil, nil
}

func (m *mockReader) SearchTagValuesV2(context.Context, *backend.BlockMeta, *tempopb.SearchTagValuesRequest, common.SearchOptions) (*tempopb.SearchTagValuesV2Response, error) {
	return nil, nil
}

func (m *mockReader) FetchTagValues(context.Context, *backend.BlockMeta, traceql.FetchTagValuesRequest, traceql.FetchTagValuesCallback, common.MetricsCallback, common.SearchOptions) error {
	return nil
}

func (m *mockReader) Find(context.Context, string, *tempopb.TraceByIDRequest, common.SearchOptions) ([]*tempopb.TraceByIDResponse, []error, error) {
	return nil, nil, nil
}

func (m *mockReader) TraceByIDBlockMetas(_ context.Context, _ string, start, end time.Time) []*backend.BlockMeta {
	if start.IsZero() || end.IsZero() {
		return append(slices.Clone(m.metas), m.compactedMetas...)
	}
	// same overlap rule as tempodb's includeBlock
	metas := make([]*backend.BlockMeta, 0, len(m.metas))
	for _, b := range append(slices.Clone(m.metas), m.compactedMetas...) {
		if b.StartTime.Before(end) && b.EndTime.After(start) {
			metas = append(metas, b)
		}
	}
	return metas
}

func (m *mockReader) BlockMeta(context.Context, string, backend.UUID) (*backend.BlockMeta, *backend.CompactedBlockMeta, error) {
	return nil, nil, nil
}

func (m *mockReader) BlockMetas(string) []*backend.BlockMeta {
	return m.metas
}

func (m *mockReader) NoCompactBlocks(string) []backend.UUID {
	return nil
}

func (m *mockReader) Tenants() []string {
	return m.tenants
}

func (m *mockReader) Search(context.Context, *backend.BlockMeta, *tempopb.SearchRequest, common.SearchOptions) (*tempopb.SearchResponse, error) {
	return nil, nil
}

func (m *mockReader) Fetch(context.Context, *backend.BlockMeta, traceql.FetchSpansRequest, common.SearchOptions) (traceql.FetchSpansResponse, error) {
	return traceql.FetchSpansResponse{}, nil
}

func (m *mockReader) FetchSpans(context.Context, *backend.BlockMeta, traceql.FetchSpansRequest, common.SearchOptions) (traceql.FetchSpansOnlyResponse, error) {
	return traceql.FetchSpansOnlyResponse{}, nil
}

func (m *mockReader) FetchTagNames(context.Context, *backend.BlockMeta, traceql.FetchTagsRequest, traceql.FetchTagsCallback, common.MetricsCallback, common.SearchOptions) error {
	return nil
}

func (m *mockReader) EnablePolling(context.Context, blocklist.JobSharder) {}
func (m *mockReader) PollNow(context.Context)                             {}
func (m *mockReader) PollNotification(context.Context) <-chan struct{}    { return nil }
func (m *mockReader) Shutdown()                                           {}

//nolint:all deprecated

func TestBuildBackendRequests(t *testing.T) {
	tests := []struct {
		targetBytesPerRequest int
		metas                 []*backend.BlockMeta
		expectedURIs          []string
	}{
		{
			expectedURIs: []string{},
		},
		// block with no size
		{
			metas: []*backend.BlockMeta{
				{
					BlockID: backend.MustParse("00000000-0000-0000-0000-000000000000"),
				},
			},
			expectedURIs: []string{},
		},
		// block with no records
		{
			metas: []*backend.BlockMeta{
				{
					Size_:   1000,
					BlockID: backend.MustParse("00000000-0000-0000-0000-000000000000"),
				},
			},
			expectedURIs: []string{},
		},
		// meta.json fields
		{
			targetBytesPerRequest: 1000,
			metas: []*backend.BlockMeta{
				{
					Size_:         1000,
					TotalRecords:  100,
					BlockID:       backend.MustParse("00000000-0000-0000-0000-000000000000"),
					IndexPageSize: 13,
					Version:       "glarg",
				},
			},
			expectedURIs: []string{
				"/querier?blockID=00000000-0000-0000-0000-000000000000&encoding=none&end=20&footerSize=0&indexPageSize=13&pagesToSearch=100&size=1000&spss=3&start=10&startPage=0&totalRecords=100&version=glarg",
			},
		},
		// meta.json with dedicated columns
		{
			targetBytesPerRequest: 1000,
			metas: []*backend.BlockMeta{
				{
					Size_:         1000,
					TotalRecords:  10,
					BlockID:       backend.MustParse("00000000-0000-0000-0000-000000000000"),
					IndexPageSize: 13,
					Version:       "vParquet3",
					DedicatedColumns: backend.DedicatedColumns{
						{Scope: "span", Name: "net.sock.host.addr", Type: "string"},
					},
				},
			},
			expectedURIs: []string{
				"/querier?blockID=00000000-0000-0000-0000-000000000000&dc=%5B%7B%22name%22%3A%22net.sock.host.addr%22%7D%5D&encoding=none&end=20&footerSize=0&indexPageSize=13&pagesToSearch=10&size=1000&spss=3&start=10&startPage=0&totalRecords=10&version=vParquet3",
			},
		},
		// bytes/per request is too small for the page size
		{
			targetBytesPerRequest: 1,
			metas: []*backend.BlockMeta{
				{
					Size_:        1000,
					TotalRecords: 3,
					BlockID:      backend.MustParse("00000000-0000-0000-0000-000000000000"),
				},
			},
			expectedURIs: []string{
				"/querier?blockID=00000000-0000-0000-0000-000000000000&encoding=none&end=20&footerSize=0&indexPageSize=0&pagesToSearch=1&size=1000&spss=3&start=10&startPage=0&totalRecords=3&version=",
				"/querier?blockID=00000000-0000-0000-0000-000000000000&encoding=none&end=20&footerSize=0&indexPageSize=0&pagesToSearch=1&size=1000&spss=3&start=10&startPage=1&totalRecords=3&version=",
				"/querier?blockID=00000000-0000-0000-0000-000000000000&encoding=none&end=20&footerSize=0&indexPageSize=0&pagesToSearch=1&size=1000&spss=3&start=10&startPage=2&totalRecords=3&version=",
			},
		},
		// 100 pages, 10 bytes per page, 1k allowed per request
		{
			targetBytesPerRequest: 1000,
			metas: []*backend.BlockMeta{
				{
					Size_:        1000,
					TotalRecords: 100,
					BlockID:      backend.MustParse("00000000-0000-0000-0000-000000000000"),
				},
			},
			expectedURIs: []string{
				"/querier?blockID=00000000-0000-0000-0000-000000000000&encoding=none&end=20&footerSize=0&indexPageSize=0&pagesToSearch=100&size=1000&spss=3&start=10&startPage=0&totalRecords=100&version=",
			},
		},
		// 100 pages, 10 bytes per page, 900 allowed per request
		{
			targetBytesPerRequest: 900,
			metas: []*backend.BlockMeta{
				{
					Size_:        1000,
					TotalRecords: 100,
					BlockID:      backend.MustParse("00000000-0000-0000-0000-000000000000"),
				},
			},
			expectedURIs: []string{
				"/querier?blockID=00000000-0000-0000-0000-000000000000&encoding=none&end=20&footerSize=0&indexPageSize=0&pagesToSearch=90&size=1000&spss=3&start=10&startPage=0&totalRecords=100&version=",
				"/querier?blockID=00000000-0000-0000-0000-000000000000&encoding=none&end=20&footerSize=0&indexPageSize=0&pagesToSearch=90&size=1000&spss=3&start=10&startPage=90&totalRecords=100&version=",
			},
		},
		// two blocks
		{
			targetBytesPerRequest: 900,
			metas: []*backend.BlockMeta{
				{
					Size_:        1000,
					TotalRecords: 100,
					BlockID:      backend.MustParse("00000000-0000-0000-0000-000000000000"),
				},
				{
					Size_:        1000,
					TotalRecords: 200,
					BlockID:      backend.MustParse("00000000-0000-0000-0000-000000000001"),
				},
			},
			expectedURIs: []string{
				"/querier?blockID=00000000-0000-0000-0000-000000000000&encoding=none&end=20&footerSize=0&indexPageSize=0&pagesToSearch=90&size=1000&spss=3&start=10&startPage=0&totalRecords=100&version=",
				"/querier?blockID=00000000-0000-0000-0000-000000000000&encoding=none&end=20&footerSize=0&indexPageSize=0&pagesToSearch=90&size=1000&spss=3&start=10&startPage=90&totalRecords=100&version=",
				"/querier?blockID=00000000-0000-0000-0000-000000000001&encoding=none&end=20&footerSize=0&indexPageSize=0&pagesToSearch=180&size=1000&spss=3&start=10&startPage=0&totalRecords=200&version=",
				"/querier?blockID=00000000-0000-0000-0000-000000000001&encoding=none&end=20&footerSize=0&indexPageSize=0&pagesToSearch=180&size=1000&spss=3&start=10&startPage=180&totalRecords=200&version=",
			},
		},
	}

	for _, tc := range tests {
		req := httptest.NewRequest("GET", "/?k=test&v=test&start=10&end=20", nil)
		searchReq, err := api.ParseSearchRequest(req)
		require.NoError(t, err)

		ctx, cancelCause := context.WithCancelCause(context.Background())
		reqCh := make(chan pipeline.Request)
		iterFn := backendJobsFunc(tc.metas, tc.targetBytesPerRequest, defaultMostRecentShards, math.MaxUint32)

		go func() {
			buildBackendRequests(ctx, "test", pipeline.NewHTTPRequest(req), searchReq, false, 0, iterFn, nil, reqCh, cancelCause)
		}()

		actualURIs := []string{}
		for r := range reqCh {
			if r != nil {
				actualURIs = append(actualURIs, r.HTTPRequest().RequestURI)
			}
		}

		assert.NoError(t, ctx.Err())

		urisEqual(t, tc.expectedURIs, actualURIs)
	}
}

func TestBuildBackendRequestsShardNumbers(t *testing.T) {
	// Test that firstShard parameter correctly offsets the shard numbers
	tests := []struct {
		name                  string
		targetBytesPerRequest int
		metas                 []*backend.BlockMeta
		firstShard            int
		expectedShardNumbers  []int
	}{
		{
			name:                  "single block, firstShard=0",
			targetBytesPerRequest: 1000,
			metas: []*backend.BlockMeta{
				{
					Size_:         1000,
					TotalRecords:  10,
					BlockID:       backend.MustParse("00000000-0000-0000-0000-000000000000"),
					IndexPageSize: 13,
					Version:       "glarg",
				},
			},
			firstShard:           0,
			expectedShardNumbers: []int{0},
		},
		{
			name:                  "single block, firstShard=5",
			targetBytesPerRequest: 1000,
			metas: []*backend.BlockMeta{
				{
					Size_:         1000,
					TotalRecords:  10,
					BlockID:       backend.MustParse("00000000-0000-0000-0000-000000000000"),
					IndexPageSize: 13,
					Version:       "glarg",
				},
			},
			firstShard:           5,
			expectedShardNumbers: []int{5},
		},
		{
			name:                  "multiple blocks across different shards, firstShard=3",
			targetBytesPerRequest: 900,
			metas: []*backend.BlockMeta{
				{
					Size_:        1000,
					TotalRecords: 100,
					BlockID:      backend.MustParse("00000000-0000-0000-0000-000000000000"),
				},
				{
					Size_:        1000,
					TotalRecords: 200,
					BlockID:      backend.MustParse("00000000-0000-0000-0000-000000000001"),
				},
			},
			firstShard:           3,
			expectedShardNumbers: []int{3, 3, 4, 4}, // blocks split across backend shards 0 and 1, offset by firstShard=3
		},
		{
			name:                  "edge case: firstShard=100 with single block",
			targetBytesPerRequest: 1000,
			metas: []*backend.BlockMeta{
				{
					Size_:        1000,
					TotalRecords: 10,
					BlockID:      backend.MustParse("00000000-0000-0000-0000-000000000000"),
				},
			},
			firstShard:           100,
			expectedShardNumbers: []int{100},
		},
		{
			name:                  "three blocks with small pages to force multiple shards",
			targetBytesPerRequest: 1,
			metas: []*backend.BlockMeta{
				{
					Size_:        1000,
					TotalRecords: 3,
					BlockID:      backend.MustParse("00000000-0000-0000-0000-000000000000"),
				},
				{
					Size_:        1000,
					TotalRecords: 3,
					BlockID:      backend.MustParse("00000000-0000-0000-0000-000000000001"),
				},
				{
					Size_:        1000,
					TotalRecords: 3,
					BlockID:      backend.MustParse("00000000-0000-0000-0000-000000000002"),
				},
			},
			firstShard:           2,
			expectedShardNumbers: []int{2, 2, 2, 3, 3, 3, 4, 4, 4}, // 3 jobs per block across 3 shards (0,1,2) + firstShard offset (2)
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/?k=test&v=test&start=10&end=20", nil)
			searchReq, err := api.ParseSearchRequest(req)
			require.NoError(t, err)

			ctx, cancelCause := context.WithCancelCause(context.Background())
			reqCh := make(chan pipeline.Request, 10)
			iterFn := backendJobsFunc(tc.metas, tc.targetBytesPerRequest, defaultMostRecentShards, math.MaxUint32)

			go func() {
				buildBackendRequests(ctx, "test", pipeline.NewHTTPRequest(req), searchReq, false, tc.firstShard, iterFn, nil, reqCh, cancelCause)
			}()

			actualShardNumbers := []int{}
			for r := range reqCh {
				if r != nil {
					shardNum := r.ResponseData().(int)
					actualShardNumbers = append(actualShardNumbers, shardNum)
				}
			}

			require.NoError(t, ctx.Err())
			assert.Equal(t, tc.expectedShardNumbers, actualShardNumbers)
		})
	}
}

func TestBackendRequests(t *testing.T) {
	bm := backend.NewBlockMeta("test", uuid.New(), "wdwad")
	bm.StartTime = time.Unix(100, 0)
	bm.EndTime = time.Unix(200, 0)
	bm.Size_ = defaultTargetBytesPerRequest * 2
	bm.TotalRecords = 2

	s := &asyncSearchSharder{
		cfg: SearchSharderConfig{
			MostRecentShards: defaultMostRecentShards,
		},
		reader: &mockReader{metas: []*backend.BlockMeta{bm}},
	}

	tests := []struct {
		name               string
		request            string
		expectedReqsURIs   []string
		expectedJobs       int
		expectedBlocks     int
		expectedBlockBytes uint64
	}{
		{
			name:    "start and end same as block",
			request: "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=100&end=200",
			expectedReqsURIs: []string{
				"/querier?blockID=" + bm.BlockID.String() + "&encoding=none&end=200&footerSize=0&indexPageSize=0&limit=50&maxDuration=30ms&minDuration=10ms&pagesToSearch=1&size=209715200&spss=3&start=100&startPage=0&tags=foo%3Dbar&totalRecords=2&version=wdwad",
				"/querier?blockID=" + bm.BlockID.String() + "&encoding=none&end=200&footerSize=0&indexPageSize=0&limit=50&maxDuration=30ms&minDuration=10ms&pagesToSearch=1&size=209715200&spss=3&start=100&startPage=1&tags=foo%3Dbar&totalRecords=2&version=wdwad",
			},
			expectedJobs:       2,
			expectedBlocks:     1,
			expectedBlockBytes: defaultTargetBytesPerRequest * 2,
		},
		{
			name:    "start and end in block",
			request: "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=110&end=150",
			expectedReqsURIs: []string{
				"/querier?blockID=" + bm.BlockID.String() + "&encoding=none&end=150&footerSize=0&indexPageSize=0&limit=50&maxDuration=30ms&minDuration=10ms&pagesToSearch=1&size=209715200&spss=3&start=110&startPage=0&tags=foo%3Dbar&totalRecords=2&version=wdwad",
				"/querier?blockID=" + bm.BlockID.String() + "&encoding=none&end=150&footerSize=0&indexPageSize=0&limit=50&maxDuration=30ms&minDuration=10ms&pagesToSearch=1&size=209715200&spss=3&start=110&startPage=1&tags=foo%3Dbar&totalRecords=2&version=wdwad",
			},
			expectedJobs:       2,
			expectedBlocks:     1,
			expectedBlockBytes: defaultTargetBytesPerRequest * 2,
		},
		{
			name:    "skip_ast_transformations propagated to backend block requests",
			request: "/?start=100&end=200&skip_ast_transformations=or_to_in",
			expectedReqsURIs: []string{
				"/querier?blockID=" + bm.BlockID.String() + "&encoding=none&end=200&footerSize=0&indexPageSize=0&pagesToSearch=1&size=209715200&skip_ast_transformations=or_to_in&spss=3&start=100&startPage=0&totalRecords=2&version=wdwad",
				"/querier?blockID=" + bm.BlockID.String() + "&encoding=none&end=200&footerSize=0&indexPageSize=0&pagesToSearch=1&size=209715200&skip_ast_transformations=or_to_in&spss=3&start=100&startPage=1&totalRecords=2&version=wdwad",
			},
			expectedJobs:       2,
			expectedBlocks:     1,
			expectedBlockBytes: defaultTargetBytesPerRequest * 2,
		},
		{
			name:             "start and end out of block",
			request:          "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=10&end=20",
			expectedReqsURIs: make([]string, 0),
		},
		{
			name:             "no start and end",
			request:          "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50",
			expectedReqsURIs: make([]string, 0),
		},
		{
			name:             "only tags",
			request:          "/?tags=foo%3Dbar",
			expectedReqsURIs: make([]string, 0),
		},
		{
			name:             "no params",
			request:          "/",
			expectedReqsURIs: make([]string, 0),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", tc.request, nil)
			searchReq, err := api.ParseSearchRequest(r)
			require.NoError(t, err)

			stopCh := make(chan struct{})
			defer close(stopCh)
			reqCh := make(chan pipeline.Request)

			ctx, cancelCause := context.WithCancelCause(context.Background())
			pipelineRequest := pipeline.NewHTTPRequest(r)

			searchJobResponse := &combiner.SearchJobResponse{}
			s.backendRequests(ctx, "test", pipelineRequest, searchReq, searchJobResponse, reqCh, cancelCause)
			require.Equal(t, tc.expectedJobs, searchJobResponse.TotalJobs)
			require.Equal(t, tc.expectedBlocks, searchJobResponse.TotalBlocks)
			require.Equal(t, tc.expectedBlockBytes, searchJobResponse.TotalBytes)

			actualReqURIs := []string{}
			for r := range reqCh {
				if r != nil {
					actualReqURIs = append(actualReqURIs, r.HTTPRequest().RequestURI)
				}
			}
			require.NoError(t, ctx.Err())
			urisEqual(t, tc.expectedReqsURIs, actualReqURIs)
		})
	}
}

func TestIngesterRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		nownow := time.Now()

		now := int(nownow.Unix())

		ago := func(d string) int {
			duration, err := time.ParseDuration(d)
			require.NoError(t, err)
			return int(nownow.Add(-duration).Unix())
		}
		tenMinutesAgo := int(nownow.Add(-10 * time.Minute).Unix())
		fifteenMinutesAgo := int(nownow.Add(-15 * time.Minute).Unix())
		twentyMinutesAgo := int(nownow.Add(-20 * time.Minute).Unix())

		tests := []struct {
			request           string
			queryBackendAfter time.Duration
			ingesterShards    int
			expectedURI       []string
			expectedError     error
		}{
			// start/end is outside queryBackendAfter
			{
				request:           "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=10&end=20",
				queryBackendAfter: 10 * time.Minute,
				expectedURI:       []string{},
				ingesterShards:    1,
			},
			// start/end is inside queryBackendAfter
			{
				request:           "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(tenMinutesAgo) + "&end=" + strconv.Itoa(now),
				queryBackendAfter: 30 * time.Minute,
				expectedURI:       []string{"/querier?end=" + strconv.Itoa(now) + "&limit=50&maxDuration=30ms&minDuration=10ms&spss=3&start=" + strconv.Itoa(tenMinutesAgo) + "&tags=foo%3Dbar"},
				ingesterShards:    1,
			},
			// queryBackendAfter = 0 results in no ingester query
			{
				request:           "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(tenMinutesAgo) + "&end=" + strconv.Itoa(now),
				queryBackendAfter: 0,
				expectedURI:       []string{},
				ingesterShards:    1,
			},
			// start/end = 20 - 10 mins ago - break across query backend after
			//  ingester start/End = 15 - 10 mins ago
			{
				request:           "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(twentyMinutesAgo) + "&end=" + strconv.Itoa(tenMinutesAgo),
				queryBackendAfter: 15 * time.Minute,
				expectedURI:       []string{"/querier?end=" + strconv.Itoa(tenMinutesAgo) + "&limit=50&maxDuration=30ms&minDuration=10ms&spss=3&start=" + strconv.Itoa(fifteenMinutesAgo) + "&tags=foo%3Dbar"},
				ingesterShards:    1,
			},
			// start/end = 10 - now mins ago - break across query backend after
			//  ingester start/End = 10 - now mins ago
			//  backend start/End = 15 - 10 mins ago
			{
				request:           "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(tenMinutesAgo) + "&end=" + strconv.Itoa(now),
				queryBackendAfter: 15 * time.Minute,
				expectedURI:       []string{"/querier?end=" + strconv.Itoa(now) + "&limit=50&maxDuration=30ms&minDuration=10ms&spss=3&start=" + strconv.Itoa(tenMinutesAgo) + "&tags=foo%3Dbar"},
				ingesterShards:    1,
			},
			// start/end = 20 - now mins ago - break across query backend after
			//  ingester start/End = 15 - now mins ago
			//  backend start/End = 20 - 5 mins ago
			{
				request:           "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(twentyMinutesAgo) + "&end=" + strconv.Itoa(now),
				queryBackendAfter: 15 * time.Minute,
				expectedURI:       []string{"/querier?end=" + strconv.Itoa(now) + "&limit=50&maxDuration=30ms&minDuration=10ms&spss=3&start=" + strconv.Itoa(fifteenMinutesAgo) + "&tags=foo%3Dbar"},
				ingesterShards:    1,
			},
			{
				request:           "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50",
				queryBackendAfter: 15 * time.Minute,
				expectedURI:       []string{"minDuration=10ms&maxDuration=30ms&limit=50&spss=3&tags=foo%3Dbar"},
				ingesterShards:    1,
			},
			{
				request:           "/?limit=50",
				queryBackendAfter: 15 * time.Minute,
				expectedURI:       []string{"limit=50&spss=3"},
				ingesterShards:    1,
			},
			// start/end = 20 - 10 mins ago - break across query backend after
			//  ingester start/End = 15 - 10 mins ago -- 5 minutes split in 2 shards.
			{
				request:           "/?tags=foo%3Dbar&minDuration=12ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(ago("20m")) + "&end=" + strconv.Itoa(ago("10m")),
				queryBackendAfter: 15 * time.Minute,
				expectedURI: []string{
					"/querier?end=" + strconv.Itoa(ago("12.5m")) + "&limit=50&maxDuration=30ms&minDuration=12ms&spss=3&start=" + strconv.Itoa(ago("15m")) + "&tags=foo%3Dbar",
					"/querier?end=" + strconv.Itoa(ago("10m")) + "&limit=50&maxDuration=30ms&minDuration=12ms&spss=3&start=" + strconv.Itoa(ago("12.5m")) + "&tags=foo%3Dbar",
				},
				ingesterShards: 2,
			},
			// start/end when entirely within the ingester search window when split across 3 shards.
			{
				request:           "/?tags=foo%3Dbar&minDuration=11ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(ago("15m")) + "&end=" + strconv.Itoa(ago("0s")),
				queryBackendAfter: 15 * time.Minute,
				expectedURI: []string{
					"/querier?end=" + strconv.Itoa(ago("10m")) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("15m")) + "&tags=foo%3Dbar",
					"/querier?end=" + strconv.Itoa(ago("5m")) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("10m")) + "&tags=foo%3Dbar",
					"/querier?end=" + strconv.Itoa(now) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("5m")) + "&tags=foo%3Dbar",
				},
				ingesterShards: 3,
			},
			// start/end when entirely within ingeste search window, but check that we don't shard too much.
			{
				request:           "/?tags=foo%3Dbar&minDuration=11ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(ago("15m")) + "&end=" + strconv.Itoa(ago("0s")),
				queryBackendAfter: 5*time.Minute + 10*time.Second,
				expectedURI: []string{
					"/querier?end=" + strconv.Itoa(ago("4m10s")) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("5m10s")) + "&tags=foo%3Dbar",
					"/querier?end=" + strconv.Itoa(ago("3m10s")) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("4m10s")) + "&tags=foo%3Dbar",
					"/querier?end=" + strconv.Itoa(ago("2m10s")) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("3m10s")) + "&tags=foo%3Dbar",
					"/querier?end=" + strconv.Itoa(ago("1m10s")) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("2m10s")) + "&tags=foo%3Dbar",
					"/querier?end=" + strconv.Itoa(ago("10s")) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("1m10s")) + "&tags=foo%3Dbar",
					"/querier?end=" + strconv.Itoa(now) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("10s")) + "&tags=foo%3Dbar",
				},
				ingesterShards: 6,
			},
			// start/end when entirely within ingeste search window, but check that we don't shard too much with a large number of shards for a small window.
			{
				request:           "/?tags=foo%3Dbar&minDuration=11ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(ago("15m")) + "&end=" + strconv.Itoa(ago("0s")),
				queryBackendAfter: 5 * time.Minute,
				expectedURI: []string{
					"/querier?end=" + strconv.Itoa(ago("4m")) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("5m")) + "&tags=foo%3Dbar",
					"/querier?end=" + strconv.Itoa(ago("3m")) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("4m")) + "&tags=foo%3Dbar",
					"/querier?end=" + strconv.Itoa(ago("2m")) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("3m")) + "&tags=foo%3Dbar",
					"/querier?end=" + strconv.Itoa(ago("1m")) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("2m")) + "&tags=foo%3Dbar",
					"/querier?end=" + strconv.Itoa(now) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("1m")) + "&tags=foo%3Dbar",
				},
				ingesterShards: 30,
			},
			{
				request:           "/?tags=foo%3Dbar&minDuration=11ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(ago("15m")) + "&end=" + strconv.Itoa(ago("0s")),
				queryBackendAfter: 350 * time.Second,
				expectedURI: []string{
					"/querier?end=" + strconv.Itoa(ago("3m54s")) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("5m50s")) + "&tags=foo%3Dbar",
					"/querier?end=" + strconv.Itoa(ago("1m58s")) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("3m54s")) + "&tags=foo%3Dbar",
					"/querier?end=" + strconv.Itoa(now) + "&limit=50&maxDuration=30ms&minDuration=11ms&spss=3&start=" + strconv.Itoa(ago("1m58s")) + "&tags=foo%3Dbar",
				},
				ingesterShards: 3,
			},
		}

		for i, tc := range tests {
			t.Logf("test case %d", i)
			require.Greater(t, tc.ingesterShards, 0)
			s := &asyncSearchSharder{
				cfg: SearchSharderConfig{
					QueryBackendAfter: tc.queryBackendAfter,
					IngesterShards:    tc.ingesterShards,
				},
			}
			req := httptest.NewRequest("GET", tc.request, nil)

			searchReq, err := api.ParseSearchRequest(req)
			require.NoError(t, err)

			reqChan := make(chan pipeline.Request, tc.ingesterShards)
			defer close(reqChan)

			pr := pipeline.NewHTTPRequest(req)
			pr.SetWeight(2)
			actualSearchResponse, err := s.ingesterRequests("test", pr, *searchReq, reqChan)
			if tc.expectedError != nil {
				require.Equal(t, tc.expectedError, err)
				continue
			}
			require.NoError(t, err)
			require.Equal(t, len(tc.expectedURI), len(reqChan))
			require.Equal(t, len(tc.expectedURI), actualSearchResponse.TotalJobs)
			if len(tc.expectedURI) > 0 {
				require.Equal(t, len(tc.expectedURI), int(actualSearchResponse.Shards[0].TotalJobs))
				expectedCompletedThrough := math.MaxUint32      // normal ingester shard completes no time on purpose
				if searchReq.Start == 0 && searchReq.End == 0 { // ingester only search completes all time on purpose
					expectedCompletedThrough = 1
				}
				require.Equal(t, expectedCompletedThrough, int(actualSearchResponse.Shards[0].CompletedThroughSeconds))
			} else {
				require.Equal(t, 0, len(actualSearchResponse.Shards))
			}

			// drain the channel and check the URIs
			for _, expectedURI := range tc.expectedURI {
				req := <-reqChan
				require.NotNil(t, req)

				values := req.HTTPRequest().URL.Query()
				expectedQueryStringValues, err := url.ParseQuery(expectedURI)
				require.NoError(t, err)

				for k, v := range expectedQueryStringValues {
					key := k

					// Due the way the query string is parse, we need to ensure that
					// the first query param is captured.  Split the key on the first ? and
					// use the second part as the key.
					if strings.Contains(k, "?") {
						parts := strings.Split(k, "?")
						require.Equal(t, 2, len(parts))
						key = parts[1]
					}

					if key == "start" || key == "end" {
						// check the time difference between the expected and actual
						// start/end times is within a tolerance for the use of time.Now()
						// in the code compared to when the tests check the values.
						// Use 2s tolerance because timestamps are truncated to Unix seconds,
						// so crossing a second boundary causes a 1s difference.
						const tolerance = 2 * time.Second

						actual := timeFrom(t, values[key][0])
						expected := timeFrom(t, v[0])

						diff := expected.Sub(actual)
						assert.LessOrEqual(t, diff, tolerance)

						diff = actual.Sub(expected)
						assert.LessOrEqual(t, diff, tolerance)

						continue
					}

					require.Equal(t, v, values[k])
					require.Equal(t, 2, req.Weight())
				}
			}
		}
	})
}

func timeFrom(t *testing.T, n string) time.Time {
	i, err := strconv.ParseInt(n, 10, 32)
	require.NoError(t, err)
	return time.Unix(i, 0)
}

func TestBackendRange(t *testing.T) {
	now := int(time.Now().Unix())
	fiveMinutesAgo := int(time.Now().Add(-5 * time.Minute).Unix())
	tenMinutesAgo := int(time.Now().Add(-10 * time.Minute).Unix())
	fifteenMinutesAgo := int(time.Now().Add(-15 * time.Minute).Unix())
	twentyMinutesAgo := int(time.Now().Add(-20 * time.Minute).Unix())

	tests := []struct {
		request           string
		queryBackendAfter time.Duration
		expectedStart     uint32
		expectedEnd       uint32
	}{
		// start/end is outside queryBackendAfter
		{
			request:           "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=10&end=20",
			queryBackendAfter: time.Minute,
			expectedStart:     10,
			expectedEnd:       20,
		},
		// start/end is inside queryBackendAfter
		{
			request:           "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(tenMinutesAgo) + "&end=" + strconv.Itoa(now),
			queryBackendAfter: 15 * time.Minute,
			expectedStart:     uint32(fifteenMinutesAgo),
			expectedEnd:       uint32(fifteenMinutesAgo),
		},
		// queryBackendAfter = 0 results in no ingester query
		{
			request:           "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(tenMinutesAgo) + "&end=" + strconv.Itoa(now),
			queryBackendAfter: 0,
			expectedStart:     uint32(tenMinutesAgo),
			expectedEnd:       uint32(now),
		},
		// start/end = 20 - 10 mins ago - break across query backend after
		//  ingester start/End = 15 - 10 mins ago
		//  backend start/End = 20 - 10 mins ago
		{
			request:           "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(twentyMinutesAgo) + "&end=" + strconv.Itoa(tenMinutesAgo),
			queryBackendAfter: 5 * time.Minute,
			expectedStart:     uint32(twentyMinutesAgo),
			expectedEnd:       uint32(tenMinutesAgo),
		},
		// start/end = 10 - now mins ago - break across query backend after
		//  ingester start/End = 10 - now mins ago
		//  backend start/End = 15 - 10 mins ago
		{
			request:           "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(tenMinutesAgo) + "&end=" + strconv.Itoa(now),
			queryBackendAfter: 5 * time.Minute,
			expectedStart:     uint32(tenMinutesAgo),
			expectedEnd:       uint32(fiveMinutesAgo),
		},
		// start/end = 20 - now mins ago - break across query backend after
		//  ingester start/End = 15 - now mins ago
		//  backend start/End = 20 - 5 mins ago
		{
			request:           "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50&start=" + strconv.Itoa(twentyMinutesAgo) + "&end=" + strconv.Itoa(now),
			queryBackendAfter: 5 * time.Minute,
			expectedStart:     uint32(twentyMinutesAgo),
			expectedEnd:       uint32(fiveMinutesAgo),
		},
		// request without start and end should return start and end as 0
		{
			request:           "/?tags=foo%3Dbar&minDuration=10ms&maxDuration=30ms&limit=50",
			queryBackendAfter: 5 * time.Minute,
			expectedStart:     0,
			expectedEnd:       0,
		},
	}

	for _, tc := range tests {
		req := httptest.NewRequest("GET", tc.request, nil)

		searchReq, err := api.ParseSearchRequest(req)
		require.NoError(t, err)

		actualStart, actualEnd := backendRange(searchReq.Start, searchReq.End, tc.queryBackendAfter)
		assert.Equal(t, int(tc.expectedStart), int(actualStart))
		assert.Equal(t, int(tc.expectedEnd), int(actualEnd))
	}
}

func TestTotalJobsIncludesIngester(t *testing.T) {
	next := pipeline.AsyncRoundTripperFunc[combiner.PipelineResponse](func(_ pipeline.Request) (pipeline.Responses[combiner.PipelineResponse], error) {
		resString, err := (&jsonpb.Marshaler{}).MarshalToString(&tempopb.SearchResponse{
			Metrics: &tempopb.SearchMetrics{},
		})
		require.NoError(t, err)

		return pipeline.NewHTTPToAsyncResponse(&http.Response{
			Body:       io.NopCloser(strings.NewReader(resString)),
			StatusCode: 200,
		}), nil
	})

	o, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.DefaultRegisterer)
	require.NoError(t, err)

	blockTime := time.Now().Add(-10 * time.Minute).Unix()

	sharder := newAsyncSearchSharder(&mockReader{
		metas: []*backend.BlockMeta{ // one block with 2 records that are each the target bytes per request will force 2 sub queries
			{
				StartTime:    time.Unix(blockTime, 0),
				EndTime:      time.Unix(blockTime, 0),
				Size_:        defaultTargetBytesPerRequest * 2,
				TotalRecords: 2,
				BlockID:      backend.MustParse("00000000-0000-0000-0000-000000000000"),
			},
		},
	}, o, SearchSharderConfig{
		QueryBackendAfter:     5 * time.Minute,
		ConcurrentRequests:    1, // 1 concurrent request to force order
		TargetBytesPerRequest: defaultTargetBytesPerRequest,
		MostRecentShards:      defaultMostRecentShards,
		IngesterShards:        1,
	}, nil, newJobsPerQueryHistogram(), nil, log.NewNopLogger())
	testRT := sharder.Wrap(next)

	// query range straddles the QueryBackendAfter boundary so both backend and ingester are queried
	path := fmt.Sprintf("/?start=%d&end=%d", blockTime-1, time.Now().Unix())
	req := httptest.NewRequest("GET", path, nil)
	ctx := req.Context()
	ctx = user.InjectOrgID(ctx, "blerg")
	req = req.WithContext(ctx)

	resps, err := testRT.RoundTrip(pipeline.NewHTTPRequest(req))
	require.NoError(t, err)
	// find a response with total jobs > . this is the metadata response

	totalJobs := 0
	for {
		res, done, err := resps.Next(context.Background())

		if res.IsMetadata() {
			searchJobResponse := res.(*combiner.SearchJobResponse)
			totalJobs += searchJobResponse.TotalJobs

			break
		}

		require.NoError(t, err)
		require.False(t, done)
	}

	// 2 jobs for the meta + 1 for the ingester
	assert.Equal(t, 3, totalJobs)
}

func TestSearchSharderRoundTripBadRequest(t *testing.T) {
	next := pipeline.AsyncRoundTripperFunc[combiner.PipelineResponse](func(_ pipeline.Request) (pipeline.Responses[combiner.PipelineResponse], error) {
		return nil, nil
	})

	o, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.DefaultRegisterer)
	require.NoError(t, err)

	sharder := newAsyncSearchSharder(&mockReader{}, o, SearchSharderConfig{
		ConcurrentRequests:    defaultConcurrentRequests,
		TargetBytesPerRequest: defaultTargetBytesPerRequest,
		MostRecentShards:      defaultMostRecentShards,
		MaxDuration:           5 * time.Minute,
		MaxSpansPerSpanSet:    100,
	}, nil, newJobsPerQueryHistogram(), nil, log.NewNopLogger())
	testRT := sharder.Wrap(next)

	// no org id
	req := httptest.NewRequest("GET", "/?start=1000&end=1100", nil)
	resp, err := testRT.RoundTrip(pipeline.NewHTTPRequest(req))
	testBadRequestFromResponses(t, resp, err, "no org id")

	// start/end outside of max duration
	req = httptest.NewRequest("GET", "/?start=1000&end=1500", nil)
	req = req.WithContext(user.InjectOrgID(req.Context(), "blerg"))
	resp, err = testRT.RoundTrip(pipeline.NewHTTPRequest(req))
	testBadRequestFromResponses(t, resp, err, "range specified by start and end exceeds 5m0s. received start=1000 end=1500")

	// spans per span set greater than maximum
	req = httptest.NewRequest("GET", "/?spss=200", nil)
	req = req.WithContext(user.InjectOrgID(req.Context(), "blerg"))
	resp, err = testRT.RoundTrip(pipeline.NewHTTPRequest(req))
	testBadRequestFromResponses(t, resp, err, "spans per span set exceeds 100. received 200")

	// bad request
	req = httptest.NewRequest("GET", "/?start=asdf&end=1500", nil)
	resp, err = testRT.RoundTrip(pipeline.NewHTTPRequest(req))
	testBadRequestFromResponses(t, resp, err, "invalid start: strconv.ParseUint: parsing \"asdf\": invalid syntax")

	// test max duration error with overrides
	o, err = overrides.NewOverrides(overrides.Config{
		Defaults: overrides.Overrides{
			Read: overrides.ReadOverrides{
				MaxSearchDuration: model.Duration(time.Minute),
			},
		},
	}, nil, prometheus.DefaultRegisterer)
	require.NoError(t, err)

	sharder = newAsyncSearchSharder(&mockReader{}, o, SearchSharderConfig{
		ConcurrentRequests:    defaultConcurrentRequests,
		TargetBytesPerRequest: defaultTargetBytesPerRequest,
		MostRecentShards:      defaultMostRecentShards,
		MaxDuration:           5 * time.Minute,
	}, nil, newJobsPerQueryHistogram(), nil, log.NewNopLogger())
	testRT = sharder.Wrap(next)

	req = httptest.NewRequest("GET", "/?start=1000&end=1500", nil)
	req = req.WithContext(user.InjectOrgID(req.Context(), "blerg"))
	resp, err = testRT.RoundTrip(pipeline.NewHTTPRequest(req))
	testBadRequestFromResponses(t, resp, err, "range specified by start and end exceeds 1m0s. received start=1000 end=1500")
}

func testBadRequestFromResponses(t *testing.T, resp pipeline.Responses[combiner.PipelineResponse], err error, expectedBody string) {
	require.NoError(t, err)

	r, done, err := resp.Next(context.Background())
	require.NoError(t, err)
	require.True(t, done) // there should only be one response

	testBadRequest(t, r.HTTPResponse(), err, expectedBody)
}

func testBadRequest(t *testing.T, resp *http.Response, err error, expectedBody string) {
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Nil(t, err)
	buff, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, expectedBody, string(buff))
}

func TestAdjustLimit(t *testing.T) {
	l, err := adjustLimit(0, 10, 0)
	require.Equal(t, uint32(10), l)
	require.NoError(t, err)

	l, err = adjustLimit(3, 10, 0)
	require.Equal(t, uint32(3), l)
	require.NoError(t, err)

	l, err = adjustLimit(3, 10, 20)
	require.Equal(t, uint32(3), l)
	require.NoError(t, err)

	l, err = adjustLimit(25, 10, 20)
	require.Equal(t, uint32(0), l)
	require.EqualError(t, err, "limit 25 exceeds max limit 20")
}

func newJobsPerQueryHistogram() *prometheus.HistogramVec {
	return prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "test_query_frontend_jobs_per_query",
		Help:    "Test histogram for jobs per query.",
		Buckets: prometheus.DefBuckets,
	}, []string{"op"})
}

func TestHashTraceQLQuery(t *testing.T) {
	// exact same queries should have the same hash
	h1 := hashForSearchRequest(&tempopb.SearchRequest{Query: "{ span.foo = `bar` }"})
	h2 := hashForSearchRequest(&tempopb.SearchRequest{Query: "{ span.foo = `bar` }"})
	require.Equal(t, h1, h2)

	// equivalent queries should have the same hash
	h1 = hashForSearchRequest(&tempopb.SearchRequest{Query: "{ span.foo = `bar`     }"})
	h2 = hashForSearchRequest(&tempopb.SearchRequest{Query: "{ span.foo = `bar` }"})
	require.Equal(t, h1, h2)

	h1 = hashForSearchRequest(&tempopb.SearchRequest{Query: "{ (span.foo = `bar`) || (span.bar = `foo`) }"})
	h2 = hashForSearchRequest(&tempopb.SearchRequest{Query: "{ span.foo = `bar` || span.bar = `foo` }"})
	require.Equal(t, h1, h2)

	// different queries should have different hashes
	h1 = hashForSearchRequest(&tempopb.SearchRequest{Query: "{ span.foo = `bar` }"})
	h2 = hashForSearchRequest(&tempopb.SearchRequest{Query: "{ span.foo = `baz` }"})
	require.NotEqual(t, h1, h2)

	// invalid queries should return 0
	h1 = hashForSearchRequest(&tempopb.SearchRequest{Query: "{ span.foo = `bar` "})
	require.Equal(t, uint64(0), h1)

	h1 = hashForSearchRequest(&tempopb.SearchRequest{Query: ""})
	require.Equal(t, uint64(0), h1)

	// same queries with different spss and limit should have the different hash
	h1 = hashForSearchRequest(&tempopb.SearchRequest{Query: "{ span.foo = `bar` }", Limit: 1})
	h2 = hashForSearchRequest(&tempopb.SearchRequest{Query: "{ span.foo = `bar` }", Limit: 2})
	require.NotEqual(t, h1, h2)

	h1 = hashForSearchRequest(&tempopb.SearchRequest{Query: "{ span.foo = `bar` }", SpansPerSpanSet: 1})
	h2 = hashForSearchRequest(&tempopb.SearchRequest{Query: "{ span.foo = `bar` }", SpansPerSpanSet: 2})
	require.NotEqual(t, h1, h2)
}

func TestBackendShards(t *testing.T) {
	tcs := []struct {
		name      string
		maxShards int
		searchEnd uint32
		expected  []shardtracker.Shard
	}{
		{
			name:      "1 shard, puts all jobs in one shard",
			maxShards: 1,
			searchEnd: 50,
			expected: []shardtracker.Shard{
				{TotalJobs: 8, CompletedThroughSeconds: 1},
			},
		},
		{
			name:      "2 shards, split evenly between",
			maxShards: 2,
			searchEnd: 50,
			expected: []shardtracker.Shard{
				{TotalJobs: 4, CompletedThroughSeconds: 30},
				{TotalJobs: 4, CompletedThroughSeconds: 1},
			},
		},
		{
			name:      "3 shards, one for each block",
			maxShards: 3,
			searchEnd: 50,
			expected: []shardtracker.Shard{
				{TotalJobs: 2, CompletedThroughSeconds: 40},
				{TotalJobs: 2, CompletedThroughSeconds: 30},
				{TotalJobs: 4, CompletedThroughSeconds: 1},
			},
		},
		{
			name:      "4 shards, one for each block",
			maxShards: 4,
			searchEnd: 50,
			expected: []shardtracker.Shard{
				{TotalJobs: 2, CompletedThroughSeconds: 40},
				{TotalJobs: 2, CompletedThroughSeconds: 30},
				{TotalJobs: 2, CompletedThroughSeconds: 20},
				{TotalJobs: 2, CompletedThroughSeconds: 1},
			},
		},
		{
			name:      "5 shards, one for each block",
			maxShards: 5,
			searchEnd: 50,
			expected: []shardtracker.Shard{
				{TotalJobs: 2, CompletedThroughSeconds: 40},
				{TotalJobs: 2, CompletedThroughSeconds: 30},
				{TotalJobs: 2, CompletedThroughSeconds: 20},
				{TotalJobs: 2, CompletedThroughSeconds: 10},
			},
		},
		{
			name:      "4 shards, search end forces 2 blocks in the first shard",
			maxShards: 4,
			searchEnd: 35,
			expected: []shardtracker.Shard{
				{TotalJobs: 4, CompletedThroughSeconds: 30},
				{TotalJobs: 2, CompletedThroughSeconds: 20},
				{TotalJobs: 2, CompletedThroughSeconds: 10},
			},
		},
		{
			name:      "4 shards, search end forces 3 blocks in the first shard",
			maxShards: 4,
			searchEnd: 25,
			expected: []shardtracker.Shard{
				{TotalJobs: 6, CompletedThroughSeconds: 20},
				{TotalJobs: 2, CompletedThroughSeconds: 10},
			},
		},
		{
			name:      "2 shards, search end forces 2 blocks in the first shard",
			maxShards: 2,
			searchEnd: 35,
			expected: []shardtracker.Shard{
				{TotalJobs: 4, CompletedThroughSeconds: 30},
				{TotalJobs: 4, CompletedThroughSeconds: 1},
			},
		},
	}

	// create 4 metas with 2 records each for all the above test cases to use. 8 jobs total
	metas := make([]*backend.BlockMeta, 0, 4)
	for i := 0; i < 4; i++ {
		metas = append(metas, &backend.BlockMeta{
			StartTime:    time.Unix(int64(i*10), 0),        // block 0 starts at 0
			EndTime:      time.Unix(int64(i*10)+10, 0),     // block 0 ends a 10
			Size_:        defaultTargetBytesPerRequest * 2, // 2 jobs per block
			TotalRecords: 2,
			BlockID:      backend.MustParse("00000000-0000-0000-0000-000000000000"),
		})
	}

	// sort
	sort.Slice(metas, func(i, j int) bool {
		return metas[i].EndTime.After(metas[j].EndTime)
	})

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			fn := backendJobsFunc(metas, defaultTargetBytesPerRequest, tc.maxShards, tc.searchEnd)
			actualShards := []shardtracker.Shard{}

			fn(func(jobs int, _ uint64, completedThroughTime uint32) {
				actualShards = append(actualShards, shardtracker.Shard{
					TotalJobs:               uint32(jobs),
					CompletedThroughSeconds: completedThroughTime,
				})
			}, nil)

			assert.Equal(t, tc.expected, actualShards)
		})
	}
}

func TestSearchSharderReturnsConsistentShards(t *testing.T) {
	now := time.Now()

	// Create various block metas for testing different scenarios
	blockMetas := []*backend.BlockMeta{
		// Recent blocks (last 5 minutes)
		{StartTime: now.Add(-5 * time.Minute), EndTime: now.Add(-3 * time.Minute), Size_: defaultTargetBytesPerRequest, TotalRecords: 10, BlockID: backend.MustParse("00000000-0000-0000-0000-000000000001")},
		{StartTime: now.Add(-3 * time.Minute), EndTime: now.Add(-1 * time.Minute), Size_: defaultTargetBytesPerRequest * 2, TotalRecords: 20, BlockID: backend.MustParse("00000000-0000-0000-0000-000000000002")},

		// Medium age blocks (10-20 minutes)
		{StartTime: now.Add(-20 * time.Minute), EndTime: now.Add(-15 * time.Minute), Size_: defaultTargetBytesPerRequest * 3, TotalRecords: 30, BlockID: backend.MustParse("00000000-0000-0000-0000-000000000003")},
		{StartTime: now.Add(-15 * time.Minute), EndTime: now.Add(-10 * time.Minute), Size_: defaultTargetBytesPerRequest, TotalRecords: 15, BlockID: backend.MustParse("00000000-0000-0000-0000-000000000004")},

		// Old blocks (30+ minutes)
		{StartTime: now.Add(-40 * time.Minute), EndTime: now.Add(-35 * time.Minute), Size_: defaultTargetBytesPerRequest * 4, TotalRecords: 40, BlockID: backend.MustParse("00000000-0000-0000-0000-000000000005")},
		{StartTime: now.Add(-35 * time.Minute), EndTime: now.Add(-30 * time.Minute), Size_: defaultTargetBytesPerRequest * 2, TotalRecords: 25, BlockID: backend.MustParse("00000000-0000-0000-0000-000000000006")},
	}

	o, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.DefaultRegisterer)
	require.NoError(t, err)

	const ingesterShards = 3
	const mostRecentShards = 10

	const queryBackendAfter = 5 * time.Minute

	// Test scenarios with different configurations
	testCases := []struct {
		name      string
		startTime time.Time
		endTime   time.Time
	}{
		{
			name:      "ingester_only_recent",
			startTime: now.Add(-5 * time.Minute),
			endTime:   now,
		},
		{
			name:      "backend_only_old",
			startTime: now.Add(-40 * time.Minute),
			endTime:   now.Add(-30 * time.Minute),
		},
		{
			name:      "both_ingester_and_backend",
			startTime: now.Add(-25 * time.Minute),
			endTime:   now,
		},
		{
			name:      "multiple_shards_complex",
			startTime: now.Add(-45 * time.Minute),
			endTime:   now,
		},
		{
			name:      "edge_case_boundaries",
			startTime: now.Add(-15 * time.Minute),
			endTime:   now.Add(-14 * time.Minute),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sharder := newAsyncSearchSharder(&mockReader{metas: blockMetas}, o, SearchSharderConfig{
				QueryBackendAfter:     queryBackendAfter,
				IngesterShards:        ingesterShards,
				MostRecentShards:      mostRecentShards,
				TargetBytesPerRequest: defaultTargetBytesPerRequest,
				ConcurrentRequests:    5,
			}, nil, newJobsPerQueryHistogram(), nil, log.NewNopLogger())

			// Create request with the test scenario time range
			path := fmt.Sprintf("/?tags=service%%3Dapi&limit=100&start=%d&end=%d",
				tc.startTime.Unix(), tc.endTime.Unix())
			req := httptest.NewRequest("GET", path, nil)
			req = req.WithContext(user.InjectOrgID(req.Context(), "test-tenant"))

			_, err = api.ParseSearchRequest(req)
			require.NoError(t, err)

			// Execute the search using the sharder
			next := pipeline.AsyncRoundTripperFunc[combiner.PipelineResponse](func(r pipeline.Request) (pipeline.Responses[combiner.PipelineResponse], error) {
				// Mock response for each request
				resString, err := (&jsonpb.Marshaler{}).MarshalToString(&tempopb.SearchResponse{
					Metrics: &tempopb.SearchMetrics{},
				})
				require.NoError(t, err)

				return pipeline.NewAsyncResponse(shardResponse{
					resp: &http.Response{
						Body:       io.NopCloser(strings.NewReader(resString)),
						StatusCode: 200,
					},
					shard: r.ResponseData(),
				}), nil
			})

			testRT := sharder.Wrap(next)
			resps, err := testRT.RoundTrip(pipeline.NewHTTPRequest(req))
			require.NoError(t, err)

			// collect all responses and tally the shards counts. make sure they match the returned shards in the job response
			var searchJobResponse *combiner.SearchJobResponse
			actualShards := make([]int, 50)

			for {
				res, done, err := resps.Next(context.Background())
				require.NoError(t, err)

				if done || res == nil {
					break
				}

				if res.IsMetadata() {
					if jobRes, ok := res.(*combiner.SearchJobResponse); ok {
						searchJobResponse = jobRes
						continue
					}
				}

				shardIdx := res.RequestData().(int)
				actualShards[shardIdx]++
			}

			require.NotNil(t, searchJobResponse, "Expected to receive SearchJobResponse metadata")

			// validate each shard bucket received the expected number of jobs
			for i, shard := range searchJobResponse.Shards {
				require.Equal(t, int(shard.TotalJobs), actualShards[i])
			}

			// Validate shard ordering (should be ordered by CompletedThroughSeconds descending, with MaxUint32 first)
			for i := 1; i < len(searchJobResponse.Shards); i++ {
				prev := searchJobResponse.Shards[i-1]
				curr := searchJobResponse.Shards[i]

				if prev.CompletedThroughSeconds != math.MaxUint32 && curr.CompletedThroughSeconds != math.MaxUint32 {
					require.GreaterOrEqual(t, prev.CompletedThroughSeconds, curr.CompletedThroughSeconds,
						"Backend shards should be ordered by CompletedThroughSeconds descending (most recent first)")
				}
			}

			// fmt.Println("Test case:", tc.name, "passed with shards:", searchJobResponse.Shards)
		})
	}
}

// TestDefaultSpansPerSpanSet verifies that the default_spans_per_span_set configuration
// is properly used when no spss parameter is provided in the request
func TestDefaultSpansPerSpanSet(t *testing.T) {
	tests := []struct {
		name               string
		configDefault      uint32
		requestSpss        string // empty means no spss param
		expectedSpss       uint32
		maxSpansPerSpanSet uint32
	}{
		{
			name:               "use configured default when no spss param",
			configDefault:      10,
			requestSpss:        "",
			expectedSpss:       10,
			maxSpansPerSpanSet: 100,
		},
		{
			name:               "use zero as configured default (unlimited)",
			configDefault:      0,
			requestSpss:        "",
			expectedSpss:       0, // 0 means unlimited when explicitly configured
			maxSpansPerSpanSet: 0,
		},
		{
			name:               "override configured default with request param",
			configDefault:      10,
			requestSpss:        "5",
			expectedSpss:       5,
			maxSpansPerSpanSet: 100,
		},
		{
			name:               "spss=0 in URL means unlimited when max=0",
			configDefault:      10,
			requestSpss:        "0",
			expectedSpss:       0, // 0 means unlimited, not "return 0 spans"
			maxSpansPerSpanSet: 0, // max=0 means unlimited allowed
		},
		{
			name:               "respect max_spans_per_span_set=0 (unlimited)",
			configDefault:      10,
			requestSpss:        "1000",
			expectedSpss:       1000,
			maxSpansPerSpanSet: 0, // 0 means unlimited
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Track the actual spss value that was used
			var capturedSpss uint32

			next := pipeline.AsyncRoundTripperFunc[combiner.PipelineResponse](func(r pipeline.Request) (pipeline.Responses[combiner.PipelineResponse], error) {
				// Parse the request to capture spss
				req, err := api.ParseSearchRequest(r.HTTPRequest())
				if err == nil {
					capturedSpss = req.SpansPerSpanSet
				}
				return pipeline.NewAsyncResponse(nil), nil
			})

			o, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.DefaultRegisterer)
			require.NoError(t, err)

			sharder := newAsyncSearchSharder(&mockReader{}, o, SearchSharderConfig{
				ConcurrentRequests:     defaultConcurrentRequests,
				TargetBytesPerRequest:  defaultTargetBytesPerRequest,
				DefaultSpansPerSpanSet: tc.configDefault,
				MaxSpansPerSpanSet:     tc.maxSpansPerSpanSet,
			}, nil, newJobsPerQueryHistogram(), nil, log.NewNopLogger())
			testRT := sharder.Wrap(next)

			// Build request URL
			urlPath := "/"
			if tc.requestSpss != "" {
				urlPath = "/?spss=" + tc.requestSpss
			}

			req := httptest.NewRequest("GET", urlPath, nil)
			req = req.WithContext(user.InjectOrgID(req.Context(), "test-tenant"))

			resps, err := testRT.RoundTrip(pipeline.NewHTTPRequest(req))
			require.NoError(t, err)

			// Drain responses to ensure all the goroutines complete
			for {
				_, done, err := resps.Next(context.Background())
				require.NoError(t, err)
				if done {
					break
				}
			}

			assert.Equal(t, tc.expectedSpss, capturedSpss, "spss value mismatch")
		})
	}
}

// TestSkipASTTransformationsMerge verifies that the per-request skip_ast_transformations
// URL parameter is merged with the global config list rather than overwritten by it.
func TestSkipASTTransformationsMerge(t *testing.T) {
	tests := []struct {
		name         string
		globalSkip   []string
		requestSkip  string // URL param value; empty means param is absent
		expectedSkip []string
	}{
		{
			name:         "global config only",
			globalSkip:   []string{"global_skip"},
			requestSkip:  "",
			expectedSkip: []string{"global_skip"},
		},
		{
			name:         "per-request only",
			globalSkip:   nil,
			requestSkip:  "per_req_skip",
			expectedSkip: []string{"per_req_skip"},
		},
		{
			name:         "merge global and per-request",
			globalSkip:   []string{"global_skip"},
			requestSkip:  "per_req_skip",
			expectedSkip: []string{"global_skip", "per_req_skip"},
		},
		{
			name:         "duplicated entries",
			globalSkip:   []string{"or_to_in"},
			requestSkip:  "or_to_in",
			expectedSkip: []string{"or_to_in"},
		},
		{
			name:         "neither",
			globalSkip:   nil,
			requestSkip:  "",
			expectedSkip: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var capturedSkip []string

			next := pipeline.AsyncRoundTripperFunc[combiner.PipelineResponse](func(r pipeline.Request) (pipeline.Responses[combiner.PipelineResponse], error) {
				req, err := api.ParseSearchRequest(r.HTTPRequest())
				if err == nil {
					capturedSkip = req.SkipASTTransformations
				}
				return pipeline.NewAsyncResponse(nil), nil
			})

			o, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.DefaultRegisterer)
			require.NoError(t, err)

			sharder := newAsyncSearchSharder(&mockReader{}, o, SearchSharderConfig{
				ConcurrentRequests:    defaultConcurrentRequests,
				TargetBytesPerRequest: defaultTargetBytesPerRequest,
			}, tc.globalSkip, newJobsPerQueryHistogram(), nil, log.NewNopLogger())
			testRT := sharder.Wrap(next)

			urlPath := "/"
			if tc.requestSkip != "" {
				urlPath = "/?skip_ast_transformations=" + tc.requestSkip
			}

			req := httptest.NewRequest("GET", urlPath, nil)
			req = req.WithContext(user.InjectOrgID(req.Context(), "test-tenant"))

			resps, err := testRT.RoundTrip(pipeline.NewHTTPRequest(req))
			require.NoError(t, err)

			for {
				_, done, err := resps.Next(context.Background())
				require.NoError(t, err)
				if done {
					break
				}
			}

			assert.Equal(t, tc.expectedSkip, capturedSkip, "skip_ast_transformations mismatch")
		})
	}
}

func urisEqual(t *testing.T, expectedURIs, actualURIs []string) {
	require.Equal(t, len(expectedURIs), len(actualURIs))

	for i, expected := range expectedURIs {
		actual := actualURIs[i]

		e, err := url.Parse(expected)
		require.NoError(t, err)
		a, err := url.Parse(actual)
		require.NoError(t, err)

		e.RawQuery = e.Query().Encode()
		a.RawQuery = a.Query().Encode()

		assert.Equal(t, e, a)
	}
}

// nopNext stands in for the pipeline after the sharder, whose responses these tests ignore.
var nopNext = pipeline.AsyncRoundTripperFunc[combiner.PipelineResponse](func(_ pipeline.Request) (pipeline.Responses[combiner.PipelineResponse], error) {
	return nil, nil
})

func TestSearchSharderScannedBytesLimit(t *testing.T) {
	metas := []*backend.BlockMeta{
		{StartTime: time.Unix(3000, 0), EndTime: time.Unix(4000, 0), Size_: 100, BlockID: backend.MustParse("00000000-0000-0000-0000-000000000001")},
		{StartTime: time.Unix(1000, 0), EndTime: time.Unix(2000, 0), Size_: 100, BlockID: backend.MustParse("00000000-0000-0000-0000-000000000002")},
	}

	tcs := []struct {
		name            string
		query           string
		maxScannedBytes uint64
		maxDuration     time.Duration
		minDuration     time.Duration
		overrides       overrides.ReadOverrides
		wantErr         string
		wantResult      string
		wantLog         string
		wantCalls       int
	}{
		{
			name:        "limit off keeps the max_duration error and logs nothing",
			query:       "/?start=1&end=8200",
			maxDuration: time.Hour,
			wantErr:     "range specified by start and end exceeds 1h0m0s. received start=1 end=8200",
		},
		{
			name:            "over max_duration keeps its error and is logged",
			query:           "/?start=1&end=8200",
			maxScannedBytes: 150,
			maxDuration:     time.Hour,
			wantErr:         "range specified by start and end exceeds 1h0m0s. received start=1 end=8200",
			wantResult:      queryRejectedMaxDuration,
			wantCalls:       1,
			wantLog: `level=info msg="scanned bytes limit" tenant=blerg op=search max_duration=3600 min_duration=0 max_scanned_bytes=150 requested_seconds=8199 estimated_scanned_bytes=200 estimated_range_seconds=0 result=rejected_max_duration
`,
		},
		{
			name:            "over max_scanned_bytes",
			query:           "/?start=1&end=8200",
			maxScannedBytes: 150,
			maxDuration:     168 * time.Hour,
			// min_duration applies above the 1h43m19s the bytes allow, so the config value must reach the decision.
			minDuration: 2 * time.Hour,
			wantErr:     "search query time range of 2h16m39s reads too much data, the allowed range for tenant blerg is 2h0m0s",
			wantResult:  queryRejectedBytes,
			wantCalls:   1,
			wantLog: `level=info msg="scanned bytes limit" tenant=blerg op=search max_duration=604800 min_duration=7200 max_scanned_bytes=150 requested_seconds=8199 estimated_scanned_bytes=200 estimated_range_seconds=7200 result=rejected_scanned_bytes
`,
		},
		{
			name:            "allowed range is truncated to whole seconds in the error",
			query:           "/?start=1&end=8200",
			maxScannedBytes: 150,
			maxDuration:     168 * time.Hour,
			wantErr:         "search query time range of 2h16m39s reads too much data, the allowed range for tenant blerg is 1h43m19s",
			wantResult:      queryRejectedBytes,
			wantCalls:       1,
			wantLog: `level=info msg="scanned bytes limit" tenant=blerg op=search max_duration=604800 min_duration=0 max_scanned_bytes=150 requested_seconds=8199 estimated_scanned_bytes=200 estimated_range_seconds=6199 result=rejected_scanned_bytes
`,
		},
		{
			name:            "spans per span set error comes before the range limits and is not logged",
			query:           "/?start=1&end=8200&spss=200",
			maxScannedBytes: 150,
			maxDuration:     time.Hour,
			wantErr:         "spans per span set exceeds 100. received 200",
		},
		{
			// Each override must replace its config value, or the search fits the 10,000 byte limit.
			name:            "overrides beat the config",
			query:           "/?start=1&end=8200",
			maxScannedBytes: 10_000,
			maxDuration:     168 * time.Hour,
			minDuration:     time.Hour,
			overrides:       overrides.ReadOverrides{MaxSearchScannedBytes: 150, MinSearchDuration: model.Duration(2 * time.Hour)},
			wantErr:         "search query time range of 2h16m39s reads too much data, the allowed range for tenant blerg is 2h0m0s",
			wantResult:      queryRejectedBytes,
			wantCalls:       1,
			wantLog: `level=info msg="scanned bytes limit" tenant=blerg op=search max_duration=604800 min_duration=7200 max_scanned_bytes=150 requested_seconds=8199 estimated_scanned_bytes=200 estimated_range_seconds=7200 result=rejected_scanned_bytes
`,
		},
		{
			name:            "max_duration override beats the config",
			query:           "/?start=1&end=8200",
			maxScannedBytes: 150,
			maxDuration:     168 * time.Hour,
			overrides:       overrides.ReadOverrides{MaxSearchDuration: model.Duration(time.Hour)},
			wantErr:         "range specified by start and end exceeds 1h0m0s. received start=1 end=8200",
			wantResult:      queryRejectedMaxDuration,
			wantCalls:       1,
			wantLog: `level=info msg="scanned bytes limit" tenant=blerg op=search max_duration=3600 min_duration=0 max_scanned_bytes=150 requested_seconds=8199 estimated_scanned_bytes=200 estimated_range_seconds=0 result=rejected_max_duration
`,
		},
		{
			// The scanned bytes check and the backend scan each read the blocklist.
			name:            "within max_scanned_bytes",
			query:           "/?start=1&end=8200",
			maxScannedBytes: 10_000,
			maxDuration:     168 * time.Hour,
			wantResult:      queryAllowed,
			wantCalls:       2,
			wantLog: `level=info msg="scanned bytes limit" tenant=blerg op=search max_duration=604800 min_duration=0 max_scanned_bytes=10000 requested_seconds=8199 estimated_scanned_bytes=200 estimated_range_seconds=0 result=allowed
`,
		},
		{
			// Without a start the search reads only the live-stores.
			name:            "no start skips the check",
			query:           "/?start=0&end=8200",
			maxScannedBytes: 1,
			maxDuration:     168 * time.Hour,
		},
		{
			// Only the backend scan reads the blocklist.
			name:            "within min_duration skips the check",
			query:           "/?start=4600&end=8200",
			maxScannedBytes: 1,
			maxDuration:     168 * time.Hour,
			minDuration:     time.Hour,
			wantCalls:       1,
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			o := newTestOverrides(t, tc.overrides)
			rdr := &countingMockReader{mockReader: mockReader{metas: metas}}
			var buf bytes.Buffer
			sharder := newAsyncSearchSharder(rdr, o, SearchSharderConfig{
				ConcurrentRequests:    defaultConcurrentRequests,
				TargetBytesPerRequest: defaultTargetBytesPerRequest,
				MostRecentShards:      defaultMostRecentShards,
				MaxSpansPerSpanSet:    100,
				MaxDuration:           tc.maxDuration,
				MinDuration:           tc.minDuration,
				MaxScannedBytes:       tc.maxScannedBytes,
			}, nil, newJobsPerQueryHistogram(), nil, log.NewLogfmtLogger(&buf))

			req := httptest.NewRequest("GET", tc.query, nil)
			// Unblocks the sharder's sender goroutine, since passing cases never read resp.
			ctx, cancel := context.WithCancel(user.InjectOrgID(req.Context(), "blerg"))
			t.Cleanup(cancel)
			req = req.WithContext(ctx)
			countBefore := queriesCount(searchOp, tc.wantResult, "true")
			resp, err := sharder.Wrap(nopNext).RoundTrip(pipeline.NewHTTPRequest(req))
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				testBadRequestFromResponses(t, resp, err, tc.wantErr)
			}

			require.Equal(t, tc.wantCalls, rdr.callCount())
			require.Equal(t, tc.wantLog, buf.String())
			if tc.wantResult != "" {
				require.Equal(t, 1.0, queriesCount(searchOp, tc.wantResult, "true")-countBefore)
			}
		})
	}
}

func TestSearchSharderCheckRangeSpan(t *testing.T) {
	metas := []*backend.BlockMeta{
		{StartTime: time.Unix(3000, 0), EndTime: time.Unix(4000, 0), Size_: 100, BlockID: backend.MustParse("00000000-0000-0000-0000-000000000001")},
		{StartTime: time.Unix(1000, 0), EndTime: time.Unix(2000, 0), Size_: 100, BlockID: backend.MustParse("00000000-0000-0000-0000-000000000002")},
	}
	sharder := newAsyncSearchSharder(&mockReader{metas: metas}, newTestOverrides(t, overrides.ReadOverrides{}), SearchSharderConfig{
		ConcurrentRequests:    defaultConcurrentRequests,
		TargetBytesPerRequest: defaultTargetBytesPerRequest,
		MostRecentShards:      defaultMostRecentShards,
		MaxScannedBytes:       150,
	}, nil, newJobsPerQueryHistogram(), nil, log.NewNopLogger())
	ctx, spans := recordCheckRangeSpans()
	req := httptest.NewRequest("GET", "/?start=1&end=8200", nil).WithContext(user.InjectOrgID(ctx, "blerg"))

	_, err := sharder.Wrap(nopNext).RoundTrip(pipeline.NewHTTPRequest(req))

	require.NoError(t, err)
	require.Equal(t, map[string]string{"blerg": queryRejectedBytes}, spans())
}

func TestSearchRangeLimiterCheckRange(t *testing.T) {
	l := newSearchRangeLimiter(SearchSharderConfig{MaxScannedBytes: 250}, newTestOverrides(t, overrides.ReadOverrides{}), &mockReader{metas: hourlyMetricsBlocks(scannedBytesTestEnd)})

	result, est := l.CheckRange("foo", l.TenantLimits("foo"), scannedBytesTestEnd.Add(-4*time.Hour), scannedBytesTestEnd)

	require.Equal(t, queryRejectedBytes, result)
	require.Equal(t, 2*time.Hour-time.Nanosecond, est.estimatedAllowedRange)
}

func TestSearchSharderScannedBytesLimitCutoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A half second past the boundary, so backendAfter's truncation to whole seconds shows in the allowed range.
		time.Sleep(500 * time.Millisecond)
		now := time.Now()
		// One large block straddles backendAfter at now-30m. The 28m after it reach no backend block.
		reader := &mockReader{metas: []*backend.BlockMeta{{
			StartTime: now.Add(-40 * time.Minute),
			EndTime:   now.Add(-time.Minute),
			Size_:     1000,
			BlockID:   backend.MustParse("00000000-0000-0000-0000-000000000001"),
		}}}
		sharder := newAsyncSearchSharder(reader, newTestOverrides(t, overrides.ReadOverrides{}), SearchSharderConfig{
			ConcurrentRequests:    defaultConcurrentRequests,
			TargetBytesPerRequest: defaultTargetBytesPerRequest,
			MostRecentShards:      defaultMostRecentShards,
			MaxDuration:           168 * time.Hour,
			MaxScannedBytes:       500,
			QueryBackendAfter:     30 * time.Minute,
		}, nil, newJobsPerQueryHistogram(), nil, log.NewNopLogger())
		req := httptest.NewRequest("GET", fmt.Sprintf("/?start=%d&end=%d", now.Add(-time.Hour).Unix(), now.Add(-2*time.Minute).Unix()), nil)
		req = req.WithContext(user.InjectOrgID(req.Context(), "blerg"))
		resp, err := sharder.Wrap(nopNext).RoundTrip(pipeline.NewHTTPRequest(req))
		testBadRequestFromResponses(t, resp, err, "search query time range of 58m0s reads too much data, the allowed range for tenant blerg is 28m0s")
	})
}

func TestBuildBackendRequestsCost(t *testing.T) {
	// the last job of each block covers the rest of the block. the bytes per page differ between the blocks
	metas := []*backend.BlockMeta{
		{Size_: 1000, TotalRecords: 100, BlockID: backend.MustParse("00000000-0000-0000-0000-000000000000")},
		{Size_: 2000, TotalRecords: 100, BlockID: backend.MustParse("00000000-0000-0000-0000-000000000001")},
	}

	req := httptest.NewRequest("GET", "/?k=test&v=test&start=10&end=20", nil)
	searchReq, err := api.ParseSearchRequest(req)
	require.NoError(t, err)

	reqCh := make(chan pipeline.Request)
	iterFn := backendJobsFunc(metas, 900, defaultMostRecentShards, math.MaxUint32)

	go func() {
		buildBackendRequests(t.Context(), "test", pipeline.NewHTTPRequest(req), searchReq, false, 0, iterFn, newTestEstimator(), reqCh, func(error) {})
	}()

	var actual []jobcost.Cost
	for r := range reqCh {
		actual = append(actual, r.Cost())
	}

	require.ElementsMatch(t, []jobcost.Cost{
		{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 900, Estimate: 90},
		{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 100, Estimate: 10},
		{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 900, Estimate: 90},
		{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 900, Estimate: 90},
		{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 200, Estimate: 20},
	}, actual)
}

func TestBuildBackendRequestsArrayFetchCacheKey(t *testing.T) {
	metas := []*backend.BlockMeta{
		{Size_: 1000, TotalRecords: 100, StartTime: time.Unix(15, 0), EndTime: time.Unix(16, 0), BlockID: backend.MustParse("00000000-0000-0000-0000-000000000000")},
	}

	req := httptest.NewRequest("GET", "/?q={}&start=10&end=20", nil)
	searchReq, err := api.ParseSearchRequest(req)
	require.NoError(t, err)

	cacheKeys := func(arrayFetch bool) []string {
		reqCh := make(chan pipeline.Request)
		iterFn := backendJobsFunc(metas, defaultTargetBytesPerRequest, defaultMostRecentShards, math.MaxUint32)
		go buildBackendRequests(t.Context(), "test", pipeline.NewHTTPRequest(req), searchReq, arrayFetch, 0, iterFn, nil, reqCh, func(error) {})

		var keys []string
		for r := range reqCh {
			require.NotEmpty(t, r.CacheKey())
			keys = append(keys, r.CacheKey())
		}
		return keys
	}

	off, on := cacheKeys(false), cacheKeys(true)
	require.Len(t, on, len(off))
	for i := range off {
		require.NotEqual(t, off[i], on[i])
	}
}

func TestBuildIngesterRequestCost(t *testing.T) {
	req := httptest.NewRequest("GET", "/?q={}", nil)
	searchReq, err := api.ParseSearchRequest(req)
	require.NoError(t, err)

	reqCh := make(chan pipeline.Request, 1)
	require.NoError(t, buildIngesterRequest("test", pipeline.NewHTTPRequest(req), searchReq, newTestEstimator(), reqCh))

	require.Equal(t, jobcost.Cost{Kind: jobcost.KindLiveStore, Estimate: 1000}, (<-reqCh).Cost())
}

// shardResponse is the response of a job that echoes the data of its request.
type shardResponse struct {
	resp  *http.Response
	shard any
}

func (r shardResponse) HTTPResponse() *http.Response { return r.resp }
func (r shardResponse) RequestData() any             { return r.shard }
func (r shardResponse) IsMetadata() bool             { return false }
