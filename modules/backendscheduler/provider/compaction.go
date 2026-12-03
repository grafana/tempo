package provider

import (
	"container/heap"
	"context"
	"flag"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/google/uuid"
	"github.com/grafana/tempo/v3/modules/backendscheduler/work"
	"github.com/grafana/tempo/v3/modules/backendscheduler/work/tenantselector"
	"github.com/grafana/tempo/v3/modules/overrides"
	"github.com/grafana/tempo/v3/modules/storage"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/tempodb"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/blockselector"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("modules/backendscheduler/provider/compaction")

type CompactionConfig struct {
	MeasureInterval    time.Duration           `yaml:"measure_interval"`
	Compactor          tempodb.CompactorConfig `yaml:"compaction"`
	MaxJobsPerTenant   int                     `yaml:"max_jobs_per_tenant"`
	MinInputBlocks     int                     `yaml:"min_input_blocks"`
	MaxInputBlocks     int                     `yaml:"max_input_blocks"`
	MaxCompactionLevel int                     `yaml:"max_compaction_level"`
	MinCycleInterval   time.Duration           `yaml:"min_cycle_interval"`
}

func (cfg *CompactionConfig) RegisterFlagsAndApplyDefaults(prefix string, f *flag.FlagSet) {
	f.DurationVar(&cfg.MeasureInterval, prefix+"backend-scheduler.compaction-provider.measure-interval", time.Minute, "Interval at which to metric tenant blocklist")
	f.IntVar(&cfg.MaxJobsPerTenant, prefix+"backend-scheduler.max-jobs-per-tenant", 1000, "Maximum number of jobs to run per tenant before moving on to the next tenant")

	// Compaction
	f.IntVar(&cfg.MinInputBlocks, prefix+".min-input-blocks", blockselector.DefaultMinInputBlocks, "Minimum number of blocks to compact in a single job.")
	f.IntVar(&cfg.MaxInputBlocks, prefix+".max-input-blocks", blockselector.DefaultMaxInputBlocks, "Maximum number of blocks to compact in a single job.")
	f.IntVar(&cfg.MaxCompactionLevel, prefix+".max-compaction-level", blockselector.DefaultMaxCompactionLevel, "Maximum compaction level to include in compaction jobs. 0 means no limit.")

	// Tenant prioritization
	f.DurationVar(&cfg.MinCycleInterval, prefix+".min-cycle-interval", 30*time.Second, "Minimum time between tenant prioritization cycles to prevent excessive CPU usage when no work is available.")

	cfg.Compactor = tempodb.CompactorConfig{}
	cfg.Compactor.RegisterFlagsAndApplyDefaults(util.PrefixConfig(prefix, "compaction"), f)
}

type CompactionProvider struct {
	cfg    CompactionConfig
	logger log.Logger

	// Dependencies needed for compaction job selection
	store     storage.Store
	overrides overrides.Interface

	// Scheduler calls required for this provider
	sched Scheduler

	// Dependencies needed for tenant selection
	curPriority        *tenantselector.PriorityQueue
	curTenant          *tenantselector.Item
	curSelector        blockselector.CompactionBlockSelector
	curMetas           map[string]*backend.BlockMeta // block snapshot for the redaction recheck; built lazily, cleared with the tenant
	lastPrioritizeTime time.Time
}

func NewCompactionProvider(
	cfg CompactionConfig,
	logger log.Logger,
	store storage.Store,
	overrides overrides.Interface,
	scheduler Scheduler,
) *CompactionProvider {
	return &CompactionProvider{
		cfg:         cfg,
		logger:      logger,
		store:       store,
		overrides:   overrides,
		curPriority: tenantselector.NewPriorityQueue(),
		sched:       scheduler,
	}
}

func (p *CompactionProvider) Start(ctx context.Context) <-chan *work.Job {
	jobs := make(chan *work.Job)

	go func() {
		defer close(jobs)

		level.Info(p.logger).Log("msg", "compaction provider started")

		var (
			job               *work.Job
			curTenantJobCount int
			span              trace.Span
			loopCtx           context.Context
			spanStarted       bool
			drained           bool // Signal that we have drained the current work and should wait for the next poll
		)

		reset := func() {
			metricTenantReset.WithLabelValues(p.curTenant.Value()).Inc()
			span.AddEvent("tenant reset", trace.WithAttributes(
				attribute.String("tenant_id", p.curTenant.Value()),
				attribute.Int("job_count", curTenantJobCount),
			))
			p.curSelector = nil
			p.curMetas = nil
			p.curTenant = nil
			curTenantJobCount = 0
			span.End()
			spanStarted = false
		}

		level.Info(p.logger).Log("msg", "compaction provider waiting for poll notification")
		<-p.store.PollNotification(ctx)

		for {
			if ctx.Err() != nil {
				level.Info(p.logger).Log("msg", "compaction provider stopping")
				return
			}

			if !spanStarted {
				loopCtx, span = tracer.Start(ctx, "compactionProviderLoop")
				spanStarted = true
			}

			if p.curSelector == nil {
				if !p.prepareNextTenant(loopCtx, drained) {
					level.Info(p.logger).Log("msg", "received empty tenant")
					// If we don't have a tenant with enough blocks, we signal drained to wait for next poll.
					drained = true
					metricEmptyTenantCycle.Inc()
					span.AddEvent("no tenant selected")
				} else {
					// A tenant with enough blocks was selected, reset the drained state.
					drained = false
				}

				continue
			}

			if curTenantJobCount >= p.cfg.MaxJobsPerTenant {
				level.Info(p.logger).Log("msg", "max jobs per tenant reached, skipping to next tenant")
				span.AddEvent("max jobs per tenant reached")
				reset()
				continue
			}

			job = p.createJob(loopCtx)
			if job == nil {
				level.Info(p.logger).Log("msg", "tenant exhausted, skipping to next tenant")
				span.AddEvent("tenant exhausted")
				// we don't have a job, reset the curTenant and try again
				metricTenantEmptyJob.Inc()
				reset()
				continue
			}

			// Re-check after job creation: a batch may have been submitted while we were
			// draining the selector that was built before the submission. Discard the job
			// before it enters the recent-jobs cache or the channel.
			// A pending batch lasts from submission to cleanup, which subsumes the
			// HasJobsForTenant(REDACTION) condition.
			if p.gatedByRedaction(p.curTenant.Value(), job) {
				level.Info(p.logger).Log("msg", "redaction batch submitted for tenant since selector was built; abandoning remaining compaction jobs", "tenant", p.curTenant.Value())
				span.AddEvent("job touches active redaction window")
				reset()
				continue
			}

			// Register the job so SubmitRedaction can see its input blocks
			// before the job is promoted to active via AddJob.
			p.sched.RegisterJob(job)

			select {
			case <-ctx.Done():
				level.Info(p.logger).Log("msg", "compaction provider stopping")
				span.AddEvent("context done")
				span.End()
				return
			case jobs <- job:
				metricJobsCreated.WithLabelValues(p.curTenant.Value()).Inc()
				curTenantJobCount++
				span.AddEvent("job created", trace.WithAttributes(
					attribute.String("job_id", job.ID),
					attribute.String("tenant_id", p.curTenant.Value()),
				))
				span.End()
				spanStarted = false
			}
		}
	}()

	// Measure the tenants to get their current compaction status in a separate
	// goroutine to avoid blocking the main job loop.
	go func() {
		measureTicker := time.NewTicker(p.cfg.MeasureInterval)
		defer measureTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				level.Info(p.logger).Log("msg", "compaction provider measure ticker stopping")
				return
			case <-measureTicker.C:
				p.measureTenants()
			}
		}
	}()

	return jobs
}

