package parquetquery

import (
	"bytes"

	pq "github.com/parquet-go/parquet-go"
)

// Dictionary pushdown: on a dictionary-encoded chunk the filter is evaluated once per
// dictionary entry, and rows match by their integer index. A row that doesn't match
// is never turned into a value.
//
// This is how it's wired into SyncIterator, for each chunk:
//
//	keepColumnChunk
//	  reset()              forget the previous chunk's matches
//	  matchDictionary()    if the chunk is dictionary-encoded and has a filter: evaluate
//	                       the filter on each entry, and skip the chunk if nothing
//	                       matches; matches is kept only for a chunk read from a file
//	for each page:
//	  setPage(pg)          active when matches is set and pg is dictionary-encoded,
//	                       otherwise next reads the page value by value
//	  nextMatchedValue()   return the next matching row, until the page is exhausted
//	  setPage(nil)
//	on a long seek:
//	  setPage(slice)       seekWithinPage reslices the page and restarts the reader on it

type dictScanMode uint8

const (
	dictScanGeneral dictScanMode = iota // arbitrary match set: probe matches[idx]
	dictScanNone                        // no dictionary entry matches (only nulls can match)
	dictScanAll                         // every dictionary entry matches
	dictScanEq1                         // exactly 1 dictionary entry matches
	dictScanEq2                         // exactly 2 dictionary entries match
	dictScanEq4                         // 3 or 4 dictionary entries match
	dictScanNotEq1                      // all but 1 dictionary entry match (e.g. != "foo")
)

// Example of how dictPageReader works: it serves dictionary-encoded pages from their
// levels and dictionary indexes, without decoding values. Take an optional string
// column (max definition level 1) whose chunk has the dictionary [api, shop], filtered
// by = "shop":
//
//	matches = [false, true] // one answer per dictionary entry
//
//	row        0     1     2     3
//	value      shop  null  api   shop
//	def level  1     0     1     1
//	indexes    1           0     1     // = [1, 0, 1]: nulls have no index
//
// A page has a level for every slot, present or null, but an index only for each
// present value. So the reader walks the slots and takes the next index only when the
// slot's definition level is maxDef.
type dictPageReader struct {
	// For the current chunk, set by matchDictionary and cleared by reset.
	matches   []bool       // the filter's answer for each dictionary entry; nil when the chunk isn't pushed down
	matchNull bool         // the filter's answer for a null
	maxDef    byte         // the column's max definition level: a slot at this level holds a value
	buf       []bool       // storage for matches, reused across chunks
	scanMode  dictScanMode // specialized index scanner selected from matches
	matchIDs  [4]int32     // target dictionary IDs for Eq1/Eq2/Eq4, or excluded ID in [0] for NotEq1

	// For the current page, set by setPage.
	active    bool
	noNulls   bool // true when every slot in the page is present (slot == index)
	dict      pq.Dictionary
	column    int
	indexes   []int32 // dictionary index of each present value
	defLevels []byte  // nil for required columns
	repLevels []byte  // nil for non-repeated columns
	slot      int     // next slot, present or null
	index     int     // next entry of indexes
	value     pq.Value
}

// matchDictionary evaluates filter against every entry of dict and reports whether
// any entry is kept. The chunk is pushed down only when its definition levels can be
// read from the file's own column.
func (r *dictPageReader) matchDictionary(dict pq.Dictionary, cc pq.ColumnChunk, filter Predicate, matchNull bool) (anyMatch bool) {
	n := dict.Len()
	if cap(r.buf) < n {
		r.buf = make([]bool, n)
	}
	matches := r.buf[:n]

	var (
		matchCount int
		missCount  int
		matchIDs   [4]int32
		missID     int32
	)
	for i := range n {
		m := filter.KeepValue(dict.Index(int32(i)))
		matches[i] = m
		if m {
			if matchCount < len(matchIDs) {
				matchIDs[matchCount] = int32(i)
			}
			matchCount++
		} else {
			missID = int32(i)
			missCount++
		}
	}
	anyMatch = matchCount > 0

	if maxDef, ok := fileMaxDefinitionLevel(cc); ok {
		r.matches, r.matchNull, r.maxDef = matches, matchNull, maxDef
		switch {
		case matchCount == 0:
			r.scanMode = dictScanNone
		case missCount == 0:
			r.scanMode = dictScanAll
		case matchCount == 1:
			r.scanMode = dictScanEq1
			r.matchIDs[0] = matchIDs[0]
		case matchCount == 2:
			r.scanMode = dictScanEq2
			r.matchIDs[0], r.matchIDs[1] = matchIDs[0], matchIDs[1]
		case matchCount <= 4:
			r.scanMode = dictScanEq4
			r.matchIDs = matchIDs
			if matchCount == 3 {
				r.matchIDs[3] = matchIDs[2]
			}
		case missCount == 1:
			r.scanMode = dictScanNotEq1
			r.matchIDs[0] = missID
		default:
			r.scanMode = dictScanGeneral
		}
	}
	return anyMatch
}

