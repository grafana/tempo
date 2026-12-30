// Package rootname distinguishes missing trace roots from empty root names in Parquet.
package rootname

import (
	"github.com/parquet-go/parquet-go"

	pq "github.com/grafana/tempo/v3/pkg/parquetquery"
)

// NewIterator reads a root span or service name. Both a missing root and an
// empty name are stored as "". Only the latter should reach TraceQL.
func NewIterator(
	makeIter func(string, pq.Predicate, string, ...pq.SyncIteratorOpt) pq.Iterator,
	column, parentSpanID string, pred pq.Predicate, selectAs string,
) pq.Iterator {
	if pred != nil && !pred.KeepValue(parquet.ByteArrayValue(nil)) {
		return makeIter(column, pred, selectAs)
	}

	// Even a filter-only autocomplete condition needs the value here.
	key := selectAs
	if key == "" {
		key = column
	}
	it := &iterator{
		Iterator: makeIter(column, pred, key),
		makeRoots: func() pq.Iterator {
			// Match Span.IsRoot even when nested-set numbering was cleared.
			return makeIter(parentSpanID, pq.NewByteEqualPredicate(nil), "")
		},
		project: pred == nil,
		rowOnly: selectAs == "",
	}
	if it.project && !it.rowOnly {
		// Projections must keep the row, but expose a missing root as null.
		it.row.AppendValue(selectAs, parquet.NullValue())
	}
	return it
}

type iterator struct {
	pq.Iterator
	makeRoots        func() pq.Iterator
	roots            pq.Iterator
	nextRoot         *pq.IteratorResult
	project, rowOnly bool
	row              pq.IteratorResult
}

func (i *iterator) Next() (*pq.IteratorResult, error) {
	return i.filter(i.Iterator.Next())
}

func (i *iterator) SeekTo(to pq.RowNumber, level int) (*pq.IteratorResult, error) {
	return i.filter(i.Iterator.SeekTo(to, level))
}

func (i *iterator) filter(name *pq.IteratorResult, err error) (*pq.IteratorResult, error) {
	for name != nil && err == nil {
		present := len(name.Entries[0].Value.ByteArray()) > 0
		if !present {
			present, err = i.hasRoot(name.RowNumber)
			if err != nil {
				return nil, err
			}
		}
		if !present && !i.project {
			name, err = i.Iterator.Next()
			continue
		}
		if !present || i.rowOnly {
			i.row.RowNumber = name.RowNumber
			return &i.row, nil
		}
		return name, nil
	}
	return nil, err
}

// Check the whole trace, independent of which spans matched the query.
// SeekTo may land in a later trace. Keep that result for the next lookup.
func (i *iterator) hasRoot(row pq.RowNumber) (bool, error) {
	const trace = 0
	if i.roots == nil || (i.nextRoot != nil && i.nextRoot.RowNumber[trace] < row[trace]) {
		if i.roots == nil {
			i.roots = i.makeRoots()
		}
		var err error
		i.nextRoot, err = i.roots.SeekTo(row, trace)
		if err != nil {
			return false, err
		}
	}
	return i.nextRoot != nil && i.nextRoot.RowNumber[trace] == row[trace], nil
}

func (i *iterator) Close() {
	i.Iterator.Close()
	if i.roots != nil {
		i.roots.Close()
	}
}
