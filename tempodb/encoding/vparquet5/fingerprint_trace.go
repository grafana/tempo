package vparquet5

import (
	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

type parquetSpan struct{ span *Span }

func (s parquetSpan) ID() []byte       { return s.span.SpanID }
func (s parquetSpan) ParentID() []byte { return s.span.ParentSpanID }
func (s parquetSpan) Name() string     { return s.span.Name }
func (s parquetSpan) Kind() int32      { return int32(s.span.Kind) }

func fingerprintParquetTrace(f *tracefingerprint.Fingerprinter, tr *Trace, resourceColumns dedicatedColumnMapping) tracefingerprint.Result {
	f.Reset()
	serviceColumn, _ := resourceColumns.get(LabelServiceName)
	for i := range tr.ResourceSpans {
		rs := &tr.ResourceSpans[i]
		service := fingerprintServiceName(&rs.Resource, serviceColumn)
		for j := range rs.ScopeSpans {
			spans := rs.ScopeSpans[j].Spans
			for k := range spans {
				f.AddSpan(parquetSpan{&spans[k]}, service)
			}
		}
	}
	return f.Result()
}

// The last string wins in ParquetTraceToTempopbTrace's attribute order.
// A singleton dedicated column reads as a string, unlike a generic array.
func fingerprintServiceName(r *Resource, column dedicatedColumn) *string {
	if r.ServiceName != "" {
		return &r.ServiceName
	}
	if column.Type == backend.DedicatedColumnTypeString {
		if values := r.DedicatedAttributes.stringValues(column.ColumnIndex); len(values) == 1 {
			return &values[0]
		}
	}
	for i := len(r.Attrs) - 1; i >= 0; i-- {
		a := &r.Attrs[i]
		if a.Key == LabelServiceName && !a.IsArray && len(a.Value) > 0 {
			return &a.Value[0]
		}
	}
	return nil
}
