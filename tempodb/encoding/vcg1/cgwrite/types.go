// Package cgwrite writes generic Column-Group (CG) files from a self-describing cgfile.FileSchema.
//
// Files are organized into contracts and implementations:
//
//   - Contract: types.go (Writer interface, Options, Result, New).
//   - Implementations: writer.go, wire_enc.go, wire_group.go, wire_km.go, wire_footer.go, and wire_sink.go.
package cgwrite

import (
	"io"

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

// Writer is the contract for writing a generic CG file described by a cgfile.FileSchema.
type Writer interface {
	AppendI32(t, c int, v int32)
	AppendI64(t, c int, v int64)
	AppendF64(t, c int, v float64)
	AppendBool(t, c int, v bool)
	AppendBytes(t, c int, v []byte)
	AppendNull(t, c int)
	EndRow(t int) error

	AddSemiStr(semiIdx int, owner uint32, links [2]int32, key string, val []byte) error
	AddSemiInt(semiIdx int, owner uint32, links [2]int32, key string, val int64) error
	AddSemiDouble(semiIdx int, owner uint32, links [2]int32, key string, val float64) error
	AddSemiBool(semiIdx int, owner uint32, links [2]int32, key string, val bool) error
	AddSemiNone(semiIdx int, owner uint32, links [2]int32, key string, vtype uint8) error
	AddSemiStrArray(semiIdx int, owner uint32, links [2]int32, key string, vals [][]byte) error
	AddSemiIntArray(semiIdx int, owner uint32, links [2]int32, key string, vals []int64) error
	AddSemiDoubleArray(semiIdx int, owner uint32, links [2]int32, key string, vals []float64) error
	AddSemiBoolArray(semiIdx int, owner uint32, links [2]int32, key string, vals []bool) error

	MemBytes() int
	Close() (Result, error)
}

// New starts a CG file on w described by schema.
func New(w io.Writer, schema *cg.FileSchema, opts Options) (Writer, error) {
	return newWriter(w, schema, opts)
}
