package frontend

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/grafana/tempo/v3/pkg/util"
)

const (
	// tenantSeriesIdleTimeout is how long the series of a tenant are kept after it was last seen, checked at most
	// every tenantSeriesCleanupInterval.
	tenantSeriesIdleTimeout     = 6 * time.Hour
	tenantSeriesCleanupInterval = time.Minute
)

// frontendTenantSeries deletes the series of the per-tenant metrics of the query-frontend for idle tenants. The
// query budget and the v1 frontend delete their per-tenant series themselves.
var frontendTenantSeries = newTenantSeries(queriesPerTenant, sloQueriesPerTenant, queryThroughput, queryInspectedBytes, queryEngineBytes)

// seriesDeleter is a metric vector with a tenant label, like *prometheus.CounterVec.
type seriesDeleter interface {
	DeletePartialMatch(labels prometheus.Labels) int
}

// tenantSeries deletes all series of a tenant once it wasn't seen for tenantSeriesIdleTimeout. Call seen with the
// tenant label value before every write to a series of a registered vector. It is safe for concurrent use.
type tenantSeries struct {
	active      *util.ActiveUsers
	lastCleanup atomic.Int64 // unix nanos

	mu   sync.RWMutex
	vecs []seriesDeleter
}

func newTenantSeries(vecs ...seriesDeleter) *tenantSeries {
	return &tenantSeries{active: util.NewActiveUsers(), vecs: vecs}
}

// register adds vectors whose series are deleted for idle tenants. Vectors stay registered, which only matters for
// tests, as the query-frontend registers its vectors once.
func (s *tenantSeries) register(vecs ...seriesDeleter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vecs = append(s.vecs, vecs...)
}

// seen marks tenant as active and deletes the series of idle tenants, at most once per tenantSeriesCleanupInterval.
func (s *tenantSeries) seen(tenant string) {
	now := time.Now().UnixNano()
	s.active.UpdateUserTimestamp(tenant, now)

	if last := s.lastCleanup.Load(); now-last >= int64(tenantSeriesCleanupInterval) && s.lastCleanup.CompareAndSwap(last, now) {
		s.cleanup(now)
	}
}

// cleanup deletes the series of the tenants that weren't seen for tenantSeriesIdleTimeout before now. Like in the
// query budget, a tenant that is seen again while it is removed can lose its first writes, or keep its series
// untracked until it is seen again.
func (s *tenantSeries) cleanup(now int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, tenant := range s.active.PurgeInactiveUsers(now - int64(tenantSeriesIdleTimeout)) {
		labels := prometheus.Labels{metricLabelTenant: tenant}
		for _, v := range s.vecs {
			v.DeletePartialMatch(labels)
		}
	}
}
