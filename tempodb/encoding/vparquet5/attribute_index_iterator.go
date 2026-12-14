package vparquet5

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/parquet-go/parquet-go"
)

// attributeIndexEmptyIterator returns no results and performs zero I/O.
type attributeIndexEmptyIterator struct{}

var _ parquetquery.Iterator = (*attributeIndexEmptyIterator)(nil)

func (e *attributeIndexEmptyIterator) String() string { return "attributeIndexEmptyIterator" }
func (e *attributeIndexEmptyIterator) Next() (*parquetquery.IteratorResult, error) {
	return nil, nil
}
func (e *attributeIndexEmptyIterator) SeekTo(parquetquery.RowNumber, int) (*parquetquery.IteratorResult, error) {
	return nil, nil
}
func (e *attributeIndexEmptyIterator) Close() {}

// attributeIndexIteratorSpec configures a streaming generic-attribute iterator over attribute.index.
type attributeIndexIteratorSpec struct {
	scope           attributeIndexScope
	definitionLevel int
	keys            []string
	// hasPred[t] indicates whether value type t is queried (part of valueIters).
	// When hasPred[t] is true and preds[t] is nil, all values of type t pass (OpNone).
	hasPred   [attributeIndexValueTypeCount]bool
	preds     [attributeIndexValueTypeCount]parquetquery.Predicate
	innerJoin bool // true for Join (requires passing value), false for LeftJoin (emits key-only on mismatch)
	selectKey string
	selectVal [attributeIndexValueTypeCount]string
	groupPred parquetquery.GroupPredicate
	collector parquetquery.Collector
}

// attributeIndexTopologyCache caches decoded per-row-group topologies for the duration
// of a single query so nothing is retained across queries on attributeIndexReader.
type attributeIndexTopologyCache struct {
	entries map[uint32]cachedTopology
}

type cachedTopology struct {
	data     *attributeIndexRowGroupTopologyData
	maxScope attributeIndexScope
}

func newAttributeIndexTopologyCache() *attributeIndexTopologyCache {
	return &attributeIndexTopologyCache{}
}

func (c *attributeIndexTopologyCache) load(ctx context.Context, reader *attributeIndexReader, rgIdx uint32, scope attributeIndexScope) (*attributeIndexRowGroupTopologyData, error) {
	if c != nil {
		if entry, ok := c.entries[rgIdx]; ok && entry.maxScope >= scope {
			return entry.data, nil
		}
	}
	if int(rgIdx) >= len(reader.directory.RowGroupMetas) {
		return nil, fmt.Errorf("attribute index row group %d out of bounds", rgIdx)
	}
	rgMeta := &reader.directory.RowGroupMetas[rgIdx]
	compressed, err := reader.readRange(ctx, rgMeta.TopologyOffset, rgMeta.TopologyLength)
	if err != nil {
		return nil, fmt.Errorf("reading topology for row group %d: %w", rgIdx, err)
	}
	if attributeIndexChecksum(compressed) != rgMeta.TopologyChecksum {
		return nil, fmt.Errorf("topology checksum mismatch for row group %d", rgIdx)
	}
	topo, err := decodeAttributeIndexTopologyForScope(compressed, rgMeta.TopologyRawLength, scope)
	if err != nil {
		return nil, err
	}
	if c != nil {
		if c.entries == nil {
			c.entries = make(map[uint32]cachedTopology, 4)
		}
		c.entries[rgIdx] = cachedTopology{data: topo, maxScope: scope}
	}
	return topo, nil
}

// attributeIndexFlushPlan lists the candidate runs inside one flush for an iterator.
type attributeIndexFlushPlan struct {
	flush *attributeIndexFlush
	runs  []*attributeIndexRun
}

type preloadedRunDict struct {
	dictVals []parquet.Value
	passMask []bool
	passAll  bool
}

// planIterator finds all matching generic runs for spec across the job's row groups
// and estimates their compressed byte cost without performing any I/O.
func (i *attributeIndexReader) planIterator(spec attributeIndexIteratorSpec, job attributeIndexJob) (plans []attributeIndexFlushPlan, totalRunBytes uint64, hasAnyRun bool, hasSkippedRun bool) {
	if !i.hasIterators() || len(spec.keys) == 0 {
		return nil, 0, false, false
	}

	// Build desired type mask for this scope.
	var wantMask uint8
	if spec.innerJoin {
		for vt := range attributeIndexValueTypeCount {
			if spec.hasPred[vt] {
				wantMask |= 1 << vt
			}
		}
	} else {
		wantMask = 0x1f // LeftJoin needs all present generic types (including presence)
	}

	// Look up key IDs that actually exist in this scope with any wanted generic type.
	keyIDSet := make(map[uint32]struct{}, len(spec.keys))
	for _, keyName := range spec.keys {
		key, keyID := i.lookup(keyName)
		if key == nil || key.GenericTypes[spec.scope]&wantMask == 0 {
			continue
		}
		keyIDSet[keyID] = struct{}{}
	}
	if len(keyIDSet) == 0 {
		return nil, 0, false, false
	}

	for pos := range i.directory.Flushes {
		flush := &i.directory.Flushes[pos]
		if flush.Scope != spec.scope || !job.overlaps(flush) {
			continue
		}
		inside := job.contains(flush)
		var matched []*attributeIndexRun
		for runPos := flush.FirstRun; runPos < flush.FirstRun+flush.RunCount; runPos++ {
			run := &i.directory.Runs[runPos]
			if run.Column {
				continue
			}
			if _, ok := keyIDSet[run.KeyID]; !ok {
				continue
			}
			if wantMask&(1<<run.ValueType) == 0 {
				continue
			}
			if !inside && !job.runHasEntries(run) {
				continue
			}
			if run.Skipped {
				return nil, 0, true, true
			}
			matched = append(matched, run)
			totalRunBytes += run.Length
		}
		if len(matched) > 0 {
			plans = append(plans, attributeIndexFlushPlan{flush: flush, runs: matched})
			hasAnyRun = true
		}
	}
	return plans, totalRunBytes, hasAnyRun, false
}

