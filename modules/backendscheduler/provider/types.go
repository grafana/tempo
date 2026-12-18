package provider

import (
	"context"

	"github.com/grafana/tempo/v3/modules/backendscheduler/work"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

// Provider defines the interface for job providers
type Provider interface {
	// Start begins job generation and returns an unbuffered channel of jobs: a send blocks until
	// Next() receives. Every send must select on ctx.Done() (redaction also releases the in-flight
	// count of an undelivered job), and the provider closes the channel when it stops.
	Start(ctx context.Context) <-chan *work.Job
}

// Scheduler interface defines the methods providers need from the scheduler
type Scheduler interface {
	ListJobs() []*work.Job
	NextPendingJob(jobType tempopb.JobType) *work.Job

	// ReleaseRedactionInFlight releases the in-flight count for a redaction job that was dequeued
	// via NextPendingJob but is being dropped rather than dispatched (e.g. on shutdown), so the
	// counter does not leak.
	ReleaseRedactionInFlight(tenantID string)

	// RegisterJob makes a job visible to other components before it is
	// promoted to the active map via AddJob.
	RegisterJob(job *work.Job)

	// HasJobsForTenant returns true if there are any jobs of the given type in
	// any state (pending, in-flight, or active) for the tenant.
	HasJobsForTenant(tenantID string, jobType tempopb.JobType) bool

	// BusyBlocksForTenant returns a map of blockID -> jobID for every block
	// currently referenced by a pending, registered, or active job for the tenant.
	// Acquires the internal lock exactly once and returns a snapshot.
	BusyBlocksForTenant(tenantID string) map[string]string

	// TenantPending returns true when an exclusive tenant operation exists whose
	// full scope is not yet reflected in the job queue — e.g. a batch manifest
	// was just created before jobs were enqueued, or the system is in a rescan
	// delay window between generations. Distinct from CompactionDisabled (an
	// operator override); this reflects transient internal Work state.
	TenantPending(tenantID string) bool

	// BlockGate returns a predicate reporting whether a block is held back by the tenant's pending
	// redaction batch, or nil when nothing gates the tenant (the same condition as TenantPending).
	// The gate is a snapshot: call it again for a fresh answer.
	BlockGate(tenantID string) func(*backend.BlockMeta) bool
}
