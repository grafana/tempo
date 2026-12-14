package vparquet5

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

type attributeIndexReader struct {
	reader        backend.Reader
	fileName      string
	blockID       uuid.UUID
	tenantID      string
	objectSize    uint64
	dataEnd       uint64
	directory     attributeIndexDirectory
	directorySize uint64
	bytesRead     atomic.Uint64

	// Compressed per-row-group topology cache (~14 MB for a 3.75 GB block vs ~620 MB decoded).
	// Avoids repeated backend range reads across queries while keeping decoded []uint32 slices
	// strictly query-scoped on attributeIndexTopologyCache.
	compressedTopoMu    sync.RWMutex
	compressedTopoCache map[uint32][]byte

	// Iterator planner telemetry counters.
	iteratorsChosen          atomic.Uint64
	iteratorsPrunedEmpty     atomic.Uint64
	iteratorsFallbackParquet atomic.Uint64
	dedicatedPrunedClean     atomic.Uint64
	runsDictPruned           atomic.Uint64
	unscopedNarrowed         atomic.Uint64
}

func (i *attributeIndexReader) loadCompressedTopology(ctx context.Context, rgIdx uint32) ([]byte, uint64, error) {
	if int(rgIdx) >= len(i.directory.RowGroupMetas) {
		return nil, 0, fmt.Errorf("attribute index row group %d out of bounds", rgIdx)
	}
	rgMeta := &i.directory.RowGroupMetas[rgIdx]

	i.compressedTopoMu.RLock()
	if compressed, ok := i.compressedTopoCache[rgIdx]; ok {
		i.compressedTopoMu.RUnlock()
		return compressed, rgMeta.TopologyRawLength, nil
	}
	i.compressedTopoMu.RUnlock()

	compressed, err := i.readRange(ctx, rgMeta.TopologyOffset, rgMeta.TopologyLength)
	if err != nil {
		return nil, 0, fmt.Errorf("reading topology for row group %d: %w", rgIdx, err)
	}
	if attributeIndexChecksum(compressed) != rgMeta.TopologyChecksum {
		return nil, 0, fmt.Errorf("topology checksum mismatch for row group %d", rgIdx)
	}

	i.compressedTopoMu.Lock()
	if i.compressedTopoCache == nil {
		i.compressedTopoCache = make(map[uint32][]byte, len(i.directory.RowGroupMetas))
	}
	if existing, ok := i.compressedTopoCache[rgIdx]; ok {
		i.compressedTopoMu.Unlock()
		return existing, rgMeta.TopologyRawLength, nil
	}
	i.compressedTopoCache[rgIdx] = compressed
	i.compressedTopoMu.Unlock()
	return compressed, rgMeta.TopologyRawLength, nil
}

func (i *attributeIndexReader) hasIterators() bool {
	return i != nil && i.directory.FeatureFlags&attributeIndexFeatureIterators != 0
}

func (i *attributeIndexReader) hasDictRGBitsets() bool {
	return i != nil && i.directory.FeatureFlags&attributeIndexFeatureDictRGBitsets != 0
}

func (i *attributeIndexReader) hasGenericKey(scope attributeIndexScope, keyName string) bool {
	key, _ := i.lookup(keyName)
	return key != nil && key.GenericTypes[scope] != 0
}

func (i *attributeIndexReader) hasAnyKey(scope attributeIndexScope, keyName string) bool {
	if scope == attributeIndexScopeResource && keyName == LabelServiceName {
		// Required resource.service.name may be empty string, which is omitted from the index.
		return true
	}
	key, _ := i.lookup(keyName)
	return key != nil && (key.GenericTypes[scope] != 0 || key.ColumnTypes[scope] != 0)
}

func openAttributeIndex(ctx context.Context, r backend.Reader, meta *backend.BlockMeta, objectSize uint64) (*attributeIndexReader, error) {
	return openAttributeIndexNamed(ctx, r, AttributeIndexFileName, meta, objectSize)
}

