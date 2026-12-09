package vparquet5

import (
	"bytes"
	"container/heap"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/golang/snappy"
	"github.com/google/uuid"
	"github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/parquet-go/parquet-go"
)

// Experimental prototype comparing two extensions beyond owner-major Milestone 3:
//   - ExpA (expModeRGBitset): per-value row-group bitsets in run dictionaries covering
//     generic attributes, dedicated columns, and low/medium-cardinality intrinsics.
//     Prunes Parquet row groups before column decode and answers sharded SearchTagValues
//     from the dictionary alone without storing per-entry valuesData.
//   - ExpB (expModeInverted): ExpA plus value-major inverted posting slices (dictCode ->
//     delta-encoded direct RowNumbers, no topology section) with dense-value posting skip
//     (>denseRatio skips postings for that single code while keeping its dict+bitset).

type expIndexMode uint8

const (
	expModeRGBitset expIndexMode = iota
	expModeInverted
)

var errExpIndexRunSkipped = errors.New("exp attribute index run skipped due to high cardinality")

// AttributeIndexMode names the index format written by offline generation tooling.
type AttributeIndexMode string

const (
	AttributeIndexModeOwnerMajor AttributeIndexMode = "owner-major"
	AttributeIndexModeRGBitset   AttributeIndexMode = "rg-bitset"
	AttributeIndexModeInverted   AttributeIndexMode = "inverted"
)

type expAttrClass uint8

const (
	expClassGeneric expAttrClass = iota
	expClassDedicated
	expClassIntrinsic
)

type expKeyID struct {
	class     expAttrClass
	scope     attributeIndexScope
	key       string
	valueType attributeIndexValueType
}

type expPosting struct {
	rg      uint32
	trace   uint32
	res     uint32
	scope   uint32
	span    uint32
	attrIdx int32
}

// expPostingWriter encodes postings incrementally into compact delta-varints
// to keep writer memory small on multi-GB blocks.
type expPostingWriter struct {
	buf       []byte
	prevRG    uint32
	prevTrace uint32
	count     uint64
	skipped   bool
}

func (w *expPostingWriter) append(class expAttrClass, scope attributeIndexScope, p expPosting) {
	w.count++
	if w.skipped {
		return
	}
	deltaRG := p.rg - w.prevRG
	w.buf = appendSmallUvarint(w.buf, uint64(deltaRG))
	if deltaRG > 0 {
		w.prevRG = p.rg
		w.prevTrace = 0
	}
	deltaTrace := p.trace - w.prevTrace
	w.buf = appendSmallUvarint(w.buf, uint64(deltaTrace))
	w.prevTrace = p.trace
	w.buf = appendSmallUvarint(w.buf, uint64(p.res))
	if scope == attributeIndexScopeSpan {
		w.buf = appendSmallUvarint(w.buf, uint64(p.scope))
		w.buf = appendSmallUvarint(w.buf, uint64(p.span))
	}
	if class == expClassGeneric {
		w.buf = appendSmallUvarint(w.buf, uint64(p.attrIdx))
	}
}

func (w *expPostingWriter) drop() {
	w.skipped = true
	w.buf = nil
}

type expBuildOptions struct {
	Mode expIndexMode
	// DensePostingMaxRatio skips storing postings for an individual dedicated/intrinsic
	// dictionary value when its count exceeds DensePostingMaxRatio * scopeOwnerCount
	// (e.g. 0.25 skips status=ok or http.status_code=200 while keeping rare values indexed).
	// Zero disables dense-value skipping.
	DensePostingMaxRatio float64
}

// ExpAttributeIndexBuildStats describes one generated experimental index.
type ExpAttributeIndexBuildStats struct {
	SizeBytes           uint64
	DirectoryBytes      uint64
	DictionaryBytes     uint64
	PostingBytes        uint64
	Keys                uint64
	SkippedHighCardKeys uint64
	SkippedDenseValues  uint64
	IndexedPostings     uint64
}

type expBuildStats = ExpAttributeIndexBuildStats

// BuildAttributeIndexByMode builds an offline index in one of the supported benchmark modes:
// "owner-major" (Milestone 3 with GUID skip), "rg-bitset" (ExpA), or "inverted" (ExpB).
func BuildAttributeIndexByMode(pf *parquet.File, meta *backend.BlockMeta, output io.Writer, mode AttributeIndexMode, flushBudgetBytes int, footerHash [32]byte) (ExpAttributeIndexBuildStats, error) {
	switch mode {
	case "", AttributeIndexModeOwnerMajor:
		if flushBudgetBytes == 0 {
			flushBudgetBytes = defaultAttributeIndexFlushBudgetBytes
		}
		st, err := BuildAttributeIndexWithOptions(pf, meta, output, footerHash, attributeIndexWriterOptions{
			FlushBudgetBytes:        flushBudgetBytes,
			IncludeIterators:        true,
			SkipHighCardinalityRuns: true,
		})
		if err != nil {
			return ExpAttributeIndexBuildStats{}, err
		}
		return ExpAttributeIndexBuildStats{
			SizeBytes:       st.SizeBytes,
			DirectoryBytes:  st.DirectoryBytes,
			Keys:            st.Runs,
			IndexedPostings: st.Entries,
		}, nil
	case AttributeIndexModeRGBitset:
		return buildExpAttributeIndex(pf, meta, output, expBuildOptions{Mode: expModeRGBitset})
	case AttributeIndexModeInverted:
		return buildExpAttributeIndex(pf, meta, output, expBuildOptions{Mode: expModeInverted, DensePostingMaxRatio: 0.25})
	default:
		return ExpAttributeIndexBuildStats{}, fmt.Errorf("unknown attribute index mode %q (want owner-major, rg-bitset, or inverted)", mode)
	}
}

type expDirKey struct {
	Class         expAttrClass
	Scope         attributeIndexScope
	Key           string
	ValueType     attributeIndexValueType
	Skipped       bool
	EntryCount    uint64
	DistinctCount uint64
	DictOffset    uint64
	DictLength    uint64
	DictRawLength uint64
	KeyRGBitset   []uint64
}

type expDirectory struct {
	Mode        expIndexMode
	RowGroups   uint32
	BitsetWords uint32
	Keys        []expDirKey
}

type expDictEntry struct {
	val            parquet.Value
	strVal         string
	intVal         int64
	dblVal         float64
	boolVal        bool
	rgBitset       []uint64
	postingOffset  uint64
	postingLength  uint64
	postingRawLen  uint64
	postingCount   uint64
	postingSkipped bool
}

type expDecodedDict struct {
	valueType attributeIndexValueType
	entries   []expDictEntry
}

type expRunAccum struct {
	id         expKeyID
	entries    uint64
	keyBitset  []uint64
	valToCode  map[attributeIndexValueIdentity]int
	vals       []attributeIndexValueIdentity
	valBitsets [][]uint64
	postings   []expPostingWriter
	skipped    bool
}

