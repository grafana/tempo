package vparquet4

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	v1_common "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	v1_resource "github.com/grafana/tempo/v3/pkg/tempopb/resource/v1"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

// TestAllArrayColumns checks that allArrayColumns holds exactly the value columns of the generic
// attributes of every scope, and no key or other column.
func TestAllArrayColumns(t *testing.T) {
	valueColumn := regexp.MustCompile(`\.Attrs\.list\.element\.Value(Int|Double|Bool)?\.list\.element$`)
	want := map[string]struct{}{}
	for _, path := range parquet.SchemaOf(new(Trace)).Columns() {
		if p := strings.Join(path, "."); valueColumn.MatchString(p) {
			want[p] = struct{}{}
		}
	}
	require.Len(t, want, 20)
	require.Equal(t, want, allArrayColumns)
}

// TestFetchArrayFetch checks that Fetch returns the whole array of an attribute in every scope when one
// element matches and array fetch is on, and only the matching elements when it is off. Each scope has
// its own array, so values that leak between scopes show.
func TestFetchArrayFetch(t *testing.T) {
	arrays := []struct {
		scope  traceql.AttributeScope
		values []string
	}{
		{traceql.AttributeScopeResource, []string{"a", "b"}},
		{traceql.AttributeScopeInstrumentation, []string{"b", "c"}},
		{traceql.AttributeScopeSpan, []string{"a", "b", "c"}},
		{traceql.AttributeScopeEvent, []string{"b", "d"}},
		{traceql.AttributeScopeLink, []string{"b", "e"}},
	}
	tags := func(scope traceql.AttributeScope) []*v1_common.KeyValue {
		arr := &v1_common.ArrayValue{}
		for _, a := range arrays {
			if a.scope != scope {
				continue
			}
			for _, v := range a.values {
				arr.Values = append(arr.Values, &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: v}})
			}
		}
		return []*v1_common.KeyValue{{Key: "tags", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_ArrayValue{ArrayValue: arr}}}}
	}
	id := test.ValidTraceID(nil)
	tr := &tempopb.Trace{ResourceSpans: []*v1.ResourceSpans{{
		Resource: &v1_resource.Resource{Attributes: tags(traceql.AttributeScopeResource)},
		ScopeSpans: []*v1.ScopeSpans{{
			Scope: &v1_common.InstrumentationScope{Name: "scope", Attributes: tags(traceql.AttributeScopeInstrumentation)},
			Spans: []*v1.Span{{
				TraceId:           id,
				SpanId:            []byte{0, 0, 0, 0, 0, 0, 0, 1},
				Name:              "A",
				StartTimeUnixNano: 1000,
				EndTimeUnixNano:   2000,
				Attributes:        tags(traceql.AttributeScopeSpan),
				Events:            []*v1.Span_Event{{Name: "ev", TimeUnixNano: 1001, Attributes: tags(traceql.AttributeScopeEvent)}},
				Links:             []*v1.Span_Link{{TraceId: id, SpanId: []byte{0, 0, 0, 0, 0, 0, 0, 2}, Attributes: tags(traceql.AttributeScopeLink)}},
			}},
		}},
	}}}
	pt, _ := traceToParquet(&backend.BlockMeta{}, id, tr, nil)
	block := makeBackendBlockWithTraces(t, []*Trace{pt})

	for _, a := range arrays {
		attr := traceql.NewScopedAttribute(a.scope, false, "tags")
		for _, arrayFetch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/array_fetch=%t", attr, arrayFetch), func(t *testing.T) {
				want := traceql.NewStaticString("b")
				if arrayFetch {
					want = traceql.NewStaticStringArray(a.values)
				}
				req := traceql.FetchSpansRequest{
					Conditions: []traceql.Condition{{Attribute: attr, Op: traceql.OpEqual, Operands: traceql.Operands{traceql.NewStaticString("b")}}},
					ArrayFetch: arrayFetch,
				}
				resp, err := block.Fetch(t.Context(), req, common.DefaultSearchOptions())
				require.NoError(t, err)
				defer resp.Results.Close()

				ss, err := resp.Results.Next(t.Context())
				require.NoError(t, err)
				require.NotNil(t, ss)
				require.Len(t, ss.Spans, 1)
				got, ok := ss.Spans[0].AttributeFor(attr)
				require.True(t, ok)
				require.Equal(t, want, got)
			})
		}
	}
}
