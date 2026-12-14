package vparquet5

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"

	"github.com/golang/snappy"
	"github.com/google/uuid"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/parquet-go/parquet-go"
)

const (
	attributeIndexValueTypeCount      = 5
	attributeIndexEarlySwitchCount    = 512
	attributeIndexDictSwitchCount     = 4096
	attributeIndexMaxRecycledBufBytes = 1024 * 1024
	defaultAttributeIndexMaxBuffered  = 32 * 1024 * 1024
	defaultAttributeIndexMaxKeys      = 65536
)

var errAttributeIndexLimitExceeded = errors.New("attribute index safety limit exceeded")

// attributeIndexWriterOptions configures incremental attribute index generation.
type attributeIndexWriterOptions struct {
	// FlushBudgetBytes bounds buffered bytes per scope before flushing at a row-group boundary.
	// Zero flushes every scope at every row-group boundary (row-group-aligned flushes).
	FlushBudgetBytes int
	// MaxBufferedBytes triggers a mid-row-group safety flush at trace boundaries whenever total
	// buffered bytes across scopes reach this cap. Zero disables mid-row-group flushes.
	MaxBufferedBytes int
	// MaxUniqueKeys aborts index generation (fail-open) if distinct keys across the block exceed
	// this threshold, protecting against key cardinality bombs. Zero disables the limit.
	MaxUniqueKeys int
	// MaxIndexBytes aborts index generation (fail-open) if the written index exceeds this size.
	// Zero disables the limit.
	MaxIndexBytes int
	// IncludeIterators writes per-RG topology and per-run owners/attrIdx/elemIdx sections
	// gated by attributeIndexFeatureIterators.
	IncludeIterators bool
	// IncludeDictRGBitsets writes per-value row-group bitsets into multi-RG dictionaries
	// (gated by attributeIndexFeatureDictRGBitsets) and stores dictionary-only payloads for
	// dedicated columns so sharded SearchTagValuesV2 never reads valuesData.
	IncludeDictRGBitsets bool
	// SkipHighCardinalityRuns drops value/posting payloads for near-unique (GUID-like) runs
	// while keeping key presence and row-group metadata in the directory.
	SkipHighCardinalityRuns bool
}

// attributeIndexWriter builds an attribute index incrementally from stored Trace or raw parquet.Row inputs.
type attributeIndexWriter struct {
	output            *attributeIndexCountingWriter
	options           attributeIndexWriterOptions
	meta              *backend.BlockMeta
	directory         attributeIndexDirectory
	scopes            [attributeIndexScopeCount]attributeIndexScopeWriter
	dedicated         [attributeIndexScopeCount][]attributeIndexDedicatedSpec
	rawSchema         *attributeIndexRawSchema
	nextTrace         uint32
	nextOwner         [attributeIndexScopeCount]uint32
	rgFirstTrace      uint32
	rgFirstOwner      [attributeIndexScopeCount]uint32
	currentRowGroup   uint32
	rowGroupHasTraces bool
	topology          attributeIndexRowGroupTopologyData
	topoEncodeBuf     []byte
	snappyDst         []byte
	dictScratch       attributeIndexEncoder
	runFreeList       []*attributeIndexRunBuilder
	blockKeys         map[string]struct{}
	limitExceeded     bool
	peakBufferedBytes int
	midRGFlushes      int
}

type attributeIndexDedicatedSpec struct {
	key         string
	columnType  backend.DedicatedColumnType
	columnIndex int
}

type attributeIndexScopeWriter struct {
	keys           map[string]uint32
	keyNames       []string
	slots          [][2][attributeIndexValueTypeCount]*attributeIndexRunBuilder
	activeRuns     []*attributeIndexRunBuilder
	estimatedBytes int
}

type attributeIndexRunBuilder struct {
	keyID       uint32
	key         string
	scope       attributeIndexScope
	valueType   attributeIndexValueType
	column      bool
	count       uint64
	rowGroups   []attributeIndexRunRowGroup
	lastRG      uint32
	hasRG       bool
	useDict     bool
	skipped     bool
	strDict     map[string]uint32
	strVals     []string
	lastStr     string
	lastStrCode uint32
	hasLastStr  bool
	intDict     map[int64]uint32
	intVals     []int64
	dblDict     map[uint64]uint32
	dblVals     []uint64
	boolDict    [2]int32
	boolVals    []bool
	valLastRG   []uint32
	valRGPairs  []uint32
	codesBuf    []byte
	rawBuf      []byte
	lastOwner   uint32
	hasOwner    bool
	ownersBuf   []byte
	attrIdxBuf  []byte
	elemIdxBuf  []byte
	hasArray    bool
}

type attributeIndexRowGroupTopologyData struct {
	traceFirstResource []uint32
	resourceFirstScope []uint32
	scopeFirstSpan     []uint32
	spanFirstEvent     []uint32
	spanFirstLink      []uint32
}

func (t *attributeIndexRowGroupTopologyData) reset() {
	t.traceFirstResource = t.traceFirstResource[:0]
	t.resourceFirstScope = t.resourceFirstScope[:0]
	t.scopeFirstSpan = t.scopeFirstSpan[:0]
	t.spanFirstEvent = t.spanFirstEvent[:0]
	t.spanFirstLink = t.spanFirstLink[:0]
}

func encodeAttributeIndexTopology(t *attributeIndexRowGroupTopologyData, rawBuf, snappyDst []byte) (compressed []byte, rawLen uint64) {
	rawBuf = rawBuf[:0]
	appendDeltas := func(vals []uint32) {
		rawBuf = binary.AppendUvarint(rawBuf, uint64(len(vals)))
		var prev uint32
		for _, v := range vals {
			rawBuf = binary.AppendUvarint(rawBuf, uint64(v-prev))
			prev = v
		}
	}
	appendDeltas(t.traceFirstResource)
	appendDeltas(t.resourceFirstScope)
	appendDeltas(t.scopeFirstSpan)
	appendDeltas(t.spanFirstEvent)
	appendDeltas(t.spanFirstLink)
	return snappy.Encode(snappyDst[:cap(snappyDst)], rawBuf), uint64(len(rawBuf))
}

func decodeAttributeIndexTopology(compressed []byte, rawLen uint64) (*attributeIndexRowGroupTopologyData, error) {
	return decodeAttributeIndexTopologyForScope(compressed, rawLen, attributeIndexScopeLink)
}

func decodeAttributeIndexTopologyForScope(compressed []byte, rawLen uint64, maxScope attributeIndexScope) (*attributeIndexRowGroupTopologyData, error) {
	raw, err := decodeAttributeIndexSection(compressed, rawLen)
	if err != nil {
		return nil, fmt.Errorf("decoding attribute index topology: %w", err)
	}
	d := attributeIndexDecoder{data: raw}
	readDeltas := func() ([]uint32, error) {
		n, err := d.count(attributeIndexMaxEntries)
		if err != nil {
			return nil, err
		}
		out := make([]uint32, n)
		var acc uint64
		for i := range out {
			delta, err := d.uvarint()
			if err != nil {
				return nil, err
			}
			acc += delta
			if acc > math.MaxUint32 {
				return nil, errors.New("attribute index topology ordinal overflows uint32")
			}
			out[i] = uint32(acc)
		}
		return out, nil
	}
	var topo attributeIndexRowGroupTopologyData
	if topo.traceFirstResource, err = readDeltas(); err != nil {
		return nil, err
	}
	if maxScope < attributeIndexScopeInstrumentation {
		return &topo, nil
	}
	if topo.resourceFirstScope, err = readDeltas(); err != nil {
		return nil, err
	}
	if maxScope < attributeIndexScopeSpan {
		return &topo, nil
	}
	if topo.scopeFirstSpan, err = readDeltas(); err != nil {
		return nil, err
	}
	if maxScope < attributeIndexScopeEvent {
		return &topo, nil
	}
	if topo.spanFirstEvent, err = readDeltas(); err != nil {
		return nil, err
	}
	if maxScope < attributeIndexScopeLink {
		return &topo, nil
	}
	if topo.spanFirstLink, err = readDeltas(); err != nil {
		return nil, err
	}
	if d.remaining() != 0 {
		return nil, errors.New("trailing data in attribute index topology")
	}
	return &topo, nil
}

