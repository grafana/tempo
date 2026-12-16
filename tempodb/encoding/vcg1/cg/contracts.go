package cg

import "context"

// RangeReader reads len(buf) bytes of a CG file starting at byte offset off.
type RangeReader interface {
	ReadRange(ctx context.Context, off int64, buf []byte) error
}

// Stats reports the I/O performed by a reader request.
type Stats struct {
	Waves    int64
	Requests int64
	Bytes    int64
}

// Add accumulates o into s.
func (s *Stats) Add(o Stats) {
	s.Requests += o.Requests
	s.Bytes += o.Bytes
	s.Waves += o.Waves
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

// Interval is a half-open file-row interval [Lo, Hi).
type Interval struct{ Lo, Hi uint32 }

// RowSel selects row intervals of columns in table T. Empty Cols selects all stored columns.
type RowSel struct {
	T    int
	Cols []int
	Ivs  []Interval
}

// RunRef identifies one key-major run (keymap level, flush index, run index).
type RunRef struct{ Level, Flush, Run int }

// WriteResult is returned by Writer.Close.
type WriteResult struct {
	Size      uint64
	FooterLen uint32
}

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