func buildExpAttributeIndex(pf *parquet.File, meta *backend.BlockMeta, output io.Writer, opts expBuildOptions) (expBuildStats, error) {
	var stats expBuildStats
	rgs := pf.RowGroups()
	numRGs := len(rgs)
	bitsetWords := (numRGs + 63) / 64
	if bitsetWords == 0 {
		bitsetWords = 1
	}

	dedicated := map[attributeIndexScope]dedicatedColumnMapping{
		attributeIndexScopeResource: dedicatedColumnsToColumnMapping(meta.DedicatedColumns, backend.DedicatedColumnScopeResource),
		attributeIndexScopeSpan:     dedicatedColumnsToColumnMapping(meta.DedicatedColumns, backend.DedicatedColumnScopeSpan),
		attributeIndexScopeEvent:    dedicatedColumnsToColumnMapping(meta.DedicatedColumns, backend.DedicatedColumnScopeEvent),
	}
	schema, _, _ := SchemaWithDynamicChanges(TraceSchemaConfig{DedicatedColumns: meta.DedicatedColumns, Options: meta.Options})

	runs := make(map[expKeyID]*expRunAccum)
	var scopeOwners [attributeIndexScopeCount]uint64

	getRun := func(id expKeyID) *expRunAccum {
		r, ok := runs[id]
		if !ok {
			r = &expRunAccum{
				id:        id,
				keyBitset: make([]uint64, bitsetWords),
				valToCode: make(map[attributeIndexValueIdentity]int),
			}
			runs[id] = r
		}
		return r
	}

	supportsPostings := func(id expKeyID) bool {
		return opts.Mode == expModeInverted && (id.scope == attributeIndexScopeResource || id.scope == attributeIndexScopeSpan)
	}

	addVal := func(id expKeyID, val attributeIndexValueIdentity, p expPosting) {
		r := getRun(id)
		r.entries++
		r.keyBitset[p.rg/64] |= 1 << (p.rg % 64)
		if r.skipped {
			return
		}
		// High-cardinality early abort for GUID-like attributes.
		if id.valueType != attributeIndexBool && id.valueType != attributeIndexPresence {
			if (r.entries == 512 && len(r.vals)*20 >= int(r.entries)*19) ||
				(r.entries == 4096 && len(r.vals)*10 >= int(r.entries)*9) {
				r.skipped = true
				r.valToCode = nil
				r.vals = nil
				r.valBitsets = nil
				r.postings = nil
				return
			}
		}
		code, ok := r.valToCode[val]
		if !ok {
			code = len(r.vals)
			r.valToCode[val] = code
			r.vals = append(r.vals, val)
			r.valBitsets = append(r.valBitsets, make([]uint64, bitsetWords))
			if supportsPostings(id) {
				r.postings = append(r.postings, expPostingWriter{})
			}
		}
		r.valBitsets[code][p.rg/64] |= 1 << (p.rg % 64)
		if supportsPostings(id) {
			pw := &r.postings[code]
			pw.append(id.class, id.scope, p)
			// Early-drop ultra-dense dedicated/intrinsic values (e.g. status=ok, http 200)
			// so multi-GB blocks don't buffer millions of postings that will be skipped anyway.
			if !pw.skipped && opts.DensePostingMaxRatio > 0 && id.class != expClassGeneric &&
				pw.count >= 50_000 && scopeOwners[id.scope] >= 100_000 &&
				float64(pw.count) > float64(scopeOwners[id.scope])*(opts.DensePostingMaxRatio+0.10) {
				pw.drop()
			}
		}
	}

	addGenericAttrs := func(scope attributeIndexScope, rg, trIdx, resIdx, scIdx, spIdx uint32, attrs []Attribute) {
		for ai := range attrs {
			a := &attrs[ai]
			p := expPosting{rg: rg, trace: trIdx, res: resIdx, scope: scIdx, span: spIdx, attrIdx: int32(ai)}
			switch {
			case len(a.Value) > 0:
				id := expKeyID{class: expClassGeneric, scope: scope, key: a.Key, valueType: attributeIndexString}
				for _, s := range a.Value {
					addVal(id, attributeIndexValueIdentity{stringValue: s}, p)
				}
			case len(a.ValueInt) > 0:
				id := expKeyID{class: expClassGeneric, scope: scope, key: a.Key, valueType: attributeIndexInt}
				for _, iv := range a.ValueInt {
					addVal(id, attributeIndexValueIdentity{intValue: iv}, p)
				}
			case len(a.ValueDouble) > 0:
				id := expKeyID{class: expClassGeneric, scope: scope, key: a.Key, valueType: attributeIndexDouble}
				for _, dv := range a.ValueDouble {
					addVal(id, attributeIndexValueIdentity{doubleBits: math.Float64bits(dv)}, p)
				}
			case len(a.ValueBool) > 0:
				id := expKeyID{class: expClassGeneric, scope: scope, key: a.Key, valueType: attributeIndexBool}
				for _, bv := range a.ValueBool {
					addVal(id, attributeIndexValueIdentity{boolValue: bv}, p)
				}
			default:
				id := expKeyID{class: expClassGeneric, scope: scope, key: a.Key, valueType: attributeIndexPresence}
				addVal(id, attributeIndexValueIdentity{}, p)
			}
		}
	}

	addDedicated := func(scope attributeIndexScope, rg, trIdx, resIdx, scIdx, spIdx uint32, da *DedicatedAttributes) {
		mapping := dedicated[scope]
		p := expPosting{rg: rg, trace: trIdx, res: resIdx, scope: scIdx, span: spIdx, attrIdx: -1}
		for key, col := range mapping.items() {
			v := col.readValue(da)
			if v == nil {
				continue
			}
			for _, entry := range attributeIndexEntriesForColumnValue(scope, key, 0, v) {
				id := expKeyID{class: expClassDedicated, scope: scope, key: key, valueType: entry.valueType}
				val := attributeIndexValueIdentity{
					stringValue: entry.stringValue,
					intValue:    entry.intValue,
					doubleBits:  math.Float64bits(entry.doubleValue),
					boolValue:   entry.boolValue,
				}
				addVal(id, val, p)
			}
		}
	}

	tracesBuf := make([]Trace, 128)
	for rgIdx, rg := range rgs {
		reader := parquet.NewGenericRowGroupReader[Trace](rg, attributeIndexParquetSchema{schema: schema})
		var localTrace uint32
		for {
			n, readErr := reader.Read(tracesBuf)
			for i := range n {
				tr := &tracesBuf[i]
				for ri := range tr.ResourceSpans {
					rs := &tr.ResourceSpans[ri]
					scopeOwners[attributeIndexScopeResource]++
					addGenericAttrs(attributeIndexScopeResource, uint32(rgIdx), localTrace, uint32(ri), 0, 0, rs.Resource.Attrs)
					addVal(
						expKeyID{class: expClassDedicated, scope: attributeIndexScopeResource, key: LabelServiceName, valueType: attributeIndexString},
						attributeIndexValueIdentity{stringValue: rs.Resource.ServiceName},
						expPosting{rg: uint32(rgIdx), trace: localTrace, res: uint32(ri), attrIdx: -1},
					)
					addDedicated(attributeIndexScopeResource, uint32(rgIdx), localTrace, uint32(ri), 0, 0, &rs.Resource.DedicatedAttributes)

					for si := range rs.ScopeSpans {
						ss := &rs.ScopeSpans[si]
						scopeOwners[attributeIndexScopeInstrumentation]++
						addGenericAttrs(attributeIndexScopeInstrumentation, uint32(rgIdx), localTrace, uint32(ri), uint32(si), 0, ss.Scope.Attrs)
						for spi := range ss.Spans {
							sp := &ss.Spans[spi]
							scopeOwners[attributeIndexScopeSpan]++
							spPost := expPosting{rg: uint32(rgIdx), trace: localTrace, res: uint32(ri), scope: uint32(si), span: uint32(spi), attrIdx: -1}
							// Low/medium-cardinality intrinsics: name, status, kind.
							addVal(
								expKeyID{class: expClassIntrinsic, scope: attributeIndexScopeSpan, key: LabelName, valueType: attributeIndexString},
								attributeIndexValueIdentity{stringValue: sp.Name},
								spPost,
							)
							addVal(
								expKeyID{class: expClassIntrinsic, scope: attributeIndexScopeSpan, key: LabelStatusCode, valueType: attributeIndexInt},
								attributeIndexValueIdentity{intValue: int64(sp.StatusCode)},
								spPost,
							)
							addVal(
								expKeyID{class: expClassIntrinsic, scope: attributeIndexScopeSpan, key: LabelKind, valueType: attributeIndexInt},
								attributeIndexValueIdentity{intValue: int64(sp.Kind)},
								spPost,
							)
							addGenericAttrs(attributeIndexScopeSpan, uint32(rgIdx), localTrace, uint32(ri), uint32(si), uint32(spi), sp.Attrs)
							addDedicated(attributeIndexScopeSpan, uint32(rgIdx), localTrace, uint32(ri), uint32(si), uint32(spi), &sp.DedicatedAttributes)

							for ei := range sp.Events {
								ev := &sp.Events[ei]
								scopeOwners[attributeIndexScopeEvent]++
								addGenericAttrs(attributeIndexScopeEvent, uint32(rgIdx), localTrace, uint32(ri), uint32(si), uint32(spi), ev.Attrs)
								addDedicated(attributeIndexScopeEvent, uint32(rgIdx), localTrace, uint32(ri), uint32(si), uint32(spi), &ev.DedicatedAttributes)
							}
							for li := range sp.Links {
								scopeOwners[attributeIndexScopeLink]++
								addGenericAttrs(attributeIndexScopeLink, uint32(rgIdx), localTrace, uint32(ri), uint32(si), uint32(spi), sp.Links[li].Attrs)
							}
						}
					}
				}
				tracesBuf[i] = Trace{}
				localTrace++
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					break
				}
				_ = reader.Close()
				return stats, readErr
			}
			if n == 0 {
				_ = reader.Close()
				return stats, io.ErrNoProgress
			}
		}
		if err := reader.Close(); err != nil {
			return stats, err
		}
	}

	// Sort runs deterministically.
	sortedRuns := make([]*expRunAccum, 0, len(runs))
	for _, r := range runs {
		// Final high-cardinality check for smaller runs (>= 64 entries, >= 95% distinct).
		if !r.skipped && r.id.valueType != attributeIndexBool && r.id.valueType != attributeIndexPresence &&
			r.entries >= 64 && uint64(len(r.vals))*20 >= r.entries*19 {
			r.skipped = true
			r.valToCode = nil
			r.vals = nil
			r.valBitsets = nil
			r.postings = nil
		}
		sortedRuns = append(sortedRuns, r)
	}
	sort.Slice(sortedRuns, func(i, j int) bool {
		a, b := sortedRuns[i].id, sortedRuns[j].id
		if a.class != b.class {
			return a.class < b.class
		}
		if a.scope != b.scope {
			return a.scope < b.scope
		}
		if a.key != b.key {
			return a.key < b.key
		}
		return a.valueType < b.valueType
	})

	cw := &attributeIndexCountingWriter{writer: output}
	var hdr [16]byte
	copy(hdr[:8], "TEXPIDX1")
	hdr[8] = uint8(opts.Mode)
	if err := writeAttributeIndexBytes(cw, hdr[:]); err != nil {
		return stats, err
	}

	dir := expDirectory{
		Mode:        opts.Mode,
		RowGroups:   uint32(numRGs),
		BitsetWords: uint32(bitsetWords),
		Keys:        make([]expDirKey, 0, len(sortedRuns)),
	}

	var rawPostScratch []byte
	var snappyScratch []byte
	for _, r := range sortedRuns {
		dk := expDirKey{
			Class:       r.id.class,
			Scope:       r.id.scope,
			Key:         r.id.key,
			ValueType:   r.id.valueType,
			Skipped:     r.skipped,
			EntryCount:  r.entries,
			KeyRGBitset: r.keyBitset,
		}
		if r.skipped {
			stats.SkippedHighCardKeys++
			dir.Keys = append(dir.Keys, dk)
			continue
		}
		dk.DistinctCount = uint64(len(r.vals))

		type codePostMeta struct {
			offset  uint64
			length  uint64
			rawLen  uint64
			count   uint64
			skipped bool
		}
		var postMetas []codePostMeta
		hasPostings := supportsPostings(r.id)
		if opts.Mode == expModeInverted {
			postMetas = make([]codePostMeta, len(r.vals))
			totalScopeOwners := scopeOwners[r.id.scope]
			denseLimit := uint64(math.MaxUint64)
			if opts.DensePostingMaxRatio > 0 && totalScopeOwners > 0 && r.id.class != expClassGeneric {
				denseLimit = uint64(float64(totalScopeOwners) * opts.DensePostingMaxRatio)
			}
			for code := range r.vals {
				if !hasPostings {
					postMetas[code].skipped = true
					continue
				}
				pw := &r.postings[code]
				postMetas[code].count = pw.count
				if pw.skipped || pw.count > denseLimit {
					postMetas[code].skipped = true
					pw.buf = nil
					stats.SkippedDenseValues++
					continue
				}
				rawPostScratch = rawPostScratch[:0]
				rawPostScratch = binary.AppendUvarint(rawPostScratch, pw.count)
				rawPostScratch = append(rawPostScratch, pw.buf...)
				pw.buf = nil
				comp := snappy.Encode(snappyScratch[:cap(snappyScratch)], rawPostScratch)
				snappyScratch = comp[:0]
				postMetas[code].offset = cw.offset
				postMetas[code].length = uint64(len(comp))
				postMetas[code].rawLen = uint64(len(rawPostScratch))
				if err := writeAttributeIndexBytes(cw, comp); err != nil {
					return stats, err
				}
				stats.PostingBytes += uint64(len(comp))
				stats.IndexedPostings += pw.count
			}
		}

		// Encode dictionary section: values + per-value RG bitsets (+ per-code posting offsets in ExpB).
		var dictEnc attributeIndexEncoder
		dictEnc.uvarint(uint64(len(r.vals)))
		for code, val := range r.vals {
			switch r.id.valueType {
			case attributeIndexString:
				dictEnc.string(val.stringValue)
			case attributeIndexInt:
				dictEnc.varint(val.intValue)
			case attributeIndexDouble:
				dictEnc.uint64(val.doubleBits)
			case attributeIndexBool:
				if val.boolValue {
					dictEnc.uint8(1)
				} else {
					dictEnc.uint8(0)
				}
			case attributeIndexPresence:
			}
			for w := range bitsetWords {
				dictEnc.uint64(r.valBitsets[code][w])
			}
			if opts.Mode == expModeInverted {
				pm := postMetas[code]
				if pm.skipped {
					dictEnc.uint8(1)
					dictEnc.uvarint(pm.count)
				} else {
					dictEnc.uint8(0)
					dictEnc.uvarint(pm.offset)
					dictEnc.uvarint(pm.length)
					dictEnc.uvarint(pm.rawLen)
					dictEnc.uvarint(pm.count)
				}
			}
		}
		dictRaw := dictEnc.Bytes()
		dictComp := snappy.Encode(nil, dictRaw)
		dk.DictOffset = cw.offset
		dk.DictLength = uint64(len(dictComp))
		dk.DictRawLength = uint64(len(dictRaw))
		if err := writeAttributeIndexBytes(cw, dictComp); err != nil {
			return stats, err
		}
		stats.DictionaryBytes += uint64(len(dictComp))
		dir.Keys = append(dir.Keys, dk)
	}

	dirRaw := marshalExpDirectory(&dir)
	dirComp := snappy.Encode(nil, dirRaw)
	dirOffset := cw.offset
	if err := writeAttributeIndexBytes(cw, dirComp); err != nil {
		return stats, err
	}
	var trailer [32]byte
	binary.LittleEndian.PutUint64(trailer[0:8], dirOffset)
	binary.LittleEndian.PutUint64(trailer[8:16], uint64(len(dirComp)))
	binary.LittleEndian.PutUint64(trailer[16:24], uint64(len(dirRaw)))
	copy(trailer[24:32], "TEXPEND1")
	if err := writeAttributeIndexBytes(cw, trailer[:]); err != nil {
		return stats, err
	}

	stats.SizeBytes = cw.offset
	stats.DirectoryBytes = uint64(len(dirComp))
	stats.Keys = uint64(len(dir.Keys))
	return stats, nil
}

