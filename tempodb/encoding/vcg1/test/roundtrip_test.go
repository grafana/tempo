package cg_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgwrite"
)

func TestRoundTripStructuredAndSemi(t *testing.T) {
	schema := &cg.FileSchema{
		Tables: []cg.FileTable{{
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
				{Name: "props_km", Cols: []int{5}, Enc: cg.GroupSemiKeyMajor, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: -1},
			},
		}},
	}

	const n = 50
	_, q, _, _ := writeAndOpen(t, schema, cgwrite.Options{}, func(w cgwrite.Writer) {
		for i := 0; i < n; i++ {
			w.AppendBytes(0, 0, []byte{byte(i), byte(i + 1)})
			w.AppendI64(0, 1, int64(1000+i*10))
			if i%2 == 0 {
				w.AppendBytes(0, 2, []byte("even"))
				w.AppendF64(0, 3, float64(i)*1.5)
			} else {
				w.AppendNull(0, 2)
				w.AppendNull(0, 3)
			}
			w.AppendBool(0, 4, i%3 == 0)
			require.NoError(t, w.EndRow(0))

			require.NoError(t, w.AddSemiStr(0, uint32(i), [2]int32{}, "env", []byte("dev")))
			require.NoError(t, w.AddSemiInt(0, uint32(i), [2]int32{}, "seq", int64(i*2)))
		}
	})

	require.Equal(t, uint32(n), q.Rows(0))
	require.Equal(t, schema, q.F.Schema)
	require.Equal(t, []string{"env", "seq"}, q.F.Keys[0])

	ctx := context.Background()
	require.NoError(t, q.LoadRows(ctx, []cg.RowSel{{T: 0, Ivs: []cg.Interval{{Lo: 0, Hi: n}}}}))
	colID, _ := q.Column(0, 0)
	colTS, _ := q.Column(0, 1)
	colLabel, _ := q.Column(0, 2)
	colScore, _ := q.Column(0, 3)
	colOK, _ := q.Column(0, 4)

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

	envRuns := loadKmRuns(t, q, 0, "env")
	require.Len(t, envRuns, 1)
	require.Len(t, envRuns[0].Owners, n)
	for i := 0; i < n; i++ {
		require.Equal(t, uint32(i), envRuns[0].Owners[i])
		require.Equal(t, []byte("dev"), envRuns[0].Vals.Bytes(i, envRuns[0].Dict))
	}

	seqRuns := loadKmRuns(t, q, 0, "seq")
	require.Len(t, seqRuns, 1)
	require.Len(t, seqRuns[0].Owners, n)
	for i := 0; i < n; i++ {
		require.Equal(t, int64(i*2), seqRuns[0].Vals.Ints[i])
	}
}

func TestMultiChunkDictAndFallback(t *testing.T) {
	schema := &cg.FileSchema{
		Tables: []cg.FileTable{{
			Name: "events",
			Cols: []cg.FileCol{
				{Name: "seq", Phys: cg.PhysInt32, Enc: cg.ColEncPlainInt, Zone: true},
				{Name: "kind", Phys: cg.PhysInt32, Enc: cg.ColEncDictInt},
				{Name: "low_card", Phys: cg.PhysBytes, Enc: cg.ColEncDictStr},
				{Name: "high_card", Phys: cg.PhysBytes, Enc: cg.ColEncDictStr},
			},
			Groups: []cg.FileGroup{
				{Name: "main", Cols: []int{0, 1, 2}, Enc: cg.GroupStructured, PageBytes: 256, ChunkBytes: 512, Flush: -1, CutWith: -1},
				{Name: "side", Cols: []int{3}, Enc: cg.GroupStructured, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: 0},
			},
		}},
	}

	const n = 400
	opts := cgwrite.Options{PageBytes: 256, ChunkBytes: 512}
	_, q, _, _ := writeAndOpen(t, schema, opts, func(w cgwrite.Writer) {
		for i := 0; i < n; i++ {
			w.AppendI32(0, 0, int32(i))
			w.AppendI32(0, 1, int32(i%5))
			w.AppendBytes(0, 2, []byte(fmt.Sprintf("k-%d", i%7)))
			w.AppendBytes(0, 3, []byte(fmt.Sprintf("unique-value-%06d", i)))
			require.NoError(t, w.EndRow(0))
		}
	})

	g, err := q.Group(0, 0)
	require.NoError(t, err)
	require.Greater(t, len(g.Chunks), 1, "expected multiple chunks")
	require.Greater(t, len(g.Pages), 2, "expected multiple pages")

	ctx := context.Background()
	require.NoError(t, q.LoadRows(ctx, []cg.RowSel{{T: 0, Ivs: []cg.Interval{{Lo: 0, Hi: n}}}}))

	colSeq, _ := q.Column(0, 0)
	colKind, _ := q.Column(0, 1)
	colLow, _ := q.Column(0, 2)
	colHigh, _ := q.Column(0, 3)

	// Verify merged dictionary lookup works across chunks.
	code, found := colLow.Dict().Lookup([]byte("k-3"))
	require.True(t, found)
	require.Equal(t, []byte("k-3"), colLow.Dict().Get(code))

	for i := uint32(0); i < n; i++ {
		v, ok, err := colSeq.Int(i)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, int64(i), v)

		k, ok, err := colKind.Int(i)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, int64(i%5), k)

		lo, ok, err := colLow.Bytes(i)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte(fmt.Sprintf("k-%d", i%7)), lo)

		hi, ok, err := colHigh.Bytes(i)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte(fmt.Sprintf("unique-value-%06d", i)), hi)
	}
}

