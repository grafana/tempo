---
Author: Mario Rodríguez (@mapno)
Created: November 2026
Last updated: 2026-12-15
---

# vParquet5 Attribute Index

## Summary

A vParquet5 block stores traces in `data.parquet`, organized trace by trace.
Attributes such as `http.method` or `customer.id` are spread across every span, resource, event, and link,
and the generic attribute columns hold every key mixed together.
Answering "what values does `http.method` have?" means scanning those shared columns.

This proposal adds an optional companion file, `attribute.index`,
that stores the same attribute data **grouped by key**.
All of `http.method`'s values sit in one place,
so tag names, tag values, and attribute conditions read only the keys they need.

`data.parquet` stays authoritative.
If the index is missing, invalid, or more expensive than Parquet for a given query,
Tempo reads Parquet exactly as it does today.
Results are always identical.

## Key-major vs. row-major

Picture the block as a spreadsheet:

- **Row-major (`data.parquet`):**
  read one row at a time,
  meaning one span with all its attributes.
  This works well for "give me this trace."
- **Key-major (`attribute.index`):**
  read one attribute key at a time,
  meaning every value of `http.method`, then every value of `service.version`, and so on.
  This works well for "what values does this key have?" and "does this key exist at all?"

"Key-major" means the data is organized by attribute key first.

## Building blocks

The file is built from a few simple pieces.

- **Row group:**
  Parquet already splits a block into chunks called row groups,
  and block jobs address row groups.
  The index uses the same boundaries,
  and row numbers count from the job's first row group,
  so the index lines up with how Tempo already shards queries.
- **Flush (the I/O unit):**
  while the block is written,
  the index buffers entries for one scope (span, resource, and so on)
  until a byte budget is reached, then writes them out.
  A flush always covers one or more whole row groups.
  Reading a key costs roughly one range read per flush,
  so fewer, larger flushes mean fewer object-store requests.
- **Run (the core concept):**
  all the values of **one key and one value type within one flush**,
  for example "every string value of `span.http.method` in row groups 0–3."
  A run is usually dictionary-encoded:
  a small list of the distinct values (`GET`, `POST`, `PUT`)
  followed by compact codes recording where each value appears.
  When a flush spans multiple row groups,
  each dictionary entry also carries a compact per-value row-group bitset
  so sharded lookups know which values appear in a job's row groups
  without scanning the full value stream.
  Dedicated-column runs (`run.Column && run.Dictionary`) are stored dictionary-only,
  omitting value codes and postings completely
  because dedicated-column iterators stay on Parquet.
  A key's runs within a flush are contiguous,
  so one read covers all its value types
  without touching any other key.
- **Skipped run:**
  some keys have nearly unique values,
  such as request IDs, session tokens, or UUIDs.
  They gain nothing from dictionary compression
  and would bloat index storage and writer memory.
  When a run exceeds the distinctness threshold,
  the writer drops its values and marks it `Skipped` (`0` payload bytes).
  The key, scope, value type, and row-group coverage are still recorded,
  so existence checks stay exact,
  while value lookups on that key fall back to `data.parquet`.
- **Directory (the table of contents):**
  a sorted list of every key,
  with per-scope type masks recording which scopes and value types each key appears in,
  plus the location of every flush and run.
  A missing key or a clear mask bit proves absence without reading any run.
- **Trailer:**
  a fixed 32-byte footer that records where the directory starts,
  so a reader can begin from the end of the file.

## File layout

Each indexed block keeps `meta.json` and `data.parquet` and adds `attribute.index`.
Flushes are appended as row groups complete;
the directory and trailer are written last.

