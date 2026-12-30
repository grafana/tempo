local dashboard_utils = import 'dashboard-utils.libsonnet';
local g = import 'grafana-builder/grafana.libsonnet';
local filename = 'tempo-block-builder.json';

dashboard_utils {
  grafanaDashboards+: {
    [filename]:
      ($.dashboard('Tempo / Block builder') + { uid: std.md5(filename) })
      .addClusterSelectorTemplates()
      .addRow(
        $.row('Fetched records')
        .addPanel(
          $.timeseriesPanel('Kafka fetched records / sec') +
          $.panelDescription(
            'Kafka fetched records / sec',
            'Overview of per-second rate of records fetched from Kafka.',
          ) +
          $.queryPanel(
            [
              'sum (rate(tempo_block_builder_fetch_records_total{%(job)s}[$__rate_interval]))' % { job: $.jobMatcher($._config.jobs.block_builder) },
              'sum (rate(tempo_block_builder_fetch_errors_total{%(job)s}[$__rate_interval]))' % { job: $.jobMatcher($._config.jobs.block_builder) },
            ],
            ['sucessful', 'read errors']
          ) +
          $.stack +
          { fieldConfig+: { defaults+: { unit: 'ops' } } },
        )
        .addPanel(
          $.timeseriesPanel('Per pod Kafka fetched records / sec') +
          $.panelDescription(
            'Per pod Kafka fetched records / sec',
            'Overview of per-second rate of records fetched from Kafka split by pods.',
          ) +
          $.queryPanel(
            'sum by (pod) (rate(tempo_block_builder_fetch_records_total{%(job)s}[$__rate_interval]))' % { job: $.jobMatcher($._config.jobs.block_builder) },
            '{{pod}}'
          ) +
          $.stack
          +
          { fieldConfig+: { defaults+: { unit: 'ops' } } },
        )
        .addPanel(
          $.timeseriesPanel('Per partition Kafka fetched records / sec') +
          $.panelDescription(
            'Per partition Kafka fetched records / sec',
            'Overview of per-second rate of records fetched from Kafka split by partition.',
          ) +
          $.queryPanel(
            'sum by (partition) (rate(tempo_block_builder_fetch_records_total{%(job)s}[$__rate_interval]))' % { job: $.jobMatcher($._config.jobs.block_builder) },
            '{{partition}}'
          ) +
          $.stack
          +
          { fieldConfig+: { defaults+: { unit: 'ops' } } },
        )
      )
      .addRow(
        $.row('Read bytes')
        .addPanel(
          $.timeseriesPanel('Kafka read bytes / sec') +
          $.panelDescription(
            'Kafka read bytes / sec',
            'Overview of per-second rate of bytes readed from Kafka.',
          ) +
          $.queryPanel(
            'sum (rate(tempo_block_builder_fetch_bytes_total{%(job)s}[$__rate_interval]))' % { job: $.jobMatcher($._config.jobs.block_builder) }, 'readed'

          ) {
            yaxes: $.yaxes('binBps'),
          } +
          $.stack
          +
          { fieldConfig+: { defaults+: { unit: 'binBps' } } },
        )
        .addPanel(
          $.timeseriesPanel('Per pod Kafka read bytes / sec') +
          $.panelDescription(
            'Per pod Kafka read bytes / sec',
            'Overview of per-second rate of bytes readed from Kafka split by pods.',
          ) +
          $.queryPanel(
            'sum by (pod) (rate(tempo_block_builder_fetch_bytes_total{%(job)s}[$__rate_interval]))' % { job: $.jobMatcher($._config.jobs.block_builder) },
            '{{pod}}'
          ) {
            yaxes: $.yaxes('binBps'),
          } +
          $.stack
          +
          { fieldConfig+: { defaults+: { unit: 'binBps' } } },
        )
        .addPanel(
          $.timeseriesPanel('Per partition Kafka read bytes / sec') +
          $.panelDescription(
            'Per partition Kafka read bytes / sec',
            'Overview of per-second rate of bytes readed from Kafka split by partition.',
          ) +
          $.queryPanel(
            'sum by (partition) (rate(tempo_block_builder_fetch_bytes_total{%(job)s}[$__rate_interval]))' % { job: $.jobMatcher($._config.jobs.block_builder) },
            '{{partition}}'
          ) {
            yaxes: $.yaxes('binBps'),
          } +
          $.stack
          +
          { fieldConfig+: { defaults+: { unit: 'binBps' } } },
        )
      )
      .addRow(
        $.row('Flushed blocks')
        .addPanel(
          $.timeseriesPanel('Flushed blocks / sec') +
          $.panelDescription(
            'Block builder partition section duration',
            'Overview of the partition section duration.',
          ) +
          $.queryPanel(
            'sum (rate(tempo_block_builder_flushed_blocks{%(job)s}[$__rate_interval]))' % { job: $.jobMatcher($._config.jobs.block_builder) }, 'blocks'
          ) +
          $.stack
          +
          { fieldConfig+: { defaults+: { unit: 'ops' } } },
        )
        .addPanel(
          $.timeseriesPanel('Per pod flushed blocks / sec') +
          $.panelDescription(
            'Block builder partition section duration',
            'Overview of the partition section duration.',
          ) +
          $.queryPanel(
            'sum by (pod) (rate(tempo_block_builder_flushed_blocks{%(job)s}[$__rate_interval]))' % { job: $.jobMatcher($._config.jobs.block_builder) },
            '{{pod}}'
          ) +
          $.stack
          +
          { fieldConfig+: { defaults+: { unit: 'ops' } } },
        )
        .addPanel(
          $.timeseriesPanel('Flushed block size') +
          $.panelDescription(
            'Block builder flushed block size',
            'Size in bytes of blocks flushed by the block builder, from the classic histogram buckets.',
          ) +
          $.queryPanel([
            'histogram_quantile(0.99, sum(rate(tempo_block_builder_flush_size_bytes_bucket{%(job)s}[$__rate_interval])) by (le))' % { job: $.jobMatcher($._config.jobs.block_builder) },
            'histogram_quantile(0.50, sum(rate(tempo_block_builder_flush_size_bytes_bucket{%(job)s}[$__rate_interval])) by (le))' % { job: $.jobMatcher($._config.jobs.block_builder) },
          ], ['p99', 'p50']) +
          { fieldConfig+: { defaults+: { unit: 'bytes' } } },
        )
      )
      .addRow(
        $.row('Partitions')
        .addPanel(
          $.timeseriesPanel('Partition lag (records)') +
          $.panelDescription(
            'Partition lag (records)',
            'Overview of the lag by partition in records.',
          ) +
          $.queryPanel(
            'max(tempo_ingest_group_partition_lag{%(job)s}) by (partition)' % { job: $.jobMatcher($._config.jobs.block_builder) }, '{{partition}}'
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
            'max(tempo_ingest_group_partition_lag_seconds{%(job)s}) by (partition)' % { job: $.jobMatcher($._config.jobs.block_builder) }, '{{partition}}'
          ) +
          $.stack
          +
          { fieldConfig+: { defaults+: { unit: 's' } } },
        )
      )
      .addRow(
        $.row('Consumption time')
        .addPanel(
          $.panel('Partition section duration (sec)') {
            type: 'heatmap',
          } +
          $.panelDescription(
            'Block builder partition section duration',
            'Overview of the partition section duration.',
          ) +
          $.queryPanel(
            'sum(rate(tempo_block_builder_process_partition_section_duration_seconds{%(job)s}[$__rate_interval]))  by (partition)' % { job: $.jobMatcher($._config.jobs.block_builder) }, '{{partition}}'
          ) {
            yaxes: $.yaxes('s'),
          } +
          $.stack
          +
          { fieldConfig+: { defaults+: { unit: 's' } } },
        )
        .addPanel(
          $.panel('Partition cycle duration (sec)') {
            type: 'heatmap',
          } +
          $.panelDescription(
            'Block builder partition cycle duration',
            'Overview of the partition cycle duration.',
          ) +
          $.queryPanel(
            'sum(rate(tempo_block_builder_consume_cycle_duration_seconds{%(job)s}[$__rate_interval]))' % { job: $.jobMatcher($._config.jobs.block_builder) }, 'cycle duration'
          ) {
            yaxes: $.yaxes('s'),
          } +
          $.stack
          +
          { fieldConfig+: { defaults+: { unit: 's' } } },
        )
      )

      .addRow(
        $.row('Resources')
        .addPanel(
          $.containerCPUUsagePanel('CPU', $._config.jobs.block_builder),
        )
        .addPanel(
          $.containerMemoryWorkingSetPanel('Memory (workingset)', $._config.jobs.block_builder),
        )
      ),
  },
}
