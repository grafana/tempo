package vparquet5

import (
	"fmt"
	"strings"

	"github.com/parquet-go/parquet-go"

	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

type rowFingerprinter struct {
	f        tracefingerprint.Fingerprinter
	columns  []fingerprintColumn
	services []string
	spans    []rowSpan
}

type rowSpan struct {
	id, parent, name *parquet.Value
	kind             int32
}

func (s *rowSpan) ID() []byte       { return s.id.ByteArray() }
func (s *rowSpan) ParentID() []byte { return s.parent.ByteArray() }
func (s *rowSpan) Name() string     { return unsafeToString(s.name.ByteArray()) }
func (s *rowSpan) Kind() int32      { return s.kind }

const (
	fpService = iota
	fpKey
	fpIsArray
	fpString
	fpID
	fpParent
	fpName
	fpKind
	fpDedicated
	fpFields
)

type fingerprintColumn struct {
	field int
	path  string
	kind  parquet.Kind
	level int
}

type fingerprintValues [fpFields][]parquet.Value

func newRowFingerprinter(schema *parquet.Schema, resources dedicatedColumnMapping) (*rowFingerprinter, error) {
	if schema == nil {
		return nil, fmt.Errorf("missing fingerprint schema")
	}
	fields := []fingerprintColumn{
		{fpService, ColumnPathResourceServiceName, parquet.ByteArray, DefinitionLevelResourceSpans},
		{fpKey, FieldResourceAttrKey, parquet.ByteArray, DefinitionLevelResourceAttrs},
		{fpIsArray, FieldResourceAttrIsArray, parquet.Boolean, DefinitionLevelResourceAttrs},
		{fpString, FieldResourceAttrVal, parquet.ByteArray, DefinitionLevelResourceAttrs + 1},
		{fpID, columnPathSpanID, parquet.ByteArray, DefinitionLevelResourceSpansILSSpan},
		{fpParent, columnPathSpanParentSpanID, parquet.ByteArray, DefinitionLevelResourceSpansILSSpan},
		{fpName, ColumnPathSpanName, parquet.ByteArray, DefinitionLevelResourceSpansILSSpan},
		{fpKind, columnPathSpanKind, parquet.Int64, DefinitionLevelResourceSpansILSSpan},
	}
	if col, ok := resources.get(LabelServiceName); ok && col.Type == backend.DedicatedColumnTypeString {
		fields = append(fields, fingerprintColumn{fpDedicated, col.ColumnPath, parquet.ByteArray, DefinitionLevelResourceSpans + 1})
	}
	c := &rowFingerprinter{columns: make([]fingerprintColumn, len(schema.Columns()))}
	for _, field := range fields {
		leaf, ok := schema.Lookup(strings.Split(field.path, ".")...)
		if !ok || leaf.Node.Type().Kind() != field.kind || leaf.MaxRepetitionLevel != field.level || leaf.MaxDefinitionLevel != field.level {
			return nil, fmt.Errorf("missing or incompatible fingerprint column %s", field.path)
		}
		c.columns[leaf.ColumnIndex] = field
	}
	return c, nil
}

func (c *rowFingerprinter) fingerprint(row parquet.Row) (tracefingerprint.Result, error) {
	var values fingerprintValues
	if err := c.project(row, &values); err != nil {
		return tracefingerprint.Result{}, err
	}
	// Both adapters and service names borrow from the pooled row until Result.
	c.services = extendReuseSlice(len(values[fpService]), c.services)
	c.spans = extendReuseSlice(len(values[fpID]), c.spans)
	defer clear(c.services)
	defer clear(c.spans)
	if err := values.collect(c); err != nil {
		c.f.Reset()
		return tracefingerprint.Result{}, err
	}
	return c.f.Result(), nil
}

func (c *rowFingerprinter) project(row parquet.Row, values *fingerprintValues) error {
	var err error
	seen := 0
	row.Range(func(i int, column []parquet.Value) bool {
		if i >= len(c.columns) || column[0].Column() != i {
			err = fmt.Errorf("unexpected fingerprint row column %d at position %d", column[0].Column(), i)
			return false
		}
		seen++
		field := c.columns[i]
		if field.path != "" {
			if !field.valid(column) {
				err = fmt.Errorf("invalid levels or type in fingerprint column %s", field.path)
				return false
			}
			values[field.field] = column
		}
		return true
	})
	if err != nil {
		return err
	}
	if seen != len(c.columns) {
		return fmt.Errorf("fingerprint row has %d columns, expected %d", seen, len(c.columns))
	}
	return nil
}

func (field fingerprintColumn) valid(values []parquet.Value) bool {
	previous := 0
	for i, v := range values {
		r, d := v.RepetitionLevel(), v.DefinitionLevel()
		if (i == 0) != (r == 0) || r > previous || r > d || d > field.level {
			return false
		}
		if d == field.level && v.Kind() != field.kind || d < field.level && !v.IsNull() {
			return false
		}
		previous = d
	}
	return true
}

func sameFingerprintLevels(a, b []parquet.Value) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].RepetitionLevel() != b[i].RepetitionLevel() || a[i].DefinitionLevel() != b[i].DefinitionLevel() {
			return false
		}
	}
	return true
}

