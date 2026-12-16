package cgfile

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const (
	// Magic starts the file and ends the trailer.
	Magic = "TCG1"
	// TrailerLen is the size of the trailer at the end of the file.
	TrailerLen = 10

	fileVersion   = 4
	footerVariant = 1
	numStreams    = 12
)

// Trailer is the last TrailerLen bytes of the file.
type Trailer struct {
	FooterLen uint32 // compressed footer bytes, right before the trailer
	Variant   uint8
	Version   uint8
}

// ParseTrailer validates and decodes the trailer.
func ParseTrailer(b []byte) (Trailer, error) {
	if len(b) != TrailerLen {
		return Trailer{}, fmt.Errorf("cgfile: trailer is %d bytes, want %d", len(b), TrailerLen)
	}
	if string(b[6:10]) != Magic {
		return Trailer{}, errors.New("cgfile: bad trailer magic")
	}
	t := Trailer{FooterLen: binary.LittleEndian.Uint32(b[0:4]), Variant: b[4], Version: b[5]}
	if t.Version != fileVersion {
		return t, fmt.Errorf("cgfile: unsupported version %d (want %d)", t.Version, fileVersion)
	}
	if t.Variant != footerVariant {
		return t, fmt.Errorf("cgfile: unsupported footer variant %d", t.Variant)
	}
	return t, nil
}

// GroupDef is one column group of a table: its column ids in page order.
type GroupDef struct {
	Name string
	Cols []int
}

// SemiInfo describes one semi-structured column in the footer: its owner table, the virtual
// table ids assigned to its row-major entry and element streams (or -1 if absent), and its
// key-major dictionary/flush index (or -1 if absent).
type SemiInfo struct {
	OwnerTable   int
	Col          int
	Name         string
	EntriesTable int
	ElemsTable   int
	KeyMapIndex  int
}

type colLoc struct{ gi, k int32 }

// Footer is the decoded top level of a CG file footer. Group and key-major sections are kept
// as bytes and decoded on demand (DecodeGroup, DecodeKm). A Footer is immutable.
//
// Tables 0..len(Schema.Tables)-1 are the structured schema tables. Each row-major
// semi-structured group adds two virtual tables right after them (EntriesTable and ElemsTable)
// so callers can read semi-structured entry/element columns with the same Group/Column/Load
// API.
type Footer struct {
	Schema *FileSchema
	Groups [][]GroupDef
	Keys   [][]string // one key dictionary per key-major group, sorted bytewise
	Rows   []uint32
	Semi   []SemiInfo

	tableNames []string
	cols       [][]ColSpec
	storedCols [][]int
	gsec       [][][]byte
	ksec       [][]byte
	loc        [][]colLoc // column id -> group, position; gi = -1 if not in any group

	zonesOnce sync.Once
	zones     [][2][]pageSpan // per SemiInfo: entry pages by owner, element pages by entry
	zonesErr  error
}

// NumTables returns the total number of tables (structured schema tables + virtual row-major
// semi-structured tables).
func (f *Footer) NumTables() int { return len(f.Rows) }

// NumKeyMaps returns the number of key-major semi-structured dictionaries/flush lists.
func (f *Footer) NumKeyMaps() int { return len(f.Keys) }

// TableName returns the name of table t.
func (f *Footer) TableName(t int) string {
	if t < 0 || t >= len(f.tableNames) {
		return fmt.Sprintf("table#%d", t)
	}
	return f.tableNames[t]
}

// Cols returns the column specs of table t.
func (f *Footer) Cols(t int) []ColSpec {
	if t < 0 || t >= len(f.cols) {
		return nil
	}
	return f.cols[t]
}

// StoredCols returns the stored column ids of table t.
func (f *Footer) StoredCols(t int) []int {
	if t < 0 || t >= len(f.storedCols) {
		return nil
	}
	return f.storedCols[t]
}

// DecodeFooter decompresses and parses the footer bytes (without the trailer).
func DecodeFooter(dec *zstd.Decoder, compressed []byte) (*Footer, error) {
	raw, err := dec.DecodeAll(compressed, nil)
	if err != nil {
		return nil, fmt.Errorf("cgfile: footer zstd: %w", err)
	}
	return parseFooter(raw)
}

