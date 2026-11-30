package vparquet5

import (
	"math"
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

	requireEntry := func(scope attributeIndexScope, key string, valueType attributeIndexValueType, owner uint32, attrIndex int32, element uint32, column bool) attributeIndexEntry {
		t.Helper()
		for _, entry := range entries {
			if entry.scope == scope && entry.key == key && entry.valueType == valueType && entry.owner == owner && entry.attributeIndex == attrIndex && entry.elementIndex == element && entry.column == column {
				return entry
			}
		}
		t.Fatalf("entry not found: scope=%v key=%q type=%v owner=%d attr=%d element=%d column=%t", scope, key, valueType, owner, attrIndex, element, column)
		return attributeIndexEntry{}
	}

	require.Equal(t, "checkout", requireEntry(attributeIndexScopeResource, "service.name", attributeIndexString, 0, attributeIndexColumn, 0, true).stringValue)
	require.Equal(t, "one", requireEntry(attributeIndexScopeResource, "string", attributeIndexString, 0, 0, 0, false).stringValue)
	require.Equal(t, int64(2), requireEntry(attributeIndexScopeResource, "array", attributeIndexInt, 0, 1, 0, false).intValue)
	require.Equal(t, int64(3), requireEntry(attributeIndexScopeResource, "array", attributeIndexInt, 0, 1, 1, false).intValue)
	requireEntry(attributeIndexScopeResource, "empty", attributeIndexPresence, 0, 2, 0, false)
	requireEntry(attributeIndexScopeResource, "unsupported", attributeIndexPresence, 0, 3, 0, false)
	require.Equal(t, "first", requireEntry(attributeIndexScopeResource, "repeated", attributeIndexString, 0, 4, 0, false).stringValue)
	require.True(t, requireEntry(attributeIndexScopeResource, "repeated", attributeIndexBool, 0, 5, 0, false).boolValue)
	require.Equal(t, "default", requireEntry(attributeIndexScopeResource, "deployment", attributeIndexString, 0, attributeIndexColumn, 0, true).stringValue)
	require.Equal(t, "east", requireEntry(attributeIndexScopeResource, "deployment", attributeIndexString, 0, attributeIndexColumn, 1, true).stringValue)
	require.Equal(t, 1.5, requireEntry(attributeIndexScopeInstrumentation, "scope", attributeIndexDouble, 0, 0, 0, false).doubleValue)
	requireEntry(attributeIndexScopeSpan, "span", attributeIndexString, 0, 0, 0, false)
	require.Equal(t, int64(4), requireEntry(attributeIndexScopeEvent, "event", attributeIndexInt, 0, 0, 0, false).intValue)
	require.Equal(t, int64(5), requireEntry(attributeIndexScopeEvent, "event.code", attributeIndexInt, 0, attributeIndexColumn, 0, true).intValue)
	require.Equal(t, int64(6), requireEntry(attributeIndexScopeEvent, "event.code", attributeIndexInt, 0, attributeIndexColumn, 1, true).intValue)
	require.False(t, requireEntry(attributeIndexScopeLink, "link", attributeIndexBool, 0, 0, 0, false).boolValue)
}

func TestAttributeIndexExtractMultipleOwners(t *testing.T) {
	trace := &Trace{ResourceSpans: []ResourceSpans{
		{ScopeSpans: []ScopeSpans{{Spans: []Span{{}, {}}}}},
		{ScopeSpans: []ScopeSpans{{}, {Spans: []Span{{}}}}},
	}}
	extractor := newAttributeIndexExtractor(nil)
	buffers := newAttributeIndexBuffers()
	require.NoError(t, extractor.addTrace(trace, 0, buffers))
	require.Equal(t, [attributeIndexScopeCount]uint32{2, 3, 3, 0, 0}, extractor.nextOwner)
}

func TestAttributeIndexRejectsInvalidStoredAttribute(t *testing.T) {
	extractor := newAttributeIndexExtractor(nil)
	buffers := newAttributeIndexBuffers()
	trace := &Trace{ResourceSpans: []ResourceSpans{{Resource: Resource{Attrs: []Attribute{{Key: "broken", Value: []string{"string"}, ValueInt: []int64{1}}}}}}}
	require.ErrorContains(t, extractor.addTrace(trace, 0, buffers), "multiple typed values")
}

func TestAttributeIndexRejectsOrdinalOverflow(t *testing.T) {
	extractor := newAttributeIndexExtractor(nil)
	extractor.nextOwner[attributeIndexScopeResource] = math.MaxUint32
	buffers := newAttributeIndexBuffers()
	require.ErrorContains(t, extractor.addTrace(&Trace{ResourceSpans: []ResourceSpans{{}}}, 0, buffers), "too many resource owners")
}

func collectAttributeIndexEntries(buffers *attributeIndexBuffers) []attributeIndexEntry {
	var entries []attributeIndexEntry
	for scope := range attributeIndexScopeCount {
		entries = append(entries, buffers[scope].entries...)
	}
	return entries
}

func TestAttributeIndexAnyValueColumnEntries(t *testing.T) {
	entries := attributeIndexEntriesForColumnValue(attributeIndexScopeSpan, "key", 7, &v1.AnyValue{Value: &v1.AnyValue_ArrayValue{ArrayValue: &v1.ArrayValue{Values: []*v1.AnyValue{
		{Value: &v1.AnyValue_StringValue{StringValue: "a"}},
		{Value: &v1.AnyValue_StringValue{StringValue: "b"}},
	}}}})
	require.Len(t, entries, 2)
	require.Equal(t, uint32(7), entries[0].owner)
	require.Equal(t, uint32(1), entries[1].elementIndex)
	require.Equal(t, "b", entries[1].stringValue)
	require.True(t, entries[0].column)
}
