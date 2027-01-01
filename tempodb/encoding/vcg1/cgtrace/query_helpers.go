package cgtrace

import (
	"context"
	"fmt"
	"sort"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
)

type pageSpan struct {
	firstRow uint32
	rowCount uint32
	minValue uint32
	maxValue uint32
}

// SemiZones caches the page-zone hulls of the row-major attribute entry and element tables.
type SemiZones struct {
	spans [NumLevels][2][]pageSpan
}

// LoadSemiZones decodes the page zones of all 5 row-major attribute entry/element tables.
func LoadSemiZones(footer *cg.Footer) (*SemiZones, error) {
	zones := &SemiZones{}
	loadTableSpans := func(tableIdx, colIdx int) ([]pageSpan, error) {
		groupIdx, posInGroup, ok := footer.ColumnGroup(tableIdx, colIdx)
		if !ok {
			return nil, nil
		}
		group, err := footer.DecodeGroup(tableIdx, groupIdx)
		if err != nil {
			return nil, err
		}
		spans := make([]pageSpan, len(group.Pages))
		for i := range group.Pages {
			page := &group.Pages[i]
			zone := page.Bufs[posInGroup].Zone
			if zone.Kind != cg.ZoneInt {
				return nil, fmt.Errorf("cgtrace: %s: no row zone", footer.TableName(tableIdx))
			}
			spans[i] = pageSpan{
				firstRow: page.First,
				rowCount: page.Rows,
				minValue: uint32(zone.Min),
				maxValue: uint32(zone.Max),
			}
		}
		return spans, nil
	}
	for level := 0; level < NumLevels && level < len(footer.Semi); level++ {
		var err error
		if zones.spans[level][0], err = loadTableSpans(footer.Semi[level].EntriesTable, cg.AtRow); err != nil {
			return nil, err
		}
		if zones.spans[level][1], err = loadTableSpans(footer.Semi[level].ElemsTable, cg.ElAttrRow); err != nil {
			return nil, err
		}
	}
	return zones, nil
}

// EntryRange returns the row-major entry row hull [startRow, endRow) covering table rows
// [rowLo, rowHi) for level, and keepFrom (rows before keepFrom will not be needed by any row >= rowHi).
func (sz *SemiZones) EntryRange(level int, rowLo, rowHi uint32) (startRow, endRow, keepFrom uint32) {
	return pageHull(sz.spans[level][0], rowLo, rowHi)
}

// ElemRange returns the row-major element row hull [startRow, endRow) covering entry rows
// [entryLo, entryHi) for level, and keepFrom.
func (sz *SemiZones) ElemRange(level int, entryLo, entryHi uint32) (startRow, endRow, keepFrom uint32) {
	return pageHull(sz.spans[level][1], entryLo, entryHi)
}

func pageHull(spans []pageSpan, targetLo, targetHi uint32) (startRow, endRow, keepFrom uint32) {
	firstPage := sort.Search(len(spans), func(i int) bool { return spans[i].maxValue >= targetLo })
	endPage := sort.Search(len(spans), func(i int) bool { return spans[i].minValue >= targetHi })
	if targetLo >= targetHi || firstPage >= endPage {
		if firstPage < len(spans) {
			return spans[firstPage].firstRow, spans[firstPage].firstRow, spans[firstPage].firstRow
		}
		if len(spans) > 0 {
			lastEnd := spans[len(spans)-1].firstRow + spans[len(spans)-1].rowCount
			return lastEnd, lastEnd, lastEnd
		}
		return 0, 0, 0
	}
	startRow = spans[firstPage].firstRow
	endRow = spans[endPage-1].firstRow + spans[endPage-1].rowCount
	keepFrom = endRow
	if spans[endPage-1].maxValue >= targetHi {
		keepFrom = spans[endPage-1].firstRow
	}
	return startRow, endRow, keepFrom
}

// SortedBounds returns the contiguous row interval of tableIdx whose sorted, zoned int column
// colIdx holds a value in target. Reads at most 2 boundary pages in 1 wave.
func SortedBounds(ctx context.Context, request *cg.Request, tableIdx, colIdx int, target cg.Interval) (cg.Interval, error) {
	col, err := request.Column(tableIdx, colIdx)
	if err != nil || col.Group == nil {
		return cg.Interval{}, err
	}
	pages := col.Group.Pages
	posInGroup := col.K
	firstPage := sort.Search(len(pages), func(i int) bool { return pages[i].Bufs[posInGroup].Zone.Max >= int64(target.Lo) })
	endPage := sort.Search(len(pages), func(i int) bool { return pages[i].Bufs[posInGroup].Zone.Min >= int64(target.Hi) })
	if target.Lo >= target.Hi || firstPage >= endPage {
		emptyPos := request.Rows(tableIdx)
		if firstPage < len(pages) {
			emptyPos = pages[firstPage].First
		}
		return cg.Interval{Lo: emptyPos, Hi: emptyPos}, nil
	}
	var pagesToLoad []int
	if pages[firstPage].Bufs[posInGroup].Zone.Min < int64(target.Lo) {
		pagesToLoad = append(pagesToLoad, firstPage)
	}
	if pages[endPage-1].Bufs[posInGroup].Zone.Max >= int64(target.Hi) && (len(pagesToLoad) == 0 || pagesToLoad[0] != endPage-1) {
		pagesToLoad = append(pagesToLoad, endPage-1)
	}
	if err := request.Load(ctx, []cg.PageSel{{T: tableIdx, C: colIdx, Pages: pagesToLoad}}, nil); err != nil {
		return cg.Interval{}, err
	}
	findFirstGE := func(pageIdx int, threshold uint32) uint32 {
		values := col.Values(pageIdx)
		idx := sort.Search(values.N, func(x int) bool { return values.Ints[x] >= int64(threshold) })
		return pages[pageIdx].First + uint32(idx)
	}
	result := cg.Interval{Lo: pages[firstPage].First, Hi: pages[endPage-1].First + pages[endPage-1].Rows}
	if pages[firstPage].Bufs[posInGroup].Zone.Min < int64(target.Lo) {
		result.Lo = findFirstGE(firstPage, target.Lo)
	}
	if pages[endPage-1].Bufs[posInGroup].Zone.Max >= int64(target.Hi) {
		result.Hi = findFirstGE(endPage-1, target.Hi)
	}
	return result, nil
}
