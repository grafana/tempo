// Package cg defines the public contracts and wire-format schema for Column-Group (CG) files:
// self-describing columnar files with structured column groups and dual-copy (row-major +
// key-major) semi-structured columns.
//
// Implementations live in separate child packages that import cg:
//   - cg/reader: CG file reader, footer/page/run decoders, and coalescing range fetcher.
//   - cg/writer: CG file writer, column encoders, page/chunk/key-major buffers, and footer writer.
package cg