func newAttributeIndexWriter(meta *backend.BlockMeta, schema *parquet.Schema, output io.Writer, options attributeIndexWriterOptions) (*attributeIndexWriter, error) {
	if meta == nil {
		return nil, errors.New("attribute index block metadata is nil")
	}
	if output == nil {
		return nil, errors.New("attribute index output is nil")
	}
	if options.FlushBudgetBytes < 0 {
		return nil, errors.New("attribute index flush budget cannot be negative")
	}

	var featureFlags uint16
	if options.IncludeIterators {
		featureFlags |= attributeIndexFeatureIterators
	}
	if options.IncludeDictRGBitsets {
		featureFlags |= attributeIndexFeatureDictRGBitsets
	}

	w := &attributeIndexWriter{
		output:  &attributeIndexCountingWriter{writer: output},
		options: options,
		meta:    meta,
		directory: attributeIndexDirectory{
			FeatureFlags: featureFlags,
			Source: attributeIndexSource{
				TenantID:             meta.TenantID,
				BlockID:              uuid.UUID(meta.BlockID),
				DedicatedColumnsHash: meta.DedicatedColumnsHash(),
				WriterVersion:        attributeIndexFormatVersion,
				Scopes:               1<<attributeIndexScopeCount - 1,
			},
		},
	}
	for scope := range attributeIndexScopeCount {
		w.scopes[scope].keys = make(map[string]uint32)
	}
	if options.MaxUniqueKeys > 0 {
		w.blockKeys = make(map[string]struct{}, min(options.MaxUniqueKeys, 256))
	}

	initDedicated := func(scope attributeIndexScope, dcScope backend.DedicatedColumnScope) {
		mapping := dedicatedColumnsToColumnMapping(meta.DedicatedColumns, dcScope)
		var specs []attributeIndexDedicatedSpec
		for key, col := range mapping.items() {
			specs = append(specs, attributeIndexDedicatedSpec{
				key:         key,
				columnType:  col.Type,
				columnIndex: col.ColumnIndex,
			})
		}
		sort.Slice(specs, func(i, j int) bool {
			return specs[i].key < specs[j].key
		})
		w.dedicated[scope] = specs
	}
	initDedicated(attributeIndexScopeResource, backend.DedicatedColumnScopeResource)
	initDedicated(attributeIndexScopeSpan, backend.DedicatedColumnScopeSpan)
	initDedicated(attributeIndexScopeEvent, backend.DedicatedColumnScopeEvent)

	if schema != nil {
		rawSchema, err := newAttributeIndexRawSchema(schema, meta.DedicatedColumns)
		if err != nil {
			return nil, fmt.Errorf("resolving parquet schema for attribute index: %w", err)
		}
		w.rawSchema = rawSchema
	}

	if err := writeAttributeIndexHeaderWithFlags(w.output, featureFlags); err != nil {
		return nil, fmt.Errorf("writing attribute index header: %w", err)
	}
	return w, nil
}

// BuildAttributeIndexWithOptions builds an attribute index from a Parquet file using the incremental writer.
func BuildAttributeIndexWithOptions(pf *parquet.File, meta *backend.BlockMeta, output io.Writer, footerHash [32]byte, options attributeIndexWriterOptions) (AttributeIndexBuildStats, error) {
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
	schema, _, _ := SchemaWithDynamicChanges(TraceSchemaConfig{DedicatedColumns: meta.DedicatedColumns, Options: meta.Options})
	w, err := newAttributeIndexWriter(meta, schema, output, options)
	if err != nil {
		return stats, err
	}
	traces := make([]Trace, 128)
	for rgIdx, rowGroup := range pf.RowGroups() {
		reader := parquet.NewGenericRowGroupReader[Trace](rowGroup, attributeIndexParquetSchema{schema: schema})
		for {
			count, readErr := reader.Read(traces)
			for i := range count {
				if err := w.AddTrace(&traces[i]); err != nil {
					_ = reader.Close()
					return stats, fmt.Errorf("indexing row group %d: %w", rgIdx, err)
				}
				traces[i] = Trace{}
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					break
				}
				_ = reader.Close()
				return stats, fmt.Errorf("reading parquet row group %d: %w", rgIdx, readErr)
			}
			if count == 0 {
				_ = reader.Close()
				return stats, io.ErrNoProgress
			}
		}
		_ = reader.Close()
		if err := w.EndRowGroup(); err != nil {
			return stats, fmt.Errorf("closing attribute index row group %d: %w", rgIdx, err)
		}
	}
	return w.Complete(meta.Size_, meta.FooterSize, footerHash)
}

func (w *attributeIndexWriter) takeOwner(scope attributeIndexScope) (uint32, error) {
	if w.nextOwner[scope] == math.MaxUint32 {
		return 0, fmt.Errorf("too many %s owners to build attribute index", scope)
	}
	owner := w.nextOwner[scope]
	w.nextOwner[scope]++
	return owner, nil
}

func (w *attributeIndexWriter) trackBlockKey(key string) {
	if w.blockKeys == nil {
		return
	}
	if _, exists := w.blockKeys[key]; exists {
		return
	}
	w.blockKeys[key] = struct{}{}
	if len(w.blockKeys) > w.options.MaxUniqueKeys {
		w.limitExceeded = true
	}
}

func (w *attributeIndexWriter) acquireRunBuilder(keyID uint32, key string, scope attributeIndexScope, valueType attributeIndexValueType, column bool) *attributeIndexRunBuilder {
	var run *attributeIndexRunBuilder
	if n := len(w.runFreeList); n > 0 {
		run = w.runFreeList[n-1]
		w.runFreeList[n-1] = nil
		w.runFreeList = w.runFreeList[:n-1]
	} else {
		run = &attributeIndexRunBuilder{}
	}
	run.keyID = keyID
	run.key = key
	run.scope = scope
	run.valueType = valueType
	run.column = column
	run.count = 0
	run.rowGroups = run.rowGroups[:0]
	run.lastRG = 0
	run.hasRG = false
	run.useDict = true
	run.hasLastStr = false
	run.lastStr = ""
	run.lastStrCode = 0
	run.boolDict = [2]int32{-1, -1}
	run.lastOwner = 0
	run.hasOwner = false
	run.hasArray = false
	return run
}

func (w *attributeIndexWriter) recycleRunBuilder(run *attributeIndexRunBuilder) {
	run.key = ""
	run.lastStr = ""
	run.hasLastStr = false
	if run.strDict != nil {
		if len(run.strDict) > 1024 {
			run.strDict = nil
		} else {
			clear(run.strDict)
		}
	}
	if cap(run.strVals) > 1024 {
		run.strVals = nil
	} else {
		clear(run.strVals)
		run.strVals = run.strVals[:0]
	}
	if run.intDict != nil {
		if len(run.intDict) > 1024 {
			run.intDict = nil
		} else {
			clear(run.intDict)
		}
	}
	if cap(run.intVals) > 1024 {
		run.intVals = nil
	} else {
		run.intVals = run.intVals[:0]
	}
	if run.dblDict != nil {
		if len(run.dblDict) > 1024 {
			run.dblDict = nil
		} else {
			clear(run.dblDict)
		}
	}
	if cap(run.dblVals) > 1024 {
		run.dblVals = nil
	} else {
		run.dblVals = run.dblVals[:0]
	}
	run.boolVals = run.boolVals[:0]
	resetBuf := func(b []byte) []byte {
		if cap(b) > attributeIndexMaxRecycledBufBytes {
			return nil
		}
		return b[:0]
	}
	run.codesBuf = resetBuf(run.codesBuf)
	run.rawBuf = resetBuf(run.rawBuf)
	run.ownersBuf = resetBuf(run.ownersBuf)
	run.attrIdxBuf = resetBuf(run.attrIdxBuf)
	run.elemIdxBuf = resetBuf(run.elemIdxBuf)
	if cap(run.valLastRG) > 1024 {
		run.valLastRG = nil
	} else {
		run.valLastRG = run.valLastRG[:0]
	}
	if cap(run.valRGPairs) > 4096 {
		run.valRGPairs = nil
	} else {
		run.valRGPairs = run.valRGPairs[:0]
	}
	run.rowGroups = nil // transferred to directory.Runs
	run.skipped = false
	if len(w.runFreeList) < 1024 {
		w.runFreeList = append(w.runFreeList, run)
	}
}

