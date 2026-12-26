# CG Tracing Schema (`cgtrace`)

How Tempo traces are stored in a Column-Group (CG) file (`tempodb/encoding/vcg1/cgtrace`): the
tables, column groups, high-level reading paths (`FindTraceByID` and `TraceIterator`), and a
worked two-trace example. To `cgfile` and `cgwrite` this is just a `FileSchema`; the tracing
semantics below live strictly in `cgtrace` and the `vcg1` encoding layer.

See [CG_INTRO.md](CG_INTRO.md), [CG_SPEC.md](CG_SPEC.md), and [CG_VARIANTS.md](CG_VARIANTS.md)
for the underlying generic file format.

## 1. Tables

A tracing CG block defines **7 tables** in trace-major order (each trace's rows stored
contiguously). Every parent table stores the row ID of its first child in each child table; a
parent row `r`'s children are the contiguous range `[first_child[r], first_child[r+1])`.

| id | table | columns (physical type, encoding; `z` = zoned, `?` = nullable) |
|---|---|---|
| 0 | `traces` | `trace_id` Bytes raw z, `start` z, `end` z, `duration` z (I64 delta), `root_service`, `root_span` (dict), `first_stat`, `first_resource`, `first_span`, `first_scope`, `first_event`, `first_link` (I32 delta, z) |
| 1 | `service_stats` | `service_name` dict, `span_count`, `error_count` |
| 2 | `resources` | `service_name` dict, `dropped`, `first_scope` z, `first_span` z, `attrs` (semi) |
| 3 | `scopes` | `name`, `version` (dict), `dropped`, `first_span` z, `attrs` (semi) |
| 4 | `spans` | `span_id` raw, `parent_span_id` raw ?, `parent_id`, `nested_left`, `nested_right`, `child_count`, `name` dict, `kind` I64, `trace_state` raw, `start` I64 z, `duration` I64 z, `status_code` I64 z, `status_message` raw, `dropped_attrs`, `dropped_events`, `dropped_links`, `rounded15` z, `rounded60` z, `rounded300` z, `rounded3600` z, `first_event` z, `first_link` z, `attrs` (semi) |
| 5 | `events` | `time` I64 z, `name` dict, `dropped`, `attrs` (semi) |
| 6 | `links` | `trace_id`, `span_id`, `trace_state` (raw), `dropped`, `attrs` (semi) |

Integers without a stated type are `I32`, all `DELTA_BINARY_PACKED`.

## 2. Column Groups

Each table partitions its columns into structured groups and (for tables with `attrs`) dual-copy
semi-structured groups:

| table | group | kind | columns / notes |
|---|---|---|---|
| `traces` | `tmeta` | structured | `trace_id`, `start`, `end`, `duration`, `root_service`, `root_span`, `first_resource`, `first_span` |
| | `tcuts` | structured | `first_stat`, `first_scope`, `first_event`, `first_link` (cut with `tmeta`) |
| `service_stats` | `sstats` | structured | `service_name`, `span_count`, `error_count` |
| `resources` | `res` | structured | `service_name`, `dropped`, `first_scope`, `first_span` |
| | `res_attrs_rm` | semi-structured (row-major) | `attrs` |
| | `res_attrs_km` | semi-structured (key-major) | `attrs`, carrying `[first_span, span_count]` |
| `scopes` | `scope` | structured | `name`, `version`, `dropped`, `first_span` |
| | `scope_attrs_rm` | semi-structured (row-major) | `attrs` |
| | `scope_attrs_km` | semi-structured (key-major) | `attrs`, carrying `[first_span, span_count]` |
| `spans` | `sstruct` | structured | `parent_id`, `nested_left`, `nested_right`, `child_count` |
| | `score` | structured | `name`, `kind`, `start`, `duration`, `status_code` (cut with `sstruct`) |
| | `sids` | structured | `span_id`, `parent_span_id` (cut with `sstruct`) |
| | `smeta` | structured | `trace_state`, `status_message`, `dropped_*`, `first_event`, `first_link` (cut with `sstruct`) |
| | `sround` | structured | `rounded15`, `rounded60`, `rounded300`, `rounded3600` (cut with `sstruct`) |
| | `span_attrs_rm` | semi-structured (row-major) | `attrs` |
| | `span_attrs_km` | semi-structured (key-major) | `attrs` |
| `events` | `ev` | structured | `time`, `name`, `dropped` |
| | `event_attrs_rm` | semi-structured (row-major) | `attrs` |
| | `event_attrs_km` | semi-structured (key-major) | `attrs`, carrying `[span_row]` |
| `links` | `ln` | structured | `trace_id`, `span_id`, `trace_state`, `dropped` |
| | `link_attrs_rm` | semi-structured (row-major) | `attrs` |
| | `link_attrs_km` | semi-structured (key-major) | `attrs`, carrying `[span_row]` |

