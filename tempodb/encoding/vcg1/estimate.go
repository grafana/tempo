package vcg1

import (
	tempoUtil "github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

// estimateProtoSize estimates the proto size of a *vparquet5.Trace (matching vParquet5's
// MaxBytesPerTrace and TraceWritten accounting).
const (
	nullCost         = 2
	attrLeaves       = 7
	linkLeaves       = 11
	statsLeaves      = 3
	scopeLeaves      = 11
	resBaseLeaves    = 9
	eventLeaves      = 3 + attrLeaves
	spanLeaves       = 20 + attrLeaves + eventLeaves + linkLeaves
	scopeSpansLeaves = scopeLeaves + spanLeaves + 1
	rsLeaves         = resBaseLeaves + scopeSpansLeaves
)

func bytesCost(n int) int { return 1 + n }

func strsCost(ss []string) int {
	if len(ss) == 0 {
		return nullCost
	}
	n := 0
	for _, s := range ss {
		n += bytesCost(len(s))
	}
	return n
}

func intsCost(xs []int64) int {
	if len(xs) == 0 {
		return nullCost
	}
	return 2 * len(xs)
}

func attrsCost(as []vparquet5.Attribute) int {
	if len(as) == 0 {
		return attrLeaves * nullCost
	}
	n := 0
	for i := range as {
		a := &as[i]
		n += bytesCost(len(a.Key)) + 2 + strsCost(a.Value) + intsCost(a.ValueInt)
		if len(a.ValueDouble) == 0 {
			n += nullCost
		} else {
			n += 2 * len(a.ValueDouble)
		}
		if len(a.ValueBool) == 0 {
			n += nullCost
		} else {
			n += 2 * len(a.ValueBool)
		}
		if a.ValueUnsupported == nil {
			n += nullCost
		} else {
			n += bytesCost(len(*a.ValueUnsupported))
		}
	}
	return n
}

func estimateProtoSize(tr *vparquet5.Trace) int {
	n := bytesCost(len(tr.TraceID)) + bytesCost(len(tr.TraceIDText)) + 3*2 +
		bytesCost(len(tr.RootServiceName)) + bytesCost(len(tr.RootSpanName))
	if len(tr.ServiceStats) == 0 {
		n += statsLeaves * nullCost
	}
	for i := range tr.ServiceStats {
		n += bytesCost(len(tr.ServiceStats[i].ServiceName)) + 2 + 2
	}
	if len(tr.ResourceSpans) == 0 {
		return n + rsLeaves*nullCost
	}
	for i := range tr.ResourceSpans {
		rs := &tr.ResourceSpans[i]
		n += bytesCost(len(rs.Resource.ServiceName)) + attrsCost(rs.Resource.Attrs) + 2
		if len(rs.ScopeSpans) == 0 {
			n += scopeSpansLeaves * nullCost
			continue
		}
		for j := range rs.ScopeSpans {
			ss := &rs.ScopeSpans[j]
			n += bytesCost(len(ss.Scope.Name)) + bytesCost(len(ss.Scope.Version)) + attrsCost(ss.Scope.Attrs) + 2 + 2
			if len(ss.Spans) == 0 {
				n += spanLeaves * nullCost
				continue
			}
			for k := range ss.Spans {
				n += spanCost(&ss.Spans[k])
			}
		}
	}
	return n
}

func spanCost(s *vparquet5.Span) int {
	n := bytesCost(len(s.SpanID)) + bytesCost(len(s.ParentSpanID)) + bytesCost(len(s.Name)) +
		bytesCost(len(s.TraceState)) + bytesCost(len(s.StatusMessage)) + 8*2 + 3*2 + 4*2
	n += attrsCost(s.Attrs)
	if len(s.Events) == 0 {
		n += eventLeaves * nullCost
	}
	for i := range s.Events {
		ev := &s.Events[i]
		n += 2 + bytesCost(len(ev.Name)) + attrsCost(ev.Attrs) + 2
	}
	if len(s.Links) == 0 {
		n += linkLeaves * nullCost
	}
	for i := range s.Links {
		l := &s.Links[i]
		n += bytesCost(len(l.TraceID)) + bytesCost(len(l.SpanID)) + bytesCost(len(l.TraceState)) + attrsCost(l.Attrs) + 2
	}
	return n
}

func countSpans(tr *vparquet5.Trace) (traceID, rootSpanName, rootServiceName string, spans int) {
	if len(tr.ResourceSpans) == 0 {
		spans = 1
	}
	for i := range tr.ResourceSpans {
		rs := &tr.ResourceSpans[i]
		if len(rs.ScopeSpans) == 0 {
			spans++
		}
		for j := range rs.ScopeSpans {
			spans += max(1, len(rs.ScopeSpans[j].Spans))
		}
	}
	return tempoUtil.TraceIDToHexString(tr.TraceID), tr.RootSpanName, tr.RootServiceName, spans
}
