package frontend

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/gogo/protobuf/proto"
	"github.com/grafana/dskit/user"
	"github.com/grafana/tempo/v3/modules/frontend/combiner"
	"github.com/grafana/tempo/v3/modules/frontend/jobcost"
	"github.com/grafana/tempo/v3/modules/frontend/pipeline"
	"github.com/grafana/tempo/v3/pkg/blockboundary"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

// newTestEstimator returns an estimator with its initial factors and a live store cost of 1000.
func newTestEstimator() *jobcost.Estimator {
	return jobcost.NewEstimator(jobcost.Config{LiveStoreCost: 1000})
}

func TestBlockJobCost(t *testing.T) {
	m := &backend.BlockMeta{Size_: 1000, TotalRecords: 100}

	tcs := []struct {
		name      string
		estimator *jobcost.Estimator
		startPage int
		pages     int
		expected  jobcost.Cost
	}{
		{
			name:      "whole block",
			estimator: newTestEstimator(),
			pages:     100,
			expected:  jobcost.Cost{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 1000, Estimate: 100},
		},
		{
			name:      "part of the block",
			estimator: newTestEstimator(),
			startPage: 10,
			pages:     20,
			expected:  jobcost.Cost{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 200, Estimate: 20},
		},
		{
			name:      "last job is cut off at the end of the block",
			estimator: newTestEstimator(),
			startPage: 90,
			pages:     40,
			expected:  jobcost.Cost{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 100, Estimate: 10},
		},
		{
			name:      "no estimator",
			estimator: nil,
			pages:     100,
			expected:  jobcost.Cost{},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, blockJobCost(tc.estimator, "tenant", jobcost.OpSearch, m, tc.startPage, tc.pages))
		})
	}
}

// costedResponse is a job response that carries the cost of its job, like the responses of the pipeline.
type costedResponse struct {
	slosTestResponse
	cost   jobcost.Cost
	tenant string
}

func (r costedResponse) Cost() jobcost.Cost { return r.cost }
func (r costedResponse) Tenant() string     { return r.tenant }

func cacheHitResponse(cost jobcost.Cost) costedResponse {
	return costedResponse{
		slosTestResponse: slosTestResponse{header: http.Header{combiner.TempoCacheHeader: {combiner.TempoCacheHit}}},
		cost:             cost,
	}
}

func TestJobCostOpLabels(t *testing.T) {
	require.Equal(t, traceByIDOp, jobcost.OpTraceByID.String())
	require.Equal(t, searchOp, jobcost.OpSearch.String())
	require.Equal(t, metadataOp, jobcost.OpMetadata.String())
	require.Equal(t, metricsOp, jobcost.OpMetrics.String())
}

