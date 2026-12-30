// Package rootname distinguishes missing trace roots from empty root names in Parquet.
package rootname

import (
	"bytes"

	"github.com/parquet-go/parquet-go"

	pq "github.com/grafana/tempo/v3/pkg/parquetquery"
)

// Columns identifies the physical paths used by each Parquet version.
type Columns struct {
	ParentSpanID, TraceID, LinkTraceID, LinkKey, LinkString, LinkIsArray string
}

// NewIterator reads a root span or service name. Both a missing root and an
// empty name are stored as "". Only the latter should reach TraceQL.
func NewIterator(
	makeIter func(string, pq.Predicate, string, ...pq.SyncIteratorOpt) pq.Iterator,
	column string, paths Columns, pred pq.Predicate, selectAs string,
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
			return makeIter(paths.ParentSpanID, pq.NewByteEqualPredicate(nil), "")
		},
		makeLinks: func() pq.Iterator {
			// Bind the key and value to one attribute, then the trace ID to
			// that same link. A different link may point to another trace.
			const link, attr = 4, 5
			ref := pq.NewJoinIterator(attr, []pq.Iterator{
				makeIter(paths.LinkKey, pq.NewStringEqualPredicate("opentracing.ref_type"), ""),
				makeIter(paths.LinkString, pq.NewStringEqualPredicate("child_of"), ""),
				// The encoder checks the scalar string, never an array element.
				makeIter(paths.LinkIsArray, pq.NewBoolEqualPredicate(false), ""),
			}, nil)
			return pq.NewJoinIterator(link, []pq.Iterator{
				ref, makeIter(paths.LinkTraceID, nil, paths.LinkTraceID),
			}, nil)
		},
		makeTrace: func() pq.Iterator {
			return makeIter(paths.TraceID, nil, paths.TraceID)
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
	makeRoots, makeLinks, makeTrace func() pq.Iterator
	roots, links, traceIDs          pq.Iterator
	nextRoot, nextLink, traceID     *pq.IteratorResult
	project, rowOnly                bool
	row                             pq.IteratorResult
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
	for i.nextRoot != nil && i.nextRoot.RowNumber[trace] == row[trace] {
		// traceToParquet ignores parentless spans with a same-trace
		// OpenTracing child_of link. Another span can still be the root.
		linked, err := i.hasChildOf(i.nextRoot.RowNumber)
		if err != nil {
			return false, err
		}
		if !linked {
			return true, nil
		}
		i.nextRoot, err = i.roots.Next()
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

func (i *iterator) hasChildOf(row pq.RowNumber) (bool, error) {
	const trace, span = 0, 3
	var err error
	if i.links == nil || (i.nextLink != nil && pq.CompareRowNumbers(span, i.nextLink.RowNumber, row) < 0) {
		if i.links == nil {
			i.links = i.makeLinks()
		}
		i.nextLink, err = i.links.SeekTo(row, span)
		if err != nil {
			return false, err
		}
	}
	for i.nextLink != nil && pq.CompareRowNumbers(span, i.nextLink.RowNumber, row) == 0 {
		if i.traceIDs == nil {
			i.traceIDs = i.makeTrace()
		}
		if i.traceID == nil || i.traceID.RowNumber[trace] < row[trace] {
			i.traceID, err = i.traceIDs.SeekTo(row, trace)
			if err != nil {
				return false, err
			}
		}
		if i.traceID != nil && i.traceID.RowNumber[trace] == row[trace] &&
			bytes.Equal(i.traceID.Entries[0].Value.ByteArray(), i.nextLink.Entries[0].Value.ByteArray()) {
			return true, nil
		}
		i.nextLink, err = i.links.Next()
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

func (i *iterator) Close() {
	i.Iterator.Close()
	if i.roots != nil {
		i.roots.Close()
	}
	if i.links != nil {
		i.links.Close()
	}
	if i.traceIDs != nil {
		i.traceIDs.Close()
	}
}