func (w *attributeIndexWriter) getRun(scope attributeIndexScope, keyBytes []byte, keyStr string, valueType attributeIndexValueType, column bool) *attributeIndexRunBuilder {
	sw := &w.scopes[scope]
	var keyID uint32
	var ok bool
	if keyBytes != nil {
		keyID, ok = sw.keys[string(keyBytes)]
		if !ok {
			copied := string(keyBytes)
			keyID = uint32(len(sw.keyNames))
			sw.keys[copied] = keyID
			sw.keyNames = append(sw.keyNames, copied)
			sw.slots = append(sw.slots, [2][attributeIndexValueTypeCount]*attributeIndexRunBuilder{})
			sw.estimatedBytes += len(copied) + 64
			w.trackBlockKey(copied)
		}
	} else {
		keyID, ok = sw.keys[keyStr]
		if !ok {
			keyID = uint32(len(sw.keyNames))
			sw.keys[keyStr] = keyID
			sw.keyNames = append(sw.keyNames, keyStr)
			sw.slots = append(sw.slots, [2][attributeIndexValueTypeCount]*attributeIndexRunBuilder{})
			sw.estimatedBytes += len(keyStr) + 64
			w.trackBlockKey(keyStr)
		}
	}

	colIdx := 0
	if column {
		colIdx = 1
	}
	run := sw.slots[keyID][colIdx][valueType]
	if run != nil {
		return run
	}
	run = w.acquireRunBuilder(keyID, sw.keyNames[keyID], scope, valueType, column)
	sw.slots[keyID][colIdx][valueType] = run
	sw.activeRuns = append(sw.activeRuns, run)
	return run
}

func (w *attributeIndexWriter) totalEstimatedBytes() int {
	total := 0
	for scope := range attributeIndexScopeCount {
		total += w.scopes[scope].estimatedBytes
	}
	return total
}

// maybeFlushMidRowGroup enforces MaxUniqueKeys and MaxBufferedBytes at trace boundaries.
func (w *attributeIndexWriter) maybeFlushMidRowGroup() error {
	if w.limitExceeded {
		return errAttributeIndexLimitExceeded
	}
	total := w.totalEstimatedBytes()
	if total > w.peakBufferedBytes {
		w.peakBufferedBytes = total
	}
	for w.options.MaxBufferedBytes > 0 && total >= w.options.MaxBufferedBytes {
		bestScope := attributeIndexScope(0)
		bestBytes := 0
		for scope := range attributeIndexScopeCount {
			sw := &w.scopes[scope]
			if len(sw.activeRuns) > 0 && sw.estimatedBytes > bestBytes {
				bestBytes = sw.estimatedBytes
				bestScope = scope
			}
		}
		if bestBytes == 0 {
			break
		}
		if err := w.flushScope(bestScope); err != nil {
			return err
		}
		w.midRGFlushes++
		total -= bestBytes
	}
	return nil
}

func appendSmallUvarint(buf []byte, v uint64) []byte {
	if v < 0x80 {
		return append(buf, byte(v))
	}
	return binary.AppendUvarint(buf, v)
}

func (w *attributeIndexWriter) isDictOnlyColumn(run *attributeIndexRunBuilder) bool {
	return run.column && w.options.IncludeDictRGBitsets && w.options.SkipHighCardinalityRuns
}

func (w *attributeIndexWriter) markRunSkipped(run *attributeIndexRunBuilder) {
	run.skipped = true
	run.useDict = false
	run.strDict = nil
	run.strVals = nil
	run.lastStr = ""
	run.hasLastStr = false
	run.intDict = nil
	run.intVals = nil
	run.dblDict = nil
	run.dblVals = nil
	run.boolVals = nil
	run.valLastRG = nil
	run.valRGPairs = nil
	run.codesBuf = nil
	run.rawBuf = nil
	run.ownersBuf = nil
	run.attrIdxBuf = nil
	run.elemIdxBuf = nil
	run.hasArray = false
}

func (w *attributeIndexWriter) recordCodeRG(run *attributeIndexRunBuilder, code uint32) int {
	rgTag := w.currentRowGroup + 1
	if int(code) >= len(run.valLastRG) {
		run.valLastRG = append(run.valLastRG, make([]uint32, int(code)+1-len(run.valLastRG))...)
	}
	if run.valLastRG[code] == rgTag {
		return 0
	}
	run.valLastRG[code] = rgTag
	run.valRGPairs = append(run.valRGPairs, code, w.currentRowGroup)
	return 8
}

func (w *attributeIndexWriter) recordEntryMeta(run *attributeIndexRunBuilder, owner uint32, attrIdx int32, elemIdx uint32) int {
	if !run.hasRG || run.lastRG != w.currentRowGroup {
		run.rowGroups = append(run.rowGroups, attributeIndexRunRowGroup{
			rowGroup:   w.currentRowGroup,
			firstEntry: run.count,
		})
		run.lastRG = w.currentRowGroup
		run.hasRG = true
	}
	if run.skipped {
		run.count++
		return 0
	}
	added := 0
	if w.options.IncludeIterators && !w.isDictOnlyColumn(run) {
		delta := owner
		if run.hasOwner {
			delta = owner - run.lastOwner
		}
		run.lastOwner = owner
		run.hasOwner = true
		before := len(run.ownersBuf)
		run.ownersBuf = appendSmallUvarint(run.ownersBuf, uint64(delta))
		added += len(run.ownersBuf) - before

		if !run.column {
			before = len(run.attrIdxBuf)
			run.attrIdxBuf = appendSmallUvarint(run.attrIdxBuf, uint64(attrIdx))
			added += len(run.attrIdxBuf) - before
		}
		if elemIdx > 0 || run.hasArray {
			if !run.hasArray {
				run.hasArray = true
				run.elemIdxBuf = make([]byte, run.count, run.count+16)
				added += int(run.count)
			}
			before = len(run.elemIdxBuf)
			run.elemIdxBuf = appendSmallUvarint(run.elemIdxBuf, uint64(elemIdx))
			added += len(run.elemIdxBuf) - before
		}
	}
	run.count++
	return added
}

func (w *attributeIndexWriter) addPresence(scope attributeIndexScope, keyBytes []byte, keyStr string, column bool, owner uint32, attrIdx int32) {
	run := w.getRun(scope, keyBytes, keyStr, attributeIndexPresence, column)
	added := w.recordEntryMeta(run, owner, attrIdx, 0)
	w.scopes[scope].estimatedBytes += added
}

func shouldSwitchDictToRaw(count, distinct uint64) bool {
	if count == attributeIndexEarlySwitchCount {
		return distinct*20 >= count*19 // >= 95% unique at 512 entries
	}
	if count == attributeIndexDictSwitchCount {
		return distinct*10 >= count*9 // >= 90% unique at 4096 entries
	}
	return false
}

func (w *attributeIndexWriter) addString(scope attributeIndexScope, keyBytes []byte, keyStr string, column bool, owner uint32, attrIdx int32, elemIdx uint32, valBytes []byte, valStr string) {
	run := w.getRun(scope, keyBytes, keyStr, attributeIndexString, column)
	added := w.recordEntryMeta(run, owner, attrIdx, elemIdx)
	if run.skipped {
		return
	}
	if run.useDict {
		var code uint32
		if run.hasLastStr && ((valBytes != nil && string(valBytes) == run.lastStr) || (valBytes == nil && valStr == run.lastStr)) {
			code = run.lastStrCode
		} else {
			if run.strDict == nil {
				run.strDict = make(map[string]uint32, 8)
			}
			var ok bool
			if valBytes != nil {
				code, ok = run.strDict[string(valBytes)]
				if !ok {
					copied := string(valBytes)
					code = uint32(len(run.strVals))
					run.strDict[copied] = code
					run.strVals = append(run.strVals, copied)
					added += len(copied) + 32
				}
			} else {
				code, ok = run.strDict[valStr]
				if !ok {
					code = uint32(len(run.strVals))
					run.strDict[valStr] = code
					run.strVals = append(run.strVals, valStr)
					added += len(valStr) + 32
				}
			}
			run.lastStr = run.strVals[code]
			run.lastStrCode = code
			run.hasLastStr = true
		}
		if w.isDictOnlyColumn(run) {
			added += w.recordCodeRG(run, code)
		} else {
			before := len(run.codesBuf)
			run.codesBuf = appendSmallUvarint(run.codesBuf, uint64(code))
			added += len(run.codesBuf) - before
		}

		if shouldSwitchDictToRaw(run.count, uint64(len(run.strVals))) {
			if w.options.SkipHighCardinalityRuns {
				w.markRunSkipped(run)
				return
			}
			run.switchStringToRaw()
		}
	} else {
		before := len(run.rawBuf)
		if valBytes != nil {
			run.rawBuf = appendSmallUvarint(run.rawBuf, uint64(len(valBytes)))
			run.rawBuf = append(run.rawBuf, valBytes...)
		} else {
			run.rawBuf = appendSmallUvarint(run.rawBuf, uint64(len(valStr)))
			run.rawBuf = append(run.rawBuf, valStr...)
		}
		added += len(run.rawBuf) - before
	}
	w.scopes[scope].estimatedBytes += added
}

