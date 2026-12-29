package tracefilter

import (
	"testing"

	"github.com/stretchr/testify/require"

	commonv1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	tracev1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/traceql"
)

// TestBoundIntrinsicForCoversCompileAllowlist catches drift between the compile allowlist and
// boundIntrinsicFor's switch in CI, before the switch's unreachable panic can fire in production.
func TestBoundIntrinsicForCoversCompileAllowlist(t *testing.T) {
	span := &tracev1.Span{
		SpanId:       []byte{1},
		ParentSpanId: []byte{2},
		Name:         "s",
		Status:       &tracev1.Status{Code: tracev1.Status_STATUS_CODE_OK, Message: "ok"},
	}
	scope := &commonv1.InstrumentationScope{Name: "lib", Version: "v1"}
	event := &tracev1.Span_Event{Name: "e"}
	link := &tracev1.Span_Link{TraceId: []byte{3}, SpanId: []byte{4}}

	for _, ic := range traceql.MatchSpansSupportedIntrinsics() {
		_, ok := boundIntrinsicFor(span, scope, event, link, ic)
		require.True(t, ok, "intrinsic %s is allowlisted but not resolved by boundIntrinsicFor", ic)
	}
}

func TestExpandSpanBindingsCapsFanout(t *testing.T) {
	// events x links beyond maxBindingsPerSpan must truncate, not allocate unbounded or panic.
	span := &tracev1.Span{SpanId: []byte{1}}
	for range 1000 {
		span.Events = append(span.Events, &tracev1.Span_Event{})
	}
	for range 101 {
		span.Links = append(span.Links, &tracev1.Span_Link{})
	}

	got, truncated := expandSpanBindings(nil, span, nil, nil, true)
	require.Len(t, got, maxBindingsPerSpan)
	require.True(t, truncated, "fan-out beyond the cap must report truncation")
}

func TestExpandSpanBindingsSkipsFanoutWithoutElementFilter(t *testing.T) {
	// a filter that reads no event/link scope gets one binding per span, not the event x link product.
	span := &tracev1.Span{SpanId: []byte{1}}
	span.Events = append(span.Events, &tracev1.Span_Event{}, &tracev1.Span_Event{})
	span.Links = append(span.Links, &tracev1.Span_Link{})

	got, truncated := expandSpanBindings(nil, span, nil, nil, false)
	require.Len(t, got, 1)
	require.False(t, truncated)
}