func TestJobReporter(t *testing.T) {
	reg := prometheus.NewRegistry()
	estimator := newTestEstimator()
	metrics := newTestJobCostMetrics(estimator, reg)
	reporter := newJobReporter(jobcost.OpSearch, estimator, metrics)

	block := jobcost.Cost{Kind: jobcost.KindBlock, Source: jobcost.SourceShared, Base: 1000, Estimate: 10}
	liveStore := jobcost.Cost{Kind: jobcost.KindLiveStore, Estimate: 20}

	ctx := pipeline.WithQueryShapeCell(context.Background())
	c := combiner.NewSearchMetricsCombiner(reporter.option(ctx, "tenant-a"))
	c.Combine(&tempopb.SearchMetrics{InspectedBytes: 100}, costedResponse{cost: block})                               // 10x the estimate
	c.Combine(&tempopb.SearchMetrics{InspectedBytes: 5}, costedResponse{cost: block})                                 // half the estimate
	c.Combine(&tempopb.SearchMetrics{}, costedResponse{cost: block})                                                  // read nothing
	c.Combine(&tempopb.SearchMetrics{InspectedBytes: 40}, costedResponse{cost: liveStore})                            // twice the estimate
	c.Combine(&tempopb.SearchMetrics{InspectedBytes: 7}, slosTestResponse{})                                          // no cost
	c.Combine(&tempopb.SearchMetrics{InspectedBytes: 1000}, cacheHitResponse(block))                                  // cached
	c.Combine(&tempopb.SearchMetrics{InspectedBytes: 3}, costedResponse{cost: jobcost.Cost{Kind: jobcost.KindBlock}}) // estimate of zero

	// the counter has the bytes of every job, the histogram has every job
	require.InDelta(t, 155, testutil.ToFloat64(metrics.inspected.WithLabelValues("tenant-a", "search")), 0)
	require.Equal(t, uint64(6), histogramOf(t, metrics.jobInspected.WithLabelValues("search")).GetSampleCount())

	// the estimates of the jobs are summed up for the query: 3 block jobs and 1 live store job, cached jobs
	// and jobs without an estimate add nothing
	estimatedBytes, ok := pipeline.EstimatedBytesFromContext(ctx)
	require.True(t, ok)
	require.Equal(t, uint64(3*10+20), estimatedBytes)

	// the ratio is observed for jobs with an estimate greater than zero, including jobs that read nothing.
	// jobs without an estimate and cached jobs are not observed
	require.Equal(t, 2, testutil.CollectAndCount(metrics.ratio))

	blockRatio := histogramOf(t, metrics.ratio.WithLabelValues("search", "block", "shared").(prometheus.Histogram))
	require.Equal(t, uint64(3), blockRatio.GetSampleCount())
	require.InDelta(t, 10+0.5+0, blockRatio.GetSampleSum(), 1e-9)

	liveRatio := histogramOf(t, metrics.ratio.WithLabelValues("search", "live_store", "none").(prometheus.Histogram))
	require.Equal(t, uint64(1), liveRatio.GetSampleCount())
	require.InDelta(t, 2, liveRatio.GetSampleSum(), 1e-9)
}

func TestJobReporterTenantBytes(t *testing.T) {
	block := func(source jobcost.Source, estimate uint64) jobcost.Cost {
		return jobcost.Cost{Kind: jobcost.KindBlock, Source: source, Base: 1000, Estimate: estimate}
	}
	liveStore := jobcost.Cost{Kind: jobcost.KindLiveStore, Estimate: 20}

	type job struct {
		tenant    string
		cost      jobcost.Cost
		inspected uint64
		cached    bool
	}
	type bytes struct{ estimated, inspected float64 }

	tests := []struct {
		name string
		jobs []job
		// the bytes of block jobs per tenant, and the jobs in the ratio histogram per kind and factor
		wantBytes map[string]bytes
		wantRatio map[[2]string]uint64
	}{
		{
			name: "block and live store jobs of one tenant",
			jobs: []job{
				{tenant: "a", cost: block(jobcost.SourceShared, 10), inspected: 100},
				{tenant: "a", cost: block(jobcost.SourceShared, 10), inspected: 5},
				{tenant: "a", cost: liveStore, inspected: 40},
			},
			wantBytes: map[string]bytes{"a": {estimated: 20, inspected: 105}},
			wantRatio: map[[2]string]uint64{{"block", "shared"}: 2, {"live_store", "none"}: 1},
		},
		{
			name: "jobs that read nothing and jobs with an estimate of zero are counted, the latter not in the ratio",
			jobs: []job{
				{tenant: "a", cost: block(jobcost.SourceInitial, 10)},
				{tenant: "a", cost: block(jobcost.SourceInitial, 0), inspected: 3},
			},
			wantBytes: map[string]bytes{"a": {estimated: 10, inspected: 3}},
			wantRatio: map[[2]string]uint64{{"block", "initial"}: 1},
		},
		{
			name: "the jobs of a multi-tenant query count for their own tenant",
			jobs: []job{
				{tenant: "a", cost: block(jobcost.SourceShared, 10), inspected: 1},
				{tenant: "b", cost: block(jobcost.SourceSharedBounded, 30), inspected: 2},
			},
			wantBytes: map[string]bytes{
				"a": {estimated: 10, inspected: 1},
				"b": {estimated: 30, inspected: 2},
			},
			wantRatio: map[[2]string]uint64{{"block", "shared"}: 1, {"block", "shared_bounded"}: 1},
		},
		{
			name: "cached jobs and jobs without a kind are not counted",
			jobs: []job{
				{tenant: "a", cost: block(jobcost.SourceShared, 10), inspected: 100, cached: true},
				{tenant: "a", cost: jobcost.Cost{Estimate: 5}, inspected: 7},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			estimator := newTestEstimator()
			metrics := newTestJobCostMetrics(estimator, reg)
			reporter := newJobReporter(jobcost.OpSearch, estimator, metrics)

			c := combiner.NewSearchMetricsCombiner(reporter.option(context.Background(), "a|b"))
			for _, j := range tc.jobs {
				resp := costedResponse{cost: j.cost, tenant: j.tenant}
				if j.cached {
					resp = cacheHitResponse(j.cost)
					resp.tenant = j.tenant
				}
				c.Combine(&tempopb.SearchMetrics{InspectedBytes: j.inspected}, resp)
			}

			require.Equal(t, len(tc.wantBytes), testutil.CollectAndCount(metrics.estimatedBytes))
			require.Equal(t, len(tc.wantBytes), testutil.CollectAndCount(metrics.inspectedBytes))
			for tenant, want := range tc.wantBytes {
				require.InDelta(t, want.estimated, testutil.ToFloat64(metrics.estimatedBytes.WithLabelValues(tenant, "search")), 0, tenant)
				require.InDelta(t, want.inspected, testutil.ToFloat64(metrics.inspectedBytes.WithLabelValues(tenant, "search")), 0, tenant)
			}

			require.Equal(t, len(tc.wantRatio), testutil.CollectAndCount(metrics.ratio))
			for k, want := range tc.wantRatio {
				ratio := histogramOf(t, metrics.ratio.WithLabelValues("search", k[0], k[1]).(prometheus.Histogram))
				require.Equal(t, want, ratio.GetSampleCount(), "%v", k)
			}
		})
	}
}