func TestZonesSortedBoundsAndOpenKnown(t *testing.T) {
	schema := &cg.FileSchema{
		Tables: []cg.FileTable{{
			Name: "series",
			Cols: []cg.FileCol{
				{Name: "ts", Phys: cg.PhysInt64, Enc: cg.ColEncDeltaInt, Zone: true},
			},
			Groups: []cg.FileGroup{
				{Name: "main", Cols: []int{0}, Enc: cg.GroupStructured, PageBytes: 128, ChunkBytes: 512, Flush: -1, CutWith: -1},
			},
		}},
	}

	const n = 300
	raw, res := writeFile(t, schema, cgwrite.Options{PageBytes: 128, ChunkBytes: 512}, func(w cgwrite.Writer) {
		for i := 0; i < n; i++ {
			w.AppendI64(0, 0, int64(i*10))
			require.NoError(t, w.EndRow(0))
		}
	})

	ctx := context.Background()
	rd, err := cg.OpenKnown(bytesRangeReader(raw), int64(len(raw)), res.FooterLen)
	require.NoError(t, err)
	defer rd.Close()

	q, err := rd.NewRequest(ctx)
	require.NoError(t, err)

	colTS, err := q.Column(0, 0)
	require.NoError(t, err)
	require.Greater(t, len(colTS.Group.Pages), 1)
	z0 := colTS.Zone(0)
	require.Equal(t, cg.ZoneInt, z0.Kind)
	require.Equal(t, int64(0), z0.Min)

	iv, err := q.SortedBounds(ctx, 0, 0, cg.Interval{Lo: 500, Hi: 1200})
	require.NoError(t, err)
	require.Equal(t, cg.Interval{Lo: 50, Hi: 120}, iv)
}

