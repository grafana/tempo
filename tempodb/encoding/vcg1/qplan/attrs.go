package qplan

import (
	"context"
	"sort"

	"github.com/parquet-go/parquet-go"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
)

// pcAttr is one stored attribute from the row-major point copy, with its elements (one for a
// scalar, the array's elements for an array, none for empty, unsupported, or empty-array values).
type pcAttr struct {
	key  string
	vt   uint8
	vals []parquet.Value
}

// pointCopy reads the stored row-major attributes of the owners (ascending file rows) for a
// semi-structured section: the attribute pages whose owner zones overlap owners, then the
// element pages of any array attributes.
func pointCopy(ctx context.Context, win *window, semiSection int, owners []uint32, includeValues bool) (map[uint32][]pcAttr, error) {
	result := make(map[uint32][]pcAttr, len(owners))
	if len(owners) == 0 {
		return result, nil
	}
	attrsTable, elemsTable := cgtrace.AttrsTable(semiSection), cgtrace.ElemsTable(semiSection)
	intervals, err := zoneIntervals(win, attrsTable, cg.AtRow, owners)
	if err != nil || len(intervals) == 0 {
		return result, err
	}
	colLoader := newLoader(win)
	cols := []int{cg.AtRow, cg.AtKey, cg.AtVType, cg.AtStr, cg.AtStrRaw, cg.AtInt, cg.AtDbl, cg.AtBool}
	if !includeValues {
		cols = cols[:3]
	}
	for _, colIdx := range cols {
		colLoader.col(attrsTable, colIdx, intervals)
	}
	if err := colLoader.exec(ctx); err != nil {
		return nil, err
	}
	var cursors [cg.AtBool + 1]*cursor
	for _, colIdx := range cols {
		if cursors[colIdx], err = win.cursor(attrsTable, colIdx); err != nil {
			return nil, err
		}
	}
	type arrayRef struct {
		owner uint32
		index int
	}
	arrays := map[uint32]arrayRef{}
	var arrayAttrRows []uint32
	for _, interval := range intervals {
		for row := interval.Lo; row < interval.Hi; row++ {
			owner := uint32(cursors[cg.AtRow].int(row))
			pos := sort.Search(len(owners), func(idx int) bool { return owners[idx] >= owner })
			if pos == len(owners) || owners[pos] != owner {
				continue
			}
			attr := pcAttr{
				key: cursors[cg.AtKey].str(row),
				vt:  uint8(cursors[cg.AtVType].int(row)),
			}
			if !includeValues {
				result[owner] = append(result[owner], attr)
				continue
			}
			switch attr.vt {
			case cg.VTStr:
				val := cursors[cg.AtStr].value(row)
				if val.IsNull() {
					val = cursors[cg.AtStrRaw].value(row)
				}
				attr.vals = []parquet.Value{val}
			case cg.VTInt:
				attr.vals = []parquet.Value{cursors[cg.AtInt].value(row)}
			case cg.VTDouble:
				attr.vals = []parquet.Value{cursors[cg.AtDbl].value(row)}
			case cg.VTBool:
				attr.vals = []parquet.Value{cursors[cg.AtBool].value(row)}
			case cg.VTStrArr, cg.VTIntArr, cg.VTDoubleArr, cg.VTBoolArr:
				arrays[row] = arrayRef{owner: owner, index: len(result[owner])}
				arrayAttrRows = append(arrayAttrRows, row)
			}
			result[owner] = append(result[owner], attr)
		}
	}
	for _, colIdx := range cols {
		if cursors[colIdx].err != nil {
			return nil, cursors[colIdx].err
		}
	}
	if len(arrayAttrRows) == 0 || win.q.Rows(elemsTable) == 0 {
		return result, nil
	}
	elemIntervals, err := zoneIntervals(win, elemsTable, cg.ElAttrRow, arrayAttrRows)
	if err != nil {
		return nil, err
	}
	for _, colIdx := range []int{cg.ElAttrRow, cg.ElStr, cg.ElStrRaw, cg.ElInt, cg.ElDbl, cg.ElBool} {
		colLoader.col(elemsTable, colIdx, elemIntervals)
	}
	if err := colLoader.exec(ctx); err != nil {
		return nil, err
	}
	var elemCursors [cg.ElBool + 1]*cursor
	for colIdx := range elemCursors {
		if elemCursors[colIdx], err = win.cursor(elemsTable, colIdx); err != nil {
			return nil, err
		}
	}
	for _, interval := range elemIntervals {
		for row := interval.Lo; row < interval.Hi; row++ {
			ref, ok := arrays[uint32(elemCursors[cg.ElAttrRow].int(row))]
			if !ok {
				continue
			}
			attr := &result[ref.owner][ref.index]
			for _, colIdx := range []int{cg.ElStr, cg.ElStrRaw, cg.ElInt, cg.ElDbl, cg.ElBool} {
				if val := elemCursors[colIdx].value(row); !val.IsNull() {
					attr.vals = append(attr.vals, val)
					break
				}
			}
		}
	}
	for colIdx := range elemCursors {
		if elemCursors[colIdx].err != nil {
			return nil, elemCursors[colIdx].err
		}
	}
	return result, nil
}

// zoneIntervals returns the row intervals of pages of table whose sorted row-reference column
// may hold one of the ascending targetRows.
func zoneIntervals(win *window, table, colIdx int, targetRows []uint32) ([]cg.Interval, error) {
	column, err := win.q.Column(table, colIdx)
	if err != nil {
		return nil, err
	}
	return column.PageIntervals(func(pageIdx int) bool {
		if column.AllNull(pageIdx) {
			return false
		}
		zone := column.Zone(pageIdx)
		if zone.Kind != cg.ZoneInt {
			return true
		}
		pos := sort.Search(len(targetRows), func(idx int) bool { return int64(targetRows[idx]) >= zone.Min })
		return pos < len(targetRows) && int64(targetRows[pos]) <= zone.Max
	}), nil
}
