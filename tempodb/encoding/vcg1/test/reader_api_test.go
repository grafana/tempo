package cg_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgwrite"
)

func TestReaderOptionsCacheEvictionAndAnchors(t *testing.T) {
	s := parseSchema(t, `
		table records (
			id    i64   plain zone,
			tag   bytes dict  zone,
			attrs semi
		)
		group core     (id, tag)  page=128 chunk=512
		group attrs_rm (attrs) rm page=256
		group attrs_km (attrs) km flush=1k
	`)

	const n = 150
	var memPeak int
	raw, res := writeFile(t, s, cgwrite.Options{PageBytes: 128, ChunkBytes: 512, AttrPageBytes: 256, KmBytes: 1024}, func(w *rowWriter) {
		for i := 0; i < n; i++ {
			w.row("records", i*10, fmt.Sprintf("tag-%02d", i%10))
			w.semi(0, i, "lat", float64(i)*0.5)
			w.semi(0, i, "ok", i%2 == 0)
			w.semiNone(0, i, "empty", cg.VTEmpty)
			w.semi(0, i, "tags", [][]byte{[]byte("a"), []byte("b")})
			w.semi(0, i, "empty_arr", [][]byte(nil))
			if m := w.w.MemBytes(); m > memPeak {
				memPeak = m
			}
		}
	})
	require.Greater(t, memPeak, 0)

	ctx := context.Background()
	sharedDec, err := zstd.NewReader(nil)
	require.NoError(t, err)
	defer sharedDec.Close()

	rd, err := cg.Open(ctx, bytesRangeReader(raw), int64(len(raw)),
		cg.WithWindow(4096),
		cg.WithDecoder(sharedDec),
	)
	require.NoError(t, err)
	defer rd.Close()

	require.Equal(t, int64(len(raw)), rd.Size())
	require.Equal(t, int(res.FooterLen), rd.FooterLen())

	footerStart := int64(len(raw)) - cg.TrailerLen - int64(res.FooterLen)
	f, err := cg.DecodeFooter(sharedDec, raw[footerStart:footerStart+int64(res.FooterLen)])
	require.NoError(t, err)

	q := rd.NewRequestWithFooter(f)
	q.CountRead(int(res.FooterLen))
	st := q.Stats()
	require.Equal(t, int64(1), st.Requests)
	var st2 cg.Stats
	st2.Add(st)
	require.Equal(t, st, st2)

	colID, err := q.Column(0, 0)
	require.NoError(t, err)
	require.Greater(t, colID.NumPages(), 2)
	p0 := colID.Page(0)
	require.Equal(t, uint32(0), p0.First)
	require.NotEmpty(t, colID.PageIntervals(func(int) bool { return true }))

	require.NoError(t, q.LoadRows(ctx, []cg.RowSel{{T: 0, Cols: []int{0, 1}, Ivs: []cg.Interval{{Lo: 0, Hi: n}}}}))
	q.DropPagesBefore(0, p0.Rows)

	latID, ok := f.KeyID(0, "lat")
	require.True(t, ok)
	okID, ok := f.KeyID(0, "ok")
	require.True(t, ok)
	emptyID, ok := f.KeyID(0, "empty")
	require.True(t, ok)
	latRefs, err := q.KeyRuns(0, latID, 0, n)
	require.NoError(t, err)
	okRefs, err := q.KeyRuns(0, okID, 0, n)
	require.NoError(t, err)
	emptyRefs, err := q.KeyRuns(0, emptyID, 0, n)
	require.NoError(t, err)
	require.NoError(t, q.Load(ctx, nil, append(append(latRefs, okRefs...), emptyRefs...)))

	for _, ref := range latRefs {
		require.NotEmpty(t, q.Run(ref).Vals.Floats)
		q.DropRun(ref)
		require.Nil(t, q.Run(ref))
	}
	for _, ref := range okRefs {
		require.NotEmpty(t, q.Run(ref).Vals.Bools)
	}
	for _, ref := range emptyRefs {
		require.Nil(t, q.Run(ref).Vals)
	}

	anchors, err := f.BuildAnchors(0, 0, []int{0})
	require.NoError(t, err)
	require.NotEmpty(t, anchors)

	eLo, eHi, _, err := f.SemiEntryRange(0, 0, 10)
	require.NoError(t, err)
	elLo, elHi, _, err := f.SemiElemRange(0, eLo, eHi)
	require.NoError(t, err)
	require.Less(t, elLo, elHi)
}