// estimateParquetAttributeBytes computes the exact compressed byte size of the Parquet
// key and requested typed value column chunks across the job's row groups (0 I/O).
func estimateParquetAttributeBytes(pf *parquet.File, opts commonSearchRowRange, keyPath string, valPaths []string) uint64 {
	if pf == nil {
		return math.MaxUint64
	}
	md := pf.Metadata()
	if md == nil || len(md.RowGroups) == 0 {
		return 0
	}
	colIdxs := make([]int, 0, 1+len(valPaths))
	if idx, _, ok := parquetColumnIndex(pf, keyPath); ok {
		colIdxs = append(colIdxs, idx)
	}
	for _, vp := range valPaths {
		if vp == "" {
			continue
		}
		if idx, _, ok := parquetColumnIndex(pf, vp); ok {
			colIdxs = append(colIdxs, idx)
		}
	}
	var total uint64
	for rg := opts.firstRG; rg < opts.endRG && int(rg) < len(md.RowGroups); rg++ {
		cols := md.RowGroups[rg].Columns
		for _, idx := range colIdxs {
			if idx >= 0 && idx < len(cols) && cols[idx].MetaData.TotalCompressedSize > 0 {
				total += uint64(cols[idx].MetaData.TotalCompressedSize)
			}
		}
	}
	return total
}

type commonSearchRowRange struct {
	firstRG uint32
	endRG   uint32
}

func parquetColumnIndex(pf *parquet.File, path string) (int, parquet.LeafColumn, bool) {
	if path == "" {
		return -1, parquet.LeafColumn{}, false
	}
	// Split dot-separated path into schema lookup path.
	var parts []string
	start := 0
	for i := 0; i < len(path); i++ {
		if path[i] == '.' {
			parts = append(parts, path[start:i])
			start = i + 1
		}
	}
	parts = append(parts, path[start:])
	lc, ok := pf.Schema().Lookup(parts...)
	if !ok {
		return -1, parquet.LeafColumn{}, false
	}
	return lc.ColumnIndex, lc, true
}

func isSelectiveDictPredicate(pred parquetquery.Predicate) bool {
	if pred == nil {
		return false
	}
	if _, isSkipNils := pred.(*parquetquery.SkipNilsPredicate); isSkipNils {
		return false
	}
	return true
}

// newAttributeIndexIterator creates a streaming attribute iterator over attribute.index.
// Returns (nil, nil) if the planner decides Parquet is cheaper, or an empty iterator if absent.
func (i *attributeIndexReader) newAttributeIndexIterator(
	ctx context.Context,
	spec attributeIndexIteratorSpec,
	job attributeIndexJob,
	pf *parquet.File,
	keyPath string,
	valPaths []string,
	forceIndex bool,
) (parquetquery.Iterator, error) {
	return i.newAttributeIndexIteratorWithTopoCache(ctx, spec, job, pf, keyPath, valPaths, forceIndex, nil)
}

