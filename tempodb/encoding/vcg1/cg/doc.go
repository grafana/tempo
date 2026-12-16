// Package cg defines the public contracts for reading and writing Column-Group (CG) files:
// self-describing columnar files with structured column groups and dual-copy (row-major +
// key-major) semi-structured columns.
//
// All wire-level encoding, decoding, buffering, and I/O implementation details are hidden
// under internal/ (internal/format, internal/reader, internal/writer). Callers only depend on
// the contracts in this package.
package cg
