package vparquet4

import (
	"slices"
	"strings"

	"github.com/grafana/tempo/v3/pkg/parquetquery"
)

// arrayColumnSuffix is the path suffix of the value columns of generic attributes. No other column has it,
// dedicated columns are scalar in vParquet4.
const arrayColumnSuffix = ".list.element"

// makeArrayIterFunc returns a makeIterFn that makes the iterators of array columns return all elements
// of a list in which at least one element passes the predicate.
func makeArrayIterFunc(makeIter makeIterFn) makeIterFn {
	return func(name string, predicate parquetquery.Predicate, selectAs string, moreOpts ...parquetquery.SyncIteratorOpt) parquetquery.Iterator {
		if strings.HasSuffix(name, arrayColumnSuffix) {
			moreOpts = append(slices.Clip(moreOpts), parquetquery.SyncIteratorOptExpandLists())
		}
		return makeIter(name, predicate, selectAs, moreOpts...)
	}
}
