---
title: Monitor Tempo
menuTitle: Monitor Tempo
description: Use polling, alerts, and dashboards to monitor Tempo in production.
weight: 200
---

# Monitor Tempo

Tempo is instrumented to expose metrics, logs, and traces.
Furthermore, the Tempo repository has a [mixin](https://github.com/grafana/tempo/tree/main/operations/tempo-mixin) that includes a
set of dashboards, rules, and alerts.
Together, these can be used to monitor Tempo in production.

## Instrumentation

Metrics, logs, and traces from Tempo can be collected to observe its services and functions.

### Metrics

Tempo is instrumented with [Prometheus metrics](https://prometheus.io/) and emits RED metrics for most services and backends.
RED metrics are a standardized format for monitoring microservices, where R stands for requests, E stands for errors, and D stands for duration.

The [Tempo mixin](#dashboards) provides several dashboards using these metrics.

#### Query frontend inspected bytes

Use `tempo_query_frontend_bytes_inspected_total` to monitor how many bytes the query path behind the query frontend inspects.
This counter is emitted per `tenant` and `op` (`traces`, `search`, `metadata`, `metrics`).
Because cached responses from queriers are excluded, it reflects uncached query I/O.
For recent-data queries, use `tempo_live_store_query_inspected_bytes_total` to isolate bytes inspected by live-stores.

For PromQL examples and alerting guidance, refer to [Monitor query I/O and span timestamp distance](/docs/tempo/<TEMPO_VERSION>/operations/monitor/query-io-and-timestamp-distance/).

### Logs

Tempo emits logs in the `key=value` ([logfmt](https://brandur.org/logfmt)) format.

### Traces

You can configure the self-tracing for tempo using OpenTelemetry or Jaeger environment variables.

Refer to [Configure Tempo self-tracing](self-tracing/) for the supported config, environment variables, sampling, propagation, and more details.

## Polling

Tempo maintains knowledge of the state of the backend by polling it on regular intervals.
Several components need this knowledge, including schedulers, workers, queriers, and query-frontends.

Refer to [Use polling to monitor the backend status](polling/) for Tempo.

## Dashboards

The [Tempo mixin](https://github.com/grafana/tempo/tree/main/operations/tempo-mixin) has Grafana dashboards in the `dashboards` folder that you can download and import into your Grafana UI.
These dashboards work well when you run Tempo in a Kubernetes (k8s) environment and metrics scraped have the
`cluster` and `namespace` labels.
Most dashboards use only Prometheus metrics.
The [Slow queries dashboard](#tempo-slow-queries-dashboard) also uses query-frontend logs stored in Loki.

### Tempo Reads dashboard

> This is available as `tempo-reads.json`.

The Reads dashboard gives information on Requests, Errors, and Duration (RED) on the query path of Tempo.
Each query touches the Gateway, Query-Frontend, Queriers, Live-stores, Memcached, and the backend.

Use this dashboard to monitor the performance of each of the mentioned components and to decide the number of
replicas in each deployment.

### Tempo Writes dashboard

> This is available as `tempo-writes.json`.

The Writes dashboard gives information on RED on the write/ingest path of Tempo.
A write query touches the Gateway, Distributors, and Kafka.
The dashboard also shows compaction activity against Memcached and the backend.

Use this dashboard to monitor the performance of each of the mentioned components and to decide the number of
replicas in each deployment.

### Tempo Resources dashboard

> This is available as `tempo-resources.json`.

The Resources dashboard shows **CPU**, **Memory (working set)**, and **Memory (Go heap in use)** panels for each Tempo component.
This dashboard is useful for resource provisioning for the different Tempo components.

Use this dashboard to see if any components are running close to their assigned limits.

### Tempo Operational dashboard

> This is available as `tempo-operational.json`.

The Tempo Operational dashboard deserves special mention because it is probably a stack of dashboard anti-patterns.
It's big and complex, doesn't use `jsonnet`, and displays far too many metrics in one place.
For just getting started, the RED dashboards are great places to learn how to monitor Tempo in an opaque way.

This dashboard is included in the Tempo repository for two reasons:

- The dashboard provides a stack of metrics for other operators to consider monitoring while running Tempo.
- We want the dashboard in our internal infrastructure and we vendor the `tempo-mixin` to do this.

### Tempo Backend Work dashboard

> This is available as `tempo-backendwork.json`.

The Backend Work dashboard monitors blocklist maintenance, compaction jobs, and backend component resources.
It tracks blocklist length and poll duration, active and completed compaction jobs, failure and retry rates, and objects written and combined during compaction.
The **Compactions** row starts with two compactor health tables:
**Backend-scheduler: time since last successful job** shows one row per job type, compaction and retention,
and **Backend-worker: time since last successful job** shows one row per backend-worker.
Each row has a status of **Ok** (less than 2h), **Delayed** (2h or more), **Late** (6h or more), or **Very late** (12h or more).
**Idle** means the last success is 6h old or more, but no blocks are waiting for compaction, so no work is stuck.
Retention rows in the backend-scheduler table don't use **Idle**.
**Unknown** means the row has no status value.
The **Last success** column shows **Never** when no job has succeeded since the component started.
The status then counts from the component's start time, so a component that never succeeds still turns **Late**.
It also includes a **Redaction** row with per-tenant **Traces Redacted / h** and **Dry-run Blast Radius / h** panels for [`tempo-cli redact`](/docs/tempo/<TEMPO_VERSION>/operations/tempo_cli/#redact-traces) jobs.
The dashboard also shows CPU and memory usage for the backend-scheduler and backend-worker components.

Use this dashboard to monitor compaction health, detect stalled or failing jobs, and right-size backend-scheduler and backend-worker resources.

### Tempo Block Builder dashboard

> This is available as `tempo-block-builder.json`.

The Block Builder dashboard monitors the Kafka-based ingest path introduced.
It tracks Kafka fetch rates and read throughput, flushed blocks per second, and per-partition lag in both records and seconds.
Heatmaps show partition section and cycle durations, and resource panels track CPU and memory usage.

Use this dashboard to monitor block-builder throughput, detect partition lag, and ensure the ingest pipeline keeps up with incoming trace data.

### Tempo Rollout Progress dashboard

> This is available as `tempo-rollout-progress.json`.

The Rollout Progress dashboard tracks the health of a Tempo deployment during upgrades and rollouts.
It breaks down write and read requests by status code (2xx, 4xx, 5xx), shows 99th percentile latency, and counts unhealthy Pods.
A version panel shows the number of pods running each version, and a latency comparison panel shows current latency against the previous 24-hour baseline.

Use this dashboard during upgrades to confirm that new versions aren't introducing errors or latency regressions.

### Tempo Tenants dashboard

> This is available as `tempo-tenants.json`.

The Tenants dashboard provides per-tenant visibility into ingestion, reads, storage, and metrics generation.
It shows a limits table alongside distributor bytes and spans per second, live trace counts, query rates for ID lookups and searches, blocklist length, outstanding compactions, and metrics-generator bytes and active series.

Use this dashboard in multitenant deployments to identify tenants with high ingestion rates, query volumes, or storage growth.

### Tempo Service Graph dashboard

> This is available as `tempo-service-graph.json`.

The Service Graph dashboard visualizes service-to-service topology discovered from the `traces_service_graph_connection_info` metric emitted by the metrics-generator's service-graphs connection-info subprocessor.

Use this dashboard to see how services in your system call each other and to spot unexpected or missing connections in the traced topology.

### Tempo Livestore dashboard

> This is available as `tempo-livestore.json`.

The Livestore dashboard monitors the health and performance of the live-store component, which serves recent trace data directly from memory and the write-ahead log (WAL) before it's flushed to the backend.
It's organized into a triage cockpit plus rows for read latency and query impact, ingest lag and throughput, backpressure and readiness, the WAL completion path, live trace and tenant pressure, resource usage, and autoscaling, with most rows broken down by live-store zone.

Use this dashboard to diagnose read latency, ingest lag, and backpressure issues on the live-store path, and to monitor autoscaling behavior for live-store and its supporting Warpstream agents.

### Tempo Slow queries dashboard

> This is available as `tempo-slow-queries.json`.

The Slow queries dashboard helps you find slow queries and understand what made them slow.
It's built from the per-query log lines that the query-frontend writes,
so it requires a Loki data source that collects the query-frontend logs.
The **cluster** and **namespace** variables read the `tempo_build_info` metric from the Prometheus data source, like the other dashboards.
Select a single namespace, because the dashboard doesn't allow all namespaces at once.

A query counts as slow when it takes longer than the **Min duration** variable (default `5s`)
and its throughput is below the **Throughput** variable (default `1 GB/s`).
Trace ID lookups only use **Min duration**.
You can also filter by **Tenant ID** and **Query type**.

The dashboard has the following rows:

- **Across tenants** shows p99 and p50 query latency, inspected spans, inspected bytes, response size, time span, and jobs per query.
- **Top 10 tenants**, collapsed by default, shows the same measurements at p99 for the 10 highest tenants.
- **Slow queries** shows the number of slow queries over time, by query type, above a table of individual queries with their tenant, duration, inspected bytes, throughput, time range, query text, and trace ID.
  The trace ID identifies the query request in the [self-tracing](self-tracing/) data of Tempo.
- **Series-limited queries**, collapsed by default, lists slow TraceQL metrics queries that returned a partial response or that returned at least the configured number of series.

The dashboard selects logs with the `cluster` and `namespace` labels and a `container` label that matches the query-frontend.
You can change these and other settings in the mixin `_config` and regenerate the dashboards:

| Option | Default | Description |
|---|---|---|
| `per_component_loki_label` | `container` | Loki stream label that holds the component name. |
| `tempo_datasource_uid` | `''` | UID of the Tempo data source that holds the traces of Tempo itself. When set, trace IDs in the tables link to the trace in Explore. When empty, the tables have no trace links. |
| `query_frontend_max_response_series` | `10000` | Queries that return at least this many series appear in the **Series-limited queries** table. Set to `0` to list only partial responses. |

Use this dashboard to identify which tenants and queries put the most load on the read path.
If you set `log_query_request_headers` in the [query-frontend configuration](/docs/tempo/<TEMPO_VERSION>/configuration/#query-frontend), the per-query log lines also include those request headers.

## Rules and alerts

The Rules and Alerts are available as [YAML files in the compiled mixin](https://github.com/grafana/tempo/tree/main/operations/tempo-mixin-compiled) on the repository.

To set up alerting, download the provided JSON files and configure them for use on your Prometheus monitoring server.

Check the [runbook](https://github.com/grafana/tempo/blob/main/operations/tempo-mixin/runbook.md) to understand the
various steps that can be taken to fix firing alerts.
