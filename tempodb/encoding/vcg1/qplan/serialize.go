package qplan

import (
	"time"

	"github.com/grafana/tempo/v3/pkg/sampling"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
)

func spanIDHex(b []byte) string  { return util.SpanIDToHexString(b) }
func traceIDHex(b []byte) string { return util.TraceIDToHexString(b) }

// spanBatchReader streams rows from a *Batch into a caller-owned *span without allocating
// per-span structs (used by spanIter for zero-alloc FetchSpans streaming).
type spanBatchReader struct {
	batch        *Batch
	spec         *traceQLSpec
	startMappers []traceql.IntervalMapper // per column index
	// Flat CSR index of semi-structured attrs per row index (2 allocations total, zero per-row slices).
	attrOff  []int     // len = n+1 (nil if no attrs)
	attrVals []attrVal // len = total attrs
}

func newSpanBatchReader(batch *Batch, spec *traceQLSpec) *spanBatchReader {
	n := batch.Len()
	r := &spanBatchReader{
		batch:        batch,
		spec:         spec,
		startMappers: make([]traceql.IntervalMapper, len(batch.Columns)),
	}
	totalAttrs := 0
	for ci := range batch.Columns {
		col := &batch.Columns[ci]
		f, ok := col.OutTag.(outField)
		if !ok {
			continue
		}
		if (col.Kind == SourceColumn || col.Kind == SourceDerivedParentID) && f.role == roleSpanStart && f.periodSec > 0 {
			r.startMappers[ci] = traceql.NewIntervalMapper(0, 0xF000000000000000, f.periodSec*uint64(time.Second), false)
		}
		if col.Kind == SourceAttribute || col.Kind == SourceRowMajor {
			totalAttrs += len(col.Attrs)
		}
	}
	if totalAttrs > 0 && n > 0 {
		counts := make([]int, n)
		for ci := range batch.Columns {
			col := &batch.Columns[ci]
			if col.Kind != SourceAttribute && col.Kind != SourceRowMajor {
				continue
			}
			for _, e := range col.Attrs {
				counts[e.RowIdx]++
			}
		}
		r.attrOff = make([]int, n+1)
		for i, c := range counts {
			r.attrOff[i+1] = r.attrOff[i] + c
		}
		r.attrVals = make([]attrVal, totalAttrs)
		cursor := make([]int, n)
		copy(cursor, r.attrOff[:n])
		for ci := range batch.Columns {
			col := &batch.Columns[ci]
			if col.Kind != SourceAttribute && col.Kind != SourceRowMajor {
				continue
			}
			f, ok := col.OutTag.(outField)
			if !ok {
				continue
			}
			for _, e := range col.Attrs {
				attr := f.attr
				if col.Kind == SourceRowMajor {
					attr = traceql.NewScopedAttribute(f.scope, false, e.Key)
				}
				pos := cursor[e.RowIdx]
				r.attrVals[pos] = attrVal{a: attr, s: staticFromAttributeEntry(e)}
				cursor[e.RowIdx] = pos + 1
			}
		}
	}
	return r
}

// fillRow populates sp with row i of r.batch, returning false when requireOne drops it.
func (r *spanBatchReader) fillRow(i int, sp *span, reset bool) bool {
	if reset {
		sp.id, sp.startTimeUnixNanos, sp.durationNanos = nil, 0, 0
		sp.nestedSetParent, sp.nestedSetLeft, sp.nestedSetRight = 0, 0, 0
		sp.spanAttrs = sp.spanAttrs[:0]
		sp.resourceAttrs = sp.resourceAttrs[:0]
		sp.traceAttrs = sp.traceAttrs[:0]
		sp.eventAttrs = sp.eventAttrs[:0]
		sp.linkAttrs = sp.linkAttrs[:0]
		sp.instrumentationAttrs = sp.instrumentationAttrs[:0]
		sp.row = r.batch.Rows[i]
		sp.trace = 0
	}
	for ci := range r.batch.Columns {
		col := &r.batch.Columns[ci]
		f, ok := col.OutTag.(outField)
		if !ok {
			continue
		}
		switch col.Kind {
		case SourceAncestorRow:
			if f.role == roleTraceRow && col.Vec != nil {
				sp.trace = uint32(col.Vec.Ints[i])
			}
		case SourceChildColumn:
			if col.ListVec == nil {
				continue
			}
			for j := col.ListOff[i]; j < col.ListOff[i+1]; j++ {
				if col.ListVec.Valid[j] {
					appendScopedAttr(sp, f.scope, attrVal{a: f.attr, s: staticForRole(f.role, col.ListVec, j)})
				}
			}
		case SourceColumn, SourceDerivedParentID:
			if col.Vec != nil && col.Vec.Valid[i] {
				applyScalarField(sp, f, col.Vec, i, r.startMappers[ci])
			}
		}
	}
	if r.attrOff != nil {
		for _, av := range r.attrVals[r.attrOff[i]:r.attrOff[i+1]] {
			appendScopedAttr(sp, av.a.Scope, av)
		}
	}
	for _, nf := range r.spec.notExistsAttrs {
		if _, ok := sp.AttributeFor(nf.attr); !ok {
			appendScopedAttr(sp, nf.scope, attrVal{a: nf.attr, s: traceql.NewStaticString("nil")})
		}
	}
	if reset && !r.spec.selectAll && r.spec.requireOne && sp.attributesMatched() == 0 {
		return false
	}
	return true
}

