package cgfile

import (
	"context"

	"github.com/klauspost/compress/zstd"
)

// DefaultWindow is the default I/O coalescing window size (1 MiB).
const DefaultWindow = 1 << 20

// DefaultMaxDecodedBytes caps zstd decompression memory for Reader-owned decoders (128 MiB).
const DefaultMaxDecodedBytes = 128 << 20

// RangeReader reads len(buf) bytes of a CG file starting at byte offset off.
type RangeReader interface {
	ReadRange(ctx context.Context, off int64, buf []byte) error
}

// Unit is the caching unit a byte range belongs to (a group chunk or one key's runs in a flush).
type Unit struct {
	Off, End int64
}

// Range is a byte range a reader needs, tagged with the Unit it lies in.
type Range struct {
	Off  int64
	Len  int64
	Unit Unit
}

// Stats reports the I/O performed by a reader request.
type Stats struct {
	Requests int64
	Bytes    int64
	Waves    int64
}

// Trailer is the last TrailerLen bytes of the file.
type Trailer struct {
	FooterLen uint32 // compressed footer bytes, right before the trailer
	Variant   uint8
	Version   uint8
}

// GroupDef is one column group of a table: its column ids in page order.
type GroupDef struct {
	Name string
	Cols []int
}

// SemiInfo describes one semi-structured column in the footer: its table, the virtual
// table ids assigned to its row-major entry and element streams (or -1 if absent), and its
// key-major dictionary/flush index (or -1 if absent).
type SemiInfo struct {
	Table        int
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
}

// ZoneKind is the kind of a page zone.
type ZoneKind uint8

const (
	ZoneNone ZoneKind = iota
	ZoneInt
	ZoneBytes
)

// Zone is the min/max of a buffer's non-null values.
type Zone struct {
	Kind     ZoneKind
	Min, Max int64  // ZoneInt
	BMin     []byte // ZoneBytes
	BMax     []byte
}

// Buf locates one buffer: def levels (DefLen bytes, iff Nulls > 0) then the value section.
type Buf struct {
	Off    int64 // absolute file offset
	Len    uint32
	DefLen uint32
	Nulls  uint32
	Flags  uint8
	Zone   Zone
}

// DictDesc locates a zstd-compressed PLAIN dictionary page.
type DictDesc struct {
	Off     int64
	Len     uint32
	Entries uint32
}

// Page is one page of a group: one buffer per group column, all covering the same rows.
type Page struct {
	First uint32 // file row of the first row
	Rows  uint32
	Chunk int32 // index of the page's chunk in its group
	Bufs  []Buf // group column order
}

// Chunk is one group chunk (a flush of a group): a contiguous region holding its
// dictionaries then its pages.
type Chunk struct {
	Off   int64
	Len   int64
	Dicts []DictDesc // per group column; zero = no dictionary
	Pages []Page     // sub-slice of Group.Pages
}

// Group is a decoded group section: every chunk of a group of a table.
type Group struct {
	Table, Index int
	Cols         []int
	Chunks       []Chunk
	Pages        []Page // every page of the group in row order (all chunks)
}

// Run is one (key, value type) run of a key-major flush.
type Run struct {
	Key   uint32 // index into Footer.Keys[km]
	VType uint8
	VCol  uint8  // VColNone = no value buffer
	First uint32 // first entry of the run within its flush
	Rows  uint32
	Off   int64
	Len   uint32
	Zone  Zone // ZoneInt for int runs, else ZoneNone
}

// KmFlush is one key-major flush: the entries of table rows [Row0, Row0+Rows).
type KmFlush struct {
	Row0, Rows uint32
	Off, Len   int64
	Runs       []Run // sorted by (key, vtype)
}

// RunRef names one run of a key-major flush.
type RunRef struct {
	Km, Flush, Run int
}

// RunData is one decoded key-major run. Rows holds the table row index per entry (non-decreasing),
// and Carry holds any carried integer columns configured in FileGroup.Carry.
type RunData struct {
	Ref   RunRef
	Meta  Run
	Rows  []uint32 // table row index per entry, non-decreasing
	Vals  *Values  // nil when the run has no value buffer (VCol == VColNone)
	Dict  *Dict    // the run's string dictionary (Vals.Dict codes index it)
	Carry [][]uint32
}

// RunBody is a run's buffers, from its header (absolute offsets).
type RunBody struct {
	Row   Buf
	Dict  DictDesc
	Val   *Buf
	Carry []Buf
}

// Values is one decoded buffer (a page of a column, or a run buffer), one entry per row.
// Exactly one value representation is set, by physical type:
//
//   - INT32 / INT64: Ints (INT32 sign-extended; unsigned model fields are the low 32 bits).
//   - DOUBLE: Floats. BOOLEAN: Bools.
//   - BYTE_ARRAY: Codes into a dictionary (Dict = true; NullCode for nulls) or plain values
//     Data[Offs[i]:Offs[i+1]] (Dict = false; nulls are empty).
//
// Null rows hold zero values; Valid is nil when the buffer has no nulls.
type Values struct {
	First uint32 // file row of entry 0 (group pages; 0 for run buffers)
	N     int
	Phys  Phys
	Valid []bool

	Ints   []int64
	Floats []float64
	Bools  []bool

	Dict  bool
	Codes []uint32
	Data  []byte
	Offs  []uint32
}

// Dict is a dictionary of byte-array values.
type Dict struct {
	Values [][]byte
	index  map[string]uint32
}

// Column is one column's state in a request: its pages (from the footer), the pages decoded
// so far, and its merged dictionary.
type Column struct {
	T, C      int
	Spec      ColSpec
	Group     *Group // nil when the column is in no group (not stored)
	K         int    // position in the group
	tableName string

	pages  []*Values
	chunks []chunkDict
	dict   Dict
}

type chunkDict struct {
	loaded bool
	wanted bool
	remap  []uint32 // chunk code -> merged code; nil = identity
	ints   []int64  // INT32 dictionary values
}

// Reader is the block-level state of one CG object: immutable after Open and safe for
// concurrent use. All per-request state lives in a Request.
type Reader struct {
	rr      RangeReader
	size    int64
	trailer Trailer
	window  int64
	zstd    *zstd.Decoder
	shared  bool // zstd is owned by the caller
	known   bool // footer length known up front: each request reads footer + trailer at once
}

// Option configures a Reader.
type Option func(*Reader)

// Request is the state of one request on a CG file: the footer it read, the bytes it fetched,
// and what it decoded. Not safe for concurrent use.
type Request struct {
	rd    *Reader
	F     *Footer
	fetch *Fetcher
	dec   decoder

	groups [][]*Group
	km     [][]KmFlush
	kmDone []bool
	cols   map[colKey]*Column
	runs   map[RunRef]*RunData

	ranges []Range
}

type colKey struct{ t, c int }

// PageSel selects pages (indices into the column's group pages) of one column.
type PageSel struct {
	T, C  int
	Pages []int
}

// Interval is a half-open file-row interval [Lo, Hi).
type Interval struct{ Lo, Hi uint32 }

// RowSel selects row intervals of columns in table T. Empty Cols selects all stored columns.
type RowSel struct {
	T    int
	Cols []int
	Ivs  []Interval
}