func openAttributeIndexNamed(ctx context.Context, r backend.Reader, fileName string, meta *backend.BlockMeta, objectSize uint64) (*attributeIndexReader, error) {
	if meta == nil {
		return nil, errors.New("attribute index block metadata is nil")
	}
	if objectSize < attributeIndexHeaderSize+attributeIndexTrailerSize {
		return nil, errors.New("attribute index object is too small")
	}
	if fileName == "" {
		fileName = AttributeIndexFileName
	}
	index := &attributeIndexReader{
		reader:     r,
		fileName:   fileName,
		blockID:    uuid.UUID(meta.BlockID),
		tenantID:   meta.TenantID,
		objectSize: objectSize,
	}

	const openSuffixReadBytes = 64 * 1024
	tailLen := min(objectSize, uint64(openSuffixReadBytes))
	tailOffset := objectSize - tailLen
	tail, err := index.readRange(ctx, tailOffset, tailLen)
	if err != nil {
		return nil, fmt.Errorf("reading attribute index trailer: %w", err)
	}
	trailer, err := parseAttributeIndexTrailer(tail[len(tail)-attributeIndexTrailerSize:])
	if err != nil {
		return nil, err
	}
	if trailer.DirectoryOffset < attributeIndexHeaderSize || trailer.DirectoryOffset > objectSize ||
		trailer.DirectoryLength != objectSize-attributeIndexTrailerSize-trailer.DirectoryOffset {
		return nil, errors.New("attribute index directory is outside object bounds")
	}
	var directoryData []byte
	if trailer.DirectoryOffset >= tailOffset {
		start := trailer.DirectoryOffset - tailOffset
		directoryData = tail[start : start+trailer.DirectoryLength]
	} else {
		directoryData, err = index.readRange(ctx, trailer.DirectoryOffset, trailer.DirectoryLength)
		if err != nil {
			return nil, fmt.Errorf("reading attribute index directory: %w", err)
		}
	}
	directory, err := unmarshalAttributeIndexDirectory(directoryData)
	if err != nil {
		return nil, fmt.Errorf("decoding attribute index directory: %w", err)
	}
	if directory.FeatureFlags != trailer.FeatureFlags {
		return nil, errors.New("attribute index directory feature flags mismatch")
	}
	index.directory = directory
	index.directorySize = trailer.DirectoryLength
	index.dataEnd = trailer.DirectoryOffset
	if err := index.validate(meta); err != nil {
		return nil, fmt.Errorf("validating attribute index: %w", err)
	}
	for i := range index.directory.Runs {
		run := &index.directory.Runs[i]
		run.key = index.directory.Keys[run.KeyID].Key
	}
	return index, nil
}