func decodeExpPostings(comp []byte, rawLen uint64, class expAttrClass, scope attributeIndexScope) ([]expPosting, error) {
	raw, err := decodeAttributeIndexSection(comp, rawLen)
	if err != nil {
		return nil, err
	}
	d := attributeIndexDecoder{data: raw}
	n, err := d.uvarint()
	if err != nil {
		return nil, err
	}
	out := make([]expPosting, int(n))
	var prevRG, prevTrace uint32
	for i := range out {
		deltaRG, err := d.uvarint()
		if err != nil {
			return nil, err
		}
		rg := prevRG + uint32(deltaRG)
		if deltaRG > 0 {
			prevRG = rg
			prevTrace = 0
		}
		deltaTrace, err := d.uvarint()
		if err != nil {
			return nil, err
		}
		tr := prevTrace + uint32(deltaTrace)
		prevTrace = tr
		res, err := d.uvarint()
		if err != nil {
			return nil, err
		}
		p := expPosting{rg: rg, trace: tr, res: uint32(res), attrIdx: -1}
		if scope == attributeIndexScopeSpan {
			sc, err := d.uvarint()
			if err != nil {
				return nil, err
			}
			sp, err := d.uvarint()
			if err != nil {
				return nil, err
			}
			p.scope = uint32(sc)
			p.span = uint32(sp)
		}
		if class == expClassGeneric {
			ai, err := d.uvarint()
			if err != nil {
				return nil, err
			}
			p.attrIdx = int32(ai)
		}
		out[i] = p
	}
	return out, nil
}

