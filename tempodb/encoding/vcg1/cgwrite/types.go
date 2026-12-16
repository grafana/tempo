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

func SemiStr(v []byte) SemiValue             { return SemiValue{Type: cg.VTStr, str: v} }
func SemiInt(v int64) SemiValue              { return SemiValue{Type: cg.VTInt, num: uint64(v)} }
func SemiDouble(v float64) SemiValue         { return SemiValue{Type: cg.VTDouble, num: math.Float64bits(v)} }
func SemiBool(v bool) SemiValue {
	var n uint64
	if v {
		n = 1
	}
	return SemiValue{Type: cg.VTBool, num: n}
}
func SemiNone(vtype uint8) SemiValue         { return SemiValue{Type: vtype} }
func SemiStrArray(v [][]byte) SemiValue      { return SemiValue{Type: cg.VTStrArr, arr: v} }
func SemiIntArray(v []int64) SemiValue       { return SemiValue{Type: cg.VTIntArr, arr: v} }
func SemiDoubleArray(v []float64) SemiValue  { return SemiValue{Type: cg.VTDoubleArr, arr: v} }
func SemiBoolArray(v []bool) SemiValue       { return SemiValue{Type: cg.VTBoolArr, arr: v} }

// Writer is the contract for writing a generic CG file described by a cgfile.FileSchema.
type Writer interface {
	AppendI32(t, c int, v int32)
	AppendI64(t, c int, v int64)
	AppendF64(t, c int, v float64)
	AppendBool(t, c int, v bool)
	AppendBytes(t, c int, v []byte)
	AppendNull(t, c int)
	EndRow(t int) error

	AddSemi(semiIdx int, row uint32, carry [2]int32, key string, val SemiValue) error

	MemBytes() int
	Close() (Result, error)
}

// New starts a CG file on w described by schema.
func New(w io.Writer, schema *cg.FileSchema, opts Options) (Writer, error) {
	return newWriter(w, schema, opts)
}
