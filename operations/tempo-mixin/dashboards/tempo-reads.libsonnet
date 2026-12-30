local dashboard_utils = import 'dashboard-utils.libsonnet';
local g = import 'grafana-builder/grafana.libsonnet';
local filename = 'tempo-reads.json';

dashboard_utils {
  grafanaDashboards+: {
    [filename]:
      ($.dashboard('Tempo / Reads') + { uid: std.md5(filename) })
      .addClusterSelectorTemplates()
      .addRow(
        g.row('Gateway')
        .addPanel(
          $.panel('Requests / sec') +
          $.qpsPanel('tempo_request_duration_seconds_count{%s, route=~"%sapi_.*"}' % [$.jobMatcher($._config.jobs.gateway), $._config.http_api_prefix])
        )
        .addPanel(
          $.panel('Request latency') +
          $.latencyPanel('tempo_request_duration_seconds', '{%s,route=~"%sapi_.*"}' % [$.jobMatcher($._config.jobs.gateway), $._config.http_api_prefix], additional_grouping='route')
        )
      )
      .addRow(
        g.row('Query-frontend')
        .addPanel(
          $.panel('Requests / sec') +
          $.qpsPanel('tempo_request_duration_seconds_count{%s, route=~"%sapi_.*"}' % [$.jobMatcher($._config.jobs.query_frontend), $._config.http_api_prefix])
        )
        .addPanel(
          $.panel('Request latency') +
          $.latencyPanel('tempo_request_duration_seconds', '{%s,route=~"%sapi_.*"}' % [$.jobMatcher($._config.jobs.query_frontend), $._config.http_api_prefix], additional_grouping='route')
        )
      )
      .addRow(
        g.row('Query budget')
        .addPanel(
          $.panel('Charged units / sec (top 10 tenants)') +
          $.panelDescription(
            'Charged units / sec (top 10 tenants)',
            'Query budget units charged to each tenant, summed over all query-frontends. Units are about one estimated byte read.',
          ) +
          $.queryPanel(
            'topk(10, sum by (tenant) (rate(tempo_query_frontend_query_budget_charged_total{%s}[$__rate_interval])))' % $.jobMatcher($._config.jobs.query_frontend),
            '{{tenant}}',
          ) +
          { fieldConfig+: { defaults+: { unit: 'Bps' } } }
        )
        .addPanel(
          $.panel('Rejected queries / sec') +
          $.panelDescription(
            'Rejected queries / sec',
            'Queries rejected by the query budget, by mode. In dry_run the query is admitted and only counted as a would-reject. Only enabled rejections return HTTP 429.',
          ) +
          $.queryPanel(
            'sum by (mode) (rate(tempo_query_frontend_query_budget_rejected_queries_total{%s}[$__rate_interval]))' % $.jobMatcher($._config.jobs.query_frontend),
            '{{mode}}',
          ) +
          { fieldConfig+: { defaults+: { unit: 'ops' } } }
        )
        .addPanel(
          $.panel('Budget balance (bottom 10 tenants)') +
          $.panelDescription(
            'Budget balance (bottom 10 tenants)',
            'Query budget units a tenant has left in a query-frontend. A negative balance is debt, and the tenant is throttled until the bucket refills.',
          ) +
          $.queryPanel(
            'bottomk(10, min by (tenant) (tempo_query_frontend_query_budget_balance{%s}))' % $.jobMatcher($._config.jobs.query_frontend),
            '{{tenant}}',
          ) +
          { fieldConfig+: { defaults+: { unit: 'bytes' } } }
        )
        .addPanel(
          $.panel('Budget rate limit (top 10 tenants)') +
          $.panelDescription(
            'Budget rate limit (top 10 tenants)',
            'Effective query budget rate per tenant, as a per query-frontend replica value. Tenants without an explicit override use the configured default. A cell budget is the rate times the number of query-frontend replicas. Burst is 60 seconds of rate.',
          ) +
          $.queryPanel(
            |||
              topk(10,
                max by (tenant) (label_replace(tempo_limits_overrides{%(job)s, limit_name="query_budget_rate", user!="*"}, "tenant", "$1", "user", "(.+)"))
                or
                (
                  max by (tenant) (rate(tempo_query_frontend_queries_total{%(job)s}[$__rate_interval])) * 0
                  + scalar(max(tempo_limits_defaults{%(job)s, limit_name="query_budget_rate"}))
                )
              )
            ||| % { job: $.jobMatcher($._config.jobs.query_frontend) },
            '{{tenant}}',
          ) +
          { fieldConfig+: { defaults+: { unit: 'Bps' } } }
        )
        .addPanel(
          $.panel('Actual / estimated bytes') +
          $.panelDescription(
            'Actual / estimated bytes',
            'Mean ratio of the bytes a job read to the bytes the query budget charged for it, by operation. Values below 1 mean the budget charges more than the tenant reads.',
          ) +
          $.queryPanel(
            'sum by (op) (rate(tempo_query_frontend_job_actual_to_estimated_bytes_ratio_sum{%s}[$__rate_interval])) / sum by (op) (rate(tempo_query_frontend_job_actual_to_estimated_bytes_ratio_count{%s}[$__rate_interval]))' % [$.jobMatcher($._config.jobs.query_frontend), $.jobMatcher($._config.jobs.query_frontend)],
            '{{op}}',
          ) +
          { fieldConfig+: { defaults+: { unit: 'percentunit' } } }
        )
      )
      .addRow(
        g.row('Querier')
        .addPanel(
          $.panel('Requests / sec') +
          $.qpsPanel('tempo_request_duration_seconds_count{%s, route=~"querier_%sapi_.*"}' % [$.jobMatcher($._config.jobs.querier), $._config.http_api_prefix])
        )
        .addPanel(
          $.panel('Request latency') +
          $.latencyPanel('tempo_request_duration_seconds', '{%s,route=~"querier_%sapi_.*"}' % [$.jobMatcher($._config.jobs.querier), $._config.http_api_prefix], additional_grouping='route')
        )
        .addPanel(
          $.panel('Requests executed') +
          $.latencyPanel('tempo_querier_worker_request_executed_total', '{%s,route=~"querier_%sapi_.*"}' % [$.jobMatcher($._config.jobs.querier), $._config.http_api_prefix], additional_grouping='route')
        )
      )
      .addRow(
        g.row('Livestore')
        .addPanel(
          $.panel('Requests / sec') +
          $.qpsPanel('tempo_request_duration_seconds_count{%s, route=~"/tempopb.Querier/.*"}' % $.containerMatcher($._config.jobs.live_store))
        )
        .addPanel(
          $.panel('Request latency') +
          $.latencyPanel('tempo_request_duration_seconds', '{%s,route=~"/tempopb.Querier/.*"}' % $.containerMatcher($._config.jobs.live_store), additional_grouping='route')
        )
        .addPanel(
          $.panel('Pending queue length') +
          $.queryPanel(
            'tempo_live_store_complete_queue_length{%s}' % $.podMatcher('live-store-zone.*'), '{{pod}}'
          ) + { fieldConfig+: { defaults+: { unit: 'short' } } }
        )
        .addPanel(
          $.panel('Block completion rate') +
          $.queryPanel('sum by(pod) (rate(tempo_live_store_blocks_completed_total{%s}[$__rate_interval]))' % $.containerMatcher($._config.jobs.live_store), '{{pod}}') +
          { fieldConfig+: { defaults+: { unit: 'ops' } } }
        )
      )
      .addRow(
        $.row('Livestore partitions')
        .addPanel(
          $.timeseriesPanel('Partition lag (records)') +
          $.panelDescription(
            'Partition lag (records)',
            'Overview of the lag by partition in records.',
          ) +
          $.queryPanel(
            'max(tempo_ingest_group_partition_lag{%(job)s}) by (partition,group)' % { job: $.jobMatcher('live-store-zone.*') }, '{{partition}}'
          ) +
          $.stack
          +
          { fieldConfig+: { defaults+: { unit: 'short' } } },
        )
        .addPanel(
          $.timeseriesPanel('Partition lag (seconds)') +
          $.panelDescription(
            'Partition lag (seconds)',
            'Overview of the lag by partition in seconds.',
          ) +
          $.queryPanel(
            'max(tempo_ingest_group_partition_lag_seconds{%(job)s}) by (partition,group)' % { job: $.jobMatcher('live-store-zone.*') }, '{{partition}}'
          ) +
          $.stack
          +
          { fieldConfig+: { defaults+: { unit: 's' } } },
        )
      )
      .addRow(
        g.row('Memcached')
        .addPanel(
          $.panel('Requests / sec') +
          $.qpsPanel('tempo_memcache_request_duration_seconds_count{%s,method=~"Memcache.Get|Memcache.GetMulti"}' % $.jobMatcher($._config.jobs.querier))
        )
        .addPanel(
          $.panel('Read latency') +
          $.latencyPanel('tempo_memcache_request_duration_seconds', '{%s,method=~"Memcache.Get|Memcache.GetMulti"}' % $.jobMatcher($._config.jobs.querier))
        )
      )
      .addRow(
        g.row('Backend')
        .addPanel(
          $.panel('Requests / sec') +
          $.qpsPanel('tempodb_backend_request_duration_seconds_count{%s,operation="GET"}' % $.jobMatcher($._config.jobs.querier))
        )
        .addPanel(
          $.panel('Read latency') +
          $.latencyPanel('tempodb_backend_request_duration_seconds', '{%s,operation="GET"}' % $.jobMatcher($._config.jobs.querier))
        )
      )
      .addRow(
        g.row('External requests')
        .addPanel(
          $.panel('Requests / sec') +
          $.qpsPanel('tempo_querier_external_endpoint_request_duration_seconds_count{%s}' % $.jobMatcher($._config.jobs.querier))
        )
        .addPanel(
          $.panel('Request latency') +
          $.latencyPanel('tempo_querier_external_endpoint_request_duration_seconds', '{%s}' % $.jobMatcher($._config.jobs.querier))
        )
      )
      // Autoscaling rows are grouped at the bottom so they don't interleave with the request-path rows.
      .addRowIf($._config.autoscaling.query_frontend.enabled, $.autoscalingRow('Query-frontend', 'query_frontend'))
      .addRowIf($._config.autoscaling.querier.enabled, $.autoscalingRow('Querier', 'querier')),
  },
}