```
Block directory:  meta.json  │  data.parquet (authoritative)  │  attribute.index

attribute.index layout and read order:
┌────────┬──────────────────────────────────────────┬───────────────────────┬─────────┐
│ Header │ Flushes (per scope, whole row groups)    │ Directory             │ Trailer │
│  16 B  │ ┌────────────────────┬─────────────────┐ │ • Source identity     │  32 B   │
│        │ │ Flush 0 (RG 0..k)  │ Flush 1 (...)   │ │ • Sorted Keys + masks │ offset  │
│        │ │ ┌─────────┬──────┐ │                 │ │ • Flushes & Runs      │ length  │
│        │ │ │ Run A   │Run B │ │  ...            │ │   (offsets, RGs,      │ magic   │
│        │ │ │dict|vals│skip 0│ │                 │ │    Skipped flag)      │         │
│        │ │ └────▲────┴──────┘ │                 │ │                       │         │
│        │ └──────┼─────────────┴─────────────────┘ │                       │         │
└────────┴────────┼─────────────────────────────────┴───────────▲───────────┴────▲────┘
                  │                                             │                │
                  │  ③ Read only matching key's run             │ ② Binary-      │ ① Fetch
                  │    (dict-only if whole flush;               │   search Keys  │   trailer &
                  │     Parquet fallback if Skipped)            │   & type masks │   directory
                  │                                             │                │
                  └──► ④ Slice run to job's row-group range via run.RowGroups
```

A lookup works in four steps:

1. Fetch the trailer and directory in a single trailing range read.
   This is cached per block.
2. Binary-search the directory for the requested attribute name.
3. Read only that key's runs,
   or stop here if the directory already answers the query.
4. Trim those runs to the job's row-group range.

Intrinsics, trace payloads, and fallback column scans stay on `data.parquet`.

## What is indexed

- **All five scopes:**
  resource, instrumentation scope, span, event, and link attributes.
- **What `data.parquet` stores, not the original trace:**
  values held in a dedicated column or in `ServiceName` are indexed under their logical key.
  This includes the empty string `""`, because `ServiceName` is a required Parquet column.
  Everything else is indexed as stored.
  No value is stored twice, and intrinsics are not indexed.
- **One entry per value:**
  a scalar produces one entry and an array produces one entry per element.
  Empty arrays and unsupported values produce a presence-only entry.
- **No comparison logic of its own:**
  predicates, rendering, and deduplication stay in vParquet5 and Tempo.
  The index only finds where the data is.

## Queries

The index is a drop-in source of identical results, not a separate query engine.
A job still selects row groups,
and time filters and trace assembly stay in the Parquet iterators.

### Tag names and tag values (autocomplete)

- **Unfiltered tag names (`SearchTags`):**
  listed straight from the directory when the job covers whole flushes,
  or by checking each run's row-group coverage when the job is sharded.
- **Unfiltered tag values (`SearchTagValues`):**
  streamed from run dictionaries through the existing callback,
  so Tempo still renders, deduplicates, and applies limits.
  When a job is sharded across a subset of a flush's row groups,
  per-value row-group bitsets filter the dictionary in memory
  so both dedicated and generic tag-value lookups avoid scanning `valuesData`.
  A skipped run falls back to `data.parquet`.

### TraceQL pruning from the directory alone

These use only the directory and read no runs.

- **Absent-key pruning:**
  if a key is not in the directory, or not in the requested scope,
  the condition cannot match,
  so the block is pruned with zero Parquet reads.
- **Scope narrowing for unscoped filters:**
  filters such as `.k = v` or `.k != nil` could match in any scope.
  If the directory shows `k` exists in only one scope,
  the query narrows to that scope and avoids an ambiguous cross-scope join.
- **Dedicated-column pruning:**
  for dedicated columns (`span.http.method != nil`, `select(...)`, `by (...)`),
  if the directory proves no values for that key spilled into the generic attribute columns in that scope,
  the engine skips scanning those generic columns entirely.

### Search, TraceQL Metrics, and filtered autocomplete (Milestone 3)

- **Pure-intrinsic fast path:**
  queries with zero conditions or only intrinsic / `resource.service.name` conditions
  (such as `{} | rate()`, `rate() by (resource.service.name)`, and drilldown queries)
  bypass the planner completely without locking or opening `attribute.index`.
