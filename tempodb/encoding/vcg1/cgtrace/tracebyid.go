package cgtrace

import (
	"bytes"
	"context"
	"fmt"
	"sort"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
)

// FindTraceByID reads the footer and rebuilds the trace with traceID, or returns nil if the
// block does not hold it. cg.Stats covers every backend request of the lookup, footer included.
func FindTraceByID(ctx context.Context, reader *cg.Reader, traceID []byte) (*tempopb.Trace, cg.Stats, error) {
	request, err := reader.NewRequest(ctx)
	if err != nil {
		return nil, cg.Stats{}, err
	}
	trace, err := FindTraceByIDWithRequest(ctx, request, traceID)
	return trace, request.Stats(), err
}

// traceRowRanges holds the file-row intervals of one trace in every table it touches.
type traceRowRanges [NumTables]cg.Interval

// FindTraceByIDWithRequest locates the trace row using trace_id page zones, then walks down
// the hierarchy one wave per level: trace row, service stats / resources / spans (+ resource &
// span attribute pages), scopes / events / links (+ their attribute pages), and array elements.
func FindTraceByIDWithRequest(ctx context.Context, request *cg.Request, traceID []byte) (*tempopb.Trace, error) {
	traceRow, found, err := findTraceRow(ctx, request, traceID)
	if err != nil || !found {
		return nil, err
	}
	var rowRanges traceRowRanges
	rowRanges[TTraces] = cg.Interval{Lo: traceRow, Hi: traceRow + 1}

	// Wave: the trace row and the next row (for the end of its child ranges).
	if err := request.LoadRows(ctx, []cg.RowSel{{T: TTraces, Ivs: withNextRow(request, TTraces, rowRanges[TTraces])}}); err != nil {
		return nil, err
	}
	for _, spec := range []struct{ childTable, offsetCol int }{
		{TServiceStats, TrFirstStat},
		{TResources, TrFirstResource},
		{TSpans, TrFirstSpan},
	} {
		if rowRanges[spec.childTable], err = childRowRange(request, TTraces, spec.offsetCol, rowRanges[TTraces], spec.childTable); err != nil {
			return nil, err
		}
	}

	// Wave: service stats, resources, spans, and resource/span attribute pages.
	resAttrsTable, spanAttrsTable := AttrsTable(LResource), AttrsTable(LSpan)
	resAttrIntervals, err := matchingPageIntervals(request, resAttrsTable, rowRanges[TResources])
	if err != nil {
		return nil, err
	}
	spanAttrIntervals, err := matchingPageIntervals(request, spanAttrsTable, rowRanges[TSpans])
	if err != nil {
		return nil, err
	}
	if err := request.LoadRows(ctx, []cg.RowSel{
		{T: TServiceStats, Ivs: []cg.Interval{rowRanges[TServiceStats]}},
		{T: TResources, Ivs: withNextRow(request, TResources, rowRanges[TResources])},
		{T: TSpans, Ivs: withNextRow(request, TSpans, rowRanges[TSpans])},
		{T: resAttrsTable, Ivs: resAttrIntervals},
		{T: spanAttrsTable, Ivs: spanAttrIntervals},
	}); err != nil {
		return nil, err
	}
	if rowRanges[TScopes], err = childRowRange(request, TResources, ResFirstScope, rowRanges[TResources], TScopes); err != nil {
		return nil, err
	}
	if rowRanges[TEvents], err = childRowRange(request, TSpans, SpFirstEvent, rowRanges[TSpans], TEvents); err != nil {
		return nil, err
	}
	if rowRanges[TLinks], err = childRowRange(request, TSpans, SpFirstLink, rowRanges[TSpans], TLinks); err != nil {
		return nil, err
	}
	if rowRanges[resAttrsTable], err = matchingRowRange(request, resAttrsTable, resAttrIntervals, rowRanges[TResources]); err != nil {
		return nil, err
	}
	if rowRanges[spanAttrsTable], err = matchingRowRange(request, spanAttrsTable, spanAttrIntervals, rowRanges[TSpans]); err != nil {
		return nil, err
	}

	// Wave: scopes, events, links, and their attribute pages.
	selections := []cg.RowSel{
		{T: TScopes, Ivs: withNextRow(request, TScopes, rowRanges[TScopes])},
		{T: TEvents, Ivs: []cg.Interval{rowRanges[TEvents]}},
		{T: TLinks, Ivs: []cg.Interval{rowRanges[TLinks]}},
	}
	levelIntervals := map[int][]cg.Interval{}
	for _, level := range []int{LScope, LEvent, LLink} {
		intervals, err := matchingPageIntervals(request, AttrsTable(level), rowRanges[OwnerTable[level]])
		if err != nil {
			return nil, err
		}
		levelIntervals[level] = intervals
		selections = append(selections, cg.RowSel{T: AttrsTable(level), Ivs: intervals})
	}
	if err := request.LoadRows(ctx, selections); err != nil {
		return nil, err
	}
	for _, level := range []int{LScope, LEvent, LLink} {
		if rowRanges[AttrsTable(level)], err = matchingRowRange(request, AttrsTable(level), levelIntervals[level], rowRanges[OwnerTable[level]]); err != nil {
			return nil, err
		}
	}

	// Wave: array elements by attribute-row zones.
	selections = selections[:0]
	elemIntervals := [NumLevels][]cg.Interval{}
	for level := 0; level < NumLevels; level++ {
		if elemIntervals[level], err = matchingPageIntervals(request, ElemsTable(level), rowRanges[AttrsTable(level)]); err != nil {
			return nil, err
		}
		selections = append(selections, cg.RowSel{T: ElemsTable(level), Ivs: elemIntervals[level]})
	}
	if err := request.LoadRows(ctx, selections); err != nil {
		return nil, err
	}
	for level := 0; level < NumLevels; level++ {
		if rowRanges[ElemsTable(level)], err = matchingRowRange(request, ElemsTable(level), elemIntervals[level], rowRanges[AttrsTable(level)]); err != nil {
			return nil, err
		}
	}
	return assembleTrace(request, &rowRanges)
}