func TestJobReporterKinds(t *testing.T) {
	reg := prometheus.NewRegistry()
	estimator := newTestEstimator()
	metrics := newTestJobCostMetrics(estimator, reg)
	reporter := newJobReporter(jobcost.OpMetadata, estimator, metrics)

	// a kind without metrics only observes the job
	reporter.observeJob("tenant", 10, jobcost.Cost{Kind: jobcost.Kind(99), Estimate: 5})
	reporter.observeJob("tenant", 10, jobcost.Cost{Kind: jobcost.KindNone, Estimate: 5})

	require.Equal(t, uint64(2), histogramOf(t, metrics.jobInspected.WithLabelValues("metadata")).GetSampleCount())
	require.Zero(t, testutil.CollectAndCount(metrics.ratio))
	require.Zero(t, testutil.CollectAndCount(metrics.estimatedBytes))
	require.Zero(t, testutil.CollectAndCount(metrics.inspectedBytes))
}

func TestJobReporterCalibratesTheEstimator(t *testing.T) {
	reg := prometheus.NewRegistry()
	cfg := jobcost.DefaultConfig()
	cfg.LiveStoreCost = 20
	estimator := jobcost.NewEstimator(cfg)
	metrics := newTestJobCostMetrics(estimator, reg)
	reporter := newJobReporter(jobcost.OpSearch, estimator, metrics)

	c := combiner.NewSearchMetricsCombiner(reporter.option(context.Background(), "tenant-a"))
	initial := estimator.Factor(jobcost.OpSearch)
	require.InDelta(t, 0.1, initial, 1e-12)
	require.InDelta(t, initial, gaugeValue(t, reg, "tempo_query_frontend_job_cost_shared_factor", "search"), 1e-12)

	// jobs that do not say how much a block job reads do not calibrate the estimator
	for range 2 * 100 {
		c.Combine(&tempopb.SearchMetrics{InspectedBytes: 1_000_000}, costedResponse{cost: estimator.LiveStore()}) // live store jobs
		c.Combine(nil, costedResponse{cost: estimator.Block("tenant", jobcost.OpSearch, 1000)})                   // jobs without metrics
		c.Combine(&tempopb.SearchMetrics{}, cacheHitResponse(estimator.Block("tenant", jobcost.OpSearch, 1000)))  // cached jobs
		c.Combine(&tempopb.SearchMetrics{InspectedBytes: 5}, slosTestResponse{})                                  // jobs without a cost
	}
	require.Equal(t, initial, estimator.Factor(jobcost.OpSearch))

	// block jobs read 5% of the bytes they cover, the factor follows after enough of them
	for range 100 {
		c.Combine(&tempopb.SearchMetrics{InspectedBytes: 50}, costedResponse{cost: estimator.Block("tenant", jobcost.OpSearch, 1000)})
	}
	require.InDelta(t, 0.05, estimator.Factor(jobcost.OpSearch), 1e-9)
	require.InDelta(t, 0.05, gaugeValue(t, reg, "tempo_query_frontend_job_cost_shared_factor", "search"), 1e-9)

	// the other ops are not affected
	require.InDelta(t, 0.1, estimator.Factor(jobcost.OpMetrics), 1e-12)
	require.InDelta(t, 0.1, gaugeValue(t, reg, "tempo_query_frontend_job_cost_shared_factor", "metrics"), 1e-12)
}

func TestJobCostFactorMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	estimator := jobcost.NewEstimator(jobcost.DefaultConfig())
	metrics := newTestJobCostMetrics(estimator, reg)

	opsOf := func(name string) []string {
		families, err := reg.Gather()
		require.NoError(t, err)

		var ops []string
		for _, f := range families {
			if f.GetName() != name {
				continue
			}
			for _, m := range f.GetMetric() {
				for _, l := range m.GetLabel() {
					if l.GetName() == "op" {
						ops = append(ops, l.GetValue())
					}
				}
			}
		}
		return ops
	}

	// the factors of the ops that read a share of the bytes of the blocks and the bytes per block of trace by id
	// have different units and are separate metrics
	require.ElementsMatch(t, []string{"search", "metadata", "metrics"}, opsOf("tempo_query_frontend_job_cost_shared_factor"))
	require.Equal(t, []string{"traces"}, opsOf("tempo_query_frontend_job_cost_shared_bytes_per_block"))

	require.InDelta(t, 128*1024, gaugeValue(t, reg, "tempo_query_frontend_job_cost_shared_bytes_per_block", "traces"), 1e-9)

	// the bytes per block follow the calibration
	reporter := newJobReporter(jobcost.OpTraceByID, estimator, metrics)
	for range 2 * 100 {
		reporter.observeJob("tenant", 3*100*1024, estimator.Block("tenant", jobcost.OpTraceByID, 3))
	}
	require.InDelta(t, 100*1024, gaugeValue(t, reg, "tempo_query_frontend_job_cost_shared_bytes_per_block", "traces"), 1e-6)
	require.InDelta(t, 0.1, gaugeValue(t, reg, "tempo_query_frontend_job_cost_shared_factor", "search"), 1e-12)
}

// newTestJobCostMetrics returns metrics that do not share the inspected bytes with the metrics of the frontend.
func newTestJobCostMetrics(estimator *jobcost.Estimator, reg prometheus.Registerer) *jobCostMetrics {
	metrics := newJobCostMetrics(estimator, reg)
	metrics.inspected = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "inspected_bytes_test"}, []string{metricLabelTenant, metricLabelOp})
	metrics.jobInspected = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "job_inspected_bytes_test"}, []string{metricLabelOp})
	return metrics
}

func histogramOf(t *testing.T, h prometheus.Observer) *dto.Histogram {
	t.Helper()

	var m dto.Metric
	require.NoError(t, h.(prometheus.Metric).Write(&m))
	return m.GetHistogram()
}

func gaugeValue(t *testing.T, reg *prometheus.Registry, name, op string) float64 {
	t.Helper()

	return metricValue(t, reg, name, map[string]string{"op": op}).GetGauge().GetValue()
}

