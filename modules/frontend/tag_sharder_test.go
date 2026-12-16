package frontend

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"testing"
	"time"

	//nolint:all deprecated

	"github.com/go-kit/log"
	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/modules/frontend/combiner"
	"github.com/grafana/tempo/v3/modules/frontend/jobcost"
	"github.com/grafana/tempo/v3/modules/frontend/pipeline"
	"github.com/grafana/tempo/v3/modules/overrides"
	"github.com/grafana/tempo/v3/pkg/api"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

// TestTagValueSearchRequestHashIncludesLimits ensures the frontend cache hash
// distinguishes requests that differ only by MaxTagValues / StaleValueThreshold.
// Without this, propagating those params (tempo-squad#1355) would let a request
// with a small limit serve its truncated cached response to a request with a
// larger limit.
func TestTagValueSearchRequestHashIncludesLimits(t *testing.T) {
	newReq := func(mut func(*tempopb.SearchTagValuesRequest)) *tagValueSearchRequest {
		r := tempopb.SearchTagValuesRequest{TagName: "span.foo", Query: "{ span.bar = `baz` }"}
		mut(&r)
		return &tagValueSearchRequest{request: r}
	}

	base := newReq(func(*tempopb.SearchTagValuesRequest) {})
	withLimit := newReq(func(r *tempopb.SearchTagValuesRequest) { r.MaxTagValues = 100 })
	withStale := newReq(func(r *tempopb.SearchTagValuesRequest) { r.StaleValueThreshold = 50 })

	require.NotEqual(t, base.hash(), withLimit.hash(), "hash must vary with MaxTagValues")
	require.NotEqual(t, base.hash(), withStale.hash(), "hash must vary with StaleValueThreshold")
}

func TestTagsSearchRequestHashIncludesQuery(t *testing.T) {
	newReq := func(q string) *tagsSearchRequest {
		return &tagsSearchRequest{request: tempopb.SearchTagsRequest{Scope: "span", Query: q}}
	}

	require.NotEqual(t, newReq("{ span.foo = `a` }").hash(), newReq("{ span.foo = `b` }").hash(), "hash must vary with Query")
	require.Equal(t, newReq("{ span.foo = `a` }").hash(), newReq("{span.foo=`a`}").hash(), "equivalent queries must share a hash")
}

type fakeReq struct {
	startValue uint32
	endValue   uint32
}

func (r *fakeReq) start() uint32 {
	return r.startValue
}

func (r *fakeReq) end() uint32 {
	return r.endValue
}

func (r *fakeReq) newWithRange(start, end uint32) tagSearchReq {
	return &fakeReq{
		startValue: start,
		endValue:   end,
	}
}

func (r *fakeReq) hash() uint64 {
	return 0
}

func (r *fakeReq) keyPrefix() string {
	return ""
}

func (r *fakeReq) buildSearchTagRequest(subR *http.Request) (*http.Request, error) {
	newReq := subR.Clone(subR.Context())
	q := subR.URL.Query()
	q.Set("start", strconv.FormatUint(uint64(r.startValue), 10))
	q.Set("end", strconv.FormatUint(uint64(r.endValue), 10))
	newReq.URL.RawQuery = q.Encode()

	return newReq, nil
}

func (r *fakeReq) buildTagSearchBlockRequest(subR *http.Request, blockID string,
	startPage int, pages int, _ *backend.BlockMeta, _ string,
) (*http.Request, error) {
	newReq := subR.Clone(subR.Context())
	q := subR.URL.Query()
	q.Set("size", "209715200")
	q.Set("blockID", blockID)
	q.Set("startPage", strconv.FormatUint(uint64(startPage), 10))
	q.Set("pagesToSearch", strconv.FormatUint(uint64(pages), 10))
	q.Set("encoding", "gzip")
	q.Set("indexPageSize", strconv.FormatUint(0, 10))
	q.Set("totalRecords", strconv.FormatUint(2, 10))
	q.Set("version", "wdwad")
	q.Set("footerSize", strconv.FormatUint(0, 10))

	newReq.URL.RawQuery = q.Encode()

	return newReq, nil
}