func marshalExpDirectory(dir *expDirectory) []byte {
	var e attributeIndexEncoder
	e.uint8(uint8(dir.Mode))
	e.uvarint(uint64(dir.RowGroups))
	e.uvarint(uint64(dir.BitsetWords))
	e.uvarint(uint64(len(dir.Keys)))
	for i := range dir.Keys {
		k := &dir.Keys[i]
		e.uint8(uint8(k.Class))
		e.uint8(uint8(k.Scope))
		e.string(k.Key)
		e.uint8(uint8(k.ValueType))
		if k.Skipped {
			e.uint8(1)
		} else {
			e.uint8(0)
		}
		e.uvarint(k.EntryCount)
		e.uvarint(k.DistinctCount)
		e.uvarint(k.DictOffset)
		e.uvarint(k.DictLength)
		e.uvarint(k.DictRawLength)
		for w := range int(dir.BitsetWords) {
			e.uint64(k.KeyRGBitset[w])
		}
	}
	return e.Bytes()
}

func unmarshalExpDirectory(data []byte) (expDirectory, error) {
	var dir expDirectory
	d := attributeIndexDecoder{data: data}
	mode, err := d.uint8()
	if err != nil {
		return dir, err
	}
	dir.Mode = expIndexMode(mode)
	rgs, err := d.uvarint()
	if err != nil {
		return dir, err
	}
	dir.RowGroups = uint32(rgs)
	bw, err := d.uvarint()
	if err != nil {
		return dir, err
	}
	dir.BitsetWords = uint32(bw)
	kc, err := d.uvarint()
	if err != nil {
		return dir, err
	}
	dir.Keys = make([]expDirKey, int(kc))
	for i := range dir.Keys {
		k := &dir.Keys[i]
		cls, err := d.uint8()
		if err != nil {
			return dir, err
		}
		k.Class = expAttrClass(cls)
		sc, err := d.uint8()
		if err != nil {
			return dir, err
		}
		k.Scope = attributeIndexScope(sc)
		if k.Key, err = d.string(); err != nil {
			return dir, err
		}
		vt, err := d.uint8()
		if err != nil {
			return dir, err
		}
		k.ValueType = attributeIndexValueType(vt)
		sk, err := d.uint8()
		if err != nil {
			return dir, err
		}
		k.Skipped = sk != 0
		if k.EntryCount, err = d.uvarint(); err != nil {
			return dir, err
		}
		if k.DistinctCount, err = d.uvarint(); err != nil {
			return dir, err
		}
		if k.DictOffset, err = d.uvarint(); err != nil {
			return dir, err
		}
		if k.DictLength, err = d.uvarint(); err != nil {
			return dir, err
		}
		if k.DictRawLength, err = d.uvarint(); err != nil {
			return dir, err
		}
		k.KeyRGBitset = make([]uint64, int(dir.BitsetWords))
		for w := range k.KeyRGBitset {
			if k.KeyRGBitset[w], err = d.uint64(); err != nil {
				return dir, err
			}
		}
	}
	return dir, nil
}

// expAttributeIndexReader reads ExpA / ExpB companion indexes with exact byte & read-count tracking.
type expAttributeIndexReader struct {
	reader     backend.Reader
	fileName   string
	blockID    uuid.UUID
	tenantID   string
	objectSize uint64
	dir        expDirectory
	keyMap     map[expKeyID]*expDirKey

	dictMu    sync.Mutex
	dictCache map[expKeyID]*expDecodedDict

	bytesRead  atomic.Uint64
	rangeReads atomic.Uint64
}

func openExpAttributeIndex(ctx context.Context, r backend.Reader, fileName string, meta *backend.BlockMeta, objectSize uint64) (*expAttributeIndexReader, error) {
	if objectSize < 48 {
		return nil, errors.New("exp attribute index object is too small")
	}
	if fileName == "" {
		fileName = AttributeIndexFileName
	}
	idx := &expAttributeIndexReader{
		reader:     r,
		fileName:   fileName,
		blockID:    uuid.UUID(meta.BlockID),
		tenantID:   meta.TenantID,
		objectSize: objectSize,
		dictCache:  make(map[expKeyID]*expDecodedDict),
	}
	tailLen := min(objectSize, uint64(64*1024))
	tailOff := objectSize - tailLen
	tail, err := idx.readRange(ctx, tailOff, tailLen)
	if err != nil {
		return nil, err
	}
	return idx.finishOpenFromTail(ctx, tail, tailOff)
}

func (r *expAttributeIndexReader) finishOpenFromTail(ctx context.Context, tail []byte, tailOff uint64) (*expAttributeIndexReader, error) {
	tr := tail[len(tail)-32:]
	if !bytes.Equal(tr[24:32], []byte("TEXPEND1")) {
		return nil, errors.New("invalid exp index trailer magic")
	}
	dirOff := binary.LittleEndian.Uint64(tr[0:8])
	dirLen := binary.LittleEndian.Uint64(tr[8:16])
	dirRawLen := binary.LittleEndian.Uint64(tr[16:24])
	var dirComp []byte
	var err error
	if dirOff >= tailOff {
		start := dirOff - tailOff
		dirComp = tail[start : start+dirLen]
	} else {
		dirComp, err = r.readRange(ctx, dirOff, dirLen)
		if err != nil {
			return nil, err
		}
	}
	dirRaw, err := decodeAttributeIndexSection(dirComp, dirRawLen)
	if err != nil {
		return nil, err
	}
	dir, err := unmarshalExpDirectory(dirRaw)
	if err != nil {
		return nil, err
	}
	r.dir = dir
	r.keyMap = make(map[expKeyID]*expDirKey, len(r.dir.Keys))
	for i := range r.dir.Keys {
		k := &r.dir.Keys[i]
		r.keyMap[expKeyID{class: k.Class, scope: k.Scope, key: k.Key, valueType: k.ValueType}] = k
	}
	return r, nil
}

