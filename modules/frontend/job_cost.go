package frontend

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/grafana/tempo/v3/modules/frontend/combiner"
	"github.com/grafana/tempo/v3/modules/frontend/jobcost"
	"github.com/grafana/tempo/v3/modules/frontend/pipeline"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/blocksharding"
)

// jobCostMetrics are the metrics the reporters of all ops write to.
type jobCostMetrics struct {
	// inspected has the labels tenant and op, jobInspected has the label op.
	inspected    *prometheus.CounterVec
	jobInspected *prometheus.HistogramVec

	// estimatedBytes and inspectedBytes have the labels tenant and op and cover the same block jobs.
	estimatedBytes *prometheus.CounterVec
	inspectedBytes *prometheus.CounterVec

	// ratio has the labels op, kind and factor.
	ratio *prometheus.HistogramVec
}

// jobReporter reports what the jobs of a single op read and were estimated to read as they complete, calibrates
// the estimator with it and settles the charges of the jobs in the query budget.
type jobReporter struct {
	op        jobcost.Op
	estimator *jobcost.Estimator

	inspected    *prometheus.CounterVec
	jobInspected prometheus.Observer

	// the per-tenant bytes of the block jobs, curried with op
	estimatedBytes *prometheus.CounterVec
	inspectedBytes *prometheus.CounterVec

	// the ratio of the jobs by kind and the source of their factor, curried with op
	ratio prometheus.ObserverVec
}

// newJobReporter returns a reporter for op.
func newJobReporter(op jobcost.Op, estimator *jobcost.Estimator, metrics *jobCostMetrics) *jobReporter {
	return &jobReporter{
		op:             op,
		estimator:      estimator,
		inspected:      metrics.inspected.MustCurryWith(prometheus.Labels{metricLabelOp: op.String()}),
		jobInspected:   metrics.jobInspected.WithLabelValues(op.String()),
		estimatedBytes: metrics.estimatedBytes.MustCurryWith(prometheus.Labels{metricLabelOp: op.String()}),
		inspectedBytes: metrics.inspectedBytes.MustCurryWith(prometheus.Labels{metricLabelOp: op.String()}),
		ratio:          metrics.ratio.MustCurryWith(prometheus.Labels{metricLabelOp: op.String()}),
	}
}

// option returns a combiner option that reports the jobs of a query of tenant as they complete. The
// estimates of the jobs are also added to the cell on ctx, which makes them available when the query is logged.
func (r *jobReporter) option(ctx context.Context, tenant string) combiner.Option {
	addEstimatedBytes := pipeline.EstimatedBytesAdder(ctx)
	// once per query for the inspected bytes, a query doesn't run for tenantSeriesIdleTimeout
	frontendTenantSeries.seen(tenant)

	return combiner.WithOptions(
		combiner.WithInspectedBytesReporter(func(b uint64) {
			r.inspected.WithLabelValues(tenant).Add(float64(b))
		}),
		combiner.WithJobInspectedBytesObserver(func(jobTenant string, inspectedBytes uint64, cost jobcost.Cost) {
			r.observeJob(jobTenant, inspectedBytes, cost)
			// looked up for every job, because the query is admitted after the combiner is created
			pipeline.BudgetQueryFromContext(ctx).Settle(jobTenant, cost, inspectedBytes)
			addEstimatedBytes(cost.Estimate)
		}),
	)
}

// observeJob reports a completed job of tenant.
func (r *jobReporter) observeJob(tenant string, inspectedBytes uint64, cost jobcost.Cost) {
	r.jobInspected.Observe(float64(inspectedBytes))

	switch cost.Kind {
	case jobcost.KindBlock:
		frontendTenantSeries.seen(tenant)
		r.estimatedBytes.WithLabelValues(tenant).Add(float64(cost.Estimate))
		r.inspectedBytes.WithLabelValues(tenant).Add(float64(inspectedBytes))
	case jobcost.KindLiveStore:
	default:
		return
	}

	if cost.Estimate > 0 {
		r.ratio.WithLabelValues(cost.Kind.String(), cost.Source.String()).Observe(float64(inspectedBytes) / float64(cost.Estimate))
	}

	r.estimator.Observe(tenant, r.op, cost, inspectedBytes)
}

