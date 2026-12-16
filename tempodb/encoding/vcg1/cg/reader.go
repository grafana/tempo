package cg

import (
	"context"

	"github.com/klauspost/compress/zstd"

	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cg/internal/reader"
)

// DefaultWindow is the default I/O coalescing window size (1 MiB).
const DefaultWindow = reader.DefaultWindow

// Reader-side contract types.
type (
	RangeReader  = reader.RangeReader
	ReaderOption = reader.Option
	Reader       = reader.Reader
	Request      = reader.Request
	Footer       = reader.Footer
	GroupDef     = reader.GroupDef
	SemiInfo     = reader.SemiInfo
	Group        = reader.Group
	Chunk        = reader.Chunk
	Page         = reader.Page
	Buf          = reader.Buf
	Column       = reader.Column
	Values       = reader.Values
	Dict         = reader.Dict
	KmFlush      = reader.KmFlush
	Run          = reader.Run
	RunRef       = reader.RunRef
	RunData      = reader.RunData
	PageSel      = reader.PageSel
	RowSel       = reader.RowSel
	Interval     = reader.Interval
	Stats        = reader.Stats
	Unit         = reader.Unit
	Range        = reader.Range
)

// WithWindow sets the read window size (default DefaultWindow).
func WithWindow(n int64) ReaderOption { return reader.WithWindow(n) }

// WithDecoder configures a caller-owned zstd decoder (not closed by Reader.Close).
func WithDecoder(d *zstd.Decoder) ReaderOption { return reader.WithDecoder(d) }

// Open reads and validates the trailer of a CG file of size bytes.
func Open(ctx context.Context, rr RangeReader, size int64, opts ...ReaderOption) (*Reader, error) {
	return reader.Open(ctx, rr, size, opts...)
}

// OpenKnown opens a CG file whose size and compressed footer length are known up front (no I/O).
func OpenKnown(rr RangeReader, size int64, footerLen uint32, opts ...ReaderOption) (*Reader, error) {
	return reader.OpenKnown(rr, size, footerLen, opts...)
}

// DecodeFooter decompresses and parses the footer bytes (without the trailer).
func DecodeFooter(dec *zstd.Decoder, compressed []byte) (*Footer, error) {
	return reader.DecodeFooter(dec, compressed)
}