func (p *CompactionProvider) prepareNextTenant(ctx context.Context, drained bool) bool {
	_, span := tracer.Start(ctx, "prepareNextTenant")
	defer span.End()

	if p.curPriority.Len() == 0 {
		// Rate limit calls to prioritizeTenants to prevent excessive CPU usage
		// when cycling through tenants with no available work.
		//
		// We only expect new work for tenants after a the next blocklist poll.  If
		// we have been drained, wait for the next poll.

		if drained {
			level.Debug(p.logger).Log("msg", "rate limiting tenant prioritization; waiting for next poll")
			select {
			case <-ctx.Done():
				return false
			case <-p.store.PollNotification(ctx):
				// We waited for the poll, but we may have been cancelled in the meantime.
				if ctx.Err() != nil {
					return false
				}

				// Continue to prioritizeTenants
			}
		}

		if elapsed := time.Since(p.lastPrioritizeTime); elapsed < p.cfg.MinCycleInterval {
			level.Debug(p.logger).Log("msg", "rate limiting tenant prioritization; waiting")
			time.Sleep(p.cfg.MinCycleInterval - elapsed)

			// Continue to prioritizeTenants
		}

		p.prioritizeTenants(ctx)
		p.lastPrioritizeTime = time.Now()
		if p.curPriority.Len() == 0 {
			return false
		}
	}

	p.curTenant = heap.Pop(p.curPriority).(*tenantselector.Item)
	if p.curTenant == nil {
		span.AddEvent("no more tenants to compact")
		return false
	}

	level.Info(p.logger).Log("msg", "new tenant selected", "tenant_id", p.curTenant.Value())

	p.curSelector, _ = p.newBlockSelector(p.curTenant.Value())
	return true
}