func parseFooter(raw []byte) (*Footer, error) {
	c := &cursor{b: raw}
	s, err := decodeFileSchema(c, len(raw))
	if err != nil {
		return nil, err
	}

	nt := len(s.Tables)
	f := &Footer{Schema: s}

	// Count key-major groups across the schema.
	numKM := 0
	for ti := range s.Tables {
		for gi := range s.Tables[ti].Groups {
			if s.Tables[ti].Groups[gi].Enc == GroupSemiKeyMajor {
				numKM++
			}
		}
	}

	nk := c.uvarint()
	if c.err == nil && int(nk) != numKM {
		return nil, fmt.Errorf("cgfile: footer has %d key dictionaries, want %d", nk, numKM)
	}
	f.Keys = make([][]string, numKM)
	for l := range f.Keys {
		n := c.uvarint()
		if n > uint64(len(raw)) {
			return nil, errShort
		}
		keys := make([]string, n)
		for i := range keys {
			keys[i] = string(c.bytes())
		}
		f.Keys[l] = keys
	}

	structRows := make([]uint32, nt)
	for t := 0; t < nt; t++ {
		structRows[t] = c.u32()
	}

	sec := make([][][]byte, nt)
	for t := 0; t < nt; t++ {
		sec[t] = make([][]byte, len(s.Tables[t].Groups))
		for gi := range sec[t] {
			sec[t][gi] = c.bytes()
		}
	}
	if c.err != nil {
		return nil, fmt.Errorf("cgfile: footer: %w", c.err)
	}
	if !c.done() {
		return nil, fmt.Errorf("cgfile: footer has %d trailing bytes", len(raw)-c.p)
	}

	// Initialize structured tables 0..nt-1.
	f.Rows = make([]uint32, nt)
	copy(f.Rows, structRows)
	f.Groups = make([][]GroupDef, nt)
	f.gsec = make([][][]byte, nt)
	f.tableNames = make([]string, nt)
	f.cols = make([][]ColSpec, nt)
	f.storedCols = make([][]int, nt)
	f.ksec = make([][]byte, 0, numKM)

	// Map (table, col) -> SemiInfo index so row-major and key-major groups for the same
	// semi-structured column share one SemiInfo entry.
	type semiKey struct{ t, col int }
	semiByCol := make(map[semiKey]int)
	getSemi := func(t, col int, name string) int {
		k := semiKey{t, col}
		if idx, ok := semiByCol[k]; ok {
			return idx
		}
		idx := len(f.Semi)
		f.Semi = append(f.Semi, SemiInfo{
			OwnerTable:   t,
			Col:          col,
			Name:         name,
			EntriesTable: -1,
			ElemsTable:   -1,
			KeyMapIndex:  -1,
		})
		semiByCol[k] = idx
		return idx
	}

	for t := 0; t < nt; t++ {
		tb := &s.Tables[t]
		f.tableNames[t] = tb.Name
		specs := make([]ColSpec, len(tb.Cols))
		for ci, fc := range tb.Cols {
			specs[ci] = ColSpec{
				Name:   fc.Name,
				Phys:   fc.Phys,
				Opt:    fc.Nullable,
				Zone:   fc.Zone,
				Stored: false,
			}
		}
		for gi, fg := range tb.Groups {
			switch fg.Enc {
			case GroupStructured:
				cols := append([]int(nil), fg.Cols...)
				for _, cid := range cols {
					specs[cid].Stored = true
				}
				f.Groups[t] = append(f.Groups[t], GroupDef{Name: fg.Name, Cols: cols})
				f.gsec[t] = append(f.gsec[t], sec[t][gi])
			case GroupSemiRowMajor:
				rc := &cursor{b: sec[t][gi]}
				ent, el := rc.bytes(), rc.bytes()
				if rc.err != nil || !rc.done() {
					return nil, fmt.Errorf("cgfile: %s.%s row-major section: entry and element streams expected", tb.Name, fg.Name)
				}
				colIdx := -1
				if len(fg.Cols) > 0 {
					colIdx = fg.Cols[0]
				}
				si := getSemi(t, colIdx, fg.Name)
				entT := len(f.Rows)
				elT := entT + 1
				f.Semi[si].EntriesTable = entT
				f.Semi[si].ElemsTable = elT

				for _, x := range []struct {
					name  string
					specs []ColSpec
					sec   []byte
				}{
					{tb.Name + "." + fg.Name + ".entries", SemiEntryCols, ent},
					{tb.Name + "." + fg.Name + ".elems", SemiElemCols, el},
				} {
					cids := make([]int, len(x.specs))
					for i := range cids {
						cids[i] = i
					}
					f.Rows = append(f.Rows, 0)
					f.Groups = append(f.Groups, []GroupDef{{Name: fg.Name, Cols: cids}})
					f.gsec = append(f.gsec, [][]byte{x.sec})
					f.tableNames = append(f.tableNames, x.name)
					f.cols = append(f.cols, x.specs)
					f.storedCols = append(f.storedCols, cids)
				}
			case GroupSemiKeyMajor:
				colIdx := -1
				if len(fg.Cols) > 0 {
					colIdx = fg.Cols[0]
				}
				si := getSemi(t, colIdx, fg.Name)
				f.Semi[si].KeyMapIndex = len(f.ksec)
				f.ksec = append(f.ksec, sec[t][gi])
			}
		}
		f.cols[t] = specs
		for ci, sp := range specs {
			if sp.Stored {
				f.storedCols[t] = append(f.storedCols[t], ci)
			}
		}
	}

	// Build column -> (group, pos) lookup table for all tables.
	f.loc = make([][]colLoc, len(f.Rows))
	for t := range f.Rows {
		loc := make([]colLoc, len(f.cols[t]))
		for i := range loc {
			loc[i] = colLoc{-1, -1}
		}
		for gi, g := range f.Groups[t] {
			for k, cid := range g.Cols {
				loc[cid] = colLoc{int32(gi), int32(k)}
			}
		}
		f.loc[t] = loc
	}

	// Populate row counts for virtual row-major semi-structured tables from their page headers.
	for _, si := range f.Semi {
		for _, vt := range []int{si.EntriesTable, si.ElemsTable} {
			if vt < 0 {
				continue
			}
			g, err := f.DecodeGroup(vt, 0)
			if err != nil {
				return nil, err
			}
			var n uint32
			for i := range g.Pages {
				n += g.Pages[i].Rows
			}
			f.Rows[vt] = n
		}
	}
	f.zones = make([][2][]pageSpan, len(f.Semi))
	return f, nil
}