func (r *expAttributeIndexReader) readRange(ctx context.Context, offset, length uint64) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	buf := make([]byte, int(length))
	if err := r.reader.ReadRange(ctx, r.fileName, r.blockID, r.tenantID, offset, buf, nil); err != nil {
		return nil, err
	}
	r.bytesRead.Add(length)
	r.rangeReads.Add(1)
	return buf, nil
}

func (r *expAttributeIndexReader) resetQueryCache() {
	r.dictMu.Lock()
	r.dictCache = make(map[expKeyID]*expDecodedDict)
	r.dictMu.Unlock()
}

func (r *expAttributeIndexReader) loadDict(ctx context.Context, id expKeyID) (*expDecodedDict, *expDirKey, error) {
	dk := r.keyMap[id]
	if dk == nil || dk.Skipped {
		return nil, dk, nil
	}
	r.dictMu.Lock()
	if cached, ok := r.dictCache[id]; ok {
		r.dictMu.Unlock()
		return cached, dk, nil
	}
	r.dictMu.Unlock()

	comp, err := r.readRange(ctx, dk.DictOffset, dk.DictLength)
	if err != nil {
		return nil, dk, err
	}
	raw, err := decodeAttributeIndexSection(comp, dk.DictRawLength)
	if err != nil {
		return nil, dk, err
	}
	dec := attributeIndexDecoder{data: raw}
	n, err := dec.uvarint()
	if err != nil {
		return nil, dk, err
	}
	entries := make([]expDictEntry, int(n))
	bw := int(r.dir.BitsetWords)
	for i := range entries {
		e := &entries[i]
		switch dk.ValueType {
		case attributeIndexString:
			s, err := dec.string()
			if err != nil {
				return nil, dk, err
			}
			e.strVal = s
			e.val = parquet.ByteArrayValue([]byte(s))
		case attributeIndexInt:
			iv, err := dec.varint()
			if err != nil {
				return nil, dk, err
			}
			e.intVal = iv
			e.val = parquet.Int64Value(iv)
		case attributeIndexDouble:
			bits, err := dec.uint64()
			if err != nil {
				return nil, dk, err
			}
			e.dblVal = math.Float64frombits(bits)
			e.val = parquet.DoubleValue(e.dblVal)
		case attributeIndexBool:
			b, err := dec.uint8()
			if err != nil {
				return nil, dk, err
			}
			e.boolVal = b != 0
			e.val = parquet.BooleanValue(e.boolVal)
		case attributeIndexPresence:
		}
		e.rgBitset = make([]uint64, bw)
		for w := range bw {
			if e.rgBitset[w], err = dec.uint64(); err != nil {
				return nil, dk, err
			}
		}
		if r.dir.Mode == expModeInverted {
			sk, err := dec.uint8()
			if err != nil {
				return nil, dk, err
			}
			if sk != 0 {
				e.postingSkipped = true
				if e.postingCount, err = dec.uvarint(); err != nil {
					return nil, dk, err
				}
			} else {
				if e.postingOffset, err = dec.uvarint(); err != nil {
					return nil, dk, err
				}
				if e.postingLength, err = dec.uvarint(); err != nil {
					return nil, dk, err
				}
				if e.postingRawLen, err = dec.uvarint(); err != nil {
					return nil, dk, err
				}
				if e.postingCount, err = dec.uvarint(); err != nil {
					return nil, dk, err
				}
			}
		}
	}
	dd := &expDecodedDict{valueType: dk.ValueType, entries: entries}
	r.dictMu.Lock()
	r.dictCache[id] = dd
	r.dictMu.Unlock()
	return dd, dk, nil
}

func (r *expAttributeIndexReader) jobRGMask(opts common.SearchOptions) ([]uint64, bool) {
	firstRG := 0
	endRG := int(r.dir.RowGroups)
	if opts.TotalPages > 0 {
		if opts.StartPage >= endRG {
			return nil, false
		}
		firstRG = opts.StartPage
		if opts.StartPage+opts.TotalPages < endRG {
			endRG = opts.StartPage + opts.TotalPages
		}
	}
	jobMask := make([]uint64, int(r.dir.BitsetWords))
	for rg := firstRG; rg < endRG; rg++ {
		jobMask[rg/64] |= 1 << (rg % 64)
	}
	return jobMask, true
}

// searchTags answers SearchTags (including sharded jobs) directly from the cached directory.
func (r *expAttributeIndexReader) searchTags(scope traceql.AttributeScope, cb common.TagsCallback, opts common.SearchOptions) error {
	jobMask, ok := r.jobRGMask(opts)
	if !ok {
		return nil
	}
	type seenKey struct {
		scope traceql.AttributeScope
		key   string
	}
	seen := make(map[seenKey]struct{})
	for i := range r.dir.Keys {
		k := &r.dir.Keys[i]
		if k.Class == expClassIntrinsic {
			continue
		}
		if k.Class == expClassDedicated && !attributeIndexTagNameColumnAllowed(k.Scope) {
			continue
		}
		traceScope, ok := attributeIndexTraceQLScope(k.Scope)
		if !ok || !attributeIndexScopeRequested(scope, traceScope) {
			continue
		}
		if !bitsetIntersects(k.KeyRGBitset, jobMask) {
			continue
		}
		sk := seenKey{scope: traceScope, key: k.Key}
		if _, dup := seen[sk]; dup {
			continue
		}
		seen[sk] = struct{}{}
		cb(k.Key, traceScope)
	}
	return nil
}

// searchTagValues answers SearchTagValuesV2 (including sharded jobs!) directly from
// the dictionary + per-value RG bitsets without reading or storing any valuesData.
func (r *expAttributeIndexReader) searchTagValues(ctx context.Context, tag traceql.Attribute, cb common.TagValuesCallbackV2, opts common.SearchOptions) error {
	jobMask, ok := r.jobRGMask(opts)
	if !ok {
		return nil
	}

	genericScopes, columnScopes := attributeIndexTagValueScopes(tag.Scope)
	var matchedKeys []*expDirKey
	for i := range r.dir.Keys {
		k := &r.dir.Keys[i]
		if k.Key != tag.Name || k.Class == expClassIntrinsic || k.ValueType == attributeIndexPresence {
			continue
		}
		if k.Class == expClassDedicated && !columnScopes[k.Scope] {
			continue
		}
		if k.Class == expClassGeneric && !genericScopes[k.Scope] {
			continue
		}
		if !bitsetIntersects(k.KeyRGBitset, jobMask) {
			continue
		}
		if k.Skipped {
			return errExpIndexRunSkipped
		}
		matchedKeys = append(matchedKeys, k)
	}

	for _, k := range matchedKeys {
		dd, _, err := r.loadDict(ctx, expKeyID{class: k.Class, scope: k.Scope, key: k.Key, valueType: k.ValueType})
		if err != nil {
			return err
		}
		if dd == nil {
			continue
		}
		for i := range dd.entries {
			e := &dd.entries[i]
			if !bitsetIntersects(e.rgBitset, jobMask) {
				continue
			}
			var st traceql.Static
			switch k.ValueType {
			case attributeIndexString:
				st = traceql.NewStaticString(e.strVal)
			case attributeIndexInt:
				st = traceql.NewStaticInt(int(e.intVal))
			case attributeIndexDouble:
				st = traceql.NewStaticFloat(e.dblVal)
			case attributeIndexBool:
				st = traceql.NewStaticBool(e.boolVal)
			}
			if cb(st) {
				return nil
			}
		}
	}
	return nil
}

func bitsetIntersects(a, b []uint64) bool {
	for i := range min(len(a), len(b)) {
		if a[i]&b[i] != 0 {
			return true
		}
	}
	return false
}

func bitsetOrInto(dst, src []uint64) {
	for i := range min(len(dst), len(src)) {
		dst[i] |= src[i]
	}
}

func bitsetAndInto(dst, src []uint64) {
	for i := range min(len(dst), len(src)) {
		dst[i] &= src[i]
	}
}

