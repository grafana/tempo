package cg_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
)

func TestFileSchemaRoundTrip(t *testing.T) {
	s := &cgfile.FileSchema{
		Tables: []cgfile.FileTable{
			{
				Name: "items",
				Cols: []cgfile.FileCol{
					{Name: "id", Phys: cgfile.PhysBytes, Enc: cgfile.ColEncRawBytes, Zone: true},
					{Name: "ts", Phys: cgfile.PhysInt64, Enc: cgfile.ColEncDeltaInt, Zone: true},
					{Name: "tag", Phys: cgfile.PhysBytes, Enc: cgfile.ColEncDictStr, Nullable: true},
					{Name: "props", Semi: true},
				},
				Groups: []cgfile.FileGroup{
					{Name: "core", Cols: []int{0, 1}, Enc: cgfile.GroupStructured, PageBytes: 64 << 10, ChunkBytes: 4 << 20, Flush: -1, CutWith: -1},
					{Name: "meta", Cols: []int{2}, Enc: cgfile.GroupStructured, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: 0},
					{Name: "props_rm", Cols: []int{3}, Enc: cgfile.GroupSemiRowMajor, PageBytes: 4 << 20, ChunkBytes: -1, Flush: -1, CutWith: -1},
					{Name: "props_km", Cols: []int{3}, Enc: cgfile.GroupSemiKeyMajor, Carry: []int{1}, PageBytes: -1, ChunkBytes: -1, Flush: 10000, CutWith: -1},
				},
			},
		},
	}
	b := s.Append(nil)
	d, err := cgfile.DecodeFileSchema(b)
	require.NoError(t, err)
	require.Equal(t, s, d)
}
