package vparquet5

import (
	"errors"
	"fmt"
	"time"

	"github.com/parquet-go/parquet-go"

	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

type compactionFingerprinter struct {
	collector         *rowFingerprinter
	emptySignature    parquet.Value
	emptyCount        parquet.Value
	protoOverhead     int
	parquetAdjustment int
	scratch           TraceSimilarity
}

func newCompactionFingerprinter(schema *parquet.Schema, meta *backend.BlockMeta) (*compactionFingerprinter, error) {
	version := meta.Options[TraceSignatureVersionOption]
	if version == TraceSignatureVersionNone {
		return nil, nil
	}
	if version != TraceSignatureVersionV1 {
		return nil, fmt.Errorf("cannot compact unsupported trace fingerprint version %q", version)
	}

	sig, ok := schema.Lookup("Similarity", "Signature")
	if !ok || sig.MaxDefinitionLevel != 0 ||
		sig.Node.Type().Kind() != parquet.FixedLenByteArray || sig.Node.Type().Length() != tracefingerprint.Size {
		return nil, errors.New("missing or incompatible Similarity.Signature column")
	}
	count, ok := schema.Lookup("Similarity", "ShingleCount")
	if !ok || count.MaxDefinitionLevel != 0 || count.Node.Type().Kind() != parquet.Int32 {
		return nil, errors.New("missing or incompatible Similarity.ShingleCount column")
	}
	resources := dedicatedColumnsToColumnMapping(meta.DedicatedColumns, backend.DedicatedColumnScopeResource)
	collector, err := newRowFingerprinter(schema, resources)
	if err != nil {
		return nil, err
	}

	// Both fields are fixed width. Exclude them from protobuf sizes and
	// count them at full size in Parquet instead of estimating compression.
	emptySignature := parquet.FixedLenByteArrayValue(make([]byte, tracefingerprint.Size)).Level(0, 0, sig.ColumnIndex)
	emptyCount := parquet.Int32Value(0).Level(0, 0, count.ColumnIndex)
	fields := parquet.Row{emptySignature, emptyCount}
	return &compactionFingerprinter{
		collector:         collector,
		emptySignature:    emptySignature,
		emptyCount:        emptyCount,
		protoOverhead:     estimateProtoSizeFromParquetRow(fields),
		parquetAdjustment: similaritySize - estimateMarshalledSizeFromParquetRow(fields),
	}, nil
}

func (f *compactionFingerprinter) estimateProtoSize(row parquet.Row) int {
	size := estimateProtoSizeFromParquetRow(row)
	if f != nil {
		size -= f.protoOverhead
	}
	return size
}

// findSingleColumn returns the row's only value for column. Scan backward
// because the fingerprint columns are normally at the end of the row.
func findSingleColumn(row parquet.Row, column int) (*parquet.Value, error) {
	for i := len(row) - 1; i >= 0; i-- {
		if row[i].Column() != column {
			continue
		}
		if i > 0 && row[i-1].Column() == column {
			return nil, fmt.Errorf("repeated column %d", column)
		}
		return &row[i], nil
	}
	return nil, fmt.Errorf("missing column %d", column)
}

func (f *compactionFingerprinter) fields(row parquet.Row) (*parquet.Value, *parquet.Value, error) {
	sig, err := findSingleColumn(row, f.emptySignature.Column())
	if err != nil {
		return nil, nil, fmt.Errorf("Similarity.Signature: %w", err)
	}
	count, err := findSingleColumn(row, f.emptyCount.Column())
	if err != nil {
		return nil, nil, fmt.Errorf("Similarity.ShingleCount: %w", err)
	}
	return sig, count, nil
}

func (f *compactionFingerprinter) clear(rows []parquet.Row) error {
	if f == nil {
		return nil
	}
	for _, row := range rows {
		sig, count, err := f.fields(row)
		if err != nil {
			return err
		}
		*sig, *count = f.emptySignature, f.emptyCount
	}
	return nil
}

func (f *compactionFingerprinter) update(row parquet.Row, stats *common.TraceFingerprintStats) error {
	sig, count, err := f.fields(row)
	if err != nil {
		return err
	}
	validCount := count.Kind() == parquet.Int32 && count.Uint32() != 0 &&
		count.RepetitionLevel() == 0 && count.DefinitionLevel() == 0
	validSignature := sig.Kind() == parquet.FixedLenByteArray && len(sig.ByteArray()) == tracefingerprint.Size &&
		sig.RepetitionLevel() == 0 && sig.DefinitionLevel() == 0
	if validCount && validSignature {
		if stats != nil {
			stats.Preserved++
		}
		return nil
	}
	start := time.Now()
	result, err := f.collector.fingerprint(row)
	if err != nil {
		return fmt.Errorf("fingerprinting compacted trace: %w", err)
	}
	if stats != nil {
		stats.Record(result.Status, time.Since(start))
	}
	// WriteRows consumes these bytes before the next row reuses scratch.
	f.scratch = newTraceSimilarity(result)
	*sig = parquet.FixedLenByteArrayValue(f.scratch.Signature[:]).Level(0, 0, sig.Column())
	*count = parquet.Int32Value(int32(f.scratch.ShingleCount)).Level(0, 0, count.Column())
	return nil
}