// reset forgets the previous chunk's results, so the next chunk is pushed down only
// once matchDictionary has run for it.
func (r *dictPageReader) reset() {
	r.matches = nil
	r.scanMode = dictScanGeneral
}

// fileMaxDefinitionLevel returns cc's max definition level from the file's own column.
// The row group's schema isn't used: a file opened with another schema
// (parquet.FileSchema) can map the column to a different leaf.
func fileMaxDefinitionLevel(cc pq.ColumnChunk) (byte, bool) {
	fc, ok := cc.(*pq.FileColumnChunk)
	if !ok {
		return 0, false
	}
	col, ok := fc.Node().(*pq.Column)
	if !ok {
		return 0, false
	}
	return byte(col.MaxDefinitionLevel()), true
}

// setPage points the reader at pg, or deactivates it when pg isn't pushed down.
func (r *dictPageReader) setPage(pg pq.Page) {
	r.active, r.noNulls, r.dict, r.indexes, r.defLevels, r.repLevels, r.slot, r.index = false, false, nil, nil, nil, nil, 0, 0
	if pg == nil || r.matches == nil {
		return
	}
	dict := pg.Dictionary()
	if dict == nil {
		return
	}
	r.active = true
	r.dict = dict
	r.column = pg.Column()
	data := pg.Data()
	r.indexes = data.Int32()
	r.defLevels = pg.DefinitionLevels()
	r.repLevels = pg.RepetitionLevels()
	r.noNulls = r.defLevels == nil || len(r.indexes) == len(r.defLevels)
}

// findNextMatch returns the offset of the next matching entry in indexes, or len(indexes)
// when none remains.
func (r *dictPageReader) findNextMatch(indexes []int32) int {
	switch r.scanMode {
	case dictScanEq1:
		return findInt32Equal(indexes, r.matchIDs[0])
	case dictScanEq2:
		return findInt32Equal2(indexes, r.matchIDs[0], r.matchIDs[1])
	case dictScanEq4:
		return findInt32Equal4(indexes, r.matchIDs[0], r.matchIDs[1], r.matchIDs[2], r.matchIDs[3])
	case dictScanNotEq1:
		return findInt32NotEqual(indexes, r.matchIDs[0])
	case dictScanAll:
		return 0
	case dictScanNone:
		return len(indexes)
	default:
		matches := r.matches
		for i, idx := range indexes {
			if matches[idx] {
				return i
			}
		}
		return len(indexes)
	}
}

// skipToSeekRow jumps over all slots guaranteed to precede c.seekTo[0] without
// incrementing InspectedValues (since SeekTo discards slots before the seek target).
// Returns false if the page is exhausted before reaching c.seekTo[0].
func (c *SyncIterator) skipToSeekRow(r *dictPageReader, slots int) bool {
	rowDelta := int(c.seekTo[0] - c.curr[0])
	if rowDelta <= 0 {
		return true
	}

	if r.repLevels == nil {
		skipSlots := rowDelta - 1
		if r.slot+skipSlots >= slots {
			rem := slots - r.slot
			r.slot = slots
			r.index = len(r.indexes)
			c.currPageN += rem
			return false
		}
		if skipSlots > 0 {
			if r.noNulls {
				r.index += skipSlots
			} else {
				r.index += countByte(r.defLevels[r.slot:r.slot+skipSlots], r.maxDef)
			}
			c.curr[0] += int32(skipSlots)
			r.slot += skipSlots
			c.currPageN += skipSlots
		}
		return true
	}

	if rowDelta == 1 && r.slot < slots && r.repLevels[r.slot] == 0 {
		return true
	}
	off := findNthByte(r.repLevels[r.slot:], 0, rowDelta-1)
	if r.slot+off >= slots {
		rem := slots - r.slot
		r.slot = slots
		r.index = len(r.indexes)
		c.currPageN += rem
		return false
	}
	if off > 0 {
		if r.noNulls {
			r.index += off
		} else {
			r.index += countByte(r.defLevels[r.slot:r.slot+off], r.maxDef)
		}
		c.curr[0] += int32(rowDelta - 1)
		r.slot += off
		c.currPageN += off
	}
	return true
}

