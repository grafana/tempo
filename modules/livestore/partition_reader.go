package livestore

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/backoff"
	"github.com/grafana/dskit/multierror"
	"github.com/grafana/dskit/services"
	"github.com/grafana/tempo/v3/pkg/ingest"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/plugin/kprom"
)

type recordIter interface {
	Next() *kgo.Record
	Done() bool
}

type consumeFn func(context.Context, recordIter, time.Time) (*kadm.Offset, error)

type PartitionReader struct {
	services.Service

	partitionID   int32
	consumerGroup string
	topic         string

	client *kgo.Client
	adm    *kadm.Client

	lookbackPeriod    time.Duration
	commitInterval    time.Duration
	forceFromLookback bool
	wg                sync.WaitGroup
	offsetWatermark   atomic.Pointer[kadm.Offset]
	lag               atomic.Int64

	consume consumeFn
	metrics partitionReaderMetrics

	logger log.Logger
}

func NewPartitionReaderForPusher(client *kgo.Client, partitionID int32, cfg ingest.KafkaConfig, commitInterval time.Duration, lookbackPeriod time.Duration, forceFromLookback bool, consume consumeFn, logger log.Logger, reg prometheus.Registerer) (*PartitionReader, error) {
	metrics := newPartitionReaderMetrics(partitionID, reg)
	return newPartitionReader(client, partitionID, cfg, commitInterval, lookbackPeriod, forceFromLookback, consume, logger, metrics)
}

func newPartitionReader(client *kgo.Client, partitionID int32, cfg ingest.KafkaConfig, commitInterval time.Duration, lookbackPeriod time.Duration, forceFromLookback bool, consume consumeFn, logger log.Logger, metrics partitionReaderMetrics) (*PartitionReader, error) {
	r := &PartitionReader{
		partitionID:       partitionID,
		consumerGroup:     cfg.ConsumerGroup,
		topic:             cfg.Topic,
		client:            client,
		adm:               kadm.NewClient(client),
		lookbackPeriod:    lookbackPeriod,
		commitInterval:    commitInterval,
		forceFromLookback: forceFromLookback,
		consume:           consume,
		metrics:           metrics,
		logger:            log.With(logger, "partition", partitionID),
	}
	r.lag.Store(-1)
	r.Service = services.NewBasicService(r.start, r.running, r.stop)
	return r, nil
}

func (r *PartitionReader) start(context.Context) error {
	return nil
}

func (r *PartitionReader) running(ctx context.Context) error {
	offset, err := r.fetchLastCommittedOffsetWithRetries(ctx)
	if err != nil {
		// Shutdown can cancel the reader before the initial offset lookup completes.
		// Treat that as a clean stop instead of failing the service.
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("failed to fetch last committed offset: %w", err)
	}

	// Fetch end offset to calculate initial lag before entering poll loop.
	// Ensures we have data even if PollFetches blocks due to empty partition
	if endOffsets, err := r.adm.ListEndOffsets(ctx, r.topic); err == nil {
		if endOffset, found := endOffsets.Lookup(r.topic, r.partitionID); found && endOffset.Err == nil {
			// Get the committed offset value
			committedAt := offset.EpochOffset().Offset
			if committedAt >= 0 {
				lag := endOffset.Offset - committedAt
				if lag < 0 {
					lag = 0
				}
				r.lag.Store(lag)
				level.Debug(r.logger).Log("msg", "initial lag calculated", "lag", lag, "committed", committedAt, "end", endOffset.Offset)
			}
		}
	}

	r.client.AddConsumePartitions(map[string]map[int32]kgo.Offset{r.topic: {r.partitionID: offset}})
	defer r.client.RemoveConsumePartitions(map[string][]int32{r.topic: {r.partitionID}})

	r.wg.Go(func() { r.commitLoop(ctx) })
	r.metrics.ownedPartition.WithLabelValues(strconv.Itoa(int(r.partitionID)), r.consumerGroup).Set(1)

	for ctx.Err() == nil {
		fetches := r.client.PollFetches(ctx)
		if errors.Is(fetches.Err(), context.Canceled) {
			return nil
		}
		r.processFetches(ctx, fetches)
	}

	return nil
}

// processFetches logs fetch errors and consumes the fetched records.
// A poll can return an error, such as kgo.ErrDataLoss, together with valid
// records. The fetch position has already moved past those records, so
// skipping them would lose them once a later offset is committed.
func (r *PartitionReader) processFetches(ctx context.Context, fetches kgo.Fetches) {
	if fetches.Err() != nil {
		err := collectFetchErrs(fetches)
		level.Error(r.logger).Log("msg", "encountered error while fetching", "err", err)
		if fetches.Empty() {
			return
		}
	}

	r.recordFetchesMetrics(fetches)
	offset, consumptionErr := r.consume(ctx, fetches.RecordIter(), time.Now())
	if consumptionErr != nil {
		// TODO abort ingesting & back off if it's a server error, ignore error if it's a client error
		level.Error(r.logger).Log("msg", "encountered error processing records; skipping", "err", consumptionErr)
	}
	if offset != nil {
		r.storeOffsetForCommit(ctx, offset)
	}

	// Calculate lag as the difference between the high watermark and
	// the last successfully processed (committed) offset.
	for _, fetch := range fetches {
		for _, topic := range fetch.Topics {
			for _, partition := range topic.Partitions {
				// A partition with only an error has no high watermark to compare against.
				if partition.Err != nil && len(partition.Records) == 0 {
					continue
				}
				owm := r.offsetWatermark.Load()
				// if we had consumption error and no last offset registered, we cannot determine lag
				if owm == nil && consumptionErr != nil {
					continue
				}
				var committedOffset int64
				var lag int64
				if owm != nil {
					committedOffset = owm.At
					lag = partition.HighWatermark - committedOffset
					if lag < 0 {
						lag = 0
					}
				} // else offset is not yet set due to no new records, therefore lag is 0
				r.lag.Store(lag)
			}
		}
	}
}

