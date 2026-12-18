---
title: TraceQL metrics
menuTitle: TraceQL metrics
description: Learn about TraceQL metrics and queries
weight: 200
keywords:
  - metrics query
  - TraceQL metrics
aliases:
  - ../traceql/metrics-queries/ # /docs/tempo/next/traceql/metrics-queries/
refs:
  solve-problems-mq:
    - pattern: /docs/tempo/
      destination: https://grafana.com/docs/tempo/<TEMPO_VERSION>/solutions-with-traces/solve-problems-metrics-queries/
    - pattern: /docs/enterprise-traces/
      destination: https://grafana.com/docs/enterprise-traces/<ENTERPRISE_TRACES_VERSION>/traceql/metrics-queries/solve-problems-metrics-queries/
  mq-functions:
    - pattern: /docs/tempo/
      destination: https://grafana.com/docs/tempo/<TEMPO_VERSION>/metrics-from-traces/metrics-queries/functions/
    - pattern: /docs/enterprise-traces/
      destination: https://grafana.com/docs/enterprise-traces/<ENTERPRISE_TRACES_VERSION>/traceql/metrics-queries/functions/
---

# TraceQL metrics

TraceQL metrics is a feature in Grafana Tempo that creates metrics from traces.

Metric queries extend trace queries by applying a function to trace query results.
This powerful feature allows for ad hoc aggregation of any existing TraceQL query by any dimension available in your
traces, much in the same way that LogQL metric queries create metrics from logs.

Traces are a unique observability signal that contain causal relationships between the components in your system.

TraceQL metrics can help answer questions like this:

- How many database calls across all systems are downstream of your application?
- What services beneath a given endpoint are failing?
- What services beneath an endpoint are slow?

TraceQL metrics can help you answer these questions by parsing your traces in aggregate.

