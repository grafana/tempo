package vparquet5

import (
	"testing"

	v1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/stretchr/testify/require"
)

func TestAttributeIndexExtractStoredTrace(t *testing.T) {
	unsupported := `{"kvlistValue":{}}`
	trace := &Trace{ResourceSpans: []ResourceSpans{{
		Resource: Resource{
			ServiceName: "checkout",
			Attrs: []Attribute{
				{Key: "string", Value: []string{"one"}},
				{Key: "array", IsArray: true, ValueInt: []int64{2, 3}},
				{Key: "empty", IsArray: true},
				{Key: "unsupported", ValueUnsupported: &unsupported},
				{Key: "repeated", Value: []string{"first"}},
				{Key: "repeated", ValueBool: []bool{true}},
			},
			DedicatedAttributes: DedicatedAttributes{String01: []string{"default", "east"}},
		},
		ScopeSpans: []ScopeSpans{{
			Scope: InstrumentationScope{Attrs: []Attribute{{Key: "scope", ValueDouble: []float64{1.5}}}},
			Spans: []Span{{
				Attrs: []Attribute{{Key: "span", Value: []string{"value"}}},
				Events: []Event{{
					Attrs:               []Attribute{{Key: "event", ValueInt: []int64{4}}},
					DedicatedAttributes: DedicatedAttributes{Int01: []int64{5, 6}},
				}},
				Links: []Link{{Attrs: []Attribute{{Key: "link", ValueBool: []bool{false}}}}},
			}},
		}},
	}}}

	extractor := newAttributeIndexExtractor(backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeResource, Type: backend.DedicatedColumnTypeString, Name: "deployment"},
		{Scope: backend.DedicatedColumnScopeEvent, Type: backend.DedicatedColumnTypeInt, Name: "event.code"},
	})
	buffers := newAttributeIndexBuffers()
	require.NoError(t, extractor.addTrace(trace, 0, buffers))

	entries := collectAttributeIndexEntries(buffers)
	require.Len(t, entries, 16)

	matchingEntries := func(scope attributeIndexScope, key string, valueType attributeIndexValueType, column bool) []attributeIndexEntry {
		t.Helper()
		var matched []attributeIndexEntry
		for _, entry := range entries {
			if entry.scope == scope && entry.key == key && entry.valueType == valueType && entry.column == column {
				matched = append(matched, entry)
			}
		}
		require.NotEmpty(t, matched, "entry not found: scope=%v key=%q type=%v column=%t", scope, key, valueType, column)
		return matched
	}

	require.Equal(t, "checkout", matchingEntries(attributeIndexScopeResource, "service.name", attributeIndexString, true)[0].stringValue)
	require.Equal(t, "one", matchingEntries(attributeIndexScopeResource, "string", attributeIndexString, false)[0].stringValue)
	arrayEntries := matchingEntries(attributeIndexScopeResource, "array", attributeIndexInt, false)
	require.Len(t, arrayEntries, 2)
	require.Equal(t, int64(2), arrayEntries[0].intValue)
	require.Equal(t, int64(3), arrayEntries[1].intValue)
	matchingEntries(attributeIndexScopeResource, "empty", attributeIndexPresence, false)
	matchingEntries(attributeIndexScopeResource, "unsupported", attributeIndexPresence, false)
	require.Equal(t, "first", matchingEntries(attributeIndexScopeResource, "repeated", attributeIndexString, false)[0].stringValue)
	require.True(t, matchingEntries(attributeIndexScopeResource, "repeated", attributeIndexBool, false)[0].boolValue)
	deploymentEntries := matchingEntries(attributeIndexScopeResource, "deployment", attributeIndexString, true)
	require.Len(t, deploymentEntries, 2)
	require.Equal(t, "default", deploymentEntries[0].stringValue)
	require.Equal(t, "east", deploymentEntries[1].stringValue)
	require.Equal(t, 1.5, matchingEntries(attributeIndexScopeInstrumentation, "scope", attributeIndexDouble, false)[0].doubleValue)
	matchingEntries(attributeIndexScopeSpan, "span", attributeIndexString, false)
	require.Equal(t, int64(4), matchingEntries(attributeIndexScopeEvent, "event", attributeIndexInt, false)[0].intValue)
	eventCodeEntries := matchingEntries(attributeIndexScopeEvent, "event.code", attributeIndexInt, true)
	require.Len(t, eventCodeEntries, 2)
	require.Equal(t, int64(5), eventCodeEntries[0].intValue)
	require.Equal(t, int64(6), eventCodeEntries[1].intValue)
	require.False(t, matchingEntries(attributeIndexScopeLink, "link", attributeIndexBool, false)[0].boolValue)
}

func TestAttributeIndexRejectsInvalidStoredAttribute(t *testing.T) {
	extractor := newAttributeIndexExtractor(nil)
	buffers := newAttributeIndexBuffers()
	trace := &Trace{ResourceSpans: []ResourceSpans{{Resource: Resource{Attrs: []Attribute{{Key: "broken", Value: []string{"string"}, ValueInt: []int64{1}}}}}}}
	require.ErrorContains(t, extractor.addTrace(trace, 0, buffers), "multiple typed values")
}

func collectAttributeIndexEntries(buffers *attributeIndexBuffers) []attributeIndexEntry {
	var entries []attributeIndexEntry
	for scope := range attributeIndexScopeCount {
		entries = append(entries, buffers[scope].entries...)
	}
	return entries
}

func TestAttributeIndexAnyValueColumnEntries(t *testing.T) {
	entries := attributeIndexEntriesForColumnValue(attributeIndexScopeSpan, "key", &v1.AnyValue{Value: &v1.AnyValue_ArrayValue{ArrayValue: &v1.ArrayValue{Values: []*v1.AnyValue{
		{Value: &v1.AnyValue_StringValue{StringValue: "a"}},
		{Value: &v1.AnyValue_StringValue{StringValue: "b"}},
	}}}})
	require.Len(t, entries, 2)
	require.Equal(t, "a", entries[0].stringValue)
	require.Equal(t, "b", entries[1].stringValue)
	require.True(t, entries[0].column)
}