func (i *attributeIndexReader) newAttributeIndexIteratorWithTopoCache(
	ctx context.Context,
	spec attributeIndexIteratorSpec,
	job attributeIndexJob,
	pf *parquet.File,
	keyPath string,
	valPaths []string,
	forceIndex bool,
	topoCache *attributeIndexTopologyCache,
) (parquetquery.Iterator, error) {
	if !i.hasIterators() {
		return nil, nil
	}
	plans, totalRunBytes, hasAnyRun, hasSkippedRun := i.planIterator(spec, job)
	if hasSkippedRun {
		i.iteratorsFallbackParquet.Add(1)
		return nil, nil
	}
	if !hasAnyRun {
		i.iteratorsPrunedEmpty.Add(1)
		return &attributeIndexEmptyIterator{}, nil
	}

	var preloadedDicts map[*attributeIndexRun]*preloadedRunDict

	if !forceIndex && pf != nil {
		// Include topology bytes only for row groups covered by candidate runs.
		var topoBytes uint64
		for rg := job.firstRowGroup; rg < job.endRowGroup && int(rg) < len(i.directory.RowGroupMetas); rg++ {
			topoBytes += i.directory.RowGroupMetas[rg].TopologyLength
		}
		parquetBytes := estimateParquetAttributeBytes(pf, commonSearchRowRange{firstRG: job.firstRowGroup, endRG: job.endRowGroup}, keyPath, valPaths)

		estimatedIndexBytes := totalRunBytes + topoBytes
		if estimatedIndexBytes >= parquetBytes {
			// Check if innerJoin with selective dictionary predicates can prune runs to 0 matches
			// (or to a small subset cheaper than Parquet) using only the tiny dictionary sections.
			var dictOnlyBytes uint64
			allDictPrunable := spec.innerJoin
			for _, fp := range plans {
				for _, run := range fp.runs {
					if !run.Dictionary || !isSelectiveDictPredicate(spec.preds[run.ValueType]) {
						allDictPrunable = false
						break
					}
					dictOnlyBytes += run.DictionaryLength
				}
			}
			if !allDictPrunable || dictOnlyBytes >= parquetBytes {
				i.iteratorsFallbackParquet.Add(1)
				return nil, nil
			}

			// Pre-evaluate dictionaries BEFORE committing to the index so a matching dense run
			// (e.g., resource.deployment.environment.name) falls back to Parquet instead of
			// reading run body + topology > parquetBytes.
			var survivingPlans []attributeIndexFlushPlan
			var survivingBodyBytes uint64
			matchedRGs := make(map[uint32]struct{})
			preloadedDicts = make(map[*attributeIndexRun]*preloadedRunDict)

			for _, fp := range plans {
				inside := job.contains(fp.flush)
				var survivingRuns []*attributeIndexRun
				for _, run := range fp.runs {
					dictCompressed, err := i.readRange(ctx, run.Offset, run.DictionaryLength)
					if err != nil {
						return nil, fmt.Errorf("reading dictionary for %q: %w", run.key, err)
					}
					if attributeIndexChecksum(dictCompressed) != run.DictionaryChecksum {
						return nil, errors.New("attribute index dictionary checksum mismatch")
					}
					dictRaw, err := decodeAttributeIndexSection(dictCompressed, run.DictionaryRawLength)
					if err != nil {
						return nil, fmt.Errorf("decoding dictionary for %q: %w", run.key, err)
					}
					bitsetBytes := 0
					var jobMask []byte
					if i.hasDictRGBitsets() {
						bitsetBytes = attributeIndexRunBitsetBytes(run.RowGroups)
						if !inside {
							jobMask = attributeIndexJobRGMask(run, job, bitsetBytes)
						}
					}
					dictVals, bitsets, err := decodeAttributeIndexParquetDictionaryWithBitsets(dictRaw, run.ValueType, run.EntryCount, bitsetBytes)
					if err != nil {
						return nil, err
					}
					pred := spec.preds[run.ValueType]
					passMask := make([]bool, len(dictVals))
					passing := 0
					var firstRG uint32
					if len(run.RowGroups) > 0 {
						firstRG = run.RowGroups[0].rowGroup
					}
					for idx, v := range dictVals {
						if !pred.KeepValue(v) {
							continue
						}
						if len(jobMask) > 0 && len(bitsets) > 0 {
							entryBits := bitsets[idx*bitsetBytes : (idx+1)*bitsetBytes]
							if !byteBitsetIntersects(entryBits, jobMask) {
								continue
							}
						}
						passMask[idx] = true
						passing++
						if len(bitsets) > 0 {
							entryBits := bitsets[idx*bitsetBytes : (idx+1)*bitsetBytes]
							for bIdx, bVal := range entryBits {
								if len(jobMask) > 0 {
									bVal &= jobMask[bIdx]
								}
								for bVal != 0 {
									bit := bVal & -bVal
									tz := 0
									for tmp := bit; tmp > 1; tmp >>= 1 {
										tz++
									}
									rg := firstRG + uint32(bIdx*8+tz)
									if rg >= job.firstRowGroup && rg < job.endRowGroup {
										matchedRGs[rg] = struct{}{}
									}
									bVal &^= bit
								}
							}
						} else {
							for _, rrg := range run.RowGroups {
								if rrg.rowGroup >= job.firstRowGroup && rrg.rowGroup < job.endRowGroup {
									matchedRGs[rrg.rowGroup] = struct{}{}
								}
							}
						}
					}
					if passing == 0 {
						i.runsDictPruned.Add(1)
						continue
					}
					passAll := passing == len(dictVals)
					if passAll {
						passMask = nil
					}
					preloadedDicts[run] = &preloadedRunDict{
						dictVals: dictVals,
						passMask: passMask,
						passAll:  passAll,
					}
					survivingRuns = append(survivingRuns, run)
					survivingBodyBytes += run.ValuesLength + run.OwnersLength + run.AttrIndexLength + run.ElemIndexLength
				}
				if len(survivingRuns) > 0 {
					survivingPlans = append(survivingPlans, attributeIndexFlushPlan{flush: fp.flush, runs: survivingRuns})
				}
			}

			if len(survivingPlans) == 0 {
				i.iteratorsPrunedEmpty.Add(1)
				return &attributeIndexEmptyIterator{}, nil
			}
			var survivingTopoBytes uint64
			for rg := range matchedRGs {
				if int(rg) < len(i.directory.RowGroupMetas) {
					survivingTopoBytes += i.directory.RowGroupMetas[rg].TopologyLength
				}
			}
			if survivingBodyBytes+survivingTopoBytes >= parquetBytes {
				i.iteratorsFallbackParquet.Add(1)
				return nil, nil
			}
			plans = survivingPlans
		}
	}

	if topoCache == nil {
		topoCache = newAttributeIndexTopologyCache()
	}

	i.iteratorsChosen.Add(1)
	var jobFirstTrace uint32
	if int(job.firstRowGroup) < len(i.directory.RowGroupMetas) {
		jobFirstTrace = i.directory.RowGroupMetas[job.firstRowGroup].FirstTrace
	}
	return &attributeIndexIterator{
		ctx:            ctx,
		reader:         i,
		topoCache:      topoCache,
		preloadedDicts: preloadedDicts,
		spec:           spec,
		job:            job,
		jobFirstTrace:  jobFirstTrace,
		plans:          plans,
		res:            &parquetquery.IteratorResult{},
	}, nil
}

// attributeIndexIterator streams matching generic attributes lazily, one flush at a time,
// using dictionary-first predicate pushdown and zero-sort k-way merging.
type attributeIndexIterator struct {
	ctx            context.Context
	reader         *attributeIndexReader
	topoCache      *attributeIndexTopologyCache
	preloadedDicts map[*attributeIndexRun]*preloadedRunDict
	spec           attributeIndexIteratorSpec
	job            attributeIndexJob
	jobFirstTrace  uint32
	plans          []attributeIndexFlushPlan
	planIdx        int

	// Active flush state
	flushLoaded bool
	cursors     []*attributeIndexRunCursor
	walker      attributeIndexTopologyWalker
	res         *parquetquery.IteratorResult
	closed      bool
}

var _ parquetquery.Iterator = (*attributeIndexIterator)(nil)

func (it *attributeIndexIterator) String() string {
	return fmt.Sprintf("attributeIndexIterator(%s, keys=%v)", it.spec.scope, it.spec.keys)
}

func (it *attributeIndexIterator) Close() {
	it.closed = true
	it.cursors = nil
	if it.spec.collector != nil {
		it.spec.collector.Close()
	}
}

func (it *attributeIndexIterator) Next() (*parquetquery.IteratorResult, error) {
	return it.nextInternal(nil, 0)
}

func (it *attributeIndexIterator) SeekTo(to parquetquery.RowNumber, definitionLevel int) (*parquetquery.IteratorResult, error) {
	return it.nextInternal(&to, definitionLevel)
}

