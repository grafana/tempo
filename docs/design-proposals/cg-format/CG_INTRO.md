# CG: introduction

CG ("column groups") is a generic columnar file format, written by `crates/fmt-cg`. Tempo's
trace blocks are its first user (`crates/cg-trace`). This page explains what the format is and
how a read works. The precise byte layout is in [CG_SPEC.md](CG_SPEC.md).

| document | contents |
|---|---|
| CG_INTRO.md | motivation, concepts, diagrams, how a read works |
| [CG_SPEC.md](CG_SPEC.md) | the byte layout, the footer field by field, invariants, reader rules |
| [CG_VARIANTS.md](CG_VARIANTS.md) | registry of every numbered code: versions, encodings, kinds, types |
| [CG_RATIONALE.md](CG_RATIONALE.md) | the cost model and the design decisions, with what was rejected |
| [CG_TRACING.md](CG_TRACING.md) | the tracing schema and a worked two-trace example |
| [CG_QUERY_PLANS.md](CG_QUERY_PLANS.md) | how the engine runs queries over a CG file (not part of the format) |
| [proposals/](proposals/) | how to propose a format change |

## Motivation

Tempo stores traces in vParquet5. On an object store, every byte range a query touches is a
round trip, and tracing every request of every query shows where Parquet spends them:

- **Metadata before data.** Page indexes and page headers must be read before the pages they
  describe.
- **Nesting.** Repetition and definition levels are 42% of a vParquet5 block, and every scan
  decodes them.
- **Shared attribute columns.** All attribute keys share one key column and one value column, so
  a filter on one key reads the attributes of every key.

CG is designed so that a query reads only what it names: one footer request, then the bytes of
the columns and keys it uses. Its goal: requests per query no higher than vParquet5 for every
query, with fewer bytes.

## Concepts

| term | meaning |
|---|---|
| file | one object: data regions, then a footer, then a fixed trailer |
| table | a row space: rows `0..n`, numbered across the whole file. Every column of the table has one value (or null) per row |
| column | scalar (int, double, bool, bytes; nullable or not), or semi-structured: per row, a list of `(key, value)` with mixed value types |
| column group | a storage unit: some columns of one table, stored together with one group encoding |
| chunk | the unit a structured group writes: its dictionaries, then its pages, contiguous (about 2 MiB) |
| page | one row range of every column of a structured group |
| buffer | one column of one page: optional null levels, then a value section |
| flush | the unit a key-major group writes: its buffered entries sorted by key and cut into runs |
| run | the entries of one (key, value type) in a flush: owner rows, a dictionary, values, carried columns |
| footer | the only metadata: schema, row counts, and where every page and run is |

In one sentence: *a file holds tables; a table's columns are stored by column groups; a
structured group writes chunks of pages, with one buffer per column per page; a semi-structured
column is stored row-major, key-major or both, and key-major data is cut into runs of one
(key, type).*

Tables and column groups are **logical**: no byte range of the file is "a table" or "a group".
Chunks and flushes of all groups are interleaved in the order they fill, and the footer says
which group each one belongs to.

## Logical view

