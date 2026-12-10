---
title: Query frontend
menuTitle: Query frontend
description: How the query frontend shards and distributes queries.
weight: 500
topicType: concept
versionDate: 2026-11-13
---

# Query frontend

The query frontend is the entry point for all queries in Tempo.
It receives TraceQL queries and trace ID lookups, shards them into parallel jobs,
and distributes those jobs to queriers for execution.

## How it works

The query frontend handles the full lifecycle of a query.
It shards a single query into many smaller jobs, each covering a subset of the data (for example, a subset of blocks or a time range).
The frontend selects the backend blocks for each job from its blocklist, the list of blocks it knows exist in object storage,
and sends their metadata with the job,
so queriers don't need to look up blocks themselves.
Jobs are placed in a per-tenant queue and dispatched to queriers in batches, reducing round-trip overhead.
As queriers return partial results, the frontend merges and deduplicates them into a final response.
If a querier fails to process a job, the frontend retries it on another querier.
For search queries with a result limit, the frontend cancels remaining jobs as soon as enough results are collected.

## Job sharding

The frontend uses `target_bytes_per_job` to estimate how large each job should be.
Smaller values create more, smaller jobs (higher parallelism but more overhead).
Larger values create fewer, bigger jobs (less overhead but lower parallelism).

The total number of jobs for a query depends on the time range,
the volume of data in that range, and the `target_bytes_per_job` setting.

### Concurrent jobs

The `concurrent_jobs` setting controls how many jobs for a single query are dispatched to the queue at once.
If a query produces 5,000 jobs and `concurrent_jobs` is 1,000, only 1,000 jobs are active at a time.
As jobs complete, new ones are dispatched.

This limits the blast radius of a single large query.
In shared clusters, keeping this value lower ensures fair scheduling across tenants.

## Query range limits

`max_duration` gives every tenant the same range, but the same range can hold gigabytes for one tenant and terabytes for another.

`max_scanned_bytes`, under `query_frontend.search` or `query_frontend.metrics`, limits the range by the bytes of the backend blocks it scans.
The allowed range is the longest window ending at the query end whose backend blocks fit in `max_scanned_bytes`.
It's then raised to `min_duration` and capped at `max_duration`.
Longer queries are rejected with a 400 error that reports the allowed range.
A query of `min_duration` or less is always allowed. A query longer than `max_duration` is always rejected with the `max_duration` error, before `max_scanned_bytes` is checked.
Tempo fails to start if `min_duration` is above `max_duration`. A per-tenant overrides reload fails if a tenant sets `min_search_duration` above `max_search_duration`, or `min_metrics_duration` above `max_metrics_duration`, and Tempo keeps the last valid overrides. If the overrides are invalid at startup, Tempo fails to start. If a tenant override and the `query_frontend` value give a `min_duration` above `max_duration`, `max_duration` wins.
Data newer than `query_backend_after` isn't counted.
Metrics queries are counted over the requested range. Step alignment can widen the scanned range by up to 4 steps, so a query with a large step can scan more than `max_scanned_bytes`, the same as with `max_duration`.
`0` (default) disables the limit, and `min_duration` has no effect without `max_scanned_bytes`.

For example, this configuration lets a search span up to 30 days when its blocks fit in 500 GB,
and always allows 7 days:

```yaml
query_frontend:
  search:
    max_duration: 720h
    max_scanned_bytes: 500000000000  # 500 GB
    min_duration: 168h
  metrics:
    max_duration: 168h
    max_scanned_bytes: 100000000000  # 100 GB
    min_duration: 24h
```

Per-tenant overrides replace these values for one tenant.
They are `max_search_scanned_bytes`, `min_search_duration`, `max_metrics_scanned_bytes`, and `min_metrics_duration`,
set under `read` in the per-tenant overrides file.
An override of `0` uses the `query_frontend` value.
Each tenant of a multi-tenant metrics query is checked against its own limits, including its own `max_metrics_duration`, so the query gets the lowest limit of its tenants.

```yaml
overrides:
  "<tenant-id>":
    read:
      max_search_scanned_bytes: 2000000000000  # 2 TB
      min_search_duration: 72h
      max_metrics_scanned_bytes: 200000000000  # 200 GB
      min_metrics_duration: 48h
```

To calibrate, when `max_scanned_bytes` is set, the frontend logs a `msg="scanned bytes limit"` line for each tenant a query checks, including queries that `max_duration` rejects.
A query of `min_duration` or less isn't checked, so it isn't logged.
Each line has `estimated_scanned_bytes`, the estimated bytes the requested range scans, next to `max_scanned_bytes`, so the gap shows how far to raise the limit for that query.
To turn the limit on without rejecting any query allowed today, set `min_duration` to the current `max_duration`.
With that setting, only queries over `max_duration` are logged. The LogQL query below reads those lines.
A tenant with a `max_search_duration` or `max_metrics_duration` override also needs `min_search_duration` or `min_metrics_duration` set to the same value.
Otherwise, ranges between the config `min_duration` and the tenant's `max_duration` are limited by `max_scanned_bytes`.
This LogQL query lists queries of 7 days or less that `max_duration` rejects, but whose estimated bytes fit a `max_scanned_bytes` of 200 GB:

