# vCG1 Per-Block Query Planner & Optimizer (`tempodb/encoding/vcg1/qplan`)

> **Scope note:** This plan tree is built specifically for **TempoDB's per-block storage interfaces** (`BackendBlock.Fetch`, `BackendBlock.FetchSpans`, `BackendBlock.FetchTagNames`, `BackendBlock.FetchTagValues`) — not the full TraceQL query engine plan. Tempo's `pkg/traceql` engine still owns structural operators (`>>`, `>`, `~`), metrics aggregations (`rate()`, `avg()`, etc.), and result merging, and interacts with this per-block layer via the `req.SecondPass` callback in `iterators.go`.

---

## 1. Architecture Overview: The 4-Step Pipeline

Every per-block query runs through the same 4 stages with no ad-hoc side paths:

```text
  TempoDB Storage Request (Fetch / FetchSpans / FetchTagNames / FetchTagValues)
          │
          ▼  1. Build (traceql_builder.go / tags_autocomplete.go)
     LogicalNode tree           (footer-agnostic; table-scoped predicates + Project)
          │
          ▼  2. Optimize Logical (rules.go — LogicalRule passes)
   Optimized LogicalNode tree   (NotExists lowered, adjacent Projects merged, ScopeLifts inserted & merged,
          │                      Carry shortcuts enabled)
          ▼  3. Bind & Optimize Physical (physical.go + physical_rules.go — PhysicalRule passes)
     PhysicalNode tree          (bound to cached *cgfile.Request; missing keys & zone maps pruned;
          │                      coalesced parallel reads wrapped in explicit PhysicalFetch nodes)
          ▼  ExecuteBatch
   Generic Columnar *Batch      (Batch{Table, Rows []uint32, Columns []Column} — zero tracing-domain fields)
          │
          ▼  4. Outer-Layer Serialization (serialize.go / tags_autocomplete.go)
  *traceql.Spanset / traceql.Span / tag names & values
```

### Key Design Invariants

- **Entity-table naming**: Every logical and physical node references CG tracing entity tables (`traces`, `resources`, `scopes`, `spans`, `events`, `links`) and schema-derived names (`spans.duration`, `resources.service_name`, `events.attempt`).
- **Two-pass vs. single-pass execution**:
  - When **`req.SecondPass == nil`** (e.g., unfiltered metrics `{} | rate() by (resource.plan)`), `MergeAdjacentProjects` collapses Pass 1 and Pass 2 into a single `ProjectNode` executed together in one coalesced read.
  - When **`req.SecondPass != nil`** (e.g., TraceQL search `{ span.x = "b" } | select(name)`), `iterators.go` runs Pass 1 (`ExecuteBatch` → serialize → `req.SecondPass`), then executes a separate Pass 2 `ProjectNode` over `RowListNode(survivingRows)` in progressive batches (`32 → 128 → 512` traces) so rejected traces and traces past `limit` incur zero Pass 2 I/O and `ExecuteBatch` stays decoupled from `*traceql.Spanset`.
- **Generic columnar `Batch` + opaque `OutTag`**: `ProjectNode` declares `Items []ProjectItem{Kind, Table, Col, Key, OutTag}`. Execution fills `Batch.Columns[k]` aligned 1:1 with `Batch.Rows` and copies `OutTag` verbatim. The outer serializer dispatches on `OutTag` with zero I/O and zero filtering.
- **Explicit I/O and algorithms**: Every data scan (`PhysicalColumnScan`, `PhysicalKeyMajorScan`, `PhysicalTraceTimeScan`, `PhysicalDerivedParentScan`), join (`OffsetLiftJoin`, `CarryJoin->spans`), set combinator (`MergeIntersect`, `MergeUnion`, `MergeDiff`), and coalesced parallel object-storage fetch (`PhysicalFetch`) is visible in `ExplainPhysical(plan)`.

---

## 2. Query Examples: Initial Logical → Optimized Logical → Physical Plan

### 2.1 TraceQL Search (`Fetch` → `*traceql.Spanset` stream)

#### Example A — Multi-table filter + `select(...)` (`req.SecondPass != nil`)
```traceql
{ resource.service.name = "a" && span.x = "b" } | select(name, resource.service.env)
```

