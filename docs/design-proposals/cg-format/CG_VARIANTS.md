# CG variant registry

Every numbered code in a CG file, with its meaning and status. A code not listed here is
unknown, and a reader MUST reject a file that uses it ([CG_SPEC.md](CG_SPEC.md) §7). To add a
code, add a row here in the same change as its writer and reader, following
[proposals/](proposals/).

Status: **stable** (written by the default writer), **reserved** (refused by readers, kept so
the number is not reused), **proposed** (not built).

## 1. File version (trailer)

| code | status | layout |
|---|---|---|
| 2 | reserved | an earlier layout; readers say "rewrite the block" |
| 3 | reserved | footer anchors, no `cut_with`; readers say "rewrite the block" |
| 4 | stable | this specification |

## 2. Footer variant (trailer)

| code | status | meaning |
|---|---|---|
| 1 | stable | "enriched" for structured groups: every buffer's length, nulls and zone in the footer. "Basic" for runs: six fields per run (key delta, value type, value column, entries, length, zone flag) plus an optional int zone; buffer details in the run header |

## 3. Buffer value encoding (buffer flags bits 0-2)

| code | status | encoding (Parquet [Encodings.md](https://github.com/apache/parquet-format/blob/master/Encodings.md)) |
|---|---|---|
| 0 | stable | `PLAIN` |
| 1 | stable | `RLE_DICTIONARY` (indices into the chunk's or run's dictionary) |
| 2 | stable | `DELTA_BINARY_PACKED` |
| 3 | stable | `DELTA_LENGTH_BYTE_ARRAY` |
| 4-7 | free | |

## 4. Column encoding (schema)

The writer's intent for a scalar column. The buffer code (§3) says what was actually written.

| code | name | physical types | buffers written as |
|---|---|---|---|
| 0 | DictStr | Bytes | 1, or 3 after the per-chunk dictionary fallback |
| 1 | RawBytes | Bytes | 3 |
| 2 | DeltaInt | I32, I64 | 2 |
| 3 | PlainInt | I32, I64 | 0 |
| 4 | PlainDouble | F64 | 0 |
| 5 | PlainBool | Bool | 0 |
| 6 | DictInt | I32 | 1 |

## 5. Schema codes

**Column kind**

| code | kind |
|---|---|
| 0 | scalar (followed by physical type, column encoding, flags) |
| 1 | semi-structured |

**Physical type**

| code | type |
|---|---|
| 0 | I32 |
| 1 | I64 |
| 2 | F64 |
| 3 | Bool |
| 4 | Bytes |

**Group encoding**

| code | encoding |
|---|---|
| 0 | structured |
| 1 | semi-structured, row-major |
| 2 | semi-structured, key-major (followed by the carry list) |

**Zone kind** (buffer flags bits 5-6): 0 none, 1 int, 2 bytes; 3 free.

## 6. Value types and value columns

The value type of a semi-structured entry (`vtype` in entries, `value_type` of a run).

| code | value type | stored in |
|---|---|---|
| 0 | string | value column 0 `str` or 1 `str_raw` |
| 1 | int | value column 2 `int` |
| 2 | double | value column 3 `dbl` |
| 3 | bool | value column 4 `bool` |
| 4 | string array | the element stream; in the key-major copy each element is an entry of type 0 |
| 5 | int array | the element stream; key-major entries of type 1 |
| 6 | double array | the element stream; key-major entries of type 2 |
| 7 | bool array | the element stream; key-major entries of type 3 |
| 8 | empty array | nothing; runs have no values |
| 9 | unsupported | entry column 8 `unsupported` (no value column code); runs have no values |
| 10 | empty | nothing; runs have no values |

**Value column codes** (run `value_column`): code k is entry column 3 + k and element column
1 + k. 0 `str` and 1 `str_raw` say which entry column a string came from (dictionary or not in
the row-major copy); a run's own buffer is dictionary or `DELTA_LENGTH_BYTE_ARRAY` by the run
rule ([CG_SPEC.md](CG_SPEC.md) §8). 0xff: the run has no value buffer.

## 7. Proposed variants

Not built. Each needs a proposal with its expected cost before it gets a code.

| component | variant | expected effect |
|---|---|---|
| point copy | span-range sparse table ("alt 2"): one column per key over span-range pages | same requests as owner-ordered entries, fewer bytes for wide spans |
| footer | per-group footers, or zone maps split out of the footer | keeps the footer to one request when it grows past one read window |
| encodings | sampled cascading choice (BtrBlocks): FSST strings, FastLanes bit-packing / frame of reference, ALP doubles | smaller buffers; compressed-domain filters |
| integrity | a checksum per chunk and per run | detects corrupt regions |
