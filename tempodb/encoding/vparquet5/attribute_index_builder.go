package vparquet5

import (
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/parquet-go/parquet-go"
)

const defaultAttributeIndexFlushBudgetBytes = 256 * 1024 * 1024

// AttributeIndexBuildOptions controls experimental offline index generation.
type AttributeIndexBuildOptions struct {
	// FlushBudgetBytes bounds buffered entries per scope. Zero uses 256 MiB.
	FlushBudgetBytes int
	// FooterHash is the SHA-256 hash of data.parquet's serialized footer.
	FooterHash [32]byte
}

// AttributeIndexBuildStats describes one generated index.
type AttributeIndexBuildStats struct {
	SizeBytes      uint64
	DirectoryBytes uint64
	Entries        uint64
	Runs           uint64
	SkippedRuns    uint64
	Flushes        uint64
	RowGroups      uint64
}

// BuildAttributeIndex reads stored vParquet5 rows and writes an experimental attribute index.
func BuildAttributeIndex(pf *parquet.File, meta *backend.BlockMeta, output io.Writer, options AttributeIndexBuildOptions) (AttributeIndexBuildStats, error) {
	var stats AttributeIndexBuildStats
	if pf == nil {
		return stats, errors.New("attribute index input parquet file is nil")
	}
	if meta == nil {
		return stats, errors.New("attribute index block metadata is nil")
	}
	if meta.Version != VersionString {
		return stats, fmt.Errorf("attribute index requires %s, got %s", VersionString, meta.Version)
	}
	if output == nil {
		return stats, errors.New("attribute index output is nil")
	}
	if options.FlushBudgetBytes < 0 {
		return stats, errors.New("attribute index flush budget cannot be negative")
	}
	if options.FlushBudgetBytes == 0 {
		options.FlushBudgetBytes = defaultAttributeIndexFlushBudgetBytes
	}

	writer := &attributeIndexCountingWriter{writer: output}
	if err := writeAttributeIndexHeader(writer); err != nil {
		return stats, fmt.Errorf("writing attribute index header: %w", err)
	}

	directory := attributeIndexDirectory{
		Source: attributeIndexSource{
			TenantID:             meta.TenantID,
			BlockID:              uuid.UUID(meta.BlockID),
			DataSize:             meta.Size_,
			FooterSize:           uint64(meta.FooterSize),
			FooterHash:           options.FooterHash,
			DedicatedColumnsHash: meta.DedicatedColumnsHash(),
			WriterVersion:        attributeIndexFormatVersion,
			Scopes:               1<<attributeIndexScopeCount - 1,
		},
		RowGroups: uint32(len(pf.RowGroups())),
	}
	extractor := newAttributeIndexExtractor(meta.DedicatedColumns)
	buffers := newAttributeIndexBuffers()
	schema, _, _ := SchemaWithDynamicChanges(TraceSchemaConfig{DedicatedColumns: meta.DedicatedColumns, Options: meta.Options})

	for rowGroupIndex, rowGroup := range pf.RowGroups() {
		if err := readAttributeIndexRowGroup(rowGroup, schema, uint32(rowGroupIndex), extractor, buffers); err != nil {
			return stats, fmt.Errorf("reading parquet row group %d: %w", rowGroupIndex, err)
		}
		for scope := range attributeIndexScopeCount {
			buffer := &buffers[scope]
			if len(buffer.entries) > 0 && buffer.estimatedSize >= options.FlushBudgetBytes {
				if err := writeAttributeIndexFlush(writer, scope, buffer, &directory); err != nil {
					return stats, fmt.Errorf("writing %s attribute index flush: %w", scope, err)
				}
			}
		}
	}
	for scope := range attributeIndexScopeCount {
		if len(buffers[scope].entries) > 0 {
			if err := writeAttributeIndexFlush(writer, scope, &buffers[scope], &directory); err != nil {
				return stats, fmt.Errorf("writing final %s attribute index flush: %w", scope, err)
			}
		}
	}

	finalizeAttributeIndexKeys(&directory)
	directoryOffset := writer.offset
	encodedDirectory := marshalAttributeIndexDirectory(&directory)
	if err := writeAttributeIndexBytes(writer, encodedDirectory); err != nil {
		return stats, fmt.Errorf("writing attribute index directory: %w", err)
	}
	if err := writeAttributeIndexTrailer(writer, directoryOffset, uint64(len(encodedDirectory))); err != nil {
		return stats, fmt.Errorf("writing attribute index trailer: %w", err)
	}

	var skippedRuns uint64
	for i := range directory.Runs {
		if directory.Runs[i].Skipped {
			skippedRuns++
		}
	}
	stats = AttributeIndexBuildStats{
		SizeBytes:      writer.offset,
		DirectoryBytes: uint64(len(encodedDirectory)),
		Entries:        directory.Stats.Entries,
		Runs:           uint64(len(directory.Runs)),
		SkippedRuns:    skippedRuns,
		Flushes:        uint64(len(directory.Flushes)),
		RowGroups:      uint64(directory.RowGroups),
	}
	return stats, nil
}

