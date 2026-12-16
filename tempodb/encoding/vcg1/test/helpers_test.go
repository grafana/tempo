package cg_test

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

func writeFile(t *testing.T, schema *cg.FileSchema, opts cgwrite.Options, fill func(cgwrite.Writer)) ([]byte, cgwrite.Result) {
	t.Helper()
	var buf bytes.Buffer
	w, err := cgwrite.New(&buf, schema, opts)
	require.NoError(t, err)
	fill(w)
	res, err := w.Close()
	require.NoError(t, err)
	require.Equal(t, uint64(buf.Len()), res.Size)
	require.NotZero(t, res.FooterLen)
	return buf.Bytes(), res
}

func writeAndOpen(t *testing.T, schema *cg.FileSchema, opts cgwrite.Options, fill func(cgwrite.Writer)) (*cg.Reader, *cg.Request, []byte, cgwrite.Result) {
	t.Helper()
	raw, res := writeFile(t, schema, opts, fill)
	ctx := context.Background()
	rd, err := cg.Open(ctx, bytesRangeReader(raw), int64(len(raw)))
	require.NoError(t, err)
	t.Cleanup(func() { rd.Close() })

	q, err := rd.NewRequest(ctx)
	require.NoError(t, err)
	return rd, q, raw, res
}

func loadKmRuns(t *testing.T, q *cg.Request, level int, key string) []*cg.RunData {
	t.Helper()
	keyID, ok := q.F.KeyID(level, key)
	require.True(t, ok, "key %q not found in level %d", key, level)

	km, err := q.Km(level)
	require.NoError(t, err)

	var refs []cg.RunRef
	for fi, fl := range km {
		a, b := fl.KeyRuns(keyID)
		for ri := a; ri < b; ri++ {
			refs = append(refs, cg.RunRef{Level: level, Flush: fi, Run: ri})
		}
	}
	require.NotEmpty(t, refs)
	require.NoError(t, q.Load(context.Background(), nil, refs))

	out := make([]*cg.RunData, len(refs))
	for i, ref := range refs {
		out[i] = q.Run(ref)
		require.NotNil(t, out[i])
	}
	return out
}