func (it *attributeIndexIterator) nextInternal(seekTo *parquetquery.RowNumber, seekDefLevel int) (*parquetquery.IteratorResult, error) {
	if it.closed {
		return nil, nil
	}

	for {
		if !it.flushLoaded {
			if it.planIdx >= len(it.plans) {
				return nil, nil
			}
			plan := &it.plans[it.planIdx]

			// Skip whole flushes whose traces end before seekTo[0] without reading a single byte.
			if seekTo != nil {
				lastRG := min(plan.flush.LastRowGroup, it.job.endRowGroup-1)
				rgMeta := &it.reader.directory.RowGroupMetas[lastRG]
				endTrace := int32(rgMeta.FirstTrace + rgMeta.TraceCount - it.jobFirstTrace)
				if seekTo[0] >= endTrace {
					it.planIdx++
					continue
				}
			}

			if err := it.loadFlush(plan); err != nil {
				return nil, err
			}
			it.flushLoaded = true
			if len(it.cursors) == 0 {
				it.flushLoaded = false
				it.planIdx++
				continue
			}
		}

		// Compute minimum target owner for SeekTo if we're seeking inside the current flush.
		var minOwner uint32
		hasMinOwner := false
		if seekTo != nil {
			owner, pastFlush, err := it.computeMinOwner(*seekTo, seekDefLevel)
			if err != nil {
				return nil, err
			}
			if pastFlush {
				it.flushLoaded = false
				it.cursors = nil
				it.planIdx++
				continue
			}
			minOwner = owner
			hasMinOwner = true
		}

		// Fast-forward cursors below minOwner.
		if hasMinOwner {
			for idx := 0; idx < len(it.cursors); {
				c := it.cursors[idx]
				if c.hasCurrent && c.curOwner < minOwner {
					if err := c.advanceToOwner(minOwner); err != nil {
						return nil, err
					}
				}
				if !c.hasCurrent {
					it.cursors[idx] = it.cursors[len(it.cursors)-1]
					it.cursors = it.cursors[:len(it.cursors)-1]
					continue
				}
				idx++
			}
			if len(it.cursors) == 0 {
				it.flushLoaded = false
				it.planIdx++
				continue
			}
		}

		// Pick cursor with minimum (curOwner, curAttrIdx).
		bestIdx := 0
		if len(it.cursors) > 1 {
			for idx := 1; idx < len(it.cursors); idx++ {
				a, b := it.cursors[idx], it.cursors[bestIdx]
				if a.curOwner < b.curOwner || (a.curOwner == b.curOwner && a.curAttrIdx < b.curAttrIdx) {
					bestIdx = idx
				}
			}
		}
		cur := it.cursors[bestIdx]
		owner := cur.curOwner
		attrIdx := cur.curAttrIdx

		rn, err := it.walker.ownerToRowNumber(it.ctx, it.reader, it.topoCache, it.jobFirstTrace, it.spec.scope, owner, attrIdx)
		if err != nil {
			return nil, err
		}

		// Build IteratorResult BEFORE advancing cursor (so cur.curVals stays valid).
		skip := seekTo != nil && parquetquery.CompareRowNumbers(seekDefLevel, rn, *seekTo) < 0
		var emitted *parquetquery.IteratorResult
		if !skip {
			emitted = it.emit(rn, cur)
		}

		// Advance the winning cursor to its next attribute.
		if err := cur.advance(); err != nil {
			return nil, err
		}
		if !cur.hasCurrent {
			it.cursors[bestIdx] = it.cursors[len(it.cursors)-1]
			it.cursors = it.cursors[:len(it.cursors)-1]
			if len(it.cursors) == 0 {
				it.flushLoaded = false
				it.planIdx++
			}
		}

		if emitted != nil {
			return emitted, nil
		}
	}
}

func (it *attributeIndexIterator) emit(rn parquetquery.RowNumber, cur *attributeIndexRunCursor) *parquetquery.IteratorResult {
	res := it.res
	res.RowNumber = rn
	res.Entries = res.Entries[:0]
	res.OtherEntries = res.OtherEntries[:0]

	if it.spec.selectKey != "" {
		res.AppendValue(it.spec.selectKey, cur.keyVal)
	}
	if selVal := it.spec.selectVal[cur.valueType]; selVal != "" {
		for _, v := range cur.curVals {
			res.AppendValue(selVal, v)
		}
	}

	if it.spec.collector != nil {
		it.spec.collector.Reset(rn)
		it.spec.collector.Collect(res, nil)
		return it.spec.collector.Result()
	}
	if it.spec.groupPred != nil {
		if !it.spec.groupPred.KeepGroup(res) {
			return nil
		}
	}
	return res
}

func (it *attributeIndexIterator) loadFlush(plan *attributeIndexFlushPlan) error {
	it.cursors = it.cursors[:0]
	it.walker.reset(max(plan.flush.FirstRowGroup, it.job.firstRowGroup), min(plan.flush.LastRowGroup, it.job.endRowGroup-1))
	inside := it.job.contains(plan.flush)

	for _, run := range plan.runs {
		start, end := uint64(0), run.EntryCount
		if !inside {
			start, end = it.job.runSlice(run)
		}
		if start == end {
			continue
		}
		cursor, err := it.openRunCursor(run, start, end)
		if err != nil {
			return err
		}
		if cursor != nil && cursor.hasCurrent {
			it.cursors = append(it.cursors, cursor)
		}
	}
	return nil
}