Notes:

- **Carried columns (`carry`).** Key-major attribute runs for `resources` and `scopes` carry
  `[first_span, span_count]`; runs for `events` and `links` carry `[span_row]`. A filter on a
  resource, scope, event, or link attribute resolves directly to span row IDs in one I/O wave
  without reading the intermediate structured table.
- **`parent_span_id`** is stored as null when it equals the span ID derived from `parent_id`
  within the trace, and stored verbatim otherwise (e.g., a root span whose parent is external).

## 3. Reading (`FindTraceByID` & `TraceIterator`)

### `FindTraceByID` (`tracebyid.go`, `otlp.go`)

Point lookup of a single trace by 16-byte `trace_id`, returning an OTLP `*tempopb.Trace`:

1. **Locate trace row**: prune `traces.trace_id` pages using their byte zone maps (`BMin`/`BMax`),
   load only the matching page(s), and binary-search for `trace_id` (traces are stored in
   trace-ID order).
2. **Walk down the hierarchy in coalesced waves**:
   - Load the matched trace row (and next row) to read its `first_*` child ranges.
   - Load the trace's rows in `service_stats`, `resources`, and `spans`, plus the row-major
     resource/span attribute pages whose `row` zone overlaps them.
   - Load `scopes`, `events`, `links`, and their matching row-major attribute pages.
   - Load any matching array-element pages (0 I/O when no array attributes overlap).
3. **Assemble OTLP**: reconstruct `ResourceSpans → ScopeSpans → Spans` (re-deriving null
   `parent_span_id`s from `parent_id` / `nested_left`) and attach all attributes, events, and
   links.

### `TraceIterator` (`iter.go`)

Full-block sequential iterator used by compaction and WAL flushing:

- Walks traces in file (trace-ID) order (`Peek` / `Skip` / `Next`) and rebuilds each trace row.
- Reads only the structured tables and row-major attribute streams (key-major runs are skipped).
- **Page-by-page streaming with bounded memory**: each table owns its own `cgfile.Request` and
  loads **1 page per column group** on demand (all columns in a group share page cuts), dropping
  earlier decoded pages as rows advance and rotating the table's `Request` on chunk boundaries
  (releasing raw `Fetcher` buffers and old dictionaries). Peak RAM stays bounded by ~1–2 pages
  per column group plus the current trace's decoded rows.

## 4. Example Trace Layout

Trace A: service `api`, root span `GET /users` with child `db query`, which has one event
`retry` with attribute `attempt = 1`. Trace B: service `web`, one span `GET /` with an error status.

```text
traces          row  trace_id  first_stat  first_resource  first_scope  first_span  first_event
                0    A         0           0               0            0           0
                1    B         1           1               1            2           1

resources       row  service_name  first_scope  first_span
                0    api           0            0
                1    web           1            2

spans           row  name        status  first_event   (events of span r: [first_event[r], first_event[r+1]))
                0    GET /users  unset   0             -> []
                1    db query    unset   0             -> [0]
                2    GET /       error   1             -> []

events          row  name
                0    retry
```

Span attributes, row-major copy (`span_attrs_rm`), one entry per row, ordered by `row`:

```text
entry  row  key               vtype   value
0      0    http.method       string  GET
1      0    http.status_code  int     200
2      1    db.system         string  pg
3      2    http.method       string  GET
4      2    http.status_code  int     500
```

The same attributes, key-major copy (`span_attrs_km`), one flush. Key dictionary (footer):
`0 db.system`, `1 http.method`, `2 http.status_code`.

```text
run  key               type    rows    dictionary  values      zone
0    db.system         string  [1]     [pg]        [0]
1    http.method       string  [0, 2]  [GET]       [0, 0]
2    http.status_code  int     [0, 2]              [200, 500]  200..500
```

Event attributes, key-major (`event_attrs_km`), with carried `[span_row]`:

```text
run  key      type  rows  values  carry[0] (span_row)
0    attempt  int   [0]   [1]     [1]
```

- **`{ span.http.status_code = 500 }`**: footer maps `"http.status_code"` → key ID `2` → run `2`
  (zone `200..500` matches). Reading run `2` (one byte range) yields `rows = [0, 2]`,
  `values = [200, 500]` → span `2` matches. No other key's attributes are read.
- **`{ event.attempt = 1 }`**: reading run `0` of `event_attrs_km` yields `rows = [0]` and
  `carry[0] = [1]` (span `1`) directly without reading the `events` table.
- **`FindTraceByID(B)`**: `traces.trace_id` page zones locate trace row `1`; subsequent waves
  read only the pages covering trace `1`, resource `1`, spans `[2, 3)`, events `[1, 1)`, and the
  row-major attribute entries with `row == 2`.
