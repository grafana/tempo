package livestore

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/dskit/services"
	"github.com/grafana/tempo/v3/modules/overrides"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	util_log "github.com/grafana/tempo/v3/pkg/util/log"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

func instanceWithPushLimits(t *testing.T, maxBytesPerTrace int, maxLiveTraces int) (*instance, *LiveStore) {
	instance, ls := defaultInstance(t)
	limits, err := overrides.NewOverrides(overrides.Config{
		Defaults: overrides.Overrides{
			Global: overrides.GlobalOverrides{
				MaxBytesPerTrace: maxBytesPerTrace,
			},
			Ingestion: overrides.IngestionOverrides{
				MaxLocalTracesPerUser: maxLiveTraces,
			},
		},
	}, nil, prometheus.DefaultRegisterer)
	require.NoError(t, err)
	instance.overrides = limits

	return instance, ls
}

func pushTrace(ctx context.Context, t *testing.T, instance *instance, tr *tempopb.Trace, id []byte) {
	b, err := tr.Marshal()
	require.NoError(t, err)
	req := &tempopb.PushBytesRequest{
		Traces: []tempopb.PreallocBytes{{Slice: b}},
		Ids:    [][]byte{id},
	}
	instance.pushBytes(ctx, time.Now(), req)
}

func TestInstanceCreatesHeadBlockLazily(t *testing.T) {
	inst, ls := defaultInstance(t)
	require.Nil(t, inst.blocks.Load().headBlock)

	// An idle instance can be queried and flushed without creating a WAL writer.
	id := test.ValidTraceID(nil)
	response, err := inst.FindByTraceID(t.Context(), id, true)
	require.NoError(t, err)
	require.Nil(t, response.Trace)
	ls.cutOneInstanceToWal(t.Context(), inst, true)
	require.Nil(t, inst.blocks.Load().headBlock)
	require.Empty(t, inst.blocks.Load().walBlocks)
	require.Nil(t, inst.toFlush)

	for range 2 {
		id = test.ValidTraceID(nil)
		trace := test.MakeTrace(1, id)
		pushTrace(t.Context(), t, inst, trace, id)
		require.Nil(t, inst.blocks.Load().headBlock)
		requireTraceInLiveStore(t, ls, id, trace)

		drained, err := inst.cutIdleTraces(t.Context(), false)
		require.NoError(t, err)
		require.True(t, drained)
		require.NotNil(t, inst.blocks.Load().headBlock)
		require.Zero(t, inst.blocks.Load().headBlock.DataLength())
		require.Equal(t, uint64(1), inst.liveTraces.Len())
		require.Nil(t, inst.toFlush)
		requireTraceInLiveStore(t, ls, id, trace)

		drained, err = inst.cutIdleTraces(t.Context(), true)
		require.NoError(t, err)
		require.True(t, drained)
		require.NotNil(t, inst.blocks.Load().headBlock)
		requireTraceInLiveStore(t, ls, id, trace)

		blockID, err := inst.cutBlocks(t.Context(), true)
		require.NoError(t, err)
		require.NotEqual(t, uuid.Nil, blockID)
		require.Nil(t, inst.blocks.Load().headBlock)
		requireTraceInLiveStore(t, ls, id, trace)

		block, err := inst.completeBlock(t.Context(), blockID)
		require.NoError(t, err)
		require.NotNil(t, block)
		require.Nil(t, inst.blocks.Load().headBlock)
		requireTraceInLiveStore(t, ls, id, trace)
	}

	require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
}

