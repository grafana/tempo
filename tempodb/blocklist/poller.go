package blocklist

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"path"
	"strconv"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	uuid "github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/atomic"

	"github.com/grafana/tempo/v3/pkg/boundedwaitgroup"
	"github.com/grafana/tempo/v3/pkg/util/tracing"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

const (
	blockStatusLiveLabel      = "live"
	blockStatusCompactedLabel = "compacted"
)

var tracer = otel.Tracer("tempodb/blocklist")

var (
	metricBackendObjects = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "tempodb",
		Name:      "backend_objects_total",
		Help:      "Total number of objects (traces) in the backend",
	}, []string{"tenant", "status"})
	metricBackendBytes = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "tempodb",
		Name:      "backend_bytes_total",
		Help:      "Total number of bytes in the backend",
	}, []string{"tenant", "status"})
	metricBackendBloomShards = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "tempodb",
		Name:      "backend_bloom_shards_total",
		Help:      "Total number of bloom filter shards in the backend",
	}, []string{"tenant", "status"})
	metricBlocklistErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "tempodb",
		Name:      "blocklist_poll_errors_total",
		Help:      "Total number of times an error occurred while polling the blocklist.",
	}, []string{"tenant"})
	metricBlocklistPollDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Namespace:                       "tempodb",
		Name:                            "blocklist_poll_duration_seconds",
		Help:                            "Records the amount of time to poll and update the blocklist.",
		Buckets:                         prometheus.DefBuckets,
		NativeHistogramBucketFactor:     1.1,
		NativeHistogramMaxBucketNumber:  100,
		NativeHistogramMinResetDuration: 1 * time.Hour,
	})
	metricBlocklistLength = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "tempodb",
		Name:      "blocklist_length",
		Help:      "Total number of blocks per tenant.",
	}, []string{"tenant"})
	metricTenantIndexErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "tempodb",
		Name:      "blocklist_tenant_index_errors_total",
		Help:      "Total number of times an error occurred while retrieving or building the tenant index.",
	}, []string{"tenant"})
	metricThrottleRetries = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "tempodb",
		Name:      "blocklist_throttle_retries_total",
		Help:      "Poller calls that hit a throttled backend and were retried. outcome=recovered succeeded after at least one retry, outcome=exhausted gave up.",
	}, []string{"operation", "outcome"})
	metricFallbackSkipped = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "tempodb",
		Name:      "blocklist_fallback_skipped_total",
		Help:      "Times a tenant index read was still throttled after retries and the poller kept its existing blocklist instead of falling back to a full poll.",
	}, []string{"tenant"})
	metricCorruptBlockMeta = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "tempodb",
		Name:      "blocklist_corrupt_block_meta_total",
		Help:      "Total number of block metas skipped because they could not be decoded.",
	}, []string{"tenant"})
	metricTenantIndexBuilder = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "tempodb",
		Name:      "blocklist_tenant_index_builder",
		Help:      "A value of 1 indicates this instance of tempodb is building the tenant index.",
	}, []string{"tenant"})
	metricTenantIndexAgeSeconds = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "tempodb",
		Name:      "blocklist_tenant_index_age_seconds",
		Help:      "Age in seconds of the last pulled tenant index.",
	}, []string{"tenant"})
	metricTenantIndexBuildDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace:                       "tempodb",
		Name:                            "blocklist_tenant_index_build_duration_seconds",
		Help:                            "Records the amount of time to build and write the tenant index, per tenant.",
		Buckets:                         []float64{1, 10, 100, 1000},
		NativeHistogramBucketFactor:     1.1,
		NativeHistogramMaxBucketNumber:  100,
		NativeHistogramMinResetDuration: 1 * time.Hour,
	}, []string{"tenant"})
)