func (r *attributeIndexRunBuilder) switchStringToRaw() {
	r.rawBuf = make([]byte, 0, len(r.codesBuf)*8)
	d := attributeIndexDecoder{data: r.codesBuf}
	for range r.count {
		code, err := d.uvarint()
		if err != nil {
			return
		}
		s := r.strVals[code]
		r.rawBuf = binary.AppendUvarint(r.rawBuf, uint64(len(s)))
		r.rawBuf = append(r.rawBuf, s...)
	}
	r.useDict = false
	r.strDict = nil
	r.strVals = nil
	r.lastStr = ""
	r.hasLastStr = false
	r.codesBuf = nil
}

func (w *attributeIndexWriter) addInt(scope attributeIndexScope, keyBytes []byte, keyStr string, column bool, owner uint32, attrIdx int32, elemIdx uint32, val int64) {
	run := w.getRun(scope, keyBytes, keyStr, attributeIndexInt, column)
	added := w.recordEntryMeta(run, owner, attrIdx, elemIdx)
	if run.skipped {
		return
	}
	if run.useDict {
		if run.intDict == nil {
			run.intDict = make(map[int64]uint32, 8)
		}
		code, ok := run.intDict[val]
		if !ok {
			code = uint32(len(run.intVals))
			run.intDict[val] = code
			run.intVals = append(run.intVals, val)
			added += 24
		}
		if w.isDictOnlyColumn(run) {
			added += w.recordCodeRG(run, code)
		} else {
			before := len(run.codesBuf)
			run.codesBuf = appendSmallUvarint(run.codesBuf, uint64(code))
			added += len(run.codesBuf) - before
		}

		if shouldSwitchDictToRaw(run.count, uint64(len(run.intVals))) {
			if w.options.SkipHighCardinalityRuns {
				w.markRunSkipped(run)
				return
			}
			run.switchIntToRaw()
		}
	} else {
		before := len(run.rawBuf)
		run.rawBuf = binary.AppendVarint(run.rawBuf, val)
		added += len(run.rawBuf) - before
	}
	w.scopes[scope].estimatedBytes += added
}

func (r *attributeIndexRunBuilder) switchIntToRaw() {
	r.rawBuf = make([]byte, 0, len(r.codesBuf)*2)
	d := attributeIndexDecoder{data: r.codesBuf}
	for range r.count {
		code, err := d.uvarint()
		if err != nil {
			return
		}
		r.rawBuf = binary.AppendVarint(r.rawBuf, r.intVals[code])
	}
	r.useDict = false
	r.intDict = nil
	r.intVals = nil
	r.codesBuf = nil
}

func (w *attributeIndexWriter) addDouble(scope attributeIndexScope, keyBytes []byte, keyStr string, column bool, owner uint32, attrIdx int32, elemIdx uint32, val float64) {
	bits := math.Float64bits(val)
	run := w.getRun(scope, keyBytes, keyStr, attributeIndexDouble, column)
	added := w.recordEntryMeta(run, owner, attrIdx, elemIdx)
	if run.skipped {
		return
	}
	if run.useDict {
		if run.dblDict == nil {
			run.dblDict = make(map[uint64]uint32, 8)
		}
		code, ok := run.dblDict[bits]
		if !ok {
			code = uint32(len(run.dblVals))
			run.dblDict[bits] = code
			run.dblVals = append(run.dblVals, bits)
			added += 24
		}
		if w.isDictOnlyColumn(run) {
			added += w.recordCodeRG(run, code)
		} else {
			before := len(run.codesBuf)
			run.codesBuf = appendSmallUvarint(run.codesBuf, uint64(code))
			added += len(run.codesBuf) - before
		}

		if shouldSwitchDictToRaw(run.count, uint64(len(run.dblVals))) {
			if w.options.SkipHighCardinalityRuns {
				w.markRunSkipped(run)
				return
			}
			run.switchDoubleToRaw()
		}
	} else {
		before := len(run.rawBuf)
		run.rawBuf = binary.LittleEndian.AppendUint64(run.rawBuf, bits)
		added += len(run.rawBuf) - before
	}
	w.scopes[scope].estimatedBytes += added
}

func (r *attributeIndexRunBuilder) switchDoubleToRaw() {
	r.rawBuf = make([]byte, 0, r.count*8)
	d := attributeIndexDecoder{data: r.codesBuf}
	for range r.count {
		code, err := d.uvarint()
		if err != nil {
			return
		}
		r.rawBuf = binary.LittleEndian.AppendUint64(r.rawBuf, r.dblVals[code])
	}
	r.useDict = false
	r.dblDict = nil
	r.dblVals = nil
	r.codesBuf = nil
}

func (w *attributeIndexWriter) addBool(scope attributeIndexScope, keyBytes []byte, keyStr string, column bool, owner uint32, attrIdx int32, elemIdx uint32, val bool) {
	run := w.getRun(scope, keyBytes, keyStr, attributeIndexBool, column)
	added := w.recordEntryMeta(run, owner, attrIdx, elemIdx)
	if run.skipped {
		return
	}
	slot := 0
	if val {
		slot = 1
	}
	code := run.boolDict[slot]
	if code < 0 {
		code = int32(len(run.boolVals))
		run.boolDict[slot] = code
		run.boolVals = append(run.boolVals, val)
	}
	if w.isDictOnlyColumn(run) {
		added += w.recordCodeRG(run, uint32(code))
	} else {
		before := len(run.codesBuf)
		run.codesBuf = binary.AppendUvarint(run.codesBuf, uint64(code))
		added += len(run.codesBuf) - before
	}
	w.scopes[scope].estimatedBytes += added
}

func (w *attributeIndexWriter) startRowGroupIfNeeded() {
	if w.rowGroupHasTraces {
		return
	}
	w.rowGroupHasTraces = true
	w.rgFirstTrace = w.nextTrace
	w.rgFirstOwner = w.nextOwner
}

// AddTrace indexes one stored vParquet5 Trace incrementally.
func (w *attributeIndexWriter) AddTrace(trace *Trace) error {
	w.startRowGroupIfNeeded()
	if w.nextTrace == math.MaxUint32 {
		return errors.New("too many traces to build attribute index")
	}
	w.nextTrace++

	if w.options.IncludeIterators {
		w.topology.traceFirstResource = append(w.topology.traceFirstResource, w.nextOwner[attributeIndexScopeResource]-w.rgFirstOwner[attributeIndexScopeResource])
	}
	for i := range trace.ResourceSpans {
		rs := &trace.ResourceSpans[i]
		owner, err := w.takeOwner(attributeIndexScopeResource)
		if err != nil {
			return err
		}
		if w.options.IncludeIterators {
			w.topology.resourceFirstScope = append(w.topology.resourceFirstScope, w.nextOwner[attributeIndexScopeInstrumentation]-w.rgFirstOwner[attributeIndexScopeInstrumentation])
		}
		if err := w.addGenericAttrsFromTrace(attributeIndexScopeResource, owner, rs.Resource.Attrs); err != nil {
			return err
		}
		if rs.Resource.ServiceName != "" {
			w.addString(attributeIndexScopeResource, nil, LabelServiceName, true, owner, attributeIndexColumn, 0, nil, rs.Resource.ServiceName)
		}
		w.addDedicatedAttrsFromTrace(attributeIndexScopeResource, owner, &rs.Resource.DedicatedAttributes)

		for j := range rs.ScopeSpans {
			ss := &rs.ScopeSpans[j]
			scopeOwner, err := w.takeOwner(attributeIndexScopeInstrumentation)
			if err != nil {
				return err
			}
			if w.options.IncludeIterators {
				w.topology.scopeFirstSpan = append(w.topology.scopeFirstSpan, w.nextOwner[attributeIndexScopeSpan]-w.rgFirstOwner[attributeIndexScopeSpan])
			}
			if err := w.addGenericAttrsFromTrace(attributeIndexScopeInstrumentation, scopeOwner, ss.Scope.Attrs); err != nil {
				return err
			}

			for k := range ss.Spans {
				span := &ss.Spans[k]
				spanOwner, err := w.takeOwner(attributeIndexScopeSpan)
				if err != nil {
					return err
				}
				if w.options.IncludeIterators {
					w.topology.spanFirstEvent = append(w.topology.spanFirstEvent, w.nextOwner[attributeIndexScopeEvent]-w.rgFirstOwner[attributeIndexScopeEvent])
					w.topology.spanFirstLink = append(w.topology.spanFirstLink, w.nextOwner[attributeIndexScopeLink]-w.rgFirstOwner[attributeIndexScopeLink])
				}
				if err := w.addGenericAttrsFromTrace(attributeIndexScopeSpan, spanOwner, span.Attrs); err != nil {
					return err
				}
				w.addDedicatedAttrsFromTrace(attributeIndexScopeSpan, spanOwner, &span.DedicatedAttributes)

				for l := range span.Events {
					event := &span.Events[l]
					eventOwner, err := w.takeOwner(attributeIndexScopeEvent)
					if err != nil {
						return err
					}
					if err := w.addGenericAttrsFromTrace(attributeIndexScopeEvent, eventOwner, event.Attrs); err != nil {
						return err
					}
					w.addDedicatedAttrsFromTrace(attributeIndexScopeEvent, eventOwner, &event.DedicatedAttributes)
				}

				for l := range span.Links {
					linkOwner, err := w.takeOwner(attributeIndexScopeLink)
					if err != nil {
						return err
					}
					if err := w.addGenericAttrsFromTrace(attributeIndexScopeLink, linkOwner, span.Links[l].Attrs); err != nil {
						return err
					}
				}
			}
		}
	}
	return w.maybeFlushMidRowGroup()
}