func TestHeadBlockCreationFailureRetainsLiveTraces(t *testing.T) {
	for _, afterCut := range []bool{false, true} {
		name := "first block"
		if afterCut {
			name = "after block cut"
		}
		t.Run(name, func(t *testing.T) {
			inst, ls := defaultInstance(t)
			if afterCut {
				id := test.ValidTraceID(nil)
				pushTrace(t.Context(), t, inst, test.MakeTrace(1, id), id)
				ls.cutOneInstanceToWal(t.Context(), inst, true)
			}
			traces, ids := pushTracesToInstance(t, inst, 2)
			liveBytes := inst.liveTraces.Size()
			restore := blockWALCreation(t, ls)

			drained, err := inst.cutIdleTraces(t.Context(), true)
			require.Error(t, err)
			require.False(t, drained)
			require.Nil(t, inst.blocks.Load().headBlock)
			require.Equal(t, uint64(2), inst.liveTraces.Len())
			require.Equal(t, liveBytes, inst.liveTraces.Size())
			require.Nil(t, inst.toFlush)
			for j, id := range ids {
				requireTraceInLiveStore(t, ls, id, traces[j])
			}

			restore()
			ls.cutOneInstanceToWal(t.Context(), inst, true)
			for j, id := range ids {
				requireTraceInLiveStore(t, ls, id, traces[j])
			}
			require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
		})
	}
}

func TestHeadBlockCreationFailureRetainsPendingTraces(t *testing.T) {
	inst, ls := defaultInstance(t)
	inst.Cfg.MaxBlockBytes = 1
	ids := [][]byte{
		test.ValidTraceID([]byte{4}),
		test.ValidTraceID([]byte{2}),
		test.ValidTraceID([]byte{3}),
	}
	traces := make([]*tempopb.Trace, 0, len(ids))
	for _, id := range ids {
		trace := test.MakeTrace(1, id)
		traces = append(traces, trace)
		pushTrace(t.Context(), t, inst, trace, id)
	}

	drained, err := inst.cutIdleTraces(t.Context(), true)
	require.NoError(t, err)
	require.False(t, drained)
	require.Zero(t, inst.liveTraces.Len())
	require.Len(t, inst.toFlush, 2)
	require.Equal(t, ids[2], inst.toFlush[0].ID)
	require.Equal(t, ids[0], inst.toFlush[1].ID)
	pending := inst.toFlush
	nextTrace, lastTrace := pending[0], pending[1]
	_, err = inst.cutBlocks(t.Context(), true)
	require.NoError(t, err)

	restore := blockWALCreation(t, ls)
	drained, err = inst.cutIdleTraces(t.Context(), true)
	require.Error(t, err)
	require.False(t, drained)
	require.Len(t, inst.toFlush, 2)
	require.Same(t, nextTrace, inst.toFlush[0])
	require.Same(t, lastTrace, inst.toFlush[1])
	restore()

	// New ingestion must not replace the pending batch, even when its ID sorts first.
	newID := test.ValidTraceID([]byte{1})
	newTrace := test.MakeTrace(1, newID)
	pushTrace(t.Context(), t, inst, newTrace, newID)
	for remaining := 1; remaining >= 0; remaining-- {
		drained, err = inst.cutIdleTraces(t.Context(), true)
		require.NoError(t, err)
		require.False(t, drained)
		require.Len(t, inst.toFlush, remaining)
		require.Equal(t, uint64(1), inst.liveTraces.Len())
		require.Nil(t, pending[1-remaining], "consumed slots must release their trace references")
		if remaining > 0 {
			require.Same(t, lastTrace, inst.toFlush[0])
		} else {
			require.Nil(t, inst.toFlush, "the final pop must release the backing slice")
		}
		_, err = inst.cutBlocks(t.Context(), true)
		require.NoError(t, err)
	}

	ls.cutOneInstanceToWal(t.Context(), inst, true)
	for j, id := range ids {
		requireTraceInLiveStore(t, ls, id, traces[j])
	}
	requireTraceInLiveStore(t, ls, newID, newTrace)
	require.Nil(t, inst.toFlush)
	require.Nil(t, inst.blocks.Load().headBlock)
	require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
}

