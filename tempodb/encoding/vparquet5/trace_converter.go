package vparquet5

import (
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

// TraceConverter converts OTLP traces to vParquet5 rows (computing nested-set indices,
// rounded timestamps, service stats, and root span/service names) without dedicated columns.
type TraceConverter struct {
	resourceMapping dedicatedColumnMapping
	spanMapping     dedicatedColumnMapping
	eventMapping    dedicatedColumnMapping
}

// NewTraceConverter returns a converter with no dedicated columns (all attributes remain in Attrs).
func NewTraceConverter() *TraceConverter {
	var empty backend.DedicatedColumns
	return &TraceConverter{
		resourceMapping: dedicatedColumnsToColumnMapping(empty, backend.DedicatedColumnScopeResource),
		spanMapping:     dedicatedColumnsToColumnMapping(empty, backend.DedicatedColumnScopeSpan),
		eventMapping:    dedicatedColumnsToColumnMapping(empty, backend.DedicatedColumnScopeEvent),
	}
}

// Convert converts trace into dst (reused when non-nil) and reports whether the trace is connected.
func (c *TraceConverter) Convert(id common.ID, trace *tempopb.Trace, dst *Trace) (*Trace, bool) {
	return traceToParquetWithMapping(id, trace, dst, c.resourceMapping, c.spanMapping, c.eventMapping)
}