func (w *attributeIndexWriter) addGenericAttrsFromTrace(scope attributeIndexScope, owner uint32, attrs []Attribute) error {
	for i := range attrs {
		if i > math.MaxInt32 {
			return fmt.Errorf("too many generic attributes on %s owner %d", scope, owner)
		}
		attr := &attrs[i]
		attrIdx := int32(i)
		typedValues := 0
		if len(attr.Value) > 0 {
			typedValues++
		}
		if len(attr.ValueInt) > 0 {
			typedValues++
		}
		if len(attr.ValueDouble) > 0 {
			typedValues++
		}
		if len(attr.ValueBool) > 0 {
			typedValues++
		}
		if typedValues > 1 || (typedValues == 1 && attr.ValueUnsupported != nil) {
			return fmt.Errorf("indexing %s attribute %q on owner %d: stored attribute has multiple typed values", scope, attr.Key, owner)
		}
		if attr.ValueUnsupported != nil || typedValues == 0 {
			w.addPresence(scope, nil, attr.Key, false, owner, attrIdx)
			continue
		}
		switch {
		case len(attr.Value) > 0:
			for elemIdx, v := range attr.Value {
				w.addString(scope, nil, attr.Key, false, owner, attrIdx, uint32(elemIdx), nil, v)
			}
		case len(attr.ValueInt) > 0:
			for elemIdx, v := range attr.ValueInt {
				w.addInt(scope, nil, attr.Key, false, owner, attrIdx, uint32(elemIdx), v)
			}
		case len(attr.ValueDouble) > 0:
			for elemIdx, v := range attr.ValueDouble {
				w.addDouble(scope, nil, attr.Key, false, owner, attrIdx, uint32(elemIdx), v)
			}
		default:
			for elemIdx, v := range attr.ValueBool {
				w.addBool(scope, nil, attr.Key, false, owner, attrIdx, uint32(elemIdx), v)
			}
		}
	}
	return nil
}

func (w *attributeIndexWriter) addDedicatedAttrsFromTrace(scope attributeIndexScope, owner uint32, attrs *DedicatedAttributes) {
	for _, spec := range w.dedicated[scope] {
		switch spec.columnType {
		case backend.DedicatedColumnTypeString:
			for elemIdx, v := range dedicatedStringSlice(attrs, spec.columnIndex) {
				w.addString(scope, nil, spec.key, true, owner, attributeIndexColumn, uint32(elemIdx), nil, v)
			}
		case backend.DedicatedColumnTypeInt:
			for elemIdx, v := range dedicatedIntSlice(attrs, spec.columnIndex) {
				w.addInt(scope, nil, spec.key, true, owner, attributeIndexColumn, uint32(elemIdx), v)
			}
		}
	}
}

func dedicatedStringSlice(attrs *DedicatedAttributes, index int) []string {
	switch index {
	case 0:
		return attrs.String01
	case 1:
		return attrs.String02
	case 2:
		return attrs.String03
	case 3:
		return attrs.String04
	case 4:
		return attrs.String05
	case 5:
		return attrs.String06
	case 6:
		return attrs.String07
	case 7:
		return attrs.String08
	case 8:
		return attrs.String09
	case 9:
		return attrs.String10
	case 10:
		return attrs.String11
	case 11:
		return attrs.String12
	case 12:
		return attrs.String13
	case 13:
		return attrs.String14
	case 14:
		return attrs.String15
	case 15:
		return attrs.String16
	case 16:
		return attrs.String17
	case 17:
		return attrs.String18
	case 18:
		return attrs.String19
	case 19:
		return attrs.String20
	default:
		return nil
	}
}

func dedicatedIntSlice(attrs *DedicatedAttributes, index int) []int64 {
	switch index {
	case 0:
		return attrs.Int01
	case 1:
		return attrs.Int02
	case 2:
		return attrs.Int03
	case 3:
		return attrs.Int04
	case 4:
		return attrs.Int05
	default:
		return nil
	}
}

// EndRowGroup closes the current row group, writes its topology, and flushes scopes over budget.
func (w *attributeIndexWriter) EndRowGroup() error {
	if !w.rowGroupHasTraces {
		return nil
	}
	if total := w.totalEstimatedBytes(); total > w.peakBufferedBytes {
		w.peakBufferedBytes = total
	}
	if w.options.IncludeIterators {
		topoOffset := w.output.offset
		compressed, rawLen := encodeAttributeIndexTopology(&w.topology, w.topoEncodeBuf, w.snappyDst)
		w.snappyDst = compressed[:0]
		if err := writeAttributeIndexBytes(w.output, compressed); err != nil {
			return fmt.Errorf("writing attribute index topology: %w", err)
		}
		if w.options.MaxIndexBytes > 0 && w.output.offset > uint64(w.options.MaxIndexBytes) {
			return errAttributeIndexLimitExceeded
		}
		var ownerCount [attributeIndexScopeCount]uint32
		for scope := range attributeIndexScopeCount {
			ownerCount[scope] = w.nextOwner[scope] - w.rgFirstOwner[scope]
		}
		w.directory.RowGroupMetas = append(w.directory.RowGroupMetas, attributeIndexRowGroupMeta{
			FirstTrace:        w.rgFirstTrace,
			TraceCount:        w.nextTrace - w.rgFirstTrace,
			FirstOwner:        w.rgFirstOwner,
			OwnerCount:        ownerCount,
			TopologyOffset:    topoOffset,
			TopologyLength:    uint64(len(compressed)),
			TopologyRawLength: rawLen,
			TopologyChecksum:  attributeIndexChecksum(compressed),
		})
		w.topology.reset()
	}

	for scope := range attributeIndexScopeCount {
		sw := &w.scopes[scope]
		if len(sw.activeRuns) == 0 {
			continue
		}
		if w.options.FlushBudgetBytes == 0 || sw.estimatedBytes >= w.options.FlushBudgetBytes {
			if err := w.flushScope(scope); err != nil {
				return fmt.Errorf("flushing %s attribute index scope: %w", scope, err)
			}
		}
	}

	w.currentRowGroup++
	w.rowGroupHasTraces = false
	return nil
}

