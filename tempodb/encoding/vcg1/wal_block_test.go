package vcg1

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	utest "github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

func makeWALTestTrace(seed uint64, service string) ([]byte, *tempopb.Trace) {
	id := make([]byte, 16)
	binary.BigEndian.PutUint64(id[8:], seed)
	tr := utest.MakeTrace(1, id)
	for _, rs := range tr.ResourceSpans {
		rs.Resource.Attributes = append(rs.Resource.Attributes, &v1.KeyValue{
			Key:   "service.name",
			Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: service}},
		})
	}
	return id, tr
}

func TestWALBlockFlushPreservesPendingOnError(t *testing.T) {
	dir := t.TempDir()
	meta := backend.NewBlockMeta("tenant-a", uuid.New(), VersionString)
	wb, err := createWALBlock(meta, dir, "v1", 0)
	require.NoError(t, err)

	id, tr := makeWALTestTrace(1, "api")
	require.NoError(t, wb.AppendTrace(id, tr, 100, 200, false))
	require.Len(t, wb.pending, 1)
	sizeBefore := wb.DataLength()
	require.Greater(t, sizeBefore, uint64(0))

	// Make the WAL directory read-only so Flush fails on os.OpenFile.
	require.NoError(t, os.Chmod(wb.walPath(), 0o500))
	t.Cleanup(func() { _ = os.Chmod(wb.walPath(), 0o700) })

	err = wb.Flush()
	require.Error(t, err)

	// Pending traces, unflushed size, and nextSeg must be preserved on error.
	require.Len(t, wb.pending, 1)
	require.Equal(t, sizeBefore, wb.DataLength())
	require.Equal(t, 0, wb.nextSeg)

	// Restore permissions and verify the retry flush succeeds and writes segment 1.
	require.NoError(t, os.Chmod(wb.walPath(), 0o700))
	require.NoError(t, wb.Flush())
	require.Empty(t, wb.pending)
	require.Equal(t, 1, wb.nextSeg)

	resp, err := wb.FindTraceByID(context.Background(), id, common.SearchOptions{})
	require.NoError(t, err)
	require.NotNil(t, resp.Trace)
}

func TestWALBlockOpenPartialRecoveryDoesNotOverwriteSegment(t *testing.T) {
	dir := t.TempDir()
	meta := backend.NewBlockMeta("tenant-a", uuid.New(), VersionString)
	wb, err := createWALBlock(meta, dir, "v1", 0)
	require.NoError(t, err)

	id1, tr1 := makeWALTestTrace(1, "svc-1")
	require.NoError(t, wb.AppendTrace(id1, tr1, 100, 200, false))
	require.NoError(t, wb.Flush()) // writes 0000000001

	id2, tr2 := makeWALTestTrace(2, "svc-2")
	require.NoError(t, wb.AppendTrace(id2, tr2, 100, 200, false))
	require.NoError(t, wb.Flush()) // writes 0000000002

	// Corrupt segment 0000000001 so openWALBlock partially recovers with a warning.
	seg1 := wb.segmentPath(1)
	require.NoError(t, os.WriteFile(seg1, []byte("corrupt"), 0o600))

	walDirName := filepath.Base(wb.walPath())
	reopened, warnErr, err := openWALBlock(walDirName, dir, 0, 0)
	require.NoError(t, err)
	require.Error(t, warnErr)

	rw := reopened.(*walBlock)
	require.Equal(t, 2, rw.nextSeg)
	require.Len(t, rw.readSegments(), 1)

	// Trace 2 from segment 0000000002 must still be readable.
	resp, err := rw.FindTraceByID(context.Background(), id2, common.SearchOptions{})
	require.NoError(t, err)
	require.NotNil(t, resp.Trace)
}

func TestWALBlockReadOnlyAppendReturnsError(t *testing.T) {
	dir := t.TempDir()
	meta := backend.NewBlockMeta("tenant-a", uuid.New(), VersionString)
	wb, err := createWALBlock(meta, dir, "v1", 0)
	require.NoError(t, err)

	walDirName := filepath.Base(wb.walPath())
	reopened, warnErr, err := openWALBlock(walDirName, dir, 0, 0)
	require.NoError(t, err)
	require.NoError(t, warnErr)

	id, tr := makeWALTestTrace(1, "api")
	require.Error(t, reopened.Append(id, []byte("raw"), 100, 200, false))
	require.Error(t, reopened.AppendTrace(id, tr, 100, 200, false))
}

func TestWALBlockSearchDedupsAndEnforcesLimit(t *testing.T) {
	dir := t.TempDir()
	meta := backend.NewBlockMeta("tenant-a", uuid.New(), VersionString)
	wb, err := createWALBlock(meta, dir, "v1", 0)
	require.NoError(t, err)

	id1, tr1 := makeWALTestTrace(1, "api")
	id2, tr2 := makeWALTestTrace(2, "api")
	id3, tr3 := makeWALTestTrace(3, "api")

	// Flush segment 1 with traces 1 and 2.
	require.NoError(t, wb.AppendTrace(id1, tr1, 100, 200, false))
	require.NoError(t, wb.AppendTrace(id2, tr2, 100, 200, false))
	require.NoError(t, wb.Flush())

	// Flush segment 2 with overlapping trace 2 and new trace 3.
	require.NoError(t, wb.AppendTrace(id2, tr2, 100, 200, false))
	require.NoError(t, wb.AppendTrace(id3, tr3, 100, 200, false))
	require.NoError(t, wb.Flush())

	resp, err := wb.Search(context.Background(), &tempopb.SearchRequest{Limit: 10}, common.SearchOptions{})
	require.NoError(t, err)
	require.Len(t, resp.Traces, 3)

	seen := map[string]struct{}{}
	for _, tr := range resp.Traces {
		seen[tr.TraceID] = struct{}{}
	}
	require.Len(t, seen, 3)

	// Limit=2 must stop at 2 traces.
	limited, err := wb.Search(context.Background(), &tempopb.SearchRequest{Limit: 2}, common.SearchOptions{})
	require.NoError(t, err)
	require.Len(t, limited.Traces, 2)
}