// nextMatchedValue is next's loop for a pushed-down page: it advances c.curr over every
// slot and returns the next kept value, or ok=false once the page is exhausted. The
// value is valid until the next call. On the dictPageReader example:
//
//	slot 0: def 1 = maxDef, takes index 1, matches[1] is true: returns shop (row 0)
//	slot 1: def 0, a null, matchNull is false: skipped
//	slot 2: def 1, takes index 0, matches[0] is false: skipped
//	slot 3: def 1, takes index 1: returns shop (row 3)
func (c *SyncIterator) nextMatchedValue(seeking bool) (v *pq.Value, ok bool) {
	r := &c.dictPageReader
	slots := len(r.indexes) // a required column has no levels: every slot is present
	if r.defLevels != nil {
		slots = len(r.defLevels)
	}

	if seeking {
		if !c.skipToSeekRow(r, slots) {
			return nil, false
		}
		// At seekDefinitionLevel == 0, skipToSeekRow lands either already at/past seekTo[0]
		// or on a rep==0 slot that immediately advances curr[0] to seekTo[0]. Every slot
		// from r.slot onward is therefore >= seekTo, so we can enter the non-seeking path directly.
		if c.seekDefinitionLevel == 0 {
			seeking = false
		}
	}

	const inlineProbeLimit = 8

	// Fast path when not seeking within a deeper row level and nulls don't match.
	if !seeking && !r.matchNull {
		// Probe a short run of slots inline so high-selectivity and SkipNils columns
		// (where matches occur every few slots) avoid bulk-skip helper overhead; once
		// we see a consecutive run of misses, hand off to nextMatchedValueBulk.
		misses := 0
		for r.slot < slots {
			rep, def := 0, int(r.maxDef)
			if r.repLevels != nil {
				rep = int(r.repLevels[r.slot])
			}
			if r.defLevels != nil {
				def = int(r.defLevels[r.slot])
			}
			r.slot++
			c.curr.Next(rep, def, c.maxDefinitionLevel)
			c.currPageN++

			c.stats.InspectedValues++
			if byte(def) == r.maxDef && r.index < len(r.indexes) {
				idx := r.indexes[r.index]
				r.index++
				if r.scanMode == dictScanAll || r.matches[idx] {
					c.stats.KeptValues++
					if c.sampler == nil || c.sampler.Sample() {
						r.value = r.dict.Index(idx).Level(rep, def, r.column)
						return &r.value, true
					}
					misses = 0
					continue
				}
			}

			misses++
			if misses >= inlineProbeLimit {
				return c.nextMatchedValueBulk(r, slots)
			}
		}
		return nil, false
	}

	misses := 0
	for r.slot < slots {
		rep, def := 0, int(r.maxDef)
		if r.repLevels != nil {
			rep = int(r.repLevels[r.slot])
		}
		if r.defLevels != nil {
			def = int(r.defLevels[r.slot])
		}
		r.slot++
		c.curr.Next(rep, def, c.maxDefinitionLevel)
		c.currPageN++

		index := int32(-1) // -1 marks a null
		if byte(def) == r.maxDef && r.index < len(r.indexes) {
			index = r.indexes[r.index]
			r.index++
		}

		if seeking {
			if c.beforeSeekTarget() {
				continue
			}
			// Row numbers advance monotonically, so once we reach seekTo we stay >= seekTo
			// for the rest of the page.
			seeking = false
		}

		c.stats.InspectedValues++
		if index < 0 {
			if !r.matchNull {
				misses++
				if misses >= inlineProbeLimit {
					return c.nextMatchedValueBulk(r, slots)
				}
				continue
			}
		} else if !r.matches[index] {
			if !r.matchNull {
				misses++
				if misses >= inlineProbeLimit {
					return c.nextMatchedValueBulk(r, slots)
				}
			}
			continue
		}
		c.stats.KeptValues++

		if c.sampler != nil && !c.sampler.Sample() {
			misses = 0
			continue
		}

		if index < 0 {
			r.value = pq.Value{}.Level(rep, def, r.column)
		} else {
			r.value = r.dict.Index(index).Level(rep, def, r.column)
		}
		return &r.value, true
	}
	return nil, false
}

