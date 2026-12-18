package blockbuilder

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/google/uuid"
	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet4"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
	"github.com/grafana/tempo/v3/tempodb/wal"
	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

func getTenantStore(t *testing.T, startTime time.Time, cycleDuration, slackDuration time.Duration) (*tenantStore, error) {
	var (
		logger      = log.NewNopLogger()
		tmpDir      = t.TempDir()
		partition   = uint64(1)
		startOffset = uint64(1)
		blockCfg    = BlockConfig{}
	)

	blockCfg.RegisterFlagsAndApplyDefaults("", &flag.FlagSet{})
	// Simulate modules.go injection of storage.trace.block config
	blockCfg.BlockConfig.RegisterFlagsAndApplyDefaults("", &flag.FlagSet{})
	blockCfg.Version = encoding.DefaultEncoding().Version()

	w, err := wal.New(&wal.Config{
		Filepath:       tmpDir,
		IngestionSlack: 3 * time.Minute,
		Version:        encoding.DefaultEncoding().Version(),
	})
	require.NoError(t, err)
	return newTenantStore("test-tenant", partition, startOffset, startTime, cycleDuration, slackDuration, blockCfg, logger, w, encoding.DefaultEncoding(), &mockOverrides{})
}

func TestTenantStoreAdjustTimeRangeForSlack(t *testing.T) {
	var (
		startCycleTime = time.Now()
		cycleDuration  = time.Minute
		slackDuration  = 3 * time.Minute
	)

	store, err := getTenantStore(t, startCycleTime, cycleDuration, slackDuration)
	require.NoError(t, err)

	tests := []struct {
		name          string
		start         time.Time
		end           time.Time
		expectedStart time.Time
		expectedEnd   time.Time
	}{
		{
			name:          "within slack range",
			start:         startCycleTime.Add(-2 * time.Minute),
			end:           startCycleTime.Add(2 * time.Minute),
			expectedStart: startCycleTime.Add(-2 * time.Minute),
			expectedEnd:   startCycleTime.Add(2 * time.Minute),
		},
		{
			name:          "start before slack range",
			start:         startCycleTime.Add(-10 * time.Minute),
			end:           startCycleTime.Add(2 * time.Minute),
			expectedStart: startCycleTime.Add(-slackDuration),
			expectedEnd:   startCycleTime.Add(2 * time.Minute),
		},
		{
			name:          "end after slack range",
			start:         startCycleTime.Add(-2 * time.Minute),
			end:           startCycleTime.Add(20 * time.Minute),
			expectedStart: startCycleTime.Add(-2 * time.Minute),
			expectedEnd:   startCycleTime.Add(slackDuration + cycleDuration),
		},
		{
			name:          "end before start",
			start:         startCycleTime.Add(-10 * time.Minute),
			end:           startCycleTime.Add(-9 * time.Minute),
			expectedStart: startCycleTime.Add(-slackDuration),
			expectedEnd:   startCycleTime.Add(-slackDuration),
		},
		{
			name:          "both start and end after slack range",
			start:         startCycleTime.Add(5 * time.Minute),
			end:           startCycleTime.Add(10 * time.Minute),
			expectedStart: startCycleTime.Add(cycleDuration + slackDuration),
			expectedEnd:   startCycleTime.Add(cycleDuration + slackDuration),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, end := store.adjustTimeRangeForSlack(tt.start, tt.end)
			require.Equal(t, tt.expectedStart, start)
			require.Equal(t, tt.expectedEnd, end)
		})
	}
}

func TestTenantStoreEndToEndHistoricalData(t *testing.T) {
	var (
		count     = 3
		startTime = time.Now().Add(-24 * time.Hour)
	)

	testCases := []struct {
		name              string
		traceStart        time.Time // All spans will start at this time
		traceEnd          time.Time // All spans will end at this time
		cycleDuration     time.Duration
		slackDuration     time.Duration
		expectedStartTime time.Time
		expectedEndTime   time.Time
	}{
		{
			name:              "all good",
			traceStart:        startTime,
			traceEnd:          startTime.Add(time.Minute),
			cycleDuration:     5 * time.Minute,
			slackDuration:     5 * time.Minute,
			expectedStartTime: startTime,
			expectedEndTime:   startTime.Add(time.Minute),
		},
		{
			name:              "before start",
			traceStart:        startTime.Add(-10 * time.Minute),
			traceEnd:          startTime,
			cycleDuration:     5 * time.Minute,
			slackDuration:     5 * time.Minute,
			expectedStartTime: startTime.Add(-5 * time.Minute), // Only goes as early as -slack
			expectedEndTime:   startTime,
		},
		{
			name:              "after end",
			traceStart:        startTime,
			traceEnd:          startTime.Add(20 * time.Minute),
			cycleDuration:     5 * time.Minute,
			slackDuration:     5 * time.Minute,
			expectedStartTime: startTime,
			expectedEndTime:   startTime.Add(10 * time.Minute), // Only goes as far as cycle + slack
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			meta := writeHistoricalData(t, count, startTime, tc.cycleDuration, tc.slackDuration, tc.traceStart, tc.traceEnd)

			// NOTE - Roundtripped times from the meta json don't include the monotonic clock value,
			//        therefore we do the same on the test values by calling Truncate(0).
			require.Equal(t, tc.expectedStartTime.Truncate(0).UTC(), meta.StartTime.UTC())
			require.Equal(t, tc.expectedEndTime.Truncate(0).UTC(), meta.EndTime.UTC())

			// Verify other properties of the block
			require.EqualValues(t, count, meta.TotalObjects)
			require.EqualValues(t, 1, meta.TotalRecords)
			require.Greater(t, meta.Size_, uint64(0))
		})
	}
}

