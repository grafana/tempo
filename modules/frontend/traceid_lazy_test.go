package frontend

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogo/protobuf/proto"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/modules/frontend/combiner"
	"github.com/grafana/tempo/v3/modules/frontend/pipeline"
	"github.com/grafana/tempo/v3/modules/querier"
	"github.com/grafana/tempo/v3/pkg/api"
	"github.com/grafana/tempo/v3/pkg/blockboundary"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

func traceByIDResponseBody(t *testing.T, resp *tempopb.TraceByIDResponse) []byte {
	t.Helper()
	b, err := proto.Marshal(resp)
	require.NoError(t, err)
	return b
}

// planResponse is a response of a job to the planner.
type planResponse struct{ res *http.Response }

func (r planResponse) HTTPResponse() *http.Response { return r.res }
func (r planResponse) RequestData() any             { return nil }
func (r planResponse) IsMetadata() bool             { return false }

func okResponse(body []byte) planResponse {
	return planResponse{&http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body))}}
}

func hitResponse(t *testing.T, spans ...testSpan) planResponse {
	t.Helper()
	return okResponse(traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Trace: testTrace(spans...)}))
}

func missResponse(t *testing.T) planResponse {
	t.Helper()
	return okResponse(traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Metrics: &tempopb.TraceByIDMetrics{InspectedBytes: 10}}))
}

// planBlock is a block that ended age ago, and lasted span.
func planBlock(now time.Time, name string, age, span time.Duration) *backend.BlockMeta {
	return &backend.BlockMeta{
		TenantID:  name, // the name of the block in the test
		StartTime: now.Add(-age - span),
		EndTime:   now.Add(-age),
	}
}

// planRun runs a planner like the scheduler does. It returns the blocks of every wave.
type planRun struct {
	t       *testing.T
	now     time.Time
	planner *lazyTraceIDPlanner
	jobs    map[pipeline.Request][]*backend.BlockMeta
	// hit says whether a request finds the trace
	hit func(blocks []*backend.BlockMeta, live bool) bool
	// spans are the spans of the trace a request finds. By default one root span that starts with
	// the oldest block of the request, or now for the live job.
	spans func(blocks []*backend.BlockMeta, live bool) []testSpan
}

func newPlanRun(t *testing.T, cfg LazySearchConfig, now time.Time, blocks []*backend.BlockMeta, perJob int) *planRun {
	r := &planRun{t: t, now: now, jobs: map[pipeline.Request][]*backend.BlockMeta{}}
	r.planner = newLazyTraceIDPlanner(cfg, now, blocks)
	r.planner.buildLive = func() ([]pipeline.Request, error) {
		req := pipeline.NewHTTPRequest(&http.Request{})
		req.SetResponseData(lazyJob{oldestStart: now})
		return []pipeline.Request{req}, nil
	}
	r.planner.buildBlocks = func(blocks []*backend.BlockMeta) (pipeline.Request, error) {
		req := pipeline.NewHTTPRequest(&http.Request{})
		req.SetResponseData(lazyJobFromBlocks(blocks))
		r.jobs[req] = blocks
		return req, nil
	}
	r.planner.blocksPerJob = func(int) int { return perJob }
	return r
}

// respond gives the planner the response of a request, like the scheduler does.
func (r *planRun) respond(req pipeline.Request, resp planResponse) {
	r.planner.Observe(r.planner.Inspect(req, resp))
}

// next plans a wave and responds to its jobs. It returns the names of the live and block jobs
// of the wave, nil if the search is over.
func (r *planRun) next() (live int, blocks [][]string) {
	reqs, err := r.planner.NextWave()
	require.NoError(r.t, err)

	for _, req := range reqs {
		blks, isBlocks := r.jobs[req]

		var resp planResponse
		if r.hit != nil && r.hit(blks, !isBlocks) {
			spans := []testSpan{{id: 1, start: r.oldestStart(blks, !isBlocks)}}
			if r.spans != nil {
				spans = r.spans(blks, !isBlocks)
			}
			resp = hitResponse(r.t, spans...)
		} else {
			resp = missResponse(r.t)
		}
		r.respond(req, resp)

		if !isBlocks {
			live++
			continue
		}
		names := make([]string, 0, len(blks))
		for _, b := range blks {
			names = append(names, b.TenantID)
		}
		blocks = append(blocks, names)
	}
	return live, blocks
}

func (r *planRun) oldestStart(blocks []*backend.BlockMeta, live bool) time.Time {
	if live {
		return r.now
	}
	return lazyJobFromBlocks(blocks).oldestStart
}

func hitsBlocks(names ...string) func([]*backend.BlockMeta, bool) bool {
	return func(blocks []*backend.BlockMeta, _ bool) bool {
		for _, b := range blocks {
			for _, n := range names {
				if b.TenantID == n {
					return true
				}
			}
		}
		return false
	}
}