func TestTagsBackendRequestsDoNotHitBackendIfStartIsAfterQueryBackendAfter(t *testing.T) {
	bm := backend.NewBlockMeta("test", uuid.New(), "wdwad")
	startTime := time.Now().Add(-1 * time.Minute).Unix()
	endTime := time.Now().Unix()
	s := &searchTagSharder{
		cfg: SearchSharderConfig{
			QueryBackendAfter: 2 * time.Minute,
		},
		reader: &mockReader{metas: []*backend.BlockMeta{bm}},
	}

	r := httptest.NewRequest("GET", fmt.Sprintf("/?start=%d&end=%d", startTime, endTime), nil)
	stopCh := make(chan struct{})
	defer close(stopCh)
	reqCh := make(chan pipeline.Request)
	req := fakeReq{
		startValue: uint32(startTime),
		endValue:   uint32(endTime),
	}
	s.backendRequests(context.TODO(), "test", pipeline.NewHTTPRequest(r), &req, reqCh, func(_ error) {})

	assert.Empty(t, reqCh)
}

func TestTagsBackendRequests(t *testing.T) {
	bm := backend.NewBlockMeta("test", uuid.New(), "wdwad")
	bm.StartTime = time.Unix(100, 0)
	bm.EndTime = time.Unix(200, 0)
	bm.Size_ = defaultTargetBytesPerRequest * 2
	bm.TotalRecords = 2

	s := &searchTagSharder{
		cfg:    SearchSharderConfig{},
		reader: &mockReader{metas: []*backend.BlockMeta{bm}},
	}

	type params struct {
		start int
		end   int
	}

	tests := []struct {
		name             string
		params           *params
		expectedReqsURIs []string
		expectedError    error
	}{
		{
			name: "start and end same as block",
			params: &params{
				100, 200,
			},
			expectedReqsURIs: []string{
				"/querier?blockID=" + bm.BlockID.String() + "&encoding=gzip&end=200&footerSize=0&indexPageSize=0&pagesToSearch=1&size=209715200&start=100&startPage=0&totalRecords=2&version=wdwad",
				"/querier?blockID=" + bm.BlockID.String() + "&encoding=gzip&end=200&footerSize=0&indexPageSize=0&pagesToSearch=1&size=209715200&start=100&startPage=1&totalRecords=2&version=wdwad",
			},
			expectedError: nil,
		},
		{
			name: "start and end in block",
			params: &params{
				110, 150,
			},
			expectedReqsURIs: []string{
				"/querier?blockID=" + bm.BlockID.String() + "&encoding=gzip&end=150&footerSize=0&indexPageSize=0&pagesToSearch=1&size=209715200&start=110&startPage=0&totalRecords=2&version=wdwad",
				"/querier?blockID=" + bm.BlockID.String() + "&encoding=gzip&end=150&footerSize=0&indexPageSize=0&pagesToSearch=1&size=209715200&start=110&startPage=1&totalRecords=2&version=wdwad",
			},
			expectedError: nil,
		},
		{
			name: "start and end out of block",
			params: &params{
				10, 20,
			},
			expectedReqsURIs: make([]string, 0),
			expectedError:    nil,
		},
		{
			name:             "no params",
			expectedReqsURIs: make([]string, 0),
			expectedError:    nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			request := "/?"
			if tc.params != nil {
				request = fmt.Sprintf("/?start=%d&end=%d", tc.params.start, tc.params.end)
			}
			r := httptest.NewRequest("GET", request, nil)

			stopCh := make(chan struct{})
			defer close(stopCh)
			reqCh := make(chan pipeline.Request)
			req := fakeReq{}
			if tc.params != nil {
				req.startValue = uint32(tc.params.start)
				req.endValue = uint32(tc.params.end)

			}
			s.backendRequests(context.TODO(), "test", pipeline.NewHTTPRequest(r), &req, reqCh, func(err error) {
				require.Equal(t, tc.expectedError, err)
			})

			actualReqURIs := []string{}
			for r := range reqCh {
				actualReqURIs = append(actualReqURIs, r.HTTPRequest().RequestURI)
			}
			require.Equal(t, tc.expectedReqsURIs, actualReqURIs)
		})
	}
}