// zoneMins returns (first row, zone minimum) of every page of table t column c's group.
func (f *Footer) zoneMins(t, c int) ([][2]uint32, error) {
	gi, k, ok := f.ColumnGroup(t, c)
	if !ok {
		return nil, fmt.Errorf("cgfile: %s.%s is in no group", f.TableName(t), f.Cols(t)[c].Name)
	}
	g, err := f.DecodeGroup(t, gi)
	if err != nil {
		return nil, err
	}
	out := make([][2]uint32, len(g.Pages))
	for i := range g.Pages {
		p := &g.Pages[i]
		z := p.Bufs[k].Zone
		if z.Kind != ZoneInt || z.Min < 0 || z.Min > 1<<32-1 {
			return nil, fmt.Errorf("cgfile: %s.%s: the page at row %d has no row zone", f.TableName(t), f.Cols(t)[c].Name, p.First)
		}
		out[i] = [2]uint32{p.First, uint32(z.Min)}
	}
	return out, nil
}

// BuildAnchors computes window anchor rows across a parent-child table hierarchy from the
// page zone minimums of rootTable's columns. cutCol defines the page cuts; childFirstCols[t]
// is the column in rootTable holding the first child row of table t (or -1 for rootTable /
// unrelated tables).
func (f *Footer) BuildAnchors(rootTable, cutCol int, childFirstCols []int) ([][]uint32, error) {
	cut, err := f.zoneMins(rootTable, cutCol)
	if err != nil {
		return nil, err
	}
	anchors := make([][]uint32, len(cut))
	for i, p := range cut {
		anchors[i] = make([]uint32, len(childFirstCols))
		anchors[i][rootTable] = p[0]
	}
	for t, fc := range childFirstCols {
		if t == rootTable || fc < 0 {
			continue
		}
		zs := cut
		if fc != cutCol {
			if zs, err = f.zoneMins(rootTable, fc); err != nil {
				return nil, err
			}
		}
		if len(zs) != len(cut) {
			return nil, fmt.Errorf("cgfile: %s.%s: %d pages, cut column has %d", f.TableName(rootTable), f.Cols(rootTable)[fc].Name, len(zs), len(cut))
		}
		for i, z := range zs {
			if z[0] != cut[i][0] {
				return nil, fmt.Errorf("cgfile: %s.%s: pages do not align with cut column", f.TableName(rootTable), f.Cols(rootTable)[fc].Name)
			}
			anchors[i][t] = z[1]
		}
	}
	return anchors, nil
}

// pageSpan is one page of a row-major semi-structured table: its rows and the zone of its
// sorted row-reference column (owner rows, or entry rows for elements).
type pageSpan struct{ first, end, min, max uint32 }

