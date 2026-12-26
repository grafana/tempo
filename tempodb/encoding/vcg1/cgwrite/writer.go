package cgwrite

import (
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/klauspost/compress/zstd"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
)

const (
	runRawMin      = 64
	runRawDistinct = 0.5

	fileVersion   = 4
	footerVariant = 1
	numStreams    = 12
)

// enc is how a column's values are encoded.
type enc uint8

const (
	encDelta   enc = iota // DELTA_BINARY_PACKED
	encDictStr            // RLE_DICTIONARY, DELTA_LENGTH_BYTE_ARRAY fallback per chunk
	encRaw                // DELTA_LENGTH_BYTE_ARRAY
	encPlain              // PLAIN
	encDictInt            // RLE_DICTIONARY over an INT32 dictionary
)

// Encoding ids of the value sections.
const (
	idPlain    = cg.EncPlain
	idRLEDict  = cg.EncRLEDict
	idDelta    = cg.EncDeltaBinary
	idDeltaLen = cg.EncDeltaLength
)

type group struct {
	name      string
	cols      []int
	cutWith   int // leader group index in the same table; -1 = cut by size
	pageBytes int
}

func encFromSchema(colEnc uint8) enc {
	switch colEnc {
	case cg.ColEncDictStr:
		return encDictStr
	case cg.ColEncRawBytes:
		return encRaw
	case cg.ColEncDeltaInt:
		return encDelta
	case cg.ColEncDictInt:
		return encDictInt
	default:
		return encPlain
	}
}

var (
	semiEntryEncs = []enc{encDelta, encDictStr, encPlain, encDictStr, encRaw, encDelta, encPlain, encPlain, encRaw}
	semiElemEncs  = []enc{encDelta, encDictStr, encRaw, encDelta, encPlain, encPlain}
)

type groupKey struct{ t, gi int }

type semiColKey struct{ t, c int }

type semiSlot struct {
	entries *tableW
	elems   *tableW
	km      *kmLevel
}

// fileWriter writes a generic CG file described by a cgfile.FileSchema.
type fileWriter struct {
	schema *cg.FileSchema
	sink   *sink
	c      *coder

	pageBytes     int
	attrPageBytes int
	chunkBytes    int
	kmBytes       int

	tables []*tableW
	rows   []uint32 // 0..len(schema.Tables)-1 are structured tables; rest are semi entry/elem tables

	semiSlots   []semiSlot // one per FileCol{Semi: true} in schema order
	semiEntries []*tableW
	semiElems   []*tableW
	semiByGroup map[groupKey]int

	km           []*kmLevel
	kmOwnerTable []int
	kmByGroup    map[groupKey]int

	region []byte
	hdr    []byte
	pre    []byte
	closed bool
}

var errWriterClosed = errors.New("cgwrite: writer is closed")

func width(p cg.Phys) int {
	switch p {
	case cg.PhysInt32:
		return 4
	case cg.PhysInt64, cg.PhysDouble:
		return 8
	case cg.PhysBool:
		return 1
	default:
		return 4
	}
}

func valueOr(v, d int) int {
	if v > 0 {
		return v
	}
	return d
}

