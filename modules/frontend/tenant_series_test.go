package frontend

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/gogo/status"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	"github.com/grafana/tempo/v3/modules/frontend/combiner"
	"github.com/grafana/tempo/v3/modules/frontend/jobcost"
	"github.com/grafana/tempo/v3/pkg/tempopb"
)

func TestTenantSeriesDeletesIdleTenants(t *testing.T) {
	tcs := []struct {
		name    string
		idleFor time.Duration
		deleted bool
	}{
		{name: "seen within the idle timeout", idleFor: tenantSeriesIdleTimeout},
		{name: "idle longer than the idle timeout", idleFor: tenantSeriesIdleTimeout + time.Nanosecond, deleted: true},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1_000_000, 0)
			tenantOp := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "tenant_op"}, []string{metricLabelTenant, metricLabelOp})
			opTenant := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "op_tenant"}, []string{metricLabelOp, metricLabelTenant})
			s := newTenantSeries(func() time.Time { return now }, tenantOp)
			s.register(opTenant)

			write := func(tenant string) {
				s.seen(tenant)
				tenantOp.WithLabelValues(tenant, "search").Inc()
				tenantOp.WithLabelValues(tenant, "traces").Inc()
				opTenant.WithLabelValues("search", tenant).Inc()
			}
			// a multi-tenant query writes its own label value, the jobs of its tenants write theirs
			write("a")
			write("a|b")

			// writing b runs the cleanup, the label value "a|b" is not a series of b
			now = now.Add(tc.idleFor)
			write("b")

			for _, tenant := range []string{"a", "a|b"} {
				want := 3
				if tc.deleted {
					want = 0
				}
				require.Equal(t, want, seriesOfTenant(t, tenant, tenantOp, opTenant), tenant)
			}
			require.Equal(t, 3, seriesOfTenant(t, "b", tenantOp, opTenant))
		})
	}
}

func TestTenantSeriesCleansUpOncePerInterval(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	now := start
	vec := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test"}, []string{metricLabelTenant})
	s := newTenantSeries(func() time.Time { return now }, vec)

	s.seen("a")
	vec.WithLabelValues("a").Inc()

	steps := []struct {
		at   time.Duration
		kept bool
	}{
		{at: tenantSeriesIdleTimeout - 30*time.Second, kept: true}, // cleans up, a isn't idle yet
		{at: tenantSeriesIdleTimeout + time.Second, kept: true},    // a is idle, but the last cleanup was 31s ago
		{at: tenantSeriesIdleTimeout + 30*time.Second, kept: false},
	}
	for _, step := range steps {
		now = start.Add(step.at)
		s.seen("other")
		require.Equal(t, step.kept, seriesOfTenant(t, "a", vec) == 1, "after %v", step.at)
	}

	// a tenant that is seen again is tracked again
	seenAgain := now
	s.seen("a")
	vec.WithLabelValues("a").Inc()
	for _, step := range []struct {
		at   time.Duration
		kept bool
	}{
		{at: tenantSeriesIdleTimeout, kept: true},
		{at: tenantSeriesIdleTimeout + time.Minute, kept: false},
	} {
		now = seenAgain.Add(step.at)
		s.seen("other")
		require.Equal(t, step.kept, seriesOfTenant(t, "a", vec) == 1, "%v after it was seen again", step.at)
	}
}

func TestTenantSeriesConcurrentSeenAndCleanup(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	var clock atomic.Int64
	vec := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test"}, []string{metricLabelTenant})
	s := newTenantSeries(func() time.Time { return time.Unix(0, clock.Load()) }, vec)

	// idle tenants become idle 100 minutes into the run, while the active tenants are seen
	clock.Store(start.Add(100*time.Minute - tenantSeriesIdleTimeout).UnixNano())
	for i := range 10 {
		tenant := fmt.Sprintf("idle-%d", i)
		s.seen(tenant)
		vec.WithLabelValues(tenant).Inc()
	}
	clock.Store(start.UnixNano())

	// the active tenants advance the clock by 4 x 80 minutes in total, less than the idle timeout, so none of
	// them can become idle and every write must keep its series
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			tenant := fmt.Sprintf("active-%d", i)
			for range 80 {
				clock.Add(int64(time.Minute))
				s.seen(tenant)
				vec.WithLabelValues(tenant).Inc()
				assert.Equal(t, 1, seriesOfTenant(t, tenant, vec), tenant)
			}
		})
	}
	wg.Wait()

	for i := range 10 {
		require.Zero(t, seriesOfTenant(t, fmt.Sprintf("idle-%d", i), vec))
	}
	for i := range 4 {
		require.Equal(t, 1, seriesOfTenant(t, fmt.Sprintf("active-%d", i), vec))
	}
}

