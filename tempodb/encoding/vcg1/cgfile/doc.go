// Package cgfile reads Column-Group (CG) files: self-describing columnar files with
// structured column groups and dual-copy (row-major + key-major) semi-structured columns.
//
// It implements the generic CG file specification without domain-specific schema or storage
// backend dependencies.
//
// Package layout separates public contracts from wire-level implementation details:
//
//   - Contracts: spec.go (wire types/codes), schema.go (FileSchema), footer.go (Footer),
//     reader.go (Reader, RangeReader), request.go (Request, Load/LoadRows), column.go (Column).
//   - Implementation: wire_cursor.go (binary cursor), wire_decode.go (page/buffer codecs),
//     wire_directory.go (footer directory stream decoders), wire_io.go (range coalescing fetcher),
//     wire_run.go (key-major run header/body decoding).
package cgfile