type failWriter struct {
	limit int
	n     int
}

func (f *failWriter) Write(p []byte) (int, error) {
	if f.n+len(p) > f.limit {
		return 0, errors.New("disk full")
	}
	f.n += len(p)
	return len(p), nil
}

type errRRFunc func(context.Context, int64, []byte) error

func (f errRRFunc) ReadRange(ctx context.Context, off int64, dst []byte) error { return f(ctx, off, dst) }

func TestMultiTableAnchorsAndErrorPaths(t *testing.T) {
	s := parseSchema(t, `
		table parent (
			ts          i64 delta zone,
			first_child i32 delta zone
		)
		group p (ts, first_child) page=64 chunk=256

		table child (
			val i32 plain
		)
		group c (val) page=64 chunk=256
	`)

	f := writeAndOpen(t, s, cgwrite.Options{PageBytes: 64, ChunkBytes: 256}, func(w *rowWriter) {
		for i := 0; i < 100; i++ {
			w.row("parent", i*10, i*2)
			w.row("child", i*2)
			w.row("child", i*2+1)
		}
	})

	ctx := context.Background()
	anchors, err := f.q.F.BuildAnchors(0, 0, []int{0, 1})
	require.NoError(t, err)
	require.NotEmpty(t, anchors)

	iv, err := f.q.SortedBounds(ctx, 0, 0, cg.Interval{Lo: 5000, Hi: 6000})
	require.NoError(t, err)
	require.Equal(t, iv.Lo, iv.Hi)
	iv, err = f.q.SortedBounds(ctx, 0, 0, cg.Interval{Lo: 100, Hi: 100})
	require.NoError(t, err)
	require.Equal(t, iv.Lo, iv.Hi)

	col := f.col("parent", "ts")
	_, _, err = col.At(99999)
	require.Error(t, err)
	_, _, err = col.Int(99999)
	require.Error(t, err)
	_, _, err = col.Bytes(99999)
	require.Error(t, err)
	require.Nil(t, col.Dict().Get(99999))
	require.Equal(t, -1, col.Group.PageOf(99999))

	_, err = cg.OpenKnown(bytesRangeReader(f.raw), int64(len(f.raw)), uint32(len(f.raw)))
	require.Error(t, err)

	_, err = cgwrite.New(&bytes.Buffer{}, nil, cgwrite.Options{})
	require.Error(t, err)
	_, err = cgwrite.New(&failWriter{limit: 0}, s, cgwrite.Options{PartBytes: 4})
	require.Error(t, err)

	// Row-major only semi-structured column (no key-major group).
	rmOnly := parseSchema(t, `
		table t (
			x i32  plain,
			a semi
		)
		group g  (x)
		group rm (a) rm
	`)
	writeFile(t, rmOnly, cgwrite.Options{}, func(w *rowWriter) {
		w.row("t", 1)
		w.semi(0, 0, "k", "v")
		w.semi(0, 0, "i", 1)
		w.semi(0, 0, "d", 1.5)
		w.semi(0, 0, "b", true)
		w.semiNone(0, 0, "n", cg.VTEmpty)
		w.semi(0, 0, "arr", [][]byte{[]byte("x")})
		w.semi(0, 0, "iarr", []int64{1, 2})
		w.semi(0, 0, "darr", []float64{1.5})
		w.semi(0, 0, "barr", []bool{true})
	})

	// Unstored column + Footer out-of-range helpers + OpenKnown error paths.
	unstored := parseSchema(t, `
		table u (
			stored   i32   plain,
			unstored bytes raw null
		)
		group g (stored)
	`)
	uF := writeAndOpen(t, unstored, cgwrite.Options{}, func(w *rowWriter) {
		w.w.AppendI32(0, 0, 42)
		require.NoError(t, w.w.EndRow(0))
	})

	require.Contains(t, uF.q.F.TableName(99), "table#99")
	require.Nil(t, uF.q.F.Cols(99))
	require.Nil(t, uF.q.F.StoredCols(99))
	_, _, ok := uF.q.F.ColumnGroup(99, 0)
	require.False(t, ok)
	_, ok = uF.q.F.KeyID(99, "x")
	require.False(t, ok)
	_, err = uF.q.F.DecodeGroup(99, 0)
	require.Error(t, err)
	kmNil, err := uF.q.F.DecodeKm(99)
	require.NoError(t, err)
	require.Nil(t, kmNil)
	_, _, _, err = uF.q.F.SemiEntryRange(99, 0, 1)
	require.Error(t, err)
	_, _, _, err = uF.q.F.SemiElemRange(99, 0, 1)
	require.Error(t, err)
	_, err = uF.q.F.BuildAnchors(0, 0, []int{0})
	require.Error(t, err)

	uCol := uF.col("u", "unstored")
	require.Nil(t, uCol.Group)
	require.Equal(t, 0, uCol.NumPages())
	require.Nil(t, uCol.PageIntervals(func(int) bool { return true }))
	_, _, err = uCol.At(0)
	require.Error(t, err)
	require.NoError(t, uF.q.Load(ctx, []cg.PageSel{{T: 0, C: 1, Pages: []int{0}}}, nil))
	uF.load("u", "unstored")
	iv2, err := uF.q.SortedBounds(ctx, 0, 1, cg.Interval{Lo: 0, Hi: 1})
	require.NoError(t, err)
	require.Equal(t, cg.Interval{}, iv2)

	errRR := errRRFunc(func(context.Context, int64, []byte) error { return errors.New("io fail") })
	_, err = cg.Open(ctx, errRR, int64(len(uF.raw)))
	require.Error(t, err)
	badRd, err := cg.OpenKnown(errRR, int64(len(uF.raw)), uF.res.FooterLen)
	require.NoError(t, err)
	defer badRd.Close()
	_, err = badRd.NewRequest(ctx)
	require.Error(t, err)

	corrupt := append([]byte(nil), uF.raw...)
	corrupt[len(corrupt)-1] = '!'
	cRd, err := cg.OpenKnown(bytesRangeReader(corrupt), int64(len(corrupt)), uF.res.FooterLen)
	require.NoError(t, err)
	defer cRd.Close()
	_, err = cRd.NewRequest(ctx)
	require.Error(t, err)

	// Sweep failWriter limits to hit Close() error branches.
	smallRaw, _ := writeFile(t, s, cgwrite.Options{PageBytes: 64, ChunkBytes: 256, PartBytes: 8}, func(w *rowWriter) {
		for i := 0; i < 20; i++ {
			w.row("parent", i, i)
		}
	})
	for _, lim := range []int{4, 32, len(smallRaw) - 20, len(smallRaw) - 5} {
		fw2, err := cgwrite.New(&failWriter{limit: lim}, s, cgwrite.Options{PageBytes: 64, ChunkBytes: 256, PartBytes: 8})
		if err != nil {
			continue
		}
		var werr error
		for i := 0; i < 20 && werr == nil; i++ {
			fw2.AppendI64(0, 0, int64(i))
			fw2.AppendI32(0, 1, int32(i))
			werr = fw2.EndRow(0)
		}
		if werr == nil {
			_, werr = fw2.Close()
		}
		require.Error(t, werr)
	}
}

