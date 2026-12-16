// Package cgfile defines the Column-Group (CG) file format contracts and provides a generic
// reader for self-describing CG files.
//
// Files are organized into contracts (types, constants, interfaces) and implementations:
//
//   - Contracts: spec.go (wire constants and primitives), schema.go (FileSchema structs),
//     types.go (Footer, Group, Chunk, Page, Buf, Run, Values, Dict, Column, Reader, Request).
//   - Implementations: schema_codec.go, wire_cursor.go, wire_footer.go, wire_directory.go,
//     wire_decode.go, wire_run.go, reader.go, and internal/fetcher.
package cgfile
