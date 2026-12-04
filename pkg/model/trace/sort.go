package trace

import (
	"bytes"
	"cmp"
	"slices"
	"strings"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	commonv1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
)

// SortTrace deeply sorts a *tempopb.Trace. All scopes, spans, events, etc are sorted by
// data intrinsic like timestamp or id.
func SortTrace(t *tempopb.Trace) {
	// Sort bottom up by span start times
	for _, b := range t.ResourceSpans {
		for _, ss := range b.ScopeSpans {
			for _, span := range ss.Spans {
				slices.SortFunc(span.Events, compareEvents)
				slices.SortFunc(span.Links, compareLinks)
			}
			slices.SortFunc(ss.Spans, compareSpans)
		}
		slices.SortFunc(b.ScopeSpans, compareScopeSpans)
	}
	slices.SortFunc(t.ResourceSpans, compareBatches)
}

// SortTraceAndAttributes sorts a *tempopb.Trace like SortTrace, but also
// sorts all resource and span attributes by name.
func SortTraceAndAttributes(t *tempopb.Trace) {
	SortTrace(t)
	for _, b := range t.ResourceSpans {
		if res := b.Resource; res != nil {
			slices.SortFunc(res.Attributes, compareKeyValues)
		}
		for _, ss := range b.ScopeSpans {
			if ss.Scope != nil {
				slices.SortFunc(ss.Scope.Attributes, compareKeyValues)
			}
			for _, span := range ss.Spans {
				slices.SortFunc(span.Attributes, compareKeyValues)
				for _, event := range span.Events {
					slices.SortFunc(event.Attributes, compareKeyValues)
				}
				for _, link := range span.Links {
					slices.SortFunc(link.Attributes, compareKeyValues)
				}
			}
		}
	}
}

func compareBatches(a, b *v1.ResourceSpans) int {
	if len(a.ScopeSpans) > 0 && len(b.ScopeSpans) > 0 {
		return compareScopeSpans(a.ScopeSpans[0], b.ScopeSpans[0])
	}
	return 0
}

func compareScopeSpans(a, b *v1.ScopeSpans) int {
	if len(a.Spans) > 0 && len(b.Spans) > 0 {
		return compareSpans(a.Spans[0], b.Spans[0])
	}
	return 0
}

func compareSpans(a, b *v1.Span) int {
	// Sort by start time, then id
	if c := cmp.Compare(a.StartTimeUnixNano, b.StartTimeUnixNano); c != 0 {
		return c
	}
	return bytes.Compare(a.SpanId, b.SpanId)
}

func compareEvents(a, b *v1.Span_Event) int {
	if c := cmp.Compare(a.TimeUnixNano, b.TimeUnixNano); c != 0 {
		return c
	}
	return strings.Compare(a.Name, b.Name)
}

func compareLinks(a, b *v1.Span_Link) int {
	if c := bytes.Compare(a.TraceId, b.TraceId); c != 0 {
		return c
	}
	return bytes.Compare(a.SpanId, b.SpanId)
}

func compareKeyValues(a, b *commonv1.KeyValue) int {
	return strings.Compare(a.Key, b.Key)
}
