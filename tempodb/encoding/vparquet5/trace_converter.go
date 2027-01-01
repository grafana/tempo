package vparquet5

import (
	"context"

	tempo_io "github.com/grafana/tempo/v3/pkg/io"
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

// CreateBlockFromRows is CreateBlock for rows that are already vParquet5 rows: each row from
// next (nil at the end) is written as it is, without the proto round trip, and row groups are
// cut as CreateBlock cuts them. Rows must be in trace-ID order and are not reused.
func CreateBlockFromRows(ctx context.Context, cfg *common.BlockConfig, meta *backend.BlockMeta, next func(context.Context) (*Trace, error), r backend.Reader, to backend.Writer) (*backend.BlockMeta, error) {
	s, newMeta := newStreamingBlock(ctx, cfg, meta, r, to, tempo_io.NewBufferedWriter)
	for {
		tr, err := next(ctx)
		if err != nil {
			return nil, err
		}
		if tr == nil {
			break
		}
		if err := s.Add(tr, 0, 0); err != nil {
			return nil, err
		}
		if s.EstimatedBufferedBytes() > cfg.RowGroupSizeBytes || s.RowGroupFull() {
			if _, err := s.Flush(); err != nil {
				return nil, err
			}
		}
	}
	if _, err := s.Complete(); err != nil {
		return nil, err
	}
	return newMeta, nil
}