func TestReaderLoadAndCorruptionErrors(t *testing.T) {
	s := parseSchema(t, `
		table t (
			id i64   delta zone,
			s  bytes dict,
			a  semi
		)
		group g  (id, s) page=64 chunk=256
		group km (a) km  carry=(id) flush=1k
	`)
	f := writeAndOpen(t, s, cgwrite.Options{PageBytes: 64, ChunkBytes: 256}, func(w *rowWriter) {
		for i := 0; i < 40; i++ {
			w.row("t", i*10, fmt.Sprintf("v-%d", i%5))
			w.semiLinks(0, i, [2]int32{int32(i), 0}, "k", "val")
		}
	})

	ctx := context.Background()
	calls := 0
	failOnSecond := errRRFunc(func(_ context.Context, off int64, dst []byte) error {
		calls++
		if calls > 1 {
			return errors.New("footer io fail")
		}
		copy(dst, f.raw[off:off+int64(len(dst))])
		return nil
	})
	rd2, err := cg.Open(ctx, failOnSecond, int64(len(f.raw)))
	require.NoError(t, err)
	defer rd2.Close()
	_, err = rd2.NewRequest(ctx)
	require.Error(t, err)

	badTrailer := append([]byte(nil), f.raw...)
	badTrailer[len(badTrailer)-1] = '?'
	_, err = cg.Open(ctx, bytesRangeReader(badTrailer), int64(len(badTrailer)))
	require.Error(t, err)

	badFooter := append([]byte(nil), f.raw...)
	badFooter[len(badFooter)-cg.TrailerLen-5] ^= 0xff
	rdBadF, err := cg.Open(ctx, bytesRangeReader(badFooter), int64(len(badFooter)))
	require.NoError(t, err)
	defer rdBadF.Close()
	_, err = rdBadF.NewRequest(ctx)
	require.Error(t, err)

	_, err = f.q.Group(0, 99)
	require.Error(t, err)
	_, err = f.q.KeyRuns(99, 0, 0, 10)
	require.Error(t, err)
	require.Error(t, f.q.Load(ctx, []cg.PageSel{{T: 99, C: 0, Pages: []int{0}}}, nil))
	require.Error(t, f.q.Load(ctx, nil, []cg.RunRef{{Level: 99, Flush: 0, Run: 0}}))
	require.Error(t, f.q.Load(ctx, nil, []cg.RunRef{{Level: 0, Flush: 99, Run: 0}}))
	require.Error(t, f.q.Load(ctx, nil, []cg.RunRef{{Level: 0, Flush: 0, Run: 99}}))
	require.Error(t, f.q.LoadRows(ctx, []cg.RowSel{{T: 99, Cols: []int{0}, Ivs: []cg.Interval{{Lo: 0, Hi: 1}}}}))
	require.NoError(t, f.q.LoadRows(ctx, []cg.RowSel{{T: 0, Ivs: nil}}))

	// Corrupt entire data region.
	corruptData := append([]byte(nil), f.raw...)
	footerOff := len(f.raw) - cg.TrailerLen - f.rd.FooterLen()
	for i := 4; i < footerOff; i++ {
		corruptData[i] ^= 0xaa
	}
	rdC, err := cg.Open(ctx, bytesRangeReader(corruptData), int64(len(corruptData)))
	require.NoError(t, err)
	defer rdC.Close()
	qC, err := rdC.NewRequest(ctx)
	require.NoError(t, err)
	require.Error(t, qC.LoadRows(ctx, []cg.RowSel{{T: 0, Cols: []int{0, 1}, Ivs: []cg.Interval{{Lo: 0, Hi: 10}}}}))
	require.Error(t, qC.Load(ctx, nil, []cg.RunRef{{Level: 0, Flush: 0, Run: 0}}))

	// Backend error during data Load.
	dataFails := errRRFunc(func(_ context.Context, off int64, dst []byte) error {
		if int(off) < footerOff {
			return errors.New("data read fail")
		}
		copy(dst, f.raw[off:off+int64(len(dst))])
		return nil
	})
	rdDF, err := cg.Open(ctx, dataFails, int64(len(f.raw)))
	require.NoError(t, err)
	defer rdDF.Close()
	qDF, err := rdDF.NewRequest(ctx)
	require.NoError(t, err)
	require.Error(t, qDF.LoadRows(ctx, []cg.RowSel{{T: 0, Cols: []int{0}, Ivs: []cg.Interval{{Lo: 0, Hi: 10}}}}))
	_, err = qDF.SortedBounds(ctx, 0, 0, cg.Interval{Lo: 55, Hi: 155})
	require.Error(t, err)

	dec, err := zstd.NewReader(nil)
	require.NoError(t, err)
	defer dec.Close()
	rdW, err := cg.Open(ctx, bytesRangeReader(f.raw), int64(len(f.raw)), cg.WithWindow(0), cg.WithDecoder(dec))
	require.NoError(t, err)
	rdW.Close()

	// Sweep failWriter on semi-structured AddSemi* + Close() error paths.
	semiSchema := parseSchema(t, `
		table s (
			id i32 plain,
			a  semi
		)
		group g  (id)   page=32 chunk=64
		group rm (a) rm page=32
		group km (a) km flush=32
	`)
	semiOpts := cgwrite.Options{PageBytes: 32, AttrPageBytes: 32, ChunkBytes: 64, KmBytes: 32, PartBytes: 8}
	fullSemi, _ := writeFile(t, semiSchema, semiOpts, func(w *rowWriter) {
		for i := 0; i < 10; i++ {
			w.row("s", i)
			w.semi(0, i, "s", "v")
			w.semi(0, i, "i", i)
			w.semi(0, i, "d", float64(i))
			w.semi(0, i, "b", true)
			w.semiNone(0, i, "n", cg.VTEmpty)
			w.semi(0, i, "a", [][]byte{[]byte("x"), []byte("y")})
		}
	})
	for lim := 8; lim < len(fullSemi); lim += max(1, len(fullSemi)/12) {
		fwS, err := cgwrite.New(&failWriter{limit: lim}, semiSchema, semiOpts)
		if err != nil {
			continue
		}
		var werr error
		for i := 0; i < 10 && werr == nil; i++ {
			fwS.AppendI32(0, 0, int32(i))
			if werr = fwS.EndRow(0); werr != nil {
				break
			}
			if werr = fwS.AddSemiStr(0, uint32(i), [2]int32{}, "s", []byte("v")); werr != nil {
				break
			}
			if werr = fwS.AddSemiInt(0, uint32(i), [2]int32{}, "i", int64(i)); werr != nil {
				break
			}
			if werr = fwS.AddSemiDouble(0, uint32(i), [2]int32{}, "d", float64(i)); werr != nil {
				break
			}
			if werr = fwS.AddSemiBool(0, uint32(i), [2]int32{}, "b", true); werr != nil {
				break
			}
			if werr = fwS.AddSemiNone(0, uint32(i), [2]int32{}, "n", cg.VTEmpty); werr != nil {
				break
			}
			if werr = fwS.AddSemiStrArray(0, uint32(i), [2]int32{}, "a", [][]byte{[]byte("x"), []byte("y")}); werr != nil {
				break
			}
			if werr = fwS.AddSemiIntArray(0, uint32(i), [2]int32{}, "ia", []int64{1, 2}); werr != nil {
				break
			}
			if werr = fwS.AddSemiDoubleArray(0, uint32(i), [2]int32{}, "da", []float64{1.5}); werr != nil {
				break
			}
			werr = fwS.AddSemiBoolArray(0, uint32(i), [2]int32{}, "ba", []bool{true, false})
		}
		if werr == nil {
			_, werr = fwS.Close()
		}
		require.Error(t, werr)
	}

	// Corrupt individual buffers inside a valid key-major run and structured group.
	km, err := f.q.Km(0)
	require.NoError(t, err)
	runMeta := km[0].Runs[0]
	rb, err := cg.ParseRunHeader(f.raw[runMeta.Off:runMeta.Off+int64(runMeta.Len)], runMeta.Off)
	require.NoError(t, err)
	for _, off := range []int64{rb.Owner.Off, rb.Dict.Off, rb.Val.Off, rb.Links[0].Off} {
		if off <= 0 {
			continue
		}
		mut := append([]byte(nil), f.raw...)
		mut[off] ^= 0xff
		if int(off+1) < len(mut) {
			mut[off+1] ^= 0xff
		}
		rdM, err := cg.Open(ctx, bytesRangeReader(mut), int64(len(mut)))
		require.NoError(t, err)
		qM, err := rdM.NewRequest(ctx)
		require.NoError(t, err)
		require.Error(t, qM.Load(ctx, nil, []cg.RunRef{{Level: 0, Flush: 0, Run: 0}}))
		rdM.Close()
	}

	g0, err := f.q.Group(0, 0)
	require.NoError(t, err)
	for _, off := range []int64{g0.Chunks[0].Dicts[1].Off, g0.Pages[0].Bufs[0].Off, g0.Pages[0].Bufs[1].Off} {
		if off <= 0 {
			continue
		}
		mut := append([]byte(nil), f.raw...)
		mut[off] ^= 0xff
		mut[off+1] ^= 0xff
		rdM, err := cg.Open(ctx, bytesRangeReader(mut), int64(len(mut)))
		require.NoError(t, err)
		qM, err := rdM.NewRequest(ctx)
		require.NoError(t, err)
		require.Error(t, qM.LoadRows(ctx, []cg.RowSel{{T: 0, Cols: []int{0, 1}, Ivs: []cg.Interval{{Lo: 0, Hi: 5}}}}))
		rdM.Close()
	}
}
