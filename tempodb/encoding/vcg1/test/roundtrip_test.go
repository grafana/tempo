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
	s := parseSchema(t, `
		table items (
			id    bytes raw   zone,
			ts    i64   delta zone,
			label bytes dict  null,
			score f64   plain null,
			ok    bool  plain,
			props semi
		)
		group core     (id, ts, ok)   page=64k chunk=4m
		group extra    (label, score) cutWith=core
		group props_rm (props) rm     page=4m
		group props_km (props) km
	`)

	const n = 50
	f := writeAndOpen(t, s, cgwrite.Options{}, func(w *rowWriter) {
		for i := 0; i < n; i++ {
			w.row("items", []byte{byte(i), byte(i + 1)}, 1000+i*10, opt(i%2 == 0, "even"), opt(i%2 == 0, float64(i)*1.5), i%3 == 0)
			w.semi(0, i, "env", "dev")
			w.semi(0, i, "seq", i*2)
		}
	})

	require.Equal(t, uint32(n), f.q.Rows(0))
	require.Equal(t, s, f.q.F.Schema)
	require.Equal(t, []string{"env", "seq"}, f.q.F.Keys[0])

	f.load("items")
	for i := uint32(0); i < n; i++ {
		require.Equal(t, []byte{byte(i), byte(i + 1)}, f.bytes("items", "id", i))
		require.Equal(t, int64(1000+i*10), f.i64("items", "ts", i))
		if i%2 == 0 {
			require.Equal(t, "even", f.str("items", "label", i))
			require.InDelta(t, float64(i)*1.5, f.f64("items", "score", i), 1e-9)
		} else {
			require.True(t, f.isNull("items", "label", i))
			require.True(t, f.isNull("items", "score", i))
		}
		require.Equal(t, i%3 == 0, f.boolVal("items", "ok", i))
	}

	envRuns := f.kmRuns(0, "env")
	require.Len(t, envRuns, 1)
	require.Len(t, envRuns[0].Owners, n)
	for i := 0; i < n; i++ {
		require.Equal(t, uint32(i), envRuns[0].Owners[i])
		require.Equal(t, []byte("dev"), envRuns[0].Vals.Bytes(i, envRuns[0].Dict))
	}

	seqRuns := f.kmRuns(0, "seq")
	require.Len(t, seqRuns, 1)
	for i := 0; i < n; i++ {
		require.Equal(t, int64(i*2), seqRuns[0].Vals.Ints[i])
	}
}

func TestMultiChunkDictAndFallback(t *testing.T) {
	s := parseSchema(t, `
		table events (
			seq       i32   plain   zone,
			kind      i32   dictInt,
			low_card  bytes dict,
			high_card bytes dict
		)
		group main (seq, kind, low_card) page=256 chunk=512
		group side (high_card)           cutWith=main
	`)

	const n = 400
	f := writeAndOpen(t, s, cgwrite.Options{PageBytes: 256, ChunkBytes: 512}, func(w *rowWriter) {
		for i := 0; i < n; i++ {
			w.row("events", i, i%5, fmt.Sprintf("k-%d", i%7), fmt.Sprintf("unique-value-%06d", i))
		}
	})

	g, err := f.q.Group(0, 0)
	require.NoError(t, err)
	require.Greater(t, len(g.Chunks), 1)
	require.Greater(t, len(g.Pages), 2)

	f.load("events")
	colLow := f.col("events", "low_card")
	code, found := colLow.Dict().Lookup([]byte("k-3"))
	require.True(t, found)
	require.Equal(t, []byte("k-3"), colLow.Dict().Get(code))

	for i := uint32(0); i < n; i++ {
		require.Equal(t, int64(i), f.i64("events", "seq", i))
		require.Equal(t, int64(i%5), f.i64("events", "kind", i))
		require.Equal(t, fmt.Sprintf("k-%d", i%7), f.str("events", "low_card", i))
		require.Equal(t, fmt.Sprintf("unique-value-%06d", i), f.str("events", "high_card", i))
	}
}