// Config is used to configure the poller
type PollerConfig struct {
	PollConcurrency            uint
	TenantPollConcurrency      uint
	PollFallback               bool
	TenantIndexBuilders        int
	StaleTenantIndex           time.Duration
	PollJitterMs               int
	TolerateConsecutiveErrors  int
	TolerateTenantFailures     int
	EmptyTenantDeletionAge     time.Duration
	EmptyTenantDeletionEnabled bool

	// Throttle handling. A backend that is shedding load returns backend.ErrThrottled.
	// Calls that fail that way are retried with backoff, up to ThrottleMaxRetries times
	// after the first attempt. 0 disables retries.
	ThrottleMaxRetries int
	ThrottleMinBackoff time.Duration
	ThrottleMaxBackoff time.Duration
	// ThrottleAttemptTimeout bounds a single attempt. A throttled read inside the storage
	// client can otherwise retry until the caller's context ends, which for the poller is
	// never. 0 means no per-attempt deadline.
	ThrottleAttemptTimeout time.Duration
}

// JobSharder is used to determine if a particular job is owned by this process
type JobSharder interface {
	// Owns is used to ask if a job, identified by a string, is owned by this process
	Owns(string) bool
}

// OwnsNothingSharder owns nothing. You do not want this developer on your team.
var OwnsNothingSharder = ownsNothingSharder{}

type ownsNothingSharder struct{}

func (ownsNothingSharder) Owns(_ string) bool {
	return false
}

const jobPrefix = "build-tenant-index-"

// Poller retrieves the blocklist
type Poller struct {
	reader    backend.Reader
	writer    backend.Writer
	compactor backend.Compactor

	cfg *PollerConfig

	sharder JobSharder
	logger  log.Logger
}

// NewPoller creates the Poller
func NewPoller(cfg *PollerConfig, sharder JobSharder, reader backend.Reader, compactor backend.Compactor, writer backend.Writer, logger log.Logger) *Poller {
	return &Poller{
		reader:    reader,
		compactor: compactor,
		writer:    writer,

		cfg:     cfg,
		sharder: sharder,
		logger:  logger,
	}
}

