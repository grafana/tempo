{
  prometheusAlerts+:: {
    groups+: [
      {
        name: 'tempo_alerts',
        rules: [
          {
            alert: 'TempoDistributorUnhealthy',
            'for': '15m',
            expr: |||
              max by (%s) (tempo_ring_members{state="Unhealthy", name="%s", namespace=~"%s"}) > 0
            ||| % [$._config.group_by_cluster, $._config.jobs.distributor, $._config.namespace],
            labels: {
              severity: 'warning',
            },
            annotations: {
              message: 'There are {{ printf "%f" $value }} unhealthy distributor(s).',
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoDistributorUnhealthy',
            },
          },
          {
            alert: 'TempoLiveStoreUnhealthy',
            'for': '15m',
            expr: |||
              max by (%s) (tempo_ring_members{state="Unhealthy", name="%s", namespace=~"%s"}) > 0
            ||| % [$._config.group_by_cluster, $._config.jobs.live_store, $._config.namespace],
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'There are {{ printf "%f" $value }} unhealthy livestore(s).',
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoLiveStoreUnhealthy',
            },
          },
          {
            alert: 'TempoMetricsGeneratorUnhealthy',
            'for': '15m',
            expr: |||
              max by (%s) (tempo_ring_members{state="Unhealthy", name="%s", namespace=~"%s"}) > 0
            ||| % [$._config.group_by_cluster, $._config.jobs.metrics_generator, $._config.namespace],
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'There are {{ printf "%f" $value }} unhealthy metric-generator(s).',
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoMetricsGeneratorUnhealthy',
            },
          },
          {
            alert: 'TempoCompactionsFailing',
            'for': '1h',
            expr: |||
              sum by (%s) (increase(tempodb_compaction_errors_total{}[1h])) > %s and
              sum by (%s) (increase(tempodb_compaction_errors_total{}[5m])) > 0
            ||| % [$._config.group_by_cluster, $._config.alerts.compactions_per_hour_failed, $._config.group_by_cluster],
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Greater than %s compactions have failed in the past hour.' % $._config.alerts.compactions_per_hour_failed,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoCompactionsFailing',
            },
          },
          {
            alert: 'TempoPollsFailing',
            expr: |||
              sum by (%s) (increase(tempodb_blocklist_poll_errors_total{}[1h])) > %s and
              sum by (%s) (increase(tempodb_blocklist_poll_errors_total{}[5m])) > 0
            ||| % [$._config.group_by_cluster, $._config.alerts.polls_per_hour_failed, $._config.group_by_cluster],
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Greater than %s polls have failed in the past hour.' % $._config.alerts.polls_per_hour_failed,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoPollsFailing',
            },
          },
          {
            alert: 'TempoTenantIndexFailures',
            expr: |||
              sum by (%s) (increase(tempodb_blocklist_tenant_index_errors_total{}[1h])) > %s and
              sum by (%s) (increase(tempodb_blocklist_tenant_index_errors_total{}[5m])) > 0
            ||| % [$._config.group_by_cluster, $._config.alerts.polls_per_hour_failed, $._config.group_by_cluster],
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Greater than %s tenant index failures in the past hour.' % $._config.alerts.polls_per_hour_failed,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoTenantIndexFailures',
            },
          },
          {
            alert: 'TempoNoTenantIndexBuilders',
            expr: |||
              sum by (%(group_by_tenant)s) (tempodb_blocklist_tenant_index_builder{}) == 0 and
              max by (%(group_by_cluster)s) (tempodb_blocklist_length{}) > 0
            ||| % $._config,
            'for': '5m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'No tenant index builders for tenant {{ $labels.tenant }}. Tenant index will quickly become stale.',
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoNoTenantIndexBuilders',
            },
          },
          {
            alert: 'TempoTenantIndexTooOld',
            expr: |||
              max by (%s) (tempodb_blocklist_tenant_index_age_seconds{}) > %s
            ||| % [$._config.group_by_tenant, $._config.alerts.max_tenant_index_age_seconds],
            'for': '5m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Tenant index age is %s seconds old for tenant {{ $labels.tenant }}.' % $._config.alerts.max_tenant_index_age_seconds,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoTenantIndexTooOld',
            },
          },
          {
            alert: 'TempoBadOverrides',
            expr: |||
              sum(tempo_runtime_config_last_reload_successful{namespace=~"%s"} == 0) by (%s)
            ||| % [$._config.namespace, $._config.group_by_job],
            'for': '15m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: '{{ $labels.job }} failed to reload overrides.',
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoBadOverrides',
            },
          },
          {
            alert: 'TempoUserConfigurableOverridesReloadFailing',
            expr: |||
              sum by (%s) (increase(tempo_overrides_user_configurable_overrides_reload_failed_total{}[1h])) > %s and
              sum by (%s) (increase(tempo_overrides_user_configurable_overrides_reload_failed_total{}[5m])) > 0
            ||| % [$._config.group_by_cluster, $._config.alerts.user_configurable_overrides_polls_per_hour_failed, $._config.group_by_cluster],
            'for': '15m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Greater than %s user-configurable overides reloads failed in the past hour.' % $._config.alerts.user_configurable_overrides_polls_per_hour_failed,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoUserConfigurableOverridesReloadFailing',
            },
          },
          // compaction scheduler / workers
          {
            alert: 'TempoCompactionTooManyOutstandingBlocks',
            expr: |||
              sum by (%s) (tempodb_compaction_outstanding_blocks{container="backend-scheduler", namespace=~"%s"}) / ignoring(tenant) group_left count(tempo_build_info{container="backend-worker", namespace=~"%s"}) by (%s) > %d
            ||| % [$._config.group_by_tenant, $._config.namespace, $._config.namespace, $._config.group_by_cluster, $._config.alerts.outstanding_blocks_warning],
            'for': '6h',
            labels: {
              severity: 'warning',
            },
            annotations: {
              message: 'There are too many outstanding compaction blocks in {{ $labels.%s }}/{{ $labels.namespace }} for tenant {{ $labels.tenant }}, increase backend-worker CPU or add more backend-workers.' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoCompactionTooManyOutstandingBlocks',
            },
          },
          {
            alert: 'TempoCompactionTooManyOutstandingBlocks',
            expr: |||
              sum by (%s) (tempodb_compaction_outstanding_blocks{container="backend-scheduler", namespace=~"%s"}) / ignoring(tenant) group_left count(tempo_build_info{container="backend-worker", namespace=~"%s"}) by (%s) > %d
            ||| % [$._config.group_by_tenant, $._config.namespace, $._config.namespace, $._config.group_by_cluster, $._config.alerts.outstanding_blocks_critical],
            'for': '24h',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'There are too many outstanding compaction blocks in {{ $labels.%s }}/{{ $labels.namespace }} for tenant {{ $labels.tenant }}, increase backend-worker CPU or add more backend-workers.' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoCompactionTooManyOutstandingBlocks',
            },
          },
          {
            alert: 'TempoMetricsGeneratorPartitionLagCritical',
            expr: |||
              max by (%s, partition) (tempo_ingest_group_partition_lag_seconds{namespace=~"%s", container="%s"}) > %d
            ||| % [$._config.group_by_cluster, $._config.namespace, $._config.jobs.metrics_generator, $._config.alerts.partition_lag_critical_seconds],
            'for': '5m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Tempo partition {{ $labels.partition }} is lagging by more than %d seconds in {{ $labels.%s }}/{{ $labels.namespace }}.' % [$._config.alerts.partition_lag_critical_seconds, $._config.per_cluster_label],
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoPartitionLag',
            },
          },
          {
            alert: 'TempoBlockBuilderPartitionLagWarning',
            expr: |||
              max by (%s, partition) (avg_over_time(tempo_ingest_group_partition_lag_seconds{namespace=~"%s", container="%s"}[6m])) > %d
            ||| % [$._config.group_by_cluster, $._config.namespace, $._config.jobs.block_builder, $._config.alerts.block_builder_partition_lag_warning_seconds],
            'for': '5m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              message: 'Tempo ingest partition {{ $labels.partition }} for blockbuilder is lagging by more than %d seconds in {{ $labels.%s }}/{{ $labels.namespace }}.' % [$._config.alerts.block_builder_partition_lag_critical_seconds, $._config.per_cluster_label],
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoPartitionLag',
            },
          },
          {
            alert: 'TempoBlockBuilderPartitionLagCritical',
            expr: |||
              max by (%s, partition) (avg_over_time(tempo_ingest_group_partition_lag_seconds{namespace=~"%s", container=~"%s"}[6m])) > %d
            ||| % [$._config.group_by_cluster, $._config.namespace, $._config.jobs.block_builder, $._config.alerts.block_builder_partition_lag_critical_seconds],
            'for': '5m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Tempo ingest partition {{ $labels.partition }} for blockbuilder is lagging by more than %d seconds in {{ $labels.%s }}/{{ $labels.namespace }}.' % [$._config.alerts.block_builder_partition_lag_critical_seconds, $._config.per_cluster_label],
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoPartitionLag',
            },
          },
          {
            alert: 'TempoLiveStorePartitionLagWarning',
            expr: |||
              max by (%s, partition, group) (avg_over_time(tempo_ingest_group_partition_lag_seconds{namespace=~"%s", container="%s"}[6m])) > %d
            ||| % [$._config.group_by_cluster, $._config.namespace, $._config.jobs.live_store, $._config.alerts.live_store_partition_lag_warning_seconds],  // trufflehog:ignore - config field name, not a credential
            'for': '5m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              message: 'Tempo ingest partition {{ $labels.partition }} for live store {{ $labels.group }} is lagging by {{ $value | humanizeDuration }} (threshold: %ds) in {{ $labels.%s }}/{{ $labels.namespace }}.' % [$._config.alerts.live_store_partition_lag_warning_seconds, $._config.per_cluster_label],
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoPartitionLag',
            },
          },
          {
            alert: 'TempoLiveStoreSingleMemberLagHigh',
            expr: |||
              max by (%s, partition, group) (avg_over_time(tempo_ingest_group_partition_lag_seconds{namespace=~"%s", container=~"%s"}[6m])) > %d
            ||| % [$._config.group_by_cluster, $._config.namespace, $._config.jobs.live_store, $._config.alerts.live_store_partition_lag_critical_seconds],
            'for': '5m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'A single Tempo live-store owner of partition {{ $labels.partition }} (group {{ $labels.group }}) is lagging by {{ $value | humanizeDuration }} (threshold: %ds) in {{ $labels.%s }}/{{ $labels.namespace }}.' % [$._config.alerts.live_store_partition_lag_critical_seconds, $._config.per_cluster_label],
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoLiveStoreSingleMemberLagHigh',
            },
          },
          {
            alert: 'TempoLiveStoreAllMembersLagging',
            expr: |||
              min by (%s, partition) (avg_over_time(tempo_ingest_group_partition_lag_seconds{namespace=~"%s", container=~"%s"}[6m])) > %d
            ||| % [$._config.group_by_cluster, $._config.namespace, $._config.jobs.live_store, $._config.alerts.live_store_all_members_lag_seconds],
            'for': '2m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'All owners of Tempo live-store partition {{ $labels.partition }} are lagging by {{ $value | humanizeDuration }} in {{ $labels.%s }}/{{ $labels.namespace }}. This is a partial read outage.' % [$._config.per_cluster_label],
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoLiveStoreAllMembersLagging',
            },
          },
          {
            alert: 'TempoBackendSchedulerJobsFailureRateHigh',
            expr: |||
              sum(increase(tempo_backend_scheduler_jobs_failed_total{namespace=~"%s"}[5m])) by (%s)
              /
              sum(increase(tempo_backend_scheduler_jobs_created_total{namespace=~"%s"}[5m])) by (%s)
              > %0.2f
            ||| % [$._config.namespace, $._config.group_by_cluster, $._config.namespace, $._config.group_by_cluster, $._config.alerts.backend_scheduler_jobs_failure_rate],
            'for': '10m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Tempo backend scheduler job failure rate is {{ printf "%%0.2f" $value }} (threshold 0.1) in {{ $labels.%s }}/{{ $labels.namespace }}' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoBackendSchedulerJobsFailureRateHigh',
            },
          },
          {
            alert: 'TempoBackendSchedulerRetryRateHigh',
            expr: |||
              sum(increase(tempo_backend_scheduler_jobs_retry_total{namespace=~"%s"}[1m])) by (%s) > %s
            ||| % [$._config.namespace, $._config.group_by_cluster, $._config.alerts.backend_scheduler_jobs_retry_count_per_minute],
            'for': '10m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              message: 'Tempo backend scheduler retry rate is high ({{ printf "%%0.2f" $value }} retries/minute) in {{ $labels.%s }}/{{ $labels.namespace }}' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoBackendSchedulerRetryRateHigh',
            },
          },
          {
            alert: 'TempoBackendSchedulerCompactionEmptyJobRateHigh',
            expr: |||
              sum(increase(tempo_backend_scheduler_compaction_tenant_empty_job_total{namespace=~"%s"}[1m])) by (%s) > %s
            ||| % [$._config.namespace, $._config.group_by_cluster, $._config.alerts.backend_scheduler_compaction_tenant_empty_job_count_per_minute],
            'for': '10m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              message: 'Tempo backend scheduler empty job rate is high ({{ printf "%%0.2f" $value }} jobs/minute) in {{ $labels.%s }}/{{ $labels.namespace }}' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoBackendSchedulerCompactionEmptyJobRateHigh',
            },
          },
          {
            alert: 'TempoBackendWorkerBadJobsRateHigh',
            expr: |||
              sum(increase(tempo_backend_worker_bad_jobs_received_total{namespace=~"%s"}[1m])) by (%s) > %s
            ||| % [$._config.namespace, $._config.group_by_cluster, $._config.alerts.backend_scheduler_bad_jobs_count_per_minute],
            'for': '10m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              message: 'Tempo backend worker bad jobs rate is high ({{ printf "%%0.2f" $value }} bad jobs/minute) in {{ $labels.%s }}/{{ $labels.namespace }}' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoBackendWorkerBadJobsRateHigh',
            },
          },
          {
            alert: 'TempoBackendWorkerCallRetriesHigh',
            expr: |||
              sum(increase(tempo_backend_worker_call_retries_total{namespace=~"%s"}[1m])) by (%s) > %s
            ||| % [$._config.namespace, $._config.group_by_cluster, $._config.alerts.backend_worker_call_retries_count_per_minute],
            'for': '10m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              message: 'Tempo backend worker call retries rate is high ({{ printf "%%0.2f" $value }} retries/minute) in {{ $labels.%s }}/{{ $labels.namespace }}' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoBackendWorkerCallRetriesHigh',
            },
          },
          {
            alert: 'TempoVultureHighErrorRate',
            expr: |||
              sum(rate(tempo_vulture_trace_error_total{namespace=~"%s"}[1m])) by (%s, error) / ignoring (error) group_left sum(rate(tempo_vulture_trace_total{namespace=~"%s"}[1m])) by (%s) > %f
            ||| % [$._config.namespace, $._config.group_by_cluster, $._config.namespace, $._config.group_by_cluster, $._config.alerts.vulture_error_rate_threshold],
            'for': '5m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Tempo vulture error rate is {{ printf "%%0.2f" $value }} for error type {{ $labels.error }} in {{ $labels.%s }}/{{ $labels.namespace }}' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoVultureHighErrorRate',
            },
          },

          {
            alert: 'TempoMemcachedErrorsElevated',
            expr: |||
              sum(rate(tempo_memcache_request_duration_seconds_count{status_code="500"}[5m])) by (%s, name)
              /
              sum(rate(tempo_memcache_request_duration_seconds_count{}[5m])) by (%s, name) > 0.2
            ||| % [$._config.group_by_cluster, $._config.group_by_cluster],
            'for': '10m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              message: 'Tempo memcached error rate is {{ printf "%%0.2f" $value }} for role {{ $labels.name }} in {{ $labels.%s }}/{{ $labels.namespace }}.' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoMemcachedErrorsElevated',
            },
          },

          {
            alert: 'TempoBlockBuildersPartitionsMismatch',
            expr: |||
              max(tempo_partition_ring_partitions{name=~"livestore-partitions", state=~"Active|Inactive"}) by (%s)
              >
              sum(tempo_block_builder_owned_partitions) by (%s)
            ||| % [$._config.group_by_cluster, $._config.group_by_cluster],
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Tempo block-builder partitions mismatch in {{ $labels.%s }}/{{ $labels.namespace }}.' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoBlockBuildersPartitionsMismatch',
            },
            'for': '10m',
          },

          {
            alert: 'TempoLiveStoresPartitionsUnowned',
            expr: |||
              max by (%s) (
                tempo_partition_ring_partitions{name=~"livestore-partitions", state=~"Active|Inactive"}
              )
              >
              count(count by (partition, %s) (
                tempo_live_store_partition_owned{}
              )) by (%s)
            ||| % [$._config.group_by_cluster, $._config.group_by_cluster, $._config.group_by_cluster],
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Some live-store partitions are unowned in {{ $labels.%s }}/{{ $labels.namespace }}.' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoLiveStoresPartitionsUnowned',
            },
            'for': '10m',
          },
          // Zone severely degraded (60% down)
          {
            alert: 'TempoLiveStoreZoneSeverelyDegraded',
            expr: |||
              abs(
                (
                  count by (%s, zone) (tempo_live_store_partition_owned)
                  /
                  on (%s)
                  group_left()
                  max by (%s) (count by (%s, zone) (tempo_live_store_partition_owned))
                 ) - 1
               ) > 0.6
            ||| % [$._config.group_by_cluster, $._config.group_by_cluster, $._config.group_by_cluster, $._config.group_by_cluster],
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Live-store zone {{ $labels.zone }} owns far fewer partitions than peers in {{ $labels.%s }}/{{ $labels.namespace }}.' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoLiveStoreZoneSeverelyDegraded',
            },
            'for': '10m',
          },


          {
            alert: 'TempoDistributorUsageTrackerErrors',
            expr: |||
              sum by (%s, reason)(rate(tempo_distributor_usage_tracker_errors_total{}[5m])) > 0
            ||| % $._config.group_by_tenant,
            'for': '30m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Tempo distributor usage tracker errors for tenant {{ $labels.tenant }} in {{ $labels.%s }}/{{ $labels.namespace }} (reason: {{ $labels.reason }}).' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoDistributorUsageTrackerErrors',
            },
          },
          {
            // Distributors produce trace records to Kafka. If a non-trivial fraction of records fail
            // to produce, traces are dropped on the write path. This alert is a fast leading
            // indicator for write path issues: the request-latency / SLO burn alerts only fire once
            // the failures cascade back to cortex-gw as gRPC errors or >2.5s requests, which can
            // take hours when the error rate is small but sustained.
            //
            // The 'cancelled-before-producing' reason is excluded because it is a caller-side
            // cancellation (upstream context done) rather than a Kafka/producer problem.
            //
            // The trailing produce-rate guard is required. On a cell where
            // tempo_distributor_produce_records_total is not being incremented, the ratio divides by
            // zero and PromQL evaluates that to +Inf, which exceeds any threshold. The alert would
            // then fire as critical at a meaningless '+Inf%' whenever a single failure is recorded.
            // Requiring a non-zero produce rate keeps the alert to cells where the ratio is real.
            alert: 'TempoDistributorKafkaProduceFailing',
            expr: |||
              sum by (%s) (rate(tempo_distributor_produce_failures_total{namespace=~"%s", reason!="cancelled-before-producing"}[5m]))
              /
              sum by (%s) (rate(tempo_distributor_produce_records_total{namespace=~"%s"}[5m]))
              > %s
              and
              sum by (%s) (rate(tempo_distributor_produce_records_total{namespace=~"%s"}[5m])) > 0
            ||| % [
              $._config.group_by_cluster,
              $._config.namespace,
              $._config.group_by_cluster,
              $._config.namespace,
              $._config.alerts.distributor_kafka_produce_failure_ratio,
              $._config.group_by_cluster,
              $._config.namespace,
            ],
            'for': '5m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: '{{ $value | humanizePercentage }} of distributor -> Kafka record produces are failing in {{ $labels.%s }}/{{ $labels.namespace }}.' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoDistributorKafkaProduceFailing',
            },
          },
          {
            alert: 'TempoMetricsGeneratorProcessorUpdatesFailing',
            expr: |||
              sum by (%s) (
                increase(tempo_metrics_generator_active_processors_update_failed_total{namespace=~"%s"}[5m])
              ) > 0
            ||| % [$._config.group_by_tenant, $._config.namespace],
            'for': '15m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Metrics-generator processor updates are failing for tenant {{ $labels.tenant }} in {{ $labels.%s }}/{{ $labels.namespace }}.' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoMetricsGeneratorProcessorUpdatesFailing',
            },
          },
          {
            alert: 'TempoMetricsGeneratorServiceGraphsDroppingSpans',
            // 99.5
            expr: |||
              sum by (%s) (increase(tempo_metrics_generator_processor_service_graphs_dropped_spans{namespace=~"%s"}[1h]))
              /
              sum by (%s) (increase(tempo_metrics_generator_spans_received_total{namespace=~"%s"}[1h]))
              > 0.005
            ||| % [$._config.group_by_tenant, $._config.namespace, $._config.group_by_tenant, $._config.namespace],
            'for': '15m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              message: 'Metrics-generator service-graphs processor is dropping {{ $value | humanizePercentage }} spans for tenant {{ $labels.tenant }} in {{ $labels.%s }}/{{ $labels.namespace }}.' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoMetricsGeneratorServiceGraphsDroppingSpans',
            },
          },
          {
            alert: 'TempoMetricsGeneratorCollectionsFailing',
            expr: |||
              sum by (%s, pod, job) (increase(tempo_metrics_generator_registry_collections_failed_total{namespace=~"%s"}[5m])) > 2
            ||| % [$._config.group_by_tenant, $._config.namespace],
            'for': '5m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: 'Metrics-generator collections are failing for tenant {{ $labels.tenant }} in {{ $labels.%s }}/{{ $labels.namespace }}.' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoMetricsGeneratorCollectionsFailing',
            },
          },
          {
            alert: 'TempoQueryBudgetRejectingQueries',
            expr: |||
              sum by (%s) (rate(tempo_query_frontend_query_budget_rejected_queries_total{namespace=~"%s", mode="enabled"}[5m]))
              /
              sum by (%s) (rate(tempo_query_frontend_queries_total{namespace=~"%s"}[5m]))
              > %s
              and
              sum by (%s) (rate(tempo_query_frontend_queries_total{namespace=~"%s"}[5m])) > 0
            ||| % [
              $._config.group_by_cluster,
              $._config.namespace,
              $._config.group_by_cluster,
              $._config.namespace,
              $._config.alerts.query_budget_rejected_ratio_warning,
              $._config.group_by_cluster,
              $._config.namespace,
            ],
            'for': '15m',
            labels: {
              severity: 'warning',
            },
            annotations: {
              message: '{{ $value | humanizePercentage }} of query-frontend queries are rejected by the per-tenant query budget in {{ $labels.%s }}/{{ $labels.namespace }}.' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoQueryBudgetRejectingQueries',
            },
          },
          {
            alert: 'TempoQueryBudgetRejectingQueriesCritical',
            expr: |||
              sum by (%s) (rate(tempo_query_frontend_query_budget_rejected_queries_total{namespace=~"%s", mode="enabled"}[5m]))
              /
              sum by (%s) (rate(tempo_query_frontend_queries_total{namespace=~"%s"}[5m]))
              > %s
              and
              sum by (%s) (rate(tempo_query_frontend_queries_total{namespace=~"%s"}[5m])) > 0
            ||| % [
              $._config.group_by_cluster,
              $._config.namespace,
              $._config.group_by_cluster,
              $._config.namespace,
              $._config.alerts.query_budget_rejected_ratio_critical,
              $._config.group_by_cluster,
              $._config.namespace,
            ],
            'for': '15m',
            labels: {
              severity: 'critical',
            },
            annotations: {
              message: '{{ $value | humanizePercentage }} of query-frontend queries are rejected by the per-tenant query budget in {{ $labels.%s }}/{{ $labels.namespace }}.' % $._config.per_cluster_label,
              runbook_url: 'https://github.com/grafana/tempo/tree/main/operations/tempo-mixin/runbook.md#TempoQueryBudgetRejectingQueries',
            },
          },
        ],
      },
    ],
  },
}
