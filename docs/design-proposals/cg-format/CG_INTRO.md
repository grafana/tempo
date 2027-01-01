# CG: introduction

CG ("column groups") is a generic columnar file format. This page explains what the format is
and how a read works. The precise physical layout is in [CG_SPEC.md](CG_SPEC.md), and every
numbered code is registered in [CG_VARIANTS.md](CG_VARIANTS.md).

| document | contents |
|---|---|
| CG_INTRO.md | concepts, logical view, how a read works |
| [CG_SPEC.md](CG_SPEC.md) | physical layout, footer field by field, invariants, reader rules |
| [CG_VARIANTS.md](CG_VARIANTS.md) | registry of every numbered code: versions, encodings, kinds, types |

## Concepts

| term | meaning |
|---|---|
| file | one object: interleaved data blocks (chunks and flushes), then a footer, then a fixed trailer |
| table | a row space: rows `0..n`, numbered across the whole file. Every column of the table has one value (or null) per row |
| column | scalar (int, double, bool, bytes; nullable or not), or semi-structured: per row, a list of `(key, value)` pairs with mixed value types |
| column group | a storage unit: a subset of columns of one table, stored together with one group encoding |
| chunk | the unit a structured group writes: per-column dictionaries, then pages, contiguous (about 4 MiB by default) |
| page | one row range of every column of a structured group |
| buffer | one column of one page: optional null levels, then a value section |
| flush | the unit a key-major group writes: its buffered entries sorted by key and cut into runs |
| run | the entries of one `(key, value type)` in a flush: table row IDs, an optional dictionary, values, and carried columns |
| footer | the only metadata: self-describing schema, key dictionaries, row counts, and where every page and run is |

In one sentence: *a file holds tables; a table's columns are stored by column groups; a
structured group writes chunks of pages, with one buffer per column per page; a semi-structured
column is stored row-major, key-major or both, and key-major data is cut into runs of one
`(key, value type)`.*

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
│  more tables, joined according to the user-defined schema           │
│ ┌─────────────────────────────────────────────────────────────────┐ │
│ │ FOOTER   schema │ key dictionaries │ rows per table │ sections  │ │
│ └─────────────────────────────────────────────────────────────────┘ │
└─────────────────────────────────────────────────────────────────────┘
```

Relationships between tables are defined by the user's schema — for example, using integer
row-ID columns to join parent and child tables. To the CG file format these are ordinary integer
columns; only the schema's user interprets the relationship.

## How a read works

1. **Footer.** Read the trailer and the footer (one request when the footer size is known up
   front). Decode the schema and row counts; decode a group's directory section only when the
   query touches that group.
2. **Windows.** Cut the request's row range into processing windows using page row ranges and
   zone maps in the footer.
3. **Plan the bytes.** From the footer, list every byte range the window needs before reading any
   data: the pages of the columns it scans, the runs of the keys it filters on, and the pages its
   output gathers. No page header or index is read first.
4. **Read and decode.** Fetch the planned ranges, decode the buffers, and evaluate the query.
   Filtering on a semi-structured key reads only that key's runs; reading an output column fetches
   only the pages holding the matched rows.