TraceQL metrics are powered by
the [TraceQL metrics API](https://grafana.com/docs/tempo/<TEMPO_VERSION>/api_docs/#traceql-metrics).

![Metrics visualization in Grafana](/media/docs/tempo/metrics-explore-sapmle-v2.7.png)

## Time ranges and span start times

TraceQL metrics queries select individual spans, not whole traces.
For range queries, Tempo aligns the query time range to `step` boundaries before evaluating the query.
The first step begins before `start`, so the first data point can include spans that started shortly before `start`.

Within the aligned range, Tempo uses each span's start time to decide whether the span belongs to the query and which step it counts toward:

- A span is included when it starts within the range.
  The `end` time is inclusive, so a span that starts exactly at `end` is included in the last step.
- Each included span is aggregated into the step that contains its start time.
  A data point at time `T` represents the step that ends at `T` and covers start times in `(T - step, T]`.
- A span that starts before the range isn't counted, even if it was still running during the range.
  A span that starts inside the range but ends outside it is counted.

For queries with structural operators, Tempo applies the start time check to the spans that match the final result of the query.
For example, in `{ A } >> { B } | rate()`, the `{ B }` spans must start within the range, while the `{ A }` spans can start before it.

This behavior differs from a trace query, which selects whole traces whose start and end times overlap the query range and then evaluates the query against those traces.

## RED metrics, TraceQL, and PromQL

RED is an acronym for three types of metrics:

- Rate, the number of requests per second
- Errors, the number of those requests that are failing
- Duration, the amount of time those requests take

For more information about the RED method, refer
to [The RED Method: how to instrument your services](/blog/2018/08/02/the-red-method-how-to-instrument-your-services/).

You can write TraceQL metrics queries to compute rate, errors, and durations over different groups of spans.

For more information on how to use TraceQL metrics to investigate issues, refer
to [Solve problems with metrics queries](ref:solve-problems-mq).

## Enable and use TraceQL metrics

To use TraceQL metrics, you need to enable them on your Tempo database.
Refer to [Configure TraceQL metrics](https://grafana.com/docs/tempo/<TEMPO_VERSION>/operations/traceql-metrics/) for
more information.

From there, you can either query the TraceQL metrics API directly (for example, with `curl`) or using Grafana
(recommended).
To run TraceQL metrics queries in Grafana, you need Grafana Cloud or Grafana 10.4 or later.
No extra configuration is needed.
Use a Tempo data source that points to a Tempo database with TraceQL metrics enabled.

Refer to [Solve problems using metrics queries](ref:solve-problems-mq) for some real-world examples.

### Functions

TraceQL metrics queries currently include the following functions for aggregating over groups of spans: `rate`,
`count_over_time`, `sum_over_time`, `max_over_time`, `min_over_time`, `avg_over_time`, `quantile_over_time`,
`histogram_over_time`, and `compare`.
These functions can be added as an operator at the end of any TraceQL query.

The `topk` and `bottomk` functions and comparison operators (`>`, `>=`, `<`, `<=`, `=`, `!=`) are supported on TraceQL metrics results.

You can also combine metrics queries with arithmetic operators (`+`, `-`, `*`, `/`) to compute derived metrics like error rate ratios. Each sub-query must be wrapped in parentheses:

```traceql
100 * ({status=error} | rate()) / ({} | rate())
```

For detailed information and example queries for each function, refer to [TraceQL metrics functions](ref:mq-functions).

### Exemplars

Exemplars are a powerful feature of TraceQL metrics.
They allow you to see an exact trace that contributed to a given metric value.
This is particularly useful when you want to understand why a given metric is high or low.

Exemplars are available in TraceQL metrics for all range queries.
To get exemplars, you need to configure it in the query-frontend with the parameter
`query_frontend.metrics.max_exemplars`,
or pass a query hint in your query.

Example:

```
{ span:name = "GET /:endpoint" } | quantile_over_time(duration, .99) by (span.http.target) with (exemplars=true)
```

### Faster read path

In vParquet5, TraceQL metrics queries use a span-only fetch layer by default, which significantly improves performance for most metrics queries. 
This optimized read path processes individual spans instead of full traces, reducing latency and memory usage. 
It applies to metrics queries that don't require knowledge of the full trace structure. 
Queries using structural operators like `>>`, `<<`, `~`, `!>>`, `!<<`, or `!~` still use the standard fetch layer.

You can opt out of the faster read path using a query hint or a per-tenant override.

#### Opt out with a query hint

Add the `spanonly_fetch=false` hint to your query to disable the faster read path for that query.
This hint requires [`unsafe_query_hints`](/docs/tempo/<TEMPO_VERSION>/configuration/#overrides) to be enabled for the tenant.

```
{ resource.service.name = "frontend" } | rate() by (status) with (spanonly_fetch=false)
```

#### Opt out with a per-tenant override

Operators can disable the faster read path by default for a tenant using the `metrics_spanonly_fetch` override. 
When set to `false`, all eligible metrics queries for that tenant use the standard fetch layer instead.
This override doesn't require `unsafe_query_hints`.

```yaml
overrides:
  'tenant-id':
    read:
      metrics_spanonly_fetch: false
```

When `unsafe_query_hints` is also enabled for the tenant, the `spanonly_fetch` query hint takes precedence over the per-tenant override. 
You can set `spanonly_fetch=false` to opt out, or `spanonly_fetch=true` to opt back in even when the override disables it for the tenant.

### Extrapolation from ingest-time sampling

{{< docs/experimental product="TraceQL metrics extrapolation" >}}

If your traces are sampled at ingest time by an OpenTelemetry probability sampler,
TraceQL metrics can scale each matched span by the sampling probability recorded in its W3C tracestate,
so results reflect the un-sampled traffic.
Extrapolation requires vParquet4 or later blocks and is off by default.
You can turn it on using a query hint or a per-tenant override.

#### Turn on with a query hint

Add the `extrapolate=true` hint to your query to turn on extrapolation for that query.
This hint doesn't require `unsafe_query_hints`.
For supported functions, refer to [Extrapolation from ingest-time sampling](/docs/tempo/<TEMPO_VERSION>/metrics-from-traces/metrics-queries/functions/#extrapolation-from-ingest-time-sampling-withextrapolatetrue-experimental).

```
{ resource.service.name = "frontend" } | rate() with (extrapolate=true)
```

#### Turn on with a per-tenant override

Operators can turn on extrapolation by default for a tenant using the `metrics_extrapolate` override.
When set to `true`, all metrics queries for that tenant are extrapolated.

```yaml
overrides:
  'tenant-id':
    read:
      metrics_extrapolate: true
```

The `extrapolate` query hint takes precedence over the per-tenant override.
You can set `extrapolate=false` to opt a query out, or `extrapolate=true` to opt in even when the override is off for the tenant.
