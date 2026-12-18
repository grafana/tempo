package cg_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgwrite"
)

func TestReviewBugRegressions(t *testing.T) {
	// C2: Nullable INT32 with both values and nulls must round-trip cleanly.
	sI32 := parseSchema(t, `
		table t (
			x i32 plain null,
			y i32 delta null
		)
		group g (x, y)
	`)
	fI32 := writeAndOpen(t, sI32, cgwrite.Options{}, func(w *rowWriter) {
		for i := 0; i < 20; i++ {
			if i%2 == 0 {
				w.row("t", int32(i*10), int32(i*100))
			} else {
				w.row("t", nil, nil)
			}
		}
	})
	fI32.load("t")
	for i := uint32(0); i < 20; i++ {
		if i%2 == 0 {
			require.Equal(t, int64(i*10), fI32.i64("t", "x", i))
			require.Equal(t, int64(i*100), fI32.i64("t", "y", i))
		} else {
			require.True(t, fI32.isNull("t", "x", i))
			require.True(t, fI32.isNull("t", "y", i))
		}
	}

	// C1 + H1 + H6 + C7: Mixed semi columns (col 0 row-major-only, col 1 key-major-only with 3 carries),
	// AddSemi called BEFORE EndRow, SemiNone(VTStrArr) without panic, and out-of-range semiIdx/type errors.
	sMixed := parseSchema(t, `
		table t (
			a     i32  plain,
			b     i32  plain,
			c     i32  plain,
			rm_c  semi,
			km_c  semi
		)
		group g    (a, b, c)
		group rm_g (rm_c) rm
		group km_g (km_c) km carry=(a, b, c)
	`)
	var buf bytes.Buffer
	w, err := cgwrite.New(&buf, sMixed, cgwrite.Options{})
	require.NoError(t, err)
	// AddSemi before EndRow (H6) + 3 carries (H1) + SemiNone(VTStrArr) (C7).
	require.NoError(t, w.AddSemi(0, 0, nil, "only_rm", cgwrite.SemiStr([]byte("rm_val"))))
	require.NoError(t, w.AddSemi(1, 0, []int32{10, 20, 30}, "only_km", cgwrite.SemiStr([]byte("km_val"))))
	require.NoError(t, w.AddSemi(1, 0, []int32{10, 20, 30}, "nil_arr", cgwrite.SemiNone(cg.VTStrArr)))
	// Validation errors: out-of-range semiIdx, wrong carry count, unknown SemiValue.Type.
	require.Error(t, w.AddSemi(99, 0, nil, "bad", cgwrite.SemiInt(1)))
	require.Error(t, w.AddSemi(1, 0, []int32{1}, "bad_carry", cgwrite.SemiInt(1)))
	require.Error(t, w.AddSemi(0, 0, nil, "bad_type", cgwrite.SemiNone(200)))
	w.AppendI32(0, 0, 10)
	w.AppendI32(0, 1, 20)
	w.AppendI32(0, 2, 30)
	require.NoError(t, w.EndRow(0))
	res, err := w.Close()
	require.NoError(t, err)

	ctx := context.Background()
	rd, err := cg.OpenKnown(bytesRangeReader(buf.Bytes()), int64(res.Size), res.FooterLen)
	require.NoError(t, err)
	defer rd.Close()
	q, err := rd.NewRequest(ctx)
	require.NoError(t, err)

	// Verify km_c (keymap 0) has only "only_km" and "nil_arr" with all 3 carried values intact.
	kid, ok := q.F.KeyID(0, "only_km")
	require.True(t, ok)
	refs, err := q.KeyRuns(0, kid, 0, 1)
	require.NoError(t, err)
	require.Len(t, refs, 1)
	require.NoError(t, q.Load(ctx, nil, refs))
	run := q.Run(refs[0])
	require.Equal(t, []uint32{0}, run.Rows)
	require.Equal(t, [][]uint32{{10}, {20}, {30}}, run.Carry)
	require.Equal(t, []byte("km_val"), run.Vals.Bytes(0, run.Dict))

	// C3: Failed Request.Load must NOT poison chunkDict so a subsequent retry decodes strings correctly.
	sDict := parseSchema(t, `
		table t (
			s bytes dict
		)
		group g (s)
	`)
	rawDict, resDict := writeFile(t, sDict, cgwrite.Options{}, func(rw *rowWriter) {
		rw.row("t", "alpha")
		rw.row("t", "beta")
	})
	failOnce := true
	flaky := errRRFunc(func(_ context.Context, off int64, dst []byte) error {
		if failOnce && int(off) < len(rawDict)-cg.TrailerLen-int(resDict.FooterLen) {
			failOnce = false
			return errors.New("transient io error")
		}
		copy(dst, rawDict[off:off+int64(len(dst))])
		return nil
	})
	rdFlaky, err := cg.OpenKnown(flaky, int64(resDict.Size), resDict.FooterLen)
	require.NoError(t, err)
	defer rdFlaky.Close()
	qFlaky, err := rdFlaky.NewRequest(ctx)
	require.NoError(t, err)
	require.Error(t, qFlaky.LoadRows(ctx, []cg.RowSel{{T: 0, Cols: []int{0}, Ivs: []cg.Interval{{Lo: 0, Hi: 2}}}}))
	// Retry must succeed and return the real dictionary strings (not nil!).
	require.NoError(t, qFlaky.LoadRows(ctx, []cg.RowSel{{T: 0, Cols: []int{0}, Ivs: []cg.Interval{{Lo: 0, Hi: 2}}}}))
	colS, err := qFlaky.Column(0, 0)
	require.NoError(t, err)
	s0, ok, err := colS.Bytes(0)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("alpha"), s0)

	// H8: Short write from underlying io.Writer must fail with io.ErrShortWrite.
	sw, err := cgwrite.New(shortWriter{}, sDict, cgwrite.Options{PartBytes: 4})
	if err == nil {
		sw.AppendBytes(0, 0, []byte("x"))
		_ = sw.EndRow(0)
		_, err = sw.Close()
	}
	require.Error(t, err)
}

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return len(p) - 1, nil
}