func (i *attributeIndexReader) readRange(ctx context.Context, offset, length uint64) ([]byte, error) {
	if offset > i.objectSize || length > i.objectSize-offset || length > math.MaxInt {
		return nil, errors.New("attribute index read is outside object bounds")
	}
	if length == 0 {
		return nil, nil
	}
	data := make([]byte, int(length))
	err := i.reader.ReadRange(ctx, i.fileName, i.blockID, i.tenantID, offset, data, nil)
	i.bytesRead.Add(length)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (i *attributeIndexReader) validate(meta *backend.BlockMeta) error {
	source := i.directory.Source
	if source.TenantID != meta.TenantID || source.BlockID != uuid.UUID(meta.BlockID) ||
		source.DataSize != meta.Size_ || source.FooterSize != uint64(meta.FooterSize) ||
		source.DedicatedColumnsHash != meta.DedicatedColumnsHash() {
		return errors.New("attribute index source does not match block metadata")
	}
	if source.Scopes != 1<<attributeIndexScopeCount-1 {
		return errors.New("attribute index does not cover every scope")
	}
	if i.directory.RowGroups == 0 && meta.TotalObjects != 0 {
		return errors.New("attribute index has no row groups")
	}
	hasIterators := i.hasIterators()
	if hasIterators {
		if uint32(len(i.directory.RowGroupMetas)) != i.directory.RowGroups {
			return errors.New("attribute index row-group metadata count mismatch")
		}
		for pos := range i.directory.RowGroupMetas {
			rg := &i.directory.RowGroupMetas[pos]
			if rg.TopologyLength > 0 && (rg.TopologyOffset < attributeIndexHeaderSize || rg.TopologyOffset > i.dataEnd || rg.TopologyLength > i.dataEnd-rg.TopologyOffset) {
				return errors.New("attribute index row-group topology is outside object bounds")
			}
			if rg.TopologyRawLength > attributeIndexMaxStringSize {
				return errors.New("attribute index row-group topology exceeds size limit")
			}
		}
	}
	for position := range i.directory.Keys {
		if position > 0 && i.directory.Keys[position-1].Key >= i.directory.Keys[position].Key {
			return errors.New("attribute index keys are not strictly sorted")
		}
		for scope := range attributeIndexScopeCount {
			if i.directory.Keys[position].GenericTypes[scope]&^0x1f != 0 || i.directory.Keys[position].ColumnTypes[scope]&^0x1f != 0 {
				return errors.New("attribute index key has an invalid type summary")
			}
		}
	}
	for position := range i.directory.Flushes {
		flush := &i.directory.Flushes[position]
		if flush.Scope >= attributeIndexScopeCount || flush.FirstRowGroup > flush.LastRowGroup || flush.LastRowGroup >= i.directory.RowGroups {
			return errors.New("attribute index flush has invalid scope or row groups")
		}
		if uint64(flush.FirstRun)+uint64(flush.RunCount) > uint64(len(i.directory.Runs)) {
			return errors.New("attribute index flush has invalid run range")
		}
		if flush.Offset < attributeIndexHeaderSize || flush.Offset > i.dataEnd || flush.Length > i.dataEnd-flush.Offset {
			return errors.New("attribute index flush is outside object bounds")
		}
		for runPosition := flush.FirstRun; runPosition < flush.FirstRun+flush.RunCount; runPosition++ {
			run := &i.directory.Runs[runPosition]
			if run.Scope != flush.Scope || len(run.RowGroups) == 0 || run.RowGroups[0].rowGroup < flush.FirstRowGroup || run.RowGroups[len(run.RowGroups)-1].rowGroup > flush.LastRowGroup {
				return errors.New("attribute index run does not belong to its flush")
			}
		}
	}
	for position := range i.directory.Runs {
		run := &i.directory.Runs[position]
		if int(run.KeyID) >= len(i.directory.Keys) || run.Scope >= attributeIndexScopeCount || run.ValueType > attributeIndexPresence || run.EntryCount == 0 {
			return errors.New("attribute index run has invalid metadata")
		}
		if run.Offset < attributeIndexHeaderSize || run.Offset > i.dataEnd || run.Length > i.dataEnd-run.Offset {
			return errors.New("attribute index run is outside object bounds")
		}
		remainingLength := run.Length
		sections := []struct {
			length    uint64
			rawLength uint64
		}{
			{run.DictionaryLength, run.DictionaryRawLength},
			{run.ValuesLength, run.ValuesRawLength},
		}
		if hasIterators {
			sections = append(sections,
				struct {
					length    uint64
					rawLength uint64
				}{run.OwnersLength, run.OwnersRawLength},
				struct {
					length    uint64
					rawLength uint64
				}{run.AttrIndexLength, run.AttrIndexRawLength},
				struct {
					length    uint64
					rawLength uint64
				}{run.ElemIndexLength, run.ElemIndexRawLength},
			)
		}
		for _, section := range sections {
			if section.length > remainingLength || section.rawLength > attributeIndexMaxStringSize {
				return errors.New("attribute index run has invalid section lengths")
			}
			remainingLength -= section.length
		}
		if remainingLength != 0 {
			return errors.New("attribute index run sections do not cover its body")
		}
		if run.Skipped {
			if run.Length != 0 {
				return errors.New("skipped attribute index run has non-empty payload")
			}
		} else {
			dictOnlyColumn := run.Column && run.Dictionary && i.hasDictRGBitsets()
			if hasIterators && !dictOnlyColumn && (run.OwnersLength == 0 || run.OwnersRawLength == 0) {
				return errors.New("attribute index iterator run has no owners")
			}
			if hasIterators && !run.Column && (run.AttrIndexLength == 0 || run.AttrIndexRawLength == 0) {
				return errors.New("attribute index generic iterator run has no attribute indexes")
			}
			if run.ValueType == attributeIndexPresence {
				if run.DictionaryLength != 0 || run.ValuesLength != 0 || run.DictionaryRawLength != 0 || run.ValuesRawLength != 0 {
					return errors.New("attribute index presence run has a value payload")
				}
			} else {
				if !dictOnlyColumn && (run.ValuesLength == 0 || run.ValuesRawLength == 0) {
					return errors.New("attribute index typed run has no values")
				}
				if run.Dictionary && (run.DictionaryLength == 0 || run.DictionaryRawLength == 0) {
					return errors.New("attribute index dictionary run has no dictionary")
				}
				if !run.Dictionary && (run.DictionaryLength != 0 || run.DictionaryRawLength != 0) {
					return errors.New("attribute index raw run has a dictionary")
				}
			}
		}
		summary := i.directory.Keys[run.KeyID].GenericTypes[run.Scope]
		if run.Column {
			summary = i.directory.Keys[run.KeyID].ColumnTypes[run.Scope]
		}
		if summary&(1<<run.ValueType) == 0 {
			return errors.New("attribute index key summary does not include its run")
		}
		previousRowGroup := uint32(0)
		previousEntry := uint64(0)
		for j, rowGroup := range run.RowGroups {
			if rowGroup.rowGroup >= i.directory.RowGroups || rowGroup.firstEntry >= run.EntryCount ||
				(j == 0 && rowGroup.firstEntry != 0) || (j > 0 && (rowGroup.rowGroup <= previousRowGroup || rowGroup.firstEntry <= previousEntry)) {
				return errors.New("attribute index run has invalid row-group indexes")
			}
			previousRowGroup = rowGroup.rowGroup
			previousEntry = rowGroup.firstEntry
		}
		if len(run.RowGroups) == 0 {
			return errors.New("attribute index run has no row groups")
		}
	}
	return nil
}

// AttributeIndexInspection describes a validated metadata-only index object.
type AttributeIndexInspection struct {
	ObjectSizeBytes    uint64                              `json:"objectSizeBytes"`
	DirectorySizeBytes uint64                              `json:"directorySizeBytes"`
	Entries            uint64                              `json:"entries"`
	RunBytes           uint64                              `json:"runBytes"`
	Runs               uint64                              `json:"runs"`
	Flushes            uint64                              `json:"flushes"`
	RowGroups          uint64                              `json:"rowGroups"`
	Keys               uint64                              `json:"keys"`
	TenantID           string                              `json:"tenantID"`
	BlockID            string                              `json:"blockID"`
	WriterVersion      uint16                              `json:"writerVersion"`
	Scopes             map[string]AttributeIndexScopeStats `json:"scopes"`
}

// AttributeIndexScopeStats describes run data for one attribute scope.
type AttributeIndexScopeStats struct {
	Entries         uint64 `json:"entries"`
	Runs            uint64 `json:"runs"`
	RunBytes        uint64 `json:"runBytes"`
	DictionaryBytes uint64 `json:"dictionaryBytes"`
	ValuesBytes     uint64 `json:"valuesBytes"`
	PresenceEntries uint64 `json:"presenceEntries"`
}

// InspectAttributeIndex validates an index's header, directory, and source identity and reports its statistics.
// It does not read or validate every run body.
func InspectAttributeIndex(ctx context.Context, r backend.Reader, meta *backend.BlockMeta, objectSize uint64) (AttributeIndexInspection, error) {
	index, err := openAttributeIndex(ctx, r, meta, objectSize)
	if err != nil {
		return AttributeIndexInspection{}, err
	}
	inspection := AttributeIndexInspection{
		ObjectSizeBytes:    objectSize,
		DirectorySizeBytes: index.directorySize,
		Entries:            index.directory.Stats.Entries,
		RunBytes:           index.directory.Stats.RunBytes,
		Runs:               uint64(len(index.directory.Runs)),
		Flushes:            uint64(len(index.directory.Flushes)),
		RowGroups:          uint64(index.directory.RowGroups),
		Keys:               uint64(len(index.directory.Keys)),
		TenantID:           index.directory.Source.TenantID,
		BlockID:            uuid.UUID(index.directory.Source.BlockID).String(),
		WriterVersion:      index.directory.Source.WriterVersion,
		Scopes:             make(map[string]AttributeIndexScopeStats),
	}
	for _, run := range index.directory.Runs {
		stats := inspection.Scopes[run.Scope.String()]
		stats.Entries += run.EntryCount
		stats.Runs++
		stats.RunBytes += run.Length
		stats.DictionaryBytes += run.DictionaryLength
		stats.ValuesBytes += run.ValuesLength
		if run.ValueType == attributeIndexPresence {
			stats.PresenceEntries += run.EntryCount
		}
		inspection.Scopes[run.Scope.String()] = stats
	}
	return inspection, nil
}

func (i *attributeIndexReader) streamRun(ctx context.Context, run *attributeIndexRun, start, end uint64, callback func(attributeIndexEntry) bool) (bool, error) {
	payload, err := i.readRunPayload(ctx, run, run.Dictionary, true)
	if err != nil {
		return false, err
	}
	bitsetBytes := 0
	if i.hasDictRGBitsets() && run.Dictionary {
		bitsetBytes = attributeIndexRunBitsetBytes(run.RowGroups)
	}
	return streamAttributeIndexRunWithBitsets(payload, run.ValueType, run.Dictionary, bitsetBytes, run.EntryCount, start, end, callback)
}

func (i *attributeIndexReader) streamRunDictionary(ctx context.Context, run *attributeIndexRun, callback func(attributeIndexEntry) bool) (bool, error) {
	if !run.Dictionary || run.ValueType == attributeIndexPresence {
		return false, errors.New("attribute index run has no value dictionary")
	}
	payload, err := i.readRunPayload(ctx, run, true, false)
	if err != nil {
		return false, err
	}
	bitsetBytes := 0
	if i.hasDictRGBitsets() {
		bitsetBytes = attributeIndexRunBitsetBytes(run.RowGroups)
	}
	return streamAttributeIndexDictionaryWithBitsets(payload, run.ValueType, bitsetBytes, nil, callback)
}

func (i *attributeIndexReader) streamRunDictionaryFiltered(ctx context.Context, run *attributeIndexRun, job attributeIndexJob, callback func(attributeIndexEntry) bool) (bool, error) {
	if !run.Dictionary || run.ValueType == attributeIndexPresence {
		return false, errors.New("attribute index run has no value dictionary")
	}
	payload, err := i.readRunPayload(ctx, run, true, false)
	if err != nil {
		return false, err
	}
	bitsetBytes := 0
	var jobMask []byte
	if i.hasDictRGBitsets() {
		bitsetBytes = attributeIndexRunBitsetBytes(run.RowGroups)
		jobMask = attributeIndexJobRGMask(run, job, bitsetBytes)
	}
	return streamAttributeIndexDictionaryWithBitsets(payload, run.ValueType, bitsetBytes, jobMask, callback)
}

func (i *attributeIndexReader) readRunPayload(ctx context.Context, run *attributeIndexRun, includeDictionary, includeValues bool) (attributeIndexRunPayload, error) {
	payload := attributeIndexRunPayload{
		dictionaryRawLength: run.DictionaryRawLength,
		valuesRawLength:     run.ValuesRawLength,
	}
	if !includeDictionary {
		payload.dictionaryRawLength = 0
	}
	if !includeValues {
		payload.valuesRawLength = 0
	}

	metadataLength := run.DictionaryLength + run.ValuesLength
	if includeDictionary && includeValues && metadataLength > 0 {
		body, err := i.readRange(ctx, run.Offset, metadataLength)
		if err != nil {
			return payload, err
		}
		payload.dictionaryData = body[:run.DictionaryLength]
		payload.valuesData = body[run.DictionaryLength:]
	} else {
		if includeDictionary && run.DictionaryLength > 0 {
			data, err := i.readRange(ctx, run.Offset, run.DictionaryLength)
			if err != nil {
				return payload, err
			}
			payload.dictionaryData = data
		}
		if includeValues && run.ValuesLength > 0 {
			data, err := i.readRange(ctx, run.Offset+run.DictionaryLength, run.ValuesLength)
			if err != nil {
				return payload, err
			}
			payload.valuesData = data
		}
	}
	if includeDictionary && attributeIndexChecksum(payload.dictionaryData) != run.DictionaryChecksum {
		return payload, errors.New("attribute index dictionary checksum mismatch")
	}
	if includeValues && attributeIndexChecksum(payload.valuesData) != run.ValuesChecksum {
		return payload, errors.New("attribute index values checksum mismatch")
	}
	return payload, nil
}

type attributeIndexJob struct {
	firstRowGroup uint32
	endRowGroup   uint32
}

func (i *attributeIndexReader) job(opts common.SearchOptions) (attributeIndexJob, error) {
	job := attributeIndexJob{endRowGroup: i.directory.RowGroups}
	if opts.TotalPages <= 0 {
		return job, nil
	}
	if opts.StartPage < 0 || opts.StartPage >= int(i.directory.RowGroups) {
		return job, fmt.Errorf("attribute index start row group %d is out of bounds", opts.StartPage)
	}
	job.firstRowGroup = uint32(opts.StartPage)
	end := uint64(opts.StartPage) + uint64(opts.TotalPages)
	if end < uint64(job.endRowGroup) {
		job.endRowGroup = uint32(end)
	}
	return job, nil
}

func (j attributeIndexJob) overlaps(flush *attributeIndexFlush) bool {
	return flush.FirstRowGroup < j.endRowGroup && flush.LastRowGroup >= j.firstRowGroup
}

func (j attributeIndexJob) contains(flush *attributeIndexFlush) bool {
	return flush.FirstRowGroup >= j.firstRowGroup && flush.LastRowGroup < j.endRowGroup
}

func (j attributeIndexJob) runSlice(run *attributeIndexRun) (uint64, uint64) {
	start, end := run.EntryCount, run.EntryCount
	for _, rowGroup := range run.RowGroups {
		if rowGroup.rowGroup >= j.firstRowGroup {
			start = rowGroup.firstEntry
			break
		}
	}
	for _, rowGroup := range run.RowGroups {
		if rowGroup.rowGroup >= j.endRowGroup {
			end = rowGroup.firstEntry
			break
		}
	}
	return start, end
}

func (j attributeIndexJob) runHasEntries(run *attributeIndexRun) bool {
	start, end := j.runSlice(run)
	return start < end
}

func (i *attributeIndexReader) lookup(key string) (*attributeIndexKey, uint32) {
	left, right := 0, len(i.directory.Keys)
	for left < right {
		middle := int(uint(left+right) / 2)
		if i.directory.Keys[middle].Key < key {
			left = middle + 1
		} else {
			right = middle
		}
	}
	if left >= len(i.directory.Keys) || i.directory.Keys[left].Key != key {
		return nil, 0
	}
	return &i.directory.Keys[left], uint32(left)
}
