package frontend

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	// tenantSeriesIdleTimeout is how long the series of a tenant are kept after it was last seen, checked at most
	// every tenantSeriesCleanupInterval.
	tenantSeriesIdleTimeout     = 6 * time.Hour
	tenantSeriesCleanupInterval = time.Minute
)

// frontendTenantSeries deletes the series of the per-tenant metrics of the query-frontend for idle tenants. The
// query budget and the v1 frontend delete their per-tenant series themselves.
var frontendTenantSeries = newTenantSeries(time.Now, queriesPerTenant, sloQueriesPerTenant, queryThroughput, queryInspectedBytes, queryEngineBytes)

// seriesDeleter is a metric vector with a tenant label, like *prometheus.CounterVec.
type seriesDeleter interface {
	DeletePartialMatch(labels prometheus.Labels) int
}

// tenantSeries deletes all series of a tenant once it wasn't seen for tenantSeriesIdleTimeout. Call seen with the
// tenant label value before every write to a series of a registered vector. It is safe for concurrent use.
type tenantSeries struct {
	now func() time.Time

	lastCleanup atomic.Int64 // unix nanos

	// a seen tenant holds the read lock while it updates its timestamp, so the cleanup, which holds the write
	// lock, never deletes the series of a tenant that was seen after it checked the timestamp
	mu       sync.RWMutex
	lastSeen map[string]*atomic.Int64 // unix nanos
	vecs     []seriesDeleter
}

func newTenantSeries(now func() time.Time, vecs ...seriesDeleter) *tenantSeries {
	return &tenantSeries{
		now:      now,
		lastSeen: map[string]*atomic.Int64{},
		vecs:     vecs,
	}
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
	now := s.now().UnixNano()
	if last := s.lastCleanup.Load(); now-last >= int64(tenantSeriesCleanupInterval) && s.lastCleanup.CompareAndSwap(last, now) {
		s.cleanup(now)
	}

	s.mu.RLock()
	ts, ok := s.lastSeen[tenant]
	if ok {
		ts.Store(now)
	}
	s.mu.RUnlock()
	if ok {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if ts, ok := s.lastSeen[tenant]; ok {
		ts.Store(now)
		return
	}
	ts = &atomic.Int64{}
	ts.Store(now)
	s.lastSeen[tenant] = ts
}

// cleanup deletes the series of the tenants that weren't seen for tenantSeriesIdleTimeout before now.
func (s *tenantSeries) cleanup(now int64) {
	var idle []string
	s.mu.RLock()
	for tenant, ts := range s.lastSeen {
		if s.idle(ts, now) {
			idle = append(idle, tenant)
		}
	}
	s.mu.RUnlock()

	// deleting series scans all series of a vector, so the lock is held for one tenant at a time
	for _, tenant := range idle {
		s.deleteSeries(tenant, now)
	}
}

// deleteSeries deletes the series of tenant, unless it was seen again.
func (s *tenantSeries) deleteSeries(tenant string, now int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ts, ok := s.lastSeen[tenant]
	if !ok || !s.idle(ts, now) {
		return
	}
	delete(s.lastSeen, tenant)
	labels := prometheus.Labels{metricLabelTenant: tenant}
	for _, v := range s.vecs {
		v.DeletePartialMatch(labels)
	}
}

func (s *tenantSeries) idle(lastSeen *atomic.Int64, now int64) bool {
	return now-lastSeen.Load() > int64(tenantSeriesIdleTimeout)
}