func (it *attributeIndexIterator) openRunCursor(run *attributeIndexRun, start, end uint64) (*attributeIndexRunCursor, error) {
	vt := run.ValueType
	hasPred := it.spec.hasPred[vt]
	pred := it.spec.preds[vt]

	// Determine whether we can skip values or skip the whole run via dictionary-first check.
	var (
		dictVals      []parquet.Value
		passMask      []bool
		passAll       bool
		allFailValues bool
		preloadedBuf  []byte // non-nil when dictionary + body were fetched in one readRange
	)

	if vt == attributeIndexPresence || !hasPred {
		// Presence runs or value types not in valueIters have no passing values.
		if it.spec.innerJoin {
			return nil, nil
		}
		allFailValues = true
	} else if run.Dictionary {
		if pre, ok := it.preloadedDicts[run]; ok {
			dictVals = pre.dictVals
			passMask = pre.passMask
			passAll = pre.passAll
		} else {
			const minTwoStageBodyBytes = 512
			bodyLen := run.ValuesLength + run.OwnersLength + run.AttrIndexLength + run.ElemIndexLength
			singleRead := !isSelectiveDictPredicate(pred) || bodyLen <= minTwoStageBodyBytes

			var dictCompressed []byte
			if singleRead {
				allBuf, err := it.reader.readRange(it.ctx, run.Offset, run.DictionaryLength+bodyLen)
				if err != nil {
					return nil, fmt.Errorf("reading run for %q: %w", run.key, err)
				}
				dictCompressed = allBuf[:run.DictionaryLength]
				preloadedBuf = allBuf[run.DictionaryLength:]
			} else {
				// Fetch ONLY the dictionary section first so 0-match runs skip the body completely.
				var err error
				dictCompressed, err = it.reader.readRange(it.ctx, run.Offset, run.DictionaryLength)
				if err != nil {
					return nil, fmt.Errorf("reading dictionary for %q: %w", run.key, err)
				}
			}
			if attributeIndexChecksum(dictCompressed) != run.DictionaryChecksum {
				return nil, errors.New("attribute index dictionary checksum mismatch")
			}
			dictRaw, err := decodeAttributeIndexSection(dictCompressed, run.DictionaryRawLength)
			if err != nil {
				return nil, fmt.Errorf("decoding dictionary for %q: %w", run.key, err)
			}
			bitsetBytes := 0
			var jobMask []byte
			if it.reader.hasDictRGBitsets() {
				bitsetBytes = attributeIndexRunBitsetBytes(run.RowGroups)
				if bitsetBytes > 0 && (start > 0 || end < run.EntryCount) {
					jobMask = attributeIndexJobRGMask(run, it.job, bitsetBytes)
				}
			}
			var bitsets []byte
			dictVals, bitsets, err = decodeAttributeIndexParquetDictionaryWithBitsets(dictRaw, vt, run.EntryCount, bitsetBytes)
			if err != nil {
				return nil, err
			}

			if pred == nil {
				passAll = true
			} else {
				passMask = make([]bool, len(dictVals))
				passing := 0
				for idx, v := range dictVals {
					if !pred.KeepValue(v) {
						continue
					}
					if len(jobMask) > 0 && len(bitsets) > 0 {
						entryBits := bitsets[idx*bitsetBytes : (idx+1)*bitsetBytes]
						if !byteBitsetIntersects(entryBits, jobMask) {
							continue
						}
					}
					passMask[idx] = true
					passing++
				}
				if passing == 0 {
					it.reader.runsDictPruned.Add(1)
					if it.spec.innerJoin {
						return nil, nil
					}
					allFailValues = true
				} else if passing == len(dictVals) {
					passAll = true
					passMask = nil
				}
			}
		}
	} else if pred == nil {
		passAll = true
	}

	// Read remaining needed sections in ONE contiguous range request (or slice from preloadedBuf).
	var (
		needValues = !allFailValues && vt != attributeIndexPresence
		needElem   = needValues && run.ElemIndexLength > 0
		buf        []byte
	)
	if preloadedBuf != nil {
		if needValues {
			buf = preloadedBuf
		} else {
			buf = preloadedBuf[run.ValuesLength:]
		}
	} else {
		var readStart, readLen uint64
		if needValues {
			readStart = run.Offset + run.DictionaryLength
			readLen = run.ValuesLength + run.OwnersLength + run.AttrIndexLength
			if needElem {
				readLen += run.ElemIndexLength
			}
		} else {
			readStart = run.Offset + run.DictionaryLength + run.ValuesLength
			readLen = run.OwnersLength + run.AttrIndexLength
		}

		var err error
		buf, err = it.reader.readRange(it.ctx, readStart, readLen)
		if err != nil {
			return nil, fmt.Errorf("reading run sections for %q: %w", run.key, err)
		}
	}

	pos := uint64(0)
	var (
		valsRaw, ownersRaw, attrIdxRaw, elemIdxRaw []byte
		err                                        error
	)

	if needValues {
		valsCompressed := buf[pos : pos+run.ValuesLength]
		pos += run.ValuesLength
		if attributeIndexChecksum(valsCompressed) != run.ValuesChecksum {
			return nil, errors.New("attribute index values checksum mismatch")
		}
		if valsRaw, err = decodeAttributeIndexSection(valsCompressed, run.ValuesRawLength); err != nil {
			return nil, err
		}
	}

	ownersCompressed := buf[pos : pos+run.OwnersLength]
	pos += run.OwnersLength
	if attributeIndexChecksum(ownersCompressed) != run.OwnersChecksum {
		return nil, errors.New("attribute index owners checksum mismatch")
	}
	if ownersRaw, err = decodeAttributeIndexSection(ownersCompressed, run.OwnersRawLength); err != nil {
		return nil, err
	}

	attrIdxCompressed := buf[pos : pos+run.AttrIndexLength]
	pos += run.AttrIndexLength
	if attributeIndexChecksum(attrIdxCompressed) != run.AttrIndexChecksum {
		return nil, errors.New("attribute index attr-index checksum mismatch")
	}
	if attrIdxRaw, err = decodeAttributeIndexSection(attrIdxCompressed, run.AttrIndexRawLength); err != nil {
		return nil, err
	}

	if needElem {
		elemIdxCompressed := buf[pos : pos+run.ElemIndexLength]
		if attributeIndexChecksum(elemIdxCompressed) != run.ElemIndexChecksum {
			return nil, errors.New("attribute index elem-index checksum mismatch")
		}
		if elemIdxRaw, err = decodeAttributeIndexSection(elemIdxCompressed, run.ElemIndexRawLength); err != nil {
			return nil, err
		}
	}

	cur := &attributeIndexRunCursor{
		keyVal:        parquet.ByteArrayValue([]byte(run.key)),
		valueType:     vt,
		dictionary:    run.Dictionary,
		innerJoin:     it.spec.innerJoin,
		allFailValues: allFailValues,
		passAll:       passAll,
		passMask:      passMask,
		pred:          pred,
		dictVals:      dictVals,
		valsDec:       attributeIndexDecoder{data: valsRaw},
		ownersDec:     attributeIndexDecoder{data: ownersRaw},
		attrIdxDec:    attributeIndexDecoder{data: attrIdxRaw},
		elemIdxDec:    attributeIndexDecoder{data: elemIdxRaw},
		hasElemIdx:    len(elemIdxRaw) > 0,
		endPos:        end,
	}

	// Skip entries before job slice start (only non-zero for partial multi-RG flushes).
	for cur.entryPos < start {
		if err := cur.readNextRawEntry(); err != nil {
			return nil, err
		}
	}
	// Prime the first entry.
	if err := cur.primeFirst(); err != nil {
		return nil, err
	}
	return cur, nil
}