func (p *CompactionProvider) createJob(ctx context.Context) *work.Job {
	_, span := tracer.Start(ctx, "createJob")
	defer span.End()

	span.SetAttributes(attribute.String("tenant_id", p.curTenant.Value()))

	input, ok := p.getNextBlockIDs(ctx)
	if !ok {
		span.AddEvent("not-enough-input-blocks", trace.WithAttributes(
			attribute.Int("input_blocks", len(input)),
		))

		span.SetStatus(codes.Error, "not enough input blocks for compaction")
		return nil
	}

	span.AddEvent("input blocks selected", trace.WithAttributes(
		attribute.Int("input_blocks", len(input)),
		attribute.StringSlice("input_block_ids", input),
	))
	span.SetStatus(codes.Ok, "compaction job created")
	return &work.Job{
		ID:   uuid.New().String(),
		Type: tempopb.JobType_JOB_TYPE_COMPACTION,
		JobDetail: tempopb.JobDetail{
			Tenant:     p.curTenant.Value(),
			Compaction: &tempopb.CompactionDetail{Input: input},
		},
	}
}

func (p *CompactionProvider) getNextBlockIDs(_ context.Context) ([]string, bool) {
	ids := make([]string, 0, p.cfg.MaxInputBlocks)

	toBeCompacted, _ := p.curSelector.BlocksToCompact()

	if len(toBeCompacted) == 0 {
		return nil, false
	}

	for _, b := range toBeCompacted {
		ids = append(ids, b.BlockID.String())
	}

	return ids, len(ids) >= p.cfg.MinInputBlocks
}