// Do does the doing of getting a blocklist
func (p *Poller) Do(parentCtx context.Context, previous *List) (_ PerTenant, _ PerTenantCompacted, _ PerTenantNoCompact, err error) {
	start := time.Now()

	parentCtx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	parentCtx, parentSpan := tracer.Start(parentCtx, "Poller.Do")
	defer tracing.EndSpan(parentSpan, &err)

	tenants, err := p.reader.Tenants(parentCtx)
	if err != nil {
		metricBlocklistErrors.WithLabelValues("").Inc()
		return nil, nil, nil, err
	}

	var (
		wg  = boundedwaitgroup.New(p.cfg.TenantPollConcurrency)
		mtx = sync.Mutex{}

		blocklist          = PerTenant{}
		compactedBlocklist = PerTenantCompacted{}
		noCompactBlocklist = PerTenantNoCompact{}

		tenantFailuresRemaining = atomic.NewInt32(int32(p.cfg.TolerateTenantFailures))

		// bgCtx carries parentCtx's span context (so tenant spans stay
		// children of Poller.Do) but not its cancellation, so an in-flight
		// tenant poll can finish even after parentCtx is canceled for shutdown.
		bgCtx = context.WithoutCancel(parentCtx)
	)

	for _, tenantID := range tenants {
		// Do not continue if we have been canceled.
		if parentCtx.Err() != nil {
			// Wait for our work to complete.
			wg.Wait()
			return nil, nil, nil, parentCtx.Err()
		}

		// Exit early if we have exceeded our tolerance for number of failing tenants.
		if tenantFailuresRemaining.Load() < 0 {
			level.Error(p.logger).Log("msg", "exiting polling loop early because too many errors")
			break
		}

		wg.Add(1)
		go func(tenantID string) {
			defer wg.Done()

			var err error

			bgCtx, bgSpan := tracer.Start(bgCtx, "Poller.Do.func")
			defer tracing.EndSpan(bgSpan, &err)

			bgSpan.SetAttributes(attribute.String("tenant", tenantID))

			var (
				consecutiveErrorsRemaining = p.cfg.TolerateConsecutiveErrors
				newBlockList               = make([]*backend.BlockMeta, 0)
				newCompactedBlockList      = make([]*backend.CompactedBlockMeta, 0)
				newNoCompactBlockList      []backend.UUID
			)

			for consecutiveErrorsRemaining >= 0 {
				newBlockList, newCompactedBlockList, newNoCompactBlockList, err = p.pollTenantAndCreateIndex(bgCtx, tenantID, previous)
				if err == nil {
					break
				}

				// A throttled backend is already over its limit and the poller has
				// spent its own retries; an immediate second attempt only adds load.
				if errors.Is(err, backend.ErrThrottled) {
					break
				}

				consecutiveErrorsRemaining--
			}

			mtx.Lock()
			defer mtx.Unlock()

			if err != nil {
				level.Error(p.logger).Log("msg", "failed to poll or create index for tenant", "tenant", tenantID, "err", err)
				blocklist[tenantID] = previous.Metas(tenantID)
				compactedBlocklist[tenantID] = previous.CompactedMetas(tenantID)
				noCompactBlocklist[tenantID] = previous.NoCompact(tenantID)

				tenantFailuresRemaining.Dec()

				return
			}

			if len(newBlockList) > 0 || len(newCompactedBlockList) > 0 {
				blocklist[tenantID] = newBlockList
				compactedBlocklist[tenantID] = newCompactedBlockList
				noCompactBlocklist[tenantID] = newNoCompactBlockList

				metricBlocklistLength.WithLabelValues(tenantID).Set(float64(len(newBlockList)))

				backendMetaMetrics := sumTotalBackendMetaMetrics(newBlockList, newCompactedBlockList)
				metricBackendObjects.WithLabelValues(tenantID, blockStatusLiveLabel).Set(float64(backendMetaMetrics.blockMetaTotalObjects))
				metricBackendObjects.WithLabelValues(tenantID, blockStatusCompactedLabel).Set(float64(backendMetaMetrics.compactedBlockMetaTotalObjects))
				metricBackendBytes.WithLabelValues(tenantID, blockStatusLiveLabel).Set(float64(backendMetaMetrics.blockMetaTotalBytes))
				metricBackendBytes.WithLabelValues(tenantID, blockStatusCompactedLabel).Set(float64(backendMetaMetrics.compactedBlockMetaTotalBytes))
				metricBackendBloomShards.WithLabelValues(tenantID, blockStatusLiveLabel).Set(float64(backendMetaMetrics.blockMetaTotalBloomShards))
				metricBackendBloomShards.WithLabelValues(tenantID, blockStatusCompactedLabel).Set(float64(backendMetaMetrics.compactedBlockMetaTotalBloomShards))
				return
			}
			metricBlocklistLength.DeleteLabelValues(tenantID)
			for _, status := range []string{blockStatusLiveLabel, blockStatusCompactedLabel} {
				metricBackendObjects.DeleteLabelValues(tenantID, status)
				metricBackendBytes.DeleteLabelValues(tenantID, status)
				metricBackendBloomShards.DeleteLabelValues(tenantID, status)
			}
		}(tenantID)
	}

	wg.Wait()

	if tenantFailuresRemaining.Load() < 0 {
		return nil, nil, nil, errors.New("too many tenant failures; abandoning polling cycle")
	}

	diff := time.Since(start).Seconds()
	metricBlocklistPollDuration.Observe(diff)
	level.Info(p.logger).Log("msg", "blocklist poll complete", "seconds", diff)

	return blocklist, compactedBlocklist, noCompactBlocklist, nil
}

