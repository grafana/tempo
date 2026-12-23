package livestore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/services"
	"github.com/grafana/tempo/v3/pkg/ingest"
	"github.com/grafana/tempo/v3/pkg/ingest/testkafka"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"go.uber.org/atomic"
)

const (
	testTopic         = "test-topic"
	testConsumerGroup = "test-consumer-group"
	testPartition     = int32(0)
)

func TestPartitionReaderCommits(t *testing.T) {
	t.Run("sync commits", func(t *testing.T) {
		k, address := testkafka.CreateCluster(t, 1, testTopic)

		kafkaCommits := atomic.NewInt32(0)
		k.ControlKey(kmsg.OffsetCommit, func(kmsg.Request) (kmsg.Response, error, bool) {
			kafkaCommits.Inc()
			return nil, nil, false
		})

		client := testkafka.NewKafkaClient(t, []string{address}, testTopic)
		testkafka.SendReq(t.Context(), t, client, ingest.Encode, testTenantID)

		consumeFn := func(_ context.Context, rs recordIter, _ time.Time) (*kadm.Offset, error) {
			var lastRecord *kgo.Record
			for !rs.Done() {
				lastRecord = rs.Next()
			}
			offset := kadm.NewOffsetFromRecord(lastRecord)
			return &offset, nil
		}

		// commitInterval=0 commits synchronously
		r := defaultPartitionReaderWithCommitInterval(t, address, 0, consumeFn)

		assert.Eventually(t, func() bool { return kafkaCommits.Load() >= 1 }, time.Second*2, 10*time.Millisecond)
		assert.Equal(t, int64(0), r.lag.Load())

		t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), r)) })
	})

	t.Run("async commits", func(t *testing.T) {
		var asyncCommits atomic.Int32

		commitInterval := 5 * time.Second

		k, address := testkafka.CreateCluster(t, 1, testTopic)
		k.ControlKey(kmsg.OffsetCommit, func(kmsg.Request) (kmsg.Response, error, bool) {
			asyncCommits.Inc()
			return nil, nil, false
		})

		client := testkafka.NewKafkaClient(t, []string{address}, testTopic)
		testkafka.SendReq(t.Context(), t, client, ingest.Encode, testTenantID)

		consumed := make(chan struct{})
		consumeFn := func(_ context.Context, rs recordIter, _ time.Time) (*kadm.Offset, error) {
			defer close(consumed)
			var lastRecord *kgo.Record
			for !rs.Done() {
				lastRecord = rs.Next()
			}
			offset := kadm.NewOffsetFromRecord(lastRecord)
			return &offset, nil
		}

		r := defaultPartitionReaderWithCommitInterval(t, address, commitInterval, consumeFn)

		<-consumed                                     // Assert that record has been consumed
		assert.Equal(t, asyncCommits.Load(), int32(0)) // Nothing committed

		// Allow several commit intervals for scheduling delays.
		assert.Eventually(t, func() bool { return asyncCommits.Load() >= 1 }, commitInterval*6, 10*time.Millisecond)
		assert.Equal(t, int64(0), r.lag.Load())

		require.NoError(t, services.StopAndAwaitTerminated(context.Background(), r))
	})
}

func TestPartitionReaderLag(t *testing.T) {
	k, address := testkafka.CreateCluster(t, 1, testTopic)

	kafkaCommits := atomic.NewInt32(0)
	k.ControlKey(kmsg.OffsetCommit, func(kmsg.Request) (kmsg.Response, error, bool) {
		kafkaCommits.Inc()
		return nil, nil, false
	})

	var counter int
	consumeFn := func(_ context.Context, rs recordIter, _ time.Time) (*kadm.Offset, error) {
		counter++
		if counter <= 1 { // allow to process one record to store lag
			lastRecord := rs.Next()
			offset := kadm.NewOffsetFromRecord(lastRecord)
			return &offset, nil
		}
		return nil, errors.New("error consuming records")
	}

	// commitInterval=0 commits synchronously
	r := defaultPartitionReaderWithCommitInterval(t, address, 0, consumeFn)

	client := testkafka.NewKafkaClient(t, []string{address}, testTopic)
	records := 10
	for range records {
		testkafka.SendReq(t.Context(), t, client, ingest.Encode, testTenantID)
	}

	time.Sleep(time.Second)
	assert.Equal(t, int32(1), kafkaCommits.Load(), "only one record should be committed")
	assert.Equal(t, int64(records)-1, r.lag.Load(), "only one record should be committed")

	t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), r)) })
}

