package cgfile

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func testDecoder(t *testing.T) *decoder {
	z, err := zstd.NewReader(nil)
	require.NoError(t, err)
	t.Cleanup(z.Close)
	return &decoder{zstd: z}
}

// Worked examples from the spec (real bytes of the test block).

func TestDecodeDeltaRaw(t *testing.T) {
	data := []byte{0x80, 0x01, 0x04, 0x0b, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	v, err := testDecoder(t).decodeBuf(data, &Buf{Len: 10, Flags: 0x0a}, 11, PhysInt32, 0, nil)
	require.NoError(t, err)
	require.Equal(t, make([]int64, 11), v.Ints)
	require.Nil(t, v.Valid)
}

func TestDecodeAllNullDeltaLength(t *testing.T) {
	data := []byte{0xea, 0x39, 0x00, 0x80, 0x01, 0x04, 0x00, 0x00}
	v, err := testDecoder(t).decodeBuf(data, &Buf{Len: 8, Flags: 0x1b, DefLen: 3, Nulls: 3701}, 3701, PhysBytes, 0, nil)
	require.NoError(t, err)
	require.Len(t, v.Valid, 3701)
	for i := range v.N {
		require.True(t, v.IsNull(i))
		require.Nil(t, v.Bytes(i, nil))
	}
}

func TestDecodeNullableOneValue(t *testing.T) {
	data := []byte{0xfc, 0x81, 0x05, 0x00, 0x03, 0x01, 0xd4, 0x78, 0x00, 0x80, 0x01, 0x04, 0x01, 0x04, 0x7b, 0x7d}
	v, err := testDecoder(t).decodeBuf(data, &Buf{Len: 16, Flags: 0x1b, DefLen: 9, Nulls: 48815}, 48816, PhysBytes, 0, nil)
	require.NoError(t, err)
	for i := range v.N {
		if i == 41086 {
			require.Equal(t, "{}", string(v.Bytes(i, nil)))
		} else {
			require.True(t, v.IsNull(i), i)
		}
	}
}

func TestDecodeDictWidthZero(t *testing.T) {
	data := []byte{0x00, 0x9e, 0xdd, 0x05}
	v, err := testDecoder(t).decodeBuf(data, &Buf{Len: 4, Flags: 0x09}, 46927, PhysInt32, 1, []int64{7})
	require.NoError(t, err)
	for _, x := range v.Ints {
		require.Equal(t, int64(7), x)
	}
}

func TestDecodeBoolWithNulls(t *testing.T) {
	data := []byte{0x84, 0x17, 0x00, 0x03, 0x01, 0xfa, 0x05, 0x00, 0x00}
	v, err := testDecoder(t).decodeBuf(data, &Buf{Len: 9, Flags: 0x18, DefLen: 8, Nulls: 1862}, 1863, PhysBool, 0, nil)
	require.NoError(t, err)
	for i := range v.N {
		require.Equal(t, i != 1474, v.IsNull(i), i)
		require.False(t, v.Bools[i])
	}
}

func TestEmptyGroupSection(t *testing.T) {
	g, err := parseGroup([]byte{0x0c, 0x01, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, 6)
	require.NoError(t, err)
	require.Empty(t, g.Chunks)
	require.Empty(t, g.Pages)
}

func TestKmSection(t *testing.T) {
	sec := []byte{
		0x0c, 0x05, 0x08, 0x00, 0x00, 0x00, 0x09, 0x00, 0x00, 0x04, 0x08, 0x09, 0x04,
		0x01, 0x00, 0xfb, 0x90, 0x12, // HEAD
		0xd1, 0xdb, 0xee, 0x84, 0x05, 0xac, 0x8c, 0x13, // REGION
		0xcd, 0x1e, 0x99, 0x20, 0xdd, 0xcb, 0x12, 0xe9, 0x01, // BLEN
		0x00, 0x01, 0x01, 0x01, // RKEY
		0, 0, 0, 0, 0, 0, 0, 0, // RVT
		0x04, 0xc9, 0x08, 0xc9, 0x08, 0xa1, 0xd4, 0x11, 0x22, // RROWS
		0, 0, 0, 0, // RMISC
	}
	km, err := parseKm(sec)
	require.NoError(t, err)
	require.Len(t, km, 1)
	k := km[0]
	require.Equal(t, uint32(0), k.Row0)
	require.Equal(t, uint32(297083), k.Rows)
	require.Equal(t, int64(1352379857), k.Off)
	require.Equal(t, int64(312876), k.Len)
	require.Len(t, k.Runs, 4)
	wantRows := []uint32{1097, 1097, 289313, 34}
	wantLen := []uint32{3917, 4121, 304605, 233}
	off := k.Off
	for i, r := range k.Runs {
		require.Equal(t, uint32(i), r.Key)
		require.Equal(t, wantRows[i], r.Rows)
		require.Equal(t, wantLen[i], r.Len)
		require.Equal(t, off, r.Off)
		off += int64(r.Len)
	}
	require.Equal(t, Unit{Off: k.Runs[2].Off, End: k.Runs[2].Off + 304605}, k.KeyUnit(2))
}

func TestRunHeader(t *testing.T) {
	b := make([]byte, 3917)
	copy(b, []byte{0x0c, 0x02, 0xc4, 0x0b, 0x01, 0x1c, 0x02, 0x03, 0x01, 0x79, 0x02, 0xe7, 0x11})
	rb, err := ParseRunHeader(b, 1000)
	require.NoError(t, err)
	require.Equal(t, int64(1013), rb.Row.Off)
	require.Equal(t, uint32(1476), rb.Row.Len)
	require.Equal(t, DictDesc{Off: 1013 + 1476, Len: 28, Entries: 2}, rb.Dict)
	require.NotNil(t, rb.Val)
	require.Equal(t, uint8(EncRLEDict), rb.Val.Encoding())
	require.Len(t, rb.Carry, 1)
	require.Equal(t, uint32(2279), rb.Carry[0].Len)
}

type memReader struct {
	mu   sync.Mutex
	b    []byte
	reqs [][2]int64
}

func (m *memReader) ReadRange(_ context.Context, off int64, buf []byte) error {
	m.mu.Lock()
	m.reqs = append(m.reqs, [2]int64{off, int64(len(buf))})
	m.mu.Unlock()
	copy(buf, m.b[off:])
	return nil
}

// sorted returns the requests from i on, in offset order (windows are read concurrently).
func (m *memReader) sorted(i int) [][2]int64 {
	out := slices.Clone(m.reqs[i:])
	slices.SortFunc(out, func(a, b [2]int64) int { return int(a[0] - b[0]) })
	return out
}

func TestFetcherWindows(t *testing.T) {
	data := make([]byte, 100)
	for i := range data {
		data[i] = byte(i)
	}
	m := &memReader{b: data}
	f := NewFetcher(m, 16)
	u := Unit{Off: 10, End: 90}
	ranges := []Range{{Off: 12, Len: 3, Unit: u}, {Off: 40, Len: 20, Unit: u}, {Off: 13, Len: 1, Unit: u}}
	require.NoError(t, f.Fetch(context.Background(), ranges))
	// windows lie on the unit's grid (its start + k*16): [10,26) holds 12..14 and 13; [26,42),
	// [42,58) and [58,74) hold 40..59
	require.Equal(t, [][2]int64{{10, 16}, {26, 16}, {42, 16}, {58, 16}}, m.sorted(0))
	require.Equal(t, Stats{Requests: 4, Bytes: 64, Waves: 1}, f.Stats)
	b, err := f.Bytes(ranges[1])
	require.NoError(t, err)
	require.Equal(t, data[40:60], b)
	// held windows are not asked again; the last window is clipped to the unit end
	require.NoError(t, f.Fetch(context.Background(), []Range{{Off: 41, Len: 49, Unit: u}}))
	require.Equal(t, [][2]int64{{74, 16}}, m.sorted(4))
	require.Equal(t, int64(2), f.Stats.Waves)
	b, err = f.Bytes(Range{Off: 41, Len: 49, Unit: u})
	require.NoError(t, err)
	require.Equal(t, data[41:90], b)

	// another request needing other bytes of the unit asks for the same windows (stable cache keys)
	m2 := &memReader{b: data}
	require.NoError(t, NewFetcher(m2, 16).Fetch(context.Background(), []Range{{Off: 45, Len: 2, Unit: u}}))
	require.Equal(t, [][2]int64{{42, 16}}, m2.reqs)

	// a unit smaller than the window is one read of the whole unit; windows never span two units
	m3 := &memReader{b: data}
	a, c := Unit{Off: 0, End: 20}, Unit{Off: 20, End: 50}
	require.NoError(t, NewFetcher(m3, 64).Fetch(context.Background(), []Range{{Off: 15, Len: 3, Unit: a}, {Off: 21, Len: 3, Unit: c}}))
	require.Equal(t, [][2]int64{{0, 20}, {20, 30}}, m3.sorted(0))

	// nested ranges [0,350) and [10,30) in one unit with 100-byte window must issue 4 reads (not 5)
	// and keep f.windows strictly disjoint.
	big := make([]byte, 400)
	for i := range big {
		big[i] = byte(i)
	}
	m4 := &memReader{b: big}
	f4 := NewFetcher(m4, 100)
	u4 := Unit{Off: 0, End: 400}
	require.NoError(t, f4.Fetch(context.Background(), []Range{
		{Off: 0, Len: 350, Unit: u4},
		{Off: 10, Len: 20, Unit: u4},
	}))
	require.Equal(t, int64(4), f4.Stats.Requests)
	require.Len(t, f4.windows, 4)
	for i := 1; i < len(f4.windows); i++ {
		require.LessOrEqual(t, f4.windows[i-1].end(), f4.windows[i].off)
	}
	got, err := f4.Bytes(Range{Off: 10, Len: 20, Unit: u4})
	require.NoError(t, err)
	require.Equal(t, big[10:30], got)
}

func TestCursorEOFAndFail(t *testing.T) {
	// Empty cursor triggers errShort on every reader method.
	c := &cursor{}
	require.Equal(t, uint64(0), c.uvarint())
	require.ErrorIs(t, c.err, errShort)
	// Subsequent calls short-circuit when err is already set.
	require.Equal(t, uint64(0), c.uvarint())
	require.Equal(t, uint32(0), c.u32())
	require.Equal(t, byte(0), c.u8())
	require.Nil(t, c.bytes())

	c2 := &cursor{b: []byte{0xff}}
	require.Equal(t, uint32(0), c2.u32())
	require.ErrorIs(t, c2.err, errShort)

	c3 := &cursor{}
	require.Equal(t, byte(0), c3.u8())
	require.ErrorIs(t, c3.err, errShort)

	// Truncated bytes payload.
	c4 := &cursor{b: []byte{5, 'a', 'b'}}
	require.Nil(t, c4.bytes())
	require.ErrorIs(t, c4.err, errShort)

	// Unterminated varint (>10 bytes) + u32 overflow (> MaxUint32).
	c5 := &cursor{b: []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}}
	require.Equal(t, uint64(0), c5.uvarint())
	require.Error(t, c5.err)
	c5b := &cursor{b: putUvarint(nil, 1<<33)}
	require.Equal(t, uint32(0), c5b.u32())
	require.Error(t, c5b.err)

	// fail sets first error only.
	c6 := &cursor{}
	e1, e2 := errors.New("first"), errors.New("second")
	c6.fail(e1)
	c6.fail(e2)
	require.ErrorIs(t, c6.err, e1)
}

func TestSchemaCodecErrors(t *testing.T) {
	// Truncated schema at every prefix length must return an error.
	s := &FileSchema{
		Tables: []FileTable{{
			Name: "t",
			Cols: []FileCol{
				{Name: "a", Phys: PhysInt64, Enc: ColEncDeltaInt, Nullable: true, Zone: true},
				{Name: "p", Semi: true},
			},
			Groups: []FileGroup{
				{Name: "g", Cols: []int{0}, Enc: GroupStructured, PageBytes: 1024, ChunkBytes: 4096, Flush: -1, CutWith: -1},
				{Name: "km", Cols: []int{1}, Enc: GroupSemiKeyMajor, Carry: []int{0}, PageBytes: -1, ChunkBytes: -1, Flush: 512, CutWith: -1},
			},
		}},
	}
	full := s.Append(nil)
	for n := 0; n < len(full); n++ {
		_, err := DecodeFileSchema(full[:n])
		require.Error(t, err, "prefix len %d should fail", n)
	}
	// Trailing garbage.
	_, err := DecodeFileSchema(append(append([]byte(nil), full...), 0x99))
	require.Error(t, err)

	// Invalid Phys, GroupEnc, out-of-range Cols / Carry, unknown column flags, and bad column kind.
	for _, bad := range []*FileSchema{
		{Tables: []FileTable{{Name: "t", Cols: []FileCol{{Name: "a", Phys: Phys(99)}}}}},
		{Tables: []FileTable{{Name: "t", Cols: []FileCol{{Name: "a", Phys: PhysInt64}}, Groups: []FileGroup{{Name: "g", Cols: []int{99}, Enc: GroupStructured, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: -1}}}}},
		{Tables: []FileTable{{Name: "t", Cols: []FileCol{{Name: "a", Phys: PhysInt64}}, Groups: []FileGroup{{Name: "g", Cols: []int{0}, Enc: 99, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: -1}}}}},
		{Tables: []FileTable{{Name: "t", Cols: []FileCol{{Name: "a", Semi: true}}, Groups: []FileGroup{{Name: "g", Cols: []int{0}, Enc: GroupSemiKeyMajor, Carry: []int{99}, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: -1}}}}},
	} {
		_, err := DecodeFileSchema(bad.Append(nil))
		require.Error(t, err)
	}
	// Unknown column flags (0x04) and bad column kind (0x02).
	_, err = DecodeFileSchema([]byte{1, 1, 't', 1, 1, 'a', 0, byte(PhysInt64), 0, 0x04, 0})
	require.Error(t, err)
	_, err = DecodeFileSchema([]byte{1, 1, 't', 1, 1, 'a', 0x02, 0})
	require.Error(t, err)

	// KmFlush.KeyUnit when key has no runs.
	var emptyKm KmFlush
	require.Equal(t, Unit{}, emptyKm.KeyUnit(42))
}

type errRangeReader struct{ err error }

func (e errRangeReader) ReadRange(context.Context, int64, []byte) error { return e.err }

func TestDecodeAndWireErrors(t *testing.T) {
	d := testDecoder(t)

	// Bad zstd payload.
	_, err := d.decodeBuf([]byte{0xde, 0xad, 0xbe, 0xef}, &Buf{Len: 4, Flags: EncPlain}, 1, PhysInt32, 0, nil)
	require.Error(t, err)

	// Unknown encoding id.
	_, err = d.decodeBuf([]byte{1, 2, 3, 4}, &Buf{Len: 4, Flags: 0x07 | flagRaw}, 1, PhysInt32, 0, nil)
	require.Error(t, err)

	// Unknown physical type for PLAIN.
	_, err = d.decodeBuf([]byte{1, 2, 3, 4}, &Buf{Len: 4, Flags: EncPlain | flagRaw}, 1, Phys(99), 0, nil)
	require.Error(t, err)

	// Truncated PLAIN buffers for each physical type.
	for _, phys := range []Phys{PhysInt32, PhysInt64, PhysDouble, PhysBool, PhysBytes} {
		_, err = d.decodeBuf([]byte{1}, &Buf{Len: 1, Flags: EncPlain | flagRaw}, 16, phys, 0, nil)
		require.Error(t, err)
	}

	// Truncated def-level prefix.
	_, err = d.decodeBuf([]byte{1}, &Buf{Len: 1, DefLen: 5, Nulls: 1, Flags: EncPlain | flagRaw | flagNulls}, 2, PhysInt32, 0, nil)
	require.Error(t, err)

	// DecodeFooter on corrupt zstd and truncated footer body.
	_, err = DecodeFooter(d.zstd, []byte{0x01, 0x02})
	require.Error(t, err)
	_, err = parseFooter([]byte{0x01})
	require.Error(t, err)

	// ParseRunHeader errors.
	_, err = ParseRunHeader(nil, 0)
	require.Error(t, err)
	_, err = ParseRunHeader([]byte{10, 1, 2}, 0)
	require.Error(t, err)

	// parseGroup / parseKm on truncated sections.
	_, err = parseGroup([]byte{1}, 1)
	require.Error(t, err)
	_, err = parseKm([]byte{1})
	require.Error(t, err)

	// Fetcher errors: invalid range, backend error, uncached Bytes().
	f := NewFetcher(errRangeReader{err: errors.New("boom")}, 0)
	require.Error(t, f.Fetch(context.Background(), []Range{{Off: -1, Len: 4, Unit: Unit{0, 10}}}))
	require.Error(t, f.Fetch(context.Background(), []Range{{Off: 0, Len: 20, Unit: Unit{0, 10}}}))
	require.Error(t, f.Fetch(context.Background(), []Range{{Off: 0, Len: 4, Unit: Unit{0, 10}}}))
	_, err = f.Bytes(Range{Off: 0, Len: 4, Unit: Unit{0, 10}})
	require.Error(t, err)
	// Empty Fetch is a no-op.
	require.NoError(t, f.Fetch(context.Background(), nil))

	// Additional wire_decode error branches: dict, RLE, delta-binary, delta-length, def-levels.
	_, err = d.dictPage([]byte{0xde, 0xad})
	require.Error(t, err)
	_, err = d.decodeBuf([]byte{0xff}, &Buf{Len: 1, Flags: EncRLEDict | flagRaw}, 4, PhysBytes, 0, nil)
	require.Error(t, err)
	_, err = d.decodeBuf([]byte{0xff}, &Buf{Len: 1, Flags: EncDeltaBinary | flagRaw}, 4, PhysInt64, 0, nil)
	require.Error(t, err)
	_, err = d.decodeBuf([]byte{0xff}, &Buf{Len: 1, Flags: EncDeltaLength | flagRaw}, 4, PhysBytes, 0, nil)
	require.Error(t, err)
	_, err = d.decodeBuf([]byte{1, 2, 3, 4}, &Buf{Len: 4, DefLen: 1, Nulls: 1, Flags: EncPlain | flagRaw | flagNulls}, 4, PhysInt32, 0, nil)
	require.Error(t, err)

	// ParseTrailer bad footer variant.
	_, err = ParseTrailer([]byte{0, 0, 0, 0, 99, 4, 'T', 'C', 'G', '1'})
	require.Error(t, err)

	// parseGroup / parseKm with bad stream count / truncated stream bodies.
	for _, bad := range [][]byte{
		{},
		{0x00},
		{0x01, 0x01},
		{0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
	} {
		_, _ = parseGroup(bad, 1)
		_, _ = parseKm(bad)
	}

	// ParseRunHeader with truncated inner header fields.
	for _, h := range [][]byte{
		{0x01, 0x00},
		{0x02, 0x00, 0x00},
		{0x04, 0x00, 0x00, 0x00, 0x00},
	} {
		_, _ = ParseRunHeader(h, 0)
	}

	// wire_decode: rows == 0, Nulls > rows, bad encoding for each physical type, bad RLE/dict sizes.
	v0, err := d.decodeBuf(nil, &Buf{Flags: EncPlain | flagRaw}, 0, PhysInt32, 0, nil)
	require.NoError(t, err)
	require.Equal(t, 0, v0.N)
	_, err = d.decodeBuf([]byte{0}, &Buf{Len: 1, Nulls: 5, Flags: EncPlain | flagRaw | flagNulls}, 2, PhysInt32, 0, nil)
	require.Error(t, err)
	// Invalid encoding per physical type.
	_, err = d.decodeBuf([]byte{0, 0}, &Buf{Len: 2, Flags: EncDeltaBinary | flagRaw}, 2, PhysBytes, 0, nil)
	require.Error(t, err)
	_, err = d.decodeBuf([]byte{0, 0}, &Buf{Len: 2, Flags: EncDeltaBinary | flagRaw}, 2, PhysBool, 0, nil)
	require.Error(t, err)
	_, err = d.decodeBuf([]byte{0, 0}, &Buf{Len: 2, Flags: EncDeltaBinary | flagRaw}, 2, PhysDouble, 0, nil)
	require.Error(t, err)
	_, err = d.decodeBuf([]byte{0, 0}, &Buf{Len: 2, Flags: EncDeltaLength | flagRaw}, 2, PhysInt64, 0, nil)
	require.Error(t, err)
	_, err = d.decodeBuf([]byte{0, 0}, &Buf{Len: 2, Flags: EncRLEDict | flagRaw}, 2, PhysInt64, 0, nil)
	require.Error(t, err)
	// Out-of-range dict index in RLE_DICTIONARY.
	_, err = d.decodeBuf([]byte{1, 0x02, 0x05}, &Buf{Len: 3, Flags: EncRLEDict | flagRaw}, 1, PhysBytes, 1, nil)
	require.Error(t, err)
	// Delta-binary on PhysInt32 & PhysInt64 truncated.
	_, err = d.decodeBuf([]byte{0x01}, &Buf{Len: 1, Flags: EncDeltaBinary | flagRaw}, 2, PhysInt32, 0, nil)
	require.Error(t, err)

	// parseFooter error paths: bad version, truncated at various points, bad stream counts.
	for _, bad := range [][]byte{
		{},
		{0x00, 0x00},
		{0x01, 0x00, 0x00, 0x00},
		{0x01, 0x01, 0x01, 't', 0x00, 0x00, 0x01, 0x00},
	} {
		_, _ = parseFooter(bad)
	}

	// Corrupt group/km sections on a Footer to hit DecodeGroup/DecodeKm/semiZones/BuildAnchors errors.
	badF := &Footer{
		Schema:     &FileSchema{Tables: []FileTable{{Name: "t", Cols: []FileCol{{Name: "c", Phys: PhysInt64, Zone: true}}}}},
		Groups:     [][]GroupDef{{{Name: "g", Cols: []int{0}}}},
		Keys:       [][]string{{"k"}},
		Rows:       []uint32{1},
		Semi:       []SemiInfo{{Table: 0, Col: 0, EntriesTable: 0, ElemsTable: 0, KeyMapIndex: 0}},
		tableNames: []string{"t"},
		cols:       [][]ColSpec{{col("c", PhysInt64)}},
		loc:        [][]colLoc{{{gi: 0, k: 0}}},
		gsec:       [][][]byte{{{0x01, 0x99}}},
		ksec:       [][]byte{{0x01, 0x99}},
	}
	_, err = badF.DecodeGroup(0, 0)
	require.Error(t, err)
	_, err = badF.DecodeKm(0)
	require.Error(t, err)

	// readBuf with invalid ZoneKind (3 << zoneShift).
	var st [numStreams]cursor
	st[sBFlag] = cursor{b: []byte{3 << zoneShift}}
	var b Buf
	var off int64
	readBuf(&st, &b, &off)
	require.Error(t, streamsFirstErr(&st))

	// ParseRunHeader with valid header length but truncated link/val/dict sections.
	_, err = ParseRunHeader([]byte{0x03, 0x01, 0x01, 0x01}, 0)
	require.Error(t, err)
	_, err = ParseRunHeader([]byte{0x05, 0x01, 0x01, 0x00, 0x01, 0x01}, 0)
	require.Error(t, err)

	// sectionStreams error paths: bad stream count and truncated stream lengths.
	_, err = sectionStreams([]byte{0x01, 0x05})
	require.Error(t, err)
	_, err = sectionStreams([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x05})
	require.Error(t, err)

	// Truncate a valid footer at every prefix to cover all parseFooter EOF/truncation paths.
	var validF []byte
	validF = (&FileSchema{Tables: []FileTable{{
		Name:   "t",
		Cols:   []FileCol{{Name: "c", Phys: PhysInt64, Enc: ColEncDeltaInt}, {Name: "a", Semi: true}},
		Groups: []FileGroup{{Name: "g", Cols: []int{0}, Enc: GroupStructured, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: -1}, {Name: "km", Cols: []int{1}, Enc: GroupSemiKeyMajor, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: -1}},
	}}}).Append(validF)
	validF = putUvarint(validF, 1) // rows[0]
	validF = putUvarint(validF, 1) // keys[0] len
	validF = putBytes(validF, []byte("k"))
	validF = putBytes(validF, make([]byte, numStreams)) // gsec[0][0]
	validF = putBytes(validF, make([]byte, numStreams)) // ksec[0]
	for n := 0; n < len(validF); n++ {
		_, _ = parseFooter(validF[:n])
	}

	// Oversized / negative row counts must be rejected before allocating.
	_, err = d.decodeBuf(nil, &Buf{Flags: EncPlain | flagRaw}, -1, PhysInt32, 0, nil)
	require.Error(t, err)
	_, err = d.decodeBuf(nil, &Buf{Flags: EncPlain | flagRaw}, maxBufRows+1, PhysInt32, 0, nil)
	require.Error(t, err)

	// Negative INT32 in u32s must be rejected (no silent wrap to uint32).
	negBytes := []byte{0xff, 0xff, 0xff, 0xff} // int32(-1) little-endian
	_, err = d.u32s(negBytes, &Buf{Len: 4, Flags: EncPlain | flagRaw}, 1)
	require.Error(t, err)

	// WithDecoder replacing an already-owned zstd decoder.
	ownedDec, err := zstd.NewReader(nil)
	require.NoError(t, err)
	sharedDec, err := zstd.NewReader(nil)
	require.NoError(t, err)
	defer sharedDec.Close()
	r := &Reader{zstd: ownedDec}
	WithDecoder(sharedDec)(r)
	require.True(t, r.shared)
}
