package vparquet5

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/cache"
	tempo_io "github.com/grafana/tempo/v3/pkg/io"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

type recordedRead struct {
	offset, length uint64
	role           cache.Role
}

// recordingRawReader records the ranges read from the data file.
type recordingRawReader struct {
	backend.RawReader

	mtx   sync.Mutex
	reads []recordedRead
}

func (r *recordingRawReader) ReadRange(ctx context.Context, name string, keypath backend.KeyPath, offset uint64, buffer []byte, info *backend.CacheInfo) error {
	if name == DataFileName {
		var role cache.Role
		if info != nil {
			role = info.Role
		}
		r.mtx.Lock()
		r.reads = append(r.reads, recordedRead{offset, uint64(len(buffer)), role})
		r.mtx.Unlock()
	}
	return r.RawReader.ReadRange(ctx, name, keypath, offset, buffer, info)
}

func (r *recordingRawReader) reset() {
	r.mtx.Lock()
	r.reads = nil
	r.mtx.Unlock()
}

func TestOpenForSearchOptimisticRead(t *testing.T) {
	rawR, rawW, _, err := local.New(&local.Config{Path: t.TempDir()})
	require.NoError(t, err)
	rec := &recordingRawReader{RawReader: rawR}
	r := backend.NewReader(rec)
	w := backend.NewWriter(rawW)
	ctx := context.Background()

	dc := test.MakeDedicatedColumns()
	meta := backend.NewBlockMeta("fake", uuid.New(), VersionString)
	meta.TotalObjects = 1
	meta.DedicatedColumns = dc
	s, newMeta := newStreamingBlock(ctx, &common.BlockConfig{BloomFP: 0.01, BloomShardSizeBytes: 100 * 1024}, meta, r, w, tempo_io.NewBufferedWriter)
	for i := 0; i < 200; i++ {
		id := test.ValidTraceID(nil)
		pt, _ := traceToParquet(&backend.BlockMeta{DedicatedColumns: dc}, id, test.MakeTrace(5, id), nil)
		require.NoError(t, s.Add(pt, 0, 0))
	}
	_, err = s.Complete()
	require.NoError(t, err)

	size, footer := newMeta.Size_, uint64(newMeta.FooterSize)
	require.NotZero(t, footer)

	// A buffer that holds the footer but is smaller than the file, as with large blocks.
	bufferSize := int(footer * 4)
	require.Less(t, uint64(bufferSize), size)

	b := newBackendBlock(newMeta, r)

	open := func(t *testing.T, disable bool) []recordedRead {
		t.Helper()
		rec.reset()
		opts := common.DefaultSearchOptions()
		opts.ReadBufferSize = bufferSize
		opts.DisableOptimisticRead = disable
		_, _, err := b.openForSearch(ctx, opts)
		require.NoError(t, err)
		return rec.reads
	}

	t.Run("enabled reads the whole read buffer from the end of the file", func(t *testing.T) {
		reads := open(t, false)
		require.Equal(t, []recordedRead{{offset: size - uint64(bufferSize), length: uint64(bufferSize), role: cache.RoleParquetPage}}, reads)
	})

	t.Run("disabled reads only the footer", func(t *testing.T) {
		reads := open(t, true)
		// The trailing 8 bytes (footer length and magic) come from the block meta, so only the footer is read.
		require.Equal(t, []recordedRead{{offset: size - 8 - footer, length: footer, role: cache.RoleParquetFooter}}, reads)
	})
}