func TestAppendTraceFailureDiscardsPendingTraces(t *testing.T) {
	inst, ls := defaultInstance(t)
	inst.Cfg.MaxBlockBytes = 1
	pushTracesToInstance(t, inst, 3)
	drained, err := inst.cutIdleTraces(t.Context(), true)
	require.NoError(t, err)
	require.False(t, drained)
	require.Len(t, inst.toFlush, 2)

	head := inst.blocks.Load().headBlock
	appendErr := errors.New("append failed")
	failing := &appendErrorWALBlock{WALBlock: head, err: appendErr}
	inst.blocks.Store(inst.blocks.Load().withHeadBlock(failing))
	drained, err = inst.cutIdleTraces(t.Context(), true)
	require.ErrorIs(t, err, appendErr)
	require.False(t, drained)
	require.Nil(t, inst.toFlush)
	require.Zero(t, inst.liveTraces.Len())
	require.Equal(t, 1, failing.calls)

	// Append failures retain the existing discard behavior rather than retrying the batch.
	drained, err = inst.cutIdleTraces(t.Context(), true)
	require.NoError(t, err)
	require.True(t, drained)
	require.Equal(t, 1, failing.calls)
	inst.blocks.Store(inst.blocks.Load().withHeadBlock(head))
	_, err = inst.cutBlocks(t.Context(), true)
	require.NoError(t, err)

	id := test.ValidTraceID(nil)
	trace := test.MakeTrace(1, id)
	pushTrace(t.Context(), t, inst, trace, id)
	ls.cutOneInstanceToWal(t.Context(), inst, true)
	requireTraceInLiveStore(t, ls, id, trace)
	require.Nil(t, inst.toFlush)
	require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
}

type appendErrorWALBlock struct {
	common.WALBlock
	err   error
	calls int
}

func (b *appendErrorWALBlock) AppendTrace(common.ID, *tempopb.Trace, uint32, uint32, bool) error {
	b.calls++
	return b.err
}

func blockWALCreation(t *testing.T, ls *LiveStore) func() {
	t.Helper()
	blocked := filepath.Join(t.TempDir(), "wal")
	require.NoError(t, os.WriteFile(blocked, nil, 0o600))
	original := ls.cfg.WAL.Filepath
	ls.cfg.WAL.Filepath = blocked
	restore := func() { ls.cfg.WAL.Filepath = original }
	t.Cleanup(restore)
	return restore
}

func TestInstanceRetainsTraceSizeAfterFirstBlockCut(t *testing.T) {
	id := test.ValidTraceID(nil)
	trace := test.MakeTrace(1, id)
	inst, ls := instanceWithPushLimits(t, trace.Size(), 0)
	pushTrace(t.Context(), t, inst, trace, id)

	drained, err := inst.cutIdleTraces(t.Context(), true)
	require.NoError(t, err)
	require.True(t, drained)
	_, err = inst.cutBlocks(t.Context(), true)
	require.NoError(t, err)

	// Allocating the head after ingestion must not advance the trace-size
	// retention boundary and forget the size recorded for the first batch.
	pushTrace(t.Context(), t, inst, trace, id)
	require.Zero(t, inst.liveTraces.Len())

	require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
}

func TestLazyHeadBlockPreservesCutSchedule(t *testing.T) {
	inst, ls := defaultInstance(t)
	inst.lastCutTime = time.Now().Add(-inst.Cfg.MaxBlockDuration)

	id := test.ValidTraceID(nil)
	pushTrace(t.Context(), t, inst, test.MakeTrace(1, id), id)
	drained, err := inst.cutIdleTraces(t.Context(), true)
	require.NoError(t, err)
	require.True(t, drained)

	// The block duration still starts at the previous cut, even if the
	// tenant was idle and did not have a head block during that interval.
	blockID, err := inst.cutBlocks(t.Context(), false)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, blockID)
	require.Nil(t, inst.blocks.Load().headBlock)

	require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
}

