package vparquet5

import (
	"slices"

	"github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

// genericValueColumns are the value columns of the generic attributes of each scope.
var genericValueColumns = map[traceql.AttributeScope][]string{
	traceql.AttributeScopeResource:        {columnPathResourceAttrString, columnPathResourceAttrInt, columnPathResourceAttrDouble, columnPathResourceAttrBool},
	traceql.AttributeScopeInstrumentation: {columnPathInstrumentationAttrString, columnPathInstrumentationAttrInt, columnPathInstrumentationAttrDouble, columnPathInstrumentationAttrBool},
	traceql.AttributeScopeSpan:            {columnPathSpanAttrString, columnPathSpanAttrInt, columnPathSpanAttrDouble, columnPathSpanAttrBool},
	traceql.AttributeScopeEvent:           {columnPathEventAttrString, columnPathEventAttrInt, columnPathEventAttrDouble, columnPathEventAttrBool},
	traceql.AttributeScopeLink:            {columnPathLinkAttrString, columnPathLinkAttrInt, columnPathLinkAttrDouble, columnPathLinkAttrBool},
}

// dedicatedColumnScopes maps the scopes with dedicated columns.
var dedicatedColumnScopes = map[traceql.AttributeScope]backend.DedicatedColumnScope{
	traceql.AttributeScopeResource: backend.DedicatedColumnScopeResource,
	traceql.AttributeScopeSpan:     backend.DedicatedColumnScopeSpan,
	traceql.AttributeScopeEvent:    backend.DedicatedColumnScopeEvent,
}

// allArrayColumns are the value columns of all attributes, generic and dedicated. Fetch returns whole
// arrays from them. Spare dedicated columns that a block doesn't use are never read.
var allArrayColumns = func() map[string]struct{} {
	columns := map[string]struct{}{}
	for _, paths := range genericValueColumns {
		for _, path := range paths {
			columns[path] = struct{}{}
		}
	}
	for _, pathsByType := range DedicatedResourceColumnPaths {
		for _, paths := range pathsByType {
			for _, path := range paths {
				columns[path] = struct{}{}
			}
		}
	}
	return columns
}()

// hintedArrayColumns returns the value columns of the attributes of conditions with the FetchAllElements
// hint. FetchSpans returns whole arrays from them. A dedicated attribute can also have values of other
// types in the generic columns, so both are returned.
func hintedArrayColumns(conditions []traceql.Condition, dc backend.DedicatedColumns) map[string]struct{} {
	columns := map[string]struct{}{}
	for _, cond := range conditions {
		if !cond.FetchAllElements || cond.Attribute.Intrinsic != traceql.IntrinsicNone {
			continue
		}
		scopes := []traceql.AttributeScope{cond.Attribute.Scope}
		if cond.Attribute.Scope == traceql.AttributeScopeNone {
			// unscoped conditions are evaluated on spans and resources, see categorizeConditions
			scopes = []traceql.AttributeScope{traceql.AttributeScopeSpan, traceql.AttributeScopeResource}
		}
		for _, scope := range scopes {
			for _, path := range genericValueColumns[scope] {
				columns[path] = struct{}{}
			}
			if dedicatedScope, ok := dedicatedColumnScopes[scope]; ok {
				mapping := dedicatedColumnsToColumnMapping(dc, dedicatedScope)
				if col, ok := mapping.get(cond.Attribute.Name); ok {
					columns[col.ColumnPath] = struct{}{}
				}
			}
		}
	}
	return columns
}

// makeArrayIterFunc returns a makeIterFn that makes the iterators of the given columns return all elements
// of a list in which at least one element passes the predicate.
func makeArrayIterFunc(makeIter makeIterFn, columns map[string]struct{}) makeIterFn {
	if len(columns) == 0 {
		return makeIter
	}
	return func(name string, predicate parquetquery.Predicate, selectAs string, moreOpts ...parquetquery.SyncIteratorOpt) parquetquery.Iterator {
		if _, ok := columns[name]; ok {
			moreOpts = append(slices.Clip(moreOpts), parquetquery.SyncIteratorOptExpandLists())
		}
		return makeIter(name, predicate, selectAs, moreOpts...)
	}
}
