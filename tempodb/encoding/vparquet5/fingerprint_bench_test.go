package vparquet5

import (
	"encoding/binary"
	"fmt"
	"reflect"
	"testing"

	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

func BenchmarkFingerprintParquetTrace(b *testing.B) {
	var meta backend.BlockMeta
	columns := dedicatedColumnsToColumnMapping(meta.DedicatedColumns, backend.DedicatedColumnScopeResource)
	for _, n := range []int{10, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("spans=%d", n), func(b *testing.B) {
			tr := fingerprintBenchmarkTrace(n)
			viaProto := func(_ *testing.B, f *tracefingerprint.Fingerprinter) tracefingerprint.Result {
				return f.Fingerprint(ParquetTraceToTempopbTrace(&meta, tr))
			}
			direct := func(_ *testing.B, f *tracefingerprint.Fingerprinter) tracefingerprint.Result {
				return fingerprintParquetTrace(f, tr, columns)
			}

			var f tracefingerprint.Fingerprinter
			want := viaProto(b, &f)
			require.Equal(b, tracefingerprint.StatusComputed, want.Status)
			require.Equal(b, want, direct(b, &f))

			benchmarkFingerprintPath(b, "protobuf", tracefingerprint.Fingerprinter{}, viaProto)
			benchmarkFingerprintPath(b, "direct", tracefingerprint.Fingerprinter{}, direct)
		})
	}
}

func BenchmarkFingerprintParquetRow(b *testing.B) {
	var meta backend.BlockMeta
	schema, _, _ := SchemaWithDynamicChanges(TraceSchemaConfig{})
	columns := dedicatedColumnsToColumnMapping(meta.DedicatedColumns, backend.DedicatedColumnScopeResource)
	for _, n := range []int{10, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("spans=%d", n), func(b *testing.B) {
			tr := fingerprintBenchmarkTrace(n)
			row := schema.Deconstruct(nil, tr)
			collector, err := newRowFingerprinter(schema, columns)
			require.NoError(b, err)
			viaProto := func(b *testing.B, f *tracefingerprint.Fingerprinter) tracefingerprint.Result {
				stored := reconstructFingerprintTrace(b, schema, row)
				return f.Fingerprint(ParquetTraceToTempopbTrace(&meta, stored))
			}
			viaTrace := func(b *testing.B, f *tracefingerprint.Fingerprinter) tracefingerprint.Result {
				stored := reconstructFingerprintTrace(b, schema, row)
				return fingerprintParquetTrace(f, stored, columns)
			}
			direct := func(b *testing.B, c *rowFingerprinter) tracefingerprint.Result {
				return fingerprintRow(b, c, row)
			}

			var f tracefingerprint.Fingerprinter
			want := viaProto(b, &f)
			require.Equal(b, tracefingerprint.StatusComputed, want.Status)
			require.Equal(b, want, fingerprintParquetTrace(&f, tr, columns))
			require.Equal(b, want, viaTrace(b, &f))
			require.Equal(b, want, direct(b, collector))

			benchmarkFingerprintPath(b, "protobuf", tracefingerprint.Fingerprinter{}, viaProto)
			benchmarkFingerprintPath(b, "reconstruct", tracefingerprint.Fingerprinter{}, viaTrace)
			benchmarkFingerprintPath(b, "direct", rowFingerprinter{columns: collector.columns}, direct)
		})
	}
}

func reconstructFingerprintTrace(tb testing.TB, schema *parquet.Schema, row parquet.Row) *Trace {
	tr := new(Trace)
	if err := schema.Reconstruct(tr, row); err != nil {
		tb.Fatal("cannot reconstruct trace for fingerprinting")
	}
	return tr
}

func fingerprintRow(tb testing.TB, c *rowFingerprinter, row parquet.Row) tracefingerprint.Result {
	result, err := c.fingerprint(row)
	if err != nil {
		tb.Fatal("cannot fingerprint row")
	}
	return result
}

// empty has no scratch buffers; only the immutable column lookup is shared.
func benchmarkFingerprintPath[T any](b *testing.B, path string, empty T, fingerprint func(*testing.B, *T) tracefingerprint.Result) {
	b.Run("path="+path+"/mode=reused", func(b *testing.B) {
		f := empty
		fingerprint(b, &f)
		b.ReportAllocs()
		for b.Loop() {
			fingerprint(b, &f)
		}
	})
	b.Run("path="+path+"/mode=fresh", func(b *testing.B) {
		var f T
		b.ReportAllocs()
		for b.Loop() {
			f = empty
			fingerprint(b, &f)
		}
	})
}

func BenchmarkFingerprintAfterLarge(b *testing.B) {
	schema, _, _ := SchemaWithDynamicChanges(TraceSchemaConfig{})
	columns := dedicatedColumnMapping{}
	large, small := fingerprintBenchmarkTrace(10000), fingerprintBenchmarkTrace(10)
	var oracle tracefingerprint.Fingerprinter
	want := oracle.Fingerprint(ParquetTraceToTempopbTrace(&backend.BlockMeta{}, small))

	b.Run("input=trace", func(b *testing.B) {
		var f tracefingerprint.Fingerprinter
		fingerprintParquetTrace(&f, large, columns)
		require.Equal(b, want, fingerprintParquetTrace(&f, small, columns))
		b.ReportAllocs()
		for b.Loop() {
			fingerprintParquetTrace(&f, small, columns)
		}
		b.ReportMetric(float64(fingerprintScratchBytes(&f)), "retained-B")
	})
	b.Run("input=row", func(b *testing.B) {
		c, err := newRowFingerprinter(schema, columns)
		require.NoError(b, err)
		row := schema.Deconstruct(nil, small)
		fingerprintRow(b, c, schema.Deconstruct(nil, large))
		require.Equal(b, want, fingerprintRow(b, c, row))
		b.ReportAllocs()
		for b.Loop() {
			fingerprintRow(b, c, row)
		}
		adapters := cap(c.spans)*int(reflect.TypeFor[rowSpan]().Size()) + cap(c.services)*int(reflect.TypeFor[string]().Size())
		b.ReportMetric(float64(fingerprintScratchBytes(&c.f)+adapters), "retained-B")
	})
}

// Measure backing capacity, not allocator size classes or process RSS.
func fingerprintScratchBytes(f *tracefingerprint.Fingerprinter) int {
	v := reflect.ValueOf(f).Elem()
	var size int
	for i := range v.NumField() {
		field := v.Field(i)
		if field.Kind() == reflect.Slice {
			size += field.Cap() * int(field.Type().Elem().Size())
		}
	}
	return size
}

// Match BenchmarkFingerprint in pkg/tracefingerprint: four children per span,
// eight services and 211 distinct operation names.
func fingerprintBenchmarkTrace(n int) *Trace {
	services := []string{"frontend", "cart", "checkout", "payment", "shipping", "email", "currency", "ads"}
	tr := &Trace{TraceID: make([]byte, 16)}
	for _, name := range services {
		tr.ResourceSpans = append(tr.ResourceSpans, ResourceSpans{
			Resource:   Resource{ServiceName: name},
			ScopeSpans: []ScopeSpans{{}},
		})
	}
	for i := range n {
		span := Span{
			SpanID: binary.BigEndian.AppendUint64(nil, uint64(i+1)),
			Name:   fmt.Sprintf("op-%d", i%211),
		}
		if i > 0 {
			span.ParentSpanID = binary.BigEndian.AppendUint64(nil, uint64((i-1)/4+1))
		}
		scope := &tr.ResourceSpans[i%len(services)].ScopeSpans[0]
		scope.Spans = append(scope.Spans, span)
	}
	return tr
}
