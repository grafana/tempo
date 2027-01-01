package util

import (
	"strconv"
	"strings"

	v1common "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
)

// StringifyAnyValue renders nil collections as [] or {}, skips nil key-value
// pairs, and renders other missing values as empty strings.
func StringifyAnyValue(anyValue *v1common.AnyValue) string {
	switch v := anyValue.GetValue().(type) {
	case *v1common.AnyValue_BoolValue:
		if v != nil {
			return strconv.FormatBool(v.BoolValue)
		}
	case *v1common.AnyValue_IntValue:
		if v != nil {
			return strconv.FormatInt(v.IntValue, 10)
		}
	case *v1common.AnyValue_ArrayValue:
		if v == nil || len(v.ArrayValue.GetValues()) == 0 {
			return "[]"
		}
		var b strings.Builder
		b.WriteByte('[')
		for _, item := range v.ArrayValue.Values {
			b.WriteString(StringifyAnyValue(item))
		}
		b.WriteByte(']')
		return b.String()
	case *v1common.AnyValue_DoubleValue:
		if v != nil {
			return strconv.FormatFloat(v.DoubleValue, 'f', -1, 64)
		}
	case *v1common.AnyValue_KvlistValue:
		if v == nil || len(v.KvlistValue.GetValues()) == 0 {
			return "{}"
		}
		var b strings.Builder
		b.WriteByte('{')
		for _, kv := range v.KvlistValue.Values {
			if kv == nil {
				continue
			}
			b.WriteString(kv.Key)
			b.WriteByte(':')
			b.WriteString(StringifyAnyValue(kv.Value))
		}
		b.WriteByte('}')
		return b.String()
	case *v1common.AnyValue_StringValue:
		if v != nil {
			return v.StringValue
		}
	}

	return ""
}
