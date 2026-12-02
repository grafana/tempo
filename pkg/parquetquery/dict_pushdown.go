package parquetquery

import (
	"bytes"
	"slices"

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
	matches     []bool // the filter's answer for each dictionary entry; nil when the chunk isn't pushed down
	singleMatch int32  // >= 0 when exactly one dictionary entry matches, else -1
	matchNull   bool   // the filter's answer for a null
	maxDef      byte   // the column's max definition level: a slot at this level holds a value
	buf         []bool // storage for matches, reused across chunks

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
	matchCount := 0
	single := int32(-1)
	for i := range n {
		m := filter.KeepValue(dict.Index(int32(i)))
		matches[i] = m
		if m {
			single = int32(i)
			matchCount++
		}
	}
	if matchCount != 1 {
		single = -1
	}

	if maxDef, ok := fileMaxDefinitionLevel(cc); ok {
		r.matches, r.singleMatch, r.matchNull, r.maxDef = matches, single, matchNull, maxDef
	}
	return matchCount > 0
}

// reset forgets the previous chunk's results, so the next chunk is pushed down only
// once matchDictionary has run for it.
func (r *dictPageReader) reset() {
	r.matches = nil
	r.singleMatch = -1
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

func (c *SyncIterator) exhaustDictPage(r *dictPageReader, slots int, countInspected bool) {
	rem := slots - r.slot
	if countInspected {
		c.stats.InspectedValues += int64(rem)
	}
	c.currPageN += rem
	r.slot = slots
	r.index = len(r.indexes)
}

// skipToSeekRow jumps over all slots guaranteed to precede c.seekTo[0] without
// incrementing InspectedValues (SeekTo discards slots before the seek target).
// Returns false if the page is exhausted before reaching c.seekTo[0].
func (c *SyncIterator) skipToSeekRow(r *dictPageReader, slots int) bool {
	rowDelta := int(c.seekTo[0] - c.curr[0])
	if rowDelta <= 0 {
		return true
	}

	var off int
	if r.repLevels == nil {
		off = rowDelta - 1
	} else if rowDelta > 1 || r.slot >= slots || r.repLevels[r.slot] != 0 {
		off = findNthByte(r.repLevels[r.slot:], 0, rowDelta-1)
	}
	if r.slot+off >= slots {
		c.exhaustDictPage(r, slots, false)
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
		// or on a rep==0 slot that immediately advances curr[0] to seekTo[0].
		if c.seekDefinitionLevel == 0 {
			seeking = false
		}
	}

	const inlineProbeLimit = 8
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
			seeking = false
		}

		c.stats.InspectedValues++
		matched := (index < 0 && r.matchNull) || (index >= 0 && r.matches[index])
		if !matched {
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
// maps it back to its slot, and advances c.curr in bulk across skipped slots instead of
// calling RowNumber.Next per slot. Only called when !seeking && !r.matchNull.
func (c *SyncIterator) nextMatchedValueBulk(r *dictPageReader, slots int) (*pq.Value, bool) {
	matches := r.matches
	for {
		if r.index >= len(r.indexes) {
			c.exhaustDictPage(r, slots, true)
			return nil, false
		}

		rem := r.indexes[r.index:]
		var delta int
		if r.singleMatch >= 0 {
			delta = slices.Index(rem, r.singleMatch)
			if delta < 0 {
				delta = len(rem)
			}
		} else {
			delta = len(rem)
			for i, idx := range rem {
				if matches[idx] {
					delta = i
					break
				}
			}
		}
		if delta >= len(rem) {
			c.exhaustDictPage(r, slots, true)
			return nil, false
		}

		matchIdx := r.index + delta
		var matchSlot int
		if r.noNulls {
			matchSlot = r.slot + delta
		} else {
			off := findNthByte(r.defLevels[r.slot:], r.maxDef, delta)
			if r.slot+off >= slots {
				c.exhaustDictPage(r, slots, true)
				return nil, false
			}
			matchSlot = r.slot + off
		}

		nSlots := matchSlot - r.slot + 1
		switch {
		case r.repLevels == nil:
			c.curr[0] += int32(nSlots - 1)
			c.curr.Next(0, int(r.maxDef), c.maxDefinitionLevel)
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

// countByte returns the number of occurrences of val in data.
// For 32+ bytes, bytes.Count uses SIMD via runtime/internal/bytealg.Count.
func countByte(data []byte, val byte) int {
	if len(data) < 32 {
		c := 0
		for _, b := range data {
			if b == val {
				c++
			}
		}
		return c
	}
	var b [1]byte
	b[0] = val
	return bytes.Count(data, b[:])
}

// findNthByte returns the index of the (nth+1)-th occurrence (0-indexed) of val in data,
// or len(data) if fewer than nth+1 occurrences exist.
func findNthByte(data []byte, val byte, nth int) int {
	if nth < 0 {
		return len(data)
	}
	const chunkSize = 256
	i := 0
	for len(data)-i >= chunkSize && nth >= 8 {
		c := countByte(data[i:i+chunkSize], val)
		if c > nth {
			break
		}
		nth -= c
		i += chunkSize
	}
	if nth < 8 {
		for {
			idx := bytes.IndexByte(data[i:], val)
			if idx < 0 {
				return len(data)
			}
			i += idx
			if nth == 0 {
				return i
			}
			nth--
			i++
		}
	}
	for j := i; j < len(data); j++ {
		if data[j] == val {
			if nth == 0 {
				return j
			}
			nth--
		}
	}
	return len(data)
}

// advanceRowNumberBulk advances curr across a non-empty range of repeated slots,
// producing the exact same RowNumber as calling curr.Next for each slot.
// When defLevels is nil, every slot has definition level colMaxDef.
func advanceRowNumberBulk(curr *RowNumber, repLevels, defLevels []byte, colMaxDef, maxDef int) {
	lastDef := colMaxDef
	if defLevels != nil {
		lastDef = int(defLevels[len(repLevels)-1])
	}

	// Level 0 is never reset, only incremented when rep == 0.
	curr[0] += int32(countByte(repLevels, 0))

	// For each level l in 1..lastDef, find the last slot p with rep < l (which reset curr[l])
	// and count subsequent rep == l increments.
	for l := 1; l <= lastDef; l++ {
		p := -1
		if l == 1 {
			p = bytes.LastIndexByte(repLevels, 0)
		} else {
			for i := len(repLevels) - 1; i >= 0; i-- {
				if repLevels[i] < byte(l) {
					p = i
					break
				}
			}
		}
		if p >= 0 {
			base := int32(0)
			if p < len(defLevels) && l > int(defLevels[p]) {
				base = -1
			}
			curr[l] = base + int32(countByte(repLevels[p+1:], byte(l)))
		} else {
			curr[l] += int32(countByte(repLevels, byte(l)))
		}
	}

	for l := lastDef + 1; l < len(curr) && l <= maxDef; l++ {
		curr[l] = -1
	}
}