// metricValue returns the metric with the name and exactly the labels from the registry.
func metricValue(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) *dto.Metric {
	t.Helper()

	families, err := reg.Gather()
	require.NoError(t, err)

	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			actual := map[string]string{}
			for _, l := range m.GetLabel() {
				actual[l.GetName()] = l.GetValue()
			}
			if maps.Equal(actual, labels) {
				return m
			}
		}
	}

	require.FailNow(t, "metric not found", "%s%v", name, labels)
	return nil
}

// ratioOf returns the sample count and sum of all series of the ratio histogram that have labels.
func ratioOf(t *testing.T, reg *prometheus.Registry, labels map[string]string) (uint64, float64) {
	t.Helper()

	families, err := reg.Gather()
	require.NoError(t, err)

	var (
		count uint64
		sum   float64
	)
	for _, f := range families {
		if f.GetName() != "tempo_query_frontend_job_cost_inspected_to_estimated_ratio" {
			continue
		}
		for _, m := range f.GetMetric() {
			actual := map[string]string{}
			for _, l := range m.GetLabel() {
				actual[l.GetName()] = l.GetValue()
			}
			matches := true
			for k, v := range labels {
				matches = matches && actual[k] == v
			}
			if matches {
				count += m.GetHistogram().GetSampleCount()
				sum += m.GetHistogram().GetSampleSum()
			}
		}
	}
	return count, sum
}

func TestFrontendTagsReportsJobCosts(t *testing.T) {
	reg := prometheus.NewRegistry()
	rdr := &mockReader{
		metas: []*backend.BlockMeta{{
			StartTime:    time.Unix(15, 0),
			EndTime:      time.Unix(16, 0),
			Size_:        defaultTargetBytesPerRequest,
			TotalRecords: 1,
			BlockID:      backend.MustParse("00000000-0000-0000-0000-000000000123"),
		}},
	}
	f := frontendWithSettingsAndRegisterer(t, &mockRoundTripper{
		responseFn: func() proto.Message {
			return &tempopb.SearchTagsV2Response{Metrics: &tempopb.MetadataMetrics{InspectedBytes: 1}}
		},
	}, rdr, nil, nil, nil, reg)

	req := httptest.NewRequest("GET", "/api/v2/search/tags?start=10&end=20&scope=resource", nil)
	req = req.WithContext(user.InjectOrgID(req.Context(), "tenant"))
	resp := httptest.NewRecorder()
	f.SearchTagsV2Handler.ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code)

	// one block job that covers the whole block and is estimated to read 5% of it, the job reads 1 byte
	count, sum := ratioOf(t, reg, map[string]string{"op": "metadata", "kind": "block"})
	require.Equal(t, uint64(1), count)
	require.InDelta(t, 1.0/(defaultTargetBytesPerRequest/20), sum, 1e-9)

	// the other ops did not report any job
	for _, op := range []string{traceByIDOp, searchOp, metricsOp} {
		count, _ := ratioOf(t, reg, map[string]string{"op": op})
		require.Zero(t, count, op)
	}
}