// attributeIndexRunCursor streams stored attributes (owner, attrIdx, passing values) from a run
// without allocating an entry slice or sorting.
type attributeIndexRunCursor struct {
	keyVal        parquet.Value
	valueType     attributeIndexValueType
	dictionary    bool
	innerJoin     bool
	allFailValues bool
	passAll       bool
	passMask      []bool
	pred          parquetquery.Predicate
	dictVals      []parquet.Value

	valsDec    attributeIndexDecoder
	ownersDec  attributeIndexDecoder
	attrIdxDec attributeIndexDecoder
	elemIdxDec attributeIndexDecoder
	hasElemIdx bool

	entryPos uint64
	endPos   uint64

	// Peeked raw entry state
	hasPeek   bool
	peekOwner uint32
	peekAttr  int32
	peekPass  bool
	peekVal   parquet.Value
	lastOwner uint32

	// Current grouped attribute state
	hasCurrent bool
	curOwner   uint32
	curAttrIdx int32
	curVals    []parquet.Value
}

func (c *attributeIndexRunCursor) readNextRawEntry() error {
	if c.entryPos >= c.endPos {
		c.hasPeek = false
		return nil
	}
	ownerDelta, err := c.ownersDec.uvarint()
	if err != nil {
		return err
	}
	owner := c.lastOwner + uint32(ownerDelta)
	c.lastOwner = owner

	attrU, err := c.attrIdxDec.uvarint()
	if err != nil {
		return err
	}
	if c.hasElemIdx {
		if _, err := c.elemIdxDec.uvarint(); err != nil {
			return err
		}
	}

	var pass bool
	var val parquet.Value
	if !c.allFailValues {
		if c.dictionary {
			code, err := c.valsDec.uvarint()
			if err != nil {
				return err
			}
			if code >= uint64(len(c.dictVals)) {
				return errors.New("attribute index dictionary code out of bounds")
			}
			if c.passAll || c.passMask[code] {
				pass = true
				val = c.dictVals[code]
			}
		} else {
			v, err := decodeAttributeIndexParquetValue(&c.valsDec, c.valueType)
			if err != nil {
				return err
			}
			if c.passAll || c.pred == nil || c.pred.KeepValue(v) {
				pass = true
				val = v
			}
		}
	}

	c.entryPos++
	c.hasPeek = true
	c.peekOwner = owner
	c.peekAttr = int32(attrU)
	c.peekPass = pass
	c.peekVal = val
	return nil
}

func (c *attributeIndexRunCursor) primeFirst() error {
	if err := c.readNextRawEntry(); err != nil {
		return err
	}
	return c.advance()
}

func (c *attributeIndexRunCursor) advance() error {
	for c.hasPeek {
		owner := c.peekOwner
		attrIdx := c.peekAttr
		c.curVals = c.curVals[:0]

		for c.hasPeek && c.peekOwner == owner && c.peekAttr == attrIdx {
			if c.peekPass {
				c.curVals = append(c.curVals, c.peekVal)
			}
			if err := c.readNextRawEntry(); err != nil {
				return err
			}
		}

		if !c.innerJoin || len(c.curVals) > 0 {
			c.hasCurrent = true
			c.curOwner = owner
			c.curAttrIdx = attrIdx
			return nil
		}
	}
	c.hasCurrent = false
	return nil
}

func (c *attributeIndexRunCursor) advanceToOwner(minOwner uint32) error {
	// Skip peeked raw entries below minOwner before grouping.
	for c.hasPeek && c.peekOwner < minOwner {
		if err := c.readNextRawEntry(); err != nil {
			return err
		}
	}
	return c.advance()
}

func decodeAttributeIndexParquetDictionary(data []byte, valueType attributeIndexValueType, maxEntries uint64) ([]parquet.Value, error) {
	vals, _, err := decodeAttributeIndexParquetDictionaryWithBitsets(data, valueType, maxEntries, 0)
	return vals, err
}

func decodeAttributeIndexParquetDictionaryWithBitsets(data []byte, valueType attributeIndexValueType, maxEntries uint64, bitsetBytes int) ([]parquet.Value, []byte, error) {
	d := attributeIndexDecoder{data: data}
	count, err := d.uvarint()
	if err != nil {
		return nil, nil, err
	}
	if count == 0 || count > maxEntries || count > attributeIndexMaxEntries || count > uint64(d.remaining()+1) {
		return nil, nil, errors.New("invalid attribute index dictionary count")
	}
	var bitsets []byte
	if bitsetBytes > 0 {
		totalBitsetBytes := int(count) * bitsetBytes
		if totalBitsetBytes < 0 || totalBitsetBytes > d.remaining() {
			return nil, nil, errors.New("attribute index dictionary bitsets exceed section size")
		}
		bitsets = data[len(data)-totalBitsetBytes:]
		d.data = data[:len(data)-totalBitsetBytes]
	}
	vals := make([]parquet.Value, int(count))
	for idx := range vals {
		v, err := decodeAttributeIndexParquetValue(&d, valueType)
		if err != nil {
			return nil, nil, err
		}
		vals[idx] = v
	}
	if d.remaining() != 0 {
		return nil, nil, errors.New("trailing data in attribute index dictionary")
	}
	return vals, bitsets, nil
}

func decodeAttributeIndexParquetValue(d *attributeIndexDecoder, valueType attributeIndexValueType) (parquet.Value, error) {
	switch valueType {
	case attributeIndexString:
		b, err := d.bytes()
		if err != nil {
			return parquet.Value{}, err
		}
		return parquet.ByteArrayValue(b), nil
	case attributeIndexInt:
		v, err := d.varint()
		if err != nil {
			return parquet.Value{}, err
		}
		return parquet.Int64Value(v), nil
	case attributeIndexDouble:
		bits, err := d.uint64()
		if err != nil {
			return parquet.Value{}, err
		}
		return parquet.DoubleValue(math.Float64frombits(bits)), nil
	case attributeIndexBool:
		v, err := d.uint8()
		if err != nil {
			return parquet.Value{}, err
		}
		if v > 1 {
			return parquet.Value{}, errors.New("invalid attribute index boolean")
		}
		return parquet.BooleanValue(v == 1), nil
	default:
		return parquet.Value{}, fmt.Errorf("invalid attribute index value type %d", valueType)
	}
}