func bitsetAny(a []uint64) bool {
	for _, w := range a {
		if w != 0 {
			return true
		}
	}
	return false
}

func (r *expAttributeIndexReader) hasGenericKey(scope attributeIndexScope, key string) bool {
	for i := range r.dir.Keys {
		k := &r.dir.Keys[i]
		if k.Class == expClassGeneric && k.Scope == scope && k.Key == key {
			return true
		}
	}
	return false
}

func (r *expAttributeIndexReader) hasAnyKey(scope attributeIndexScope, key string) bool {
	for i := range r.dir.Keys {
		k := &r.dir.Keys[i]
		if k.Class != expClassIntrinsic && k.Scope == scope && k.Key == key {
			return true
		}
	}
	return false
}

// newExpPlanner builds an attributeIndexPlanner backed by ExpA (row-group bitset pruning)
// or ExpB (row-group bitset pruning + value-major inverted posting iterators).
// startRG is the block row-group index of rowGroups[0] (0 for unsharded jobs, opts.StartPage for sharded jobs).
func (r *expAttributeIndexReader) newExpPlanner(ctx context.Context, pf *parquet.File, dc backend.DedicatedColumns, startRG int) *attributeIndexPlanner {
	type colInfo struct {
		id       expKeyID
		defLevel int
	}
	colMap := map[string]colInfo{
		ColumnPathSpanName: {
			id:       expKeyID{class: expClassIntrinsic, scope: attributeIndexScopeSpan, key: LabelName, valueType: attributeIndexString},
			defLevel: DefinitionLevelResourceSpansILSSpan,
		},
		columnPathSpanStatusCode: {
			id:       expKeyID{class: expClassIntrinsic, scope: attributeIndexScopeSpan, key: LabelStatusCode, valueType: attributeIndexInt},
			defLevel: DefinitionLevelResourceSpansILSSpan,
		},
		columnPathSpanKind: {
			id:       expKeyID{class: expClassIntrinsic, scope: attributeIndexScopeSpan, key: LabelKind, valueType: attributeIndexInt},
			defLevel: DefinitionLevelResourceSpansILSSpan,
		},
		ColumnPathResourceServiceName: {
			id:       expKeyID{class: expClassDedicated, scope: attributeIndexScopeResource, key: LabelServiceName, valueType: attributeIndexString},
			defLevel: DefinitionLevelResourceSpans,
		},
	}
	addDedicatedCols := func(scope attributeIndexScope, dcScope backend.DedicatedColumnScope, defLevel int) {
		mapping := dedicatedColumnsToColumnMapping(dc, dcScope)
		for key, col := range mapping.items() {
			vt := attributeIndexString
			if col.Type == backend.DedicatedColumnTypeInt {
				vt = attributeIndexInt
			}
			colMap[col.ColumnPath] = colInfo{
				id:       expKeyID{class: expClassDedicated, scope: scope, key: key, valueType: vt},
				defLevel: defLevel,
			}
		}
	}
	addDedicatedCols(attributeIndexScopeResource, backend.DedicatedColumnScopeResource, DefinitionLevelResourceSpans)
	addDedicatedCols(attributeIndexScopeSpan, backend.DedicatedColumnScopeSpan, DefinitionLevelResourceSpansILSSpan)

	// Track active block RG indices -> jobTraceBase mapping after pruneRowGroups runs.
	var (
		activeRGs      []int // block RG indices
		activeRGToBase map[uint32]int32
	)
	setActiveRGs := func(selectedBlockRGs []int, selectedRGs []parquet.RowGroup) {
		activeRGs = selectedBlockRGs
		activeRGToBase = make(map[uint32]int32, len(selectedBlockRGs))
		var base int32
		for i, blockRG := range selectedBlockRGs {
			activeRGToBase[uint32(blockRG)] = base
			base += int32(selectedRGs[i].NumRows())
		}
	}

	// Evaluate one TraceQL condition against dictionaries + RG bitsets.
	// Returns (mask, canPrune, err). When canPrune is false, condition cannot restrict RGs.
	evalCondRGMask := func(cond traceql.Condition) ([]uint64, bool, error) {
		if cond.Op == traceql.OpNone || cond.Op == traceql.OpNotExists {
			return nil, false, nil
		}
		bw := int(r.dir.BitsetWords)
		mask := make([]uint64, bw)

		// Intrinsic conditions
		if cond.Attribute.Intrinsic != traceql.IntrinsicNone {
			var id expKeyID
			var pred parquetquery.Predicate
			var err error
			switch cond.Attribute.Intrinsic {
			case traceql.IntrinsicName:
				id = expKeyID{class: expClassIntrinsic, scope: attributeIndexScopeSpan, key: LabelName, valueType: attributeIndexString}
				pred, err = createStringPredicate(cond.Op, cond.Operands)
			case traceql.IntrinsicStatus:
				id = expKeyID{class: expClassIntrinsic, scope: attributeIndexScopeSpan, key: LabelStatusCode, valueType: attributeIndexInt}
				pred, err = createIntPredicate(cond.Op, cond.Operands)
			case traceql.IntrinsicKind:
				id = expKeyID{class: expClassIntrinsic, scope: attributeIndexScopeSpan, key: LabelKind, valueType: attributeIndexInt}
				pred, err = createIntPredicate(cond.Op, cond.Operands)
			default:
				return nil, false, nil
			}
			if err != nil || pred == nil || pred.KeepValue(parquet.NullValue()) {
				return nil, false, nil
			}
			dd, dk, err := r.loadDict(ctx, id)
			if err != nil {
				return nil, false, err
			}
			if dk == nil {
				return mask, true, nil
			}
			if dk.Skipped {
				return dk.KeyRGBitset, true, nil
			}
			for i := range dd.entries {
				if pred.KeepValue(dd.entries[i].val) {
					bitsetOrInto(mask, dd.entries[i].rgBitset)
				}
			}
			return mask, true, nil
		}

		// Attribute conditions (generic + dedicated, scoped or unscoped).
		var scopes []attributeIndexScope
		switch cond.Attribute.Scope {
		case traceql.AttributeScopeSpan:
			scopes = []attributeIndexScope{attributeIndexScopeSpan}
		case traceql.AttributeScopeResource:
			scopes = []attributeIndexScope{attributeIndexScopeResource}
		case traceql.AttributeScopeInstrumentation:
			scopes = []attributeIndexScope{attributeIndexScopeInstrumentation}
		case traceql.AttributeScopeEvent:
			scopes = []attributeIndexScope{attributeIndexScopeEvent}
		case traceql.AttributeScopeLink:
			scopes = []attributeIndexScope{attributeIndexScopeLink}
		case traceql.AttributeScopeNone:
			scopes = []attributeIndexScope{attributeIndexScopeSpan, attributeIndexScopeResource}
		default:
			return nil, false, nil
		}

		if cond.Op == traceql.OpExists {
			for i := range r.dir.Keys {
				k := &r.dir.Keys[i]
				if k.Class == expClassIntrinsic || k.Key != cond.Attribute.Name {
					continue
				}
				for _, sc := range scopes {
					if k.Scope == sc {
						bitsetOrInto(mask, k.KeyRGBitset)
					}
				}
			}
			return mask, true, nil
		}

		if len(cond.Operands) == 0 {
			return nil, false, nil
		}
		var vt attributeIndexValueType
		var pred parquetquery.Predicate
		var err error
		switch cond.Operands[0].Type {
		case traceql.TypeString, traceql.TypeStringArray:
			vt = attributeIndexString
			pred, err = createStringPredicate(cond.Op, cond.Operands)
		case traceql.TypeInt, traceql.TypeIntArray:
			vt = attributeIndexInt
			pred, err = createIntPredicate(cond.Op, cond.Operands)
		case traceql.TypeFloat, traceql.TypeFloatArray:
			vt = attributeIndexDouble
			pred, err = createFloatPredicate(cond.Op, cond.Operands)
		case traceql.TypeBoolean, traceql.TypeBooleanArray:
			vt = attributeIndexBool
			pred, err = createBoolPredicate(cond.Op, cond.Operands)
		default:
			return nil, false, nil
		}
		if err != nil || pred == nil || pred.KeepValue(parquet.NullValue()) {
			return nil, false, nil
		}

		for _, sc := range scopes {
			for _, cls := range []expAttrClass{expClassDedicated, expClassGeneric} {
				id := expKeyID{class: cls, scope: sc, key: cond.Attribute.Name, valueType: vt}
				dd, dk, err := r.loadDict(ctx, id)
				if err != nil {
					return nil, false, err
				}
				if dk == nil {
					continue
				}
				if dk.Skipped {
					bitsetOrInto(mask, dk.KeyRGBitset)
					continue
				}
				for i := range dd.entries {
					if pred.KeepValue(dd.entries[i].val) {
						bitsetOrInto(mask, dd.entries[i].rgBitset)
					}
				}
			}
		}
		return mask, true, nil
	}

	parquetColBytesOnRGs := func(colPaths []string) uint64 {
		md := pf.Metadata()
		if md == nil {
			return math.MaxUint64
		}
		var idxs []int
		for _, cp := range colPaths {
			if idx, _, ok := parquetColumnIndex(pf, cp); ok {
				idxs = append(idxs, idx)
			}
		}
		var total uint64
		for _, rgIdx := range activeRGs {
			if rgIdx >= len(md.RowGroups) {
				continue
			}
			cols := md.RowGroups[rgIdx].Columns
			for _, ci := range idxs {
				if ci < len(cols) && cols[ci].MetaData.TotalCompressedSize > 0 {
					total += uint64(cols[ci].MetaData.TotalCompressedSize)
				}
			}
		}
		return total
	}

	// Build an inverted posting iterator for one (id, pred) if strictly cheaper than Parquet on activeRGs.
	tryInvertedIter := func(id expKeyID, pred parquetquery.Predicate, defLevel int, parquetPaths []string, selectKey, selectVal string, emitKey bool, groupPred parquetquery.GroupPredicate, collector parquetquery.Collector) (parquetquery.Iterator, bool, error) {
		if r.dir.Mode != expModeInverted || pred == nil || pred.KeepValue(parquet.NullValue()) {
			return nil, false, nil
		}
		if id.scope != attributeIndexScopeResource && id.scope != attributeIndexScopeSpan {
			return nil, false, nil
		}
		if _, isSkipNils := pred.(*parquetquery.SkipNilsPredicate); isSkipNils {
			return nil, false, nil
		}
		dd, dk, err := r.loadDict(ctx, id)
		if err != nil {
			return nil, false, err
		}
		if dk == nil {
			return &attributeIndexEmptyIterator{}, true, nil
		}
		if dk.Skipped {
			return nil, false, nil
		}

		activeMask := make([]uint64, int(r.dir.BitsetWords))
		for _, rgIdx := range activeRGs {
			activeMask[rgIdx/64] |= 1 << (rgIdx % 64)
		}

		type matchedCode struct {
			entry *expDictEntry
		}
		var matched []matchedCode
		var postingBytes uint64
		for i := range dd.entries {
			e := &dd.entries[i]
			if !bitsetIntersects(e.rgBitset, activeMask) {
				continue
			}
			if !pred.KeepValue(e.val) {
				continue
			}
			if e.postingSkipped {
				return nil, false, nil
			}
			matched = append(matched, matchedCode{entry: e})
			postingBytes += e.postingLength
		}
		if len(matched) == 0 {
			return &attributeIndexEmptyIterator{}, true, nil
		}

		pqBytes := parquetColBytesOnRGs(parquetPaths)
		if postingBytes >= pqBytes {
			return nil, false, nil
		}

		// Read matching posting slices (coalesce contiguous or near-contiguous slices).
		slices := make([][]expPosting, len(matched))
		vals := make([]parquet.Value, len(matched))
		const maxCoalesceGap = 4 * 1024
		for start := 0; start < len(matched); {
			end := start + 1
			rangeStart := matched[start].entry.postingOffset
			rangeEnd := rangeStart + matched[start].entry.postingLength
			for end < len(matched) {
				nextOff := matched[end].entry.postingOffset
				if nextOff >= rangeEnd && nextOff-rangeEnd <= maxCoalesceGap {
					rangeEnd = nextOff + matched[end].entry.postingLength
					end++
				} else {
					break
				}
			}
			buf, err := r.readRange(ctx, rangeStart, rangeEnd-rangeStart)
			if err != nil {
				return nil, false, err
			}
			for j := start; j < end; j++ {
				e := matched[j].entry
				rel := e.postingOffset - rangeStart
				ps, err := decodeExpPostings(buf[rel:rel+e.postingLength], e.postingRawLen, id.class, id.scope)
				if err != nil {
					return nil, false, err
				}
				slices[j] = ps
				vals[j] = e.val
			}
			start = end
		}

		hits := mergeExpPostings(slices, vals, activeRGToBase, defLevel)
		if len(hits) == 0 {
			return &attributeIndexEmptyIterator{}, true, nil
		}
		var keyVal parquet.Value
		if emitKey {
			keyVal = parquet.ByteArrayValue([]byte(id.key))
		}
		return &expInvertedIterator{
			hits:      hits,
			defLevel:  defLevel,
			emitKey:   emitKey,
			keyVal:    keyVal,
			selectKey: selectKey,
			selectVal: selectVal,
			groupPred: groupPred,
			collector: collector,
		}, true, nil
	}

	p := &attributeIndexPlanner{
		ctx:           ctx,
		pf:            pf,
		expReader:     r,
		expHasGeneric: r.hasGenericKey,
		expHasAny:     r.hasAnyKey,
	}

	p.pruneRowGroups = func(req traceql.FetchSpansRequest, rgs []parquet.RowGroup, _ backend.DedicatedColumns) ([]parquet.RowGroup, error) {
		bw := int(r.dir.BitsetWords)
		allBlockRGs := make([]int, len(rgs))
		for i := range rgs {
			allBlockRGs[i] = startRG + i
		}
		setActiveRGs(allBlockRGs, rgs)

		if len(req.Conditions) == 0 || len(rgs) == 0 {
			return rgs, nil
		}

		allowed := make([]uint64, bw)
		for _, blockRG := range allBlockRGs {
			if blockRG >= 0 && blockRG < int(r.dir.RowGroups) {
				allowed[blockRG/64] |= 1 << (blockRG % 64)
			}
		}

		if req.AllConditions || len(req.Conditions) == 1 {
			prunedAny := false
			for _, cond := range req.Conditions {
				m, ok, err := evalCondRGMask(cond)
				if err != nil {
					return nil, err
				}
				if ok {
					bitsetAndInto(allowed, m)
					prunedAny = true
				}
			}
			if !prunedAny {
				return rgs, nil
			}
		} else {
			// OR semantics: only prune if EVERY condition can be bounded by the index.
			union := make([]uint64, bw)
			for _, cond := range req.Conditions {
				m, ok, err := evalCondRGMask(cond)
				if err != nil {
					return nil, err
				}
				if !ok {
					return rgs, nil
				}
				bitsetOrInto(union, m)
			}
			bitsetAndInto(allowed, union)
		}

		if !bitsetAny(allowed) {
			setActiveRGs(nil, nil)
			return nil, nil
		}
		var selectedBlockRGs []int
		var selectedRGs []parquet.RowGroup
		for i, rg := range rgs {
			blockRG := startRG + i
			if blockRG >= 0 && blockRG < int(r.dir.RowGroups) && allowed[blockRG/64]&(1<<(blockRG%64)) != 0 {
				selectedBlockRGs = append(selectedBlockRGs, blockRG)
				selectedRGs = append(selectedRGs, rg)
			}
		}
		setActiveRGs(selectedBlockRGs, selectedRGs)
		return selectedRGs, nil
	}

	if r.dir.Mode == expModeInverted {
		p.wrapMakeIter = func(base makeIterFn, _ []parquet.RowGroup) makeIterFn {
			return func(name string, pred parquetquery.Predicate, selectAs string, opts ...parquetquery.SyncIteratorOpt) parquetquery.Iterator {
				if info, ok := colMap[name]; ok && pred != nil && len(opts) == 0 {
					iter, used, err := tryInvertedIter(info.id, pred, info.defLevel, []string{name}, "", selectAs, false, nil, nil)
					if err == nil && used {
						return iter
					}
				}
				return base(name, pred, selectAs, opts...)
			}
		}

		p.planExpGeneric = func(spec attributeIndexIteratorSpec, keyPath string, valPaths []string) (parquetquery.Iterator, bool, error) {
			if !spec.innerJoin || len(spec.keys) != 1 {
				return nil, false, nil
			}
			var activeVT attributeIndexValueType
			predCount := 0
			for vt := range attributeIndexValueTypeCount {
				if spec.hasPred[vt] {
					activeVT = attributeIndexValueType(vt)
					predCount++
				}
			}
			if predCount != 1 {
				return nil, false, nil
			}
			id := expKeyID{
				class:     expClassGeneric,
				scope:     spec.scope,
				key:       spec.keys[0],
				valueType: activeVT,
			}
			pqPaths := append([]string{keyPath}, valPaths...)
			return tryInvertedIter(id, spec.preds[activeVT], spec.definitionLevel, pqPaths, spec.selectKey, spec.selectVal[activeVT], true, spec.groupPred, spec.collector)
		}
	}

	return p
}

