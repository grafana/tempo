package work

import (
	"context"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

// Interface defines the common interface for work management
type Interface interface {
	// Job management
	AddJob(j *Job) error
	StartJob(id string)
	GetJob(id string) *Job
	RemoveJob(id string)
	CompleteJob(id string)
	FailJob(id string)
	SetJobCompactionOutput(id string, output []string)

	// Job queries
	ListJobs() []*Job
	GetJobForWorker(ctx context.Context, workerID string) *Job

	// Pending job management (e.g. redaction queue)
	AddPendingJobs(jobs []*Job) error
	ListAllPendingJobs() []*Job
	NextPendingJob(jobType tempopb.JobType) *Job
	// ReleaseRedactionInFlight releases the in-flight count for a dequeued redaction job that is
	// dropped rather than promoted to active (else the counter leaks and wedges the tenant).
	ReleaseRedactionInFlight(tenantID string)

	// RegisterJob registers a job before it enters the channel pipeline, making it
	// visible to other components. Cleared automatically by AddJob when promoted to active.
	RegisterJob(job *Job)

	// UnregisterJob releases the registration for a job that was dropped before
	// AddJob promoted it. No-op if the job is not registered.
	UnregisterJob(job *Job)

	// HasJobsForTenant returns true if there are any jobs of the given type in any
	// state (pending queue, in-flight channel, or active map) for the tenant.
	HasJobsForTenant(tenantID string, jobType tempopb.JobType) bool

	// IsBlockBusy returns true if the block is currently referenced by any job in
	// any state (pending, in-flight, or active). Used to skip blocks in selectors
	// and rescans.
	IsBlockBusy(tenantID, blockID string) bool

	// BusyBlocksForTenant returns a map of blockID -> jobID for every block
	// currently referenced by a pending, registered, or active job for the tenant.
	// Acquires pendingMtx exactly once and returns a snapshot.
	BusyBlocksForTenant(tenantID string) map[string]string

	// PendingJobCounts returns enqueued, not-yet-dispatched job counts per tenant and type.
	PendingJobCounts() map[string]map[tempopb.JobType]int

	// TenantPending returns true when an exclusive tenant operation exists whose
	// full scope is not yet reflected in the job queue — i.e. an apply-mode redaction batch
	// (just created or in its rescan-wait window). Gates retention for the whole tenant;
	// compaction is gated per block through BlockGate. A dry-run
	// batch is not exclusive and does not make a tenant pending; use GetBatch != nil for a
	// mode-agnostic existence check. Distinct from CompactionDisabled.
	TenantPending(tenantID string) bool

	// BlockGate returns a predicate reporting whether a block is held back by the tenant's pending
	// redaction batch, or nil when nothing gates the tenant (the same condition as TenantPending).
	// Only blocks overlapping the batch's window are held back, or every block if it has none.
	// The gate is a snapshot: call it again for a fresh answer.
	BlockGate(tenantID string) func(*backend.BlockMeta) bool

	// BatchSkipsJob reports whether the tenant's batch recorded the compaction job as skipped at
	// submission. Such a job must still run: its blocks have no redaction job.
	BatchSkipsJob(tenantID, jobID string) bool

	// Batch management -- shared trace ID list for redaction jobs to avoid per-job copies.
	// GetBatch doubles as the mode-agnostic existence check (one batch per tenant at submission).
	AddBatch(batch *tempopb.RedactionBatch) error
	GetBatch(tenantID string) *tempopb.RedactionBatch
	RemoveBatch(tenantID string)
	ListBatches() []*tempopb.RedactionBatch
	SetBatchRescan(tenantID string, skippedJobIDs []string, rescanAfterUnixNano int64)
	SetBatchQuiesceUntil(tenantID string, untilUnixNano int64)
	BatchQuiescenceState(tenantID string) (quiesceUntilUnixNano int64, rescanPending, dryRun, ok bool)
	FlushBatchesToLocal(ctx context.Context, localPath string) error
	LoadBatchesFromLocal(ctx context.Context, localPath string) error

	// Maintenance
	Prune(ctx context.Context)

	// Serialization
	Marshal() ([]byte, error)
	Unmarshal(data []byte) error

	// Local file operations
	FlushToLocal(ctx context.Context, localPath string, affectedJobIDs []string) error
	LoadFromLocal(ctx context.Context, localPath string) error
}

// ShardedWorkInterface extends WorkInterface with sharding-specific methods
type ShardedWorkInterface interface {
	Interface

	// Sharding-specific optimizations
	MarshalShard(shardID int) ([]byte, error)
	UnmarshalShard(shardID int, data []byte) error
	GetShardStats() map[string]any
	GetShardID(jobID string) int
}

var (
	_ Interface            = (*Work)(nil)
	_ ShardedWorkInterface = (*Work)(nil)
)
