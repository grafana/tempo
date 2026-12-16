# CG file format specification, version 4

This document defines the physical layout of a CG file. [CG_INTRO.md](CG_INTRO.md) explains the
concepts; [CG_VARIANTS.md](CG_VARIANTS.md) lists every numbered code. The Go reference
implementation lives in `tempodb/encoding/vcg1/cg` (public contracts at the package root, with
wire-level format, reader, and writer implementations under `internal/`).

## 1. Conventions

The key words MUST, MUST NOT, SHOULD and MAY are to be read as in RFC 2119.

| notation | meaning |
|---|---|
| `u8` | one byte |
| `u32le` | 4-byte unsigned integer, little endian (the trailer, and Parquet PLAIN byte-array lengths) |
| `uv` | unsigned LEB128 varint, at most 64 bits |
| `iv` | signed varint: zigzag (`(v << 1) ^ (v >> 63)`), then `uv` |
| `bytes` | `uv` length, then that many bytes |
| `opt` | `uv`: 0 = absent, `v + 1` = present with value `v` |
| `zstd(x)` | one zstd frame whose content is `x` |
| `A*` | zero or more `A` |

All offsets are absolute byte offsets in the file. A row is a table row numbered from 0 across
the whole file.

## 2. File

```text
┌──────┬─────────┬─────────┬──────────┬─────────┬─ ─ ─┬────────┬─────────┐
│"TCG1"│ chunk   │ chunk   │ km flush │ chunk   │ ... │ footer │ trailer │
│      │ group a │ group b │ group k  │ group a │     │ (zstd) │ 10 B    │
└──────┴─────────┴─────────┴──────────┴─────────┴─ ─ ─┴────────┴─────────┘
        └──── interleaved in the order they fill; no row groups ────┘

file     = magic data* footer trailer
magic    = "TCG1"
data     = chunk | km-flush                           (any order, see §4.1; row-major groups write chunks)
chunk    = dictionary* page*                          (one dictionary per dict-encoded column in the group)
page     = buffer*                                    (one buffer per column of the group)
km-flush = key-region*                                (each key's runs, contiguous, keys in order)
footer   = zstd(footer-content)                       (§5)
trailer  = u32le footer_len | u8 footer_variant | u8 version | "TCG1"
```

| trailer field | value |
|---|---|
| `footer_len` | length of `footer` in bytes |
| `footer_variant` | 1 (the only variant defined) |
| `version` | 4 |

A reader MUST check the trailer magic, the version and the footer variant, and MUST reject a
file where any of them is unknown. A reader that holds the start of the file SHOULD also check
the leading magic (the reference reader does so for in-memory files only). The footer occupies `[size - 10 - footer_len, size - 10)`.

## 3. Buffers and dictionaries

A **buffer** is one column of one page, or one part of a run.

```text
buffer = [levels] values
levels = Parquet RLE / bit-packing hybrid, bit width 1, no length prefix; uncompressed
values = zstd(encoded) | encoded                       (raw flag set: stored uncompressed)
```

- `levels` is present only when the buffer has nulls. It holds one level per row, 1 = present,
  0 = null. Its byte length is `def_len` in the buffer's descriptor.
- `encoded` holds the non-null values only, in row order, in the buffer's value encoding:
  `PLAIN`, `RLE_DICTIONARY`, `DELTA_BINARY_PACKED` or `DELTA_LENGTH_BYTE_ARRAY`, exactly as in
  Parquet's [Encodings.md](https://github.com/apache/parquet-format/blob/master/Encodings.md).
  Physical type `I32` uses the INT32 forms, `I64` the INT64 forms, `F64` DOUBLE, `Bool` PLAIN
  bit-packed booleans, `Bytes` byte arrays.
- A writer SHOULD set the raw flag when the zstd frame is not smaller than `encoded`.

A **dictionary** is `zstd(plain)`, where `plain` is the Parquet PLAIN encoding of its entries
(byte arrays: `u32le` length, then bytes; INT32: 4 bytes little endian each). Dictionaries are
always compressed. `RLE_DICTIONARY` values index the dictionary of their column in the same
chunk (structured groups) or of their run (key-major groups).

A buffer's value encoding is the one in its descriptor (§5.3), not the column's encoding in the
schema: the schema's encoding is the writer's intent, and a dictionary column MAY fall back to a
plain encoding for some pages.

## 4. Data blocks (chunks and flushes)