func (r *PartitionReader) storeOffsetForCommit(ctx context.Context, offset *kadm.Offset) {
	if r.commitInterval == 0 { // Sync commits
		if err := r.commitOffset(ctx, *offset); err != nil {
			level.Error(r.logger).Log("msg", "failed to commit offset", "offset", offset, "err", err)
		}
	}

	r.offsetWatermark.Store(offset)
}

func (r *PartitionReader) stop(error) error {
	level.Info(r.logger).Log("msg", "stopping partition reader")

	r.metrics.ownedPartition.WithLabelValues(strconv.Itoa(int(r.partitionID)), r.consumerGroup).Set(0)

	r.wg.Wait()

	r.client.Close()

	return nil
}

func (r *PartitionReader) commitLoop(ctx context.Context) {
	if r.commitInterval == 0 { // Sync commits
		return
	}

	t := time.NewTicker(r.commitInterval)
	defer t.Stop()

	var lastCommittedOffset kadm.Offset

	for {
		select {
		case <-ctx.Done():
			// Commit one last time before shutting down
			func() {
				// Detach context with a deadline
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(30*time.Second))
				defer cancel()
				r.commitHighWatermark(ctx, lastCommittedOffset)
			}()
			return
		case <-t.C:
			lastCommittedOffset = r.commitHighWatermark(ctx, lastCommittedOffset)
		}
	}
}

func collectFetchErrs(fetches kgo.Fetches) (_ error) {
	mErr := multierror.New()
	fetches.EachError(func(_ string, _ int32, err error) {
		// kgo advises to "restart" the kafka client if the returned error is a kerr.Error.
		// Recreating the client would cause duplicate metrics registration, so we don't do it for now.
		mErr.Add(err)
	})
	return mErr.Err()
}

func (r *PartitionReader) recordFetchesMetrics(fetches kgo.Fetches) {
	var (
		now        = time.Now()
		numRecords = 0
	)

	fetches.EachRecord(func(record *kgo.Record) {
		numRecords++
		r.metrics.receiveDelay.Observe(now.Sub(record.Timestamp).Seconds())
	})

	r.metrics.recordsPerFetch.Observe(float64(numRecords))
}

func (r *PartitionReader) fetchLastCommittedOffsetWithRetries(ctx context.Context) (offset kgo.Offset, err error) {
	retry := backoff.New(ctx, backoff.Config{
		MinBackoff: 100 * time.Millisecond,
		MaxBackoff: 2 * time.Second,
		MaxRetries: 10,
	})

	for retry.Ongoing() {
		offset, err = r.fetchLastCommittedOffset(ctx)
		if err == nil {
			return offset, nil
		}

		level.Warn(r.logger).Log("msg", "failed to fetch last committed offset", "err", err)
		retry.Wait()
	}

	// Handle the case the context was canceled before the first attempt.
	if err == nil {
		err = retry.Err()
	}

	return offset, err
}

func (r *PartitionReader) fetchLastCommittedOffset(ctx context.Context) (kgo.Offset, error) {
	offsets, err := r.adm.FetchOffsets(ctx, r.consumerGroup)
	if errors.Is(err, kerr.UnknownTopicOrPartition) {
		// In case we are booting up for the first time ever against this topic.
		return kgo.NewOffset().AtStart(), nil
	}
	if err != nil {
		return kgo.NewOffset(), fmt.Errorf("unable to fetch group offsets: %w", err)
	}
	offset, found := offsets.Lookup(r.topic, r.partitionID)
	if !found || r.forceFromLookback {
		if r.forceFromLookback && found {
			level.Info(r.logger).Log("msg", "ignoring committed offset due to missing local data, using lookback period",
				"lookback", r.lookbackPeriod, "committed_offset", offset.At)
		}
		if r.lookbackPeriod == 0 {
			return kgo.NewOffset().AtEnd(), nil
		}
		return r.lookbackOffset(ctx)
	}
	return r.cutoffOffset(ctx, offset)
}