// attributeIndexTopologyWalker converts monotonically increasing owner ordinals to parquetquery.RowNumber
// in O(1) amortized time using per-RG topology offset arrays.
type attributeIndexTopologyWalker struct {
	firstRG  uint32
	lastRG   uint32
	curRG    uint32
	loadedRG bool
	rgMeta   *attributeIndexRowGroupMeta
	topo     *attributeIndexRowGroupTopologyData

	traceHint int
	resHint   int
	scopeHint int
	spanHint  int
}

func (w *attributeIndexTopologyWalker) reset(firstRG, lastRG uint32) {
	w.firstRG = firstRG
	w.lastRG = lastRG
	w.curRG = firstRG
	w.loadedRG = false
	w.rgMeta = nil
	w.topo = nil
	w.traceHint = 0
	w.resHint = 0
	w.scopeHint = 0
	w.spanHint = 0
}

func (w *attributeIndexTopologyWalker) ensureRG(ctx context.Context, reader *attributeIndexReader, topoCache *attributeIndexTopologyCache, scope attributeIndexScope, owner uint32) error {
	if w.loadedRG && owner >= w.rgMeta.FirstOwner[scope] && owner < w.rgMeta.FirstOwner[scope]+w.rgMeta.OwnerCount[scope] {
		return nil
	}
	for rg := w.curRG; rg <= w.lastRG; rg++ {
		meta := &reader.directory.RowGroupMetas[rg]
		if owner >= meta.FirstOwner[scope] && owner < meta.FirstOwner[scope]+meta.OwnerCount[scope] {
			topo, err := topoCache.load(ctx, reader, rg, scope)
			if err != nil {
				return err
			}
			w.curRG = rg
			w.rgMeta = meta
			w.topo = topo
			w.loadedRG = true
			w.traceHint = 0
			w.resHint = 0
			w.scopeHint = 0
			w.spanHint = 0
			return nil
		}
	}
	return fmt.Errorf("owner %d out of bounds for %s in row groups [%d,%d]", owner, scope, w.firstRG, w.lastRG)
}

func findParentIndex(arr []uint32, child uint32, hint *int) int {
	n := len(arr)
	p := *hint
	if p < n && arr[p] <= child {
		if p+1 == n || arr[p+1] > child {
			return p
		}
		if p+2 == n || arr[p+2] > child {
			*hint = p + 1
			return p + 1
		}
	}
	// Binary search for the last index with arr[i] <= child.
	idx := sort.Search(n, func(i int) bool { return arr[i] > child }) - 1
	if idx < 0 {
		idx = 0
	}
	*hint = idx
	return idx
}

func (w *attributeIndexTopologyWalker) ownerToRowNumber(ctx context.Context, reader *attributeIndexReader, topoCache *attributeIndexTopologyCache, jobFirstTrace uint32, scope attributeIndexScope, owner uint32, attrIdx int32) (parquetquery.RowNumber, error) {
	if err := w.ensureRG(ctx, reader, topoCache, scope, owner); err != nil {
		return parquetquery.EmptyRowNumber(), err
	}
	rn := parquetquery.EmptyRowNumber()
	local := owner - w.rgMeta.FirstOwner[scope]
	traceBase := int32(w.rgMeta.FirstTrace - jobFirstTrace)
	topo := w.topo

	switch scope {
	case attributeIndexScopeResource:
		tIdx := findParentIndex(topo.traceFirstResource, local, &w.traceHint)
		rn[0] = traceBase + int32(tIdx)
		rn[1] = int32(local - topo.traceFirstResource[tIdx])
		rn[2] = attrIdx
	case attributeIndexScopeInstrumentation:
		rIdx := findParentIndex(topo.resourceFirstScope, local, &w.resHint)
		tIdx := findParentIndex(topo.traceFirstResource, uint32(rIdx), &w.traceHint)
		rn[0] = traceBase + int32(tIdx)
		rn[1] = int32(uint32(rIdx) - topo.traceFirstResource[tIdx])
		rn[2] = int32(local - topo.resourceFirstScope[rIdx])
		rn[3] = attrIdx
	case attributeIndexScopeSpan:
		scIdx := findParentIndex(topo.scopeFirstSpan, local, &w.scopeHint)
		rIdx := findParentIndex(topo.resourceFirstScope, uint32(scIdx), &w.resHint)
		tIdx := findParentIndex(topo.traceFirstResource, uint32(rIdx), &w.traceHint)
		rn[0] = traceBase + int32(tIdx)
		rn[1] = int32(uint32(rIdx) - topo.traceFirstResource[tIdx])
		rn[2] = int32(uint32(scIdx) - topo.resourceFirstScope[rIdx])
		rn[3] = int32(local - topo.scopeFirstSpan[scIdx])
		rn[4] = attrIdx
	case attributeIndexScopeEvent:
		spIdx := findParentIndex(topo.spanFirstEvent, local, &w.spanHint)
		scIdx := findParentIndex(topo.scopeFirstSpan, uint32(spIdx), &w.scopeHint)
		rIdx := findParentIndex(topo.resourceFirstScope, uint32(scIdx), &w.resHint)
		tIdx := findParentIndex(topo.traceFirstResource, uint32(rIdx), &w.traceHint)
		rn[0] = traceBase + int32(tIdx)
		rn[1] = int32(uint32(rIdx) - topo.traceFirstResource[tIdx])
		rn[2] = int32(uint32(scIdx) - topo.resourceFirstScope[rIdx])
		rn[3] = int32(uint32(spIdx) - topo.scopeFirstSpan[scIdx])
		rn[4] = int32(local - topo.spanFirstEvent[spIdx])
		rn[5] = attrIdx
	case attributeIndexScopeLink:
		spIdx := findParentIndex(topo.spanFirstLink, local, &w.spanHint)
		scIdx := findParentIndex(topo.scopeFirstSpan, uint32(spIdx), &w.scopeHint)
		rIdx := findParentIndex(topo.resourceFirstScope, uint32(scIdx), &w.resHint)
		tIdx := findParentIndex(topo.traceFirstResource, uint32(rIdx), &w.traceHint)
		rn[0] = traceBase + int32(tIdx)
		rn[1] = int32(uint32(rIdx) - topo.traceFirstResource[tIdx])
		rn[2] = int32(uint32(scIdx) - topo.resourceFirstScope[rIdx])
		rn[3] = int32(uint32(spIdx) - topo.scopeFirstSpan[scIdx])
		rn[4] = int32(local - topo.spanFirstLink[spIdx])
		rn[5] = attrIdx
	}
	return rn, nil
}