### 4.1 Placement

Every column group writes its own data blocks (structured **chunks** for structured and
row-major groups, or **flushes** for key-major groups). Data blocks of different groups
interleave in the file in the order the writer flushes them. Data blocks MUST NOT overlap and
MUST lie between the leading magic and the footer. A data block's position is known only from
the footer.

### 4.2 Structured chunk

```text
chunk = dictionary* page*
page  = buffer*                 (one per column of the group, in group column order)
```

- The dictionaries come first: one per dictionary-encoded column that has values, in group
  column order, built over the values of the chunk's pages.
- Then the pages, in row order. Each page holds one row range of every column of the group.
- Dictionaries and buffers are contiguous, with no gaps, so their offsets are running sums of
  the lengths in the footer.

### 4.3 Row-major group

A semi-structured column stored row-major is two streams of structured chunks:

| stream | row space | columns (index: name, physical type, encoding, nullable) |
|---|---|---|
| entries | one row per entry, numbered across the file | 0 owner `I32` delta (zoned), 1 key `Bytes` dict, 2 vtype `I32` dict-int, 3 str `Bytes` dict ?, 4 str_raw `Bytes` delta-length ?, 5 int `I64` plain ?, 6 dbl `F64` plain ?, 7 bool `Bool` plain ?, 8 unsupported `Bytes` delta-length ? |
| elements | one row per array element, numbered across the file | 0 entry `I32` delta (zoned), 1 str ?, 2 str_raw ?, 3 int ?, 4 dbl ?, 5 bool ? |

`?` = nullable. An entry's `owner` is the row of the table it belongs to. Its value is in the one
value column matching `vtype` ([CG_VARIANTS.md](CG_VARIANTS.md) §6); arrays hold their elements in the
element stream, whose `entry` is the entry's row.

### 4.4 Key-major flush

```text
┌─────────────────────────────────────────────────────────────────────────┐
│ km-flush (keys in sorted key-dictionary order)                          │
│ ┌──────────────────────────────────────┐ ┌────────────────────────────┐ │
│ │ key-region (key k1)                  │ │ key-region (key k2) ...    │ │
│ │ ┌──────────────────┐ ┌─────────────┐ │ │                            │ │
│ │ │ run (k1, vtype0) │ │ run (k1,..) │ │ │                            │ │
│ │ └──────────────────┘ └─────────────┘ │ │                            │ │
│ └──────────────────────────────────────┘ └────────────────────────────┘ │
└─────────────────────────────────────────────────────────────────────────┘

run:
┌────────────┬────────┬─────────┬──────────────┬──────────┬───────────────┐
│ header_len │ header │ owner   │ [dictionary] │ [values] │ link*         │
│ (uv)       │        │ (delta) │ (zstd plain) │ (buffer) │ (carried I32) │
└────────────┴────────┴─────────┴──────────────┴──────────┴───────────────┘

km-flush   = key-region*        (keys in key-dictionary order)
key-region = run*               (one key's runs, by value type)
run        = uv header_len | header | owner | [dictionary] | [values] | link*
header     = bufdesc(owner)
             | u8 has_dict | [uv dict_len | uv dict_entries]
             | u8 misc                    (bit 0: has values; bits 1-7: number of links)
             | [bufdesc(values)] | bufdesc(link)*
bufdesc    = u8 flags | uv len | [uv def_len | uv null_count]     (§5.3 flags, no zone)
```