func TestFetchLastCommittedOffsetForceFromLookback(t *testing.T) {
	lookback := time.Hour

	t.Run("committed offset exists, forceFromLookback=false uses committed offset", func(t *testing.T) {
		_, address := testkafka.CreateCluster(t, 1, testTopic)
		client := testkafka.NewKafkaClient(t, []string{address}, testTopic)

		// Produce a record and commit an offset
		testkafka.SendReq(t.Context(), t, client, ingest.Encode, testTenantID)

		adm := kadm.NewClient(client)
		offsets := make(kadm.Offsets)
		offsets.Add(kadm.Offset{
			Topic:     testTopic,
			Partition: testPartition,
			At:        0,
		})
		_, err := adm.CommitOffsets(t.Context(), testConsumerGroup, offsets)
		require.NoError(t, err)

		l := test.NewTestingLogger(t)
		cfg := ingest.KafkaConfig{}
		flagext.DefaultValues(&cfg)
		cfg.Address = flagext.StringSliceCSV{address}
		cfg.Topic = testTopic
		cfg.ConsumerGroup = testConsumerGroup

		readerClient, err := ingest.NewReaderClient(cfg, ingest.NewReaderClientMetrics(liveStoreServiceName, prometheus.NewRegistry()), l)
		require.NoError(t, err)

		r, err := newPartitionReader(readerClient, testPartition, cfg, 0, lookback, false, nil, l, newPartitionReaderMetrics(testPartition, prometheus.NewRegistry()))
		require.NoError(t, err)

		offset, err := r.fetchLastCommittedOffset(t.Context())
		require.NoError(t, err)

		// Should use committed offset (At(0)), not lookback
		epochOffset := offset.EpochOffset()
		assert.Equal(t, int64(0), epochOffset.Offset)
	})

	t.Run("committed offset exists, forceFromLookback=true ignores committed offset", func(t *testing.T) {
		_, address := testkafka.CreateCluster(t, 1, testTopic)
		client := testkafka.NewKafkaClient(t, []string{address}, testTopic)

		const backlog = 1001
		now := time.Now()
		require.NoError(t, client.ProduceSync(t.Context(), &kgo.Record{
			Topic:     testTopic,
			Timestamp: now.Add(-2 * lookback),
		}).FirstErr())
		records := make([]*kgo.Record, backlog)
		for i := range records {
			records[i] = &kgo.Record{Topic: testTopic, Timestamp: now}
		}
		require.NoError(t, client.ProduceSync(t.Context(), records...).FirstErr())

		adm := kadm.NewClient(client)
		offsets := make(kadm.Offsets)
		offsets.Add(kadm.Offset{
			Topic:     testTopic,
			Partition: testPartition,
			At:        0,
		})
		_, err := adm.CommitOffsets(t.Context(), testConsumerGroup, offsets)
		require.NoError(t, err)

		l := test.NewTestingLogger(t)
		cfg := ingest.KafkaConfig{}
		flagext.DefaultValues(&cfg)
		cfg.Address = flagext.StringSliceCSV{address}
		cfg.Topic = testTopic
		cfg.ConsumerGroup = testConsumerGroup

		readerClient, err := ingest.NewReaderClient(cfg, ingest.NewReaderClientMetrics(liveStoreServiceName, prometheus.NewRegistry()), l)
		require.NoError(t, err)

		firstFetch := make(chan int64, 1)
		release := make(chan struct{})
		first := true
		consume := func(ctx context.Context, rs recordIter, _ time.Time) (*kadm.Offset, error) {
			record := rs.Next()
			if first {
				first = false
				firstFetch <- record.Offset
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			for !rs.Done() {
				record = rs.Next()
			}
			offset := kadm.NewOffsetFromRecord(record)
			return &offset, nil
		}
		r, err := newPartitionReader(readerClient, testPartition, cfg, time.Second, lookback, true, consume, l, newPartitionReaderMetrics(testPartition, prometheus.NewRegistry()))
		require.NoError(t, err)
		require.NoError(t, services.StartAndAwaitRunning(t.Context(), r))
		t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), r)) })

		select {
		case offset := <-firstFetch:
			require.Equal(t, int64(1), offset, "replay must skip the record before the lookback")
		case <-time.After(5 * time.Second):
			t.Fatal("reader never fetched the lookback backlog")
		}
		require.Equal(t, int64(backlog), r.lag.Load(), "startup lag before consumption")

		close(release)
		require.Eventually(t, func() bool { return r.lag.Load() == 0 }, 5*time.Second, 10*time.Millisecond)
	})

	t.Run("no committed offset and no lookback match uses the sampled end", func(t *testing.T) {
		_, address := testkafka.CreateCluster(t, 1, testTopic)
		client := testkafka.NewKafkaClient(t, []string{address}, testTopic)
		require.NoError(t, client.ProduceSync(t.Context(), &kgo.Record{
			Topic:     testTopic,
			Timestamp: time.Now().Add(-2 * lookback),
		}).FirstErr())

		l := test.NewTestingLogger(t)
		cfg := ingest.KafkaConfig{}
		flagext.DefaultValues(&cfg)
		cfg.Address = flagext.StringSliceCSV{address}
		cfg.Topic = testTopic
		cfg.ConsumerGroup = testConsumerGroup

		readerClient, err := ingest.NewReaderClient(cfg, ingest.NewReaderClientMetrics(liveStoreServiceName, prometheus.NewRegistry()), l)
		require.NoError(t, err)

		t.Cleanup(readerClient.Close)
		r, err := newPartitionReader(readerClient, testPartition, cfg, 0, lookback, false, nil, l, newPartitionReaderMetrics(testPartition, prometheus.NewRegistry()))
		require.NoError(t, err)

		offset, err := r.fetchLastCommittedOffset(t.Context())
		require.NoError(t, err)

		assert.Equal(t, int64(1), offset.EpochOffset().Offset, "skip the record before the lookback")
	})
}