func TestLazyTraceIDPlanner(t *testing.T) {
	var (
		now = time.Unix(1_700_000_000, 0)
		cfg = LazySearchConfig{Enabled: true, SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4}
		h   = time.Hour
		// windows: 36h, 144h (6d), 576h (24d), 2304h
		blocks = func() []*backend.BlockMeta {
			return []*backend.BlockMeta{
				planBlock(now, "20h", 20*h, h),
				planBlock(now, "1h", 1*h, h),
				planBlock(now, "40h", 40*h, h),
				planBlock(now, "5h", 5*h, h),
				planBlock(now, "30h", 30*h, h),
				planBlock(now, "100h", 100*h, h),
				planBlock(now, "200h", 200*h, h),
				planBlock(now, "300h", 300*h, h),
				planBlock(now, "700h", 700*h, h),
			}
		}
	)

	type wave struct {
		live   int
		blocks [][]string
	}

	tcs := []struct {
		name   string
		blocks []*backend.BlockMeta
		hit    func([]*backend.BlockMeta, bool) bool
		perJob int
		want   []wave
	}{
		{
			name:   "no blocks",
			blocks: nil,
			perJob: 2,
			want:   []wave{{live: 1}},
		},
		{
			name:   "trace not found searches everything in growing waves",
			blocks: blocks(),
			perJob: 2,
			want: []wave{
				{live: 1, blocks: [][]string{{"1h", "5h"}, {"20h", "30h"}}},
				{blocks: [][]string{{"40h", "100h"}}},
				{blocks: [][]string{{"200h", "300h"}}},
				{blocks: [][]string{{"700h"}}},
			},
		},
		{
			name:   "found in a recent block, nothing older is searched",
			blocks: blocks(),
			hit:    hitsBlocks("5h"),
			perJob: 2,
			// the block of 5h started 6h ago, so the search goes on up to 30h ago. 40h ended before that.
			want: []wave{
				{live: 1, blocks: [][]string{{"1h", "5h"}, {"20h", "30h"}}},
			},
		},
		{
			name:   "the next wave is cut short",
			blocks: blocks(),
			hit:    hitsBlocks("30h"),
			perJob: 2,
			// the block of 30h started 31h ago, so the search goes on up to 55h ago. 40h is in, 100h is out.
			want: []wave{
				{live: 1, blocks: [][]string{{"1h", "5h"}, {"20h", "30h"}}},
				{blocks: [][]string{{"40h"}}},
			},
		},
		{
			name:   "found by the live job, nothing older than the safety window is searched",
			blocks: blocks(),
			hit: func(_ []*backend.BlockMeta, live bool) bool {
				return live
			},
			perJob: 2,
			// wave 0 is sent before the live job answers
			want: []wave{
				{live: 1, blocks: [][]string{{"1h", "5h"}, {"20h", "30h"}}},
			},
		},
		{
			name:   "found in an old block, nothing older than the safety window is searched",
			blocks: blocks(),
			hit:    hitsBlocks("100h"),
			perJob: 2,
			// 100h started 101h ago, so the search goes on up to 77h ago. 200h and 300h ended before that
			want: []wave{
				{live: 1, blocks: [][]string{{"1h", "5h"}, {"20h", "30h"}}},
				{blocks: [][]string{{"40h", "100h"}}},
			},
		},
		{
			name: "hits closer than the safety window to each other extend the search",
			blocks: []*backend.BlockMeta{
				planBlock(now, "140h", 140*h, h),
				planBlock(now, "160h", 160*h, h),
				planBlock(now, "180h", 180*h, h),
				planBlock(now, "300h", 300*h, h),
			},
			hit:    hitsBlocks("140h", "160h"),
			perJob: 2,
			want: []wave{
				{live: 1},
				{blocks: [][]string{{"140h"}}},
				// 140h started 141h ago, the search goes on up to 165h ago
				{blocks: [][]string{{"160h"}}},
				// 160h started 161h ago, the search goes on up to 185h ago
				{blocks: [][]string{{"180h"}}},
			},
		},
		{
			name: "blocks without end or from the future are searched first",
			blocks: []*backend.BlockMeta{
				planBlock(now, "1h", h, h),
				{TenantID: "noend", StartTime: now.Add(-5 * h)},
				{TenantID: "future", StartTime: now.Add(-h), EndTime: now.Add(time.Hour)},
			},
			perJob: 5,
			want:   []wave{{live: 1, blocks: [][]string{{"noend", "future", "1h"}}}},
		},
		{
			name: "a hit in a block without start can be from any time",
			blocks: []*backend.BlockMeta{
				{TenantID: "nostart", EndTime: now.Add(-5 * h)},
				planBlock(now, "100h", 100*h, h),
				planBlock(now, "700h", 700*h, h),
			},
			hit:    hitsBlocks("nostart"),
			perJob: 5,
			want: []wave{
				{live: 1, blocks: [][]string{{"nostart"}}},
				{blocks: [][]string{{"100h"}}},
				{blocks: [][]string{{"700h"}}},
			},
		},
		{
			name: "a hit in a long block extends the search from its start",
			blocks: []*backend.BlockMeta{
				planBlock(now, "50h long", 50*h, 100*h),
				planBlock(now, "170h", 170*h, h),
				planBlock(now, "300h", 300*h, h),
			},
			hit:    hitsBlocks("50h long"),
			perJob: 5,
			// the long block started 150h ago, the search goes on up to 174h ago
			want: []wave{
				{live: 1},
				{blocks: [][]string{{"50h long"}}},
				{blocks: [][]string{{"170h"}}},
			},
		},
		{
			name: "windows without blocks are skipped after the first wave",
			blocks: []*backend.BlockMeta{
				planBlock(now, "700h", 700*h, h),
			},
			perJob: 5,
			want: []wave{
				{live: 1},
				{blocks: [][]string{{"700h"}}},
			},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			run := newPlanRun(t, cfg, now, tc.blocks, tc.perJob)
			run.hit = tc.hit

			var got []wave
			for {
				live, blocks := run.next()
				if live == 0 && len(blocks) == 0 {
					break
				}
				got = append(got, wave{live: live, blocks: blocks})
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestLazyTraceIDPlannerStopsOnUnexpectedStatus(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cfg := LazySearchConfig{Enabled: true, SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4}

	for _, status := range []int{http.StatusInternalServerError, http.StatusTooManyRequests, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			run := newPlanRun(t, cfg, now, []*backend.BlockMeta{planBlock(now, "1h", time.Hour, time.Hour), planBlock(now, "700h", 700*time.Hour, time.Hour)}, 5)

			reqs, err := run.planner.NextWave()
			require.NoError(t, err)
			require.NotEmpty(t, reqs)
			for _, req := range reqs {
				run.respond(req, planResponse{&http.Response{StatusCode: status, Body: http.NoBody}})
			}

			reqs, err = run.planner.NextWave()
			require.NoError(t, err)
			require.Empty(t, reqs)
		})
	}
}

func TestLazyTraceIDPlannerNotFoundResponse(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cfg := LazySearchConfig{Enabled: true, SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4}
	run := newPlanRun(t, cfg, now, []*backend.BlockMeta{planBlock(now, "1h", time.Hour, time.Hour), planBlock(now, "700h", 700*time.Hour, time.Hour)}, 5)

	// 404 is a miss, the body is not read
	reqs, err := run.planner.NextWave()
	require.NoError(t, err)
	for _, req := range reqs {
		run.respond(req, planResponse{&http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}})
	}
	require.False(t, run.planner.hit)

	reqs, err = run.planner.NextWave()
	require.NoError(t, err)
	require.NotEmpty(t, reqs)
}

func TestLazyTraceIDPlannerWindowSize(t *testing.T) {
	p := &lazyTraceIDPlanner{cfg: LazySearchConfig{SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4}}

	require.Equal(t, 36*time.Hour, p.windowSize(0))
	require.Equal(t, 144*time.Hour, p.windowSize(1))
	require.Equal(t, 576*time.Hour, p.windowSize(2))
	// no overflow
	require.Greater(t, p.windowSize(1000), time.Duration(0))
}

func TestLazySearchConfigValidate(t *testing.T) {
	valid := LazySearchConfig{Enabled: true, SafetyWindow: time.Hour, WindowGrowthFactor: 2}

	tcs := []struct {
		name           string
		cfg            func(*LazySearchConfig)
		blocksPerShard uint
		wantErr        string
	}{
		{name: "valid", cfg: func(*LazySearchConfig) {}, blocksPerShard: 30},
		{name: "disabled is not checked", cfg: func(c *LazySearchConfig) { c.Enabled = false; c.SafetyWindow = 0 }, blocksPerShard: 0},
		{name: "no safety window", cfg: func(c *LazySearchConfig) { c.SafetyWindow = 0 }, blocksPerShard: 30, wantErr: "safety_window"},
		{name: "growth factor of one", cfg: func(c *LazySearchConfig) { c.WindowGrowthFactor = 1 }, blocksPerShard: 30, wantErr: "window_growth_factor"},
		{name: "growth factor close to one", cfg: func(c *LazySearchConfig) { c.WindowGrowthFactor = 1.01 }, blocksPerShard: 30, wantErr: "window_growth_factor"},
		{name: "growth factor is not a number", cfg: func(c *LazySearchConfig) { c.WindowGrowthFactor = math.NaN() }, blocksPerShard: 30, wantErr: "window_growth_factor"},
		{name: "growth factor is infinite", cfg: func(c *LazySearchConfig) { c.WindowGrowthFactor = math.Inf(1) }, blocksPerShard: 30, wantErr: "window_growth_factor"},
		{name: "no blocks per shard", cfg: func(*LazySearchConfig) {}, blocksPerShard: 0, wantErr: "blocks_per_shard"},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid
			tc.cfg(&cfg)

			err := cfg.Validate(tc.blocksPerShard)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestFullTraceByIDSearchRequested(t *testing.T) {
	require.False(t, fullTraceByIDSearchRequested(context.Background()))
	require.True(t, fullTraceByIDSearchRequested(withFullTraceByIDSearch(context.Background())))
}

// lazyQuerier plays the queriers of the sharder tests. It finds the trace in the blocks it is told to.
type lazyQuerier struct {
	names map[backend.UUID]string // block names by id
	ends  map[string]time.Time    // end of the blocks by name
	hit   func(block string) bool
	live  bool // the live-stores have the trace
	// external is set if the external backend has the trace
	external bool
	now      time.Time

	mu     sync.Mutex
	blocks []string // searched blocks
	lives  int
}

func (q *lazyQuerier) RoundTrip(req pipeline.Request) (pipeline.Responses[combiner.PipelineResponse], error) {
	parsed, err := api.ParseTraceByIDRequest(req.HTTPRequest())
	if err != nil {
		return nil, err
	}

	found := false
	start := q.now // the trace starts when the block ends

	q.mu.Lock()
	switch parsed.QueryMode {
	case querier.QueryModeBlocks:
		for _, b := range parsed.Blocks.GetBlocks() {
			var id backend.UUID
			if err := id.Unmarshal(b.BlockID); err != nil {
				q.mu.Unlock()
				return nil, err
			}
			name := q.names[id]
			q.blocks = append(q.blocks, name)
			if q.hit(name) {
				found, start = true, q.ends[name]
			}
		}
	case querier.QueryModeExternal:
		found = q.external
	default:
		q.lives++
		found = q.live
	}
	q.mu.Unlock()

	resp := &tempopb.TraceByIDResponse{Metrics: &tempopb.TraceByIDMetrics{InspectedBytes: 1}}
	if found {
		resp.Trace = testTrace(testSpan{id: 1, start: start})
	}
	body, err := proto.Marshal(resp)
	if err != nil {
		return nil, err
	}

	return pipeline.NewHTTPToAsyncResponse(&http.Response{
		StatusCode:    http.StatusOK,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
	}), nil
}

func (q *lazyQuerier) searched() []string {
	q.mu.Lock()
	defer q.mu.Unlock()

	out := slices.Clone(q.blocks)
	slices.Sort(out)
	return out
}

func TestTraceIDSharderLazySearch(t *testing.T) {
	var (
		now = time.Unix(1_700_000_000, 0)
		h   = time.Hour
	)

	names := map[backend.UUID]string{}
	ends := map[string]time.Time{}
	var metas []*backend.BlockMeta
	for _, b := range []struct {
		name string
		age  time.Duration
	}{{"1h", h}, {"5h", 5 * h}, {"30h", 30 * h}, {"40h", 40 * h}, {"100h", 100 * h}, {"700h", 700 * h}} {
		m := planBlock(now, b.name, b.age, h)
		m.BlockID = backend.NewUUID()
		names[m.BlockID] = b.name
		ends[b.name] = m.EndTime
		metas = append(metas, m)
	}
	all := []string{"100h", "1h", "30h", "40h", "5h", "700h"}
	slices.Sort(all)

	tcs := []struct {
		name         string
		cfg          func(*TraceByIDConfig)
		query        string
		ctx          func(context.Context) context.Context
		hit          string
		live         bool
		external     bool
		wantSearched []string
	}{
		{
			name:         "found in a recent block",
			hit:          "5h",
			wantSearched: []string{"1h", "30h", "5h"},
		},
		{
			name:         "found by the live-stores",
			live:         true,
			wantSearched: []string{"1h", "30h", "5h"},
		},
		{
			name:         "not found",
			wantSearched: all,
		},
		{
			name:         "found in an old block",
			hit:          "100h",
			wantSearched: []string{"100h", "1h", "30h", "40h", "5h"},
		},
		{
			name:         "found by the external backend only: it does not count",
			cfg:          func(c *TraceByIDConfig) { c.ExternalEnabled = true },
			external:     true,
			wantSearched: all,
		},
		{
			name:         "found by the external backend and by the live-stores",
			cfg:          func(c *TraceByIDConfig) { c.ExternalEnabled = true },
			external:     true,
			live:         true,
			wantSearched: []string{"1h", "30h", "5h"},
		},
		{
			name:         "mode blocks without a range",
			query:        "?mode=blocks",
			hit:          "5h",
			wantSearched: []string{"1h", "30h", "5h"},
		},
		{
			name:         "disabled",
			cfg:          func(c *TraceByIDConfig) { c.LazySearch.Enabled = false },
			hit:          "5h",
			wantSearched: all,
		},
		{
			name:         "with start",
			query:        "?start=1",
			hit:          "5h",
			wantSearched: all,
		},
		{
			name:         "with end",
			query:        "?end=2000000000",
			hit:          "5h",
			wantSearched: all,
		},
		{
			name:         "with a time range for the live-stores only",
			query:        "?mode=ingesters&start=1&end=2000000000",
			hit:          "5h",
			wantSearched: all,
		},
		{
			name:         "full search requested",
			ctx:          withFullTraceByIDSearch,
			hit:          "5h",
			wantSearched: all,
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &TraceByIDConfig{
				QueryShards:    10,
				BlocksPerShard: 2,
				LazySearch:     LazySearchConfig{Enabled: true, SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4},
			}
			if tc.cfg != nil {
				tc.cfg(cfg)
			}

			q := &lazyQuerier{names: names, ends: ends, now: now, live: tc.live, external: tc.external, hit: func(block string) bool { return block == tc.hit }}
			sharder := asyncTraceSharder{
				next:         q,
				cfg:          cfg,
				reader:       &mockReader{metas: metas},
				jobsPerQuery: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "jobs"}, []string{"op"}),
				lazyMetrics:  newLazyMetrics(prometheus.NewRegistry()),
				now:          func() time.Time { return now },
			}
			sharder.blockBoundaries = blockboundary.CreateBlockBoundaries(1)

			ctx := user.InjectOrgID(context.Background(), "tenant")
			if tc.ctx != nil {
				ctx = tc.ctx(ctx)
			}
			httpReq := httptest.NewRequest("GET", "/api/traces/00000000000000000000000000000001"+tc.query, nil).WithContext(ctx)

			resps, err := sharder.RoundTrip(pipeline.NewHTTPRequest(httpReq))
			require.NoError(t, err)

			traces := 0
			for {
				resp, done, err := resps.Next(ctx)
				require.NoError(t, err)
				if resp != nil {
					// the body is intact after the planner read it
					body, err := io.ReadAll(resp.HTTPResponse().Body)
					require.NoError(t, err)
					decoded := &tempopb.TraceByIDResponse{}
					require.NoError(t, decoded.Unmarshal(body))
					require.Equal(t, uint64(1), decoded.Metrics.InspectedBytes)
					if decoded.Trace != nil {
						traces++
					}
				}
				if done {
					break
				}
			}

			require.Equal(t, tc.wantSearched, q.searched())
			if tc.hit != "" || tc.live {
				require.GreaterOrEqual(t, traces, 1)
			}
			require.GreaterOrEqual(t, q.lives, 1)
		})
	}
}