// findTraceRow returns the traces row of traceID: candidate pages by their bytes zone, then a
// binary search (trace IDs are sorted across the file).
func findTraceRow(ctx context.Context, request *cg.Request, traceID []byte) (uint32, bool, error) {
	col, err := request.Column(TTraces, TrTraceID)
	if err != nil || col.Group == nil {
		return 0, false, err
	}
	var candidatePages []int
	for pageIdx := 0; pageIdx < col.NumPages(); pageIdx++ {
		if col.AllNull(pageIdx) {
			continue
		}
		zone := col.Zone(pageIdx)
		if zone.Kind == cg.ZoneBytes && (bytes.Compare(traceID, zone.BMin) < 0 || bytes.Compare(traceID, zone.BMax) > 0) {
			continue
		}
		candidatePages = append(candidatePages, pageIdx)
	}
	if len(candidatePages) == 0 {
		return 0, false, nil
	}
	if err := request.Load(ctx, []cg.PageSel{{T: TTraces, C: TrTraceID, Pages: candidatePages}}, nil); err != nil {
		return 0, false, err
	}
	for _, pageIdx := range candidatePages {
		values := col.Values(pageIdx)
		pos := sort.Search(values.N, func(i int) bool { return bytes.Compare(values.Bytes(i, col.Dict()), traceID) >= 0 })
		if pos < values.N && bytes.Equal(values.Bytes(pos, col.Dict()), traceID) {
			return values.First + uint32(pos), true, nil
		}
	}
	return 0, false, nil
}

// withNextRow extends interval [Lo, Hi) by one row (clamped) so the next parent's offset column
// gives the end of the child range.
func withNextRow(request *cg.Request, tableIdx int, interval cg.Interval) []cg.Interval {
	if interval.Lo >= interval.Hi {
		return nil
	}
	return []cg.Interval{{Lo: interval.Lo, Hi: min(interval.Hi+1, request.Rows(tableIdx))}}
}

