package vparquet5

import (
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

// newTraceSimilarity returns the stored columns for r. The columns cannot be
// null, so empty and unavailable results are stored as zeros. A computed
// fingerprint always has at least one shingle, so a stored ShingleCount of 0
// means the trace has no fingerprint.
func newTraceSimilarity(r tracefingerprint.Result) TraceSimilarity {
	if r.Status != tracefingerprint.StatusComputed {
		return TraceSimilarity{}
	}
	return TraceSimilarity{Signature: r.Fingerprint, ShingleCount: r.ShingleCount}
}

const similaritySize = tracefingerprint.Size + 4 // signature and uint32 shingle count

// estimatedSimilarityBytes returns how much the Similarity columns add to the
// size estimate of a trace written for meta. A computed fingerprint is random
// and does not compress, so it counts at full size rather than the 1 byte per
// 20 used for other values. Unsigned blocks omit the columns.
func estimatedSimilarityBytes(meta *backend.BlockMeta) int {
	if meta.Options[TraceSignatureVersionOption] != TraceSignatureVersionV1 {
		return 0
	}
	return similaritySize
}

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
		if a.Key != LabelServiceName || a.IsArray {
			continue
		}
		if len(a.Value) > 0 {
			return &a.Value[0]
		}
		if a.ValueUnsupported != nil {
			if name := fallbackServiceName(*a); name != nil {
				return name
			}
		}
	}
	return nil
}

// Decode only the exceptional attribute, preserving the reader's type precedence
// and the distinction between an empty string and a non-string value.
func fallbackServiceName(attr Attribute) *string {
	attrs := parquetToProtoAttrs([]Attribute{attr})
	if len(attrs) == 0 {
		return nil
	}
	if s, ok := attrs[0].Value.GetValue().(*v1.AnyValue_StringValue); ok {
		return &s.StringValue
	}
	return nil
}