// The block jobs of a tenant are estimated with its own factor from its 5th query on. The sharder starts each query
// once per tenant, also for each tenant of a multi-tenant query.
func TestFrontendTagsUsesTenantJobCost(t *testing.T) {
	reg := prometheus.NewRegistry()

	// 5 blocks of one job each
	rdr := &mockReader{}
	for i := range 5 {
		rdr.metas = append(rdr.metas, &backend.BlockMeta{
			StartTime:    time.Unix(15, 0),
			EndTime:      time.Unix(16, 0),
			Size_:        defaultTargetBytesPerRequest,
			TotalRecords: 1,
			BlockID:      backend.MustParse(fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1)),
		})
	}
	f := frontendWithSettingsAndRegisterer(t, &mockRoundTripper{
		responseFn: func() proto.Message {
			return &tempopb.SearchTagsV2Response{Metrics: &tempopb.MetadataMetrics{InspectedBytes: 1}}
		},
	}, rdr, nil, nil, nil, reg)

	query := func(orgID string) {
		req := httptest.NewRequest("GET", "/api/v2/search/tags?start=10&end=20&scope=resource", nil)
		req = req.WithContext(user.InjectOrgID(req.Context(), orgID))
		resp := httptest.NewRecorder()
		f.SearchTagsV2Handler.ServeHTTP(resp, req)
		require.Equal(t, http.StatusOK, resp.Code)
	}

	// counter sums the series of name that have all of labels, 0 if there are none
	counter := func(name string, labels map[string]string) float64 {
		families, err := reg.Gather()
		require.NoError(t, err)

		var sum float64
		for _, family := range families {
			if family.GetName() != name {
				continue
			}
			for _, m := range family.GetMetric() {
				matches := true
				for _, l := range m.GetLabel() {
					if v, ok := labels[l.GetName()]; ok && v != l.GetValue() {
						matches = false
					}
				}
				if matches {
					sum += m.GetCounter().GetValue()
				}
			}
		}
		return sum
	}
	jobs := func(factor string) float64 {
		count, _ := ratioOf(t, reg, map[string]string{"op": "metadata", "factor": factor})
		return float64(count)
	}
	estimated := func(tenant string) float64 {
		return counter("tempo_query_frontend_job_cost_estimated_bytes_total", map[string]string{"tenant": tenant, "op": "metadata"})
	}

	// 4 queries of both tenants: each has 20 jobs, but too few queries
	for range 4 {
		query("a|b")
	}
	require.Equal(t, 40.0, jobs("initial"))
	require.Zero(t, jobs("tenant")+jobs("tenant_bounded"))

	// the 5th query of a tenant uses its factor. The jobs read 1 byte each, so the factor is limited to a tenth of
	// the shared factor, which is still the initial one.
	for i, tenant := range []string{"a", "b"} {
		before := estimated(tenant)
		query(tenant)
		require.Equal(t, float64(5*(i+1)), jobs("tenant_bounded"))
		require.InDelta(t, 5*0.005*defaultTargetBytesPerRequest, estimated(tenant)-before, 5)
	}

	// a new tenant gets the shared factor
	query("c")
	require.Equal(t, 45.0, jobs("initial"))
	require.InDelta(t, 5*0.05*defaultTargetBytesPerRequest, estimated("c"), 5)
}