// New starts a CG file on w described by schema.
func newWriter(w io.Writer, schema *cg.FileSchema, opts Options) (*fileWriter, error) {
	if schema == nil || len(schema.Tables) == 0 {
		return nil, fmt.Errorf("cgwrite: schema must have at least one table")
	}
	lvl := opts.ZstdLevel
	if lvl == 0 {
		lvl = zstd.SpeedDefault
	}
	c, err := newCoder(lvl)
	if err != nil {
		return nil, err
	}

	fw := &fileWriter{
		schema:        schema,
		sink:          newSink(w, valueOr(opts.PartBytes, PartBytes)),
		c:             c,
		pageBytes:     valueOr(opts.PageBytes, PageBytes),
		attrPageBytes: valueOr(opts.AttrPageBytes, AttrPageBytes),
		chunkBytes:    valueOr(opts.ChunkBytes, ChunkBytes),
		kmBytes:       valueOr(opts.KmBytes, KmBytes),
		tables:        make([]*tableW, len(schema.Tables)),
		rows:          make([]uint32, len(schema.Tables)),
		semiByGroup:   make(map[groupKey]int),
		kmByGroup:     make(map[groupKey]int),
	}

	// Write the 4-byte file magic.
	if _, err := fw.sink.Write([]byte(cg.Magic)); err != nil {
		c.close()
		return nil, err
	}

	semiColIdx := map[semiColKey]int{}
	for ti, tb := range schema.Tables {
		specs := make([]cg.ColSpec, len(tb.Cols))
		encs := make([]enc, len(tb.Cols))
		for ci, fc := range tb.Cols {
			if fc.Semi {
				semiColIdx[semiColKey{ti, ci}] = len(fw.semiSlots)
				fw.semiSlots = append(fw.semiSlots, semiSlot{})
			}
			specs[ci] = cg.ColSpec{
				Name:   fc.Name,
				Phys:   fc.Phys,
				Opt:    fc.Nullable,
				Zone:   fc.Zone,
				Stored: !fc.Semi,
			}
			encs[ci] = encFromSchema(fc.Enc)
		}

		// Map schema group index -> structured group index for CutWith resolution.
		structIdx := make([]int, len(tb.Groups))
		for i := range structIdx {
			structIdx[i] = -1
		}
		var sgroups []group
		for gi, fg := range tb.Groups {
			switch fg.Enc {
			case cg.GroupStructured:
				structIdx[gi] = len(sgroups)
				cw := -1
				if fg.CutWith >= 0 && fg.CutWith < gi {
					cw = structIdx[fg.CutWith]
				}
				pb := valueOr(fg.PageBytes, fw.pageBytes)
				sgroups = append(sgroups, group{
					name:      fg.Name,
					cols:      append([]int(nil), fg.Cols...),
					cutWith:   cw,
					pageBytes: pb,
				})
			case cg.GroupSemiRowMajor:
				si := len(fw.semiEntries)
				fw.semiByGroup[groupKey{ti, gi}] = si
				pb := valueOr(fg.PageBytes, fw.attrPageBytes)
				entCols := make([]int, len(cg.SemiEntryCols))
				for i := range entCols {
					entCols[i] = i
				}
				elCols := make([]int, len(cg.SemiElemCols))
				for i := range elCols {
					elCols[i] = i
				}
				entT := len(fw.rows)
				elT := entT + 1
				fw.rows = append(fw.rows, 0, 0)
				entW := newTableW(entT, cg.SemiEntryCols, semiEntryEncs, []group{{name: fg.Name, cols: entCols, cutWith: -1, pageBytes: pb}})
				elW := newTableW(elT, cg.SemiElemCols, semiElemEncs, []group{{name: fg.Name, cols: elCols, cutWith: -1, pageBytes: pb}})
				fw.semiEntries = append(fw.semiEntries, entW)
				fw.semiElems = append(fw.semiElems, elW)
				if len(fg.Cols) > 0 {
					if slot, ok := semiColIdx[semiColKey{ti, fg.Cols[0]}]; ok {
						fw.semiSlots[slot].entries = entW
						fw.semiSlots[slot].elems = elW
					}
				}
			case cg.GroupSemiKeyMajor:
				if len(fg.Carry) > 127 {
					c.close()
					return nil, fmt.Errorf("cgwrite: group %q has %d carry columns (max 127)", fg.Name, len(fg.Carry))
				}
				ki := len(fw.km)
				fw.kmByGroup[groupKey{ti, gi}] = ki
				kml := newKmLevel(ki, len(fg.Carry))
				fw.km = append(fw.km, kml)
				fw.kmOwnerTable = append(fw.kmOwnerTable, ti)
				if len(fg.Cols) > 0 {
					if slot, ok := semiColIdx[semiColKey{ti, fg.Cols[0]}]; ok {
						fw.semiSlots[slot].km = kml
					}
				}
			}
		}
		fw.tables[ti] = newTableW(ti, specs, encs, sgroups)
	}
	return fw, nil
}

// Column append helpers for structured table t, column c.
func (w *fileWriter) AppendI32(t, c int, v int32)    { w.tables[t].i32(c, v) }
func (w *fileWriter) AppendI64(t, c int, v int64)    { w.tables[t].i64(c, v) }
func (w *fileWriter) AppendF64(t, c int, v float64)  { w.tables[t].f64(c, v) }
func (w *fileWriter) AppendBool(t, c int, v bool)    { w.tables[t].bool(c, v) }
func (w *fileWriter) AppendBytes(t, c int, v []byte) { w.tables[t].bytes(c, v) }
func (w *fileWriter) AppendNull(t, c int)            { w.tables[t].null(c) }