// nextMatchedValueBulk scans r.indexes directly for the next matching dictionary entry,
// maps it back to its slot (O(1) when no nulls, findNthByte otherwise), and advances
// c.curr in bulk across skipped slots instead of calling RowNumber.Next per slot.
func (c *SyncIterator) nextMatchedValueBulk(r *dictPageReader, slots int) (*pq.Value, bool) {
	for {
		if r.index >= len(r.indexes) {
			rem := slots - r.slot
			c.stats.InspectedValues += int64(rem)
			c.currPageN += rem
			r.slot = slots
			return nil, false
		}

		var delta int
		if r.scanMode != dictScanAll {
			delta = r.findNextMatch(r.indexes[r.index:])
			if delta >= len(r.indexes)-r.index {
				rem := slots - r.slot
				c.stats.InspectedValues += int64(rem)
				c.currPageN += rem
				r.slot = slots
				r.index = len(r.indexes)
				return nil, false
			}
		}

		matchIdx := r.index + delta
		var matchSlot int
		switch {
		case r.noNulls:
			matchSlot = r.slot + delta
		case delta == 0 && r.defLevels[r.slot] == r.maxDef:
			matchSlot = r.slot
		default:
			var off int
			if delta == 0 {
				off = bytes.IndexByte(r.defLevels[r.slot:], r.maxDef)
				if off < 0 {
					off = slots - r.slot
				}
			} else {
				off = findNthByte(r.defLevels[r.slot:], r.maxDef, delta)
			}
			if r.slot+off >= slots {
				rem := slots - r.slot
				c.stats.InspectedValues += int64(rem)
				c.currPageN += rem
				r.slot = slots
				r.index = len(r.indexes)
				return nil, false
			}
			matchSlot = r.slot + off
		}

		nSlots := matchSlot - r.slot + 1
		switch {
		case r.repLevels == nil:
			c.curr[0] += int32(nSlots)
			for i := 1; i <= int(r.maxDef); i++ {
				c.curr[i] = 0
			}
			for i := int(r.maxDef) + 1; i < len(c.curr) && i <= c.maxDefinitionLevel; i++ {
				c.curr[i] = -1
			}
		case nSlots <= 64:
			for s := r.slot; s <= matchSlot; s++ {
				def := int(r.maxDef)
				if r.defLevels != nil {
					def = int(r.defLevels[s])
				}
				c.curr.Next(int(r.repLevels[s]), def, c.maxDefinitionLevel)
			}
		default:
			var defSlice []byte
			if r.defLevels != nil {
				defSlice = r.defLevels[r.slot : matchSlot+1]
			}
			advanceRowNumberBulk(&c.curr, r.repLevels[r.slot:matchSlot+1], defSlice, int(r.maxDef), c.maxDefinitionLevel)
		}

		c.stats.InspectedValues += int64(nSlots)
		c.stats.KeptValues++
		c.currPageN += nSlots
		r.slot = matchSlot + 1
		r.index = matchIdx + 1

		if c.sampler != nil && !c.sampler.Sample() {
			continue
		}

		rep := 0
		if r.repLevels != nil {
			rep = int(r.repLevels[matchSlot])
		}
		r.value = r.dict.Index(r.indexes[matchIdx]).Level(rep, int(r.maxDef), r.column)
		return &r.value, true
	}
}
