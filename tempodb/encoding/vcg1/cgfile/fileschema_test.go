package cgfile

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

func TestHull(t *testing.T) {
	ps := []pageSpan{{0, 10, 0, 3}, {10, 20, 3, 7}, {20, 30, 8, 9}}
	for _, c := range []struct{ lo, hi, a, b, keep uint32 }{
		{0, 3, 0, 10, 0},   // owner 3 spills into page 1, but [0, 3) stops before it
		{3, 4, 0, 20, 10},  // owner 3 is on pages 0 and 1
		{7, 8, 10, 20, 10}, // one page
		{4, 4, 10, 10, 10}, // empty
		{10, 12, 30, 30, 30},
		{0, 100, 0, 30, 20},
	} {
		a, b, keep := hull(ps, c.lo, c.hi)
		require.Equal(t, [3]uint32{c.a, c.b, c.keep}, [3]uint32{a, b, keep}, "[%d,%d)", c.lo, c.hi)
	}
}