```logql
{namespace="tempo", container="query-frontend"} |= "scanned bytes limit" | logfmt | result="rejected_max_duration" | requested_seconds <= 604800 | estimated_scanned_bytes <= 200000000000
```

## Query budget

{{< admonition type="caution" >}}
The query budget is experimental. Its configuration and behavior may change.
{{< /admonition >}}

The query budget limits how many bytes a tenant's queries can read over time.
It's a token bucket per tenant in each query frontend, measured in estimated bytes read.
It's off by default.

The budget works like this:

- Each job sent to the queriers is charged with its estimated bytes, including retries. Cache hits aren't charged.
- When a job that read backend blocks completes, its charge is corrected to the bytes it actually read. Live-store jobs keep their estimate.
- Jobs that fail before a querier takes them, for example, because the queue is full, are refunded.
- The bucket refills at `rate` bytes per second, up to `burst`.
- A query is admitted while the tenant's bucket isn't in debt. A query that's already running isn't stopped.
- Debt is capped at `burst`, so a single large query blocks its tenant for at most `burst / rate` seconds.

A rejected query gets an HTTP 429 response with a `Retry-After` header, between 1 second and 1 hour.
gRPC clients get a `ResourceExhausted` status with a `RetryInfo` detail.
A multi-tenant query is rejected if any of its tenants is in debt.

Each query frontend has its own bucket, so the total budget of a tenant grows with the number of query frontends.

Configure the budget per tenant under `read.query_budget` in the overrides.
`mode` is `""` (disabled), `dry_run`, or `enabled`.
`burst` must be at least `rate`, otherwise the overrides fail validation.
With a `rate` of `0`, the bytes are still counted in the metrics, but no query is rejected.

```yaml
overrides:
  "<TENANT_ID>":
    read:
      query_budget:
        mode: dry_run
        rate: 50000000     # 50 MB per second
        burst: 3000000000  # 3 GB
```

To calibrate, start with `mode: dry_run`.
In dry run, Tempo tracks the budget and counts the queries it would reject in `tempo_query_frontend_query_budget_rejected_queries_total` with `mode="dry_run"`, but rejects none.
The query frontend also logs `query_budget=dry_run_rejected` for those queries, or `query_budget=rejected` for queries it rejects.
Use `tempo_query_frontend_query_budget_balance` to check how close tenants get to debt, then switch to `mode: enabled`.

Refer to the [configuration reference](https://grafana.com/docs/tempo/<TEMPO_VERSION>/configuration/#overrides) for all options.

## Querier connections

Queriers connect to the query frontend over streaming gRPC.
Each connection processes one batch at a time synchronously.
The number of concurrent connections from a querier determines how many batches it can process in parallel.

This is controlled by either `querier.max_concurrent_queries` (maximum total concurrent jobs per querier) or `querier.frontend_worker.parallelism` (number of connections per query frontend).

## Key configuration

```yaml
query_frontend:
  max_outstanding_per_tenant: 2000  # Max jobs in queue per tenant
  max_batch_size: 7                 # Jobs per batch sent to querier
  max_retries: 2                    # Retry count for failed jobs
  search:
    concurrent_jobs: 2000           # Max concurrent jobs per query
    target_bytes_per_job: 104857600 # ~100MB per job
```

Refer to [Tune search performance](https://grafana.com/docs/tempo/<TEMPO_VERSION>/operations/backend_search/) for detailed tuning guidance.

## Key metrics

| Metric | Description |
|---|---|
| `tempo_query_frontend_queries_total` | Total queries received |
| `tempo_query_frontend_queue_length` | Current queue depth per tenant |
| `tempo_query_frontend_executing_jobs` | Jobs currently executing on queriers, per tenant and operation |
| `tempo_query_frontend_job_inspected_bytes` | Histogram of the bytes inspected by each querier job that responded with metrics, per operation, excluding cached job responses |
| `tempo_query_frontend_job_actual_to_estimated_bytes_ratio` | Histogram of the bytes a job inspected divided by the bytes it was estimated to read, per operation and `kind`, for jobs with an estimate greater than zero |
| `tempo_query_frontend_job_cost_factor` | Share of the bytes of the block range a job covers that it is estimated to read, per operation. Not reported for trace by ID |
| `tempo_query_frontend_job_cost_bytes_per_block` | Bytes a trace by ID job is estimated to read per block it looks into, always with `op="traces"` |
| `tempo_query_frontend_query_budget_rejected_queries_total` | Queries rejected because the query budget of a tenant was in debt, per tenant, operation and `mode`. With `mode="dry_run"` the queries were admitted anyway |
| `tempo_query_frontend_query_budget_charged_total` | Query budget units charged to a tenant, per operation: the estimates of the jobs sent to the queriers and the bytes block jobs read above their estimate |
| `tempo_query_frontend_query_budget_refunded_total` | Query budget units given back to a tenant, per operation: the bytes block jobs read below their estimate and the estimates of jobs that failed before a querier took them |
| `tempo_query_frontend_query_budget_balance` | Query budget units a tenant has left. A negative balance is debt, the queries of the tenant are rejected until it is paid back, or only counted as rejected with `mode="dry_run"` |

## Related resources

Refer to the [query-frontend configuration](https://grafana.com/docs/tempo/<TEMPO_VERSION>/configuration/#query-frontend) for the full list of options.