func newJobCostMetrics(estimator *jobcost.Estimator, registerer prometheus.Registerer) *jobCostMetrics {
	factory := promauto.With(registerer)

	// the factors of ops have different units, so they are separate metrics
	for _, op := range []jobcost.Op{jobcost.OpSearch, jobcost.OpMetadata, jobcost.OpMetrics} {
		factory.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace:   metricNamespace,
			Name:        "query_frontend_job_cost_shared_factor",
			Help:        "Bytes a job is estimated to read per byte of the block range it covers, calibrated with the jobs of all tenants.",
			ConstLabels: prometheus.Labels{metricLabelOp: op.String()},
		}, func() float64 { return estimator.Factor(op) })
	}

	factory.NewGaugeFunc(prometheus.GaugeOpts{
		Namespace:   metricNamespace,
		Name:        "query_frontend_job_cost_shared_bytes_per_block",
		Help:        "Bytes a trace by id job is estimated to read per block it looks into, calibrated with the jobs of all tenants.",
		ConstLabels: prometheus.Labels{metricLabelOp: jobcost.OpTraceByID.String()},
	}, func() float64 { return estimator.Factor(jobcost.OpTraceByID) })

	metrics := &jobCostMetrics{
		inspected:    queryInspectedBytes,
		jobInspected: queryJobInspectedBytes,
		estimatedBytes: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: metricNamespace,
			Name:      "query_frontend_job_cost_estimated_bytes_total",
			Help:      "Bytes querier jobs that read blocks were estimated to read, excluding cached job responses. Covers the same jobs as tempo_query_frontend_job_cost_inspected_bytes_total.",
		}, []string{metricLabelTenant, metricLabelOp}),
		inspectedBytes: factory.NewCounterVec(prometheus.CounterOpts{
			Namespace: metricNamespace,
			Name:      "query_frontend_job_cost_inspected_bytes_total",
			Help:      "Bytes inspected by querier jobs that read blocks, excluding cached job responses. Covers the same jobs as tempo_query_frontend_job_cost_estimated_bytes_total.",
		}, []string{metricLabelTenant, metricLabelOp}),
		ratio: factory.NewHistogramVec(prometheus.HistogramOpts{
			Namespace:                       metricNamespace,
			Name:                            "query_frontend_job_cost_inspected_to_estimated_ratio",
			Help:                            "Bytes inspected by a querier job divided by the bytes the job was estimated to read, by the factor the estimate of a job that reads blocks was made with, excluding cached job responses and jobs with an estimate of zero.",
			Buckets:                         prometheus.ExponentialBuckets(0.01, 2, 15), // 0.01 to 164
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 1 * time.Hour,
		}, []string{metricLabelOp, metricLabelKind, metricLabelFactor}),
	}
	// inspected is a package global and registered with frontendTenantSeries already
	frontendTenantSeries.register(metrics.estimatedBytes, metrics.inspectedBytes)
	return metrics
}

// blockJobCost returns the cost of a job of tenant that reads pages of the block m, starting at startPage.
func blockJobCost(estimator *jobcost.Estimator, tenant string, op jobcost.Op, m *backend.BlockMeta, startPage, pages int) jobcost.Cost {
	return estimator.Block(tenant, op, blocksharding.JobBytes(m.Size_, uint32(startPage), uint32(pages), m.TotalRecords))
}

type unreportedJobsCtxKey struct{}

// withUnreportedJobs marks the queries of ctx as queries whose jobs are not reported to the estimator, so they don't
// start a query for its per-tenant calibration either.
func withUnreportedJobs(ctx context.Context) context.Context {
	return context.WithValue(ctx, unreportedJobsCtxKey{}, true)
}

// startJobCostQuery starts a query of tenant that reads blocks for the estimator, unless its jobs are not reported.
func startJobCostQuery(ctx context.Context, estimator *jobcost.Estimator, tenant string, op jobcost.Op) {
	if ctx.Value(unreportedJobsCtxKey{}) != nil {
		return
	}
	estimator.StartQuery(tenant, op)
}