// A repeated child has at least one entry per parent, even for an empty group.
// A repetition at or above the parent boundary starts the next group.
func takeFingerprintGroup(children *[]parquet.Value, parent parquet.Value, level int) []parquet.Value {
	v := *children
	if len(v) == 0 || v[0].RepetitionLevel() != parent.RepetitionLevel() || min(v[0].DefinitionLevel(), level) != parent.DefinitionLevel() {
		return nil
	}
	n := 1
	for n < len(v) && v[n].RepetitionLevel() > level {
		n++
	}
	*children = v[n:]
	return v[:n]
}

func (v *fingerprintValues) collect(c *rowFingerprinter) error {
	ids := v[fpID]
	if !sameFingerprintLevels(ids, v[fpParent]) || !sameFingerprintLevels(ids, v[fpName]) || !sameFingerprintLevels(ids, v[fpKind]) {
		return fmt.Errorf("misaligned fingerprint span columns")
	}
	if !sameFingerprintLevels(v[fpKey], v[fpIsArray]) {
		return fmt.Errorf("misaligned resource attribute columns")
	}
	span := 0
	for i, resource := range v[fpService] {
		service, err := v.serviceName(resource)
		if err != nil {
			return err
		}
		c.services[i] = service
		group := takeFingerprintGroup(&v[fpID], resource, DefinitionLevelResourceSpans)
		if group == nil {
			return fmt.Errorf("misaligned spans for resource %d", i)
		}
		for _, id := range group {
			if !id.IsNull() {
				c.spans[span] = rowSpan{&ids[span], &v[fpParent][span], &v[fpName][span], int32(v[fpKind][span].Int64())}
				c.f.AddSpan(&c.spans[span], &c.services[i])
			}
			span++
		}
	}
	if len(v[fpID])+len(v[fpKey])+len(v[fpString])+len(v[fpDedicated]) != 0 {
		return fmt.Errorf("extra fingerprint values after last resource")
	}
	return nil
}

func (v *fingerprintValues) serviceName(resource parquet.Value) (string, error) {
	keys := takeFingerprintGroup(&v[fpKey], resource, DefinitionLevelResourceSpans)
	if keys == nil {
		return "", fmt.Errorf("misaligned resource attribute keys")
	}
	var service string
	for i, key := range keys {
		values := takeFingerprintGroup(&v[fpString], key, DefinitionLevelResourceAttrs)
		if values == nil {
			return "", fmt.Errorf("misaligned resource attribute values")
		}
		if !key.IsNull() && string(key.ByteArray()) == LabelServiceName && !v[fpIsArray][i].Boolean() && !values[0].IsNull() {
			service = unsafeToString(values[0].ByteArray())
		}
	}
	v[fpIsArray] = v[fpIsArray][len(keys):]
	if v[fpDedicated] != nil {
		values := takeFingerprintGroup(&v[fpDedicated], resource, DefinitionLevelResourceSpans)
		if values == nil {
			return "", fmt.Errorf("misaligned dedicated service.name values")
		}
		if len(values) == 1 && !values[0].IsNull() {
			service = unsafeToString(values[0].ByteArray())
		}
	}
	if !resource.IsNull() && len(resource.ByteArray()) > 0 {
		service = unsafeToString(resource.ByteArray())
	}
	return service, nil
}