func (w *attributeIndexWriter) flushScope(scope attributeIndexScope) error {
	sw := &w.scopes[scope]
	if len(sw.activeRuns) == 0 {
		return nil
	}
	if len(w.directory.Runs) > math.MaxUint32 {
		return errors.New("too many attribute index runs")
	}

	runs := sw.activeRuns
	sort.Slice(runs, func(i, j int) bool {
		a, b := runs[i], runs[j]
		if n := strings.Compare(a.key, b.key); n != 0 {
			return n < 0
		}
		if a.valueType != b.valueType {
			return a.valueType < b.valueType
		}
		return !a.column && b.column
	})

	firstRG := runs[0].rowGroups[0].rowGroup
	lastRG := runs[0].rowGroups[len(runs[0].rowGroups)-1].rowGroup
	for _, r := range runs[1:] {
		if r.rowGroups[0].rowGroup < firstRG {
			firstRG = r.rowGroups[0].rowGroup
		}
		if last := r.rowGroups[len(r.rowGroups)-1].rowGroup; last > lastRG {
			lastRG = last
		}
	}

	flush := attributeIndexFlush{
		Scope:         scope,
		FirstRowGroup: firstRG,
		LastRowGroup:  lastRG,
		FirstRun:      uint32(len(w.directory.Runs)),
		Offset:        w.output.offset,
	}

	for _, r := range runs {
		runRecord, err := w.writeRun(r)
		if err != nil {
			return err
		}
		w.directory.Runs = append(w.directory.Runs, runRecord)
		flush.RunCount++
		w.directory.Stats.Entries += runRecord.EntryCount
		w.directory.Stats.RunBytes += runRecord.Length
		w.recycleRunBuilder(r)
	}

	flush.Length = w.output.offset - flush.Offset
	w.directory.Flushes = append(w.directory.Flushes, flush)

	clear(sw.keys)
	clear(sw.keyNames)
	sw.keyNames = sw.keyNames[:0]
	clear(sw.slots)
	sw.slots = sw.slots[:0]
	clear(sw.activeRuns)
	sw.activeRuns = sw.activeRuns[:0]
	sw.estimatedBytes = 0
	if w.options.MaxIndexBytes > 0 && w.output.offset > uint64(w.options.MaxIndexBytes) {
		return errAttributeIndexLimitExceeded
	}
	return nil
}

func (w *attributeIndexWriter) writeRun(r *attributeIndexRunBuilder) (attributeIndexRun, error) {
	runOffset := w.output.offset
	if !r.skipped && w.options.SkipHighCardinalityRuns && r.useDict && r.count >= 64 && r.valueType != attributeIndexPresence && r.valueType != attributeIndexBool {
		var distinct uint64
		switch r.valueType {
		case attributeIndexString:
			distinct = uint64(len(r.strVals))
		case attributeIndexInt:
			distinct = uint64(len(r.intVals))
		case attributeIndexDouble:
			distinct = uint64(len(r.dblVals))
		}
		if distinct*20 >= r.count*19 {
			r.skipped = true
		}
	}
	if r.skipped {
		return attributeIndexRun{
			key:        r.key,
			Scope:      r.scope,
			ValueType:  r.valueType,
			EntryCount: r.count,
			Offset:     runOffset,
			Column:     r.column,
			Skipped:    true,
			RowGroups:  r.rowGroups,
		}, nil
	}

	var (
		dictLen, dictRawLen       uint64
		dictChecksum              uint32
		valsLen, valsRawLen       uint64
		valsChecksum              uint32
		ownersLen, ownersRawLen   uint64
		ownersChecksum            uint32
		attrIdxLen, attrIdxRawLen uint64
		attrIdxChecksum           uint32
		elemIdxLen, elemIdxRawLen uint64
		elemIdxChecksum           uint32
		useDict                   = r.useDict
	)

	writeSection := func(raw []byte) (uint64, uint64, uint32, error) {
		if len(raw) == 0 {
			return 0, 0, 0, nil
		}
		compressed := snappy.Encode(w.snappyDst[:cap(w.snappyDst)], raw)
		w.snappyDst = compressed[:0]
		checksum := attributeIndexChecksum(compressed)
		if err := writeAttributeIndexBytes(w.output, compressed); err != nil {
			return 0, 0, 0, err
		}
		return uint64(len(compressed)), uint64(len(raw)), checksum, nil
	}

	if r.valueType != attributeIndexPresence {
		if useDict && !w.options.SkipHighCardinalityRuns && r.count > 16 {
			switch r.valueType {
			case attributeIndexString:
				if uint64(len(r.strVals)) == r.count {
					r.switchStringToRaw()
					useDict = false
				}
			case attributeIndexInt:
				if uint64(len(r.intVals)) == r.count {
					r.switchIntToRaw()
					useDict = false
				}
			case attributeIndexDouble:
				if uint64(len(r.dblVals)) == r.count {
					r.switchDoubleToRaw()
					useDict = false
				}
			}
		}

		if useDict {
			w.dictScratch.Reset()
			dictCount := 0
			switch r.valueType {
			case attributeIndexString:
				dictCount = len(r.strVals)
				w.dictScratch.uvarint(uint64(dictCount))
				for _, s := range r.strVals {
					w.dictScratch.string(s)
				}
			case attributeIndexInt:
				dictCount = len(r.intVals)
				w.dictScratch.uvarint(uint64(dictCount))
				for _, v := range r.intVals {
					w.dictScratch.varint(v)
				}
			case attributeIndexDouble:
				dictCount = len(r.dblVals)
				w.dictScratch.uvarint(uint64(dictCount))
				for _, bits := range r.dblVals {
					w.dictScratch.uint64(bits)
				}
			case attributeIndexBool:
				dictCount = len(r.boolVals)
				w.dictScratch.uvarint(uint64(dictCount))
				for _, b := range r.boolVals {
					if b {
						w.dictScratch.uint8(1)
					} else {
						w.dictScratch.uint8(0)
					}
				}
			}
			if w.options.IncludeDictRGBitsets && len(r.rowGroups) > 1 {
				bitsetBytes := attributeIndexRunBitsetBytes(r.rowGroups)
				if bitsetBytes > 0 {
					firstRG := r.rowGroups[0].rowGroup
					bitsets := make([]byte, dictCount*bitsetBytes)
					if w.isDictOnlyColumn(r) {
						for i := 0; i+1 < len(r.valRGPairs); i += 2 {
							code := int(r.valRGPairs[i])
							rel := r.valRGPairs[i+1] - firstRG
							bitsets[code*bitsetBytes+int(rel/8)] |= 1 << (rel % 8)
						}
					} else {
						dec := attributeIndexDecoder{data: r.codesBuf}
						for rgIdx, rg := range r.rowGroups {
							endEntry := r.count
							if rgIdx+1 < len(r.rowGroups) {
								endEntry = r.rowGroups[rgIdx+1].firstEntry
							}
							rel := rg.rowGroup - firstRG
							byteOff := int(rel / 8)
							bit := byte(1 << (rel % 8))
							for entry := rg.firstEntry; entry < endEntry; entry++ {
								code, err := dec.uvarint()
								if err != nil {
									return attributeIndexRun{}, err
								}
								bitsets[int(code)*bitsetBytes+byteOff] |= bit
							}
						}
					}
					_, _ = w.dictScratch.Write(bitsets)
				}
			}
			var err error
			if dictLen, dictRawLen, dictChecksum, err = writeSection(w.dictScratch.Bytes()); err != nil {
				return attributeIndexRun{}, err
			}
			if !(r.column && w.options.IncludeDictRGBitsets) {
				if valsLen, valsRawLen, valsChecksum, err = writeSection(r.codesBuf); err != nil {
					return attributeIndexRun{}, err
				}
			}
		} else {
			var err error
			if valsLen, valsRawLen, valsChecksum, err = writeSection(r.rawBuf); err != nil {
				return attributeIndexRun{}, err
			}
		}
	} else {
		useDict = true
	}

	dictOnlyColumn := r.column && useDict && w.options.IncludeDictRGBitsets
	if w.options.IncludeIterators && !dictOnlyColumn {
		var err error
		if ownersLen, ownersRawLen, ownersChecksum, err = writeSection(r.ownersBuf); err != nil {
			return attributeIndexRun{}, err
		}
		if attrIdxLen, attrIdxRawLen, attrIdxChecksum, err = writeSection(r.attrIdxBuf); err != nil {
			return attributeIndexRun{}, err
		}
		if elemIdxLen, elemIdxRawLen, elemIdxChecksum, err = writeSection(r.elemIdxBuf); err != nil {
			return attributeIndexRun{}, err
		}
	}

	return attributeIndexRun{
		key:                 r.key,
		Scope:               r.scope,
		ValueType:           r.valueType,
		EntryCount:          r.count,
		Offset:              runOffset,
		Length:              dictLen + valsLen + ownersLen + attrIdxLen + elemIdxLen,
		Dictionary:          useDict,
		Column:              r.column,
		DictionaryLength:    dictLen,
		DictionaryRawLength: dictRawLen,
		DictionaryChecksum:  dictChecksum,
		ValuesLength:        valsLen,
		ValuesRawLength:     valsRawLen,
		ValuesChecksum:      valsChecksum,
		OwnersLength:        ownersLen,
		OwnersRawLength:     ownersRawLen,
		OwnersChecksum:      ownersChecksum,
		AttrIndexLength:     attrIdxLen,
		AttrIndexRawLength:  attrIdxRawLen,
		AttrIndexChecksum:   attrIdxChecksum,
		ElemIndexLength:     elemIdxLen,
		ElemIndexRawLength:  elemIdxRawLen,
		ElemIndexChecksum:   elemIdxChecksum,
		RowGroups:           r.rowGroups,
	}, nil
}

