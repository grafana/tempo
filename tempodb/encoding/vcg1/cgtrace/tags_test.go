package cgtrace_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	utest "github.com/grafana/tempo/v3/pkg/util/test"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

type bytesReader []byte

func (b bytesReader) ReadRange(_ context.Context, off int64, dst []byte) error {
	copy(dst, b[off:off+int64(len(dst))])
	return nil
}

func TestVisitColumnDoesNotMissAlreadyLoadedChunkDict(t *testing.T) {
	var buf bytes.Buffer
	w, err := cgtrace.NewWriter(&buf, cgtrace.Options{})
	require.NoError(t, err)

	conv := vparquet5.NewTraceConverter()
	wantServices := []string{"alpha", "beta", "gamma"}
	for i, svc := range wantServices {
		id := make([]byte, 16)
		binary.BigEndian.PutUint64(id[8:], uint64(i+1))
		tr := utest.MakeTrace(1, id)
		for _, rs := range tr.ResourceSpans {
			rs.Resource.Attributes = append(rs.Resource.Attributes, &v1.KeyValue{
				Key:   "service.name",
				Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: svc}},
			})
		}
		row, _ := conv.Convert(id, tr, nil)
		require.NoError(t, w.Add(row))
	}
	res, err := w.Close()
	require.NoError(t, err)

	rd, err := cg.OpenKnown(bytesReader(buf.Bytes()), int64(res.Size), res.FooterLen)
	require.NoError(t, err)
	q, err := rd.NewRequest(context.Background())
	require.NoError(t, err)

	// Pre-load page 0 of ResServiceName so the chunk's dictionary is already populated on q.
	require.NoError(t, q.Load(context.Background(), []cg.PageSel{{T: cgtrace.TResources, C: cgtrace.ResServiceName, Pages: []int{0}}}, nil))

	got := map[string]struct{}{}
	err = cgtrace.VisitColumn(context.Background(), q, cgtrace.TResources, cgtrace.ResServiceName, 0, q.Rows(cgtrace.TResources), true, func(src cgtrace.ColumnSource) bool {
		for _, e := range src.Entries {
			got[string(e)] = struct{}{}
		}
		if src.Page != nil {
			for i := src.Lo; i < src.Hi; i++ {
				if !src.Page.IsNull(i) {
					got[string(src.Page.Bytes(i, src.Dict))] = struct{}{}
				}
			}
		}
		return false
	})
	require.NoError(t, err)

	for _, svc := range wantServices {
		require.Contains(t, got, svc)
	}
}
