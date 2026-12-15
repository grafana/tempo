package vparquet5

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

func readFingerprintRows(t *testing.T, cfg TraceSchemaConfig, data []byte, count int) ([]parquet.Row, *rowFingerprinter) {
	t.Helper()
	schema, _, _ := SchemaWithDynamicChanges(cfg)
	columns := dedicatedColumnsToColumnMapping(cfg.DedicatedColumns, backend.DedicatedColumnScopeResource)
	collector, err := newRowFingerprinter(schema, columns)
	require.NoError(t, err)
	r := parquet.NewGenericReader[*Trace](bytes.NewReader(data), schema)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	rows := make([]parquet.Row, count)
	n, err := r.ReadRows(rows)
	if !errors.Is(err, io.EOF) {
		require.NoError(t, err)
	}
	require.Equal(t, count, n)
	return rows, collector
}

func requireRowFingerprint(t *testing.T, c *rowFingerprinter, row parquet.Row, want tracefingerprint.Result) {
	t.Helper()
	original := row.Clone()
	got, err := c.fingerprint(row)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.True(t, original.Equal(row))
	requireRowReleased(t, c)
}

func requireRowReleased(t *testing.T, c *rowFingerprinter) {
	t.Helper()
	for _, span := range c.spans[:cap(c.spans)] {
		require.Zero(t, span)
	}
	for _, service := range c.services[:cap(c.services)] {
		require.Empty(t, service)
	}
}

func TestTraceFingerprintRowMissingColumn(t *testing.T) {
	schema := parquet.SchemaOf(&Trace{}, parquet.StructTag(`parquet:"-"`, "rs", "ss", "Spans", "ParentSpanID"))
	_, err := newRowFingerprinter(schema, dedicatedColumnMapping{})
	require.ErrorContains(t, err, columnPathSpanParentSpanID)

	schema, _, _ = SchemaWithDynamicChanges(TraceSchemaConfig{})
	columns := dedicatedColumnsToColumnMapping(backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeResource, Name: LabelServiceName, Type: backend.DedicatedColumnTypeString},
	}, backend.DedicatedColumnScopeResource)
	_, err = newRowFingerprinter(schema, columns)
	require.ErrorContains(t, err, "String01")
}

func TestTraceFingerprintRowMalformed(t *testing.T) {
	meta := backend.BlockMeta{DedicatedColumns: backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeResource, Name: LabelServiceName, Type: backend.DedicatedColumnTypeString},
	}}
	schema, _, _ := SchemaWithDynamicChanges(TraceSchemaConfig{DedicatedColumns: meta.DedicatedColumns})
	columns := dedicatedColumnsToColumnMapping(meta.DedicatedColumns, backend.DedicatedColumnScopeResource)
	collector, err := newRowFingerprinter(schema, columns)
	require.NoError(t, err)
	tr := &Trace{ResourceSpans: []ResourceSpans{
		{Resource: Resource{ServiceName: "api"}, ScopeSpans: []ScopeSpans{{Spans: []Span{
			{SpanID: []byte{1}, Name: "GET"},
			{SpanID: []byte{2}, ParentSpanID: []byte{1}, Name: "call"},
		}}}},
		{Resource: Resource{DedicatedAttributes: DedicatedAttributes{String01: []string{"db"}}}},
	}}
	row := schema.Deconstruct(nil, tr)
	var oracle tracefingerprint.Fingerprinter
	want := oracle.Fingerprint(ParquetTraceToTempopbTrace(&meta, tr))
	removeSecond := func(r parquet.Row, i int) parquet.Row { return slices.Delete(r, i+1, i+2) }
	for _, tc := range []struct {
		name, path string
		change     func(parquet.Row, int) parquet.Row
	}{
		{"missing column", ColumnPathSpanName, func(r parquet.Row, i int) parquet.Row { return r[:i] }},
		{"short column", columnPathSpanParentSpanID, removeSecond},
		{"wrong kind", columnPathSpanKind, func(r parquet.Row, i int) parquet.Row {
			r[i] = parquet.BooleanValue(false).Level(0, 3, r[i].Column())
			return r
		}},
		{"null span ID", columnPathSpanID, func(r parquet.Row, i int) parquet.Row {
			r[i] = parquet.NullValue().Level(0, 3, r[i].Column())
			return r
		}},
		{"mismatched scope", ColumnPathSpanName, func(r parquet.Row, i int) parquet.Row {
			r[i+1] = r[i+1].Level(2, 3, r[i].Column())
			return r
		}},
		{"wrong definition", columnPathSpanParentSpanID, func(r parquet.Row, i int) parquet.Row {
			r[i] = parquet.NullValue().Level(0, 2, r[i].Column())
			return r
		}},
		{"missing resource", ColumnPathResourceServiceName, removeSecond},
		{"missing array flag", FieldResourceAttrIsArray, removeSecond},
		{"missing attribute value", FieldResourceAttrVal, removeSecond},
		{"missing fallback value", columnPathResourceAttrUnsupported, removeSecond},
		{"missing dedicated value", FieldResourceDedicatedAttrs + ".String01", removeSecond},
		{"invalid repetition", FieldResourceAttrVal, func(r parquet.Row, i int) parquet.Row {
			r[i] = r[i].Level(1, 1, r[i].Column())
			return r
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leaf, found := schema.Lookup(strings.Split(tc.path, ".")...)
			require.True(t, found)
			i := slices.IndexFunc(row, func(v parquet.Value) bool { return v.Column() == leaf.ColumnIndex })
			require.NotEqual(t, -1, i)
			_, err := collector.fingerprint(tc.change(row.Clone(), i))
			require.Error(t, err)
			requireRowReleased(t, collector)
			requireRowFingerprint(t, collector, row, want)
		})
	}
}
