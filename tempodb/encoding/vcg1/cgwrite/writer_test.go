package cgwrite_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgwrite"
)

type bytesRangeReader []byte

func (b bytesRangeReader) ReadRange(_ context.Context, off int64, dst []byte) error {
	copy(dst, b[off:off+int64(len(dst))])
	return nil
}

func TestFileWriterRoundTrip(t *testing.T) {
	schema := &cg.FileSchema{
		Tables: []cg.FileTable{
			{
				Name: "items",
				Cols: []cg.FileCol{
					{Name: "id", Phys: cg.PhysBytes, Enc: cg.ColEncRawBytes, Zone: true},
					{Name: "ts", Phys: cg.PhysInt64, Enc: cg.ColEncDeltaInt, Zone: true},
					{Name: "label", Phys: cg.PhysBytes, Enc: cg.ColEncDictStr, Nullable: true},
					{Name: "score", Phys: cg.PhysDouble, Enc: cg.ColEncPlainDouble, Nullable: true},
					{Name: "ok", Phys: cg.PhysBool, Enc: cg.ColEncPlainBool},
					{Name: "props", Semi: true},
				},
				Groups: []cg.FileGroup{
					{Name: "core", Cols: []int{0, 1, 4}, Enc: cg.GroupStructured, PageBytes: 64 << 10, ChunkBytes: 4 << 20, Flush: -1, CutWith: -1},
					{Name: "extra", Cols: []int{2, 3}, Enc: cg.GroupStructured, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: 0},
					{Name: "props_rm", Cols: []int{5}, Enc: cg.GroupSemiRowMajor, PageBytes: 4 << 20, ChunkBytes: -1, Flush: -1, CutWith: -1},
					{Name: "props_km", Cols: []int{5}, Enc: cg.GroupSemiKeyMajor, Carry: nil, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: -1},
				},
			},
		},
	}

	var buf bytes.Buffer
	fw, err := cgwrite.New(&buf, schema, cgwrite.Options{})
	require.NoError(t, err)

	const n = 50
	for i := 0; i < n; i++ {
		fw.AppendBytes(0, 0, []byte{byte(i), byte(i + 1)})
		fw.AppendI64(0, 1, int64(1000+i*10))
		if i%2 == 0 {
			fw.AppendBytes(0, 2, []byte("even"))
			fw.AppendF64(0, 3, float64(i)*1.5)
		} else {
			fw.AppendNull(0, 2)
			fw.AppendNull(0, 3)
		}
		fw.AppendBool(0, 4, i%3 == 0)
		require.NoError(t, fw.EndRow(0))

		require.NoError(t, fw.AddSemiStr(0, uint32(i), [2]int32{}, "env", []byte("dev")))
		require.NoError(t, fw.AddSemiInt(0, uint32(i), [2]int32{}, "seq", int64(i*2)))
	}

	res, err := fw.Close()
	require.NoError(t, err)
	require.Equal(t, uint64(buf.Len()), res.Size)
	require.NotZero(t, res.FooterLen)

	// Read back with cgfile.
	ctx := context.Background()
	rd, err := cg.Open(ctx, bytesRangeReader(buf.Bytes()), int64(buf.Len()))
	require.NoError(t, err)
	defer rd.Close()

	q, err := rd.NewRequest(ctx)
	require.NoError(t, err)
	require.Equal(t, uint32(n), q.Rows(0))
	require.Equal(t, schema, q.F.Schema)
	require.Equal(t, []string{"env", "seq"}, q.F.Keys[0])

	// Load all structured columns and verify values.
	require.NoError(t, q.LoadRows(ctx, []cg.RowSel{{T: 0, Ivs: []cg.Interval{{Lo: 0, Hi: n}}}}))
	colID, err := q.Column(0, 0)
	require.NoError(t, err)
	colTS, err := q.Column(0, 1)
	require.NoError(t, err)
	colLabel, err := q.Column(0, 2)
	require.NoError(t, err)
	colScore, err := q.Column(0, 3)
	require.NoError(t, err)
	colOK, err := q.Column(0, 4)
	require.NoError(t, err)

	for i := uint32(0); i < n; i++ {
		id, ok, err := colID.Bytes(i)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte{byte(i), byte(i + 1)}, id)

		ts, ok, err := colTS.Int(i)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, int64(1000+i*10), ts)

		lbl, ok, err := colLabel.Bytes(i)
		require.NoError(t, err)
		if i%2 == 0 {
			require.True(t, ok)
			require.Equal(t, []byte("even"), lbl)
		} else {
			require.False(t, ok)
		}

		p, idx, err := colScore.At(i)
		require.NoError(t, err)
		if i%2 == 0 {
			require.False(t, p.IsNull(idx))
			require.InDelta(t, float64(i)*1.5, p.Floats[idx], 1e-9)
		} else {
			require.True(t, p.IsNull(idx))
		}

		pb, bidx, err := colOK.At(i)
		require.NoError(t, err)
		require.Equal(t, i%3 == 0, pb.Bools[bidx])
	}

	// Verify semi-structured key-major runs.
	km, err := q.Km(0)
	require.NoError(t, err)
	require.NotEmpty(t, km)
	keyEnv, ok := q.F.KeyID(0, "env")
	require.True(t, ok)
	keySeq, ok := q.F.KeyID(0, "seq")
	require.True(t, ok)
	var refs []cg.RunRef
	for fi, fl := range km {
		for ri, r := range fl.Runs {
			if r.Key == keyEnv || r.Key == keySeq {
				refs = append(refs, cg.RunRef{Level: 0, Flush: fi, Run: ri})
			}
		}
	}
	require.Len(t, refs, 2)
	require.NoError(t, q.Load(ctx, nil, refs))
	for _, ref := range refs {
		run := q.Run(ref)
		require.NotNil(t, run)
		require.Equal(t, n, len(run.Owners))
	}
}