func TestLazyTraceIDPlannerInspectKeepsBody(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	run := newPlanRun(t, LazySearchConfig{SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4}, now, nil, 5)

	body := traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Trace: testTrace(testSpan{id: 1, start: now}), Metrics: &tempopb.TraceByIDMetrics{InspectedBytes: 7}})
	resp := okResponse(body)
	summary := run.planner.Inspect(pipeline.NewHTTPRequest(&http.Request{}), resp)
	require.True(t, summary.(lazySummary).hit)

	got, err := io.ReadAll(resp.HTTPResponse().Body)
	require.NoError(t, err)
	require.Equal(t, body, got)
}

func TestLazyTraceIDPlannerInspectReadError(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	run := newPlanRun(t, LazySearchConfig{SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4}, now, nil, 5)

	wantErr := errors.New("boom")
	res := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(&failingReader{err: wantErr}), ContentLength: -1}
	resp := planResponse{res}
	summary := run.planner.Inspect(pipeline.NewHTTPRequest(&http.Request{}), resp)
	require.True(t, summary.(lazySummary).stop)

	// the consumer sees the error as well
	_, err := io.ReadAll(resp.HTTPResponse().Body)
	require.ErrorIs(t, err, wantErr)
}

func TestLazyTraceIDPlannerInspectSummary(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	h := time.Hour
	run := newPlanRun(t, LazySearchConfig{SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4}, now, nil, 5)

	blockJob := lazyJob{oldestStart: now.Add(-10 * h)}
	live := lazyJob{oldestStart: now}

	partial := okResponse(traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Trace: testTrace(testSpan{id: 1, start: now}), Status: tempopb.PartialStatus_PARTIAL}))
	garbage := okResponse([]byte{0x0b})
	empty := planResponse{&http.Response{StatusCode: http.StatusOK, Body: http.NoBody}}
	v1TooLarge := planResponse{&http.Response{StatusCode: http.StatusUnprocessableEntity, Body: http.NoBody}}
	v1Miss := planResponse{&http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}}

	tcs := []struct {
		name string
		job  lazyJob
		resp planResponse
		want lazySummary
	}{
		{name: "v2 miss", job: blockJob, resp: missResponse(t), want: lazySummary{}},
		{name: "v1 miss", job: blockJob, resp: v1Miss, want: lazySummary{}},
		{name: "v1 trace too large", job: blockJob, resp: v1TooLarge, want: lazySummary{stop: true}},
		{
			name: "span older than the blocks",
			job:  blockJob,
			resp: hitResponse(t, testSpan{id: 1, start: now.Add(-50 * h)}, testSpan{id: 2, parent: 1, start: now.Add(-40 * h)}),
			want: lazySummary{hit: true, from: now.Add(-50 * h), spanIDs: [][8]byte{[8]byte(spanID(1)), [8]byte(spanID(2))}, parentIDs: [][8]byte{[8]byte(spanID(1))}},
		},
		{
			name: "blocks older than the spans",
			job:  blockJob,
			resp: hitResponse(t, testSpan{id: 1, start: now.Add(-5 * h)}),
			want: lazySummary{hit: true, from: now.Add(-10 * h), spanIDs: [][8]byte{[8]byte(spanID(1))}},
		},
		{
			name: "live job counts the spans only",
			job:  live,
			resp: hitResponse(t, testSpan{id: 1, start: now.Add(-5 * h)}),
			want: lazySummary{hit: true, from: now.Add(-5 * h), spanIDs: [][8]byte{[8]byte(spanID(1))}},
		},
		{
			name: "live job without spans is as recent as it gets",
			job:  live,
			resp: okResponse(traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Trace: &tempopb.Trace{ResourceSpans: []*v1.ResourceSpans{{}}}})),
			want: lazySummary{hit: true, from: now},
		},
		{
			name: "span without start is from 1970",
			job:  blockJob,
			resp: hitResponse(t, testSpan{id: 1, start: time.Unix(0, 0)}),
			want: lazySummary{hit: true, from: time.Unix(0, 0), spanIDs: [][8]byte{[8]byte(spanID(1))}},
		},
		{name: "partial trace", job: blockJob, resp: partial, want: lazySummary{hit: true, unknown: true, from: blockJob.oldestStart}},
		{name: "unreadable", job: blockJob, resp: garbage, want: lazySummary{hit: true, unknown: true, from: blockJob.oldestStart}},
		{name: "no body", job: live, resp: empty, want: lazySummary{hit: true, unknown: true, from: now}},
		{name: "external job never counts", job: lazyJob{external: true}, resp: hitResponse(t, testSpan{id: 1, start: now}), want: lazySummary{}},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			req := pipeline.NewHTTPRequest(&http.Request{})
			req.SetResponseData(tc.job)

			got := run.planner.Inspect(req, tc.resp)
			summary := got.(lazySummary)
			require.True(t, tc.want.from.Equal(summary.from), "from: want %v got %v", tc.want.from, summary.from)
			tc.want.from, summary.from = time.Time{}, time.Time{}
			require.Equal(t, tc.want, summary)
		})
	}
}

