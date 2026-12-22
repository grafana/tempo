package vparquet4

import (
	"slices"

	"github.com/grafana/tempo/v3/pkg/parquetquery"
)

// allArrayColumns are the value columns of the generic attributes. Fetch returns whole arrays from them.
// Dedicated columns are scalar in vParquet4.
var allArrayColumns = map[string]struct{}{
	columnPathResourceAttrString:        {},
	columnPathResourceAttrInt:           {},
	columnPathResourceAttrDouble:        {},
	columnPathResourceAttrBool:          {},
	columnPathInstrumentationAttrString: {},
	columnPathInstrumentationAttrInt:    {},
	columnPathInstrumentationAttrDouble: {},
	columnPathInstrumentationAttrBool:   {},
	columnPathSpanAttrString:            {},
	columnPathSpanAttrInt:               {},
	columnPathSpanAttrDouble:            {},
	columnPathSpanAttrBool:              {},
	columnPathEventAttrString:           {},
	columnPathEventAttrInt:              {},
	columnPathEventAttrDouble:           {},
	columnPathEventAttrBool:             {},
	columnPathLinkAttrString:            {},
	columnPathLinkAttrInt:               {},
	columnPathLinkAttrDouble:            {},
	columnPathLinkAttrBool:              {},
}

// makeArrayIterFunc returns a makeIterFn that makes the iterators of the given columns return all elements
// of a list in which at least one element passes the predicate.
func makeArrayIterFunc(makeIter makeIterFn, columns map[string]struct{}) makeIterFn {
	return func(name string, predicate parquetquery.Predicate, selectAs string, moreOpts ...parquetquery.SyncIteratorOpt) parquetquery.Iterator {
		if _, ok := columns[name]; ok {
			moreOpts = append(slices.Clip(moreOpts), parquetquery.SyncIteratorOptExpandLists())
		}
		return makeIter(name, predicate, selectAs, moreOpts...)
	}
}