func TestTagsBackendRequestsUseBlockMetadata(t *testing.T) {
	meta := backend.NewBlockMeta("test", uuid.MustParse("00000000-0000-0000-0000-000000000001"), "vParquet4")
	meta.StartTime = time.Unix(100, 0)
	meta.EndTime = time.Unix(200, 0)
	meta.Size_ = 1024
	meta.TotalRecords = 2
	meta.IndexPageSize = 64
	meta.FooterSize = 32

	for _, tc := range []struct {
		name  string
		path  string
		parse parseRequestFunction
	}{
		{"tags", "/api/v2/search/tags?scope=resource", parseTagsRequest},
		{"tag values", "/api/v2/search/tag/span.foo/values?limit=7&maxStaleValues=3", parseTagValuesRequestV2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := httptest.NewRequest(http.MethodGet, tc.path, nil)
			parent = mux.SetURLVars(parent, map[string]string{api.MuxVarTagName: "span.foo"})
			query := parent.URL.Query()
			query.Set("q", `{ resource.service.name = "api" }`)
			query.Set("start", "110")
			query.Set("end", "190")
			expected := query.Encode()

			for key, value := range map[string]string{
				"blockID":       "00000000-0000-0000-0000-000000000002",
				"size":          "2048",
				"startPage":     "9",
				"pagesToSearch": "10",
				"encoding":      "gzip",
				"indexPageSize": "128",
				"totalRecords":  "20",
				"version":       "vParquet3",
				"footerSize":    "96",
				"dc":            `[{"scope":"resource","name":"other","type":"string"}]`,
			} {
				query.Add(key, value)
			}
			query.Add("footerSize", "128")
			parent.URL.RawQuery = query.Encode()
			originalQuery := parent.URL.RawQuery
			searchReq, err := tc.parse(parent)
			require.NoError(t, err)

			sharder := searchTagSharder{
				cfg:    SearchSharderConfig{TargetBytesPerRequest: 512},
				reader: &mockReader{metas: []*backend.BlockMeta{meta}},
			}
			requests := make(chan pipeline.Request)
			requestErrors := make(chan error, 1)
			jobs := sharder.backendRequests(context.Background(), "test", pipeline.NewHTTPRequest(parent), searchReq, requests, func(err error) {
				requestErrors <- err
			})
			require.Equal(t, 2, jobs)

			page := 0
			for request := range requests {
				forwarded := httptest.NewRequest(http.MethodGet, request.HTTPRequest().RequestURI, nil)
				got := forwarded.URL.Query()
				want, err := url.ParseQuery(expected)
				require.NoError(t, err)
				want.Set("blockID", meta.BlockID.String())
				want.Set("size", "1024")
				want.Set("startPage", strconv.Itoa(page))
				want.Set("pagesToSearch", "1")
				want.Set("encoding", "none")
				want.Set("indexPageSize", "64")
				want.Set("totalRecords", "2")
				want.Set("version", "vParquet4")
				want.Set("footerSize", "32")
				assert.Equal(t, want, got)
				page++
			}
			require.Empty(t, requestErrors)
			require.Equal(t, jobs, page)
			require.Equal(t, originalQuery, parent.URL.RawQuery)
		})
	}
}