func TestLazyTraceIDPlannerSpans(t *testing.T) {
	var (
		now = time.Unix(1_700_000_000, 0)
		cfg = LazySearchConfig{Enabled: true, SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4}
		h   = time.Hour
		// windows: 36h, 144h (6d), 576h (24d), 2304h
		ages = map[string]time.Duration{"5h": 5 * h, "40h": 40 * h, "100h": 100 * h, "200h": 200 * h, "300h": 300 * h, "700h": 700 * h}
	)

	blocks := func() []*backend.BlockMeta {
		var out []*backend.BlockMeta
		for name, age := range ages {
			out = append(out, planBlock(now, name, age, h))
		}
		return out
	}
	// startOf is the start of a block, and so of the spans that are ingested into it
	startOf := func(name string) time.Time { return now.Add(-ages[name] - h) }

	// hits maps block names to the spans that are found in the block
	type hits map[string][]testSpan

	tcs := []struct {
		name string
		hits hits
		want []string // searched blocks of every wave
	}{
		{
			name: "children found with their parent: nothing is missing, the search ends",
			hits: hits{"5h": {{id: 1, start: startOf("5h")}, {id: 2, parent: 1, start: startOf("5h")}}},
			// the block started 6h ago, the search goes on up to 30h ago. 40h ended before that.
			want: []string{"5h"},
		},
		{
			name: "a missing parent keeps the search going until all blocks are searched",
			hits: hits{"5h": {{id: 2, parent: 1, start: startOf("5h")}}},
			want: []string{"5h", "100h 40h", "200h 300h", "700h"},
		},
		{
			name: "a parent found in an older block ends the search",
			hits: hits{
				"5h":   {{id: 2, parent: 1, start: startOf("5h")}},
				"100h": {{id: 1, start: startOf("100h")}},
			},
			// 100h started 101h ago, the search goes on up to 125h ago
			want: []string{"5h", "100h 40h"},
		},
		{
			name: "a parent that has a missing parent itself keeps the search going",
			hits: hits{
				"5h":   {{id: 3, parent: 2, start: startOf("5h")}},
				"100h": {{id: 2, parent: 1, start: startOf("100h")}},
			},
			want: []string{"5h", "100h 40h", "200h 300h", "700h"},
		},
		{
			name: "a long running parent: the search goes back to its start",
			hits: hits{"5h": {{id: 1, start: now.Add(-300 * h)}}},
			// the parent started 300h ago, the search goes on up to 324h ago. 700h ended before that.
			want: []string{"5h", "100h 40h", "200h 300h"},
		},
		{
			name: "a span without start time: the search covers all blocks",
			hits: hits{"5h": {{id: 1, start: time.Unix(0, 0)}}},
			want: []string{"5h", "100h 40h", "200h 300h", "700h"},
		},
		{
			name: "a span from the future doesn't change the search",
			hits: hits{"5h": {{id: 1, start: now.Add(1000 * h)}}},
			want: []string{"5h"},
		},
		{
			name: "a start time that is too late for its children is not covered",
			// the parent claims to start 2h ago, but its child was ingested 100h ago
			hits: hits{
				"5h":   {{id: 1, start: now.Add(-2 * h)}},
				"100h": {{id: 2, parent: 1, start: startOf("100h")}},
			},
			want: []string{"5h"},
		},
		{
			name: "unlinked parts more than the safety window apart are not covered",
			hits: hits{
				"5h":   {{id: 1, start: startOf("5h")}},
				"100h": {{id: 5, start: startOf("100h")}},
			},
			want: []string{"5h"},
		},
		{
			name: "parts that are found in the same wave count together",
			hits: hits{
				"40h":  {{id: 1, start: startOf("40h")}},
				"100h": {{id: 5, start: startOf("100h")}},
			},
			// 100h started 101h ago, the search goes on up to 125h ago
			want: []string{"5h", "100h 40h"},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			run := newPlanRun(t, cfg, now, blocks(), 1)
			run.hit = func(blks []*backend.BlockMeta, _ bool) bool {
				return len(blockSpans(tc.hits, blks)) > 0
			}
			run.spans = func(blks []*backend.BlockMeta, _ bool) []testSpan {
				return blockSpans(tc.hits, blks)
			}

			var got []string
			for {
				live, waves := run.next()
				if live == 0 && len(waves) == 0 {
					break
				}

				var names []string
				for _, w := range waves {
					names = append(names, w...)
				}
				slices.Sort(names)
				got = append(got, strings.Join(names, " "))
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func blockSpans(hits map[string][]testSpan, blocks []*backend.BlockMeta) []testSpan {
	var out []testSpan
	for _, b := range blocks {
		out = append(out, hits[b.TenantID]...)
	}
	return out
}

// Responses come in any order, the result is the same.
func TestLazyTraceIDPlannerResponseOrder(t *testing.T) {
	var (
		now = time.Unix(1_700_000_000, 0)
		cfg = LazySearchConfig{Enabled: true, SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4}
		h   = time.Hour
	)

	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse=%v", reverse), func(t *testing.T) {
			blocks := []*backend.BlockMeta{planBlock(now, "child", 5*h, h), planBlock(now, "parent", 10*h, h), planBlock(now, "old", 100*h, h)}
			run := newPlanRun(t, cfg, now, blocks, 1)

			reqs, err := run.planner.NextWave()
			require.NoError(t, err)
			require.Len(t, reqs, 3) // live, child, parent

			resps := map[string]planResponse{
				"child":  hitResponse(t, testSpan{id: 2, parent: 1, start: now.Add(-6 * h)}),
				"parent": hitResponse(t, testSpan{id: 1, start: now.Add(-11 * h)}),
			}
			if reverse {
				slices.Reverse(reqs)
			}
			for _, req := range reqs {
				resp := missResponse(t)
				if blks, ok := run.jobs[req]; ok {
					if r, ok := resps[blks[0].TenantID]; ok {
						resp = r
					}
				}
				run.respond(req, resp)
			}

			require.False(t, run.planner.hasOrphans())
			next, err := run.planner.NextWave()
			require.NoError(t, err)
			require.Empty(t, next) // old ended before the oldest span less the safety window
		})
	}
}

func TestLazyTraceIDPlannerCapsTrackedSpans(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cfg := LazySearchConfig{Enabled: true, SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4}
	run := newPlanRun(t, cfg, now, []*backend.BlockMeta{planBlock(now, "5h", 5*time.Hour, time.Hour), planBlock(now, "700h", 700*time.Hour, time.Hour)}, 5)

	// the spans and a parent that is not among them add up to more ids than the planner keeps track of
	run.planner.Observe(lazySummary{hit: true, from: now.Add(-6 * time.Hour), spanIDs: ids(0, lazyMaxTrackedSpans), parentIDs: ids(lazyMaxTrackedSpans, 1)})
	require.True(t, run.planner.unknown)
	require.True(t, run.planner.hasOrphans())
	require.Nil(t, run.planner.seen)
	require.Nil(t, run.planner.pending)

	// the trace is searched for in full
	reqs, err := run.planner.NextWave()
	require.NoError(t, err)
	require.NotEmpty(t, reqs)
	reqs, err = run.planner.NextWave()
	require.NoError(t, err)
	require.NotEmpty(t, reqs)
}

func ids(from, n int) [][8]byte {
	out := make([][8]byte, 0, n)
	for i := range n {
		var id [8]byte
		binary.BigEndian.PutUint64(id[:], uint64(from+i+1))
		out = append(out, id)
	}
	return out
}

func TestLazyTraceIDPlannerBuildError(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cfg := LazySearchConfig{Enabled: true, SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4}
	wantErr := errors.New("cannot build")

	t.Run("live", func(t *testing.T) {
		run := newPlanRun(t, cfg, now, nil, 5)
		run.planner.buildLive = func() ([]pipeline.Request, error) { return nil, wantErr }

		_, err := run.planner.NextWave()
		require.ErrorIs(t, err, wantErr)
	})

	t.Run("blocks", func(t *testing.T) {
		run := newPlanRun(t, cfg, now, []*backend.BlockMeta{planBlock(now, "5h", 5*time.Hour, time.Hour)}, 5)
		run.planner.buildBlocks = func([]*backend.BlockMeta) (pipeline.Request, error) { return nil, wantErr }

		_, err := run.planner.NextWave()
		require.ErrorIs(t, err, wantErr)

		// and stays failed
		_, err = run.planner.NextWave()
		require.ErrorIs(t, err, wantErr)
	})
}

func TestLazyTraceIDPlannerEndReason(t *testing.T) {
	var (
		now = time.Unix(1_700_000_000, 0)
		cfg = LazySearchConfig{Enabled: true, SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4}
		h   = time.Hour
	)
	blocks := func() []*backend.BlockMeta {
		return []*backend.BlockMeta{planBlock(now, "5h", 5*h, h), planBlock(now, "100h", 100*h, h), planBlock(now, "700h", 700*h, h)}
	}

	tcs := []struct {
		name  string
		spans func(blocks []*backend.BlockMeta, live bool) []testSpan
		hit   func([]*backend.BlockMeta, bool) bool
		stop  bool // a job returns an unexpected status
		// doneErr ends the query after the first wave
		doneErr error
		want    string
	}{
		{name: "not found", want: lazyEndNotFound},
		{
			name: "stop rule",
			hit:  hitsBlocks("5h"),
			want: lazyEndStopRule,
		},
		{
			name: "orphans",
			hit:  hitsBlocks("5h"),
			spans: func([]*backend.BlockMeta, bool) []testSpan {
				return []testSpan{{id: 2, parent: 1, start: now.Add(-6 * h)}}
			},
			want: lazyEndOrphansUnresolved,
		},
		{
			name:  "trace as old as the retention",
			hit:   hitsBlocks("5h"),
			spans: func([]*backend.BlockMeta, bool) []testSpan { return []testSpan{{id: 1, start: now.Add(-700 * h)}} },
			want:  lazyEndExhausted,
		},
		{name: "error", stop: true, want: lazyEndError},
		{
			name:    "a request failed after a hit",
			hit:     hitsBlocks("5h"),
			doneErr: errors.New("boom"),
			want:    lazyEndError,
		},
		{name: "a request failed before a hit", doneErr: errors.New("boom"), want: lazyEndError},
		{name: "canceled", doneErr: context.Canceled, want: lazyEndCancelled},
		{
			name:    "canceled after a hit",
			hit:     hitsBlocks("5h"),
			doneErr: context.DeadlineExceeded,
			want:    lazyEndCancelled,
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			run := newPlanRun(t, cfg, now, blocks(), 1)
			run.hit, run.spans = tc.hit, tc.spans
			run.planner.metrics = newLazyMetrics(prometheus.NewRegistry())

			if tc.stop {
				reqs, err := run.planner.NextWave()
				require.NoError(t, err)
				run.respond(reqs[0], planResponse{&http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody}})
			}
			for {
				live, waves := run.next()
				if live == 0 && len(waves) == 0 {
					break
				}
				if tc.doneErr != nil {
					break
				}
			}
			run.planner.Done(tc.doneErr)

			require.Equal(t, 1.0, testutil.ToFloat64(run.planner.metrics.ends.WithLabelValues(tc.want)))
			require.Equal(t, 1, testutil.CollectAndCount(run.planner.metrics.ends))
		})
	}
}

