{
  local makePrefix(groups) = std.join('_', groups),
  local makeGroupBy(groups) = std.join(', ', groups),

  _config+:: {
    http_api_prefix: '',
    namespace: '.*',
    jobs: {
      gateway: 'cortex-gw(-internal)?',
      query_frontend: 'query-frontend',
      querier: 'querier',
      metrics_generator: 'metrics-generator',
      distributor: 'distributor',
      block_builder: 'block-builder',
      backend_scheduler: 'backend-scheduler',
      backend_worker: 'backend-worker',
      memcached: 'memcached',
      live_store: 'live-store',
      live_store_zones: 'live-store.*',
    },
    alerts: {
      compactions_per_hour_failed: 2,
      flushes_per_hour_failed: 2,
      polls_per_hour_failed: 2,
      user_configurable_overrides_polls_per_hour_failed: 5,
      max_tenant_index_age_seconds: 600,
      p99_request_threshold_seconds: 3,
      p99_request_exclude_regex: 'metrics|/frontend.Frontend/Process|debug_pprof',
      outstanding_blocks_warning: 100,
      outstanding_blocks_critical: 250,
      // Generators partition lag thresholds in seconds
      partition_lag_critical_seconds: 900,  // 15 minutes
      // Block-builder partition lag thresholds in seconds
      block_builder_partition_lag_warning_seconds: 200,  // 3.3 minutes
      block_builder_partition_lag_critical_seconds: 300,  // 5 minutes
      // threshold config for backend scheduler and worker alerts
      backend_scheduler_jobs_failure_rate: 0.05,  // 5% of the jobs failed
      backend_scheduler_jobs_retry_count_per_minute: 20,  // 20 jobs retried per minute
      backend_scheduler_compaction_tenant_empty_job_count_per_minute: 10,  // 10 empty jobs per minute
      backend_scheduler_bad_jobs_count_per_minute: 0,  // alert if there are any bad jobs
      backend_worker_call_retries_count_per_minute: 5,  // 5 retries per minute
      vulture_error_rate_threshold: 0.1,  // 10% error rate
      // Alert when more than this fraction of distributor -> Kafka record produces fail. Set well
      // below the typical 99.9% write SLO budget so this fires as a fast leading indicator before
      // the SLO burn-rate alerts can detect the issue.
      distributor_kafka_produce_failure_ratio: 0.001,  // 0.1% of records
      // Livestore partition lag thresholds in seconds
      live_store_partition_lag_warning_seconds: 200,  // 3.3 minutes
      live_store_partition_lag_critical_seconds: 1200,  // 20 minutes
      live_store_all_members_lag_seconds: 300,  // all zones lagging simultaneously indicates a partial read outage
      // Fraction of query-frontend queries a cell may reject through the per-tenant
      // query budget before the alert fires. Only real rejections count. Dry-run
      // would-rejections are visible on the Tempo / Reads dashboard.
      query_budget_rejected_ratio_warning: 0.001,  // 0.1% of queries
      query_budget_rejected_ratio_critical: 0.01,  // 1% of queries
    },

    // Prefix of the HPA objects created for each autoscaled component. KEDA
    // names the HPA behind a ScaledObject "keda-hpa-<ScaledObject name>".
    autoscaling_hpa_prefix: 'keda-hpa-',

    // Per-component HPA/KEDA autoscaling rows on the Writes and Reads
    // dashboards. Off by default; hpa_name is a regex matched against the HPA name.
    // keda_triggers: false skips the KEDA desired-replicas and failures panels for
    // components that only use native HPA resource (cpu) triggers, which KEDA doesn't expose.
    autoscaling: {
      gateway: {
        enabled: false,
        keda_triggers: true,
        hpa_name: $._config.autoscaling_hpa_prefix + 'cortex-gw(-internal)?',
      },
      distributor: {
        enabled: false,
        keda_triggers: false,
        hpa_name: $._config.autoscaling_hpa_prefix + 'distributor',
      },
      metrics_generator: {
        enabled: false,
        keda_triggers: true,
        hpa_name: $._config.autoscaling_hpa_prefix + 'metrics-generator',
      },
      query_frontend: {
        enabled: false,
        keda_triggers: true,
        hpa_name: $._config.autoscaling_hpa_prefix + 'query-frontend',
      },
      querier: {
        enabled: false,
        keda_triggers: true,
        hpa_name: $._config.autoscaling_hpa_prefix + 'querier',
      },
    },

    per_cluster_label: 'cluster',
    // Loki stream label that holds the component name, used by log-based dashboards.
    per_component_loki_label: 'container',
    // UID of the Tempo data source that holds the traces of Tempo itself. When set, the trace IDs in the
    // Tempo / Slow queries tables link to the trace in Explore. Empty means no link.
    tempo_datasource_uid: '',
    // The query-frontend's metrics max_response_series limit. The Tempo / Slow queries dashboard lists queries that
    // return this many series as series-limited. 0 means no limit, so only partial responses are listed.
    query_frontend_max_response_series: 10000,
    namespace_selector_separator: '/',

    // Groups labels to uniquely identify and group by {jobs, clusters, tenants}
    cluster_selectors: [$._config.per_cluster_label, 'namespace'],
    job_selectors: [$._config.per_cluster_label, 'namespace', 'job'],
    tenant_selectors: [$._config.per_cluster_label, 'namespace', 'tenant'],

    // Each group prefix is composed of `_`-separated labels
    group_prefix_clusters: makePrefix($._config.cluster_selectors),
    group_prefix_jobs: makePrefix($._config.job_selectors),
    group_prefix_tenants: makePrefix($._config.tenant_selectors),

    // Each group-by label list is `, `-separated and unique identifies
    group_by_cluster: makeGroupBy($._config.cluster_selectors),
    group_by_job: makeGroupBy($._config.job_selectors),
    group_by_tenant: makeGroupBy($._config.tenant_selectors),

    // Tunes histogram recording rules to aggregate over this interval.
    // Set to at least twice the scrape interval; otherwise, recording rules will output no data.
    // Set to four times the scrape interval to account for edge cases: https://www.robustperception.io/what-range-should-i-use-with-rate/
    recording_rules_range_interval: '1m',

  },
}