// lookbackOffset returns offset value of the first record whose timestamp is at or after the lookback period
//
// It is added as a workaround for the problem that
// kgo.NewOffset().AfterMilli() returns offset value as timestamp
// which can lead to wrong lag calculation in live-store
func (r *PartitionReader) lookbackOffset(ctx context.Context) (kgo.Offset, error) {
	millis := time.Now().Add(-r.lookbackPeriod).UnixMilli()
	client := ingest.NewPartitionOffsetClient(r.client, r.topic)
	partitions := []int32{r.partitionID}

	// fetch end offset first so a no-match lookup cannot skip concurrent appends.
	ends, err := client.FetchPartitionsLastProducedOffsets(ctx, partitions)
	if err != nil {
		return kgo.NewOffset(), fmt.Errorf("fetch end offset before lookback: %w", err)
	}
	end, found := ends.Lookup(r.topic, r.partitionID)
	if !found || end.Offset < 0 {
		return kgo.NewOffset(), fmt.Errorf("missing valid end offset for partition %d", r.partitionID)
	}

	starts, err := client.FetchPartitionsOffsetsAfterMilli(ctx, millis, partitions)
	if err != nil {
		return kgo.NewOffset(), fmt.Errorf("resolve lookback start offset: %w", err)
	}
	start, found := starts.Lookup(r.topic, r.partitionID)
	if !found || start.Offset < -1 {
		return kgo.NewOffset(), fmt.Errorf("missing valid lookback offset for partition %d", r.partitionID)
	}

	// no new records have been produced since the lookback period, use latest offset
	if start.Offset == -1 {
		start.Offset = end.Offset
	}
	return kgo.NewOffset().At(start.Offset), nil
}

func (r *PartitionReader) cutoffOffset(ctx context.Context, offset kadm.OffsetResponse) (kgo.Offset, error) {
	offsets, err := r.adm.ListOffsetsAfterMilli(ctx, time.Now().Add(-r.lookbackPeriod).UnixMilli(), r.topic)
	if err != nil {
		return kgo.NewOffset(), err
	}
	cutoffOffset, found := offsets.Lookup(r.topic, r.partitionID)
	if !found || cutoffOffset.Offset < offset.At {
		return kgo.NewOffset().At(offset.At), nil
	}
	return kgo.NewOffset().At(cutoffOffset.Offset), nil
}

func (r *PartitionReader) commitHighWatermark(ctx context.Context, lastCommittedOffset kadm.Offset) kadm.Offset {
	offset := r.offsetWatermark.Load()
	if offset == nil {
		level.Debug(r.logger).Log("msg", "no offset found for committing offset")
		return lastCommittedOffset
	}

	if lastCommittedOffset.At >= offset.At {
		level.Debug(r.logger).Log("msg", "nothing to commit", "lastCommittedOffset", lastCommittedOffset.At, "offset", offset.At)
		return lastCommittedOffset
	}

	if err := r.commitOffset(ctx, *offset); err != nil {
		level.Error(r.logger).Log("msg", "failed to commit kafka offset", "offset", offset.At, "err", err)
		return lastCommittedOffset
	}

	level.Debug(r.logger).Log("msg", "committed kafka offset", "offset", offset.At, "topic", r.topic, "group", r.consumerGroup)

	return *offset
}

func (r *PartitionReader) commitOffset(ctx context.Context, offset kadm.Offset) error {
	// Use the admin client to commit the offset
	offsets := make(kadm.Offsets)
	offsets.Add(offset)

	_, err := r.adm.CommitOffsets(ctx, r.consumerGroup, offsets)
	return err
}

type partitionReaderMetrics struct {
	receiveDelay    prometheus.Histogram
	recordsPerFetch prometheus.Histogram
	ownedPartition  *prometheus.GaugeVec
	kprom           *kprom.Metrics
}

func newPartitionReaderMetrics(partitionID int32, reg prometheus.Registerer) partitionReaderMetrics {
	factory := promauto.With(reg)

	return partitionReaderMetrics{
		receiveDelay: factory.NewHistogram(prometheus.HistogramOpts{
			Name:                        "tempo_ingest_storage_reader_receive_delay_seconds",
			Help:                        "Delay between producing a record and receiving it in the consumer.",
			NativeHistogramBucketFactor: 1.1,
		}),
		recordsPerFetch: factory.NewHistogram(prometheus.HistogramOpts{
			Name:                        "tempo_ingest_storage_reader_records_per_fetch",
			Help:                        "The number of records received by the consumer in a single fetch operation.",
			Buckets:                     prometheus.ExponentialBuckets(1, 2, 15),
			NativeHistogramBucketFactor: 1.1,
		}),
		ownedPartition: factory.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "tempo",
			Subsystem: "live_store",
			Name:      "partition_owned",
			Help:      "1 if this consumer currently owns the partition.",
		}, []string{"partition", "zone"}),
		kprom: kprom.NewMetrics("tempo_ingest_storage_reader",
			kprom.Registerer(prometheus.WrapRegistererWith(prometheus.Labels{"partition": strconv.Itoa(int(partitionID))}, reg)),
			// Do not export the client ID, because we use it to specify options to the backend.
			kprom.FetchAndProduceDetail(kprom.Batches, kprom.Records, kprom.CompressedBytes, kprom.UncompressedBytes)),
	}
}
