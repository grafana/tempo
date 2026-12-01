---
Author: Mario Rodríguez (@mapno)
Created: November 2026
Last updated: 2026-12-01
---

# vParquet5 Attribute Index

`attribute.index` is an optional, key-major companion to a vParquet5 block's `data.parquet`.
It groups each attribute key's values together,
so tag names, tag values, and attribute conditions read only the keys they need.
Results match the Parquet path,
which stays authoritative and serves as the fallback whenever the index is missing, invalid, or less efficient than Parquet.

## Architecture

Each indexed block keeps `meta.json` and `data.parquet` and adds `attribute.index`.
Runs (and, once search iterators land, per-row-group topology) are appended as row groups complete;
the directory and trailer come last.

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

Read path order:

1. Fetch the trailer and directory in a single trailing range read (cached per block).
2. Binary-search the sorted key table for the requested attribute name.
3. Read only the matching key's runs (or stop immediately when the directory answers the query).
4. Slice those runs to the job's row-group range.

Intrinsics, trace payloads, and fallback column scans stay on `data.parquet`.

## What is indexed

- **All five scopes:**
  resource, instrumentation scope, span, event, and link attributes.
- **What `data.parquet` stores, not the input trace:**
  values held by a dedicated column or `ServiceName` (including empty string `""`, since `ServiceName` is a required Parquet column) are indexed under their logical key;
  everything else is indexed as stored.
  No value is stored twice, and intrinsics are not indexed.
- **One entry per value:**
  a scalar produces one entry and an array produces one per element;
  empty arrays and unsupported values produce a presence-only entry.
- **No comparison logic of its own:**
  predicates, rendering, and deduplication stay in vParquet5 and Tempo.
- **High-cardinality (GUID) protection:**
  attributes whose values are nearly unique (such as request IDs, session tokens, or UUIDs) do not benefit from dictionary compression and would bloat index storage and writer memory.
  When a run exceeds the distinctness threshold, the writer drops its value payload and marks the run as `Skipped` (`0` payload bytes).
  The directory still records the key, scope, value type, and row-group coverage,
  so key-existence checks, `SearchTags`, scope narrowing, and dedicated-column checks remain exact,
  while value queries on that key fall back cleanly to `data.parquet`.

## Layout: row groups, flushes, runs

- **Segment = row group.**
  Block jobs address row groups, and row numbers count from the job's first row group,
  so the index follows the same boundaries.
- **Flush = the I/O unit.**
  One scope's entries over one or more whole row groups, buffered to a byte budget.
  A key costs roughly one range read per flush, so fewer, larger flushes mean fewer object-store requests.
- **Run = one key and value type within a flush,**
  optionally dictionary-encoded (dictionary section followed by value codes) or marked `Skipped` for high-cardinality keys.
  A key's runs within a flush are contiguous, so one read covers all its value types.
- **Directory.**
  A sorted key dictionary with per-key generic and column type masks per scope,
  plus flush and run records.
  A missing key or a clear mask bit proves absence without reading any run.

## Row numbers and postings (Milestone 3)

When the index is extended to serve TraceQL search, metrics, and filtered autocomplete iterators,
the engine needs exact `parquetquery.RowNumber` coordinates (one index per nesting level, local to its parent).
To keep the metadata-only format lean until search iterators land,
posting and topology sections are gated behind a format feature bit and introduced in Milestone 3:

- Owners are numbered block-wide in stored order per scope.
- Compact per-row-group topology offset arrays map each parent ordinal to its first child ordinal,
  so any owner ordinal resolves to its exact `RowNumber` without decoding `data.parquet`.
- Each non-skipped run appends independently compressed posting sections (owner deltas, attribute indices, and element indices),
  read only after dictionary filtering confirms at least one matching value in the run.
- Because ordinals and row numbers share stored order,
  ascending entries yield ascending `RowNumber`s without sorting.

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

## Queries

The index is a drop-in source of identical results, never a separate query engine.
A job selects row groups; time filters and trace assembly stay in Parquet iterators.

- **Unfiltered tag names (`SearchTags`):**
  answered from the directory alone when the job covers whole flushes,
  or by checking per-run row-group coverage when sharded.
- **Unfiltered tag values (`SearchTagValues`):**
  streamed from run dictionaries (or sliced run values when sharded) through the existing callback,
  so Tempo still renders, deduplicates, and applies limits.
  A skipped high-cardinality run falls back to `data.parquet`.