func TestZonesSortedBoundsAndOpenKnown(t *testing.T) {
	s := parseSchema(t, `
		table series (
			ts i64 delta zone
		)
		group main (ts) page=128 chunk=512
	`)

	const n = 300
	raw, res := writeFile(t, s, cgwrite.Options{PageBytes: 128, ChunkBytes: 512}, func(w *rowWriter) {
		for i := 0; i < n; i++ {
			w.row("series", i*10)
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
	require.Equal(t, cg.ZoneInt, colTS.Zone(0).Kind)
	require.Equal(t, int64(0), colTS.Zone(0).Min)

	iv, err := q.SortedBounds(ctx, 0, 0, cg.Interval{Lo: 500, Hi: 1200})
	require.NoError(t, err)
	require.Equal(t, cg.Interval{Lo: 50, Hi: 120}, iv)
}

func TestSemiRowMajorCarryAndMultiFlush(t *testing.T) {
	s := parseSchema(t, `
		table parents (
			first_child i32 delta,
			child_count i32 plain,
			attrs       semi
		)
		group core     (first_child, child_count) page=64k chunk=4m
		group attrs_rm (attrs) rm                 page=1k
		group attrs_km (attrs) km                 carry=(first_child, child_count) flush=1k
	`)

	const n = 200
	f := writeAndOpen(t, s, cgwrite.Options{KmBytes: 1024, AttrPageBytes: 1024}, func(w *rowWriter) {
		for i := 0; i < n; i++ {
			w.row("parents", i*3, 3)
			links := [2]int32{int32(i * 3), 3}
			w.semiLinks(0, i, links, "region", fmt.Sprintf("eu-%d", i%4))
			w.semiLinks(0, i, links, "tier", i%3)
		}
	})

	km, err := f.q.Km(0)
	require.NoError(t, err)
	require.Greater(t, len(km), 1)

	totalOwners := 0
	for _, run := range f.kmRuns(0, "region") {
		require.Len(t, run.Links, 2)
		for j, owner := range run.Owners {
			require.Equal(t, owner*3, run.Links[0][j])
			require.Equal(t, uint32(3), run.Links[1][j])
			require.Equal(t, []byte(fmt.Sprintf("eu-%d", owner%4)), run.Vals.Bytes(j, run.Dict))
			totalOwners++
		}
	}
	require.Equal(t, n, totalOwners)

	// Verify row-major virtual EntriesTable via SemiEntryRange.
	semi := f.q.F.Semi[0]
	eLo, eHi, _, err := f.q.F.SemiEntryRange(0, 10, 20)
	require.NoError(t, err)
	require.Less(t, eLo, eHi)

	require.NoError(t, f.q.LoadRows(context.Background(), []cg.RowSel{{
		T:    semi.EntriesTable,
		Cols: []int{cg.AtOwner, cg.AtKey, cg.AtStr, cg.AtInt},
		Ivs:  []cg.Interval{{Lo: eLo, Hi: eHi}},
	}}))
	colOwner, _ := f.q.Column(semi.EntriesTable, cg.AtOwner)
	foundOwners := 0
	for r := eLo; r < eHi; r++ {
		o, ok, err := colOwner.Int(r)
		require.NoError(t, err)
		require.True(t, ok)
		if o >= 10 && o < 20 {
			foundOwners++
		}
	}
	require.Equal(t, 20, foundOwners)
}

func TestEdgeAndErrorCases(t *testing.T) {
	s := parseSchema(t, `
		table empty_and_nulls (
			x i64   delta null,
			s bytes dict  null
		)
		group g (x, s)
	`)

	fEmpty := writeAndOpen(t, s, cgwrite.Options{}, func(*rowWriter) {})
	require.Equal(t, uint32(0), fEmpty.q.Rows(0))

	fNulls := writeAndOpen(t, s, cgwrite.Options{}, func(w *rowWriter) {
		for i := 0; i < 10; i++ {
			w.row("empty_and_nulls", nil, nil)
		}
	})
	fNulls.load("empty_and_nulls")
	require.True(t, fNulls.col("empty_and_nulls", "x").AllNull(0))
	require.True(t, fNulls.col("empty_and_nulls", "s").AllNull(0))
	require.True(t, fNulls.isNull("empty_and_nulls", "x", 0))

	_, err := fNulls.q.Group(99, 0)
	require.Error(t, err)
	_, err = fNulls.q.Column(0, 99)
	require.Error(t, err)
	_, err = fNulls.q.Km(99)
	require.Error(t, err)

	_, err = cg.ParseTrailer([]byte("short"))
	require.Error(t, err)
	_, err = cg.ParseTrailer([]byte{0, 0, 0, 0, 1, 4, 'B', 'A', 'D', '!'})
	require.Error(t, err)
	_, err = cg.ParseTrailer([]byte{0, 0, 0, 0, 1, 99, 'T', 'C', 'G', '1'})
	require.Error(t, err)
	_, err = cg.Open(context.Background(), bytesRangeReader([]byte("tiny")), 4)
	require.Error(t, err)
}

func TestSemiArraysRoundTrip(t *testing.T) {
	s := parseSchema(t, `
		table docs (
			id    i32  plain,
			attrs semi
		)
		group core     (id)
		group attrs_rm (attrs) rm
		group attrs_km (attrs) km
	`)

	f := writeAndOpen(t, s, cgwrite.Options{}, func(w *rowWriter) {
		for i := 0; i < 3; i++ {
			w.row("docs", i)
			w.semi(0, i, "s_arr", [][]byte{[]byte("a"), []byte(fmt.Sprintf("b%d", i))})
			w.semi(0, i, "i_arr", []int64{int64(i * 10), int64(i*10 + 1)})
			w.semi(0, i, "d_arr", []float64{float64(i) + 0.5, float64(i) + 1.5})
			w.semi(0, i, "b_arr", []bool{i%2 == 0, i%2 != 0})
			w.semi(0, i, "e_arr", []int64(nil))
			w.semi(0, i, "e_dbl", []float64(nil))
			w.semi(0, i, "e_bool", []bool(nil))
		}
	})

	// 1. Verify key-major exploded runs for all 4 typed arrays + empty array.
	sRuns := f.kmRuns(0, "s_arr")
	require.Len(t, sRuns, 1)
	require.Equal(t, []uint32{0, 0, 1, 1, 2, 2}, sRuns[0].Owners)
	require.Equal(t, []byte("b2"), sRuns[0].Vals.Bytes(5, sRuns[0].Dict))

	iRuns := f.kmRuns(0, "i_arr")
	require.Equal(t, []int64{0, 1, 10, 11, 20, 21}, iRuns[0].Vals.Ints)

	dRuns := f.kmRuns(0, "d_arr")
	require.Equal(t, []float64{0.5, 1.5, 1.5, 2.5, 2.5, 3.5}, dRuns[0].Vals.Floats)

	bRuns := f.kmRuns(0, "b_arr")
	require.Equal(t, []bool{true, false, false, true, true, false}, bRuns[0].Vals.Bools)

	eRuns := f.kmRuns(0, "e_arr")
	require.Equal(t, uint8(cg.VTEmptyArr), eRuns[0].Meta.VType)
	require.Nil(t, eRuns[0].Vals)
	require.Equal(t, []uint32{0, 1, 2}, eRuns[0].Owners)

	// 2. Verify row-major EntriesTable + ElemsTable for all 4 typed arrays.
	ctx := context.Background()
	semi := f.q.F.Semi[0]
	eLo, eHi, _, err := f.q.F.SemiEntryRange(0, 0, 3)
	require.NoError(t, err)
	elLo, elHi, _, err := f.q.F.SemiElemRange(0, eLo, eHi)
	require.NoError(t, err)
	require.Equal(t, uint32(24), elHi-elLo) // 3 owners * 4 non-empty arrays * 2 elements

	require.NoError(t, f.q.LoadRows(ctx, []cg.RowSel{
		{T: semi.EntriesTable, Ivs: []cg.Interval{{Lo: eLo, Hi: eHi}}},
		{T: semi.ElemsTable, Ivs: []cg.Interval{{Lo: elLo, Hi: elHi}}},
	}))

	colVType, _ := f.q.Column(semi.EntriesTable, cg.AtVType)
	colElAttr, _ := f.q.Column(semi.ElemsTable, cg.ElAttrRow)
	colElStr, _ := f.q.Column(semi.ElemsTable, cg.ElStr)
	colElInt, _ := f.q.Column(semi.ElemsTable, cg.ElInt)
	colElDbl, _ := f.q.Column(semi.ElemsTable, cg.ElDbl)
	colElBool, _ := f.q.Column(semi.ElemsTable, cg.ElBool)

	var gotStr []string
	var gotInt []int64
	var gotDbl []float64
	var gotBool []bool
	for r := elLo; r < elHi; r++ {
		attrRow, ok, err := colElAttr.Int(r)
		require.NoError(t, err)
		require.True(t, ok)
		vt, ok, err := colVType.Int(uint32(attrRow))
		require.NoError(t, err)
		require.True(t, ok)

		switch uint8(vt) {
		case cg.VTStrArr:
			v, ok, err := colElStr.Bytes(r)
			require.NoError(t, err)
			require.True(t, ok)
			gotStr = append(gotStr, string(v))
		case cg.VTIntArr:
			v, ok, err := colElInt.Int(r)
			require.NoError(t, err)
			require.True(t, ok)
			gotInt = append(gotInt, v)
		case cg.VTDoubleArr:
			p, idx, err := colElDbl.At(r)
			require.NoError(t, err)
			gotDbl = append(gotDbl, p.Floats[idx])
		case cg.VTBoolArr:
			p, idx, err := colElBool.At(r)
			require.NoError(t, err)
			gotBool = append(gotBool, p.Bools[idx])
		}
	}
	require.Equal(t, []string{"a", "b0", "a", "b1", "a", "b2"}, gotStr)
	require.Equal(t, []int64{0, 1, 10, 11, 20, 21}, gotInt)
	require.Equal(t, []float64{0.5, 1.5, 1.5, 2.5, 2.5, 3.5}, gotDbl)
	require.Equal(t, []bool{true, false, false, true, true, false}, gotBool)
}
