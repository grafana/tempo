local grafana = import 'grafana-builder/grafana.libsonnet';
local utils = import 'mixin-utils/utils.libsonnet';

grafana +
(import 'databases.libsonnet') + {
  // Override the dashboard constructor to add:
  // - default tags,
  // - some links that propagate the selected cluster.
  // - disable auto refresh every 10 seconds
  dashboard(title)::
    super.dashboard(title) + {
      // addRowIf adds the row only when the condition holds.
      addRowIf(condition, row):: if condition then self.addRow(row) else self,

      addClusterSelectorTemplates()::
        local d = self {
          refresh: '',
          tags: ['tempo'],
          links: [
            {
              asDropdown: true,
              icon: 'external link',
              includeVars: true,
              keepTime: true,
              tags: ['tempo'],
              targetBlank: false,
              title: 'Tempo Dashboards',
              type: 'dashboards',
            },
          ],
        };

        d.addMultiTemplate('cluster', 'tempo_build_info', $._config.per_cluster_label, allValue=null)
        .addMultiTemplate('namespace', 'tempo_build_info{' + $._config.per_cluster_label + "=~'$cluster'}", 'namespace', allValue=null),
    },

  // Returns the URL of a given dashboard, keeping the current time range and variables.
  // The UID is the md5 of the filename, matching the dashboard's own uid, so it doesn't depend on tags.
  dashboardURL(filename)::
    // Grafana uses a <base> HTML set to the path defined in GF_SERVER_ROOT_URL, so relative
    // links (starting with ".") honor it. Due to a Grafana issue this works only when opened
    // in a new browser tab (target="_blank").
    './d/%(uid)s/%(slug)s?${__url_time_range}&${__all_variables}' % {
      uid: std.md5(filename),
      slug: std.strReplace(filename, '.json', ''),
    },

  jobMatcher(job)::
    $._config.per_cluster_label + '=~"$cluster", job=~"($namespace)' + $._config.namespace_selector_separator + '%s"' % job,

  podMatcher(pod)::
    $._config.per_cluster_label + '=~"$cluster", pod=~"' + '%s"' % pod,

  containerMatcher(container)::
    $._config.per_cluster_label + '=~"$cluster", container="' + '%s"' % container,

  queryPanel(queries, legends, legendLink=null)::
    super.queryPanel(queries, legends, legendLink) + {
      targets: [
        target {
          interval: '1m',
        }
        for target in super.targets
      ],
    },

  // lokiMetricsQueryPanel runs LogQL metric queries against the dashboard's $loki_datasource variable.
  lokiMetricsQueryPanel(queries, legends='', unit='short')::
    super.queryPanel(queries, legends) +
    {
      datasource: '${loki_datasource}',
      fieldConfig+: { defaults+: { unit: unit } },
    },

  panelDescription(title, description):: {
    description: |||
      ### %s
      %s
    ||| % [title, description],
  },


  // hiddenLegendQueryPanel is a standard query panel designed to handle a large number of series.  it hides the legend, doesn't fill the series and
  //  sorts the tooltip descending
  hiddenLegendQueryPanel(queries, legends, legendLink=null)::
    $.queryPanel(queries, legends, legendLink) +
    {
      legend: { show: false },
      fill: 0,
      tooltip: { sort: 2 },
    },

  qpsPanel(selector)::
    super.qpsPanel(selector) + {
      targets: [
        target {
          interval: '1m',
        }
        for target in super.targets
      ],
      fieldConfig+: {
        defaults+: {
          unit: 'ops',
        },
      },
    },

  panel(title):: $.timeseriesPanel(title),

  timeseriesPanel(title):: super.timeseriesPanel(title),

  // fork of grafana latency panel with additional_grouping added
  latencyPanel(metricName, selector, multiplier='1e3', additional_grouping=''):: {
    nullPointMode: 'null as zero',
    targets: [
      {
        expr: 'histogram_quantile(0.99, sum(rate(%s_bucket%s[$__rate_interval])) by (le,%s)) * %s' % [metricName, selector, additional_grouping, multiplier],
        format: 'time_series',
        intervalFactor: 2,
        legendFormat: '{{route}} 99th',
        refId: 'A',
        step: 10,
        interval: '1m',
      },
      {
        expr: 'histogram_quantile(0.50, sum(rate(%s_bucket%s[$__rate_interval])) by (le,%s)) * %s' % [metricName, selector, additional_grouping, multiplier],
        format: 'time_series',
        intervalFactor: 2,
        legendFormat: '{{route}} 50th',
        refId: 'B',
        step: 10,
        interval: '1m',
      },
      {
        expr: 'sum(rate(%s_sum%s[$__rate_interval])) by (%s) * %s / sum(rate(%s_count%s[$__rate_interval])) by (%s)' % [metricName, selector, additional_grouping, multiplier, metricName, selector, additional_grouping],
        format: 'time_series',
        intervalFactor: 2,
        legendFormat: '{{route}} Average',
        refId: 'C',
        step: 10,
        interval: '1m',
      },
    ],
    fieldConfig+: {
      defaults+: {
        unit: 'ms',
      },
    },
    yaxes: $.yaxes('ms'),
  },

  //
  // HPA/KEDA autoscaling rows for the Writes and Reads dashboards.
  //

  // autoscalingRow builds the "<title> - autoscaling" row for one of the
  // components defined in $._config.autoscaling, from the shared
  // grafana-databases-lib instance in databases.libsonnet.
  autoscalingRow(title, component)::
    local legacy = (import 'grafana-databases-lib/main.libsonnet').legacy;
    std.foldl(
      function(row, panel) row.addPanel(panel),
      legacy.rowPanels($._databases.autoscaling.rows[component]),
      grafana.row('%s - autoscaling' % title),
    ),

  namespaceMatcher()::
    $._config.per_cluster_label + '=~"$cluster", namespace=~"$namespace"',

  containerCPUUsagePanel(title, containerName)::
    $.timeseriesPanel(title) +
    $.queryPanel([
      'sum by(pod) (rate(container_cpu_usage_seconds_total{%s,container=~"%s"}[$__rate_interval]))' % [$.namespaceMatcher(), containerName],
      'min(container_spec_cpu_quota{%s,container=~"%s"} / container_spec_cpu_period{%s,container=~"%s"})' % [$.namespaceMatcher(), containerName, $.namespaceMatcher(), containerName],
      'min(kube_pod_container_resource_requests{%s,container=~"%s", resource="cpu"} > 0)' % [$.namespaceMatcher(), containerName],
    ], ['{{pod}}', 'limit', 'request']) +
    {
      seriesOverrides: [
        {
          alias: 'limit',
          color: '#E02F44',
          fill: 0,
        },
        {
          alias: 'request',
          color: '#FCE300',
          fill: 0,
        },
      ],
      fieldConfig+: { defaults+: { unit: 'cores' } },
    },

  containerMemoryWorkingSetPanel(title, containerName)::
    $.timeseriesPanel(title) +
    $.queryPanel([
      'sum by(pod) (container_memory_working_set_bytes{%s,container=~"%s"})' % [$.namespaceMatcher(), containerName],
      'min(container_spec_memory_limit_bytes{%s,container=~"%s"} > 0)' % [$.namespaceMatcher(), containerName],
      'min(kube_pod_container_resource_requests{%s,container=~"%s", resource="memory"} > 0)' % [$.namespaceMatcher(), containerName],
    ], ['{{pod}}', 'limit', 'request']) +
    {
      seriesOverrides: [
        {
          alias: 'limit',
          color: '#E02F44',
          fill: 0,
        },
        {
          alias: 'request',
          color: '#FCE300',
          fill: 0,
        },
      ],
      fieldConfig+: { defaults+: { unit: 'bytes' } },
      yaxes: $.yaxes('bytes'),
    },

  goHeapInUsePanel(title, job)::
    $.timeseriesPanel(title) +
    $.queryPanel('sum by(instance) (go_memstats_heap_inuse_bytes{%s})' % job, '{{instance}}') +
    {
      fieldConfig+: { defaults+: { unit: 'bytes' } },
      yaxes: $.yaxes('bytes'),
    },

  newStatPanel(queries, legends='', unit='percentunit', decimals=1, thresholds=[], instant=false, novalue='')::
    super.queryPanel(queries, legends) + {
      type: 'stat',
      targets: [
        target {
          instant: instant,
          interval: '',

          // Reset defaults from queryPanel().
          format: null,
          intervalFactor: null,
          step: null,
        }
        for target in super.targets
      ],
      fieldConfig: {
        defaults: {
          color: { mode: 'thresholds' },
          decimals: decimals,
          thresholds: {
            mode: 'absolute',
            steps: thresholds,
          },
          noValue: novalue,
          unit: unit,
        },
        overrides: [],
      },
    },

  barGauge(queries, legends='', thresholds=[], unit='short', min=null, max=null)::
    super.queryPanel(queries, legends) + {
      type: 'bargauge',
      targets: [
        target {
          // Reset defaults from queryPanel().
          format: null,
          intervalFactor: null,
          step: null,
        }
        for target in super.targets
      ],
      fieldConfig: {
        defaults: {
          color: { mode: 'thresholds' },
          mappings: [],
          max: max,
          min: min,
          thresholds: {
            mode: 'absolute',
            steps: thresholds,
          },
          unit: unit,
        },
      },
      options: {
        displayMode: 'basic',
        orientation: 'horizontal',
        reduceOptions: {
          calcs: ['lastNotNull'],
          fields: '',
          values: false,
        },
      },
    },

  stack:: super.stack + {
    fieldConfig+: {
      defaults+: {
        custom+: {
          stacking: {
            mode: 'normal',
          },
        },
      },
    },
  },

}