// TestTenantSeriesWriteSites checks that every write to a per-tenant metric of the query-frontend marks the tenant
// as seen and that the metric is registered, so its series are deleted when the tenant is idle.
func TestTenantSeriesWriteSites(t *testing.T) {
	ok := &http.Response{StatusCode: http.StatusOK}
	block := jobcost.Cost{Kind: jobcost.KindBlock, Base: 1000, Estimate: 10}

	tcs := []struct {
		name string
		// write writes series for tenant and returns the collectors that have series of each tenant label value
		write func(t *testing.T, tenant string) map[string][]prometheus.Collector
	}{
		{
			name: "slo hook",
			write: func(_ *testing.T, tenant string) map[string][]prometheus.Collector {
				searchSLOPostHook(SLOConfig{ThroughputBytesSLO: 1})(ok, tenant, 100, time.Second, nil)
				return map[string][]prometheus.Collector{tenant: {queriesPerTenant, sloQueriesPerTenant, queryThroughput}}
			},
		},
		{
			name: "slo hook with an error within the slo",
			write: func(_ *testing.T, tenant string) map[string][]prometheus.Collector {
				traceByIDSLOPostHook(SLOConfig{})(nil, tenant, 0, time.Second, status.Error(codes.ResourceExhausted, "budget"))
				return map[string][]prometheus.Collector{tenant: {queriesPerTenant, sloQueriesPerTenant}}
			},
		},
		{
			name: "engine bytes",
			write: func(_ *testing.T, tenant string) map[string][]prometheus.Collector {
				recordQueryAdditionalMetrics(searchOp, tenant, map[string]int64{tempopb.AdditionalMetricEngineBytes: 10})
				return map[string][]prometheus.Collector{tenant: {queryEngineBytes}}
			},
		},
		{
			name: "job reporter",
			write: func(_ *testing.T, tenant string) map[string][]prometheus.Collector {
				estimator := newTestEstimator()
				metrics := newJobCostMetrics(estimator, prometheus.NewRegistry())
				reporter := newJobReporter(jobcost.OpSearch, estimator, metrics)
				// the query has the label value of a multi-tenant query, its job the tenant of the job
				query := tenant + "|other"
				c := combiner.NewSearchMetricsCombiner(reporter.option(context.Background(), query))
				c.Combine(&tempopb.SearchMetrics{InspectedBytes: 100}, costedResponse{cost: block, tenant: tenant})
				return map[string][]prometheus.Collector{
					query:  {queryInspectedBytes},
					tenant: {metrics.estimatedBytes, metrics.inspectedBytes},
				}
			},
		},
		{
			name: "query tracker",
			write: func(_ *testing.T, tenant string) map[string][]prometheus.Collector {
				tracker := newQueryTracker(QueryTrackerConfig{Enabled: true, MaxQueriesPerTenant: 1}, log.NewNopLogger(), prometheus.NewRegistry()).(*queryTracker)
				ctx := user.InjectOrgID(context.Background(), tenant)
				stop := tracker.track(ctx, http.MethodGet, "/api/search", func() string { return "{}" })
				defer stop()
				tracker.track(ctx, http.MethodGet, "/api/search", func() string { return "{}" })() // dropped
				return map[string][]prometheus.Collector{tenant: {tracker.droppedQueries}}
			},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			tenant := "tenant-series-" + strings.ReplaceAll(tc.name, " ", "-") // a valid tenant id
			written := tc.write(t, tenant)
			for label, collectors := range written {
				for _, c := range collectors {
					require.Positive(t, seriesOfTenant(t, label, c), label)
				}
			}

			// only the label values of this test are idle, the series of other tests are kept
			ageTenants(frontendTenantSeries, slices.Collect(maps.Keys(written))...)
			frontendTenantSeries.cleanup(time.Now().UnixNano())
			for label, collectors := range written {
				for _, c := range collectors {
					require.Zero(t, seriesOfTenant(t, label, c), label)
				}
			}
		})
	}
}

// ageTenants marks tenants as last seen at the unix epoch. Tenants that weren't seen are not marked.
func ageTenants(s *tenantSeries, tenants ...string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, tenant := range tenants {
		if ts, ok := s.lastSeen[tenant]; ok {
			ts.Store(0)
		}
	}
}

// seriesOfTenant returns the number of series of tenant in collectors.
func seriesOfTenant(t *testing.T, tenant string, collectors ...prometheus.Collector) int {
	t.Helper()

	n := 0
	for _, c := range collectors {
		ch := make(chan prometheus.Metric)
		go func() {
			c.Collect(ch)
			close(ch)
		}()
		for m := range ch {
			var d dto.Metric
			require.NoError(t, m.Write(&d))
			for _, l := range d.GetLabel() {
				if l.GetName() == metricLabelTenant && l.GetValue() == tenant {
					n++
				}
			}
		}
	}
	return n
}
