package cgfile

import (
	"fmt"
	"math"
	"sort"
)

// Encoding ids of a buffer's value section.
const (
	EncPlain       = 0
	EncRLEDict     = 1
	EncDeltaBinary = 2
	EncDeltaLength = 3
)

// Buffer flag bits.
const (
	flagEncMask = 0x07
	flagRaw     = 0x08
	flagNulls   = 0x10
	zoneShift   = 5
)

func (b *Buf) Encoding() uint8 { return b.Flags & flagEncMask }
func (b *Buf) Raw() bool       { return b.Flags&flagRaw != 0 }
func (b *Buf) HasNulls() bool  { return b.Flags&flagNulls != 0 }

// Present reports whether the column has a dictionary in this chunk.
func (d DictDesc) Present() bool { return d.Len > 0 }

// Unit is the unit the chunk is read through: the chunk itself, so reads align with its start
// and end.
func (c *Chunk) Unit() Unit { return Unit{Off: c.Off, End: c.Off + c.Len} }

// PageOf returns the page index holding file row r, or -1.
func (g *Group) PageOf(r uint32) int {
	i := sort.Search(len(g.Pages), func(i int) bool { return g.Pages[i].First+g.Pages[i].Rows > r })
	if i < len(g.Pages) && g.Pages[i].First <= r {
		return i
	}
	return -1
}

// DecodeGroup parses the section of group gi of table t.
func (f *Footer) DecodeGroup(t, gi int) (*Group, error) {
	if t < 0 || t >= len(f.Groups) || gi < 0 || gi >= len(f.Groups[t]) {
		return nil, fmt.Errorf("cgfile: no group %d in table %d", gi, t)
	}
	g, err := parseGroup(f.gsec[t][gi], len(f.Groups[t][gi].Cols))
	if err != nil {
		return nil, fmt.Errorf("cgfile: %s group %q: %w", f.TableName(t), f.Groups[t][gi].Name, err)
	}
	g.Table, g.Index, g.Cols = t, gi, f.Groups[t][gi].Cols
	return g, nil
}

func parseGroup(sec []byte, ncol int) (*Group, error) {
	if ncol <= 0 {
		return nil, fmt.Errorf("cgfile: group has %d columns", ncol)
	}
	S, err := sectionStreams(sec)
	if err != nil {
		return nil, err
	}
	nflush := S[sHead].uvarint()
	if nflush > uint64(len(S[sDict].b))/uint64(ncol) {
		return nil, errShort
	}
	// Page and buffer counts are bounded by their stream sizes: one flag byte per buffer.
	nbufs := len(S[sBFlag].b)
	g := &Group{Chunks: make([]Chunk, nflush), Pages: make([]Page, 0, nbufs/ncol)}
	bufs := make([]Buf, nbufs)
	dicts := make([]DictDesc, int(nflush)*ncol)
	var first uint32
	for fi := range g.Chunks {
		rawOff := S[sRegion].uvarint()
		rawLen := S[sRegion].uvarint()
		if rawOff > math.MaxInt64 || rawLen > math.MaxInt64 || rawOff > uint64(math.MaxInt64)-rawLen {
			return nil, fmt.Errorf("chunk %d: invalid offset/length", fi)
		}
		off := int64(rawOff)
		ch := &g.Chunks[fi]
		ch.Off = off
		ch.Len = int64(rawLen)
		ch.Dicts = dicts[fi*ncol : (fi+1)*ncol : (fi+1)*ncol]
		for k := 0; k < ncol; k++ {
			if S[sDict].u8() != 0 {
				d := DictDesc{Off: off, Len: S[sDict].u32(), Entries: S[sDict].u32()}
				ch.Dicts[k] = d
				off += int64(d.Len)
			}
		}
		p0 := len(g.Pages)
		npages := S[sPRows].uvarint()
		if npages > uint64(len(S[sPRows].b)) {
			return nil, errShort
		}
		for p := uint64(0); p < npages; p++ {
			rows := S[sPRows].u32()
			if len(bufs) < ncol {
				return nil, errShort
			}
			pb := bufs[:ncol:ncol]
			bufs = bufs[ncol:]
			for k := range pb {
				readBuf(&S, &pb[k], &off)
			}
			g.Pages = append(g.Pages, Page{First: first, Rows: rows, Chunk: int32(fi), Bufs: pb})
			first += rows
		}
		ch.Pages = g.Pages[p0:len(g.Pages):len(g.Pages)]
		if err := streamsFirstErr(&S); err != nil {
			return nil, err
		}
		if off != ch.Off+ch.Len {
			return nil, fmt.Errorf("chunk %d: buffers end at %d, chunk ends at %d", fi, off, ch.Off+ch.Len)
		}
	}
	if err := streamsErr(&S); err != nil {
		return nil, err
	}
	return g, nil
}