type attributeIndexParquetSchema struct {
	schema *parquet.Schema
}

func (s attributeIndexParquetSchema) ConfigureReader(config *parquet.ReaderConfig) {
	config.Schema = s.schema
}

func readAttributeIndexRowGroup(rowGroup parquet.RowGroup, schema *parquet.Schema, rowGroupIndex uint32, extractor *attributeIndexExtractor, buffers *attributeIndexBuffers) error {
	reader := parquet.NewGenericRowGroupReader[Trace](rowGroup, attributeIndexParquetSchema{schema: schema})
	defer reader.Close()

	traces := make([]Trace, 128)
	for {
		count, readErr := reader.Read(traces)
		for i := range count {
			if err := extractor.addTrace(&traces[i], rowGroupIndex, buffers); err != nil {
				return err
			}
			traces[i] = Trace{}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
		if count == 0 {
			return io.ErrNoProgress
		}
	}
}

type attributeIndexCountingWriter struct {
	writer io.Writer
	offset uint64
}

func (w *attributeIndexCountingWriter) Write(data []byte) (int, error) {
	n, err := w.writer.Write(data)
	w.offset += uint64(n)
	return n, err
}

func writeAttributeIndexBytes(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func writeAttributeIndexFlush(writer *attributeIndexCountingWriter, scope attributeIndexScope, buffer *attributeIndexBuffer, directory *attributeIndexDirectory) error {
	entries := buffer.entries
	flush := attributeIndexFlush{
		Scope:         scope,
		FirstRowGroup: entries[0].rowGroup,
		LastRowGroup:  entries[len(entries)-1].rowGroup,
		FirstRun:      uint32(len(directory.Runs)),
		Offset:        writer.offset,
	}
	if len(directory.Runs) > math.MaxUint32 {
		return errors.New("too many attribute index runs")
	}

	sort.SliceStable(entries, func(i, j int) bool {
		a, b := &entries[i], &entries[j]
		if n := strings.Compare(a.key, b.key); n != 0 {
			return n < 0
		}
		if a.valueType != b.valueType {
			return a.valueType < b.valueType
		}
		if a.column != b.column {
			return !a.column
		}
		return a.rowGroup < b.rowGroup
	})

	for start := 0; start < len(entries); {
		end := start + 1
		for end < len(entries) && entries[end].key == entries[start].key && entries[end].valueType == entries[start].valueType && entries[end].column == entries[start].column {
			end++
		}
		runEntries := entries[start:end]
		dictionary, skip := attributeIndexAnalyzeRun(runEntries)
		var run attributeIndexRun
		if skip {
			rowGroups, err := attributeIndexRunRowGroups(runEntries)
			if err != nil {
				return err
			}
			run = attributeIndexRun{
				key:        runEntries[0].key,
				Scope:      scope,
				ValueType:  runEntries[0].valueType,
				EntryCount: uint64(len(runEntries)),
				Offset:     writer.offset,
				Column:     runEntries[0].column,
				Skipped:    true,
				RowGroups:  rowGroups,
			}
		} else {
			payload, rowGroups, err := encodeAttributeIndexRun(runEntries, dictionary)
			if err != nil {
				return err
			}
			body := payload.body()
			run = attributeIndexRun{
				key:                 runEntries[0].key,
				Scope:               scope,
				ValueType:           runEntries[0].valueType,
				EntryCount:          uint64(len(runEntries)),
				Offset:              writer.offset,
				Length:              uint64(len(body)),
				Dictionary:          dictionary,
				Column:              runEntries[0].column,
				DictionaryLength:    uint64(len(payload.dictionaryData)),
				DictionaryRawLength: payload.dictionaryRawLength,
				DictionaryChecksum:  attributeIndexChecksum(payload.dictionaryData),
				ValuesLength:        uint64(len(payload.valuesData)),
				ValuesRawLength:     payload.valuesRawLength,
				ValuesChecksum:      attributeIndexChecksum(payload.valuesData),
				RowGroups:           rowGroups,
			}
			if err := writeAttributeIndexBytes(writer, body); err != nil {
				return err
			}
		}
		directory.Runs = append(directory.Runs, run)
		flush.RunCount++
		directory.Stats.Entries += run.EntryCount
		directory.Stats.RunBytes += run.Length
		start = end
	}

	flush.Length = writer.offset - flush.Offset
	directory.Flushes = append(directory.Flushes, flush)
	buffer.entries = nil
	buffer.estimatedSize = 0
	return nil
}

type attributeIndexValueIdentity struct {
	stringValue string
	intValue    int64
	doubleBits  uint64
	boolValue   bool
}

const (
	attributeIndexSkipMinEntries       = 64
	attributeIndexSkipLargeMinEntries  = 4096
	attributeIndexSkipRatioNumerator   = 19 // >= 95% distinct at >= 64 entries
	attributeIndexSkipRatioDenominator = 20
	attributeIndexSkipLargeNumerator   = 9 // >= 90% distinct at >= 4096 entries
	attributeIndexSkipLargeDenominator = 10
)

func attributeIndexAnalyzeRun(entries []attributeIndexEntry) (useDictionary, skip bool) {
	if len(entries) <= 16 || entries[0].valueType == attributeIndexPresence || entries[0].valueType == attributeIndexBool {
		return true, false
	}
	values := make(map[attributeIndexValueIdentity]struct{}, len(entries))
	for i := range entries {
		entry := &entries[i]
		identity := attributeIndexValueIdentity{stringValue: entry.stringValue, intValue: entry.intValue, doubleBits: math.Float64bits(entry.doubleValue), boolValue: entry.boolValue}
		values[identity] = struct{}{}
	}
	n := len(entries)
	distinct := len(values)
	if (n >= attributeIndexSkipLargeMinEntries && distinct*attributeIndexSkipLargeDenominator >= n*attributeIndexSkipLargeNumerator) ||
		(n >= attributeIndexSkipMinEntries && distinct*attributeIndexSkipRatioDenominator >= n*attributeIndexSkipRatioNumerator) {
		return false, true
	}
	return distinct < n, false
}

func finalizeAttributeIndexKeys(directory *attributeIndexDirectory) {
	positions := make(map[string]int)
	for i := range directory.Runs {
		run := &directory.Runs[i]
		position, ok := positions[run.key]
		if !ok {
			position = len(directory.Keys)
			positions[run.key] = position
			directory.Keys = append(directory.Keys, attributeIndexKey{Key: run.key})
		}
		if run.ValueType > attributeIndexPresence {
			continue
		}
		mask := uint8(1 << run.ValueType)
		if run.Column {
			directory.Keys[position].ColumnTypes[run.Scope] |= mask
		} else {
			directory.Keys[position].GenericTypes[run.Scope] |= mask
		}
	}
	sort.Slice(directory.Keys, func(i, j int) bool {
		return strings.Compare(directory.Keys[i].Key, directory.Keys[j].Key) < 0
	})
	positions = make(map[string]int, len(directory.Keys))
	for i := range directory.Keys {
		positions[directory.Keys[i].Key] = i
	}
	for i := range directory.Runs {
		directory.Runs[i].KeyID = uint32(positions[directory.Runs[i].key])
	}
}