// EndRow finishes one row of structured table t, cutting any full pages.
func (w *fileWriter) EndRow(t int) error {
	if w.closed {
		return errWriterClosed
	}
	return w.tables[t].endRow(w)
}

// AddSemi appends one semi-structured key-value entry to semi-structured column semiIdx
// (writing to both row-major and key-major copies if present).
func (w *fileWriter) AddSemi(semiIdx int, row uint32, carry []int32, key string, val SemiValue) error {
	if w.closed {
		return errWriterClosed
	}
	if semiIdx < 0 || semiIdx >= len(w.semiSlots) {
		return fmt.Errorf("cgwrite: semi column index %d out of range [0,%d)", semiIdx, len(w.semiSlots))
	}
	if val.Type > cg.VTEmpty {
		return fmt.Errorf("cgwrite: unknown semi value type %d", val.Type)
	}
	slot := w.semiSlots[semiIdx]
	if slot.km != nil && len(carry) != slot.km.nlinks {
		return fmt.Errorf("cgwrite: semi column %d expects %d carry values, got %d", semiIdx, slot.km.nlinks, len(carry))
	}

	// Normalize nil or empty typed arrays to VTEmptyArr safely (never panics on nil arr).
	switch val.Type {
	case cg.VTStrArr:
		vs, ok := val.arr.([][]byte)
		if !ok || len(vs) == 0 {
			val = SemiNone(cg.VTEmptyArr)
		}
	case cg.VTIntArr:
		vs, ok := val.arr.([]int64)
		if !ok || len(vs) == 0 {
			val = SemiNone(cg.VTEmptyArr)
		}
	case cg.VTDoubleArr:
		vs, ok := val.arr.([]float64)
		if !ok || len(vs) == 0 {
			val = SemiNone(cg.VTEmptyArr)
		}
	case cg.VTBoolArr:
		vs, ok := val.arr.([]bool)
		if !ok || len(vs) == 0 {
			val = SemiNone(cg.VTEmptyArr)
		}
	}

	if slot.entries != nil {
		et := slot.entries
		attrRow := int32(w.rows[et.t])
		et.i32(cg.AtRow, int32(row))
		et.bytes(cg.AtKey, []byte(key))
		et.i32(cg.AtVType, int32(val.Type))
		if val.Type == cg.VTStr {
			et.bytes(cg.AtStr, val.str)
		} else {
			et.null(cg.AtStr)
		}
		et.null(cg.AtStrRaw)
		if val.Type == cg.VTInt {
			et.i64(cg.AtInt, int64(val.num))
		} else {
			et.null(cg.AtInt)
		}
		if val.Type == cg.VTDouble {
			et.f64(cg.AtDbl, math.Float64frombits(val.num))
		} else {
			et.null(cg.AtDbl)
		}
		if val.Type == cg.VTBool {
			et.bool(cg.AtBool, val.num != 0)
		} else {
			et.null(cg.AtBool)
		}
		if val.Type == cg.VTUnsupported {
			et.bytes(cg.AtUnsupported, val.str)
		} else {
			et.null(cg.AtUnsupported)
		}
		if err := et.endRow(w); err != nil {
			return err
		}

		if slot.elems != nil && val.Type >= cg.VTStrArr && val.Type <= cg.VTBoolArr {
			if err := w.appendSemiElems(slot.elems, attrRow, val); err != nil {
				return err
			}
		}
	}

	if slot.km != nil {
		k := slot.km
		kid := k.key(key)
		switch val.Type {
		case cg.VTStr:
			k.addStr(kid, int32(row), carry, string(val.str))
		case cg.VTInt:
			k.addInt(kid, int32(row), carry, int64(val.num))
		case cg.VTDouble:
			k.addDbl(kid, int32(row), carry, math.Float64frombits(val.num))
		case cg.VTBool:
			k.addBool(kid, int32(row), carry, val.num != 0)
		case cg.VTStrArr:
			for _, v := range val.arr.([][]byte) {
				k.addStr(kid, int32(row), carry, string(v))
			}
		case cg.VTIntArr:
			for _, v := range val.arr.([]int64) {
				k.addInt(kid, int32(row), carry, v)
			}
		case cg.VTDoubleArr:
			for _, v := range val.arr.([]float64) {
				k.addDbl(kid, int32(row), carry, v)
			}
		case cg.VTBoolArr:
			for _, v := range val.arr.([]bool) {
				k.addBool(kid, int32(row), carry, v)
			}
		default:
			k.addNone(kid, val.Type, int32(row), carry)
		}
		return w.maybeFlushKm()
	}
	return nil
}