func defaultPartitionReaderWithCommitInterval(t *testing.T, address string, commitInterval time.Duration, consume consumeFn) *PartitionReader {
	l := test.NewTestingLogger(t)

	cfg := ingest.KafkaConfig{}
	flagext.DefaultValues(&cfg)
	cfg.Address = flagext.StringSliceCSV{address}
	cfg.Topic = testTopic
	cfg.ConsumerGroup = testConsumerGroup

	client, err := ingest.NewReaderClient(
		cfg,
		ingest.NewReaderClientMetrics(liveStoreServiceName, prometheus.NewRegistry()),
		l,
	)
	require.NoError(t, err)

	r, err := newPartitionReader(client, 0, cfg, commitInterval, time.Hour, false, consume, l, newPartitionReaderMetrics(testPartition, prometheus.NewRegistry()))
	require.NoError(t, err)

	err = services.StartAndAwaitRunning(t.Context(), r)
	require.NoError(t, err)

	return r
}

func TestProcessFetches_KeepsRecordsOnFetchError(t *testing.T) {
	var (
		consumeCalls int
		consumed     []int64
	)
	consumeFn := func(_ context.Context, rs recordIter, _ time.Time) (*kadm.Offset, error) {
		consumeCalls++
		var last *kgo.Record
		for !rs.Done() {
			last = rs.Next()
			consumed = append(consumed, last.Offset)
		}
		if last == nil {
			return nil, nil
		}
		offset := kadm.NewOffsetFromRecord(last)
		return &offset, nil
	}

	cfg := ingest.KafkaConfig{Topic: testTopic, ConsumerGroup: testConsumerGroup}
	// A non-zero commit interval stores the offset for the commit loop instead of committing it.
	r, err := newPartitionReader(nil, testPartition, cfg, time.Minute, time.Hour, false, consumeFn, test.NewTestingLogger(t), newPartitionReaderMetrics(testPartition, prometheus.NewRegistry()))
	require.NoError(t, err)

	recordsPerFetchSamples := func() uint64 {
		m := &dto.Metric{}
		require.NoError(t, r.metrics.recordsPerFetch.Write(m))
		return m.GetHistogram().GetSampleCount()
	}

	// An error-only poll is skipped: no consume call, no metrics, and the lag stays unset.
	r.processFetches(t.Context(), kgo.Fetches{{Topics: []kgo.FetchTopic{{
		Topic:      testTopic,
		Partitions: []kgo.FetchPartition{{Partition: testPartition, Err: errors.New("fetch failed")}},
	}}}})
	require.Zero(t, consumeCalls)
	require.Zero(t, recordsPerFetchSamples())
	require.Nil(t, r.offsetWatermark.Load())
	require.Equal(t, int64(-1), r.lag.Load())

	// A poll that reports data loss together with valid records from the same partition.
	r.processFetches(t.Context(), kgo.Fetches{{Topics: []kgo.FetchTopic{{
		Topic: testTopic,
		Partitions: []kgo.FetchPartition{{
			Partition:     testPartition,
			Err:           &kgo.ErrDataLoss{Topic: testTopic, Partition: testPartition, ConsumedTo: 5, ResetTo: 10},
			HighWatermark: 15,
			Records: []*kgo.Record{
				{Topic: testTopic, Partition: testPartition, Offset: 10},
				{Topic: testTopic, Partition: testPartition, Offset: 11},
			},
		}},
	}}}})

	require.Equal(t, 1, consumeCalls)
	require.Equal(t, uint64(1), recordsPerFetchSamples())
	require.Equal(t, []int64{10, 11}, consumed)
	offset := r.offsetWatermark.Load()
	require.NotNil(t, offset)
	require.Equal(t, int64(12), offset.At)
	require.Equal(t, int64(3), r.lag.Load())
}
