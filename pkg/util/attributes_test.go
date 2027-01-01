package util

import (
	"testing"

	"github.com/stretchr/testify/assert"

	v1common "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
)

func TestStringifyAnyValue(t *testing.T) {
	testCases := []struct {
		name     string
		v        *v1common.AnyValue
		expected string
	}{
		{name: "nil value", expected: ""},
		{name: "unset value", v: &v1common.AnyValue{}, expected: ""},
		{
			name:     "typed nil string wrapper",
			v:        &v1common.AnyValue{Value: (*v1common.AnyValue_StringValue)(nil)},
			expected: "",
		},
		{
			name: "nested typed nil collection wrappers retain delimiters",
			v: &v1common.AnyValue{Value: &v1common.AnyValue_ArrayValue{
				ArrayValue: &v1common.ArrayValue{Values: []*v1common.AnyValue{
					{Value: (*v1common.AnyValue_ArrayValue)(nil)},
					{Value: (*v1common.AnyValue_KvlistValue)(nil)},
				}},
			}},
			expected: "[[]{}]",
		},
		{
			name:     "nil array",
			v:        &v1common.AnyValue{Value: &v1common.AnyValue_ArrayValue{}},
			expected: "[]",
		},
		{
			name:     "nil key value list",
			v:        &v1common.AnyValue{Value: &v1common.AnyValue_KvlistValue{}},
			expected: "{}",
		},
		{
			name: "skip nil entries and retain keys with nil values",
			v: &v1common.AnyValue{Value: &v1common.AnyValue_KvlistValue{
				KvlistValue: &v1common.KeyValueList{Values: []*v1common.KeyValue{
					{Key: "missing"},
					nil,
					{Key: "next", Value: &v1common.AnyValue{Value: &v1common.AnyValue_IntValue{IntValue: 1}}},
				}},
			}},
			expected: "{missing:next:1}",
		},
		{
			name: "nil array element preserves surrounding values",
			v: &v1common.AnyValue{Value: &v1common.AnyValue_ArrayValue{
				ArrayValue: &v1common.ArrayValue{Values: []*v1common.AnyValue{
					{Value: &v1common.AnyValue_IntValue{IntValue: 1}},
					nil,
					{Value: &v1common.AnyValue_BoolValue{BoolValue: true}},
				}},
			}},
			expected: "[1true]",
		},
		{
			name: "string value",
			v: &v1common.AnyValue{
				Value: &v1common.AnyValue_StringValue{
					StringValue: "test",
				},
			},
			expected: "test",
		},
		{
			name: "int value",
			v: &v1common.AnyValue{
				Value: &v1common.AnyValue_IntValue{
					IntValue: 1,
				},
			},
			expected: "1",
		},
		{
			name: "bool value",
			v: &v1common.AnyValue{
				Value: &v1common.AnyValue_BoolValue{
					BoolValue: true,
				},
			},
			expected: "true",
		},
		{
			name: "float value",
			v: &v1common.AnyValue{
				Value: &v1common.AnyValue_DoubleValue{
					DoubleValue: 1.1,
				},
			},
			expected: "1.1",
		},
		{
			name: "array value",
			v: &v1common.AnyValue{
				Value: &v1common.AnyValue_ArrayValue{
					ArrayValue: &v1common.ArrayValue{
						Values: []*v1common.AnyValue{
							{
								Value: &v1common.AnyValue_StringValue{
									StringValue: "test",
								},
							},
						},
					},
				},
			},
			expected: "[test]",
		},
		{
			name: "map value",
			v: &v1common.AnyValue{
				Value: &v1common.AnyValue_KvlistValue{
					KvlistValue: &v1common.KeyValueList{
						Values: []*v1common.KeyValue{
							{
								Key:   "key",
								Value: &v1common.AnyValue{Value: &v1common.AnyValue_StringValue{StringValue: "value"}},
							},
						},
					},
				},
			},
			expected: "{key:value}",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			str := StringifyAnyValue(tc.v)
			assert.Equal(t, tc.expected, str)
		})
	}
}
