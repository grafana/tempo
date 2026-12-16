package cg

import (
	"io"

	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cg/internal/writer"
)

// WriterOptions configures a CG file Writer. Zero values use package defaults.
type WriterOptions = writer.Options

// WriteResult is returned by Writer.Close.
type WriteResult = writer.Result

// Writer is the contract for writing a generic CG file described by a FileSchema.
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

	Close() (WriteResult, error)
}

// NewWriter starts a CG file on w described by schema.
func NewWriter(w io.Writer, schema *FileSchema, opts WriterOptions) (Writer, error) {
	return writer.New(w, schema, opts)
}