func TestInstanceKeepsBlockOfOldSpansAfterDeleteOldBlocks(t *testing.T) {
	// The Kafka record time, in whole seconds like the block meta.
	recordTime := time.Unix(time.Now().Unix(), 0)

	tests := []struct {
		name               string
		spanStart, spanEnd time.Duration // relative to the record time
		// expected block range relative to the record time; a nil wantStart isn't checked
		wantStart, wantEnd func(slack time.Duration) time.Duration
	}{
		{
			name:      "old spans: start raised to the record time minus slack, end raised to start",
			spanStart: -181 * time.Minute, spanEnd: -180 * time.Minute,
			wantStart: func(slack time.Duration) time.Duration { return -slack },
			wantEnd:   func(slack time.Duration) time.Duration { return -slack },
		},
		{
			name:      "timely spans: span range kept",
			spanStart: -10 * time.Second, spanEnd: -5 * time.Second,
			wantStart: func(time.Duration) time.Duration { return -10 * time.Second },
			wantEnd:   func(time.Duration) time.Duration { return -5 * time.Second },
		},
		{
			// the start is only ever raised, so it stays at the span start here
			name:      "future spans: end capped at the record time plus slack",
			spanStart: 60 * time.Minute, spanEnd: 61 * time.Minute,
			wantEnd: func(slack time.Duration) time.Duration { return slack },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inst, ls := defaultInstance(t)
			require.IsType(t, kafkaCompleteBlockLifecycle{}, inst.completeBlockLifecycle)
			slack := inst.Cfg.WAL.IngestionSlack

			id := test.ValidTraceID(nil)
			trace := test.MakeTrace(2, id)
			for _, rs := range trace.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					for _, s := range ss.Spans {
						s.StartTimeUnixNano = uint64(recordTime.Add(tc.spanStart).UnixNano())
						s.EndTimeUnixNano = uint64(recordTime.Add(tc.spanEnd).UnixNano())
					}
				}
			}
			b, err := trace.Marshal()
			require.NoError(t, err)
			inst.pushBytes(t.Context(), recordTime, &tempopb.PushBytesRequest{
				Traces: []tempopb.PreallocBytes{{Slice: b}},
				Ids:    [][]byte{id},
			})

			drained, err := inst.cutIdleTraces(t.Context(), true)
			require.NoError(t, err)
			require.True(t, drained)
			blockID, err := inst.cutBlocks(t.Context(), true)
			require.NoError(t, err)
			require.NotEqual(t, uuid.Nil, blockID)

			requireRange := func(meta *backend.BlockMeta) {
				t.Helper()
				if tc.wantStart != nil {
					require.Equal(t, recordTime.Add(tc.wantStart(slack)), meta.StartTime)
				}
				require.Equal(t, recordTime.Add(tc.wantEnd(slack)), meta.EndTime)
			}

			walBlock, ok := inst.blocks.Load().walBlocks[blockID]
			require.True(t, ok)
			requireRange(walBlock.BlockMeta())
			require.NoError(t, inst.deleteOldBlocks())
			require.Contains(t, inst.blocks.Load().walBlocks, blockID)
			requireTraceInLiveStore(t, ls, id, trace)

			completeBlock, err := inst.completeBlock(t.Context(), blockID)
			require.NoError(t, err)
			require.NotNil(t, completeBlock)
			requireRange(completeBlock.BlockMeta())

			require.NoError(t, inst.deleteOldBlocks())
			require.Contains(t, inst.blocks.Load().completeBlocks, blockID)
			requireTraceInLiveStore(t, ls, id, trace)

			require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
		})
	}
}

func BenchmarkInstanceCreation(b *testing.B) {
	inst, ls := defaultInstance(b)
	b.ReportAllocs()
	b.ResetTimer()

	for range b.N {
		created, err := newInstance(inst.tenantID, inst.Cfg, inst.wal, inst.completeBlockEncoding, inst.completeBlockLifecycle, inst.overrides, inst.logger)
		require.NoError(b, err)
		b.StopTimer()
		if head := created.blocks.Load().headBlock; head != nil {
			require.NoError(b, head.Clear())
		}
		b.StartTimer()
	}

	b.StopTimer()
	require.NoError(b, services.StopAndAwaitTerminated(b.Context(), ls))
}

