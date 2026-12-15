package vparquet5

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/parquet-go/parquet-go"

	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

func TestTraceFingerprintLocalBlock(t *testing.T) {
	block := openFingerprintBlock(t)
	raw, err := newRowFingerprinter(block.schema, block.columns)
	if err != nil {
		t.Fatal("cannot resolve fingerprint columns")
	}
	var oracle, materialized tracefingerprint.Fingerprinter
	var spans, traceMismatches, rowMismatches int
	statuses := make(map[tracefingerprint.Status]int)
	block.scan(t, func(rows []parquet.Row) {
		for _, row := range rows {
			tr := reconstructFingerprintTrace(t, block.schema, row)
			proto := ParquetTraceToTempopbTrace(&block.meta, tr)
			want := oracle.Fingerprint(proto)
			spans += test.CountSpans(proto)
			statuses[want.Status]++
			if fingerprintParquetTrace(&materialized, tr, block.columns) != want {
				traceMismatches++
			}
			if fingerprintRow(t, raw, row) != want {
				rowMismatches++
			}
		}
	})
	t.Logf("rows=%d spans=%d computed=%d empty=%d unavailable=%d trace_mismatches=%d row_mismatches=%d",
		block.file.NumRows(), spans, statuses[tracefingerprint.StatusComputed], statuses[tracefingerprint.StatusEmpty],
		statuses[tracefingerprint.StatusUnavailable], traceMismatches, rowMismatches)
	if traceMismatches != 0 || rowMismatches != 0 {
		t.Fail()
	}
}

// One operation is a full block pass. Only read-decode times the reader.
func BenchmarkFingerprintLocalBlock(b *testing.B) {
	block := openFingerprintBlock(b)
	b.Run("read-decode", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			block.scan(b, nil)
		}
		block.reportPerTrace(b)
	})
	for _, path := range []string{"protobuf", "direct"} {
		b.Run("input=trace/path="+path, func(b *testing.B) {
			var f tracefingerprint.Fingerprinter
			block.benchmarkBatches(b, func(rows []parquet.Row) {
				var traces [fingerprintBatchSize]*Trace
				for i, row := range rows {
					traces[i] = reconstructFingerprintTrace(b, block.schema, row)
				}
				b.StartTimer()
				for _, tr := range traces[:len(rows)] {
					if path == "protobuf" {
						f.Fingerprint(ParquetTraceToTempopbTrace(&block.meta, tr))
					} else {
						fingerprintParquetTrace(&f, tr, block.columns)
					}
				}
				b.StopTimer()
			})
		})
	}
	for _, path := range []string{"protobuf", "reconstruct", "direct"} {
		b.Run("input=row/path="+path, func(b *testing.B) {
			var f tracefingerprint.Fingerprinter
			raw, err := newRowFingerprinter(block.schema, block.columns)
			if err != nil {
				b.Fatal("cannot resolve fingerprint columns")
			}
			block.benchmarkBatches(b, func(rows []parquet.Row) {
				b.StartTimer()
				for _, row := range rows {
					switch path {
					case "protobuf":
						tr := reconstructFingerprintTrace(b, block.schema, row)
						f.Fingerprint(ParquetTraceToTempopbTrace(&block.meta, tr))
					case "reconstruct":
						tr := reconstructFingerprintTrace(b, block.schema, row)
						fingerprintParquetTrace(&f, tr, block.columns)
					case "direct":
						fingerprintRow(b, raw, row)
					}
				}
				b.StopTimer()
			})
		})
	}
}

func (block *fingerprintBlock) benchmarkBatches(b *testing.B, visit func([]parquet.Row)) {
	b.ReportAllocs()
	b.StopTimer()
	b.ResetTimer()
	for range b.N {
		block.scan(b, visit)
	}
	block.reportPerTrace(b)
}

func (block *fingerprintBlock) reportPerTrace(b *testing.B) {
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(block.file.NumRows()), "ns/trace")
}

type fingerprintBlock struct {
	meta    backend.BlockMeta
	file    *parquet.File
	schema  *parquet.Schema
	columns dedicatedColumnMapping
}

// Keep paths, block metadata and row values out of test output, including errors.
func openFingerprintBlock(tb testing.TB) *fingerprintBlock {
	tb.Helper()
	dir := os.Getenv("VP5_FINGERPRINT_BLOCK_DIR")
	if dir == "" {
		tb.Skip("set VP5_FINGERPRINT_BLOCK_DIR to a local block directory")
	}
	var block fingerprintBlock
	data, err := os.ReadFile(filepath.Join(dir, backend.MetaName))
	if err != nil || json.Unmarshal(data, &block.meta) != nil || block.meta.Version != VersionString {
		tb.Fatal("cannot read vParquet5 block metadata")
	}
	f, err := os.Open(filepath.Join(dir, DataFileName))
	if err != nil {
		tb.Fatal("cannot open block data")
	}
	tb.Cleanup(func() {
		if err := f.Close(); err != nil {
			tb.Error("cannot close block data")
		}
	})
	info, err := f.Stat()
	if err != nil {
		tb.Fatal("cannot determine block data size")
	}
	block.file, err = parquet.OpenFile(f, info.Size(), parquet.SkipBloomFilters(true), parquet.SkipPageIndex(true))
	if err != nil {
		tb.Fatal("cannot read parquet footer")
	}
	if block.file.NumRows() == 0 || block.file.NumRows() != block.meta.TotalObjects {
		tb.Fatalf("unexpected row counts: footer=%d metadata=%d", block.file.NumRows(), block.meta.TotalObjects)
	}
	block.schema, _, _ = SchemaWithDynamicChanges(TraceSchemaConfig{
		DedicatedColumns: block.meta.DedicatedColumns, Options: block.meta.Options,
	})
	if !parquet.EqualNodes(block.schema, block.file.Schema()) {
		tb.Fatal("block schema does not match metadata")
	}
	block.columns = dedicatedColumnsToColumnMapping(block.meta.DedicatedColumns, backend.DedicatedColumnScopeResource)
	return &block
}

const fingerprintBatchSize = 8

func (block *fingerprintBlock) scan(tb testing.TB, visit func([]parquet.Row)) {
	r := parquet.NewGenericReader[*Trace](block.file, block.schema)
	defer func() {
		if err := r.Close(); err != nil {
			tb.Error("cannot close parquet reader")
		}
	}()
	rows := make([]parquet.Row, fingerprintBatchSize)
	var count int64
	for {
		n, err := r.ReadRows(rows)
		if n > 0 {
			count += int64(n)
			if visit != nil {
				visit(rows[:n])
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || n == 0 {
			tb.Fatal("cannot read parquet rows")
		}
	}
	if count != block.file.NumRows() {
		tb.Fatalf("row count mismatch: read=%d footer=%d", count, block.file.NumRows())
	}
}