func (p *Poller) pollTenantAndCreateIndex(
	ctx context.Context,
	tenantID string,
	previous *List,
) (_ []*backend.BlockMeta, _ []*backend.CompactedBlockMeta, _ []backend.UUID, err error) {
	derivedCtx, span := tracer.Start(ctx, "Poller.pollTenantAndCreateIndex", trace.WithAttributes(attribute.String("tenant", tenantID)))
	defer tracing.EndSpan(span, &err)

	// are we a tenant index builder?
	builder := p.tenantIndexBuilder(tenantID)
	span.SetAttributes(attribute.Bool("tenant_index_builder", builder))
	// readIdx is an index this call already read successfully, so the seed
	// below does not read it a second time.
	var readIdx *backend.TenantIndex
	if !builder {
		metricTenantIndexBuilder.WithLabelValues(tenantID).Set(0)

		var i *backend.TenantIndex
		readErr := p.retryThrottled(derivedCtx, operationReadIndex, func(ctx context.Context) (err error) {
			i, err = p.reader.TenantIndex(ctx, tenantID)
			return err
		})
		err := p.tenantIndexPollError(i, readErr)
		if readErr == nil {
			readIdx = i
		}
		if err == nil {
			// success! return the retrieved index
			metricTenantIndexAgeSeconds.WithLabelValues(tenantID).Set(float64(time.Since(i.CreatedAt) / time.Second))
			level.Info(p.logger).Log("msg", "successfully pulled tenant index", "tenant", tenantID, "createdAt", i.CreatedAt, "metas", len(i.Meta), "compactedMetas", len(i.CompactedMeta))

			span.SetAttributes(attribute.Int("metas", len(i.Meta)))
			span.SetAttributes(attribute.Int("compactedMetas", len(i.CompactedMeta)))
			return i.Meta, i.CompactedMeta, i.NoCompact, nil
		}

		metricTenantIndexErrors.WithLabelValues(tenantID).Inc()
		span.RecordError(err)

		// there was an error, return the error if we're not supposed to fallback to polling
		if !p.cfg.PollFallback {
			return nil, nil, nil, fmt.Errorf("failed to pull tenant index and no fallback configured: %w", err)
		}

		// Still throttled after retries. A full poll would add load to the bucket
		// that is rejecting us, so a pod that already has a blocklist for this
		// tenant keeps it and tries again next cycle. A pod with none still falls
		// back, otherwise the tenant would be empty and its traces unfindable.
		if errors.Is(readErr, backend.ErrThrottled) && (len(previous.Metas(tenantID)) > 0 || len(previous.CompactedMetas(tenantID)) > 0) {
			metricFallbackSkipped.WithLabelValues(tenantID).Inc()
			level.Warn(p.logger).Log("msg", "tenant index read still throttled; keeping existing blocklist instead of falling back to polling", "tenant", tenantID, "err", readErr)
			return previous.Metas(tenantID), previous.CompactedMetas(tenantID), previous.NoCompact(tenantID), nil
		}

		// polling fallback is true, log the error and continue in this method to completely poll the backend
		level.Error(p.logger).Log("msg", "failed to pull bucket index for tenant. falling back to polling", "tenant", tenantID, "err", err)
	}

	// if we're here then we have been configured to be a tenant index builder OR
	// there was a failure to pull the tenant index and we are configured to fall
	// back to polling.
	metricTenantIndexBuilder.WithLabelValues(tenantID).Set(1)

	// If we have no local cache for this tenant (e.g. we just started, or just
	// took over ownership from another pod), seed our diff from the last
	// published tenant index instead of treating every block as unknown. Our
	// own local cache, when present, is always at least as fresh as the last
	// index we published, so only fall back to this when it's actually empty.
	seed := previous
	seeded := false
	if len(previous.Metas(tenantID)) == 0 && len(previous.CompactedMetas(tenantID)) == 0 {
		i := readIdx
		if i == nil {
			// a throttled or failed read leaves i nil and we fall through to a full poll
			_ = p.retryThrottled(derivedCtx, operationReadIndex, func(ctx context.Context) (err error) {
				i, err = p.reader.TenantIndex(ctx, tenantID)
				return err
			})
		}
		if i != nil {
			level.Info(p.logger).Log("msg", "seeding cold tenant index build from last published index",
				"tenant", tenantID, "metas", len(i.Meta), "compactedMetas", len(i.CompactedMeta), "createdAt", i.CreatedAt)

			seed = New()
			seeded = true
			// no-compact flags are re-derived from the bucket listing in pollTenantBlocks
			seed.ApplyPollResults(PerTenant{tenantID: i.Meta}, PerTenantCompacted{tenantID: i.CompactedMeta}, PerTenantNoCompact{})
		}
		// any error (no index published yet, malformed, etc.) leaves seed == previous,
		// i.e. still empty, and we fall through to a full poll exactly as before.
	}

	buildStart := time.Now()
	defer func() {
		metricTenantIndexBuildDuration.WithLabelValues(tenantID).Observe(time.Since(buildStart).Seconds())
	}()
	blocklist, compactedBlocklist, noCompactBlocklist, err := p.pollTenantBlocksFrom(derivedCtx, tenantID, seed, !seeded)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to poll tenant blocks: %w", err)
	}

	// everything is happy, write this tenant index
	level.Info(p.logger).Log("msg", "writing tenant index", "tenant", tenantID, "metas", len(blocklist), "compactedMetas", len(compactedBlocklist), "noCompact", len(noCompactBlocklist))
	err = p.retryThrottled(ctx, operationWriteIndex, func(ctx context.Context) error {
		return p.writer.WriteTenantIndex(ctx, tenantID, blocklist, compactedBlocklist, noCompactBlocklist)
	})
	if err != nil {
		metricTenantIndexErrors.WithLabelValues(tenantID).Inc()
		level.Error(p.logger).Log("msg", "failed to write tenant index", "tenant", tenantID, "err", err)
		// Return the failure so the builder does not report a fresh index that
		// was never stored; the age gauge keeps growing until a write succeeds.
		return nil, nil, nil, fmt.Errorf("failed to write tenant index: %w", err)
	}

	if len(blocklist) == 0 && len(compactedBlocklist) == 0 {
		err := p.deleteTenant(ctx, tenantID)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to delete tenant: %w", err)
		}
	}

	metricTenantIndexAgeSeconds.WithLabelValues(tenantID).Set(0)

	return blocklist, compactedBlocklist, noCompactBlocklist, nil
}