func TestTagsIngesterRequest(t *testing.T) {
	now := int(time.Now().Unix())
	tenMinutesAgo := int(time.Now().Add(-10 * time.Minute).Unix())
	fifteenMinutesAgo := int(time.Now().Add(-15 * time.Minute).Unix())
	twentyMinutesAgo := int(time.Now().Add(-20 * time.Minute).Unix())

	urlStartReq := "/?start="
	startPart := "&start="

	tests := []struct {
		request           string
		queryBackendAfter time.Duration
		expectedURI       string
		expectedError     error
		start             int
		end               int
	}{
		// start/end is outside queryBackendAfter
		{
			request:           "/?start=10&end=20",
			queryBackendAfter: 10 * time.Minute,
			expectedURI:       "",
			start:             10,
			end:               20,
		},
		// start/end is inside queryBackendAfter
		{
			request:           urlStartReq + strconv.Itoa(tenMinutesAgo) + "&end=" + strconv.Itoa(now),
			queryBackendAfter: 30 * time.Minute,
			expectedURI:       "/querier?end=" + strconv.Itoa(now) + startPart + strconv.Itoa(tenMinutesAgo),
			start:             tenMinutesAgo,
			end:               now,
		},
		// queryBackendAfter = 0 results in no ingester query
		{
			request: urlStartReq + strconv.Itoa(tenMinutesAgo) + "&end=" + strconv.Itoa(now),
			start:   tenMinutesAgo,
			end:     now,
		},
		// start/end = 20 - 10 mins ago - break across query backend after
		//  ingester start/End = 15 - 10 mins ago
		{
			request:           urlStartReq + strconv.Itoa(twentyMinutesAgo) + "&end=" + strconv.Itoa(tenMinutesAgo),
			queryBackendAfter: 15 * time.Minute,
			expectedURI:       "/querier?end=" + strconv.Itoa(tenMinutesAgo) + startPart + strconv.Itoa(fifteenMinutesAgo),
			start:             twentyMinutesAgo,
			end:               tenMinutesAgo,
		},
		// start/end = 10 - now mins ago - break across query backend after
		//  ingester start/End = 10 - now mins ago
		//  backend start/End = 15 - 10 mins ago
		{
			request:           urlStartReq + strconv.Itoa(tenMinutesAgo) + "&end=" + strconv.Itoa(now),
			queryBackendAfter: 15 * time.Minute,
			expectedURI:       "/querier?end=" + strconv.Itoa(now) + startPart + strconv.Itoa(tenMinutesAgo),
			start:             tenMinutesAgo,
			end:               now,
		},
		// start/end = 20 - now mins ago - break across query backend after
		//  ingester start/End = 15 - now mins ago
		//  backend start/End = 20 - 5 mins ago
		{
			request:           urlStartReq + strconv.Itoa(twentyMinutesAgo) + "&end=" + strconv.Itoa(now),
			queryBackendAfter: 15 * time.Minute,
			expectedURI:       "/querier?end=" + strconv.Itoa(now) + startPart + strconv.Itoa(fifteenMinutesAgo),
			start:             twentyMinutesAgo,
			end:               now,
		},
		{
			request:           "/?",
			queryBackendAfter: 15 * time.Minute,
			expectedURI:       "/querier?end=0&start=0",
		},
	}

	for _, tc := range tests {
		s := &searchTagSharder{
			cfg: SearchSharderConfig{
				QueryBackendAfter: tc.queryBackendAfter,
			},
		}

		req := httptest.NewRequest("GET", tc.request, nil)
		pipelineReq := pipeline.NewHTTPRequest(req)

		searchReq := fakeReq{
			startValue: uint32(tc.start),
			endValue:   uint32(tc.end),
		}

		copyReq := searchReq
		actualReq, err := s.ingesterRequest("test", pipelineReq, &searchReq)
		if tc.expectedError != nil {
			assert.Equal(t, tc.expectedError, err)
			continue
		}
		assert.NoError(t, err)
		if tc.expectedURI == "" {
			assert.Nil(t, actualReq)
		} else {
			assert.Equal(t, tc.expectedURI, actualReq.HTTPRequest().RequestURI)
		}

		// it may seem odd to test that the searchReq is not modified, but this is to prevent an issue that
		// occurs if the ingesterRequest method is changed to take a searchReq pointer
		require.True(t, reflect.DeepEqual(copyReq, searchReq))
	}
}

func TestTagsSearchSharderRoundTripBadRequest(t *testing.T) {
	next := pipeline.AsyncRoundTripperFunc[combiner.PipelineResponse](func(_ pipeline.Request) (pipeline.Responses[combiner.PipelineResponse], error) {
		return nil, nil
	})

	o, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.NewRegistry())
	require.NoError(t, err)

	sharder := newAsyncTagSharder(&mockReader{}, o, SearchSharderConfig{
		ConcurrentRequests:    defaultConcurrentRequests,
		TargetBytesPerRequest: defaultTargetBytesPerRequest,
		MostRecentShards:      defaultMostRecentShards,
		MaxDuration:           5 * time.Minute,
	}, parseTagsRequest, nil, nil, log.NewNopLogger())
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

	// bad request
	req = httptest.NewRequest("GET", "/?start=asdf&end=1500", nil)
	req = req.WithContext(user.InjectOrgID(req.Context(), "blerg"))
	resp, err = testRT.RoundTrip(pipeline.NewHTTPRequest(req))
	testBadRequestFromResponses(t, resp, err, "invalid start: strconv.ParseInt: parsing \"asdf\": invalid syntax")

	// test max duration error with overrides
	o, err = overrides.NewOverrides(overrides.Config{
		Defaults: overrides.Overrides{
			Read: overrides.ReadOverrides{
				MaxSearchDuration: model.Duration(time.Minute),
			},
		},
	}, nil, prometheus.NewRegistry())
	require.NoError(t, err)

	sharder = newAsyncTagSharder(&mockReader{}, o, SearchSharderConfig{
		ConcurrentRequests:    defaultConcurrentRequests,
		TargetBytesPerRequest: defaultTargetBytesPerRequest,
		MostRecentShards:      defaultMostRecentShards,
		MaxDuration:           5 * time.Minute,
	}, parseTagsRequest, nil, nil, log.NewNopLogger())
	testRT = sharder.Wrap(next)

	req = httptest.NewRequest("GET", "/?start=1000&end=1500", nil)
	req = req.WithContext(user.InjectOrgID(req.Context(), "blerg"))
	resp, err = testRT.RoundTrip(pipeline.NewHTTPRequest(req))
	testBadRequestFromResponses(t, resp, err, "range specified by start and end exceeds 1m0s. received start=1000 end=1500")
}