// childRowRange returns [first[Lo], first[Hi]) of offset column (parentTable, offsetCol) over
// parentRows; when parentRows.Hi reaches the end of parentTable, the end is childTable's row count.
func childRowRange(request *cg.Request, parentTable, offsetCol int, parentRows cg.Interval, childTable int) (cg.Interval, error) {
	if parentRows.Lo >= parentRows.Hi {
		return cg.Interval{}, nil
	}
	col, err := request.Column(parentTable, offsetCol)
	if err != nil {
		return cg.Interval{}, err
	}
	startRow, err := requiredIntAt(col, parentRows.Lo)
	if err != nil {
		return cg.Interval{}, err
	}
	endRow := int64(request.Rows(childTable))
	if parentRows.Hi < request.Rows(parentTable) {
		if endRow, err = requiredIntAt(col, parentRows.Hi); err != nil {
			return cg.Interval{}, err
		}
	}
	if startRow < 0 || endRow < startRow || uint64(endRow) > uint64(request.Rows(childTable)) {
		return cg.Interval{}, fmt.Errorf("cgtrace: %s.%s: child range [%d,%d) out of bounds [0,%d)", TableName(parentTable), col.Spec.Name, startRow, endRow, request.Rows(childTable))
	}
	return cg.Interval{Lo: uint32(startRow), Hi: uint32(endRow)}, nil
}

func requiredIntAt(col *cg.Column, rowIdx uint32) (int64, error) {
	val, ok, err := col.Int(rowIdx)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("cgtrace: %s.%s: null at row %d", TableName(col.T), col.Spec.Name, rowIdx)
	}
	return val, nil
}

// matchingPageIntervals returns the row intervals of pages in tableIdx whose sorted row-reference
// column colIdx may hold a value in targetRows.
func matchingPageIntervals(request *cg.Request, tableIdx int, targetRows cg.Interval) ([]cg.Interval, error) {
	if targetRows.Lo >= targetRows.Hi || request.Rows(tableIdx) == 0 {
		return nil, nil
	}
	col, err := request.Column(tableIdx, cg.AtRow)
	if err != nil {
		return nil, err
	}
	return col.PageIntervals(func(pageIdx int) bool {
		if col.AllNull(pageIdx) {
			return false
		}
		zone := col.Zone(pageIdx)
		return zone.Kind != cg.ZoneInt || (zone.Min < int64(targetRows.Hi) && zone.Max >= int64(targetRows.Lo))
	}), nil
}

// matchingRowRange returns the contiguous row range within loadedIntervals whose colIdx value
// lies in targetRows.
func matchingRowRange(request *cg.Request, tableIdx int, loadedIntervals []cg.Interval, targetRows cg.Interval) (cg.Interval, error) {
	if len(loadedIntervals) == 0 || targetRows.Lo >= targetRows.Hi {
		return cg.Interval{}, nil
	}
	col, err := request.Column(tableIdx, cg.AtRow)
	if err != nil {
		return cg.Interval{}, err
	}
	minRow, maxRow := uint32(1<<32-1), uint32(0)
	for _, interval := range loadedIntervals {
		for rowIdx := interval.Lo; rowIdx < interval.Hi; {
			values, offset, err := col.At(rowIdx)
			if err != nil {
				return cg.Interval{}, err
			}
			pageEnd := min(interval.Hi, values.First+uint32(values.N))
			for ; rowIdx < pageEnd; rowIdx, offset = rowIdx+1, offset+1 {
				if refRow := values.Ints[offset]; !values.IsNull(offset) && refRow >= int64(targetRows.Lo) && refRow < int64(targetRows.Hi) {
					minRow, maxRow = min(minRow, rowIdx), max(maxRow, rowIdx+1)
				}
			}
		}
	}
	if minRow >= maxRow {
		return cg.Interval{}, nil
	}
	return cg.Interval{Lo: minRow, Hi: maxRow}, nil
}