// prioritizeTenants prioritizes tenants based on the number of outstanding blocks.
func (p *CompactionProvider) prioritizeTenants(ctx context.Context) {
	tenants := []tenantselector.Tenant{}

	_, span := tracer.Start(ctx, "prioritizeTenants")
	defer span.End()

	p.curPriority = tenantselector.NewPriorityQueue() // wipe and restart

	var (
		blocklistLen      int
		blockSelector     blockselector.CompactionBlockSelector
		outstandingBlocks int
		toBeCompacted     []*backend.BlockMeta
	)

	for _, tenantID := range p.store.Tenants() {
		if p.overrides.CompactionDisabled(tenantID) {
			continue
		}

		outstandingBlocks = 0
		clear(toBeCompacted)

		blockSelector, blocklistLen = p.newBlockSelector(tenantID)

		// Measure the outstanding blocks
		for {
			toBeCompacted, _ = blockSelector.BlocksToCompact()
			if len(toBeCompacted) == 0 {
				span.AddEvent("no-more-blocks-to-compact", trace.WithAttributes(
					attribute.String("tenant_id", tenantID),
					attribute.Int("outstanding_blocks", len(toBeCompacted)),
				))
				break
			}

			outstandingBlocks += len(toBeCompacted)

			span.AddEvent("found-blocks-to-compact", trace.WithAttributes(
				attribute.String("tenant_id", tenantID),
				attribute.Int("outstanding_blocks", len(toBeCompacted)),
			))
		}

		tenants = append(tenants, tenantselector.Tenant{
			ID:                         tenantID,
			BlocklistLength:            blocklistLen,
			OutstandingBlocklistLength: outstandingBlocks,
		})
	}

	var (
		ts       = tenantselector.NewBlockListWeightedTenantSelector(tenants)
		item     *tenantselector.Item
		priority int
	)

	for _, tenant := range tenants {
		priority = ts.PriorityForTenant(tenant.ID)

		if priority >= p.cfg.MinInputBlocks {
			item = tenantselector.NewItem(tenant.ID, priority)
			heap.Push(p.curPriority, item)
		}
	}
}

func (p *CompactionProvider) measureTenants() {
	_, span := tracer.Start(context.Background(), "measureTenants")
	defer span.End()

	owns := func(_ string) bool {
		return true
	}

	var blockSelector blockselector.CompactionBlockSelector
	for _, tenant := range p.store.Tenants() {
		// Use the measurement selector, which ignores TenantPending, so that the
		// outstanding-blocks metric reflects real work even during an active
		// redaction batch. Autoscaling must not see zero blocks just because
		// compaction is gated for the tenant.
		blockSelector, _ = p.newBlockSelectorForMeasurement(tenant)
		tempodb.MeasureOutstandingBlocks(tenant, blockSelector, owns)
	}
}

// newBlockSelectorForMeasurement builds a block selector from the full tenant
// blocklist without the TenantPending guard that newBlockSelector applies.
// Used exclusively by measureTenants so that the outstanding-blocks metric
// continues to reflect real work even while a redaction batch is active.
// The selector produced here is never used to create compaction jobs.
func (p *CompactionProvider) newBlockSelectorForMeasurement(tenantID string) (blockselector.CompactionBlockSelector, int) {
	var (
		fullBlocklist = p.store.BlockMetas(tenantID)
		window        = p.overrides.MaxCompactionRange(tenantID)
		blocklist     = make([]*backend.BlockMeta, 0, len(fullBlocklist))
	)

	busyBlocks := p.sched.BusyBlocksForTenant(tenantID)
	noCompact := p.noCompactBlocks(tenantID)
	for _, block := range fullBlocklist {
		if _, ok := noCompact[block.BlockID]; ok {
			continue
		}
		if _, ok := busyBlocks[block.BlockID.String()]; ok {
			continue
		}
		blocklist = append(blocklist, block)
	}

	if window == 0 {
		window = p.cfg.Compactor.MaxCompactionRange
	}

	return blockselector.NewTimeWindowBlockSelector(
		blocklist,
		window,
		p.cfg.Compactor.MaxCompactionObjects,
		p.cfg.Compactor.MaxBlockBytes,
		p.cfg.MinInputBlocks,
		p.cfg.MaxInputBlocks,
		p.cfg.MaxCompactionLevel,
	), len(blocklist)
}