```
┌─────────────────────────────────────────────────────────────────────┐
│ FILE                                                                │
│ ┌─────────────────────────────────────────────────────────────────┐ │
│ │ TABLE  (rows 0..n)                                              │ │
│ │                                                                 │ │
│ │  structured column groups                                       │ │
│ │ ┌────────────────────────┐ ┌────────────────────────┐           │ │
│ │ │ GROUP a                │ │ GROUP b                │  ...      │ │
│ │ │ ┌────────┐ ┌────────┐  │ │ ┌────────┐             │           │ │
│ │ │ │ col x  │ │ col y  │  │ │ │ col z  │             │           │ │
│ │ │ └────────┘ └────────┘  │ │ └────────┘             │           │ │
│ │ └────────────────────────┘ └────────────────────────┘           │ │
│ │                                                                 │ │
│ │  semi-structured column, stored by one or two groups            │ │
│ │ ┌──────────────────────────┐ ┌────────────────────────────────┐ │ │
│ │ │ GROUP row-major          │ │ GROUP key-major                │ │ │
│ │ │ ┌──────────────────────┐ │ │ ┌────────────────────────────┐ │ │ │
│ │ │ │ row 0: k1=v, k2=v    │ │ │ │ KEY k1                     │ │ │ │
│ │ │ └──────────────────────┘ │ │ │ ┌────────────────────────┐ │ │ │ │
│ │ │ ┌──────────────────────┐ │ │ │ │ RUN (k1, string) rows  │ │ │ │ │
│ │ │ │ row 1: k1=v          │ │ │ │ └────────────────────────┘ │ │ │ │
│ │ │ └──────────────────────┘ │ │ └────────────────────────────┘ │ │ │
│ │ │ ...                      │ │ ...                            │ │ │
│ │ └──────────────────────────┘ └────────────────────────────────┘ │ │
│ └─────────────────────────────────────────────────────────────────┘ │
│  more tables, linked by row offsets stored on the parent            │
│ ┌─────────────────────────────────────────────────────────────────┐ │
│ │ FOOTER   schema │ key dictionaries │ rows per table │ sections  │ │
│ └─────────────────────────────────────────────────────────────────┘ │
└─────────────────────────────────────────────────────────────────────┘
```

Tables link to each other through int columns that hold rows of another table. A parent stores
the row of its first child (`traces.first_span`), so a trace's spans are the range
`[first_span[r], first_span[r + 1])`. To the format these are ordinary int columns; only the
schema's user knows what they mean.

## Physical view

```
┌──────┬─────────┬─────────┬──────────┬─────────┬─ ─ ─┬────────┬─────────┐
│"TCG1"│ chunk   │ chunk   │ km flush │ chunk   │ ... │ footer │ trailer │
│      │ group a │ group b │ group k  │ group a │     │ (zstd) │ 10 B    │
└──────┴─────────┴─────────┴──────────┴─────────┴─ ─ ─┴────────┴─────────┘
        └──── interleaved in the order they fill; no row groups ────┘

chunk    = dictionary* page*                      (one structured group)
page     = buffer per column of the group
km flush = key region*  (each key's runs, contiguous, keys in order)
run      = header │ owner rows │ [dictionary] │ [values] │ carried columns
trailer  = footer length │ footer variant │ version │ "TCG1"
```

## Units

| unit | in CG |
|---|---|
| metadata read | the footer, one request |
| I/O | a structured chunk (about 2 MiB by default), or one key's runs in a flush |
| encoding and compression | a buffer |
| decoding | a page (structured), a run (key-major) |
| processing | a window: a row range of every table, cut by the reader from footer zone maps |
| job (sharding) | a range of window cuts |

## How a read works

1. **Footer.** Read the trailer and the footer (one request when the footer size is known, as
   Tempo's `meta.json` records it). Decode the schema and row counts; decode a group's section
   only when the query touches that group.
2. **Windows.** Cut the request's row range into processing windows from page row ranges and the
   zone maps in the footer. Tracing cuts at trace boundaries: at the start of each page of
   `traces.first_span`'s group, the zone minimum of each `traces.first_*` column is the first row
   of that table.
3. **Plan the bytes.** From the footer, list every byte range the window needs before reading any
   data: the pages of the columns it scans, the runs of the keys it filters on, the pages its
   output gathers. No page header or index is read first.
4. **Read and decode.** Fetch the ranges, decode the buffers, evaluate the query. Filtering on a
   key reads only that key's runs; an output column reads only the pages holding the matched
   rows.

On the 2.4 GB benchmark block (1,353 MB as CG), `{ span.k = "v" }` reads the footer and `k`'s
runs, and trace by id reads the trace's pages and its row-major attribute entries. Measured
results are in [benchmark/](benchmark/README.md).