// TestInstanceLimits verifies MaxBytesPerTrace and MaxLocalTracesPerUser enforcement in livestore.
func TestInstanceLimits(t *testing.T) {
	const batches = 20
	// Configure limits: allow up to ~1.5x small trace, and max 4 live traces
	maxTraces := 4

	batch1 := test.MakeTrace(batches, test.ValidTraceID(nil))
	batch2 := test.MakeTrace(batches, test.ValidTraceID(nil))
	maxBytes := batch1.Size() + batch2.Size()/2 // set limit between 1 and 2 batches so pushing both batches to a single trace exceeds limit

	// bytes - succeeds: push two different traces under size limit
	t.Run("bytes - succeeds", func(t *testing.T) {
		instance, ls := instanceWithPushLimits(t, maxBytes, maxTraces)
		// two different traces with different ids
		id1 := test.ValidTraceID(nil)
		id2 := test.ValidTraceID(nil)
		pushTrace(t.Context(), t, instance, batch1, id1)
		pushTrace(t.Context(), t, instance, batch2, id2)
		require.Equal(t, uint64(2), instance.liveTraces.Len())

		err := services.StopAndAwaitTerminated(t.Context(), ls)
		require.NoError(t, err)
	})

	// bytes - one fails: second push of the same trace exceeds MaxBytesPerTrace
	t.Run("bytes - one fails", func(t *testing.T) {
		instance, ls := instanceWithPushLimits(t, maxBytes, maxTraces)

		id := test.ValidTraceID(nil)
		// First push fits
		pushTrace(t.Context(), t, instance, batch1, id)
		// Second push with same id will exceed combined size (> maxBytes)
		pushTrace(t.Context(), t, instance, batch2, id)
		// Only one live trace stored, and accumulated size should be <= maxBytes
		require.Equal(t, uint64(1), instance.liveTraces.Len())
		require.LessOrEqual(t, instance.liveTraces.Size(), uint64(maxBytes))

		err := services.StopAndAwaitTerminated(t.Context(), ls)
		require.NoError(t, err)
	})

	// bytes - second push fails even after cutIdleTraces
	t.Run("bytes - second push fails even after cutIdleTraces", func(t *testing.T) {
		instance, ls := instanceWithPushLimits(t, maxBytes, maxTraces)

		id := test.ValidTraceID(nil)
		// First push fits
		pushTrace(t.Context(), t, instance, batch1, id)

		// cut idle traces but we retain the too large trace in traceSizes
		drained, err := instance.cutIdleTraces(t.Context(), true)
		require.NoError(t, err)
		require.True(t, drained, "should drain live traces in one iteration")

		// Second push with same id will fail b/c we are still tracking in traceSizes
		pushTrace(t.Context(), t, instance, batch2, id)
		require.Equal(t, uint64(0), instance.liveTraces.Len())
		require.Equal(t, instance.liveTraces.Size(), uint64(0))

		err = services.StopAndAwaitTerminated(t.Context(), ls)
		require.NoError(t, err)
	})

	// bytes - second push succeeds after cutIdleTraces and 2x cutBlocks
	t.Run("bytes - second push succeeds after cutting head block 2x", func(t *testing.T) {
		instance, ls := instanceWithPushLimits(t, maxBytes, maxTraces)

		id := test.ValidTraceID(nil)
		// First push fits
		pushTrace(t.Context(), t, instance, batch1, id)

		// cut idle traces but we retain the too large trace in traceSizes
		drained, err := instance.cutIdleTraces(t.Context(), true)
		require.NoError(t, err)
		require.True(t, drained, "should drain live traces in one iteration")
		blockID, err := instance.cutBlocks(t.Context(), true) // this won't clear the trace b/c the trace must not be seen for 2 head block cuts to be fully removed from live traces
		require.NoError(t, err)
		_, err = instance.completeBlock(t.Context(), blockID)
		require.NoError(t, err)

		// push a second trace so cutIdle/cutBlocks goes through
		secondID := test.ValidTraceID(nil)
		pushTrace(t.Context(), t, instance, batch1, secondID)

		drained, err = instance.cutIdleTraces(t.Context(), true)
		require.NoError(t, err)
		require.True(t, drained, "should drain live traces in one iteration")
		blockID, err = instance.cutBlocks(t.Context(), true) // this will clear the trace b/c the trace has not been seen for 2 head block cuts
		require.NoError(t, err)
		_, err = instance.completeBlock(t.Context(), blockID)
		require.NoError(t, err)

		// Second push with same id will succeed b/c we have gone through one block flush cycles w/o seeing it
		pushTrace(t.Context(), t, instance, batch1, id)
		require.Equal(t, uint64(1), instance.liveTraces.Len())
		require.LessOrEqual(t, instance.liveTraces.Size(), uint64(maxBytes))

		err = services.StopAndAwaitTerminated(t.Context(), ls)
		require.NoError(t, err)
	})

	// max traces - too many: only first 4 unique traces are accepted
	t.Run("max traces - too many", func(t *testing.T) {
		instance, ls := instanceWithPushLimits(t, maxBytes, maxTraces)

		for range 10 {
			id := test.ValidTraceID(nil)
			ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(1*time.Second)) // Time out after 1s, push should be immediate
			t.Cleanup(cancel)
			pushTrace(ctx, t, instance, test.MakeTrace(1, id), id)
		}
		require.Equal(t, uint64(4), instance.liveTraces.Len())

		err := services.StopAndAwaitTerminated(t.Context(), ls)
		require.NoError(t, err)
	})
}

