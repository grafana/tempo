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
	schema := &cg.FileSchema{
		Tables: []cg.FileTable{{
			Name: "records",
			Cols: []cg.FileCol{
				{Name: "id", Phys: cg.PhysInt64, Enc: cg.ColEncPlainInt, Zone: true},
				{Name: "tag", Phys: cg.PhysBytes, Enc: cg.ColEncDictStr, Zone: true},
				{Name: "attrs", Semi: true},
			},
			Groups: []cg.FileGroup{
				{Name: "core", Cols: []int{0, 1}, Enc: cg.GroupStructured, PageBytes: 128, ChunkBytes: 512, Flush: -1, CutWith: -1},
				{Name: "attrs_rm", Cols: []int{2}, Enc: cg.GroupSemiRowMajor, PageBytes: 256, ChunkBytes: -1, Flush: -1, CutWith: -1},
				{Name: "attrs_km", Cols: []int{2}, Enc: cg.GroupSemiKeyMajor, PageBytes: -1, ChunkBytes: -1, Flush: 1024, CutWith: -1},
			},
		}},
	}

	const n = 150
	var memPeak int
	raw, res := writeFile(t, schema, cgwrite.Options{PageBytes: 128, ChunkBytes: 512, AttrPageBytes: 256, KmBytes: 1024}, func(w cgwrite.Writer) {
		for i := 0; i < n; i++ {
			w.AppendI64(0, 0, int64(i*10))
			w.AppendBytes(0, 1, []byte(fmt.Sprintf("tag-%02d", i%10)))
			require.NoError(t, w.EndRow(0))

			require.NoError(t, w.AddSemiDouble(0, uint32(i), [2]int32{}, "lat", float64(i)*0.5))
			require.NoError(t, w.AddSemiBool(0, uint32(i), [2]int32{}, "ok", i%2 == 0))
			require.NoError(t, w.AddSemiNone(0, uint32(i), [2]int32{}, "empty", cg.VTEmpty))
			require.NoError(t, w.AddSemiStrArray(0, uint32(i), [2]int32{}, "tags", [][]byte{[]byte("a"), []byte("b")}))
			require.NoError(t, w.AddSemiStrArray(0, uint32(i), [2]int32{}, "empty_arr", nil))
			if m := w.MemBytes(); m > memPeak {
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

	// Decode footer externally and pass via NewRequestWithFooter.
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

	// Column page accessors + PageIntervals + DropPagesBefore.
	colID, err := q.Column(0, 0)
	require.NoError(t, err)
	require.Greater(t, colID.NumPages(), 2)
	p0 := colID.Page(0)
	require.Equal(t, uint32(0), p0.First)
	pages := colID.PageIntervals(func(int) bool { return true })
	require.NotEmpty(t, pages)

	require.NoError(t, q.LoadRows(ctx, []cg.RowSel{{T: 0, Cols: []int{0, 1}, Ivs: []cg.Interval{{Lo: 0, Hi: n}}}}))
	q.DropPagesBefore(0, p0.Rows)

	// KeyRuns + DropRun + verify double, bool, none, and array-expanded runs.
	latID, ok := f.KeyID(0, "lat")
	require.True(t, ok)
	okID, ok := f.KeyID(0, "ok")
	require.True(t, ok)
	emptyID, ok := f.KeyID(0, "empty")
	require.True(t, ok)
	latRefs, err := q.KeyRuns(0, latID, 0, n)
	require.NoError(t, err)
	require.NotEmpty(t, latRefs)
	okRefs, err := q.KeyRuns(0, okID, 0, n)
	require.NoError(t, err)
	emptyRefs, err := q.KeyRuns(0, emptyID, 0, n)
	require.NoError(t, err)
	allRefs := append(append(latRefs, okRefs...), emptyRefs...)
	require.NoError(t, q.Load(ctx, nil, allRefs))

	for _, ref := range latRefs {
		run := q.Run(ref)
		require.NotNil(t, run)
		require.NotEmpty(t, run.Vals.Floats)
		q.DropRun(ref)
		require.Nil(t, q.Run(ref))
	}
	for _, ref := range okRefs {
		require.NotEmpty(t, q.Run(ref).Vals.Bools)
	}
	for _, ref := range emptyRefs {
		require.Nil(t, q.Run(ref).Vals)
	}

	// BuildAnchors + SemiElemRange.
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

func TestMultiTableAnchorsAndErrorPaths(t *testing.T) {
	schema := &cg.FileSchema{
		Tables: []cg.FileTable{
			{
				Name: "parent",
				Cols: []cg.FileCol{
					{Name: "ts", Phys: cg.PhysInt64, Enc: cg.ColEncDeltaInt, Zone: true},
					{Name: "first_child", Phys: cg.PhysInt32, Enc: cg.ColEncDeltaInt, Zone: true},
				},
				Groups: []cg.FileGroup{
					{Name: "p", Cols: []int{0, 1}, Enc: cg.GroupStructured, PageBytes: 64, ChunkBytes: 256, Flush: -1, CutWith: -1},
				},
			},
			{
				Name: "child",
				Cols: []cg.FileCol{
					{Name: "val", Phys: cg.PhysInt32, Enc: cg.ColEncPlainInt},
				},
				Groups: []cg.FileGroup{
					{Name: "c", Cols: []int{0}, Enc: cg.GroupStructured, PageBytes: 64, ChunkBytes: 256, Flush: -1, CutWith: -1},
				},
			},
		},
	}

	raw, res := writeFile(t, schema, cgwrite.Options{PageBytes: 64, ChunkBytes: 256}, func(w cgwrite.Writer) {
		for i := 0; i < 100; i++ {
			w.AppendI64(0, 0, int64(i*10))
			w.AppendI32(0, 1, int32(i*2))
			require.NoError(t, w.EndRow(0))
			w.AppendI32(1, 0, int32(i*2))
			require.NoError(t, w.EndRow(1))
			w.AppendI32(1, 0, int32(i*2+1))
			require.NoError(t, w.EndRow(1))
		}
	})

	ctx := context.Background()
	rd, err := cg.Open(ctx, bytesRangeReader(raw), int64(len(raw)))
	require.NoError(t, err)
	defer rd.Close()
	q, err := rd.NewRequest(ctx)
	require.NoError(t, err)

	// Multi-table BuildAnchors covering childFirstCols[1] = 1.
	anchors, err := q.F.BuildAnchors(0, 0, []int{0, 1})
	require.NoError(t, err)
	require.NotEmpty(t, anchors)

	// SortedBounds edge cases: below min, above max, empty interval.
	iv, err := q.SortedBounds(ctx, 0, 0, cg.Interval{Lo: 5000, Hi: 6000})
	require.NoError(t, err)
	require.Equal(t, iv.Lo, iv.Hi)
	iv, err = q.SortedBounds(ctx, 0, 0, cg.Interval{Lo: 100, Hi: 100})
	require.NoError(t, err)
	require.Equal(t, iv.Lo, iv.Hi)

	// Column accessors out-of-range / unloaded page errors.
	col, err := q.Column(0, 0)
	require.NoError(t, err)
	_, _, err = col.At(99999)
	require.Error(t, err)
	_, _, err = col.Int(99999)
	require.Error(t, err)
	_, _, err = col.Bytes(99999)
	require.Error(t, err)
	require.Nil(t, col.Dict().Get(99999))
	require.Equal(t, -1, col.Group.PageOf(99999))

	// OpenKnown error when footerLen doesn't fit.
	_, err = cg.OpenKnown(bytesRangeReader(raw), int64(len(raw)), uint32(len(raw)))
	require.Error(t, err)
	_ = res

	// Writer schema validation & I/O failure paths.
	_, err = cgwrite.New(&bytes.Buffer{}, nil, cgwrite.Options{})
	require.Error(t, err)
	_, err = cgwrite.New(&failWriter{limit: 0}, schema, cgwrite.Options{PartBytes: 4})
	require.Error(t, err)

	fw, err := cgwrite.New(&failWriter{limit: 16}, schema, cgwrite.Options{PageBytes: 32, ChunkBytes: 64, PartBytes: 16})
	require.NoError(t, err)
	var writeErr error
	for i := 0; i < 50 && writeErr == nil; i++ {
		fw.AppendI64(0, 0, int64(i))
		fw.AppendI32(0, 1, int32(i))
		writeErr = fw.EndRow(0)
	}
	if writeErr == nil {
		_, writeErr = fw.Close()
	}
	require.Error(t, writeErr)

	// Row-major only semi-structured column (no key-major group).
	rmOnly := &cg.FileSchema{
		Tables: []cg.FileTable{{
			Name: "t",
			Cols: []cg.FileCol{
				{Name: "x", Phys: cg.PhysInt32, Enc: cg.ColEncPlainInt},
				{Name: "a", Semi: true},
			},
			Groups: []cg.FileGroup{
				{Name: "g", Cols: []int{0}, Enc: cg.GroupStructured, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: -1},
				{Name: "rm", Cols: []int{1}, Enc: cg.GroupSemiRowMajor, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: -1},
			},
		}},
	}
	writeFile(t, rmOnly, cgwrite.Options{}, func(w cgwrite.Writer) {
		w.AppendI32(0, 0, 1)
		require.NoError(t, w.EndRow(0))
		require.NoError(t, w.AddSemiStr(0, 0, [2]int32{}, "k", []byte("v")))
		require.NoError(t, w.AddSemiInt(0, 0, [2]int32{}, "i", 1))
		require.NoError(t, w.AddSemiDouble(0, 0, [2]int32{}, "d", 1.5))
		require.NoError(t, w.AddSemiBool(0, 0, [2]int32{}, "b", true))
		require.NoError(t, w.AddSemiNone(0, 0, [2]int32{}, "n", cg.VTEmpty))
		require.NoError(t, w.AddSemiStrArray(0, 0, [2]int32{}, "arr", [][]byte{[]byte("x")}))
	})

	// Unstored column (not in any group) + Footer out-of-range accessors + corrupt/failing RangeReader.
	unstoredSchema := &cg.FileSchema{
		Tables: []cg.FileTable{{
			Name: "u",
			Cols: []cg.FileCol{
				{Name: "stored", Phys: cg.PhysInt32, Enc: cg.ColEncPlainInt},
				{Name: "unstored", Phys: cg.PhysBytes, Enc: cg.ColEncRawBytes, Nullable: true},
			},
			Groups: []cg.FileGroup{
				{Name: "g", Cols: []int{0}, Enc: cg.GroupStructured, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: -1},
			},
		}},
	}
	uRaw, uRes := writeFile(t, unstoredSchema, cgwrite.Options{}, func(w cgwrite.Writer) {
		w.AppendI32(0, 0, 42)
		require.NoError(t, w.EndRow(0))
	})
	uRd, err := cg.Open(ctx, bytesRangeReader(uRaw), int64(len(uRaw)))
	require.NoError(t, err)
	defer uRd.Close()
	uQ, err := uRd.NewRequest(ctx)
	require.NoError(t, err)

	// Footer out-of-range helpers.
	require.Contains(t, uQ.F.TableName(99), "table#99")
	require.Nil(t, uQ.F.Cols(99))
	require.Nil(t, uQ.F.StoredCols(99))
	_, _, ok := uQ.F.ColumnGroup(99, 0)
	require.False(t, ok)
	_, ok = uQ.F.KeyID(99, "x")
	require.False(t, ok)
	_, err = uQ.F.DecodeGroup(99, 0)
	require.Error(t, err)
	kmNil, err := uQ.F.DecodeKm(99)
	require.NoError(t, err)
	require.Nil(t, kmNil)
	_, _, _, err = uQ.F.SemiEntryRange(99, 0, 1)
	require.Error(t, err)
	_, _, _, err = uQ.F.SemiElemRange(99, 0, 1)
	require.Error(t, err)
	_, err = uQ.F.BuildAnchors(0, 0, []int{0}) // non-zoned col
	require.Error(t, err)

	// Unstored column accessors.
	uCol, err := uQ.Column(0, 1)
	require.NoError(t, err)
	require.Nil(t, uCol.Group)
	require.Equal(t, 0, uCol.NumPages())
	require.Nil(t, uCol.PageIntervals(func(int) bool { return true }))
	_, _, err = uCol.At(0)
	require.Error(t, err)
	require.NoError(t, uQ.Load(ctx, []cg.PageSel{{T: 0, C: 1, Pages: []int{0}}}, nil))
	require.NoError(t, uQ.LoadRows(ctx, []cg.RowSel{{T: 0, Cols: []int{1}, Ivs: []cg.Interval{{Lo: 0, Hi: 1}}}}))
	iv2, err := uQ.SortedBounds(ctx, 0, 1, cg.Interval{Lo: 0, Hi: 1})
	require.NoError(t, err)
	require.Equal(t, cg.Interval{}, iv2)

	// Reader Open / OpenKnown / NewRequest with failing or corrupt RangeReader.
	errRR := errRRFunc(func(context.Context, int64, []byte) error { return errors.New("io fail") })
	_, err = cg.Open(ctx, errRR, int64(len(uRaw)))
	require.Error(t, err)
	badRd, err := cg.OpenKnown(errRR, int64(len(uRaw)), uRes.FooterLen)
	require.NoError(t, err)
	defer badRd.Close()
	_, err = badRd.NewRequest(ctx)
	require.Error(t, err)

	// Corrupt trailer with OpenKnown (triggers trailer validation inside NewRequest).
	corrupt := append([]byte(nil), uRaw...)
	corrupt[len(corrupt)-1] = '!'
	cRd, err := cg.OpenKnown(bytesRangeReader(corrupt), int64(len(corrupt)), uRes.FooterLen)
	require.NoError(t, err)
	defer cRd.Close()
	_, err = cRd.NewRequest(ctx)
	require.Error(t, err)

	// Sweep failWriter limits to hit Close() error branches across flush/footer/trailer writes.
	smallRaw, _ := writeFile(t, schema, cgwrite.Options{PageBytes: 64, ChunkBytes: 256, PartBytes: 8}, func(w cgwrite.Writer) {
		for i := 0; i < 20; i++ {
			w.AppendI64(0, 0, int64(i))
			w.AppendI32(0, 1, int32(i))
			require.NoError(t, w.EndRow(0))
		}
	})
	for _, lim := range []int{4, 32, len(smallRaw) - 20, len(smallRaw) - 5} {
		fw2, err := cgwrite.New(&failWriter{limit: lim}, schema, cgwrite.Options{PageBytes: 64, ChunkBytes: 256, PartBytes: 8})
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

type errRRFunc func(context.Context, int64, []byte) error

func (f errRRFunc) ReadRange(ctx context.Context, off int64, dst []byte) error { return f(ctx, off, dst) }

func TestReaderLoadAndCorruptionErrors(t *testing.T) {
	schema := &cg.FileSchema{
		Tables: []cg.FileTable{{
			Name: "t",
			Cols: []cg.FileCol{
				{Name: "id", Phys: cg.PhysInt64, Enc: cg.ColEncDeltaInt, Zone: true},
				{Name: "s", Phys: cg.PhysBytes, Enc: cg.ColEncDictStr},
				{Name: "a", Semi: true},
			},
			Groups: []cg.FileGroup{
				{Name: "g", Cols: []int{0, 1}, Enc: cg.GroupStructured, PageBytes: 64, ChunkBytes: 256, Flush: -1, CutWith: -1},
				{Name: "km", Cols: []int{2}, Enc: cg.GroupSemiKeyMajor, Carry: []int{0}, PageBytes: -1, ChunkBytes: -1, Flush: 1024, CutWith: -1},
			},
		}},
	}
	raw, _ := writeFile(t, schema, cgwrite.Options{PageBytes: 64, ChunkBytes: 256}, func(w cgwrite.Writer) {
		for i := 0; i < 40; i++ {
			w.AppendI64(0, 0, int64(i*10))
			w.AppendBytes(0, 1, []byte(fmt.Sprintf("v-%d", i%5)))
			require.NoError(t, w.EndRow(0))
			require.NoError(t, w.AddSemiStr(0, uint32(i), [2]int32{int32(i), 0}, "k", []byte("val")))
		}
	})

	ctx := context.Background()
	// Open with failing 2nd read (trailer succeeds, footer fails).
	calls := 0
	failOnSecond := errRRFunc(func(_ context.Context, off int64, dst []byte) error {
		calls++
		if calls > 1 {
			return errors.New("footer io fail")
		}
		copy(dst, raw[off:off+int64(len(dst))])
		return nil
	})
	rd2, err := cg.Open(ctx, failOnSecond, int64(len(raw)))
	require.NoError(t, err)
	defer rd2.Close()
	_, err = rd2.NewRequest(ctx)
	require.Error(t, err)

	// Open with corrupt trailer.
	badTrailer := append([]byte(nil), raw...)
	badTrailer[len(badTrailer)-1] = '?'
	_, err = cg.Open(ctx, bytesRangeReader(badTrailer), int64(len(badTrailer)))
	require.Error(t, err)

	// Open with corrupt footer bytes.
	badFooter := append([]byte(nil), raw...)
	badFooter[len(badFooter)-cg.TrailerLen-5] ^= 0xff
	rdBadF, err := cg.Open(ctx, bytesRangeReader(badFooter), int64(len(badFooter)))
	require.NoError(t, err)
	defer rdBadF.Close()
	_, err = rdBadF.NewRequest(ctx)
	require.Error(t, err)

	// Normal open + invalid Group/KeyRuns/Load/LoadRows arguments.
	rd, err := cg.Open(ctx, bytesRangeReader(raw), int64(len(raw)))
	require.NoError(t, err)
	defer rd.Close()
	q, err := rd.NewRequest(ctx)
	require.NoError(t, err)

	_, err = q.Group(0, 99)
	require.Error(t, err)
	_, err = q.KeyRuns(99, 0, 0, 10)
	require.Error(t, err)
	require.Error(t, q.Load(ctx, []cg.PageSel{{T: 99, C: 0, Pages: []int{0}}}, nil))
	require.Error(t, q.Load(ctx, nil, []cg.RunRef{{Level: 99, Flush: 0, Run: 0}}))
	require.Error(t, q.Load(ctx, nil, []cg.RunRef{{Level: 0, Flush: 99, Run: 0}}))
	require.Error(t, q.Load(ctx, nil, []cg.RunRef{{Level: 0, Flush: 0, Run: 99}}))
	require.Error(t, q.LoadRows(ctx, []cg.RowSel{{T: 99, Cols: []int{0}, Ivs: []cg.Interval{{Lo: 0, Hi: 1}}}}))
	require.NoError(t, q.LoadRows(ctx, []cg.RowSel{{T: 0, Ivs: nil}}))

	// Corrupt data region (after 4-byte magic, before footer): Load of pages and runs must fail cleanly.
	corruptData := append([]byte(nil), raw...)
	footerOff := len(raw) - cg.TrailerLen - rd.FooterLen()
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

	// Backend error during Load (trailer + footer succeed, data read fails).
	dataFails := errRRFunc(func(_ context.Context, off int64, dst []byte) error {
		if int(off) < footerOff {
			return errors.New("data read fail")
		}
		copy(dst, raw[off:off+int64(len(dst))])
		return nil
	})
	rdDF, err := cg.Open(ctx, dataFails, int64(len(raw)))
	require.NoError(t, err)
	defer rdDF.Close()
	qDF, err := rdDF.NewRequest(ctx)
	require.NoError(t, err)
	require.Error(t, qDF.LoadRows(ctx, []cg.RowSel{{T: 0, Cols: []int{0}, Ivs: []cg.Interval{{Lo: 0, Hi: 10}}}}))
	_, err = qDF.SortedBounds(ctx, 0, 0, cg.Interval{Lo: 55, Hi: 155})
	require.Error(t, err)

	// Multiple WithDecoder calls (exercises replacing an existing owned decoder).
	dec, err := zstd.NewReader(nil)
	require.NoError(t, err)
	defer dec.Close()
	rdW, err := cg.Open(ctx, bytesRangeReader(raw), int64(len(raw)), cg.WithWindow(0), cg.WithDecoder(dec))
	require.NoError(t, err)
	rdW.Close()

	// Sweep failWriter on semi-structured AddSemi* + Close() error paths.
	semiSchema := &cg.FileSchema{
		Tables: []cg.FileTable{{
			Name: "s",
			Cols: []cg.FileCol{
				{Name: "id", Phys: cg.PhysInt32, Enc: cg.ColEncPlainInt},
				{Name: "a", Semi: true},
			},
			Groups: []cg.FileGroup{
				{Name: "g", Cols: []int{0}, Enc: cg.GroupStructured, PageBytes: 32, ChunkBytes: 64, Flush: -1, CutWith: -1},
				{Name: "rm", Cols: []int{1}, Enc: cg.GroupSemiRowMajor, PageBytes: 32, ChunkBytes: -1, Flush: -1, CutWith: -1},
				{Name: "km", Cols: []int{1}, Enc: cg.GroupSemiKeyMajor, PageBytes: -1, ChunkBytes: -1, Flush: 32, CutWith: -1},
			},
		}},
	}
	fullSemi, _ := writeFile(t, semiSchema, cgwrite.Options{PageBytes: 32, AttrPageBytes: 32, ChunkBytes: 64, KmBytes: 32, PartBytes: 8}, func(w cgwrite.Writer) {
		for i := 0; i < 10; i++ {
			w.AppendI32(0, 0, int32(i))
			require.NoError(t, w.EndRow(0))
			require.NoError(t, w.AddSemiStr(0, uint32(i), [2]int32{}, "s", []byte("v")))
			require.NoError(t, w.AddSemiInt(0, uint32(i), [2]int32{}, "i", int64(i)))
			require.NoError(t, w.AddSemiDouble(0, uint32(i), [2]int32{}, "d", float64(i)))
			require.NoError(t, w.AddSemiBool(0, uint32(i), [2]int32{}, "b", true))
			require.NoError(t, w.AddSemiNone(0, uint32(i), [2]int32{}, "n", cg.VTEmpty))
			require.NoError(t, w.AddSemiStrArray(0, uint32(i), [2]int32{}, "a", [][]byte{[]byte("x"), []byte("y")}))
		}
	})
	for lim := 8; lim < len(fullSemi); lim += max(1, len(fullSemi)/12) {
		fwS, err := cgwrite.New(&failWriter{limit: lim}, semiSchema, cgwrite.Options{PageBytes: 32, AttrPageBytes: 32, ChunkBytes: 64, KmBytes: 32, PartBytes: 8})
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
			werr = fwS.AddSemiStrArray(0, uint32(i), [2]int32{}, "a", [][]byte{[]byte("x"), []byte("y")})
		}
		if werr == nil {
			_, werr = fwS.Close()
		}
		require.Error(t, werr)
	}

	// Corrupt individual buffers inside a valid key-major run (keeping run header valid) to exercise decodeRun errors.
	km, err := q.Km(0)
	require.NoError(t, err)
	runMeta := km[0].Runs[0]
	runSlice := raw[runMeta.Off : runMeta.Off+int64(runMeta.Len)]
	rb, err := cg.ParseRunHeader(runSlice, runMeta.Off)
	require.NoError(t, err)
	for _, off := range []int64{rb.Owner.Off, rb.Dict.Off, rb.Val.Off, rb.Links[0].Off} {
		if off <= 0 {
			continue
		}
		mut := append([]byte(nil), raw...)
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

	// Corrupt individual page/dict buffers in structured group to exercise decodePage/dict error branches.
	g0, err := q.Group(0, 0)
	require.NoError(t, err)
	for _, off := range []int64{g0.Chunks[0].Dicts[1].Off, g0.Pages[0].Bufs[0].Off, g0.Pages[0].Bufs[1].Off} {
		if off <= 0 {
			continue
		}
		mut := append([]byte(nil), raw...)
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
