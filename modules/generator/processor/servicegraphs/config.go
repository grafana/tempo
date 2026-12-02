package servicegraphs

import (
	"flag"
	"time"

	"github.com/grafana/tempo/v3/modules/generator/registry"
	"github.com/grafana/tempo/v3/modules/generator/validation"
	"github.com/grafana/tempo/v3/pkg/sharedconfig"
	filterconfig "github.com/grafana/tempo/v3/pkg/spanfilter/config"
	"github.com/prometheus/client_golang/prometheus"
	semconv "go.opentelemetry.io/otel/semconv/v1.25.0"
	semconvnew "go.opentelemetry.io/otel/semconv/v1.34.0"
)

type Config struct {
	// Wait is the value to wait for an edge to be completed
	Wait time.Duration `yaml:"wait"`
	// MaxItems bounds cached edges in strict client/server matching.
	MaxItems int `yaml:"max_items"`

	// MaxSpans bounds cached spans of all kinds when edge storage is enabled.
	// Size this independently of MaxItems using span rate and the wait window.
	MaxSpans int `yaml:"max_spans"`

	// Workers is the amount of workers that will be used to process the edges
	Workers int `yaml:"workers"`

	// Buckets for latency histogram in seconds.
	HistogramBuckets []float64 `yaml:"histogram_buckets"`

	// The histogram mode to select.
	HistogramOverride registry.HistogramMode `yaml:"-"`

	// Additional dimensions (labels) to be added to the metric along with the default ones.
	// If client and server spans have the same attribute and EnableClientServerPrefix is not enabled,
	// behaviour is undetermined (either value could get used)
	Dimensions []string `yaml:"dimensions"`

	// If enabled, additional dimensions (labels) will be prefixed with either
	// "client_" or "server_" depending on the span kind. Up to two labels will be added
	// per dimension.
	EnableClientServerPrefix bool `yaml:"enable_client_server_prefix"`

	// EnableServiceGraphEdgeStorage persists uncollapsed span relationships in trace blocks
	// and enables metrics matching across all span kinds. Disabled by default; increases
	// memory and disk usage.
	// MaxSpans limits cached spans. Metrics settle as endpoint wait windows expire,
	// allowing shared IDs to arrive in either order without cutting off newer spans.
	EnableServiceGraphEdgeStorage bool `yaml:"enable_service_graph_edge_storage"`

	// BypassServices lists exact service names for visualization. It never removes
	// spans, stored edges, or generated metrics.
	BypassServices []string `yaml:"bypass_services"`

	// BypassServiceRegex adds Go regular expressions to the exact-name bypass list.
	// Expressions use substring matching; use ^ and $ to match a whole service name.
	// This is presentation metadata and never filters stored relationships.
	BypassServiceRegex []string `yaml:"bypass_service_regex"`

	// If enabled another histogram will be produced for interactions over messaging systems middlewares
	EnableMessagingSystemLatencyHistogram bool `yaml:"enable_messaging_system_latency_histogram"`

	// PeerAttributes are attributes that will be used to create a peer edge
	// Attributes are searched in the order they are provided
	PeerAttributes []string `yaml:"peer_attributes"`

	// If enabled attribute value will be used for metric calculation
	SpanMultiplierKey string `yaml:"span_multiplier_key"`

	// EnableTraceStateSpanMultiplier enables extracting span multiplier from W3C tracestate
	// OTel probability sampling threshold (ot=th:<hex>) instead of a span attribute.
	EnableTraceStateSpanMultiplier bool `yaml:"enable_tracestate_span_multiplier"`

	// EnableVirtualNodeLabel enables additional labels for uninstrumented services
	EnableVirtualNodeLabel bool `yaml:"enable_virtual_node_label"`

	// DatabaseNameAttributes the list of attribute names used to identify the database name from span attributes.
	DatabaseNameAttributes []string `yaml:"database_name_attributes"`

	// FilterPolicies is a list of policies that will be applied to spans for inclusion or exclusion.
	FilterPolicies []filterconfig.FilterPolicy `yaml:"filter_policies"`

	// Subprocessor options for this Processor include Request, Latency, ConnectionInfo
	// These are metrics categories that exist under the umbrella of Service Graphs.
	// Bare "service-graphs" enables Request and Latency for backwards compatibility;
	// ConnectionInfo is opt-in via the "service-graphs-connection-info" sub-name.
	Subprocessors map[Subprocessor]bool `yaml:"-"`
}

// Validate checks the config of an enabled service-graphs processor.
func (cfg *Config) Validate() error {
	if err := sharedconfig.ValidateServiceGraphPresentation(cfg.BypassServices, cfg.BypassServiceRegex); err != nil {
		return err
	}
	if err := validation.ValidateServiceGraphsMaxItems(cfg.MaxItems); err != nil {
		return err
	}
	if cfg.EnableServiceGraphEdgeStorage {
		return validation.ValidateServiceGraphsMaxSpans(cfg.MaxSpans)
	}
	return nil
}

func (cfg *Config) RegisterFlagsAndApplyDefaults(string, *flag.FlagSet) {
	cfg.Wait = 10 * time.Second
	cfg.MaxItems = 10_000
	cfg.MaxSpans = 100_000
	cfg.Workers = 10
	// TODO: Revisit this default value.
	cfg.HistogramBuckets = prometheus.ExponentialBuckets(0.1, 2, 8)
	cfg.HistogramOverride = registry.HistogramModeClassic

	peerAttr := make([]string, 0, len(defaultPeerAttributes))
	for _, attr := range defaultPeerAttributes {
		peerAttr = append(peerAttr, string(attr))
	}
	cfg.PeerAttributes = peerAttr

	cfg.EnableMessagingSystemLatencyHistogram = false
	cfg.EnableServiceGraphEdgeStorage = false

	// Searched in order, first match wins. db.namespace and db.name identify the
	// database itself (for example "mydb"), so they are preferred over db.system
	// and db.system.name, which only identify the DBMS product (for example
	// "postgresql"). Within that second pair, db.system was renamed to
	// db.system.name in semconv v1.30.0 and is kept first, so spans that still
	// emit the older key resolve to the name they do today.
	cfg.DatabaseNameAttributes = []string{
		string(semconvnew.DBNamespaceKey),
		string(semconv.DBNameKey),
		string(semconv.DBSystemKey),
		string(semconvnew.DBSystemNameKey),
	}

	// Request and Latency are on for backwards compatibility with the bare "service-graphs"
	// processor. ConnectionInfo is omitted (absent map key reads as false) so it stays opt-in.
	cfg.Subprocessors = make(map[Subprocessor]bool)
	cfg.Subprocessors[Request] = true
	cfg.Subprocessors[Latency] = true
}