*1. Pass 1 Initial Logical Plan* (pure predicates on each attribute's entity table):
```text
Project(traces.row, resources.service_name, spans.x)
  Combine(AND)
    ColumnFilter(resources.service_name, = [`a`])
    KeyMajorFilter(spans.x, = [`b`])
```

*2. Pass 1 Optimized Logical Plan* (`InsertScopeLifts` + `OrderBySelectivity`):
```text
Project(traces.row, resources.service_name, spans.x)
  Combine(AND)
    KeyMajorFilter(spans.x, = [`b`])
    ScopeLift(resources -> spans)
      ColumnFilter(resources.service_name, = [`a`])
```

*3. Pass 1 Physical Plan* (`Bind` → `PruneMissingKeys` → `PruneByZoneMaps` → `SimplifyPhysicalEmpty` → `CoalesceIO`):
```text
PhysicalProject([traces.row, resources.service_name, spans.x(1 runs)])
  PhysicalFetch(cols=[resources.service_name(1p), resources.first_span(1p)], keyMajorRuns=[spans.x(1r)])
    PhysicalCombine(AND, algorithm=MergeIntersect)
      PhysicalKeyMajorScan(spans.x, runs=1, algorithm=KeyMajorScan, = [`b`])
      PhysicalScopeLift(resources -> spans, algorithm=OffsetLiftJoin, offsets=[resources.first_span])
        PhysicalColumnScan(resources.service_name, pages=1, = [`a`])
```
*(If `"x"` is absent from `Footer.Keys`, `PruneMissingKeys` + `SimplifyPhysicalEmpty` collapses the entire physical tree to `PhysicalEmpty` with 0 data I/O.)*

*4. Pass 2 Physical Plan* (executed in `iterators.go` only for span rows that survive `req.SecondPass`, batched 32 → 128 → 512 traces):
```text
PhysicalProject([spans.name, resources.service.env(1 runs)])
  PhysicalRowList(rows=<surviving>)
```

---

#### Example B — Absent-attribute (`= nil` / `OpNotExists`)
```traceql
{ resource.service.name = "a" && resource.missing = nil }
```

*1. Initial Logical Plan*:
```text
Project(traces.row, resources.service_name, resources.missing)
  Combine(AND)
    ColumnFilter(resources.service_name, = [`a`])
    KeyMajorFilter(resources.missing, NOT EXISTS)
```

*2. Optimized Logical Plan* (`RewriteNotExists` → `InsertScopeLifts` → `PullUpScopeLift`):
```text
Project(traces.row, resources.service_name, resources.missing)
  ScopeLift(resources -> spans)
    Combine(AND)
      ColumnFilter(resources.service_name, = [`a`])
      Combine(DIFF)
        ScanAll(resources)
        KeyMajorFilter(resources.missing, EXISTS)
```

*3. Physical Plan* (`PruneMissingKeys` → `SimplifyPhysicalEmpty` collapses `DIFF(ScanAll, Empty)` → `ScanAll`, then `AND(ColumnScan, ScanAll)` → `ColumnScan`!):
```text
PhysicalProject([traces.row, resources.service_name, resources.missing(0 runs)])
  PhysicalFetch(cols=[resources.service_name(1p), resources.first_span(1p)], keyMajorRuns=[])
    PhysicalScopeLift(resources -> spans, algorithm=OffsetLiftJoin, offsets=[resources.first_span])
      PhysicalColumnScan(resources.service_name, pages=1, = [`a`])
```

---

#### Example C — Carry-join across `resources`, `events`, and `spans`
```traceql
{ resource.service.env = "prod" && event.attempt = 1 && duration > 100ms }
```

*1. Initial Logical Plan*:
```text
Project(resources.service.env, events.attempt, spans.duration)
  Combine(AND)
    KeyMajorFilter(resources.service.env, = [`prod`])
    KeyMajorFilter(events.attempt, = [1])
    ColumnFilter(spans.duration, > [100ms])
```

*2. Optimized Logical Plan* (`InsertScopeLifts` → `EnableCarryShortcut` eliminates both `ScopeLift`s!):
```text
Project(resources.service.env, events.attempt, spans.duration)
  Combine(AND)
    KeyMajorFilter(resources.service.env, = [`prod`], carry->spans)
    KeyMajorFilter(events.attempt, = [1], carry->spans)
    ColumnFilter(spans.duration, > [100ms])
```

*3. Physical Plan* (zero reads on `resources`/`scopes`/`events` structured tables):
```text
PhysicalProject([resources.service.env(1 runs), events.attempt(1 runs), spans.duration])
  PhysicalFetch(cols=[spans.duration(1p)], keyMajorRuns=[resources.service.env(1r), events.attempt(1r)])
    PhysicalCombine(AND, algorithm=MergeIntersect)
      PhysicalKeyMajorScan(resources.service.env, runs=1, algorithm=CarryJoin->spans, = [`prod`])
      PhysicalKeyMajorScan(events.attempt, runs=1, algorithm=CarryJoin->spans, = [1])
      PhysicalColumnScan(spans.duration, pages=1, > [100ms])
```

---

### 2.2 TraceQL Metrics (`FetchSpans` → reused `traceql.Span` stream)

#### Example A — Grouped rate (`{} | rate() by (resource.plan)`)
`CompileMetricsQueryRange` requests `spans.start_rounded_60` in Pass 1 and `resource.plan` in Pass 2 with `req.SecondPass == nil`.

*1. Initial Logical Plan*:
```text
Project(resources.plan)
  Project(spans.start_rounded_60)
    ScanAll(spans)
```

*2. Optimized Logical Plan* (`MergeAdjacentProjects` collapses both projects into one!):
```text
Project(spans.start_rounded_60, resources.plan)
  ScanAll(spans)
```

*3. Physical Plan*:
```text
PhysicalProject([spans.start_rounded_60, resources.plan(1 runs)])
  PhysicalScanAll([0, N))
```

#### Example B — Filtered & grouped rate (`{ span.code = 203 } | rate() by (name)`)
*Optimized Logical Plan*:
```text
Project(spans.start_rounded_60, spans.code, spans.name)
  KeyMajorFilter(spans.code, = [203])
```

*Physical Plan*:
```text
PhysicalProject([spans.start_rounded_60, spans.code(1 runs), spans.name])
  PhysicalFetch(cols=[], keyMajorRuns=[spans.code(1r)])
    PhysicalKeyMajorScan(spans.code, runs=1, algorithm=KeyMajorScan, = [203])
```
*(If `span.code = 999999` falls outside the footer min/max zone map, `PruneByZoneMaps` collapses this to `PhysicalEmpty`.)*

---

### 2.3 Metadata / Unfiltered Tag Search (`SearchTags`, `SearchTagValuesV2`)

Unfiltered metadata queries read directly from `cgfile` metadata without scanning rows:
- **`SearchTags(scope)`**: returns the key dictionaries stored in `Footer.Keys` (+ `service.name` if `resources` is non-empty) — **0 data I/O**.
- **`SearchTagValuesV2(tag)`**: reads only the target key's key-major run dictionaries (via `cgtrace.RunDistinct`) or the target intrinsic's column dictionaries (via `cgtrace.VisitColumn`).

---

### 2.4 Filtered Tag Autocomplete (`FetchTagNames`, `FetchTagValues`)

`ConditionGroups` (OR of AND-groups) lower to a `Combine(OR, [Combine(AND, ...), ...])` of table-scoped predicates wrapped in `ProjectNode{Table: targetTable}` where `targetTable` is the entity table owning the requested tag.

#### Example — `FetchTagValues(resource.cluster)` where `{ span.http.method = "GET" }`
*1. Initial Logical Plan*:
```text
Project(Table=resources, resources.cluster)
  KeyMajorFilter(spans.http.method, = [`GET`])
```

*2. Optimized Logical Plan* (`InsertScopeLifts` inserts an upward lift `spans -> resources`):
```text
Project(Table=resources, resources.cluster)
  ScopeLift(spans -> resources)
    KeyMajorFilter(spans.http.method, = [`GET`])
```

*3. Physical Plan*:
```text
PhysicalProject([resources.cluster(1 runs)])
  PhysicalFetch(cols=[resources.first_span(1p)], keyMajorRuns=[spans.http.method(1r)])
    PhysicalScopeLift(spans -> resources, algorithm=OffsetLiftJoin, offsets=[resources.first_span])
      PhysicalKeyMajorScan(spans.http.method, runs=1, algorithm=KeyMajorScan, = [`GET`])
```

For **`FetchTagNames`**, each requested entity table `T` (`resources`, `scopes`, `spans`, `events`, `links`) executes `Project(Table=T, Child=filter)` to obtain surviving owner rows in `T`, then reads only the row-major `attrs` pages whose owner-row zone maps overlap those surviving rows.

---

## 3. Supported Plan Nodes

### Logical Nodes (`qplan/logical.go`)

| Node | Purpose |
|---|---|
| **`EmptyNode`** | Empty row set (0 matching rows). |
| **`ScanAllNode`** | Yields every row of a tracing entity table (`traces`, `resources`, `scopes`, `spans`, `events`, `links`) in the active row range. |
| **`RowListNode`** | Yields a pre-computed sorted selection vector of row IDs (used for Pass 2 projection over surviving rows). |
| **`ColumnFilterNode`** | Filters a structured column `(Table, Col)` with a `Predicate` (or `KeepNull: true` for `IS NULL`). |
| **`KeyMajorFilterNode`** | Filters a key-major attribute `(Table, Key)` by `Predicate`, existence, or `NotExists: true`. When `UseCarry: true`, emits carried span row IDs directly. |
| **`TraceTimeFilterNode`** | Filters `traces` rows whose `[start, start+duration]` overlaps `[StartNanos, EndNanos]`. |
| **`DerivedParentIDFilterNode`** | Filters `spans` rows by their effective 8-byte parent span ID (`spans.parent_span_id`, derived from `nestedSetParent` where null). |
| **`CombineNode`** | Combines sorted child row-ID sets via `OpAnd` (intersection), `OpOr` (union), or `OpDifference` (`Kids[0] \ Kids[1]`). |
| **`ScopeLiftNode`** | Maps row IDs between any two tables in the tracing hierarchy (`traces ↔ resources ↔ scopes ↔ spans ↔ events/links`). |
| **`ProjectNode`** | Materializes a list of `ProjectItem` outputs (structured columns, ancestor rows, child list columns, key-major attributes, row-major attributes, derived parent IDs, service stats) for the surviving rows of its child. |

### Physical Nodes (`qplan/physical.go`)

| Node | Purpose |
|---|---|
| **`PhysicalEmpty`** | Yields 0 rows with 0 I/O. |
| **`PhysicalScanAll`** | Emits all row IDs in `[Lo, Hi)` with 0 I/O. |
| **`PhysicalRowList`** | Emits a caller-provided sorted row list with 0 filter I/O. |
| **`PhysicalColumnScan`** | Scans only zone-surviving pages of `(Table, Col)` and evaluates `Pred` / `KeepNull`. |
| **`PhysicalKeyMajorScan`** | Scans only zone-surviving key-major runs for `(Table, Key)` using `KeyMajorScan` (owner rows) or `CarryJoin->spans` (carried span rows). |
| **`PhysicalTraceTimeScan`** | Scans zone-surviving pages of `traces.start` (and `traces.duration` when `StartNanos > 0`) for trace time overlap. |
| **`PhysicalDerivedParentScan`** | Evaluates parent span ID predicates over `spans.parent_span_id` with on-demand nested-set derivation where null. |
| **`PhysicalScopeLift`** | Lifts row IDs along the hierarchy via `OffsetLiftJoin` using parent-offset columns (`first_resource`, `first_scope`, `first_span`, `first_event`, `first_link`). |
| **`PhysicalCombine`** | Combines child row-ID slices in memory via `MergeIntersect`, `MergeUnion`, or `MergeDiff`. |
| **`PhysicalFetch`** | Coalesces and deduplicates all column pages and key-major runs collected from its filter subtree into one parallel `req.Load` read. |
| **`PhysicalProject`** | Runs its child to get surviving row IDs, loads only overlapping pages/runs for `Items` (skipping anything already cached on `req`), and materializes the columnar `Batch{Table, Rows, Columns}`. |

---

## 4. Logical Optimization Rules (`qplan/rules.go`)

`Optimize(root)` applies `DefaultLogicalRules` bottom-up in order. All logical rules are **footer-agnostic**.

| # | Rule | Transformation |
|---|---|---|
| 1 | **`RewriteNotExists`** | `KeyMajorFilter(T.k, NOT EXISTS)` → `Combine(DIFF, ScanAll(T), KeyMajorFilter(T.k, EXISTS))` |
| 2 | **`FlattenCombine`** | `AND(AND(a, b), c)` → `AND(a, b, c)`; `OR(OR(a, b), c)` → `OR(a, b, c)` |
| 3 | **`SimplifyEmpty`** | Propagates `EmptyNode` bottom-up (`AND(..., Empty)` → `Empty`, `OR(Empty, X)` → `X`, `DIFF(X, Empty)` → `X`, `ScopeLift(Empty)` → `Empty`, `Project(Empty)` → `Empty`) and unwraps 1-child `Combine` |
| 4 | **`MergeAdjacentProjects`** | `Project(P2, Project(P1, X))` → `Project(P1 ∪ P2, X)` when both target the same table (used when `req.SecondPass == nil`) |
| 5 | **`InsertScopeLifts`** | Inspects `nodeTable(child)` against enclosing `ProjectNode.Table`; automatically inserts `ScopeLiftNode{FromTable, ToTable}` wherever tables differ (recursing into mixed-table `CombineNode`s) |
| 6 | **`PullUpScopeLift`** | Merges sibling `ScopeLift(From -> To, A)` and `ScopeLift(From -> To, B)` under `AND` into `ScopeLift(From -> To, AND(A, B))` (leaving carry-eligible single `KeyMajorFilter` leaves unmerged) |
| 7 | **`DeduplicateScans`** | Drops identical sibling branches under the same `AND` / `OR` |
| 8 | **`EnableCarryShortcut`** | Replaces `ScopeLift(resources\|scopes\|events\|links -> spans, KeyMajorFilter)` with `KeyMajorFilter{UseCarry: true}` (resolving spans directly from `RunData.Carry`) |
| 9 | **`OrderBySelectivity`** | Sorts `AND` children most-selective first (`Empty` < `KeyMajorFilter` < `ColumnFilter` < `ScopeLift` < `Combine` < `ScanAll`) for early `MergeIntersect` short-circuiting |

---

## 5. Physical Binding & Optimization Rules (`qplan/physical.go`, `qplan/physical_rules.go`)

`Bind(logical, req, rowRanges)` performs a 1:1 lowering using `*cgfile.Request`'s cached directory lookups (`req.Column`, `req.Km` — decoding each group/key-major directory at most once per request), then applies `DefaultPhysicalRules`:

| # | Rule | Transformation |
|---|---|---|
| 1 | **`PruneMissingKeys`** | `PhysicalKeyMajorScan{KeyFound: false}` (or 0 overlapping runs) → `PhysicalEmpty` |
| 2 | **`PruneByZoneMaps`** | Eliminates all-null pages and pages/runs whose footer min/max zone maps cannot match `Pred` (`PhysicalColumnScan`, `PhysicalTraceTimeScan`, `PhysicalKeyMajorScan`); 0 survivors → `PhysicalEmpty` |
| 3 | **`SimplifyPhysicalEmpty`** | Propagates `PhysicalEmpty` and eliminates `PhysicalScanAll` identities under `AND` (`AND(X, ScanAll)` → `X`, `DIFF(X, Empty)` → `X`) |
| 4 | **`CoalesceIO`** | Wraps any filter subtree beneath a `PhysicalProject` in one `PhysicalFetch` node whose `Pages` and `Runs` are deduplicated (`dedupePageSels`, `dedupeRunRefs`) for a single parallel object-storage range read |

---

## 6. Page-Streaming Execution & Bounded Memory

- **No stored anchors or `shards.json`**: `vCG1` scans columns and key-major runs page by page using `cgfile`'s `DropPagesBefore` and `DropRun` eviction hooks to keep decoded page memory bounded.
- **On-demand trace-boundary slicing (`window.go`)**: Because `Fetch` groups spans into `*traceql.Spanset` per trace, `windowIter` advances across the block in bounded row slices (`windowSpans` / `maxWindowBytes`), consulting `traces.first_span` on demand only to avoid cutting a trace across two `*traceql.Spanset` emissions, and drops decoded pages and completed key-major flushes after each slice.
- **Outer-layer serialization (`serialize.go`, `iterators.go`)**:
  - `Fetch` (`traceIter`) materializes `*span`s grouped by `traces.row` into `*traceql.Spanset`s and batches surviving span rows after `req.SecondPass` into a `RowListNode` Pass 2 `ProjectNode`.
  - `FetchSpans` (`spanIter`) streams `Batch.Columns` through a single reused `span` struct via `spanBatchReader` (flat CSR attribute index + O(1) contiguous `rowLookup`, zero per-span heap allocations).
  - `FetchTagValues` reads `Batch.Columns[0]` directly and emits `traceql.Static` values.