- A run holds every entry of one `(key, value type)` in the flush, ordered by owner row ID.
- `owner` is a `DELTA_BINARY_PACKED` buffer of non-negative owner row IDs (row indices in the
  semi-structured column's parent table), one per entry. It uses Parquet's `INT32` wire type
  because `DELTA_BINARY_PACKED` is defined over `INT32`/`INT64`.
- An array attribute contributes one entry per element, with the element's value type (`0-3`)
  and the array's owner row ID, so runs of array types (`4-7`) do not occur.
- `values` is one buffer of the run's value column. String runs use a dictionary of their own
  (`RLE_DICTIONARY`), or `DELTA_LENGTH_BYTE_ARRAY` without one (§8). Runs of empty-array,
  unsupported or empty type have no `values`.
- `link` buffers store carried integer columns alongside each entry (`INT32`
  `DELTA_BINARY_PACKED`). A key-major group's `carry` list names integer columns on the owner
  table (such as foreign-key or child-row-ID join columns) whose values at each entry's owner
  row are copied into `link` buffers. For example, if table `A` has a semi-structured column
  `props` and a join column `b_id`, declaring `carry: [b_id]` stores `b_id` inside each run so
  filtering on `props["k"] = "v"` yields both `owner` (row ID in `A`) and `b_id` in a single
  I/O wave without an extra round trip to read `A.b_id`.
- Buffers follow the header back to back in the order `owner`, `dictionary`, `values`, `link*`.

## 5. Footer

### 5.1 Content

```text
footer-content = schema
                 | uv n_key_dicts | key-dict*        (one per key-major group, schema order)
                 | uv rows*                          (one per table)
                 | bytes section*                    (one per group of every table, schema order)
key-dict       = uv n | bytes key*                   (sorted ascending by bytes, no duplicates)
```

`n_key_dicts` MUST equal the number of key-major groups. The content MUST end after the last
section.

### 5.2 Schema

```text
schema   = uv n_tables | table*
table    = bytes name | uv n_cols | column* | uv n_groups | group*
column   = bytes name | u8 kind | [u8 phys | u8 enc | u8 flags]       (kind 0 only)
           flags: bit 0 nullable, bit 1 zoned
group    = bytes name | uv n | uv col_id* | u8 group_enc | [uv n_carry | uv col_id*]
           | opt page_bytes | opt chunk_bytes | opt flush_bytes | opt cut_with
```

`kind`, `phys`, `enc` and `group_enc` codes are in [CG_VARIANTS.md](CG_VARIANTS.md). The carry
list is present only for key-major groups (`group_enc` 2). `page_bytes`, `chunk_bytes` and
`flush_bytes` record per-group overrides of the writer's settings (absent: the writer default
was used); readers MUST NOT depend on them.
`cut_with` is the index of the structured group whose page starts this group shares (§6).

A schema is valid when:

- table names are unique, and column and group names are unique within a table;
- every group has at least one column, and a semi-structured group exactly one;
- a structured group holds only scalar columns, a semi-structured group only a semi-structured
  column;