func (p *Poller) pollTenantBlocks(
	ctx context.Context,
	tenantID string,
	previous *List,
) ([]*backend.BlockMeta, []*backend.CompactedBlockMeta, []backend.UUID, error) {
	return p.pollTenantBlocksFrom(ctx, tenantID, previous, true)
}

// pollTenantBlocksFrom polls the tenant's blocks, reusing metas from previous for blocks it
// already knows. previousIsRecent says whether previous is this process's own state from the
// last poll (true), or a seed such as a published tenant index that may be arbitrarily old
// (false).
func (p *Poller) pollTenantBlocksFrom(
	ctx context.Context,
	tenantID string,
	previous *List,
	previousIsRecent bool,
) (_ []*backend.BlockMeta, _ []*backend.CompactedBlockMeta, _ []backend.UUID, err error) {
	derivedCtx, span := tracer.Start(ctx, "Poller.pollTenantBlocks")
	defer tracing.EndSpan(span, &err)

	currentBlockIDs, currentCompactedBlockIDs, noCompactBlockIDs, err := p.reader.Blocks(derivedCtx, tenantID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed listing tenant blocks: %w", err)
	}

	var (
		metas                 = previous.Metas(tenantID)
		compactedMetas        = previous.CompactedMetas(tenantID)
		mm                    = make(map[backend.UUID]*backend.BlockMeta, len(metas))
		cm                    = make(map[backend.UUID]*backend.CompactedBlockMeta, len(compactedMetas))
		newBlockList          = make([]*backend.BlockMeta, 0, len(currentBlockIDs))
		newCompactedBlocklist = make([]*backend.CompactedBlockMeta, 0, len(currentCompactedBlockIDs))
		unknownBlockIDs       = make(map[uuid.UUID]bool, 1000)
	)

	span.SetAttributes(attribute.Int("metas", len(metas)))
	span.SetAttributes(attribute.Int("compactedMetas", len(compactedMetas)))

	for _, i := range metas {
		mm[i.BlockID] = i
	}

	for _, i := range compactedMetas {
		cm[i.BlockID] = i
	}

	// The boolean here to track if we know the block has been compacted
	for _, blockID := range currentBlockIDs {
		// if we already have this block id in our previous list, use the existing data.
		if v, ok := mm[backend.UUID(blockID)]; ok {
			newBlockList = append(newBlockList, v)
			continue
		}
		unknownBlockIDs[blockID] = false

	}

	for _, blockID := range currentCompactedBlockIDs {
		// if we already have this block id in our previous compacted list, use the existing data.
		if v, ok := cm[backend.UUID(blockID)]; ok {
			newCompactedBlocklist = append(newCompactedBlocklist, v)
			continue
		}

		// If we previously had this block as a live block, we already have all BlockMeta content.
		// meta.compacted.json is a copy of meta.json, so the content is identical. Use time.Now()
		// for CompactedTime — it's within one polling interval of the actual compaction time,
		// which is acceptable for current consumers of CompactedTime, including deletion cutoffs
		// in retention.go and deciding whether compacted blocks are included in backend searches.
		// That only holds when previous is our own state from the last poll. A seed such as a
		// published tenant index can be much older, so fetch the real compacted meta instead.
		if v, ok := mm[backend.UUID(blockID)]; ok && previousIsRecent {
			newCompactedBlocklist = append(newCompactedBlocklist, &backend.CompactedBlockMeta{
				BlockMeta:     *v,
				CompactedTime: time.Now(),
			})
			continue
		}

		unknownBlockIDs[blockID] = true
	}

	newM, newCm, skipped, err := p.pollUnknown(derivedCtx, unknownBlockIDs, tenantID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed reading unknown blocks: %w", err)
	}

	newBlockList = append(newBlockList, newM...)
	newCompactedBlocklist = append(newCompactedBlocklist, newCm...)

	// Skipping every block points at the backend, not at the blocks. Fail the tenant so it is not
	// treated as empty, which would delete its tenant index and may allow empty tenant deletion.
	if skipped > 0 && len(newBlockList) == 0 && len(newCompactedBlocklist) == 0 {
		return nil, nil, nil, fmt.Errorf("skipped all %d blocks with corrupt meta", skipped)
	}

	return newBlockList, newCompactedBlocklist, liveNoCompact(newBlockList, noCompactBlockIDs), nil
}