- **Directory-only TraceQL pruning (no run reads):**
  - *Absent-key pruning:*
    a key absent from the directory (or absent in the requested scope) prunes immediately with zero Parquet reads.
  - *Unscoped positive scope narrowing:*
    unscoped filters (`.k = v`, `.k != nil`) inspect the directory masks and narrow directly to the single scope where `k` exists, avoiding ambiguous cross-scope joins.
  - *Clean dedicated-column pruning:*
    for dedicated columns (`span.http.method != nil`, `select(...)`, `by (...)`),
    if the directory proves zero spilled generic entries exist for that key in that scope,
    the engine skips scanning Parquet's generic attribute columns entirely.
- **Selective generic attribute iterators (Search, TraceQL Metrics, and filtered autocomplete):**
  an index-backed `parquetquery.Iterator` replaces the Parquet attribute iterator with the same predicates, join modes, and `RowNumber`s.
  Everything above it runs unchanged, and one query tree can mix index and Parquet iterators.
  Each iterator reads only the run dictionary first and skips postings when no dictionary entry matches.
- **Cost-based choice:**
  per iterator, the planner selects the index only when the matching runs (plus topology) are smaller than the corresponding Parquet column chunks across overlapping row groups,
  and immediately falls back to Parquet if any overlapping run is marked `Skipped`.

`OpNotExists`, intrinsics, the second pass, and `keyNameIterator` stay on Parquet.

## Writing and publishing (Milestone 4)

- **Built inline with the block:**
  vParquet5's `streamingBlock` writes `attribute.index` alongside `data.parquet` during ingester flush and compaction.
  Compaction indexes directly from raw Parquet rows (`AddRaw`) without decoding full `Trace` structs.
- **Bounded memory and S3-safe buffering:**
  per-scope incremental run builders flush once buffered bytes hit the configured budget,
  while backend writes stay buffered until at least 5 MiB (or `Complete`) so S3 multipart uploads never receive undersized parts.
- **Fail-open guardrails:**
  if unique key count or index size exceeds configured limits, or if any I/O error occurs,
  the writer logs a warning, aborts index generation, deletes any partial `attribute.index` object, and lets `data.parquet` complete unaffected.
- **Discovered through `BlockMeta`:**
  a dedicated per-block `attribute_index_size` field on `BlockMeta` (and `TenantIndexV2`'s `BlockEntry`, right next to `footer_size`) carries the index size and propagates through block job requests behind an opt-in configuration flag.
  Storing it as a per-block field rather than in `BlockMeta.Options` preserves `TenantIndexV2` schema deduplication and avoids splitting compaction groups between indexed and unindexed blocks.
  Because the poller does not reread `meta.json` for known blocks, blocks pick up an index when written and older blocks age out naturally.

## Safety and fallback

- **Pruning only selects runs:**
  every result is computed with vParquet5's existing predicates;
  absence is proven only from complete, validated directory metadata.
- **Identity is checked on open:**
  the directory records tenant, block ID, Parquet size, footer size, and dedicated-column hash;
  any mismatch falls back to `data.parquet`.
- **Any error or unknown version falls back to Parquet:**
  a missing, corrupt, oversized, or skipped index is never treated as an empty result.

## Delivery plan

To keep each PR focused on a single user-observable behavior with its own benchmarks and verification,
implementation is split into four milestones delivered one PR at a time.
Because the index is not wired into live cluster paths until Milestone 4,
the on-disk format version may evolve cleanly between milestones without carrying forward-looking dead code.

1. **Milestone 1 — Safe metadata index + CLI & benchmarks:**
   unfiltered `SearchTags` / `SearchTagValues`, high-cardinality (GUID) run skipping, offline generation (`tempo-cli gen-key-major-attrindex`), inspection (`view-attribute-index`), side-by-side `data.parquet` / `attribute.index` heatmap (`view-heatmap --attribute-index`), and `pkg/benchmark` integration.
2. **Milestone 2 — Directory-only TraceQL query pruning:**
   unscoped positive scope narrowing, clean dedicated-column pruning (skipping generic attribute scans when no spilled entries exist), and absent-key zero-read pruning — all using only the Milestone 1 directory with no format changes.
3. **Milestone 3 — Selective generic attribute lookups (Search, TraceQL Metrics & filtered autocomplete):**
   adds per-row-group topology and posting sections, dictionary-first streaming `parquetquery.Iterator`, cost-based and skipped-run Parquet fallback, equivalence tests, and search/metrics benchmarks.
4. **Milestone 4 — Live write path & opt-in cluster rollout:**
   inline streaming generation in `streamingBlock` (flush and compaction), S3-safe buffering, fail-open guardrails, `BlockMeta` discovery, opt-in configuration flag, and write-path CPU/RAM benchmarks.