func TestTagsBackendRequestsForwardDedicatedColumns(t *testing.T) {
	bm := backend.NewBlockMeta("test", uuid.New(), "vParquet5")
	bm.StartTime = time.Unix(100, 0)
	bm.EndTime = time.Unix(200, 0)
	bm.Size_ = 1000
	bm.TotalRecords = 1
	bm.DedicatedColumns = backend.DefaultDedicatedColumns()

	expected, err := bm.DedicatedColumns.ToTempopb()
	require.NoError(t, err)

	s := &searchTagSharder{
		cfg:    SearchSharderConfig{},
		reader: &mockReader{metas: []*backend.BlockMeta{bm}},
	}

	tests := []struct {
		name    string
		url     string
		tagName string
		parse   parseRequestFunction
		// parseBlock is what the querier runs on the request it receives.
		parseBlock func(*http.Request) ([]*tempopb.DedicatedColumn, error)
	}{
		{
			name:  "tags v2",
			url:   "/?start=100&end=200&scope=span",
			parse: parseTagsRequest,
			parseBlock: func(r *http.Request) ([]*tempopb.DedicatedColumn, error) {
				req, err := api.ParseSearchTagsBlockRequest(r)
				if err != nil {
					return nil, err
				}
				return req.DedicatedColumns, nil
			},
		},
		{
			name:    "tag values v2",
			url:     "/?start=100&end=200",
			tagName: "span.http.request.method",
			parse:   parseTagValuesRequestV2,
			parseBlock: func(r *http.Request) ([]*tempopb.DedicatedColumn, error) {
				req, err := api.ParseSearchTagValuesBlockRequestV2(mux.SetURLVars(r, map[string]string{api.MuxVarTagName: "span.http.request.method"}))
				if err != nil {
					return nil, err
				}
				return req.DedicatedColumns, nil
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", tc.url, nil)
			if tc.tagName != "" {
				r = mux.SetURLVars(r, map[string]string{api.MuxVarTagName: tc.tagName})
			}
			searchReq, err := tc.parse(r)
			require.NoError(t, err)

			reqCh := make(chan pipeline.Request)
			s.backendRequests(context.TODO(), "test", pipeline.NewHTTPRequest(r), searchReq, reqCh, func(err error) {
				require.NoError(t, err)
			})

			var n int
			for pr := range reqCh {
				n++
				dc, err := tc.parseBlock(pr.HTTPRequest())
				require.NoError(t, err)
				require.Equal(t, expected, dc, "uri: %s", pr.HTTPRequest().RequestURI)
			}
			require.Positive(t, n)
		})
	}
}

func TestTagsRequestsCost(t *testing.T) {
	s := &searchTagSharder{
		cfg:       SearchSharderConfig{QueryBackendAfter: time.Minute},
		estimator: newTestEstimator(),
	}

	t.Run("backend", func(t *testing.T) {
		metas := []*backend.BlockMeta{
			{Size_: 1000, TotalRecords: 100, BlockID: backend.MustParse("00000000-0000-0000-0000-000000000000")},
		}

		reqCh := make(chan pipeline.Request, 10)
		r := httptest.NewRequest("GET", "/", nil)
		s.buildBackendRequests(t.Context(), "test", pipeline.NewHTTPRequest(r), metas, 900, reqCh, func(error) {}, &fakeReq{})

		var actual []jobcost.Cost
		for req := range reqCh {
			actual = append(actual, req.Cost())
		}

		require.Equal(t, []jobcost.Cost{
			{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 900, Estimate: 45},
			{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 100, Estimate: 5},
		}, actual)
	})

	t.Run("ingester", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/", nil)
		req, err := s.ingesterRequest("test", pipeline.NewHTTPRequest(r), &fakeReq{})
		require.NoError(t, err)

		require.Equal(t, jobcost.Cost{Kind: jobcost.KindLiveStore, Estimate: 1000}, req.Cost())
	})
}