func writeHistoricalData(t *testing.T, count int, startTime time.Time, cycleDuration, slackDuration time.Duration, traceStart, traceEnd time.Time) *backend.BlockMeta {
	var (
		ctx   = t.Context()
		log   = log.NewNopLogger()
		store = newStoreWithLogger(ctx, t, log)
	)

	ts, err := getTenantStore(t, startTime, cycleDuration, slackDuration)
	require.NoError(t, err)

	for i := 0; i < count; i++ {
		req := test.MakePushBytesRequest(t, 3, nil, uint64(traceStart.UnixNano()), uint64(traceEnd.UnixNano()))
		for j := range req.Traces {
			err = ts.AppendTrace(req.Ids[j], req.Traces[j].Slice, startTime)
			require.NoError(t, err)
		}
	}

	err = ts.Flush(ctx, store, store, store)
	require.NoError(t, err)
	err = ts.AllowCompaction(ctx, store)
	require.NoError(t, err)

	store.PollNow(ctx)
	metas := store.BlockMetas(ts.tenantID)
	require.Equal(t, 1, len(metas))

	return metas[0]
}

func TestTenantStoreNoCompactFlag(t *testing.T) {
	var (
		ctx           = t.Context()
		count         = 3
		startTime     = time.Now().Add(-24 * time.Hour)
		cycleDuration = 5 * time.Minute
		slackDuration = 5 * time.Minute
		traceStart    = startTime
		traceEnd      = startTime.Add(time.Minute)

		log   = log.NewNopLogger()
		store = newStoreWithLogger(ctx, t, log)
	)

	ts, err := getTenantStore(t, startTime, cycleDuration, slackDuration)
	require.NoError(t, err)

	for range count {
		req := test.MakePushBytesRequest(t, 3, nil, uint64(traceStart.UnixNano()), uint64(traceEnd.UnixNano()))
		for j := range req.Traces {
			err = ts.AppendTrace(req.Ids[j], req.Traces[j].Slice, startTime)
			require.NoError(t, err)
		}
	}

	err = ts.Flush(ctx, store, store, store)
	require.NoError(t, err)

	store.PollNow(ctx)
	metas := store.BlockMetas(ts.tenantID)
	require.Equal(t, 1, len(metas))
	require.Equal(t, []backend.UUID{metas[0].BlockID}, store.NoCompactBlocks(ts.tenantID))

	// block should be compactable after compaction is allowed
	err = ts.AllowCompaction(ctx, store)
	require.NoError(t, err)

	store.PollNow(ctx)
	metas = store.BlockMetas(ts.tenantID)
	require.Equal(t, 1, len(metas))
	require.Empty(t, store.NoCompactBlocks(ts.tenantID))

	actualMeta := metas[0]

	// Verify other properties of the block
	require.EqualValues(t, count, actualMeta.TotalObjects)
	require.EqualValues(t, 1, actualMeta.TotalRecords)
	require.Greater(t, actualMeta.Size_, uint64(0))
}

// cancelAfterBlockMeta cancels a context once determineBlockIDs has read the
// block meta, so Flush enters CreateBlock with a cancelled context. This
// mimics a sibling tenant's upload failing and cancelling the errgroup.
type cancelAfterBlockMeta struct {
	tempodb.Reader
	cancel context.CancelFunc
}

func (c cancelAfterBlockMeta) BlockMeta(ctx context.Context, tenantID string, blockID backend.UUID) (*backend.BlockMeta, *backend.CompactedBlockMeta, error) {
	m, cm, err := c.Reader.BlockMeta(ctx, tenantID, blockID)
	c.cancel()
	return m, cm, err
}