func (w *fileWriter) appendSemiElems(el *tableW, attrRow int32, val SemiValue) error {
	switch val.Type {
	case cg.VTStrArr:
		for _, v := range val.arr.([][]byte) {
			el.i32(cg.ElAttrRow, attrRow)
			el.bytes(cg.ElStr, v)
			el.null(cg.ElStrRaw)
			el.null(cg.ElInt)
			el.null(cg.ElDbl)
			el.null(cg.ElBool)
			if err := el.endRow(w); err != nil {
				return err
			}
		}
	case cg.VTIntArr:
		for _, v := range val.arr.([]int64) {
			el.i32(cg.ElAttrRow, attrRow)
			el.null(cg.ElStr)
			el.null(cg.ElStrRaw)
			el.i64(cg.ElInt, v)
			el.null(cg.ElDbl)
			el.null(cg.ElBool)
			if err := el.endRow(w); err != nil {
				return err
			}
		}
	case cg.VTDoubleArr:
		for _, v := range val.arr.([]float64) {
			el.i32(cg.ElAttrRow, attrRow)
			el.null(cg.ElStr)
			el.null(cg.ElStrRaw)
			el.null(cg.ElInt)
			el.f64(cg.ElDbl, v)
			el.null(cg.ElBool)
			if err := el.endRow(w); err != nil {
				return err
			}
		}
	case cg.VTBoolArr:
		for _, v := range val.arr.([]bool) {
			el.i32(cg.ElAttrRow, attrRow)
			el.null(cg.ElStr)
			el.null(cg.ElStrRaw)
			el.null(cg.ElInt)
			el.null(cg.ElDbl)
			el.bool(cg.ElBool, v)
			if err := el.endRow(w); err != nil {
				return err
			}
		}
	}
	return nil
}

// MemBytes estimates the writer's currently buffered in-memory bytes.
func (w *fileWriter) MemBytes() int {
	n := 0
	for _, tw := range w.tables {
		for _, g := range tw.groups {
			n += g.memBytes()
		}
	}
	for _, et := range w.semiEntries {
		for _, g := range et.groups {
			n += g.memBytes()
		}
	}
	for _, el := range w.semiElems {
		for _, g := range el.groups {
			n += g.memBytes()
		}
	}
	for _, k := range w.km {
		n += k.bytes
	}
	return n
}

func (w *fileWriter) maybeFlushKm() error {
	tot, maxI, maxB := 0, -1, 0
	for i, k := range w.km {
		tot += k.bytes
		if k.bytes > maxB {
			maxI, maxB = i, k.bytes
		}
	}
	if tot <= w.kmBytes || maxI < 0 {
		return nil
	}
	return w.km[maxI].flush(w, w.rows[w.kmOwnerTable[maxI]])
}

// Close flushes all pending pages, chunks, key-major runs, and writes the footer and trailer.
func (w *fileWriter) Close() (Result, error) {
	if w.closed {
		return Result{}, errWriterClosed
	}
	w.closed = true
	defer w.c.close()

	for _, tw := range w.tables {
		if err := tw.finish(w); err != nil {
			return Result{}, err
		}
	}
	for _, et := range w.semiEntries {
		if err := et.finish(w); err != nil {
			return Result{}, err
		}
	}
	for _, el := range w.semiElems {
		if err := el.finish(w); err != nil {
			return Result{}, err
		}
	}
	for i, k := range w.km {
		if err := k.flush(w, w.rows[w.kmOwnerTable[i]]); err != nil {
			return Result{}, err
		}
	}

	raw := w.footer()
	comp := w.c.zw.EncodeAll(raw, nil)
	if _, err := w.sink.Write(comp); err != nil {
		return Result{}, err
	}
	if _, err := w.sink.Write(trailer(len(comp))); err != nil {
		return Result{}, err
	}
	if err := w.sink.Flush(); err != nil {
		return Result{}, err
	}
	return Result{Size: w.sink.Pos, FooterLen: uint32(len(comp))}, nil
}
