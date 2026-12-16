package cgwrite

import (
	"fmt"
	"io"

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

	semiEntries []*tableW
	semiElems   []*tableW
	semiByGroup map[groupKey]int

	km           []*kmLevel
	kmOwnerTable []int
	kmByGroup    map[groupKey]int

	region []byte
	hdr    []byte
	pre    []byte
}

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

	for ti, tb := range schema.Tables {
		specs := make([]cg.ColSpec, len(tb.Cols))
		encs := make([]enc, len(tb.Cols))
		for ci, fc := range tb.Cols {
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
				fw.semiEntries = append(fw.semiEntries, newTableW(entT, cg.SemiEntryCols, semiEntryEncs, []group{{name: fg.Name, cols: entCols, cutWith: -1, pageBytes: pb}}))
				fw.semiElems = append(fw.semiElems, newTableW(elT, cg.SemiElemCols, semiElemEncs, []group{{name: fg.Name, cols: elCols, cutWith: -1, pageBytes: pb}}))
			case cg.GroupSemiKeyMajor:
				ki := len(fw.km)
				fw.kmByGroup[groupKey{ti, gi}] = ki
				fw.km = append(fw.km, newKmLevel(ki, len(fg.Carry)))
				fw.kmOwnerTable = append(fw.kmOwnerTable, ti)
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
	return w.tables[t].endRow(w)
}

// AddSemiStr appends a string entry to semi-structured column semiIdx (both row-major and
// key-major copies if present).
func (w *fileWriter) AddSemiStr(semiIdx int, owner uint32, links [2]int32, key string, val []byte) error {
	if semiIdx < len(w.semiEntries) {
		et := w.semiEntries[semiIdx]
		et.i32(cg.AtOwner, int32(owner))
		et.bytes(cg.AtKey, []byte(key))
		et.i32(cg.AtVType, cg.VTStr)
		et.bytes(cg.AtStr, val)
		et.null(cg.AtStrRaw)
		et.null(cg.AtInt)
		et.null(cg.AtDbl)
		et.null(cg.AtBool)
		et.null(cg.AtUnsupported)
		if err := et.endRow(w); err != nil {
			return err
		}
	}
	if semiIdx < len(w.km) {
		k := w.km[semiIdx]
		k.addStr(k.key(key), int32(owner), links, string(val))
		return w.maybeFlushKm()
	}
	return nil
}

// AddSemiInt appends an int64 entry to semi-structured column semiIdx.
func (w *fileWriter) AddSemiInt(semiIdx int, owner uint32, links [2]int32, key string, val int64) error {
	if semiIdx < len(w.semiEntries) {
		et := w.semiEntries[semiIdx]
		et.i32(cg.AtOwner, int32(owner))
		et.bytes(cg.AtKey, []byte(key))
		et.i32(cg.AtVType, cg.VTInt)
		et.null(cg.AtStr)
		et.null(cg.AtStrRaw)
		et.i64(cg.AtInt, val)
		et.null(cg.AtDbl)
		et.null(cg.AtBool)
		et.null(cg.AtUnsupported)
		if err := et.endRow(w); err != nil {
			return err
		}
	}
	if semiIdx < len(w.km) {
		k := w.km[semiIdx]
		k.addInt(k.key(key), int32(owner), links, val)
		return w.maybeFlushKm()
	}
	return nil
}

// AddSemiDouble appends a float64 entry to semi-structured column semiIdx.
func (w *fileWriter) AddSemiDouble(semiIdx int, owner uint32, links [2]int32, key string, val float64) error {
	if semiIdx < len(w.semiEntries) {
		et := w.semiEntries[semiIdx]
		et.i32(cg.AtOwner, int32(owner))
		et.bytes(cg.AtKey, []byte(key))
		et.i32(cg.AtVType, cg.VTDouble)
		et.null(cg.AtStr)
		et.null(cg.AtStrRaw)
		et.null(cg.AtInt)
		et.f64(cg.AtDbl, val)
		et.null(cg.AtBool)
		et.null(cg.AtUnsupported)
		if err := et.endRow(w); err != nil {
			return err
		}
	}
	if semiIdx < len(w.km) {
		k := w.km[semiIdx]
		k.addDbl(k.key(key), int32(owner), links, val)
		return w.maybeFlushKm()
	}
	return nil
}

// AddSemiBool appends a boolean entry to semi-structured column semiIdx.
func (w *fileWriter) AddSemiBool(semiIdx int, owner uint32, links [2]int32, key string, val bool) error {
	if semiIdx < len(w.semiEntries) {
		et := w.semiEntries[semiIdx]
		et.i32(cg.AtOwner, int32(owner))
		et.bytes(cg.AtKey, []byte(key))
		et.i32(cg.AtVType, cg.VTBool)
		et.null(cg.AtStr)
		et.null(cg.AtStrRaw)
		et.null(cg.AtInt)
		et.null(cg.AtDbl)
		et.bool(cg.AtBool, val)
		et.null(cg.AtUnsupported)
		if err := et.endRow(w); err != nil {
			return err
		}
	}
	if semiIdx < len(w.km) {
		k := w.km[semiIdx]
		k.addBool(k.key(key), int32(owner), links, val)
		return w.maybeFlushKm()
	}
	return nil
}

// AddSemiNone appends a value-less entry (e.g. VTEmptyArr, VTEmpty) to semi-structured column semiIdx.
func (w *fileWriter) AddSemiNone(semiIdx int, owner uint32, links [2]int32, key string, vtype uint8) error {
	if semiIdx < len(w.semiEntries) {
		et := w.semiEntries[semiIdx]
		et.i32(cg.AtOwner, int32(owner))
		et.bytes(cg.AtKey, []byte(key))
		et.i32(cg.AtVType, int32(vtype))
		et.null(cg.AtStr)
		et.null(cg.AtStrRaw)
		et.null(cg.AtInt)
		et.null(cg.AtDbl)
		et.null(cg.AtBool)
		et.null(cg.AtUnsupported)
		if err := et.endRow(w); err != nil {
			return err
		}
	}
	if semiIdx < len(w.km) {
		k := w.km[semiIdx]
		k.addNone(k.key(key), vtype, int32(owner), links)
		return w.maybeFlushKm()
	}
	return nil
}

// AddSemiStrArray appends a string-array entry and its elements to semi-structured column semiIdx.
func (w *fileWriter) AddSemiStrArray(semiIdx int, owner uint32, links [2]int32, key string, vals [][]byte) error {
	if len(vals) == 0 {
		return w.AddSemiNone(semiIdx, owner, links, key, cg.VTEmptyArr)
	}
	if semiIdx < len(w.semiEntries) {
		attrRow, err := w.addSemiArrayHeader(semiIdx, owner, key, cg.VTStrArr)
		if err != nil {
			return err
		}
		el := w.semiElems[semiIdx]
		for _, v := range vals {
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
	}
	if semiIdx < len(w.km) {
		k := w.km[semiIdx]
		kid := k.key(key)
		for _, v := range vals {
			k.addStr(kid, int32(owner), links, string(v))
		}
		return w.maybeFlushKm()
	}
	return nil
}

// AddSemiIntArray appends an int64-array entry and its elements to semi-structured column semiIdx.
func (w *fileWriter) AddSemiIntArray(semiIdx int, owner uint32, links [2]int32, key string, vals []int64) error {
	if len(vals) == 0 {
		return w.AddSemiNone(semiIdx, owner, links, key, cg.VTEmptyArr)
	}
	if semiIdx < len(w.semiEntries) {
		attrRow, err := w.addSemiArrayHeader(semiIdx, owner, key, cg.VTIntArr)
		if err != nil {
			return err
		}
		el := w.semiElems[semiIdx]
		for _, v := range vals {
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
	}
	if semiIdx < len(w.km) {
		k := w.km[semiIdx]
		kid := k.key(key)
		for _, v := range vals {
			k.addInt(kid, int32(owner), links, v)
		}
		return w.maybeFlushKm()
	}
	return nil
}

// AddSemiDoubleArray appends a float64-array entry and its elements to semi-structured column semiIdx.
func (w *fileWriter) AddSemiDoubleArray(semiIdx int, owner uint32, links [2]int32, key string, vals []float64) error {
	if len(vals) == 0 {
		return w.AddSemiNone(semiIdx, owner, links, key, cg.VTEmptyArr)
	}
	if semiIdx < len(w.semiEntries) {
		attrRow, err := w.addSemiArrayHeader(semiIdx, owner, key, cg.VTDoubleArr)
		if err != nil {
			return err
		}
		el := w.semiElems[semiIdx]
		for _, v := range vals {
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
	}
	if semiIdx < len(w.km) {
		k := w.km[semiIdx]
		kid := k.key(key)
		for _, v := range vals {
			k.addDbl(kid, int32(owner), links, v)
		}
		return w.maybeFlushKm()
	}
	return nil
}

// AddSemiBoolArray appends a bool-array entry and its elements to semi-structured column semiIdx.
func (w *fileWriter) AddSemiBoolArray(semiIdx int, owner uint32, links [2]int32, key string, vals []bool) error {
	if len(vals) == 0 {
		return w.AddSemiNone(semiIdx, owner, links, key, cg.VTEmptyArr)
	}
	if semiIdx < len(w.semiEntries) {
		attrRow, err := w.addSemiArrayHeader(semiIdx, owner, key, cg.VTBoolArr)
		if err != nil {
			return err
		}
		el := w.semiElems[semiIdx]
		for _, v := range vals {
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
	if semiIdx < len(w.km) {
		k := w.km[semiIdx]
		kid := k.key(key)
		for _, v := range vals {
			k.addBool(kid, int32(owner), links, v)
		}
		return w.maybeFlushKm()
	}
	return nil
}

func (w *fileWriter) addSemiArrayHeader(semiIdx int, owner uint32, key string, vtype uint8) (int32, error) {
	et := w.semiEntries[semiIdx]
	attrRow := int32(w.rows[et.t])
	et.i32(cg.AtOwner, int32(owner))
	et.bytes(cg.AtKey, []byte(key))
	et.i32(cg.AtVType, int32(vtype))
	et.null(cg.AtStr)
	et.null(cg.AtStrRaw)
	et.null(cg.AtInt)
	et.null(cg.AtDbl)
	et.null(cg.AtBool)
	et.null(cg.AtUnsupported)
	return attrRow, et.endRow(w)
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

	raw, err := w.footer()
	if err != nil {
		return Result{}, err
	}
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
