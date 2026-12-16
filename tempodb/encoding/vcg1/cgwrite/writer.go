// Package cgwrite writes generic Column-Group (CG) files from a self-describing cgfile.FileSchema.
//
// Package layout separates the public contract from wire-level implementation details:
//
//   - Contract: writer.go (Writer, Options, Result, New, Append*, EndRow, AddSemi*, Close).
//   - Implementation: wire_enc.go (buffer/dict encoders), wire_group.go (page/chunk buffering),
//     wire_km.go (key-major run buffering), wire_footer.go (footer/trailer encoding),
//     wire_sink.go (part-buffered output sink).
package cgwrite

import (
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgwrite/internal/sink"
)

// Default writer limits.
const (
	PageBytes     = 256 << 10
	AttrPageBytes = 4 << 20
	ChunkBytes    = 4 << 20
	KmBytes       = 256 << 20
	PartBytes     = 8 << 20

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

// Options configures a Writer. Zero values use package defaults.
type Options struct {
	PageBytes     int
	AttrPageBytes int
	ChunkBytes    int
	KmBytes       int
	PartBytes     int
	ZstdLevel     zstd.EncoderLevel
}

// Result is returned by Writer.Close.
type Result struct {
	Size      uint64
	FooterLen uint32
}

type groupKey struct{ t, gi int }

// Writer writes a generic CG file described by a cgfile.FileSchema.
type Writer struct {
	schema *cg.FileSchema
	sink   *sink.Sink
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
func New(w io.Writer, schema *cg.FileSchema, opts Options) (*Writer, error) {
	if schema == nil || len(schema.Tables) == 0 {
		return nil, fmt.Errorf("cgwrite: schema must have at least one table")
	}
	lvl := opts.ZstdLevel
	if lvl == 0 {
		lvl = zstd.SpeedDefault
	}
	ze, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(lvl), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}

	fw := &Writer{
		schema:        schema,
		sink:          sink.New(w, valueOr(opts.PartBytes, PartBytes)),
		c:             &coder{zw: ze},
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
		ze.Close()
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
func (w *Writer) AppendI32(t, c int, v int32)    { w.tables[t].i32(c, v) }
func (w *Writer) AppendI64(t, c int, v int64)    { w.tables[t].i64(c, v) }
func (w *Writer) AppendF64(t, c int, v float64)  { w.tables[t].f64(c, v) }
func (w *Writer) AppendBool(t, c int, v bool)    { w.tables[t].bool(c, v) }
func (w *Writer) AppendBytes(t, c int, v []byte) { w.tables[t].bytes(c, v) }
func (w *Writer) AppendNull(t, c int)            { w.tables[t].null(c) }

// EndRow finishes one row of structured table t, cutting any full pages.
func (w *Writer) EndRow(t int) error {
	return w.tables[t].endRow(w)
}

// AddSemiStr appends a string entry to semi-structured column semiIdx (both row-major and
// key-major copies if present).
func (w *Writer) AddSemiStr(semiIdx int, owner uint32, links [2]int32, key string, val []byte) error {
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
func (w *Writer) AddSemiInt(semiIdx int, owner uint32, links [2]int32, key string, val int64) error {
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

func (w *Writer) maybeFlushKm() error {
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
func (w *Writer) Close() (Result, error) {
	defer w.c.zw.Close()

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