// serializeSpans is a pure, zero-I/O outer-layer serializer that translates a generic columnar
// *Batch into []*span by dispatching exclusively on each Column's opaque OutTag.
func serializeSpans(batch *Batch, spec *traceQLSpec, existing []*span) []*span {
	n := batch.Len()
	if n == 0 {
		return nil
	}
	spans := existing
	if spans == nil {
		spans = make([]*span, n)
		for i := 0; i < n; i++ {
			sp := getSpan()
			sp.row = batch.Rows[i]
			spans[i] = sp
		}
	}

	for ci := range batch.Columns {
		col := &batch.Columns[ci]
		f, ok := col.OutTag.(outField)
		if !ok {
			continue
		}
		switch col.Kind {
		case SourceAncestorRow:
			if f.role == roleTraceRow && col.Vec != nil {
				for i := 0; i < n; i++ {
					spans[i].trace = uint32(col.Vec.Ints[i])
				}
			}

		case SourceAttribute, SourceRowMajor:
			for _, e := range col.Attrs {
				attr := f.attr
				if col.Kind == SourceRowMajor {
					attr = traceql.NewScopedAttribute(f.scope, false, e.Key)
				}
				appendScopedAttr(spans[e.RowIdx], f.scope, attrVal{a: attr, s: staticFromAttributeEntry(e)})
			}

		case SourceChildColumn:
			if col.ListVec == nil {
				continue
			}
			for i := 0; i < n; i++ {
				for j := col.ListOff[i]; j < col.ListOff[i+1]; j++ {
					if !col.ListVec.Valid[j] {
						continue
					}
					appendScopedAttr(spans[i], f.scope, attrVal{a: f.attr, s: staticForRole(f.role, col.ListVec, j)})
				}
			}

		case SourceColumn, SourceDerivedParentID:
			if col.Vec == nil {
				continue
			}
			var startMapper traceql.IntervalMapper
			if f.role == roleSpanStart && f.periodSec > 0 {
				startMapper = traceql.NewIntervalMapper(0, 0xF000000000000000, f.periodSec*uint64(time.Second), false)
			}
			for i := 0; i < n; i++ {
				if !col.Vec.Valid[i] {
					continue
				}
				applyScalarField(spans[i], f, col.Vec, i, startMapper)
			}
		}
	}

	// Tempo's traceql OpNotExists evaluator expects absent attributes as StaticString("nil").
	for _, nf := range spec.notExistsAttrs {
		for _, sp := range spans {
			if _, ok := sp.AttributeFor(nf.attr); !ok {
				appendScopedAttr(sp, nf.scope, attrVal{a: nf.attr, s: traceql.NewStaticString("nil")})
			}
		}
	}

	if existing != nil || spec.selectAll || !spec.requireOne {
		return spans
	}
	kept := spans[:0]
	for _, sp := range spans {
		if sp.attributesMatched() == 0 {
			putSpan(sp)
			continue
		}
		kept = append(kept, sp)
	}
	return kept
}

// groupSpansToSpansets groups serialized spans by sp.trace into *traceql.Spanset objects
// and populates trace header fields directly from batch.Columns.
func groupSpansToSpansets(batch *Batch, spans []*span) []*traceql.Spanset {
	if len(spans) == 0 {
		return nil
	}
	rowIdx := make(map[uint32]int, batch.Len())
	for i, r := range batch.Rows {
		rowIdx[r] = i
	}
	var out []*traceql.Spanset
	var cur *traceql.Spanset
	curTr := ^uint32(0)
	for _, sp := range spans {
		if sp.trace != curTr {
			curTr = sp.trace
			cur = getSpanset()
			if idx, ok := rowIdx[sp.row]; ok {
				applyTraceHeaders(cur, batch, idx)
			}
			out = append(out, cur)
		}
		cur.Spans = append(cur.Spans, sp)
	}
	return out
}