type expPostingHit struct {
	rn  parquetquery.RowNumber
	val parquet.Value
}

func postingToRowNumber(p expPosting, rgToBase map[uint32]int32, defLevel int) (parquetquery.RowNumber, bool) {
	base, ok := rgToBase[p.rg]
	if !ok {
		return parquetquery.EmptyRowNumber(), false
	}
	rn := parquetquery.EmptyRowNumber()
	rn[0] = base + int32(p.trace)
	rn[1] = int32(p.res)
	switch defLevel {
	case DefinitionLevelResourceSpans:
		// [trace, res]
	case DefinitionLevelResourceAttrs:
		rn[2] = p.attrIdx
	case DefinitionLevelResourceSpansILSSpan:
		rn[2] = int32(p.scope)
		rn[3] = int32(p.span)
	case DefinitionLevelResourceSpansILSSpanAttrs:
		rn[2] = int32(p.scope)
		rn[3] = int32(p.span)
		rn[4] = p.attrIdx
	}
	return rn, true
}

type expMergeItem struct {
	sliceIdx int
	pos      int
	rn       parquetquery.RowNumber
	val      parquet.Value
}

type expMergeHeap struct {
	items    []expMergeItem
	defLevel int
}

func (h *expMergeHeap) Len() int { return len(h.items) }
func (h *expMergeHeap) Less(i, j int) bool {
	return parquetquery.CompareRowNumbers(h.defLevel, h.items[i].rn, h.items[j].rn) < 0
}
func (h *expMergeHeap) Swap(i, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *expMergeHeap) Push(x any)    { h.items = append(h.items, x.(expMergeItem)) }
func (h *expMergeHeap) Pop() any {
	n := len(h.items)
	item := h.items[n-1]
	h.items = h.items[:n-1]
	return item
}