// TestTraceTooLargeLogContainsInsight verifies that the "trace too large" log line contains insight=true
func TestTraceTooLargeLogContainsInsight(t *testing.T) {
	id := test.ValidTraceID(nil)
	trace := test.MakeTrace(1, id)
	instance, ls := instanceWithPushLimits(t, trace.Size(), 4)

	// Replace maxTraceLogger to capture log output
	var logBuf bytes.Buffer
	instance.maxTraceLogger = util_log.NewRateLimitedLogger(maxTraceLogLinesPerSecond, log.NewLogfmtLogger(&logBuf))

	pushTrace(t.Context(), t, instance, trace, id)
	pushTrace(t.Context(), t, instance, trace, id) // second push exceeds limit

	assert.Contains(t, logBuf.String(), "insight=true")

	require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
}

func TestInstanceNoLimits(t *testing.T) {
	instance, ls := instanceWithPushLimits(t, 0, 0) // no limits by default

	for range 100 {
		id := test.ValidTraceID(nil)
		pushTrace(t.Context(), t, instance, test.MakeTrace(1, id), id)
	}

	assert.Equal(t, uint64(100), instance.liveTraces.Len())
	assert.GreaterOrEqual(t, instance.liveTraces.Size(), uint64(1000))

	err := services.StopAndAwaitTerminated(t.Context(), ls)
	require.NoError(t, err)
}

func TestInstanceBackpressure(t *testing.T) {
	instance, ls := defaultInstance(t)

	id1 := test.ValidTraceID(nil)
	pushTrace(t.Context(), t, instance, test.MakeTrace(1, id1), id1)

	instance.Cfg.MaxLiveTracesBytes = instance.liveTraces.Size() // Set max size to current live-traces size

	id2 := test.ValidTraceID(nil)

	// Use a channel to coordinate the blocking push operation
	pushComplete := make(chan struct{})
	go func() {
		defer close(pushComplete)
		// Second write will block waiting for the live traces to have room
		pushTrace(t.Context(), t, instance, test.MakeTrace(1, id2), id2)
	}()

	// Give goroutine time to start and block
	time.Sleep(10 * time.Millisecond)

	// First trace is found
	res, err := instance.FindByTraceID(t.Context(), id1, true)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.NotNil(t, res.Trace)
	require.Greater(t, res.Trace.Size(), 0)

	// Second is not (should be blocked)
	res, err = instance.FindByTraceID(t.Context(), id2, true)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Nil(t, res.Trace)

	// Free up space for the blocked push
	drained, cutErr := instance.cutIdleTraces(t.Context(), true)
	require.NoError(t, cutErr)
	require.True(t, drained, "should drain live traces in one iteration")

	// Wait for push to complete with timeout
	select {
	case <-pushComplete:
		// Push completed successfully
	case <-time.After(1 * time.Second):
		t.Fatal("push operation did not complete within timeout")
	}

	// After cut, second trace is pushed to instance and can be found
	res, err = instance.FindByTraceID(t.Context(), id2, true)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.NotNil(t, res.Trace)
	require.Greater(t, res.Trace.Size(), 0)

	require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
}

