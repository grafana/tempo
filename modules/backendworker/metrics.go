package backendworker

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	metricWorkerJobsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "tempo",
		Name:      "backend_worker_jobs_total",
		Help:      "Total number of jobs processed",
	}, []string{})
	metricWorkerLastSuccessfulJobTimestamp = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "tempo",
		Name:      "backend_worker_last_successful_job_timestamp_seconds",
		Help:      "Unix timestamp of the last job of each type that this worker completed successfully",
	}, []string{"job_type"})
	metricWorkerBadJobsReceived = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "tempo",
		Name:      "backend_worker_bad_jobs_received_total",
		Help:      "Total number of bad jobs received",
	}, []string{"status"})
	metricWorkerCallRetries = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "tempo",
		Name:      "backend_worker_call_retries_total",
		Help:      "Total number of retries for calls",
	}, []string{})
	metricWorkerJobsDropped = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "tempo",
		Name:      "backend_worker_jobs_dropped_total",
		Help:      "Total number of jobs dropped because the backend-scheduler had no record of them when the worker reported them",
	}, []string{})
	metricRedactionBlockMissing = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "tempo",
		Name:      "backend_worker_redaction_block_missing_total",
		Help:      "Redaction jobs whose target block was absent from the live blocklist (potential redaction coverage gap).",
	}, []string{"tenant"})
)