// Each sharder starts a query for the estimator once per query that has blocks to read and reports its jobs.
func TestShardersStartQuery(t *testing.T) {
	const tenant = "test"
	now := time.Now()
	block := &backend.BlockMeta{
		BlockID:           backend.MustParse("00000000-0000-0000-0000-000000000001"),
		Size_:             1000,
		TotalRecords:      100,
		StartTime:         now.Add(-2 * time.Hour),
		EndTime:           now.Add(-time.Hour),
		ReplicationFactor: backend.MetricsGeneratorReplicationFactor, // metrics only read RF1 blocks
	}
	parent := func(ctx context.Context) pipeline.Request {
		r := httptest.NewRequest("GET", "/", nil)
		return pipeline.NewHTTPRequest(r.WithContext(user.InjectOrgID(ctx, tenant)))
	}
	drain := func(reqCh <-chan pipeline.Request) {
		for range reqCh {
		}
	}
	start, end := now.Add(-3*time.Hour), now

	tests := []struct {
		name string
		op   jobcost.Op
		run  func(t *testing.T, ctx context.Context, e *jobcost.Estimator, reader *mockReader)
	}{
		{
			name: "search",
			op:   jobcost.OpSearch,
			run: func(_ *testing.T, ctx context.Context, e *jobcost.Estimator, reader *mockReader) {
				s := &asyncSearchSharder{
					cfg:       SearchSharderConfig{TargetBytesPerRequest: 1000, MostRecentShards: defaultMostRecentShards, QueryBackendAfter: 15 * time.Minute},
					reader:    reader,
					estimator: e,
				}
				reqCh := make(chan pipeline.Request)
				searchReq := &tempopb.SearchRequest{Query: "{}", Start: uint32(start.Unix()), End: uint32(end.Unix())}
				s.backendRequests(ctx, tenant, parent(ctx), searchReq, &combiner.SearchJobResponse{}, reqCh, func(error) {})
				drain(reqCh)
			},
		},
		{
			name: "metadata",
			op:   jobcost.OpMetadata,
			run: func(_ *testing.T, ctx context.Context, e *jobcost.Estimator, reader *mockReader) {
				s := searchTagSharder{
					cfg:       SearchSharderConfig{TargetBytesPerRequest: 1000, QueryBackendAfter: 15 * time.Minute},
					reader:    reader,
					estimator: e,
					logger:    log.NewNopLogger(),
				}
				reqCh := make(chan pipeline.Request)
				s.backendRequests(ctx, tenant, parent(ctx), &fakeReq{startValue: uint32(start.Unix()), endValue: uint32(end.Unix())}, reqCh, func(error) {})
				drain(reqCh)
			},
		},
		{
			name: "metrics",
			op:   jobcost.OpMetrics,
			run: func(_ *testing.T, ctx context.Context, e *jobcost.Estimator, reader *mockReader) {
				s := &queryRangeSharder{
					cfg:       QueryRangeSharderConfig{StreamingShards: defaultMostRecentShards},
					reader:    reader,
					estimator: e,
					logger:    log.NewNopLogger(),
				}
				reqCh := make(chan pipeline.Request)
				req := tempopb.QueryRangeRequest{Query: "{} | rate()", Start: uint64(start.UnixNano()), End: uint64(end.UnixNano()), Step: uint64(time.Minute)}
				s.backendRequests(ctx, tenant, parent(ctx), req, now.Add(-15*time.Minute), 1000, reqCh, &combiner.QueryRangeJobResponse{})
				drain(reqCh)
			},
		},
		{
			name: "trace by id",
			op:   jobcost.OpTraceByID,
			run: func(t *testing.T, ctx context.Context, e *jobcost.Estimator, reader *mockReader) {
				s := &asyncTraceSharder{
					cfg:             &TraceByIDConfig{QueryShards: 3},
					reader:          reader,
					blockBoundaries: blockboundary.CreateBlockBoundaries(2),
					estimator:       e,
				}
				_, err := s.buildShardedRequests(parent(ctx), &tempopb.TraceByIDRequest{})
				require.NoError(t, err)
			},
		},
	}

	for _, tc := range tests {
		for _, variant := range []struct {
			name       string
			blocks     bool
			unreported bool
			tenant     bool
		}{
			{name: "with blocks", blocks: true, tenant: true},
			{name: "without blocks"},
			{name: "with unreported jobs", blocks: true, unreported: true},
		} {
			t.Run(tc.name+" "+variant.name, func(t *testing.T) {
				// two queries short of using the tenant factor
				e := jobcost.NewEstimator(jobcost.DefaultConfig())
				for range 3 {
					e.StartQuery(tenant, tc.op)
				}
				// the jobs read what the shared factor estimates, so the tenant factor is within its limits
				for range 10 {
					e.Observe(tenant, tc.op, jobcost.Cost{Kind: jobcost.KindBlock, Base: 1000}, uint64(1000*e.Factor(tc.op)))
				}

				reader := &mockReader{}
				if variant.blocks {
					reader.metas = []*backend.BlockMeta{block}
				}
				ctx := t.Context()
				if variant.unreported {
					ctx = withUnreportedJobs(ctx)
				}

				// the first query is not enough, so the sharder starts it only once
				tc.run(t, ctx, e, reader)
				require.Equal(t, jobcost.SourceInitial, e.Block(tenant, tc.op, 1000).Source)

				tc.run(t, ctx, e, reader)
				want := jobcost.SourceInitial
				if variant.tenant {
					want = jobcost.SourceTenant
				}
				require.Equal(t, want, e.Block(tenant, tc.op, 1000).Source)
			})
		}
	}
}
