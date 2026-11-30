package vparquet5

import (
	"fmt"
	"math"

	v1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

// AttributeIndexFileName is the experimental companion object for vParquet5 metadata queries.
const AttributeIndexFileName = "attribute.index"

type attributeIndexScope uint8

const (
	attributeIndexScopeResource attributeIndexScope = iota
	attributeIndexScopeInstrumentation
	attributeIndexScopeSpan
	attributeIndexScopeEvent
	attributeIndexScopeLink
	attributeIndexScopeCount
)

type attributeIndexValueType uint8

const (
	attributeIndexString attributeIndexValueType = iota
	attributeIndexInt
	attributeIndexDouble
	attributeIndexBool
	attributeIndexPresence
)

const attributeIndexColumn = int32(-1)

type attributeIndexEntry struct {
	key            string
	scope          attributeIndexScope
	valueType      attributeIndexValueType
	rowGroup       uint32
	owner          uint32
	attributeIndex int32
	elementIndex   uint32
	column         bool
	stringValue    string
	intValue       int64
	doubleValue    float64
	boolValue      bool
}

func (e attributeIndexEntry) estimatedSize() int {
	size := len(e.key) + 40
	if e.valueType == attributeIndexString {
		size += len(e.stringValue)
	}
	return size
}

type attributeIndexBuffer struct {
	entries       []attributeIndexEntry
	estimatedSize int
}

type attributeIndexBuffers [attributeIndexScopeCount]attributeIndexBuffer

func newAttributeIndexBuffers() *attributeIndexBuffers {
	return &attributeIndexBuffers{}
}

func (b *attributeIndexBuffers) add(entry attributeIndexEntry) {
	buffer := &b[entry.scope]
	buffer.estimatedSize += entry.estimatedSize()
	buffer.entries = append(buffer.entries, entry)
}

type attributeIndexExtractor struct {
	dedicated map[attributeIndexScope]dedicatedColumnMapping
	nextOwner [attributeIndexScopeCount]uint32
	keys      map[string]string
}

func newAttributeIndexExtractor(columns backend.DedicatedColumns) *attributeIndexExtractor {
	return &attributeIndexExtractor{keys: make(map[string]string), dedicated: map[attributeIndexScope]dedicatedColumnMapping{
		attributeIndexScopeResource: dedicatedColumnsToColumnMapping(columns, backend.DedicatedColumnScopeResource),
		attributeIndexScopeSpan:     dedicatedColumnsToColumnMapping(columns, backend.DedicatedColumnScopeSpan),
		attributeIndexScopeEvent:    dedicatedColumnsToColumnMapping(columns, backend.DedicatedColumnScopeEvent),
	}}
}

func (e *attributeIndexExtractor) addEntry(buffers *attributeIndexBuffers, entry attributeIndexEntry) {
	key, ok := e.keys[entry.key]
	if !ok {
		key = entry.key
		e.keys[key] = key
	}
	entry.key = key
	buffers.add(entry)
}

func (e *attributeIndexExtractor) takeOwner(scope attributeIndexScope) (uint32, error) {
	if e.nextOwner[scope] == math.MaxUint32 {
		return 0, fmt.Errorf("too many %s owners to build attribute index", scope)
	}
	owner := e.nextOwner[scope]
	e.nextOwner[scope]++
	return owner, nil
}

func (e *attributeIndexExtractor) addTrace(trace *Trace, rowGroup uint32, buffers *attributeIndexBuffers) error {
	for i := range trace.ResourceSpans {
		rs := &trace.ResourceSpans[i]
		owner, err := e.takeOwner(attributeIndexScopeResource)
		if err != nil {
			return err
		}
		if err := e.addGenericAttributes(buffers, attributeIndexScopeResource, rowGroup, owner, rs.Resource.Attrs); err != nil {
			return err
		}
		e.addColumnValue(buffers, attributeIndexScopeResource, rowGroup, owner, LabelServiceName, serviceNameAnyValue(rs.Resource.ServiceName))
		e.addDedicatedAttributes(buffers, attributeIndexScopeResource, rowGroup, owner, &rs.Resource.DedicatedAttributes)

		for j := range rs.ScopeSpans {
			ss := &rs.ScopeSpans[j]
			scopeOwner, err := e.takeOwner(attributeIndexScopeInstrumentation)
			if err != nil {
				return err
			}
			if err := e.addGenericAttributes(buffers, attributeIndexScopeInstrumentation, rowGroup, scopeOwner, ss.Scope.Attrs); err != nil {
				return err
			}

			for k := range ss.Spans {
				span := &ss.Spans[k]
				spanOwner, err := e.takeOwner(attributeIndexScopeSpan)
				if err != nil {
					return err
				}
				if err := e.addGenericAttributes(buffers, attributeIndexScopeSpan, rowGroup, spanOwner, span.Attrs); err != nil {
					return err
				}
				e.addDedicatedAttributes(buffers, attributeIndexScopeSpan, rowGroup, spanOwner, &span.DedicatedAttributes)

				for l := range span.Events {
					event := &span.Events[l]
					eventOwner, err := e.takeOwner(attributeIndexScopeEvent)
					if err != nil {
						return err
					}
					if err := e.addGenericAttributes(buffers, attributeIndexScopeEvent, rowGroup, eventOwner, event.Attrs); err != nil {
						return err
					}
					e.addDedicatedAttributes(buffers, attributeIndexScopeEvent, rowGroup, eventOwner, &event.DedicatedAttributes)
				}

				for l := range span.Links {
					linkOwner, err := e.takeOwner(attributeIndexScopeLink)
					if err != nil {
						return err
					}
					if err := e.addGenericAttributes(buffers, attributeIndexScopeLink, rowGroup, linkOwner, span.Links[l].Attrs); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func (e *attributeIndexExtractor) addGenericAttributes(buffers *attributeIndexBuffers, scope attributeIndexScope, rowGroup, owner uint32, attrs []Attribute) error {
	for i := range attrs {
		if i > math.MaxInt32 {
			return fmt.Errorf("too many generic attributes on %s owner %d", scope, owner)
		}
		attr := &attrs[i]
		base := attributeIndexEntry{
			key:            attr.Key,
			scope:          scope,
			rowGroup:       rowGroup,
			owner:          owner,
			attributeIndex: int32(i),
		}
		entries, err := attributeIndexEntriesForStoredAttribute(base, attr)
		if err != nil {
			return fmt.Errorf("indexing %s attribute %q on owner %d: %w", scope, attr.Key, owner, err)
		}
		for _, entry := range entries {
			e.addEntry(buffers, entry)
		}
	}
	return nil
}

func attributeIndexEntriesForStoredAttribute(base attributeIndexEntry, attr *Attribute) ([]attributeIndexEntry, error) {
	typedValues := 0
	for _, count := range []int{len(attr.Value), len(attr.ValueInt), len(attr.ValueDouble), len(attr.ValueBool)} {
		if count > 0 {
			typedValues++
		}
	}
	if typedValues > 1 || (typedValues == 1 && attr.ValueUnsupported != nil) {
		return nil, fmt.Errorf("stored attribute has multiple typed values")
	}

	if attr.ValueUnsupported != nil || typedValues == 0 {
		base.valueType = attributeIndexPresence
		return []attributeIndexEntry{base}, nil
	}

	switch {
	case len(attr.Value) > 0:
		base.valueType = attributeIndexString
		entries := make([]attributeIndexEntry, 0, len(attr.Value))
		for i, value := range attr.Value {
			entry := base
			entry.elementIndex = uint32(i)
			entry.stringValue = value
			entries = append(entries, entry)
		}
		return entries, nil
	case len(attr.ValueInt) > 0:
		base.valueType = attributeIndexInt
		entries := make([]attributeIndexEntry, 0, len(attr.ValueInt))
		for i, value := range attr.ValueInt {
			entry := base
			entry.elementIndex = uint32(i)
			entry.intValue = value
			entries = append(entries, entry)
		}
		return entries, nil
	case len(attr.ValueDouble) > 0:
		base.valueType = attributeIndexDouble
		entries := make([]attributeIndexEntry, 0, len(attr.ValueDouble))
		for i, value := range attr.ValueDouble {
			entry := base
			entry.elementIndex = uint32(i)
			entry.doubleValue = value
			entries = append(entries, entry)
		}
		return entries, nil
	default:
		base.valueType = attributeIndexBool
		entries := make([]attributeIndexEntry, 0, len(attr.ValueBool))
		for i, value := range attr.ValueBool {
			entry := base
			entry.elementIndex = uint32(i)
			entry.boolValue = value
			entries = append(entries, entry)
		}
		return entries, nil
	}
}

func (e *attributeIndexExtractor) addDedicatedAttributes(buffers *attributeIndexBuffers, scope attributeIndexScope, rowGroup, owner uint32, attrs *DedicatedAttributes) {
	mapping := e.dedicated[scope]
	for key, column := range mapping.items() {
		e.addColumnValue(buffers, scope, rowGroup, owner, key, column.readValue(attrs))
	}
}

func (e *attributeIndexExtractor) addColumnValue(buffers *attributeIndexBuffers, scope attributeIndexScope, rowGroup, owner uint32, key string, value *v1.AnyValue) {
	if value == nil {
		return
	}
	entries := attributeIndexEntriesForColumnValue(scope, key, owner, value)
	for i := range entries {
		entries[i].rowGroup = rowGroup
		e.addEntry(buffers, entries[i])
	}
}

func attributeIndexEntriesForColumnValue(scope attributeIndexScope, key string, owner uint32, value *v1.AnyValue) []attributeIndexEntry {
	base := attributeIndexEntry{
		key:            key,
		scope:          scope,
		owner:          owner,
		attributeIndex: attributeIndexColumn,
		column:         true,
	}

	switch value := value.Value.(type) {
	case *v1.AnyValue_StringValue:
		base.valueType = attributeIndexString
		base.stringValue = value.StringValue
		return []attributeIndexEntry{base}
	case *v1.AnyValue_IntValue:
		base.valueType = attributeIndexInt
		base.intValue = value.IntValue
		return []attributeIndexEntry{base}
	case *v1.AnyValue_ArrayValue:
		if value.ArrayValue == nil || len(value.ArrayValue.Values) == 0 {
			base.valueType = attributeIndexPresence
			return []attributeIndexEntry{base}
		}
		entries := make([]attributeIndexEntry, 0, len(value.ArrayValue.Values))
		for i, element := range value.ArrayValue.Values {
			entry := base
			entry.elementIndex = uint32(i)
			switch element := element.Value.(type) {
			case *v1.AnyValue_StringValue:
				entry.valueType = attributeIndexString
				entry.stringValue = element.StringValue
			case *v1.AnyValue_IntValue:
				entry.valueType = attributeIndexInt
				entry.intValue = element.IntValue
			default:
				base.valueType = attributeIndexPresence
				return []attributeIndexEntry{base}
			}
			entries = append(entries, entry)
		}
		return entries
	default:
		base.valueType = attributeIndexPresence
		return []attributeIndexEntry{base}
	}
}

func serviceNameAnyValue(serviceName string) *v1.AnyValue {
	if serviceName == "" {
		return nil
	}
	return &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: serviceName}}
}

func (s attributeIndexScope) String() string {
	switch s {
	case attributeIndexScopeResource:
		return "resource"
	case attributeIndexScopeInstrumentation:
		return "instrumentation"
	case attributeIndexScopeSpan:
		return "span"
	case attributeIndexScopeEvent:
		return "event"
	case attributeIndexScopeLink:
		return "link"
	default:
		return fmt.Sprintf("scope(%d)", s)
	}
}