// Complete flushes any remaining row group and scope buffers and writes the directory and trailer.
func (w *attributeIndexWriter) Complete(dataSize uint64, footerSize uint32, footerHash [32]byte) (AttributeIndexBuildStats, error) {
	var stats AttributeIndexBuildStats
	if err := w.EndRowGroup(); err != nil {
		return stats, err
	}
	for scope := range attributeIndexScopeCount {
		if len(w.scopes[scope].activeRuns) > 0 {
			if err := w.flushScope(scope); err != nil {
				return stats, fmt.Errorf("flushing final %s attribute index scope: %w", scope, err)
			}
		}
	}

	w.directory.Source.DataSize = dataSize
	w.directory.Source.FooterSize = uint64(footerSize)
	w.directory.Source.FooterHash = footerHash
	w.directory.RowGroups = w.currentRowGroup

	finalizeAttributeIndexKeys(&w.directory)
	directoryOffset := w.output.offset
	encodedDirectory := marshalAttributeIndexDirectory(&w.directory)
	totalSize := directoryOffset + uint64(len(encodedDirectory)) + attributeIndexTrailerSize
	if w.options.MaxIndexBytes > 0 && totalSize > uint64(w.options.MaxIndexBytes) {
		return stats, errAttributeIndexLimitExceeded
	}
	if err := writeAttributeIndexBytes(w.output, encodedDirectory); err != nil {
		return stats, fmt.Errorf("writing attribute index directory: %w", err)
	}
	if err := writeAttributeIndexTrailerWithFlags(w.output, directoryOffset, uint64(len(encodedDirectory)), w.directory.FeatureFlags); err != nil {
		return stats, fmt.Errorf("writing attribute index trailer: %w", err)
	}

	var skippedRuns uint64
	for i := range w.directory.Runs {
		if w.directory.Runs[i].Skipped {
			skippedRuns++
		}
	}
	stats = AttributeIndexBuildStats{
		SizeBytes:      w.output.offset,
		DirectoryBytes: uint64(len(encodedDirectory)),
		Entries:        w.directory.Stats.Entries,
		Runs:           uint64(len(w.directory.Runs)),
		Flushes:        uint64(len(w.directory.Flushes)),
		RowGroups:      uint64(w.directory.RowGroups),
		SkippedRuns:    skippedRuns,
	}
	return stats, nil
}

type attributeIndexRawSchema struct {
	numColumns     int
	colSlices      [][]parquet.Value
	serviceNameCol int
	serviceNameDef int
	generic        [attributeIndexScopeCount]attributeIndexRawGenericCols
	dedicated      [attributeIndexScopeCount][]attributeIndexRawDedicatedCol
	topoScopeCol   int
	topoSpanCol    int
	topoEventCol   int
	topoLinkCol    int
}

type attributeIndexRawGenericCols struct {
	ownerRep int
	attrRep  int
	valRep   int
	valDef   int
	keyCol   int
	strCol   int
	intCol   int
	dblCol   int
	boolCol  int
	unsupCol int
	unsupDef int
}

type attributeIndexRawDedicatedCol struct {
	key        string
	columnType backend.DedicatedColumnType
	colIdx     int
	ownerRep   int
	elemRep    int
	valDef     int
}

func newAttributeIndexRawSchema(schema *parquet.Schema, dedicatedColumns backend.DedicatedColumns) (*attributeIndexRawSchema, error) {
	rs := &attributeIndexRawSchema{
		numColumns: len(schema.Columns()),
		colSlices:  make([][]parquet.Value, len(schema.Columns())),
	}

	lookup := func(path ...string) (parquet.LeafColumn, error) {
		lc, ok := schema.Lookup(path...)
		if !ok {
			return parquet.LeafColumn{}, fmt.Errorf("parquet column %q not found", strings.Join(path, "."))
		}
		return lc, nil
	}

	svcCol, err := lookup("rs", "Resource", "ServiceName")
	if err != nil {
		return nil, err
	}
	rs.serviceNameCol = svcCol.ColumnIndex
	rs.serviceNameDef = svcCol.MaxDefinitionLevel

	resolveGeneric := func(scope attributeIndexScope, ownerRep int, prefix ...string) error {
		keyCol, err := lookup(append(append([]string(nil), prefix...), "Key")...)
		if err != nil {
			return err
		}
		strCol, err := lookup(append(append([]string(nil), prefix...), "Value")...)
		if err != nil {
			return err
		}
		intCol, err := lookup(append(append([]string(nil), prefix...), "ValueInt")...)
		if err != nil {
			return err
		}
		dblCol, err := lookup(append(append([]string(nil), prefix...), "ValueDouble")...)
		if err != nil {
			return err
		}
		boolCol, err := lookup(append(append([]string(nil), prefix...), "ValueBool")...)
		if err != nil {
			return err
		}
		unsupCol, err := lookup(append(append([]string(nil), prefix...), "ValueUnsupported")...)
		if err != nil {
			return err
		}
		rs.generic[scope] = attributeIndexRawGenericCols{
			ownerRep: ownerRep,
			attrRep:  keyCol.MaxRepetitionLevel,
			valRep:   strCol.MaxRepetitionLevel,
			valDef:   strCol.MaxDefinitionLevel,
			keyCol:   keyCol.ColumnIndex,
			strCol:   strCol.ColumnIndex,
			intCol:   intCol.ColumnIndex,
			dblCol:   dblCol.ColumnIndex,
			boolCol:  boolCol.ColumnIndex,
			unsupCol: unsupCol.ColumnIndex,
			unsupDef: unsupCol.MaxDefinitionLevel,
		}
		return nil
	}

	if err := resolveGeneric(attributeIndexScopeResource, 1, "rs", "Resource", "Attrs"); err != nil {
		return nil, err
	}
	if err := resolveGeneric(attributeIndexScopeInstrumentation, 2, "rs", "ss", "Scope", "Attrs"); err != nil {
		return nil, err
	}
	if err := resolveGeneric(attributeIndexScopeSpan, 3, "rs", "ss", "Spans", "Attrs"); err != nil {
		return nil, err
	}
	if err := resolveGeneric(attributeIndexScopeEvent, 4, "rs", "ss", "Spans", "Events", "Attrs"); err != nil {
		return nil, err
	}
	if err := resolveGeneric(attributeIndexScopeLink, 4, "rs", "ss", "Spans", "Links", "Attrs"); err != nil {
		return nil, err
	}

	resolveDedicated := func(scope attributeIndexScope, dcScope backend.DedicatedColumnScope, ownerRep int) error {
		mapping := dedicatedColumnsToColumnMapping(dedicatedColumns, dcScope)
		var cols []attributeIndexRawDedicatedCol
		for key, col := range mapping.items() {
			lc, err := lookup(strings.Split(col.ColumnPath, ".")...)
			if err != nil {
				return err
			}
			cols = append(cols, attributeIndexRawDedicatedCol{
				key:        key,
				columnType: col.Type,
				colIdx:     lc.ColumnIndex,
				ownerRep:   ownerRep,
				elemRep:    lc.MaxRepetitionLevel,
				valDef:     lc.MaxDefinitionLevel,
			})
		}
		sort.Slice(cols, func(i, j int) bool {
			return cols[i].key < cols[j].key
		})
		rs.dedicated[scope] = cols
		return nil
	}

	if err := resolveDedicated(attributeIndexScopeResource, backend.DedicatedColumnScopeResource, 1); err != nil {
		return nil, err
	}
	if err := resolveDedicated(attributeIndexScopeSpan, backend.DedicatedColumnScopeSpan, 3); err != nil {
		return nil, err
	}
	if err := resolveDedicated(attributeIndexScopeEvent, backend.DedicatedColumnScopeEvent, 4); err != nil {
		return nil, err
	}

	topoScope, err := lookup("rs", "ss", "SpanCount")
	if err != nil {
		return nil, err
	}
	topoSpan, err := lookup("rs", "ss", "Spans", "SpanID")
	if err != nil {
		return nil, err
	}
	topoEvent, err := lookup("rs", "ss", "Spans", "Events", "Name")
	if err != nil {
		return nil, err
	}
	topoLink, err := lookup("rs", "ss", "Spans", "Links", "SpanID")
	if err != nil {
		return nil, err
	}
	rs.topoScopeCol = topoScope.ColumnIndex
	rs.topoSpanCol = topoSpan.ColumnIndex
	rs.topoEventCol = topoEvent.ColumnIndex
	rs.topoLinkCol = topoLink.ColumnIndex

	return rs, nil
}