// A Flush abandoned by context cancellation must not leave the live traces
// iterator goroutine running, because it pins the tenant's whole live traces map.
func TestTenantStoreFlushCancelledDoesNotLeakIterator(t *testing.T) {
	var (
		startTime = time.Now().Add(-time.Hour)
		store     = newStoreWithLogger(t.Context(), t, log.NewNopLogger())
	)

	ts, err := getTenantStore(t, startTime, 5*time.Minute, 5*time.Minute)
	require.NoError(t, err)

	// Many traces so the iterator has several chunks left to send after the consumer stops.
	for i := 0; i < 20; i++ {
		req := test.MakePushBytesRequest(t, 10, nil, uint64(startTime.UnixNano()), uint64(startTime.Add(time.Minute).UnixNano()))
		for j := range req.Traces {
			require.NoError(t, ts.AppendTrace(req.Ids[j], req.Traces[j].Slice, startTime))
		}
	}

	before := goleak.IgnoreCurrent()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	err = ts.Flush(ctx, cancelAfterBlockMeta{Reader: store, cancel: cancel}, store, store)
	require.Error(t, err)

	goleak.VerifyNone(t, before, goleak.IgnoreTopFunction("testing.(*T).Run"))
}

func TestTenantStoreFlushFingerprints(t *testing.T) {
	startTime := time.Now().Add(-time.Hour).Truncate(time.Second)
	spanStart := uint64(startTime.UnixNano())
	spanEnd := uint64(startTime.Add(time.Second).UnixNano())

	tests := []struct {
		name              string
		blockVersion      string
		configuredVersion string
		wantOption        string
	}{
		{
			name:              "none omits fingerprints",
			blockVersion:      vparquet5.VersionString,
			configuredVersion: common.TraceFingerprintVersionNone,
		},
		{
			name:              "v1 writes matching fingerprints",
			blockVersion:      vparquet5.VersionString,
			configuredVersion: tracefingerprint.Version,
			wantOption:        vparquet5.TraceSignatureVersionV1,
		},
		{
			name:              "vParquet4 ignores v1 setting",
			blockVersion:      vparquet4.VersionString,
			configuredVersion: tracefingerprint.Version,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			backendDir := t.TempDir()
			store := newStoreAtPath(ctx, t, backendDir, log.NewNopLogger())

			ts, err := getTenantStore(t, startTime, 5*time.Minute, 5*time.Minute)
			require.NoError(t, err)
			enc, err := encoding.FromVersionForWrites(tt.blockVersion)
			require.NoError(t, err)
			ts.enc = enc
			ts.cfg.Version = tt.blockVersion
			ts.cfg.TraceFingerprintVersion = tt.configuredVersion

			req := test.MakePushBytesRequest(t, 3, nil, spanStart, spanEnd)
			for i := range req.Traces {
				require.NoError(t, ts.AppendTrace(req.Ids[i], req.Traces[i].Slice, startTime))
			}

			require.NoError(t, ts.Flush(ctx, store, store, store))
			store.PollNow(ctx)

			metas := store.BlockMetas(ts.tenantID)
			require.Len(t, metas, 1)

			rawR, _, _, err := local.New(&local.Config{Path: backendDir})
			require.NoError(t, err)
			rawReader := backend.NewReader(rawR)
			storedMeta, err := rawReader.BlockMeta(ctx, uuid.UUID(metas[0].BlockID), metas[0].TenantID)
			require.NoError(t, err)
			require.Equal(t, tt.wantOption, storedMeta.Options[vparquet5.TraceSignatureVersionOption])
			if tt.wantOption == "" {
				require.NotContains(t, storedMeta.Options, vparquet5.TraceSignatureVersionOption)
				return
			}

			data, err := rawReader.Read(ctx, vparquet5.DataFileName, uuid.UUID(storedMeta.BlockID), storedMeta.TenantID, nil)
			require.NoError(t, err)
			_, _, readerOpts := vparquet5.SchemaWithDynamicChanges(vparquet5.TraceSchemaConfig{
				DedicatedColumns: storedMeta.DedicatedColumns,
				Options:          storedMeta.Options,
			})
			gr := parquet.NewGenericReader[*vparquet5.Trace](bytes.NewReader(data), readerOpts...)
			defer gr.Close()

			rows := make([]*vparquet5.Trace, storedMeta.TotalObjects)
			n, err := gr.Read(rows)
			if err != nil && !errors.Is(err, io.EOF) {
				require.NoError(t, err)
			}
			rows = rows[:n]
			require.Len(t, rows, len(req.Traces))

			var f tracefingerprint.Fingerprinter
			for _, row := range rows {
				want := f.Fingerprint(vparquet5.ParquetTraceToTempopbTrace(storedMeta, row))
				require.Equal(t, tracefingerprint.StatusComputed, want.Status)
				require.Equal(t, want.ShingleCount, row.Similarity.ShingleCount)
				require.Equal(t, want.Fingerprint, row.Similarity.Signature)
			}
		})
	}
}