func readBuf(s *[numStreams]cursor, b *Buf, off *int64) {
	b.Flags = s[sBFlag].u8()
	b.Len = s[sBLen].u32()
	b.Off = *off
	*off += int64(b.Len)
	if b.HasNulls() {
		b.DefLen = s[sBNull].u32()
		b.Nulls = s[sBNull].u32()
	}
	switch ZoneKind((b.Flags >> zoneShift) & 3) {
	case ZoneNone:
	case ZoneInt:
		mn := s[sZone].svarint()
		b.Zone = Zone{Kind: ZoneInt, Min: mn, Max: mn + s[sZone].svarint()}
	case ZoneBytes:
		b.Zone = Zone{Kind: ZoneBytes, BMin: s[sZone].bytes(), BMax: s[sZone].bytes()}
	default:
		s[sZone].fail(fmt.Errorf("bad zone kind in flags %#x", b.Flags))
	}
}

func streamsFirstErr(s *[numStreams]cursor) error {
	for i := range s {
		if s[i].err != nil {
			return s[i].err
		}
	}
	return nil
}

// KeyRuns returns the index range [a, b) of the flush's runs of key id.
func (k *KmFlush) KeyRuns(key uint32) (int, int) {
	a := sort.Search(len(k.Runs), func(i int) bool { return k.Runs[i].Key >= key })
	b := a
	for b < len(k.Runs) && k.Runs[b].Key == key {
		b++
	}
	return a, b
}

// KeyUnit is the unit every run of key id in the flush is read through (they are adjacent).
func (k *KmFlush) KeyUnit(key uint32) Unit {
	a, b := k.KeyRuns(key)
	if a == b {
		return Unit{}
	}
	return Unit{Off: k.Runs[a].Off, End: k.Runs[b-1].Off + int64(k.Runs[b-1].Len)}
}

// DecodeKm parses the key-major section of level l (nil if the level has none).
func (f *Footer) DecodeKm(l int) ([]KmFlush, error) {
	if l < 0 || l >= len(f.ksec) {
		return nil, nil
	}
	out, err := parseKm(f.ksec[l])
	if err != nil {
		return nil, fmt.Errorf("cgfile: key-major level %d: %w", l, err)
	}
	return out, nil
}

func parseKm(sec []byte) ([]KmFlush, error) {
	S, err := sectionStreams(sec)
	if err != nil {
		return nil, err
	}
	nflush := S[sHead].uvarint()
	if nflush > uint64(len(sec)) {
		return nil, errShort
	}
	out := make([]KmFlush, nflush)
	runs := make([]Run, 0, len(S[sRMisc].b)) // one misc byte per run
	for fi := range out {
		k := &out[fi]
		k.Row0 = S[sHead].u32()
		k.Rows = S[sHead].u32()
		rawOff := S[sRegion].uvarint()
		rawLen := S[sRegion].uvarint()
		if rawOff > math.MaxInt64 || rawLen > math.MaxInt64 || rawOff > uint64(math.MaxInt64)-rawLen {
			return nil, fmt.Errorf("flush %d: invalid offset/length", fi)
		}
		off := int64(rawOff)
		k.Off = off
		k.Len = int64(rawLen)
		nruns := S[sRRows].uvarint()
		if nruns > uint64(len(S[sRMisc].b)) {
			return nil, errShort
		}
		var key, first uint32
		r0 := len(runs)
		for r := uint64(0); r < nruns; r++ {
			key += S[sRKey].u32()
			run := Run{Key: key, VType: S[sRVT].u8(), VCol: S[sRVT].u8(), First: first, Rows: S[sRRows].u32(), Off: off}
			run.Len = S[sBLen].u32()
			if S[sRMisc].u8() != 0 {
				mn := S[sZone].svarint()
				run.Zone = Zone{Kind: ZoneInt, Min: mn, Max: mn + S[sZone].svarint()}
			}
			if err := streamsFirstErr(&S); err != nil {
				return nil, err
			}
			runs = append(runs, run)
			off += int64(run.Len)
			first += run.Rows
		}
		k.Runs = runs[r0:len(runs):len(runs)]
		if off != k.Off+k.Len {
			return nil, fmt.Errorf("flush %d: runs end at %d, flush ends at %d", fi, off, k.Off+k.Len)
		}
	}
	if err := streamsErr(&S); err != nil {
		return nil, err
	}
	return out, nil
}