func TestInstanceWALBackpressure(t *testing.T) {
	inst, ls := defaultInstance(t)
	// Disable live traces backpressure so we only test WAL backpressure.
	inst.Cfg.MaxLiveTracesBytes = 0

	// Build up WAL blocks: push a trace, flush to head, cut to WAL.
	createWALBlock := func() {
		id := test.ValidTraceID(nil)
		pushTrace(t.Context(), t, inst, test.MakeTrace(1, id), id)
		drained, cutErr := inst.cutIdleTraces(t.Context(), true)
		require.NoError(t, cutErr)
		require.True(t, drained, "should drain live traces in one iteration")
		walID, err := inst.cutBlocks(t.Context(), true)
		require.NoError(t, err)
		require.NotEqual(t, walID, [16]byte{})
	}

	// At the limit, no backpressure.
	for range walBackpressureLimit {
		createWALBlock()
	}
	require.False(t, inst.backpressure(t.Context()), "expected no backpressure at %d WAL blocks", walBackpressureLimit)

	// One more WAL block should trigger backpressure.
	createWALBlock()
	require.True(t, inst.backpressure(t.Context()), "expected backpressure at %d WAL blocks", walBackpressureLimit+1)

	require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
}

func TestCutIdleTracesRespectsMaxBlockBytes(t *testing.T) {
	inst, ls := defaultInstance(t)

	inst.Cfg.MaxBlockBytes = 5 * 1024 * 1024 // 5 Mb

	// Push enough traces to require multiple blocks.
	traceCount := 100 // that will be around 119Mb
	traceIDs := make([][]byte, 0, traceCount)
	traces := make([]*tempopb.Trace, 0, traceCount)

	for range traceCount {
		id := test.ValidTraceID(nil)
		tr := test.MakeTraceWithSpanCount(50, 100, id)
		pushTrace(t.Context(), t, inst, tr, id)
		traceIDs = append(traceIDs, id)
		traces = append(traces, tr)
	}

	ls.cutOneInstanceToWal(t.Context(), inst, true)
	for i := 0; i < traceCount; i += 5 {
		requireTraceInLiveStore(t, ls, traceIDs[i], traces[i])
	}

	// Verify no WAL block exceeds MaxBlockBytes.
	walBlocksNum := len(inst.blocks.Load().walBlocks)
	assert.Greater(t, walBlocksNum, 2, "expected multiple WAL blocks")
	for id, blk := range inst.blocks.Load().walBlocks {
		// block size estimation can be x5 off, so we check that that block size at least makes sense
		assert.LessOrEqual(t, blk.DataLength(), inst.Cfg.MaxBlockBytes*5,
			"WAL block %s exceeds MaxBlockBytes: %d > %d", id, blk.DataLength(), inst.Cfg.MaxBlockBytes)
	}

	// with no new traces, number of WAL blocks should not increase after another cut to WAL
	ls.cutOneInstanceToWal(t.Context(), inst, true)
	assert.Equal(t, walBlocksNum, len(inst.blocks.Load().walBlocks), "expected no new WAL blocks after cut to WAL with no new traces")

	require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
}