- every scalar column is in exactly one structured group, or in none if it is **carry-only**
  (listed in some key-major group's carry list);
- every semi-structured column is in at least one semi-structured group;
- carried columns are `I32` or `I64` columns of the group's table;
- `cut_with` names an earlier structured group of the same table, and only a structured group
  has it.

### 5.3 Sections

Each section is a set of 12 streams, so that every field is stored next to the same field of
other entries and zstd compresses the footer like columns:

```text
section = uv 12 | uv stream_len{12} | stream{12}
```

| # | stream | fields |
|---|---|---|
| 0 | HEAD | chunk or flush counts, flush owner ranges |
| 1 | REGION | region offsets and lengths |
| 2 | DICT | dictionary flag, length, entries |
| 3 | PROWS | page counts and page row counts |
| 4 | BFLAG | buffer flags |
| 5 | BLEN | buffer lengths, run lengths |
| 6 | BNULL | `def_len` and null counts |
| 7 | ZONE | zone payloads |
| 8 | RKEY | run key id deltas |
| 9 | RVT | run value types and value columns |
| 10 | RROWS | run counts and run entry counts |
| 11 | RMISC | run zone flags |

A field is read from its stream in the order below. Every stream MUST be consumed exactly.

**Buffer descriptor** (`flags` in BFLAG):

| bits | meaning |
|---|---|
| 0-2 | value encoding (CG_VARIANTS §3) |
| 3 | raw: value section not compressed |
| 4 | has nulls: `levels` present |
| 5-6 | zone kind: 0 none, 1 int, 2 bytes |

then `len` (BLEN), then if bit 4: `def_len`, `null_count` (BNULL), then the zone (ZONE): int
zone = `iv min | iv (max - min)`; bytes zone = `bytes min | bytes max`. Zones cover the non-null
values of the buffer (ints by value, byte strings by unsigned lexicographic order).

**Structured section** (columns = the group's columns):

```text
HEAD   uv n_chunks
per chunk:
  REGION uv offset | uv length
  per column: DICT u8 flag | [uv len | uv entries]
  PROWS  uv n_pages
  per page: PROWS uv rows | per column: buffer descriptor
```

The first dictionary starts at the chunk offset; dictionaries and then buffers follow at running
offsets, and MUST end exactly at `offset + length`. A page's first row is the sum of the rows of
the group's earlier pages.

**Row-major section**: `bytes entries | bytes elements`, each a structured section over the
columns of §4.3.

**Key-major section**:

```text
HEAD   uv n_flushes
per flush:
  HEAD   uv owner0 | uv owners
  REGION uv offset | uv length
  RROWS  uv n_runs
  per run:
    RKEY   uv key_id - previous key_id          (previous starts at 0 in each flush)
    RVT    u8 value_type | u8 value_column      (0xff: no values)
    RROWS  uv entries
    BLEN   uv length
    RMISC  u8 has_zone                          (every run; 1 only for int runs with values)
    ZONE   [iv min | iv (max - min)]            (when has_zone)
```

`key_id` indexes the group's key dictionary. A run's offset is the flush offset plus the lengths
of the runs before it; runs MUST end exactly at `offset + length`. A run's first entry is the sum
of the entries of the runs before it in the flush.

## 6. Invariants

A writer MUST produce, and a reader MAY rely on:

1. **Coverage.** The pages of a structured group cover rows `0..rows[t]` of its table, in order,
   with no gaps or overlaps. The same holds for the entry and element streams of a row-major
   group over their own row spaces.
2. **Order of chunks.** A group's chunks appear in the footer in row order.
3. **Shared cuts.** A group with `cut_with = w` has pages starting at exactly the rows where the
   pages of group `w` start.
4. **Row-major order.** Entries ascend by owner row; elements ascend by entry row.
5. **Key-major order.** A group's flushes have ascending, non-overlapping owner ranges
   `[owner0, owner0 + owners)`; owner rows outside every range have no entries. Within a flush, runs are sorted by (key bytes, value type); within a
   run, owner rows ascend and lie in the flush's owner range.
6. **File rows.** Every stored reference to a row (owners, entry rows, and any int column the
   schema's user stores as a row of another table) is a file row, not a window or page offset.
7. **Zones.** The buffers of a zoned I32, I64 or Bytes column carry a zone when they hold at
   least one value. The zoned flag has no effect on F64 and Bool columns.

## 7. Reader rules

A reader:

- MUST reject a file with an unknown version, footer variant, or any unknown code (kind,
  physical type, column encoding, group encoding, buffer value encoding, zone kind), and MUST NOT
  guess its meaning;
- MUST reject a footer whose section stream count is not 12, whose streams or content have
  trailing bytes, or whose regions do not end at their declared length;
- MAY decode only the sections of the groups a request touches;
- MAY read any subset of a structured chunk: a dictionary and the buffers it needs are separate
  byte ranges;
- SHOULD read a run whole: its header carries its buffer lengths.

Not yet enforced by the reference reader (`cgfile`):

- unknown buffer value encodings (4-7) fail only when that buffer is decoded, not at footer
  decode;
- unused flag bits, run `value_type` codes and nonzero values of the dictionary flags other than
  1 are not checked;
- a single stream with leftover bytes is not detected (only the sum of stream lengths is);
- a run's header plus buffers is not checked against the run length in the footer;
- key dictionary order and `key_id` bounds are not checked.

## 8. Writer settings (non-normative)

These are defaults of the reference writer (`cgwrite`), not part of the format. Readers MUST NOT
depend on them.

| setting | default | meaning |
|---|---|---|
| `page_bytes` | 256 KiB | uncompressed bytes of all a group's columns per page; ignored for a group with `cut_with`, which copies its leader's cuts |
| `chunk_bytes` | 4 MiB | a group writes its pending pages, with their per-column dictionaries, before the next page would pass this size (an estimate: one large page makes a larger chunk) |
| dictionary fallback | `chunk_bytes / 4` | a string column whose dictionary passes this writes the rest of the chunk's pages `DELTA_LENGTH_BYTE_ARRAY` |
| `flush_bytes` | 256 MiB | estimated buffered entries of a key-major group before it flushes |
| raw strings in runs | ≥ 64 values and > 50% distinct | a string run is stored without a dictionary |
| zstd level | default | for buffers, dictionaries and the footer |

## 9. Integrity and versioning

- Version 4 has no checksums. A file whose write stopped before the trailer has no footer and is
  unreadable.
- Any breaking change to the layout above increases `version`.
- New codes (encodings, kinds, types) can be added in [CG_VARIANTS.md](CG_VARIANTS.md) without a
  version change, because readers that do not know a code reject the file (§7). Changing the
  meaning of an existing code requires a new version.