func (p *Poller) pollUnknown(
	ctx context.Context,
	unknownBlocks map[uuid.UUID]bool,
	tenantID string,
) (_ []*backend.BlockMeta, _ []*backend.CompactedBlockMeta, skipped int, err error) {
	derivedCtx, span := tracer.Start(ctx, "pollUnknown", trace.WithAttributes(
		attribute.Int("unknownBlockIDs", len(unknownBlocks)),
	))
	defer tracing.EndSpan(span, &err)

	var (
		errs                  []error
		mtx                   sync.Mutex
		bg                    = boundedwaitgroup.New(p.cfg.PollConcurrency)
		newBlockList          = make([]*backend.BlockMeta, 0, len(unknownBlocks))
		newCompactedBlocklist = make([]*backend.CompactedBlockMeta, 0, len(unknownBlocks))
	)

	for blockID, compacted := range unknownBlocks {
		// Avoid polling if we've already encountered an error
		mtx.Lock()
		if len(errs) > 0 {
			mtx.Unlock()
			break
		}
		mtx.Unlock()

		bg.Add(1)
		go func(id uuid.UUID, compacted bool) {
			defer bg.Done()

			if p.cfg.PollJitterMs > 0 {
				time.Sleep(time.Duration(rand.Intn(p.cfg.PollJitterMs)) * time.Millisecond)
			}

			m, cm, pollBlockErr := p.pollBlock(derivedCtx, tenantID, id, compacted)
			mtx.Lock()
			defer mtx.Unlock()
			if m != nil {
				newBlockList = append(newBlockList, m)
				return
			}

			if cm != nil {
				newCompactedBlocklist = append(newCompactedBlocklist, cm)
				return
			}

			if errors.Is(pollBlockErr, backend.ErrCorruptMeta) {
				skipped++
				return
			}

			if pollBlockErr != nil {
				errs = append(errs, pollBlockErr)
			}
		}(blockID, compacted)
	}

	bg.Wait()

	if len(errs) > 0 {
		metricTenantIndexErrors.WithLabelValues(tenantID).Inc()
		err = errors.Join(errs...)

		return nil, nil, 0, err
	}

	return newBlockList, newCompactedBlocklist, skipped, nil
}