func TestSemiRowMajorCarryAndMultiFlush(t *testing.T) {
	schema := &cg.FileSchema{
		Tables: []cg.FileTable{{
			Name: "parents",
			Cols: []cg.FileCol{
				{Name: "first_child", Phys: cg.PhysInt32, Enc: cg.ColEncDeltaInt},
				{Name: "child_count", Phys: cg.PhysInt32, Enc: cg.ColEncPlainInt},
				{Name: "attrs", Semi: true},
			},
			Groups: []cg.FileGroup{
				{Name: "core", Cols: []int{0, 1}, Enc: cg.GroupStructured, PageBytes: 64 << 10, ChunkBytes: 4 << 20, Flush: -1, CutWith: -1},
				{Name: "attrs_rm", Cols: []int{2}, Enc: cg.GroupSemiRowMajor, PageBytes: 1 << 10, ChunkBytes: -1, Flush: -1, CutWith: -1},
				{Name: "attrs_km", Cols: []int{2}, Enc: cg.GroupSemiKeyMajor, Carry: []int{0, 1}, PageBytes: -1, ChunkBytes: -1, Flush: 1024, CutWith: -1},
			},
		}},
	}

	const n = 200
	opts := cgwrite.Options{KmBytes: 1024, AttrPageBytes: 1024}
	_, q, _, _ := writeAndOpen(t, schema, opts, func(w cgwrite.Writer) {
		for i := 0; i < n; i++ {
			w.AppendI32(0, 0, int32(i*3))
			w.AppendI32(0, 1, 3)
			require.NoError(t, w.EndRow(0))

			links := [2]int32{int32(i * 3), 3}
			require.NoError(t, w.AddSemiStr(0, uint32(i), links, "region", []byte(fmt.Sprintf("eu-%d", i%4))))
			require.NoError(t, w.AddSemiInt(0, uint32(i), links, "tier", int64(i%3)))
		}
	})

	// 1. Verify key-major runs across multiple flushes + carried links.
	km, err := q.Km(0)
	require.NoError(t, err)
	require.Greater(t, len(km), 1, "expected multiple key-major flushes")

	runs := loadKmRuns(t, q, 0, "region")
	totalOwners := 0
	for _, run := range runs {
		require.Len(t, run.Links, 2)
		for j, owner := range run.Owners {
			require.Equal(t, owner*3, run.Links[0][j])
			require.Equal(t, uint32(3), run.Links[1][j])
			require.Equal(t, []byte(fmt.Sprintf("eu-%d", owner%4)), run.Vals.Bytes(j, run.Dict))
			totalOwners++
		}
	}
	require.Equal(t, n, totalOwners)

	// 2. Verify row-major virtual EntriesTable via SemiEntryRange.
	ctx := context.Background()
	semi := q.F.Semi[0]
	require.GreaterOrEqual(t, semi.EntriesTable, 0)
	eLo, eHi, _, err := q.F.SemiEntryRange(0, 10, 20)
	require.NoError(t, err)
	require.Less(t, eLo, eHi)

	require.NoError(t, q.LoadRows(ctx, []cg.RowSel{{
		T:    semi.EntriesTable,
		Cols: []int{cg.AtOwner, cg.AtKey, cg.AtStr, cg.AtInt},
		Ivs:  []cg.Interval{{Lo: eLo, Hi: eHi}},
	}}))
	colOwner, _ := q.Column(semi.EntriesTable, cg.AtOwner)
	foundOwners := 0
	for r := eLo; r < eHi; r++ {
		o, ok, err := colOwner.Int(r)
		require.NoError(t, err)
		require.True(t, ok)
		if o >= 10 && o < 20 {
			foundOwners++
		}
	}
	require.Equal(t, 20, foundOwners) // 2 attrs per owner * 10 owners
}

func TestEdgeAndErrorCases(t *testing.T) {
	// Empty 0-row table + all-null column.
	schema := &cg.FileSchema{
		Tables: []cg.FileTable{{
			Name: "empty_and_nulls",
			Cols: []cg.FileCol{
				{Name: "x", Phys: cg.PhysInt64, Enc: cg.ColEncDeltaInt, Nullable: true},
				{Name: "s", Phys: cg.PhysBytes, Enc: cg.ColEncDictStr, Nullable: true},
			},
			Groups: []cg.FileGroup{
				{Name: "g", Cols: []int{0, 1}, Enc: cg.GroupStructured, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: -1},
			},
		}},
	}

	_, qEmpty, _, _ := writeAndOpen(t, schema, cgwrite.Options{}, func(cgwrite.Writer) {})
	require.Equal(t, uint32(0), qEmpty.Rows(0))

	_, qNulls, _, _ := writeAndOpen(t, schema, cgwrite.Options{}, func(w cgwrite.Writer) {
		for i := 0; i < 10; i++ {
			w.AppendNull(0, 0)
			w.AppendNull(0, 1)
			require.NoError(t, w.EndRow(0))
		}
	})
	ctx := context.Background()
	require.NoError(t, qNulls.LoadRows(ctx, []cg.RowSel{{T: 0, Ivs: []cg.Interval{{Lo: 0, Hi: 10}}}}))
	colX, _ := qNulls.Column(0, 0)
	colS, _ := qNulls.Column(0, 1)
	require.True(t, colX.AllNull(0))
	require.True(t, colS.AllNull(0))
	_, ok, err := colX.Int(0)
	require.NoError(t, err)
	require.False(t, ok)

	// Out-of-range lookups.
	_, err = qNulls.Group(99, 0)
	require.Error(t, err)
	_, err = qNulls.Column(0, 99)
	require.Error(t, err)
	_, err = qNulls.Km(99)
	require.Error(t, err)

	// Corrupt / truncated trailers.
	_, err = cg.ParseTrailer([]byte("short"))
	require.Error(t, err)
	_, err = cg.ParseTrailer([]byte{0, 0, 0, 0, 1, 4, 'B', 'A', 'D', '!'})
	require.Error(t, err)
	_, err = cg.ParseTrailer([]byte{0, 0, 0, 0, 1, 99, 'T', 'C', 'G', '1'})
	require.Error(t, err)
	_, err = cg.Open(ctx, bytesRangeReader([]byte("tiny")), 4)
	require.Error(t, err)
}