// Blocks with an end that is older than the largest window are searched as well.
func TestLazyTraceIDPlannerBlocksOlderThanTheLargestWindow(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cfg := LazySearchConfig{Enabled: true, SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4}
	ancient := time.Date(1500, 1, 1, 0, 0, 0, 0, time.UTC)

	blocks := []*backend.BlockMeta{
		planBlock(now, "700h", 700*time.Hour, time.Hour),
		{TenantID: "ancient", StartTime: ancient.Add(-time.Hour), EndTime: ancient},
	}
	run := newPlanRun(t, cfg, now, blocks, 5)

	done := make(chan [][]string)
	go func() {
		var got [][]string
		for {
			live, waves := run.next()
			if live == 0 && len(waves) == 0 {
				break
			}
			got = append(got, waves...)
		}
		done <- got
	}()

	select {
	case got := <-done:
		require.Equal(t, [][]string{{"700h"}, {"ancient"}}, got)
	case <-time.After(10 * time.Second):
		t.Fatal("the planner does not end")
	}
}

func TestLazyTraceIDPlannerFutureSpanIsClamped(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cfg := LazySearchConfig{Enabled: true, SafetyWindow: 24 * time.Hour, WindowGrowthFactor: 4}
	planner := newLazyTraceIDPlanner(cfg, now, nil)

	// a live job that has a span from the future: nothing is more recent than now, or the search ends at once
	future := uint64(now.Add(100 * 365 * 24 * time.Hour).UnixNano())
	require.True(t, planner.oldestStart(lazyJob{oldestStart: now}, traceScan{spanCount: 1, minStart: future}).Equal(now))
}