func (f *Footer) semiZones() error {
	f.zonesOnce.Do(func() {
		for idx, si := range f.Semi {
			for i, x := range [2][2]int{{si.EntriesTable, AtOwner}, {si.ElemsTable, ElAttrRow}} {
				if x[0] < 0 {
					continue
				}
				g, err := f.DecodeGroup(x[0], 0)
				if err != nil {
					f.zonesErr = err
					return
				}
				_, k, _ := f.ColumnGroup(x[0], x[1])
				ps := make([]pageSpan, len(g.Pages))
				for j := range g.Pages {
					p := &g.Pages[j]
					z := p.Bufs[k].Zone
					if z.Kind != ZoneInt {
						f.zonesErr = fmt.Errorf("cgfile: %s page %d has no row zone", f.TableName(x[0]), j)
						return
					}
					ps[j] = pageSpan{p.First, p.First + p.Rows, uint32(z.Min), uint32(z.Max)}
				}
				f.zones[idx][i] = ps
			}
		}
	})
	return f.zonesErr
}

// hull returns the rows of the pages whose zone meets [lo, hi): a superset of the rows
// referencing it, and keep (the first row of the last such page).
func hull(ps []pageSpan, lo, hi uint32) (a, b, keep uint32) {
	i := sort.Search(len(ps), func(i int) bool { return ps[i].max >= lo })
	j := sort.Search(len(ps), func(i int) bool { return ps[i].min >= hi })
	if lo >= hi || i >= j {
		if i < len(ps) {
			return ps[i].first, ps[i].first, ps[i].first
		}
		if n := len(ps); n > 0 {
			return ps[n-1].end, ps[n-1].end, ps[n-1].end
		}
		return 0, 0, 0
	}
	return ps[i].first, ps[j-1].end, ps[j-1].first
}

// SemiEntryRange returns the row-major entry row range [lo, hi) covering owner rows
// [ownerLo, ownerHi) for semi-structured column semiIdx, and keep (rows before keep are
// not needed by any later owner range).
func (f *Footer) SemiEntryRange(semiIdx int, ownerLo, ownerHi uint32) (lo, hi, keep uint32, err error) {
	if err := f.semiZones(); err != nil {
		return 0, 0, 0, err
	}
	lo, hi, keep = hull(f.zones[semiIdx][0], ownerLo, ownerHi)
	return lo, hi, keep, nil
}

// SemiElemRange returns the row-major element row range [lo, hi) covering entry rows
// [entryLo, entryHi) for semi-structured column semiIdx.
func (f *Footer) SemiElemRange(semiIdx int, entryLo, entryHi uint32) (lo, hi, keep uint32, err error) {
	if err := f.semiZones(); err != nil {
		return 0, 0, 0, err
	}
	lo, hi, keep = hull(f.zones[semiIdx][1], entryLo, entryHi)
	return lo, hi, keep, nil
}

// ColumnGroup returns the group of column c of table t and the column's position in it.
func (f *Footer) ColumnGroup(t, c int) (gi, k int, ok bool) {
	if t < 0 || t >= len(f.loc) || c < 0 || c >= len(f.loc[t]) {
		return 0, 0, false
	}
	l := f.loc[t][c]
	return int(l.gi), int(l.k), l.gi >= 0
}

// KeyID returns the id of key in key-major dictionary l.
func (f *Footer) KeyID(l int, key string) (uint32, bool) {
	if l < 0 || l >= len(f.Keys) {
		return 0, false
	}
	keys := f.Keys[l]
	i := sort.SearchStrings(keys, key)
	if i < len(keys) && keys[i] == key {
		return uint32(i), true
	}
	return 0, false
}

// sectionStreams splits a section into its 12 column-wise streams.
func sectionStreams(b []byte) ([numStreams]cursor, error) {
	var s [numStreams]cursor
	c := &cursor{b: b}
	if n := c.uvarint(); c.err == nil && n != numStreams {
		return s, fmt.Errorf("cgfile: section has %d streams, want %d", n, numStreams)
	}
	var lens [numStreams]uint64
	for i := range lens {
		lens[i] = c.uvarint()
	}
	if c.err != nil {
		return s, c.err
	}
	p := c.p
	for i, l := range lens {
		if l > uint64(len(b)-p) {
			return s, errShort
		}
		s[i] = cursor{b: b[p : p+int(l)]}
		p += int(l)
	}
	if p != len(b) {
		return s, fmt.Errorf("cgfile: section has %d trailing bytes", len(b)-p)
	}
	return s, nil
}

// Stream ids.
const (
	sHead = iota
	sRegion
	sDict
	sPRows
	sBFlag
	sBLen
	sBNull
	sZone
	sRKey
	sRVT
	sRRows
	sRMisc
)

func streamsErr(s *[numStreams]cursor) error {
	for i := range s {
		if s[i].err != nil {
			return s[i].err
		}
		if !s[i].done() {
			return fmt.Errorf("cgfile: section stream %d has %d trailing bytes", i, len(s[i].b)-s[i].p)
		}
	}
	return nil
}