func (p *Poller) pollBlock(
	ctx context.Context,
	tenantID string,
	blockID uuid.UUID,
	compacted bool,
) (_ *backend.BlockMeta, _ *backend.CompactedBlockMeta, err error) {
	derivedCtx, span := tracer.Start(ctx, "Poller.pollBlock")
	defer tracing.EndSpan(span, &err)

	span.SetAttributes(attribute.String("tenant", tenantID))
	span.SetAttributes(attribute.String("block", blockID.String()))

	var blockMeta *backend.BlockMeta
	var compactedBlockMeta *backend.CompactedBlockMeta

	if !compacted {
		err = p.retryThrottled(derivedCtx, operationReadMeta, func(ctx context.Context) (err error) {
			blockMeta, err = p.reader.BlockMeta(ctx, blockID, tenantID)
			return err
		})
	}
	// if the normal meta doesn't exist maybe it's compacted.
	if errors.Is(err, backend.ErrDoesNotExist) || compacted {
		blockMeta = nil
		err = p.retryThrottled(derivedCtx, operationReadMeta, func(context.Context) (err error) {
			compactedBlockMeta, err = p.compactor.CompactedBlockMeta(blockID, tenantID)
			return err
		})
	}

	// blocks in intermediate states may not have a compacted or normal block meta.
	//   this is not necessarily an error, just bail out
	if errors.Is(err, backend.ErrDoesNotExist) {
		return nil, nil, nil
	}

	// a block with an undecodable meta is skipped, so one bad block can't hide the rest of the tenant.
	if errors.Is(err, backend.ErrCorruptMeta) {
		metricCorruptBlockMeta.WithLabelValues(tenantID).Inc()
		level.Warn(p.logger).Log("msg", "skipping block with corrupt meta", "tenant", tenantID, "block", blockID, "err", err)
		return nil, nil, err
	}

	if err != nil {
		return nil, nil, err
	}

	return blockMeta, compactedBlockMeta, nil
}

// liveNoCompact returns the IDs of the live blocks that have a nocompact flag. A flag
// without a live block, such as one written before meta.json, is dropped.
func liveNoCompact(metas []*backend.BlockMeta, noCompactBlockIDs []uuid.UUID) []backend.UUID {
	if len(noCompactBlockIDs) == 0 {
		return nil
	}

	live := make(map[backend.UUID]struct{}, len(metas))
	for _, m := range metas {
		live[m.BlockID] = struct{}{}
	}

	var out []backend.UUID
	for _, id := range noCompactBlockIDs {
		if _, ok := live[backend.UUID(id)]; ok {
			out = append(out, backend.UUID(id))
		}
	}
	return out
}

// tenantIndexBuilder returns true if this poller owns this tenant
func (p *Poller) tenantIndexBuilder(tenant string) bool {
	for i := 0; i < p.cfg.TenantIndexBuilders; i++ {
		job := jobPrefix + strconv.Itoa(i) + "-" + tenant
		if p.sharder.Owns(job) {
			return true
		}
	}

	return false
}

