// Package cgwrite writes generic Column-Group (CG) files from a self-describing cgfile.FileSchema.
//
// Files are organized into contracts and implementations:
//
//   - Contract: types.go (Writer interface, SemiValue, Options, Result, New).
//   - Implementations: writer.go, wire_enc.go, wire_group.go, wire_km.go, wire_footer.go, and wire_sink.go.
package cgwrite

import (
	"io"
	"math"

	"github.com/klauspost/compress/zstd"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
)

// Default writer limits.
const (
	PageBytes     = 256 << 10
	AttrPageBytes = 4 << 20
	ChunkBytes    = 4 << 20
	KmBytes       = 256 << 20
	PartBytes     = 8 << 20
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

// SemiValue is a compact tagged value for semi-structured entries (56 bytes on the stack,
// zero heap allocations for all scalar value types). Construct via SemiStr, SemiInt,
// SemiDouble, SemiBool, SemiNone, or Semi{Str,Int,Double,Bool}Array.
type SemiValue struct {
	Type uint8
	num  uint64
	str  []byte
	arr  any
}

// SemiStr constructs a string SemiValue.
func SemiStr(v []byte) SemiValue { return SemiValue{Type: cg.VTStr, str: v} }

// SemiInt constructs an int64 SemiValue.
func SemiInt(v int64) SemiValue { return SemiValue{Type: cg.VTInt, num: uint64(v)} }

// SemiDouble constructs a float64 SemiValue.
func SemiDouble(v float64) SemiValue { return SemiValue{Type: cg.VTDouble, num: math.Float64bits(v)} }

// SemiBool constructs a boolean SemiValue.
func SemiBool(v bool) SemiValue {
	var n uint64
	if v {
		n = 1
	}
	return SemiValue{Type: cg.VTBool, num: n}
}

// SemiNone constructs a value-less SemiValue (VTEmpty, VTEmptyArr, or VTUnsupported).
func SemiNone(vtype uint8) SemiValue { return SemiValue{Type: vtype} }

// SemiUnsupported constructs a VTUnsupported SemiValue carrying raw bytes.
func SemiUnsupported(v []byte) SemiValue { return SemiValue{Type: cg.VTUnsupported, str: v} }

// SemiStrArray constructs a string-array SemiValue.
func SemiStrArray(v [][]byte) SemiValue { return SemiValue{Type: cg.VTStrArr, arr: v} }

// SemiIntArray constructs an int64-array SemiValue.
func SemiIntArray(v []int64) SemiValue { return SemiValue{Type: cg.VTIntArr, arr: v} }

// SemiDoubleArray constructs a float64-array SemiValue.
func SemiDoubleArray(v []float64) SemiValue { return SemiValue{Type: cg.VTDoubleArr, arr: v} }

// SemiBoolArray constructs a boolean-array SemiValue.
func SemiBoolArray(v []bool) SemiValue { return SemiValue{Type: cg.VTBoolArr, arr: v} }

// Writer is the contract for writing a generic CG file described by a cgfile.FileSchema.
type Writer interface {
	// AppendI32 appends an INT32 value to structured table t, column c.
	AppendI32(t, c int, v int32)
	// AppendI64 appends an INT64 value to structured table t, column c.
	AppendI64(t, c int, v int64)
	// AppendF64 appends a DOUBLE value to structured table t, column c.
	AppendF64(t, c int, v float64)
	// AppendBool appends a BOOLEAN value to structured table t, column c.
	AppendBool(t, c int, v bool)
	// AppendBytes appends a BYTE_ARRAY value to structured table t, column c.
	AppendBytes(t, c int, v []byte)
	// AppendNull appends a null value to nullable structured table t, column c.
	AppendNull(t, c int)
	// EndRow finishes one row of structured table t, cutting any full pages.
	EndRow(t int) error

	// AddSemi appends a semi-structured key-value entry for semi-structured column semiIdx
	// (ordered by appearance of FileCol{Semi: true} across FileSchema.Tables). carry must
	// match the length of the column's key-major FileGroup.Carry (or nil when unused).
	AddSemi(semiIdx int, row uint32, carry []int32, key string, val SemiValue) error

	// MemBytes estimates the writer's currently buffered in-memory bytes.
	MemBytes() int
	// Close flushes all pending pages, chunks, key-major runs, and writes the footer and trailer.
	Close() (Result, error)
}

// New starts a CG file on w described by schema.
func New(w io.Writer, schema *cg.FileSchema, opts Options) (Writer, error) {
	return newWriter(w, schema, opts)
}
