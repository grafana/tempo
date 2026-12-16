package format

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFileSchemaRoundTrip(t *testing.T) {
	s := &FileSchema{
		Tables: []FileTable{
			{
				Name: "items",
				Cols: []FileCol{
					{Name: "id", Phys: PhysBytes, Enc: ColEncRawBytes, Zone: true},
					{Name: "ts", Phys: PhysInt64, Enc: ColEncDeltaInt, Zone: true},
					{Name: "tag", Phys: PhysBytes, Enc: ColEncDictStr, Nullable: true},
					{Name: "props", Semi: true},
				},
				Groups: []FileGroup{
					{Name: "core", Cols: []int{0, 1}, Enc: GroupStructured, PageBytes: 64 << 10, ChunkBytes: 4 << 20, Flush: -1, CutWith: -1},
					{Name: "meta", Cols: []int{2}, Enc: GroupStructured, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: 0},
					{Name: "props_rm", Cols: []int{3}, Enc: GroupSemiRowMajor, PageBytes: 4 << 20, ChunkBytes: -1, Flush: -1, CutWith: -1},
					{Name: "props_km", Cols: []int{3}, Enc: GroupSemiKeyMajor, Carry: []int{1}, PageBytes: -1, ChunkBytes: -1, Flush: 10000, CutWith: -1},
				},
			},
		},
	}
	b := s.Append(nil)
	d, err := DecodeFileSchema(b)
	require.NoError(t, err)
	require.Equal(t, s, d)
}