// jobTouchesWindow reports whether any input of a compaction job overlaps the window. An input absent
// from metas is treated as overlapping: a block we cannot place must not be compacted into an
// unredacted output.
func jobTouchesWindow(job *work.Job, metas map[string]*backend.BlockMeta, window tempodb.RedactionWindow) bool {
	for _, id := range job.GetCompactionInput() {
		m, ok := metas[id]
		if !ok {
			return true
		}
		if overlaps, _ := window.OverlapsBlock(m); overlaps {
			return true
		}
	}
	return false
}

// gatedByRedaction reports whether an active redaction batch forbids this compaction job: always when
// the batch has no window, otherwise when an input overlaps it.
func (p *CompactionProvider) gatedByRedaction(tenantID string, job *work.Job) bool {
	window, pending := p.sched.TenantPendingWindow(tenantID)
	if !pending {
		return false
	}
	if window.IsZero() {
		return true
	}
	if p.curMetas == nil {
		metas := p.store.BlockMetas(tenantID)
		p.curMetas = make(map[string]*backend.BlockMeta, len(metas))
		for _, m := range metas {
			p.curMetas[m.BlockID.String()] = m
		}
	}
	return jobTouchesWindow(job, p.curMetas, window)
}

func (p *CompactionProvider) newBlockSelector(tenantID string) (blockselector.CompactionBlockSelector, int) {
	// While an apply-mode redaction batch is active, do not compact blocks overlapping its window:
	// compacting them would produce output blocks not yet covered by any redaction job. Out-of-window
	// blocks cannot hold in-window data, so they compact freely. A batch with no window gates the whole
	// tenant. This keeps the guarantee that at most one rescan is needed per batch: once the
	// originally-skipped compaction jobs finish and the rescan fires, no further compaction can have
	// created uncovered blocks in the window.
	redactWindow, pending := p.sched.TenantPendingWindow(tenantID)
	if pending && redactWindow.IsZero() {
		return blockselector.NewTimeWindowBlockSelector(
			nil,
			p.cfg.Compactor.MaxCompactionRange,
			p.cfg.Compactor.MaxCompactionObjects,
			p.cfg.Compactor.MaxBlockBytes,
			p.cfg.MinInputBlocks,
			p.cfg.MaxInputBlocks,
			p.cfg.MaxCompactionLevel,
		), 0
	}

	var (
		fullBlocklist = p.store.BlockMetas(tenantID)
		window        = p.overrides.MaxCompactionRange(tenantID)
		blocklist     = make([]*backend.BlockMeta, 0, len(fullBlocklist))
	)

	// Take a single snapshot of all busy blocks for this tenant — one lock
	// acquisition regardless of blocklist size.
	busyBlocks := p.sched.BusyBlocksForTenant(tenantID)
	noCompact := p.noCompactBlocks(tenantID)

	// Build the filtered blocklist, skipping blocks with a nocompact flag and
	// blocks already busy (pending redaction, active compaction input, etc.).
	for _, block := range fullBlocklist {
		if _, ok := noCompact[block.BlockID]; ok {
			continue
		}
		if _, ok := busyBlocks[block.BlockID.String()]; ok {
			continue
		}
		if pending {
			// Indeterminate ranges count as overlapping, so they are held back too.
			if overlaps, _ := redactWindow.OverlapsBlock(block); overlaps {
				continue
			}
		}
		blocklist = append(blocklist, block)
	}

	if window == 0 {
		window = p.cfg.Compactor.MaxCompactionRange
	}

	return blockselector.NewTimeWindowBlockSelector(
		blocklist,
		window,
		p.cfg.Compactor.MaxCompactionObjects,
		p.cfg.Compactor.MaxBlockBytes,
		p.cfg.MinInputBlocks,
		p.cfg.MaxInputBlocks,
		p.cfg.MaxCompactionLevel,
	), len(blocklist)
}

// noCompactBlocks returns the set of the tenant's blocks that have a nocompact flag.
func (p *CompactionProvider) noCompactBlocks(tenantID string) map[backend.UUID]struct{} {
	ids := p.store.NoCompactBlocks(tenantID)
	set := make(map[backend.UUID]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}
