# CG variant registry

Every numbered code in a CG file, with its meaning and status. A code not listed here is
unknown, and a reader MUST reject a file that uses it ([CG_SPEC.md](CG_SPEC.md) §7). To add a
code, add a row here in the same change as its writer and reader.

Status: **stable** (written by the default writer), **proposed** (not built).

## 1. File version (trailer)

| code | status | layout |
|---|---|---|
| 4 | stable | this specification |

## 2. Footer variant (trailer)

| code | status | meaning |
|---|---|---|
| 1 | stable | enriched directory for structured groups (every buffer's length, nulls, and zone in the footer) and run directory for key-major groups (six fields per run plus optional int zone; buffer details in the run header) |

## 3. Buffer value encoding (buffer flags bits 0-2)

Stored in bits 0-2 of the per-buffer flags byte (8 slots; 4-7 free). If more than 8 buffer
encodings are ever needed, an extended flag bit or a new footer variant can carry a wider code.

| code | status | encoding (Parquet [Encodings.md](https://github.com/apache/parquet-format/blob/master/Encodings.md)) |
|---|---|---|
| 0 | stable | `PLAIN` |
| 1 | stable | `RLE_DICTIONARY` (indices into the chunk's per-column dictionary or the run's dictionary) |
| 2 | stable | `DELTA_BINARY_PACKED` |
| 3 | stable | `DELTA_LENGTH_BYTE_ARRAY` |
| 4-7 | free | |

## 4. Column encoding (schema)

Stored as a `u8` (256 codes; 7-255 free for future encodings). Records the writer's intent for a
scalar column; the per-buffer code (§3) records what was actually written. Collection data is
modeled either as a child table linked by row IDs (for structured collections) or via a
semi-structured column's element stream (§6).

| code | name | physical types | buffers written as |
|---|---|---|---|
| 0 | DictStr | Bytes | 1, or 3 after the per-chunk dictionary fallback |
| 1 | RawBytes | Bytes | 3 |
| 2 | DeltaInt | I32, I64 | 2 |
| 3 | PlainInt | I32, I64 | 0 |
| 4 | PlainDouble | F64 | 0 |
| 5 | PlainBool | Bool | 0 |
| 6 | DictInt | I32 | 1 |
| 7-255 | free | | |

## 5. Schema codes

**Column kind** (`u8`)

Distinguishes fixed-type scalar columns (whose schema entry carries `phys`, `enc`, and `flags`)
from schemaless `(key, value)` map columns (whose storage layout is defined by their row-major
and/or key-major groups rather than a single physical type).

| code | kind |
|---|---|
| 0 | scalar (followed by physical type, column encoding, flags) |
| 1 | semi-structured |
| 2-255 | free |

**Physical type** (`u8`, scalar columns)

Parquet-compatible scalar wire types. Structured collections are represented as separate tables
joined by row-ID columns rather than nested physical types; codes 5-255 are free for future
physical types.

| code | type |
|---|---|
| 0 | I32 |
| 1 | I64 |
| 2 | F64 |
| 3 | Bool |
| 4 | Bytes |
| 5-255 | free |

**Group encoding** (`u8`)

| code | encoding |
|---|---|
| 0 | structured |
| 1 | semi-structured, row-major |
| 2 | semi-structured, key-major (followed by the carry list) |
| 3-255 | free |

**Zone kind** (buffer flags bits 5-6): 0 none, 1 int, 2 bytes; 3 free.

## 6. Semi-structured value types and value columns

The value type (`u8`, codes 11-255 free) of a semi-structured entry (`vtype` in row-major
entries, `value_type` of a key-major run). In the initial set, `int` is signed 64-bit (`I64`)
and `double` is IEEE-754 64-bit (`F64`), matching OpenTelemetry/Tempo attribute semantics;
additional numeric or nested types (e.g., `uint64`, `int32`, `float32`, nested maps) can be
assigned codes 11-255 without changing the file version.

| code | value type | stored in |
|---|---|---|
| 0 | string | value column 0 `str` or 1 `str_raw` |
| 1 | int (`I64`) | value column 2 `int` |
| 2 | double (`F64`) | value column 3 `dbl` |
| 3 | bool | value column 4 `bool` |
| 4 | string array | the element stream; in the key-major copy each element is an entry of type 0 |
| 5 | int array (`I64`) | the element stream; key-major entries of type 1 |
| 6 | double array (`F64`) | the element stream; key-major entries of type 2 |
| 7 | bool array | the element stream; key-major entries of type 3 |
| 8 | empty array | nothing; runs have no values |
| 9 | unsupported | entry column 8 `unsupported` (no value column code); runs have no values |
| 10 | empty | nothing; runs have no values |
| 11-255 | free | |

**Value column codes** (run `value_column`): code `k` is entry column `3 + k` and element column
`1 + k`. `0` (`str`) and `1` (`str_raw`) indicate which entry column a string came from in the
row-major copy; a run's own buffer is dictionary or `DELTA_LENGTH_BYTE_ARRAY` by the run rule
([CG_SPEC.md](CG_SPEC.md) §8). `0xff`: the run has no value buffer.

## 7. Proposed variants

Not built. Each needs a design proposal before it gets a code.

| component | variant | expected effect |
|---|---|---|
| row-major copy | range-partitioned sparse table: one column per key | fewer bytes for wide rows |
| footer | per-group footers, or zone maps split out of the footer | keeps the footer to one request when it grows past one read window |
| encodings | sampled cascading choice (BtrBlocks): FSST strings, FastLanes bit-packing / frame of reference, ALP doubles | smaller buffers; compressed-domain filters |
| integrity | a checksum per chunk and per run | detects corrupt data blocks |