// computeMinOwner maps seekTo to the smallest owner ordinal in the current flush that could
// satisfy CompareRowNumbers(seekDefLevel, rn, seekTo) >= 0.
func (it *attributeIndexIterator) computeMinOwner(seekTo parquetquery.RowNumber, seekDefLevel int) (uint32, bool, error) {
	firstRG := it.walker.firstRG
	lastRG := it.walker.lastRG
	scope := it.spec.scope

	// Locate the first RG in this flush whose trace range reaches seekTo[0].
	targetRG := firstRG
	for targetRG <= lastRG {
		rgMeta := &it.reader.directory.RowGroupMetas[targetRG]
		endTrace := int32(rgMeta.FirstTrace + rgMeta.TraceCount - it.jobFirstTrace)
		if seekTo[0] < endTrace {
			break
		}
		targetRG++
	}
	if targetRG > lastRG {
		return 0, true, nil
	}

	rgMeta := &it.reader.directory.RowGroupMetas[targetRG]
	startTrace := int32(rgMeta.FirstTrace - it.jobFirstTrace)
	if seekTo[0] < startTrace {
		return rgMeta.FirstOwner[scope], false, nil
	}
	if rgMeta.OwnerCount[scope] == 0 {
		// No owners of this scope in targetRG; advance to next RG's first owner.
		return rgMeta.FirstOwner[scope], false, nil
	}

	topo, err := it.topoCache.load(it.ctx, it.reader, targetRG, scope)
	if err != nil {
		return 0, false, err
	}

	// Descend from trace to scope level.
	childRange := func(arr []uint32, parentIdx uint32, totalChildren uint32) (uint32, uint32) {
		start := arr[parentIdx]
		end := totalChildren
		if int(parentIdx)+1 < len(arr) {
			end = arr[parentIdx+1]
		}
		return start, end
	}

	descendToScope := func(level int, idx uint32) uint32 {
		// Given a local index at `level` (1=res, 2=scope, 3=span, 4=event/link), walk first-child down to scope.
		if level == 1 {
			if scope == attributeIndexScopeResource {
				return idx
			}
			if idx >= rgMeta.OwnerCount[attributeIndexScopeResource] {
				return rgMeta.OwnerCount[scope]
			}
			idx = topo.resourceFirstScope[idx]
			level = 2
		}
		if level == 2 {
			if scope == attributeIndexScopeInstrumentation {
				return idx
			}
			if idx >= rgMeta.OwnerCount[attributeIndexScopeInstrumentation] {
				return rgMeta.OwnerCount[scope]
			}
			idx = topo.scopeFirstSpan[idx]
			level = 3
		}
		if level == 3 {
			if scope == attributeIndexScopeSpan {
				return idx
			}
			if idx >= rgMeta.OwnerCount[attributeIndexScopeSpan] {
				return rgMeta.OwnerCount[scope]
			}
			if scope == attributeIndexScopeEvent {
				return topo.spanFirstEvent[idx]
			}
			return topo.spanFirstLink[idx]
		}
		return idx
	}

	tLocal := uint32(seekTo[0] - startTrace)
	resStart, resEnd := childRange(topo.traceFirstResource, tLocal, rgMeta.OwnerCount[attributeIndexScopeResource])
	if seekDefLevel < 1 || seekTo[1] < 0 {
		return rgMeta.FirstOwner[scope] + descendToScope(1, resStart), false, nil
	}
	if uint32(seekTo[1]) >= resEnd-resStart {
		return rgMeta.FirstOwner[scope] + descendToScope(1, resEnd), false, nil
	}
	resLocal := resStart + uint32(seekTo[1])
	if scope == attributeIndexScopeResource {
		return rgMeta.FirstOwner[scope] + resLocal, false, nil
	}

	scStart, scEnd := childRange(topo.resourceFirstScope, resLocal, rgMeta.OwnerCount[attributeIndexScopeInstrumentation])
	if seekDefLevel < 2 || seekTo[2] < 0 {
		return rgMeta.FirstOwner[scope] + descendToScope(2, scStart), false, nil
	}
	if uint32(seekTo[2]) >= scEnd-scStart {
		return rgMeta.FirstOwner[scope] + descendToScope(2, scEnd), false, nil
	}
	scLocal := scStart + uint32(seekTo[2])
	if scope == attributeIndexScopeInstrumentation {
		return rgMeta.FirstOwner[scope] + scLocal, false, nil
	}

	spStart, spEnd := childRange(topo.scopeFirstSpan, scLocal, rgMeta.OwnerCount[attributeIndexScopeSpan])
	if seekDefLevel < 3 || seekTo[3] < 0 {
		return rgMeta.FirstOwner[scope] + descendToScope(3, spStart), false, nil
	}
	if uint32(seekTo[3]) >= spEnd-spStart {
		return rgMeta.FirstOwner[scope] + descendToScope(3, spEnd), false, nil
	}
	spLocal := spStart + uint32(seekTo[3])
	if scope == attributeIndexScopeSpan {
		return rgMeta.FirstOwner[scope] + spLocal, false, nil
	}

	var leafArr []uint32
	if scope == attributeIndexScopeEvent {
		leafArr = topo.spanFirstEvent
	} else {
		leafArr = topo.spanFirstLink
	}
	leafStart, leafEnd := childRange(leafArr, spLocal, rgMeta.OwnerCount[scope])
	if seekDefLevel < 4 || seekTo[4] < 0 {
		return rgMeta.FirstOwner[scope] + leafStart, false, nil
	}
	if uint32(seekTo[4]) >= leafEnd-leafStart {
		return rgMeta.FirstOwner[scope] + leafEnd, false, nil
	}
	return rgMeta.FirstOwner[scope] + leafStart + uint32(seekTo[4]), false, nil
}