// AddRaw indexes one deconstructed parquet.Row directly without reconstructing a vparquet5.Trace.
func (w *attributeIndexWriter) AddRaw(row parquet.Row) error {
	if w.rawSchema == nil {
		return errors.New("attribute index writer was created without a parquet schema")
	}
	w.startRowGroupIfNeeded()
	if w.nextTrace == math.MaxUint32 {
		return errors.New("too many traces to build attribute index")
	}
	w.nextTrace++

	rs := w.rawSchema
	slices := rs.colSlices
	clear(slices)
	for i := 0; i < len(row); {
		col := row[i].Column()
		start := i
		i++
		for i < len(row) && row[i].Column() == col {
			i++
		}
		if col < len(slices) {
			slices[col] = row[start:i]
		}
	}

	ownerBase := w.nextOwner

	if w.options.IncludeIterators {
		w.topology.traceFirstResource = append(w.topology.traceFirstResource, ownerBase[attributeIndexScopeResource]-w.rgFirstOwner[attributeIndexScopeResource])
		recordRawParentTopology(slices[rs.topoScopeCol], 1, ownerBase[attributeIndexScopeInstrumentation]-w.rgFirstOwner[attributeIndexScopeInstrumentation], &w.topology.resourceFirstScope)
		recordRawParentTopology(slices[rs.topoSpanCol], 2, ownerBase[attributeIndexScopeSpan]-w.rgFirstOwner[attributeIndexScopeSpan], &w.topology.scopeFirstSpan)
		recordRawParentTopology(slices[rs.topoEventCol], 3, ownerBase[attributeIndexScopeEvent]-w.rgFirstOwner[attributeIndexScopeEvent], &w.topology.spanFirstEvent)
		recordRawParentTopology(slices[rs.topoLinkCol], 3, ownerBase[attributeIndexScopeLink]-w.rgFirstOwner[attributeIndexScopeLink], &w.topology.spanFirstLink)
	}

	for scope := range attributeIndexScopeCount {
		if err := w.addRawGenericScope(scope, slices, &rs.generic[scope]); err != nil {
			return err
		}
	}

	svcVals := slices[rs.serviceNameCol]
	resOwner := ownerBase[attributeIndexScopeResource]
	for i := range svcVals {
		v := &svcVals[i]
		if v.DefinitionLevel() < rs.serviceNameDef {
			continue
		}
		if b := v.ByteArray(); len(b) > 0 {
			w.addString(attributeIndexScopeResource, nil, LabelServiceName, true, resOwner, attributeIndexColumn, 0, b, "")
		}
		resOwner++
	}

	for _, scope := range [...]attributeIndexScope{attributeIndexScopeResource, attributeIndexScopeSpan, attributeIndexScopeEvent} {
		for i := range rs.dedicated[scope] {
			col := &rs.dedicated[scope][i]
			w.addRawDedicatedColumn(scope, ownerBase[scope], slices[col.colIdx], col)
		}
	}

	return w.maybeFlushMidRowGroup()
}

func recordRawParentTopology(vals []parquet.Value, parentLevel int, childBase uint32, dst *[]uint32) {
	nextChild := childBase
	for i := range vals {
		v := &vals[i]
		def := v.DefinitionLevel()
		if def < parentLevel {
			continue
		}
		if def == parentLevel {
			*dst = append(*dst, nextChild)
			continue
		}
		if v.RepetitionLevel() <= parentLevel {
			*dst = append(*dst, nextChild)
		}
		nextChild++
	}
}

func advanceParquetRepeatedSlice(vals []parquet.Value, idx, valRep, valDef int) (int, int, int) {
	if idx >= len(vals) {
		return 0, 0, idx
	}
	start := idx
	idx++
	for idx < len(vals) && vals[idx].RepetitionLevel() == valRep {
		idx++
	}
	if vals[start].DefinitionLevel() == valDef {
		return start, idx, idx
	}
	return 0, 0, idx
}

func (w *attributeIndexWriter) addRawGenericScope(scope attributeIndexScope, slices [][]parquet.Value, cols *attributeIndexRawGenericCols) error {
	keys := slices[cols.keyCol]
	strVals := slices[cols.strCol]
	intVals := slices[cols.intCol]
	dblVals := slices[cols.dblCol]
	boolVals := slices[cols.boolCol]
	unsupVals := slices[cols.unsupCol]

	strIdx, intIdx, dblIdx, boolIdx := 0, 0, 0, 0
	var owner uint32
	var attrIdx int32
	valRep := cols.valRep
	valDef := cols.valDef

	for k := range keys {
		kv := &keys[k]
		var strStart, strEnd, intStart, intEnd, dblStart, dblEnd, boolStart, boolEnd int
		strStart, strEnd, strIdx = advanceParquetRepeatedSlice(strVals, strIdx, valRep, valDef)
		intStart, intEnd, intIdx = advanceParquetRepeatedSlice(intVals, intIdx, valRep, valDef)
		dblStart, dblEnd, dblIdx = advanceParquetRepeatedSlice(dblVals, dblIdx, valRep, valDef)
		boolStart, boolEnd, boolIdx = advanceParquetRepeatedSlice(boolVals, boolIdx, valRep, valDef)

		def := kv.DefinitionLevel()
		if def < cols.ownerRep {
			continue
		}
		if def == cols.ownerRep {
			var err error
			owner, err = w.takeOwner(scope)
			if err != nil {
				return err
			}
			attrIdx = 0
			continue
		}

		if kv.RepetitionLevel() <= cols.ownerRep {
			var err error
			owner, err = w.takeOwner(scope)
			if err != nil {
				return err
			}
			attrIdx = 0
		} else {
			if attrIdx == math.MaxInt32 {
				return fmt.Errorf("too many generic attributes on %s owner %d", scope, owner)
			}
			attrIdx++
		}

		keyBytes := kv.ByteArray()
		hasUnsup := k < len(unsupVals) && unsupVals[k].DefinitionLevel() == cols.unsupDef
		typedValues := 0
		if strEnd > strStart {
			typedValues++
		}
		if intEnd > intStart {
			typedValues++
		}
		if dblEnd > dblStart {
			typedValues++
		}
		if boolEnd > boolStart {
			typedValues++
		}
		if typedValues > 1 || (typedValues == 1 && hasUnsup) {
			return fmt.Errorf("indexing %s attribute %q on owner %d: stored attribute has multiple typed values", scope, string(keyBytes), owner)
		}
		if hasUnsup || typedValues == 0 {
			w.addPresence(scope, keyBytes, "", false, owner, attrIdx)
			continue
		}
		switch {
		case strEnd > strStart:
			for i := strStart; i < strEnd; i++ {
				w.addString(scope, keyBytes, "", false, owner, attrIdx, uint32(i-strStart), strVals[i].ByteArray(), "")
			}
		case intEnd > intStart:
			for i := intStart; i < intEnd; i++ {
				w.addInt(scope, keyBytes, "", false, owner, attrIdx, uint32(i-intStart), intVals[i].Int64())
			}
		case dblEnd > dblStart:
			for i := dblStart; i < dblEnd; i++ {
				w.addDouble(scope, keyBytes, "", false, owner, attrIdx, uint32(i-dblStart), dblVals[i].Double())
			}
		default:
			for i := boolStart; i < boolEnd; i++ {
				w.addBool(scope, keyBytes, "", false, owner, attrIdx, uint32(i-boolStart), boolVals[i].Boolean())
			}
		}
	}
	return nil
}

func (w *attributeIndexWriter) addRawDedicatedColumn(scope attributeIndexScope, ownerBase uint32, vals []parquet.Value, col *attributeIndexRawDedicatedCol) {
	owner := ownerBase
	started := false
	var elemIdx uint32
	for i := range vals {
		v := &vals[i]
		def := v.DefinitionLevel()
		if def < col.ownerRep {
			continue
		}
		if v.RepetitionLevel() <= col.ownerRep {
			if started {
				owner++
			} else {
				started = true
			}
			elemIdx = 0
		} else {
			elemIdx++
		}
		if def < col.valDef {
			continue
		}
		switch col.columnType {
		case backend.DedicatedColumnTypeString:
			w.addString(scope, nil, col.key, true, owner, attributeIndexColumn, elemIdx, v.ByteArray(), "")
		case backend.DedicatedColumnTypeInt:
			w.addInt(scope, nil, col.key, true, owner, attributeIndexColumn, elemIdx, v.Int64())
		}
	}
}