func mergeExpPostings(slices [][]expPosting, vals []parquet.Value, rgToBase map[uint32]int32, defLevel int) []expPostingHit {
	if len(slices) == 1 {
		ps := slices[0]
		out := make([]expPostingHit, 0, len(ps))
		for _, p := range ps {
			if rn, ok := postingToRowNumber(p, rgToBase, defLevel); ok {
				out = append(out, expPostingHit{rn: rn, val: vals[0]})
			}
		}
		return out
	}

	h := &expMergeHeap{defLevel: defLevel}
	nextInSlice := func(si, start int) (int, parquetquery.RowNumber, bool) {
		ps := slices[si]
		for pos := start; pos < len(ps); pos++ {
			if rn, ok := postingToRowNumber(ps[pos], rgToBase, defLevel); ok {
				return pos, rn, true
			}
		}
		return -1, parquetquery.EmptyRowNumber(), false
	}
	totalEst := 0
	for si := range slices {
		totalEst += len(slices[si])
		if pos, rn, ok := nextInSlice(si, 0); ok {
			heap.Push(h, expMergeItem{sliceIdx: si, pos: pos, rn: rn, val: vals[si]})
		}
	}
	out := make([]expPostingHit, 0, totalEst)
	for h.Len() > 0 {
		it := heap.Pop(h).(expMergeItem)
		out = append(out, expPostingHit{rn: it.rn, val: it.val})
		if pos, rn, ok := nextInSlice(it.sliceIdx, it.pos+1); ok {
			heap.Push(h, expMergeItem{sliceIdx: it.sliceIdx, pos: pos, rn: rn, val: vals[it.sliceIdx]})
		}
	}
	return out
}

type expInvertedIterator struct {
	hits      []expPostingHit
	pos       int
	defLevel  int
	emitKey   bool
	keyVal    parquet.Value
	selectKey string
	selectVal string
	groupPred parquetquery.GroupPredicate
	collector parquetquery.Collector
	res       parquetquery.IteratorResult
}

var _ parquetquery.Iterator = (*expInvertedIterator)(nil)

func (it *expInvertedIterator) String() string {
	return fmt.Sprintf("expInvertedIterator(%s)", strings.TrimSpace(it.selectVal))
}

func (it *expInvertedIterator) Close() {}

func (it *expInvertedIterator) Next() (*parquetquery.IteratorResult, error) {
	for it.pos < len(it.hits) {
		h := it.hits[it.pos]
		it.pos++
		it.res.RowNumber = h.rn
		it.res.Entries = it.res.Entries[:0]
		it.res.OtherEntries = it.res.OtherEntries[:0]
		if it.emitKey && it.selectKey != "" {
			it.res.AppendValue(it.selectKey, it.keyVal)
		}
		if it.selectVal != "" {
			it.res.AppendValue(it.selectVal, h.val)
		}
		// Group consecutive identical RowNumbers (e.g., array attribute with >1 matching element).
		for it.pos < len(it.hits) && parquetquery.CompareRowNumbers(it.defLevel, it.hits[it.pos].rn, h.rn) == 0 {
			if it.selectVal != "" {
				it.res.AppendValue(it.selectVal, it.hits[it.pos].val)
			}
			it.pos++
		}
		if it.collector != nil {
			it.collector.Reset(h.rn)
			it.collector.Collect(&it.res, nil)
			return it.collector.Result(), nil
		}
		if it.groupPred != nil && !it.groupPred.KeepGroup(&it.res) {
			continue
		}
		return &it.res, nil
	}
	return nil, nil
}

func (it *expInvertedIterator) SeekTo(to parquetquery.RowNumber, definitionLevel int) (*parquetquery.IteratorResult, error) {
	if it.pos >= len(it.hits) {
		return nil, nil
	}
	rem := it.hits[it.pos:]
	offset := sort.Search(len(rem), func(i int) bool {
		return parquetquery.CompareRowNumbers(definitionLevel, rem[i].rn, to) >= 0
	})
	it.pos += offset
	return it.Next()
}