func (p *Poller) tenantIndexPollError(idx *backend.TenantIndex, err error) error {
	if err != nil {
		return err
	}

	if p.cfg.StaleTenantIndex != 0 && time.Since(idx.CreatedAt) > p.cfg.StaleTenantIndex {
		return fmt.Errorf("tenant index created at %s is stale", idx.CreatedAt)
	}

	return nil
}

// deleteTenant will delete all of a tenant's objects if there is not a tenant index present.
func (p *Poller) deleteTenant(ctx context.Context, tenantID string) error {
	// If we have not enabled empty tenant deletion, do nothing.
	if !p.cfg.EmptyTenantDeletionEnabled {
		return nil
	}

	level.Info(p.logger).Log("msg", "deleting tenant", "tenant", tenantID)

	if p.cfg.EmptyTenantDeletionAge == 0 {
		return fmt.Errorf("empty tenant deletion age must be greater than 0")
	}

	var (
		foundObjects  []string
		recentObjects int
	)
	err := p.reader.Find(ctx, backend.KeyPath{tenantID}, func(opts backend.FindMatch) {
		level.Info(p.logger).Log("msg", "checking object for deletion", "object", opts.Key, "modified", opts.Modified)

		if time.Since(opts.Modified) > p.cfg.EmptyTenantDeletionAge {
			foundObjects = append(foundObjects, opts.Key)
		} else {
			recentObjects++
		}
	})
	if err != nil {
		return err
	}

	// do nothing if there are recent objects for this tenant.
	if recentObjects > 0 {
		return nil
	}

	// do nothing if the tenant index has appeared.
	_, err = p.reader.TenantIndex(ctx, tenantID)
	// If we have any error other than that which indicates that the tenant index
	// call was made successfully, and that it does not exist, do nothing.  Only
	// proceed if we know that the index does not exist.
	if !errors.Is(err, backend.ErrDoesNotExist) {
		return nil
	}

	for _, object := range foundObjects {
		dir, name := path.Split(object)
		level.Info(p.logger).Log("msg", "deleting", "tenant", tenantID, "object", object)
		err = p.writer.Delete(ctx, name, backend.KeyPath{dir})
		if err != nil {
			return err
		}
	}

	return nil
}

type backendMetaMetrics struct {
	blockMetaTotalObjects              int
	compactedBlockMetaTotalObjects     int
	blockMetaTotalBytes                uint64
	compactedBlockMetaTotalBytes       uint64
	blockMetaTotalBloomShards          uint64
	compactedBlockMetaTotalBloomShards uint64
}

func sumTotalBackendMetaMetrics(
	blockMeta []*backend.BlockMeta,
	compactedBlockMeta []*backend.CompactedBlockMeta,
) backendMetaMetrics {
	var sumTotalObjectsBM int
	var sumTotalObjectsCBM int
	var sumTotalBytesBM uint64
	var sumTotalBytesCBM uint64
	var sumTotalBloomShardsBM uint64
	var sumTotalBloomShardsCBM uint64

	for _, bm := range blockMeta {
		sumTotalObjectsBM += int(bm.TotalObjects)
		sumTotalBytesBM += bm.Size_
		sumTotalBloomShardsBM += uint64(bm.BloomShardCount)
	}

	for _, cbm := range compactedBlockMeta {
		sumTotalObjectsCBM += int(cbm.TotalObjects)
		sumTotalBytesCBM += cbm.Size_
		sumTotalBloomShardsCBM += uint64(cbm.BloomShardCount)
	}

	return backendMetaMetrics{
		blockMetaTotalObjects:              sumTotalObjectsBM,
		compactedBlockMetaTotalObjects:     sumTotalObjectsCBM,
		blockMetaTotalBytes:                sumTotalBytesBM,
		compactedBlockMetaTotalBytes:       sumTotalBytesCBM,
		blockMetaTotalBloomShards:          sumTotalBloomShardsBM,
		compactedBlockMetaTotalBloomShards: sumTotalBloomShardsCBM,
	}
}