- **Index-backed iterators:**
  an index-backed `parquetquery.Iterator` replaces the Parquet attribute iterator,
  using the same predicates, join modes, and `RowNumber`s.
  Everything above it runs unchanged,
  and one query tree can mix index and Parquet iterators.
  Each iterator reads the run dictionary first
  (filtering entries against the job's row-group bitset mask when sharded)
  and skips the rest of the run when no dictionary entry matches.
- **Cost-based choice with dictionary pre-check:**
  for each iterator,
  the planner uses the index when the matching runs plus topology
  are smaller than the corresponding Parquet column chunks across the overlapping row groups.
  When runs plus topology are larger than Parquet,
  but the query is a selective inner join whose dictionary sections alone are smaller than Parquet,
  the planner pre-evaluates the dictionaries first:
  if zero entries match, it returns an empty iterator immediately;
  otherwise it compares only the surviving run bodies plus matched-row-group topology against Parquet
  and falls back to Parquet if they are not smaller (reusing the pre-decoded dictionary when chosen).
  It falls back to Parquet immediately if any overlapping run is `Skipped`.

`OpNotExists`, intrinsics, the second pass, and `keyNameIterator` stay on Parquet.

## Owner-major postings and topology (Milestone 3)

Tag names and values only need to know *which values exist*.
Search and metrics also need to know *where each value is*:
the exact span, resource, or scope it belongs to,
expressed as a `parquetquery.RowNumber`
(one position per nesting level, each counted within its parent).

Milestone 3 adds this using an **owner-major** layout
gated behind format feature bits so earlier milestones stay lean:

- **Owner-major postings:**
  within each non-skipped generic run,
  entries stay ordered by ascending block-wide owner ordinal
  (the same stored order as `valuesData`).
  Each run adds three independently compressed parallel streams:
  owner deltas (`owners`), attribute indices (`attrIdx`), and array element indices (`elemIdx`).
  They are read only after the dictionary confirms at least one matching value.
  Because `valuesData` and postings advance in lockstep in ascending owner order,
  a run streams ascending `RowNumber`s with zero sorting,
  multiple runs merge via a small k-way merge,
  and `SeekTo` skips whole row groups using `run.RowGroups`.
- **Topology:**
  owners are numbered block-wide, in stored order, per scope.
  Small per-row-group offset arrays map each parent to its first child,
  so any owner number converts to an exact `RowNumber` without decoding `data.parquet`.
  Raw Snappy-compressed topology bytes (~14 MB across a 3.75 GB block,
  versus ~620 MB decoded)
  are cached per row group on the reader
  so subsequent queries avoid repeating topology range reads.
  Decoded offset slices stay **query-scoped** (never retained across queries)
  and **scope-aware**:
  resource, instrumentation, and span queries stop decoding after `scopeFirstSpan`,
  skipping `spanFirstEvent` and `spanFirstLink` to cut per-query topology memory by over half.

```
Stored hierarchy in row group 0:

  trace 0 ──┬── resource 0 ── scope 0 ── spans 0, 1
            └── resource 1 ──┬── scope 1 ── span 2
                             └── scope 2 ── spans 3, [4], 5
  trace 1 ───── resource 2 ── scope 3 ── spans 6, 7

Topology offset arrays (offsets[parent] = first child ordinal, with trailing total):

  resourceOffsets = [ 0,  2,  3 ]           (trace    -> resource)
  scopeOffsets    = [ 0,  1,  3,  4 ]       (resource -> scope)
  spanOffsets     = [ 0,  2,  3,  6,  8 ]   (scope    -> span)

Worked example — resolving span ordinal 4:
  1. spanOffsets:     3 <= 4 < 6  ──► scope = 2,    local span     = 4 - 3 = 1
  2. scopeOffsets:    1 <= 2 < 3  ──► resource = 1, local scope    = 2 - 1 = 1
  3. resourceOffsets: 0 <= 1 < 2  ──► trace = 0,    local resource = 1 - 0 = 1
  Result: RowNumber = [trace 0, resource 1, scope 1, span 1]
```

## Why owner-major? (Alternatives evaluated)

Before committing to the Milestone 3 layout,
we prototyped and benchmarked three index architectures side by side
on a 3.75 GB real-world vParquet5 block
(311 benchmark cases, 20 shards × 3 repeats, 10 ms / 200 MiB/s simulated object store, 0 equivalence diffs):

| Variant | Layout | Overall wall (p50 sum, 309 non-`traceByID` cases) | Backend bytes | Trade-off |
| --- | --- | ---: | ---: | --- |
| Parquet (baseline) | Row-major `data.parquet` | 108.7 s | 6,085 MB | Full generic column scans on attribute queries |
| **Owner-major** | Values + postings in ascending owner order + topology | **66.2 s (−39%)** | **3,409 MB (−44%)** | Largest end-to-end speedup; zero-sort streaming for equality, regex, `exists`, `select`, `by`, and range predicates |
| Inverted postings | Value-major dictionary → per-value owner posting lists | 72.6 s (−33%) | 3,578 MB (−41%) | Fast on selective `=` / `IN`, but high-fanout regex, `exists`, `select`, and `by` require merging many posting lists |
| Row-group bitsets | Dictionary + per-value RG bitsets only (prunes Parquet RGs) | 87.9 s (−19%) | 4,618 MB (−24%) | Smallest index and great for sharded `tagvalues`, but matching RGs still pay full Parquet generic-column scans |

Owner-major won on wall time, CPU (−49%), backend bytes (−44%), and reads (−32%)
because TraceQL workloads combine selective equality filters with `exists`, `select`, `by`, and regex queries.
We then folded the two strongest ideas from the other prototypes into owner-major:
**per-value row-group bitsets** (eliminating `valuesData` scans on sharded `SearchTagValues`
and allowing dictionary-only dedicated column runs)
and **high-cardinality run skipping**,
along with compressed per-row-group topology caching,
query-scoped/scope-aware topology decoding,
pure-intrinsic fast paths,
and dense-run dictionary pre-checks.

### End-to-end verification (`owner-major-v2`)

Running the final `owner-major-v2` prototype (354 MB index for the 3.75 GB block,
9,037 runs with 232 high-cardinality runs skipped)
back-to-back against Parquet on the same binary
across all 309 non-`traceByID` cases
(20 shards, 10 ms / 200 MiB/s simulated backend, 0 equivalence diffs):

| Query family (cases) | Wall total (Parquet → index) | Backend bytes (Parquet → index) | Backend reads (Parquet → index) | Alloc bytes (Parquet → index) |
| --- | ---: | ---: | ---: | ---: |
| `metadata` (46) | 272.8 s → 16.0 s (**−94.1%**) | 17.92 → 0.62 GB (**−96.5%**) | 11,096 → 895 (**−91.9%**) | 26.05 → 3.99 GB (**−84.7%**) |
| — dedicated `tagvalues` (20) | 24.0 s → 9.3 s (**−61.3%**) | 1.58 → 0.33 GB (**−78.8%**) | 1,217 → 497 (**−59.2%**) | — |
| — generic `tagvalues` (20) | 220.2 s → 6.7 s (**−96.9%**) | 15.07 → 0.29 GB (**−98.1%**) | 8,083 → 398 (**−95.1%**) | — |
| `metrics` (164) | 881.0 s → 629.3 s (**−28.6%**) | 61.12 → 38.20 GB (**−37.5%**) | 31,773 → 22,277 (**−29.9%**) | 82.21 → 45.98 GB (**−44.1%**) |
| — generic metrics (80) | 535.8 s → 284.1 s (**−47.0%**) | 39.72 → 17.25 GB (**−56.6%**) | 19,485 → 10,350 (**−46.9%**) | — |
| — dedicated metrics (78) | 314.6 s → 314.0 s (**−0.2%**) | 19.69 → 19.24 GB (**−2.3%**) | 11,275 → 10,914 (**−3.2%**) | — |
| `search` (99) | 653.7 s → 512.8 s (**−21.6%**) | 42.55 → 29.73 GB (**−30.1%**) | 36,384 → 30,990 (**−14.8%**) | 45.70 → 25.90 GB (**−43.3%**) |
| — generic search (50) | 368.0 s → 252.7 s (**−31.3%**) | 26.20 → 14.27 GB (**−45.5%**) | 19,273 → 14,601 (**−24.2%**) | — |
| — dedicated search (48) | 281.3 s → 256.0 s (**−9.0%**) | 16.15 → 15.26 GB (**−5.5%**) | 16,831 → 16,109 (**−4.3%**) | — |
| **All 309 cases** | **1,807.5 s → 1,158.1 s (−35.9%)** | **121.58 → 68.55 GB (−43.6%)** | **79,253 → 54,162 (−31.7%)** | **153.96 → 75.87 GB (−50.7%)** |

Memory stayed below Parquet across the full suite:
median `HeapAlloc` dropped from 102.6 MiB to 82.4 MiB (peak 686.6 → 317.1 MiB)
and median RSS dropped from 213.2 MiB to 191.1 MiB (peak 751.9 → 405.1 MiB).
Caching Snappy-compressed topologies on the reader eliminated 1,527 extra backend reads (~1.09 GB) per pass
relative to decoding from storage on every query,
and no case regressed by more than 2.1 MB of backend bytes.

## Writing and publishing (Milestone 4)

- **Built alongside the block:**
  vParquet5's `streamingBlock` writes `attribute.index` next to `data.parquet`
  during ingester flush and compaction.
  Compaction indexes raw Parquet rows directly (`AddRaw`)
  without decoding full `Trace` structs.
- **Bounded memory and S3-safe buffering:**
  each scope's run builder flushes once its buffer reaches the configured budget.
  Backend writes stay buffered until at least 5 MiB (or `Complete`),
  so S3 multipart uploads never receive undersized parts.
- **Fail-open guardrails:**
  if the unique key count or index size exceeds configured limits,
  or any I/O error occurs,
  the writer logs a warning, stops building the index,
  deletes any partial `attribute.index` object,
  and lets `data.parquet` complete unaffected.
- **Discovered through `BlockMeta`:**
  the index descriptor is carried in `BlockMeta`
  (and propagated through block job requests)
  behind an opt-in configuration flag.
  The poller does not reread `meta.json` for known blocks,
  so new blocks pick up an index when written
  and older blocks without one age out naturally.

## Safety and fallback

- **The index only decides what to read:**
  every result is computed with vParquet5's existing predicates.
  Absence is proven only from complete, validated directory metadata.
- **Identity is checked on open:**
  the directory records the tenant, block ID, Parquet size, footer size, footer hash,
  dedicated-column hash, and writer version.
  Any mismatch falls back to `data.parquet`.
- **Any problem falls back to Parquet:**
  a missing, corrupt, oversized, skipped, or unknown-version index
  is never treated as an empty result.

## Delivery plan

The work is split into four milestones, delivered one PR at a time,
so each PR covers a single user-visible behavior with its own benchmarks and verification.
The index is not wired into live cluster paths until Milestone 4,
so the on-disk format can change freely between milestones
without carrying forward-looking dead code.

1. **Milestone 1 — Metadata index, CLI, and benchmarks:**
   unfiltered `SearchTags` / `SearchTagValues`,
   skipping high-cardinality runs,
   per-value row-group bitsets and dictionary-only dedicated runs,
   offline generation (`tempo-cli gen key-major-attr-index`),
   inspection (`view attribute-index`),
   a side-by-side `data.parquet` / `attribute.index` heatmap (`view heatmap --attribute-index`),
   and `pkg/benchmark` integration.
2. **Milestone 2 — TraceQL pruning from the directory:**
   scope narrowing for unscoped filters,
   dedicated-column pruning,
   and absent-key pruning,
   all using the Milestone 1 directory with no format changes.
3. **Milestone 3 — Search, TraceQL Metrics, and filtered autocomplete:**
   per-row-group topology and posting sections,
   a dictionary-first streaming `parquetquery.Iterator`,
   cost-based and skipped-run Parquet fallback,
   equivalence tests,
   and search and metrics benchmarks.
4. **Milestone 4 — Live write path and opt-in rollout:**
   inline generation in `streamingBlock` (flush and compaction),
   S3-safe buffering,
   fail-open guardrails,
   `BlockMeta` discovery,
   an opt-in configuration flag,
   and write-path CPU and RAM benchmarks.