// applyTraceHeaders populates empty trace-header fields on ss from batch.Columns at rowIdx.
func applyTraceHeaders(ss *traceql.Spanset, batch *Batch, idx int) {
	for ci := range batch.Columns {
		col := &batch.Columns[ci]
		f, ok := col.OutTag.(outField)
		if !ok {
			continue
		}
		switch f.role {
		case roleTraceID:
			if len(ss.TraceID) == 0 && col.Vec != nil && col.Vec.Valid[idx] {
				ss.TraceID = append([]byte(nil), col.Vec.Bytes[idx]...)
			}
		case roleTraceStart:
			if ss.StartTimeUnixNanos == 0 && col.Vec != nil && col.Vec.Valid[idx] {
				ss.StartTimeUnixNanos = uint64(col.Vec.Ints[idx])
			}
		case roleTraceDur:
			if ss.DurationNanos == 0 && col.Vec != nil && col.Vec.Valid[idx] {
				ss.DurationNanos = uint64(col.Vec.Ints[idx])
			}
		case roleRootSpan:
			if len(ss.RootSpanName) == 0 && col.Vec != nil && col.Vec.Valid[idx] {
				ss.RootSpanName = string(col.Vec.Bytes[idx])
			}
		case roleRootService:
			if len(ss.RootServiceName) == 0 && col.Vec != nil && col.Vec.Valid[idx] {
				ss.RootServiceName = string(col.Vec.Bytes[idx])
			}
		case roleServiceStats:
			if len(ss.ServiceStats) == 0 && idx < len(col.RowKey) {
				if st, ok := col.Stats[col.RowKey[idx]]; ok {
					ss.ServiceStats = st
				}
			}
		}
	}
}

func applyScalarField(sp *span, f outField, vec *ColumnVector, i int, startMapper traceql.IntervalMapper) {
	switch f.role {
	case roleSpanID:
		sp.id = append([]byte(nil), vec.Bytes[i]...)
		appendScopedAttr(sp, f.scope, attrVal{a: f.attr, s: traceql.NewStaticString(spanIDHex(vec.Bytes[i]))})
	case roleSpanStart:
		if startMapper != nil {
			sp.startTimeUnixNanos = startMapper.TimestampOf(int(uint32(vec.Ints[i])))
		} else {
			sp.startTimeUnixNanos = uint64(vec.Ints[i])
		}
	case roleDuration:
		sp.durationNanos = uint64(vec.Ints[i])
		appendScopedAttr(sp, f.scope, attrVal{a: f.attr, s: traceql.NewStaticDuration(time.Duration(vec.Ints[i]))})
	case roleNestedLeft:
		sp.nestedSetLeft = int32(vec.Ints[i])
		if f.explicit {
			appendScopedAttr(sp, f.scope, attrVal{a: f.attr, s: traceql.NewStaticInt(int(sp.nestedSetLeft))})
		}
	case roleNestedRight:
		sp.nestedSetRight = int32(vec.Ints[i])
		if f.explicit {
			appendScopedAttr(sp, f.scope, attrVal{a: f.attr, s: traceql.NewStaticInt(int(sp.nestedSetRight))})
		}
	case roleNestedParent:
		sp.nestedSetParent = int32(vec.Ints[i])
		if f.explicit {
			appendScopedAttr(sp, f.scope, attrVal{a: f.attr, s: traceql.NewStaticInt(int(sp.nestedSetParent))})
		}
	case roleTraceStart:
		// Header-only field (populated by applyTraceHeaders).
	default:
		appendScopedAttr(sp, f.scope, attrVal{a: f.attr, s: staticForRole(f.role, vec, i)})
	}
}

func staticForRole(role outRole, vec *ColumnVector, i int) traceql.Static {
	switch role {
	case roleParentID, roleLinkSpanID:
		return traceql.NewStaticString(spanIDHex(vec.Bytes[i]))
	case roleTraceID, roleLinkTraceID:
		return traceql.NewStaticString(traceIDHex(vec.Bytes[i]))
	case roleStatus:
		return traceql.NewStaticStatus(otlpStatusToTraceqlStatus(uint64(vec.Ints[i])))
	case roleKind:
		return traceql.NewStaticKind(otlpKindToTraceqlKind(uint64(vec.Ints[i])))
	case roleTraceDur, roleEventTime:
		return traceql.NewStaticDuration(time.Duration(vec.Ints[i]))
	case roleMultiplier:
		m := sampling.MultiplierFromTraceState(string(vec.Bytes[i]))
		if m <= 0 {
			m = 1.0
		}
		return traceql.NewStaticFloat(m)
	}
	switch vec.Phys {
	case cg.PhysInt32, cg.PhysInt64:
		return traceql.NewStaticInt(int(vec.Ints[i]))
	case cg.PhysDouble:
		return traceql.NewStaticFloat(vec.Floats[i])
	case cg.PhysBool:
		return traceql.NewStaticBool(vec.Bools[i])
	case cg.PhysBytes:
		return traceql.NewStaticString(string(vec.Bytes[i]))
	default:
		return traceql.NewStaticNil()
	}
}

func appendScopedAttr(sp *span, scope traceql.AttributeScope, av attrVal) {
	switch scope {
	case traceql.AttributeScopeTrace:
		sp.traceAttrs = append(sp.traceAttrs, av)
	case traceql.AttributeScopeResource:
		sp.resourceAttrs = append(sp.resourceAttrs, av)
	case traceql.AttributeScopeInstrumentation:
		sp.instrumentationAttrs = append(sp.instrumentationAttrs, av)
	case traceql.AttributeScopeEvent:
		sp.eventAttrs = append(sp.eventAttrs, av)
	case traceql.AttributeScopeLink:
		sp.linkAttrs = append(sp.linkAttrs, av)
	default:
		sp.spanAttrs = append(sp.spanAttrs, av)
	}
}
