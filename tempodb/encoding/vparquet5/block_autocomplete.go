package vparquet5

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/grafana/tempo/v3/pkg/parquetquery"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/parquet-go/parquet-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type tagNameKey struct {
	name  string
	scope traceql.AttributeScope
}

type tagRequest struct {
	// applies to tag names and tag values. the conditions by which to return the filtered data
	conditions []traceql.Condition
	// scope requested. only used for tag names. A scope of None means all scopes.
	scope traceql.AttributeScope
	// tag requested.  only used for tag values. if populated then return tag values for this tag, otherwise return tag names.
	tag traceql.Attribute
	// existsTagName is a callback to check if a tag name has already been seen
	existsTagName func(key tagNameKey) bool
	// existsTagValue is a callback to check if a tag value has already been seen
	existsTagValue func(val traceql.Static) bool
}

func (r tagRequest) keysRequested(scope traceql.AttributeScope) bool {
	if r.tag != (traceql.Attribute{}) {
		return false
	}

	// none scope means return all scopes
	if r.scope == traceql.AttributeScopeNone {
		return true
	}

	if r.tag.Scope == traceql.AttributeScopeNone && (scope == traceql.AttributeScopeSpan || scope == traceql.AttributeScopeResource) {
		return r.scope == scope
	}

	return r.scope == scope
}

// totalConditions returns the total number of conditions across all groups.
func totalConditions(groups [][]traceql.Condition) int {
	n := 0
	for _, g := range groups {
		n += len(g)
	}
	return n
}

func (b *backendBlock) FetchTagNames(ctx context.Context, req traceql.FetchTagsRequest, cb traceql.FetchTagsCallback, mcb common.MetricsCallback, opts common.SearchOptions) error {
	ctx, span := tracer.Start(ctx, "parquet.backendBlock.FetchTagNames", trace.WithAttributes(
		attribute.String("blockID", b.meta.BlockID.String()),
		attribute.String("tenantID", b.meta.TenantID),
		attribute.Int64("blockSize", int64(b.meta.Size_)),
		attribute.Int("numConditionGroups", len(req.ConditionGroups)),
		attribute.Int("numConditions", totalConditions(req.ConditionGroups)),
	))
	defer span.End()

	if len(req.ConditionGroups) == 0 {
		return b.SearchTags(ctx, req.Scope, func(t string, scope traceql.AttributeScope) {
			cb(t, scope)
		}, mcb, opts)
	}

	for _, condGroup := range req.ConditionGroups {
		if err := checkConditions(condGroup); err != nil {
			return fmt.Errorf("conditions invalid: %w", err)
		}
		_, mingledConditions, err := categorizeConditions(condGroup)
		if err != nil {
			return err
		}
		// Last check. No conditions, use old path. It's much faster.
		if (len(req.ConditionGroups) == 1 && len(condGroup) < 1) || mingledConditions {
			return b.SearchTags(ctx, req.Scope, func(t string, scope traceql.AttributeScope) {
				cb(t, scope)
			}, mcb, opts)
		}
	}

	pf, rr, err := b.openForSearch(ctx, opts)
	if err != nil {
		return err
	}

	beforeIndexBytes := b.attributeIndexBytesRead()
	planner, err := b.openAttributeIndexPlanner(ctx, pf, opts)
	if err != nil {
		return fmt.Errorf("opening attribute index: %w", err)
	}

	// report metrics with defer to handle early exit
	defer func() { mcb(rr.BytesRead() + (b.attributeIndexBytesRead() - beforeIndexBytes)) }()

	// track sent tag names to avoid duplicates. this is a perf improvement
	sentKeys := make(map[tagNameKey]struct{})
	existsTagName := func(key tagNameKey) bool {
		_, ok := sentKeys[key]
		return ok
	}

	trs := make([]tagRequest, 0, len(req.ConditionGroups))
	for _, condGroup := range req.ConditionGroups {
		trs = append(trs, tagRequest{
			conditions:    condGroup,
			scope:         req.Scope,
			existsTagName: existsTagName,
		})
	}

	iters, err := autocompleteItersWithPlanner(ctx, trs, pf, opts, b.meta.DedicatedColumns, planner)
	if err != nil {
		return err
	}
	if iters == nil {
		if planner != nil {
			if planner.expReader != nil {
				return planner.expReader.searchTags(req.Scope, func(t string, scope traceql.AttributeScope) {
					cb(t, scope)
				}, opts)
			}
			if planner.reader != nil {
				return planner.reader.searchTags(req.Scope, func(t string, scope traceql.AttributeScope) {
					cb(t, scope)
				}, opts)
			}
		}
		return searchTags(ctx, req.Scope, func(t string, scope traceql.AttributeScope) {
			cb(t, scope)
		}, pf, b.meta.DedicatedColumns, opts)
	}

	defer closeIters(iters)

	for i, iter := range iters {
		for {
			res, err := iter.Next()
			if err != nil {
				return err
			}
			if res == nil {
				break
			}
			for _, oe := range res.OtherEntries {
				scope := oe.Value.(traceql.AttributeScope)
				key := tagNameKey{name: oe.Key, scope: scope}
				sentKeys[key] = struct{}{}
				if cb(oe.Key, scope) {
					return nil // We have enough values
				}
			}
		}
		iter.Close()
		iters[i] = nil
	}

	tagNamesForSpecialColumns(req.Scope, pf, b.meta.DedicatedColumns, cb)
	return nil
}

func tagNamesForSpecialColumns(scope traceql.AttributeScope, pf *parquet.File, dcs backend.DedicatedColumns, cb traceql.FetchTagsCallback) {
	// currently just seeing if any row groups have values. future improvements:
	// - only check those row groups that otherwise have a match in the iterators above
	// - use rep/def levels to determine if a value exists at a row w/o actually testing values.
	//   atm i believe this requires reading the pages themselves b/c the rep/def lvls come w/ the page
	hasValues := func(path string, pf *parquet.File) bool {
		idx, _, _ := parquetquery.GetColumnIndexByPath(pf, path)
		md := pf.Metadata()
		for _, rg := range md.RowGroups {
			col := rg.Columns[idx]
			if col.MetaData.NumValues-col.MetaData.Statistics.NullCount > 0 {
				return true
			}
		}

		return false
	}

	// add all well known columns that have values
	for name, entry := range wellKnownColumnLookups {
		if entry.level != scope && scope != traceql.AttributeScopeNone {
			continue
		}

		if hasValues(entry.columnPath, pf) {
			if cb(name, entry.level) {
				return
			}
		}
	}

	// add all span dedicated columns that have values
	if scope == traceql.AttributeScopeNone || scope == traceql.AttributeScopeSpan {
		dedCols := dedicatedColumnsToColumnMapping(dcs, backend.DedicatedColumnScopeSpan)
		for name, col := range dedCols.mapping {
			if hasValues(col.ColumnPath, pf) {
				if cb(name, traceql.AttributeScopeSpan) {
					return
				}
			}
		}
	}

	// add all resource dedicated columns that have values
	if scope == traceql.AttributeScopeNone || scope == traceql.AttributeScopeResource {
		dedCols := dedicatedColumnsToColumnMapping(dcs, backend.DedicatedColumnScopeResource)
		for name, col := range dedCols.mapping {
			if hasValues(col.ColumnPath, pf) {
				if cb(name, traceql.AttributeScopeResource) {
					return
				}
			}
		}
	}

	// add all event dedicated columns that have values
	if scope == traceql.AttributeScopeNone || scope == traceql.AttributeScopeEvent {
		dedCols := dedicatedColumnsToColumnMapping(dcs, backend.DedicatedColumnScopeEvent)
		for name, col := range dedCols.mapping {
			if hasValues(col.ColumnPath, pf) {
				if cb(name, traceql.AttributeScopeEvent) {
					return
				}
			}
		}
	}
}

func (b *backendBlock) FetchTagValues(ctx context.Context, req traceql.FetchTagValuesRequest, cb traceql.FetchTagValuesCallback, mcb common.MetricsCallback, opts common.SearchOptions) error {
	ctx, span := tracer.Start(ctx, "parquet.backendBlock.FetchTagValues", trace.WithAttributes(
		attribute.String("blockID", b.meta.BlockID.String()),
		attribute.String("tenantID", b.meta.TenantID),
		attribute.Int64("blockSize", int64(b.meta.Size_)),
		attribute.Int("numConditionGroups", len(req.ConditionGroups)),
		attribute.Int("numConditions", totalConditions(req.ConditionGroups)),
		attribute.String("tagName", req.TagName.String()),
	))
	defer span.End()

	if len(req.ConditionGroups) == 0 {
		return b.SearchTagValuesV2(ctx, req.TagName, common.TagValuesCallbackV2(cb), mcb, opts)
	}

	for _, condGroup := range req.ConditionGroups {
		if err := checkConditions(condGroup); err != nil {
			return fmt.Errorf("conditions invalid: %w", err)
		}
		_, mingledConditions, err := categorizeConditions(condGroup)
		if err != nil {
			return err
		}
		// Last check. No conditions, use old path. It's much faster.
		// <= 1 because we always have an OpNone condition for the tag name
		if (len(req.ConditionGroups) == 1 && len(condGroup) <= 1) || mingledConditions {
			return b.SearchTagValuesV2(ctx, req.TagName, common.TagValuesCallbackV2(cb), mcb, opts)
		}
	}

	pf, rr, err := b.openForSearch(ctx, opts)
	if err != nil {
		return err
	}

	beforeIndexBytes := b.attributeIndexBytesRead()
	planner, err := b.openAttributeIndexPlanner(ctx, pf, opts)
	if err != nil {
		return fmt.Errorf("opening attribute index: %w", err)
	}

	// report metrics with defer to handle early exit
	defer func() { mcb(rr.BytesRead() + (b.attributeIndexBytesRead() - beforeIndexBytes)) }()

	// track sent tag values to avoid duplicates. this is a perf improvement
	sentVals := make(map[traceql.StaticMapKey]struct{})
	existsTagValue := func(val traceql.Static) bool {
		mk := val.MapKey()
		_, ok := sentVals[mk]
		return ok
	}

	trs := make([]tagRequest, 0, len(req.ConditionGroups))
	for _, condGroup := range req.ConditionGroups {
		trs = append(trs, tagRequest{
			conditions:     condGroup,
			tag:            req.TagName,
			existsTagValue: existsTagValue,
		})
	}

	iters, err := autocompleteItersWithPlanner(ctx, trs, pf, opts, b.meta.DedicatedColumns, planner)
	if err != nil {
		return err
	}
	if iters == nil {
		if planner != nil && req.TagName.Intrinsic == traceql.IntrinsicNone && nonTraceQLAttributes[req.TagName.Name] == "" {
			var idxErr error
			if planner.expReader != nil {
				idxErr = planner.expReader.searchTagValues(ctx, req.TagName, common.TagValuesCallbackV2(cb), opts)
			} else if planner.reader != nil {
				_, idxErr = planner.reader.searchTagValues(ctx, req.TagName, common.TagValuesCallbackV2(cb), opts)
			}
			if idxErr == nil {
				return nil
			}
			if !errors.Is(idxErr, errAttributeIndexRunSkipped) && !errors.Is(idxErr, errExpIndexRunSkipped) {
				return idxErr
			}
		}
		return searchTagValues(ctx, req.TagName, common.TagValuesCallbackV2(cb), pf, b.meta.DedicatedColumns, opts)
	}

	defer closeIters(iters)

	for i, iter := range iters {
		for {
			res, err := iter.Next()
			if err != nil {
				return err
			}
			if res == nil {
				break
			}
			for _, oe := range res.OtherEntries {
				v := oe.Value.(traceql.Static)
				sentVals[v.MapKey()] = struct{}{}
				if cb(v) {
					return nil // We have enough values
				}
			}
		}
		iter.Close()
		iters[i] = nil
	}

	return nil
}

// autocompleteIters builds an iterator per request, or returns nil if any request has none.
// The caller then falls back to the unfiltered search.
func autocompleteIters(ctx context.Context, trs []tagRequest, pf *parquet.File, opts common.SearchOptions, dc backend.DedicatedColumns) ([]parquetquery.Iterator, error) {
	return autocompleteItersWithPlanner(ctx, trs, pf, opts, dc, nil)
}

func autocompleteItersWithPlanner(ctx context.Context, trs []tagRequest, pf *parquet.File, opts common.SearchOptions, dc backend.DedicatedColumns, planner *attributeIndexPlanner) ([]parquetquery.Iterator, error) {
	iters := make([]parquetquery.Iterator, 0, len(trs))
	for _, tr := range trs {
		iter, err := autocompleteIter(ctx, tr, pf, opts, dc, planner)
		if err != nil {
			closeIters(iters)
			return nil, fmt.Errorf("creating fetch iter: %w", err)
		}
		if iter == nil {
			closeIters(iters)
			return nil, nil
		}
		iters = append(iters, iter)
	}
	return iters, nil
}

// closeIters closes the iterators that aren't closed yet.
func closeIters(iters []parquetquery.Iterator) {
	for _, iter := range iters {
		if iter != nil {
			iter.Close()
		}
	}
}

// autocompleteIter creates an iterator that will collect values for a given attribute/tag.
func autocompleteIter(ctx context.Context, tr tagRequest, pf *parquet.File, opts common.SearchOptions, dc backend.DedicatedColumns, planner *attributeIndexPlanner) (parquetquery.Iterator, error) {
	// categorizeConditions conditions into span-level or resource-level
	catConditions, _, err := categorizeConditions(tr.conditions)
	if err != nil {
		return nil, err
	}

	rgs := rowGroupsFromFile(pf, opts)
	makeIter := makeIterFunc(ctx, rgs, pf)
	makeNilIter := makeNilIterFunc(ctx, rgs, pf)

	var currentIter parquetquery.Iterator

	if len(catConditions.event) > 0 || tr.keysRequested(traceql.AttributeScopeEvent) {
		currentIter, err = createDistinctEventIterator(makeIter, makeNilIter, tr, currentIter, catConditions.event, dc, planner)
		if err != nil {
			return nil, fmt.Errorf("creating event iterator: %w", err)
		}
	}

	if len(catConditions.link) > 0 || tr.keysRequested(traceql.AttributeScopeLink) {
		currentIter, err = createDistinctLinkIterator(makeIter, makeNilIter, tr, currentIter, catConditions.link, planner)
		if err != nil {
			return nil, fmt.Errorf("creating link iterator: %w", err)
		}
	}

	if len(catConditions.span) > 0 || tr.keysRequested(traceql.AttributeScopeSpan) {
		currentIter, err = createDistinctSpanIterator(makeIter, makeNilIter, tr, currentIter, catConditions.span, dc, planner)
		if err != nil {
			return nil, fmt.Errorf("creating span iterator: %w", err)
		}
	}

	if len(catConditions.instrumentation) > 0 || tr.keysRequested(traceql.AttributeScopeInstrumentation) {
		currentIter, err = createDistinctScopeIterator(makeIter, makeNilIter, tr, currentIter, catConditions.instrumentation, planner)
		if err != nil {
			return nil, fmt.Errorf("creating instrumentation iterator: %w", err)
		}
	}

	if len(catConditions.resource) > 0 || tr.keysRequested(traceql.AttributeScopeResource) {
		currentIter, err = createDistinctResourceIterator(makeIter, makeNilIter, tr, currentIter, catConditions.resource, dc, planner)
		if err != nil {
			return nil, fmt.Errorf("creating resource iterator: %w", err)
		}
	}

	if len(catConditions.trace) > 0 {
		currentIter, err = createDistinctTraceIterator(makeIter, tr, currentIter, catConditions.trace)
		if err != nil {
			return nil, fmt.Errorf("creating trace iterator: %w", err)
		}
	}

	return currentIter, nil
}

func createDistinctEventIterator(
	makeIter, makeNilIter makeIterFn,
	tr tagRequest,
	primaryIter parquetquery.Iterator,
	conditions []traceql.Condition,
	dedicatedColumns backend.DedicatedColumns,
	planner *attributeIndexPlanner,
) (parquetquery.Iterator, error) {
	var (
		columnSelectAs    = map[string]string{}
		columnPredicates  = map[string][]parquetquery.Predicate{}
		iters             []parquetquery.Iterator
		genericConditions []traceql.Condition
		columnMapping     = dedicatedColumnsToColumnMapping(dedicatedColumns, backend.DedicatedColumnScopeEvent)
	)

	addSelectAs := func(attr traceql.Attribute, columnPath string, selectAs string) {
		if attr == tr.tag {
			columnSelectAs[columnPath] = selectAs
		} else {
			columnSelectAs[columnPath] = "" // Don't select, just filter
		}
	}

	addPredicate := func(columnPath string, p parquetquery.Predicate) {
		columnPredicates[columnPath] = append(columnPredicates[columnPath], p)
	}

	for _, cond := range conditions {
		// Intrinsic?
		if cond.Attribute.Intrinsic == traceql.IntrinsicEventName {
			pred, err := createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			selectAs := ""
			if tr.tag == cond.Attribute {
				selectAs = ColumnPathEventName
			}
			iters = append(iters, makeIter(ColumnPathEventName, pred, selectAs))
			continue
		}

		// Attributes stored in dedicated columns
		if c, ok := columnMapping.get(cond.Attribute.Name); ok {
			iter, err := createDistinctDedicatedIterator(makeIter, makeNilIter, tr, cond, cond.Attribute == tr.tag, c.ColumnPath,
				DefinitionLevelResourceSpansILSSpanEvent, DefinitionLevelResourceSpansILSSpanEventAttrs, columnPathEventAttrKey, columnPathEventAttrString, columnPathEventAttrInt, columnPathEventAttrDouble, columnPathEventAttrBool, planner)
			if err != nil {
				return nil, fmt.Errorf("creating dedicated column iterator: %w", err)
			}
			if iter != nil {
				iters = append(iters, iter)
				continue
			}

			// Compatible type?
			typ, _ := c.Type.ToStaticType()
			if isMatchingColumnType(typ, operandType(cond.Operands)) {
				pred, err := createPredicate(cond.Op, cond.Operands)
				if err != nil {
					return nil, fmt.Errorf("creating predicate: %w", err)
				}
				addPredicate(c.ColumnPath, pred)
				addSelectAs(cond.Attribute, c.ColumnPath, cond.Attribute.Name)
				continue
			}
		}

		// generic attr does not exist?
		if cond.Op == traceql.OpNotExists {
			pred := parquetquery.NewIncludeNilStringEqualPredicate([]byte(cond.Attribute.Name))
			iters = append(iters, makeNilIter(columnPathEventAttrKey, pred, "")) // don't select just filter nils
			continue
		}

		// Else: generic attribute lookup
		genericConditions = append(genericConditions, cond)
	}

	for columnPath, predicates := range columnPredicates {
		iters = append(iters, makeIter(columnPath, orIfNeeded(predicates), columnSelectAs[columnPath]))
	}

	attrIter, err := createDistinctAttributeIterator(makeIter, tr, genericConditions, DefinitionLevelResourceSpansILSSpanEventAttrs,
		columnPathEventAttrKey, columnPathEventAttrString, columnPathEventAttrInt, columnPathEventAttrDouble, columnPathEventAttrBool, planner)
	if err != nil {
		return nil, fmt.Errorf("creating event attribute iterator: %w", err)
	}

	// if no intrinsics and no primary then we can just return the attribute iterator
	if len(iters) == 0 && primaryIter == nil {
		return attrIter, nil
	}

	if attrIter != nil {
		iters = append(iters, attrIter)
	}

	if primaryIter != nil {
		iters = append(iters, primaryIter)
	}

	eventCol := newDistinctValueCollector(mapEventAttr, "event")

	return parquetquery.NewJoinIterator(DefinitionLevelResourceSpansILSSpanEvent, iters, eventCol), nil
}

func createDistinctLinkIterator(
	makeIter, makeNilIter makeIterFn,
	tr tagRequest,
	primaryIter parquetquery.Iterator,
	conditions []traceql.Condition,
	planner *attributeIndexPlanner,
) (parquetquery.Iterator, error) {
	var (
		iters             []parquetquery.Iterator
		genericConditions []traceql.Condition
	)

	for _, cond := range conditions {
		// Intrinsic?
		switch cond.Attribute.Intrinsic {
		case traceql.IntrinsicLinkTraceID:
			pred, err := createBytesPredicate(cond.Op, cond.Operands, false)
			if err != nil {
				return nil, err
			}
			iters = append(iters, makeIter(columnPathLinkTraceID, pred, "")) // don't select just filter
			continue
		case traceql.IntrinsicLinkSpanID:
			pred, err := createBytesPredicate(cond.Op, cond.Operands, false)
			if err != nil {
				return nil, err
			}
			iters = append(iters, makeIter(columnPathLinkSpanID, pred, "")) // don't select just filter
			continue
		}

		if len(cond.Operands) == 0 && cond.Op == traceql.OpNotExists {
			pred := parquetquery.NewIncludeNilStringEqualPredicate([]byte(cond.Attribute.Name))
			iters = append(iters, makeNilIter(columnPathLinkAttrKey, pred, "")) // don't select just filter nils
			continue
		}

		// Else: generic attribute lookup
		genericConditions = append(genericConditions, cond)
	}

	attrIter, err := createDistinctAttributeIterator(makeIter, tr, genericConditions, DefinitionLevelResourceSpansILSSpanLinkAttrs,
		columnPathLinkAttrKey, columnPathLinkAttrString, columnPathLinkAttrInt, columnPathLinkAttrDouble, columnPathLinkAttrBool, planner)
	if err != nil {
		return nil, fmt.Errorf("creating link attribute iterator: %w", err)
	}

	// if no intrinsics and no events then we can just return the attribute iterator
	if len(iters) == 0 && primaryIter == nil {
		return attrIter, nil
	}

	if attrIter != nil {
		iters = append(iters, attrIter)
	}

	if primaryIter != nil {
		iters = append(iters, primaryIter)
	}

	linkCol := newDistinctValueCollector(mapLinkAttr, "link")

	return parquetquery.NewJoinIterator(DefinitionLevelResourceSpansILSSpanEvent, iters, linkCol), nil
}

// createSpanIterator iterates through all span-level columns, groups them into rows representing
// one span each.  Spans are returned that match any of the given conditions.
func createDistinctSpanIterator(
	makeIter, makeNilIter makeIterFn,
	tr tagRequest,
	primaryIter parquetquery.Iterator,
	conditions []traceql.Condition,
	dedicatedColumns backend.DedicatedColumns,
	planner *attributeIndexPlanner,
) (parquetquery.Iterator, error) {
	var (
		columnSelectAs    = map[string]string{}
		columnPredicates  = map[string][]parquetquery.Predicate{}
		iters             []parquetquery.Iterator
		genericConditions []traceql.Condition
		columnMapping     = dedicatedColumnsToColumnMapping(dedicatedColumns, backend.DedicatedColumnScopeSpan)
	)

	// TODO: Potentially problematic when wanted attribute is also part of a condition
	//     e.g. { span.foo =~ ".*" && span.foo = }
	addSelectAs := func(attr traceql.Attribute, columnPath string, selectAs string) {
		if attr == tr.tag || (attr.Name == tr.tag.Name && tr.tag.Scope == traceql.AttributeScopeNone) {
			columnSelectAs[columnPath] = selectAs
		} else {
			columnSelectAs[columnPath] = "" // Don't select, just filter
		}
	}

	addPredicate := func(columnPath string, p parquetquery.Predicate) {
		columnPredicates[columnPath] = append(columnPredicates[columnPath], p)
	}

	for _, cond := range conditions {
		// Intrinsic?
		switch cond.Attribute.Intrinsic {

		case traceql.IntrinsicSpanID:
			pred, err := createBytesPredicate(cond.Op, cond.Operands, true)
			if err != nil {
				return nil, err
			}
			addPredicate(columnPathSpanID, pred)
			addSelectAs(cond.Attribute, columnPathSpanID, columnPathSpanID)
			continue

		case traceql.IntrinsicSpanStartTime:
			// Not supported in TraceQL, nothing to fetch
			continue

		case traceql.IntrinsicName:
			pred, err := createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			addPredicate(ColumnPathSpanName, pred)
			addSelectAs(cond.Attribute, ColumnPathSpanName, ColumnPathSpanName)
			continue

		case traceql.IntrinsicKind:
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			addPredicate(columnPathSpanKind, pred)
			addSelectAs(cond.Attribute, columnPathSpanKind, columnPathSpanKind)
			continue

		case traceql.IntrinsicDuration:
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			addPredicate(columnPathSpanDuration, pred)
			addSelectAs(cond.Attribute, columnPathSpanDuration, columnPathSpanDuration)
			continue

		case traceql.IntrinsicStatus:
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			addPredicate(columnPathSpanStatusCode, pred)
			addSelectAs(cond.Attribute, columnPathSpanStatusCode, columnPathSpanStatusCode)
			continue

		case traceql.IntrinsicStatusMessage:
			pred, err := createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			addPredicate(columnPathSpanStatusMessage, pred)
			addSelectAs(cond.Attribute, columnPathSpanStatusMessage, columnPathSpanStatusMessage)
			continue

		case traceql.IntrinsicNestedSetLeft:
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			addPredicate(columnPathSpanNestedSetLeft, pred)
			addSelectAs(cond.Attribute, columnPathSpanNestedSetLeft, columnPathSpanNestedSetLeft)
			continue

		case traceql.IntrinsicNestedSetRight:
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			addPredicate(columnPathSpanNestedSetRight, pred)
			addSelectAs(cond.Attribute, columnPathSpanNestedSetRight, columnPathSpanNestedSetRight)
			continue

		case traceql.IntrinsicNestedSetParent:
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			addPredicate(columnPathSpanParentID, pred)
			addSelectAs(cond.Attribute, columnPathSpanParentID, columnPathSpanParentID)
			continue

		case traceql.IntrinsicChildCount:
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			addPredicate(columnPathSpanChildCount, pred)
			addSelectAs(cond.Attribute, columnPathSpanChildCount, columnPathSpanChildCount)
			continue

		// TODO: Support structural operators
		case traceql.IntrinsicStructuralDescendant,
			traceql.IntrinsicStructuralChild,
			traceql.IntrinsicStructuralSibling:
			continue
		}

		// Attributes stored in dedicated columns
		if c, ok := columnMapping.get(cond.Attribute.Name); ok {
			iter, err := createDistinctDedicatedIterator(makeIter, makeNilIter, tr, cond, isTagAttribute(tr, cond.Attribute), c.ColumnPath,
				DefinitionLevelResourceSpansILSSpan, DefinitionLevelResourceSpansILSSpanAttrs, columnPathSpanAttrKey, columnPathSpanAttrString, columnPathSpanAttrInt, columnPathSpanAttrDouble, columnPathSpanAttrBool, planner)
			if err != nil {
				return nil, fmt.Errorf("creating dedicated column iterator: %w", err)
			}
			if iter != nil {
				iters = append(iters, iter)
				continue
			}

			// Compatible type?
			typ, _ := c.Type.ToStaticType()
			if isMatchingColumnType(typ, operandType(cond.Operands)) {
				pred, err := createPredicate(cond.Op, cond.Operands)
				if err != nil {
					return nil, fmt.Errorf("creating predicate: %w", err)
				}
				addPredicate(c.ColumnPath, pred)
				addSelectAs(cond.Attribute, c.ColumnPath, cond.Attribute.Name)
				continue
			}
		}

		// = nil ?
		if cond.Op == traceql.OpNotExists {
			pred := parquetquery.NewIncludeNilStringEqualPredicate([]byte(cond.Attribute.Name))
			iters = append(iters, makeNilIter(columnPathSpanAttrKey, pred, "")) // don't select just filter nils
			continue
		}

		// Else: generic attribute lookup
		genericConditions = append(genericConditions, cond)
	}

	for columnPath, predicates := range columnPredicates {
		iters = append(iters, makeIter(columnPath, orIfNeeded(predicates), columnSelectAs[columnPath]))
	}

	attrIter, err := createDistinctAttributeIterator(makeIter, tr, genericConditions, DefinitionLevelResourceSpansILSSpanAttrs,
		columnPathSpanAttrKey, columnPathSpanAttrString, columnPathSpanAttrInt, columnPathSpanAttrDouble, columnPathSpanAttrBool, planner)
	if err != nil {
		return nil, fmt.Errorf("creating span attribute iterator: %w", err)
	}

	if len(iters) == 0 && primaryIter == nil {
		// If no special+intrinsic+dedicated columns + events/links are being searched,
		// we can iterate over the generic attributes directly.
		return attrIter, nil
	}

	if attrIter != nil {
		iters = append(iters, attrIter)
	}

	if primaryIter != nil {
		iters = append(iters, primaryIter)
	}

	spanCol := newDistinctValueCollector(mapSpanAttr, "span")

	// Left join here means the span id/start/end iterators + 1 are required,
	// and all other conditions are optional. Whatever matches is returned.
	return parquetquery.NewJoinIterator(DefinitionLevelResourceSpansILSSpan, iters, spanCol), nil
}

func createDistinctAttributeIterator(
	makeIter makeIterFn,
	tr tagRequest,
	conditions []traceql.Condition,
	definitionLevel int,
	keyPath, strPath, intPath, floatPath, boolPath string,
	planner *attributeIndexPlanner,
) (parquetquery.Iterator, error) {
	var (
		attrKeys                                               []string
		attrStringPreds, attrIntPreds, attrFltPreds, boolPreds []parquetquery.Predicate
		iters                                                  []parquetquery.Iterator
	)

	selectAs := func(key string, attr traceql.Attribute) string {
		if tr.tag == attr || (attr.Name == tr.tag.Name && tr.tag.Scope == traceql.AttributeScopeNone) {
			return key
		}
		return ""
	}

	for _, cond := range conditions {
		if cond.Op == traceql.OpNone {
			// This means we have to scan all values, we don't know what type to expect
			if tr.tag == cond.Attribute || (cond.Attribute.Name == tr.tag.Name && tr.tag.Scope == traceql.AttributeScopeNone) {
				// If it's not the tag we're looking for, we can skip it
				attrKeys = append(attrKeys, cond.Attribute.Name)
				attrStringPreds = append(attrStringPreds, nil)
				attrIntPreds = append(attrIntPreds, nil)
				attrFltPreds = append(attrFltPreds, nil)
				boolPreds = append(boolPreds, nil)
			}
			continue
		}
		if cond.Op == traceql.OpExists {
			// This means we have to scan all values, we don't know what type to expect
			// But we can skip nils
			if tr.tag == cond.Attribute || (cond.Attribute.Name == tr.tag.Name && tr.tag.Scope == traceql.AttributeScopeNone) {
				// If it's not the tag we're looking for, we can skip it
				attrKeys = append(attrKeys, cond.Attribute.Name)
				attrStringPreds = append(attrStringPreds, parquetquery.NewSkipNilsPredicate())
				attrIntPreds = append(attrIntPreds, parquetquery.NewSkipNilsPredicate())
				attrFltPreds = append(attrFltPreds, parquetquery.NewSkipNilsPredicate())
				boolPreds = append(boolPreds, parquetquery.NewSkipNilsPredicate())
			}
			continue
		}

		var (
			valPath string
			valCol  string
			vt      attributeIndexValueType
			pred    parquetquery.Predicate
			err     error
		)

		switch cond.Operands[0].Type {
		case traceql.TypeString, traceql.TypeStringArray:
			pred, err = createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, fmt.Errorf("creating attribute predicate: %w", err)
			}
			valPath = strPath
			valCol = "string"
			vt = attributeIndexString

		case traceql.TypeInt, traceql.TypeIntArray:
			pred, err = createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, fmt.Errorf("creating attribute predicate: %w", err)
			}
			valPath = intPath
			valCol = "int"
			vt = attributeIndexInt

		case traceql.TypeFloat, traceql.TypeFloatArray:
			pred, err = createFloatPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, fmt.Errorf("creating attribute predicate: %w", err)
			}
			valPath = floatPath
			valCol = "float"
			vt = attributeIndexDouble

		case traceql.TypeBoolean, traceql.TypeBooleanArray:
			pred, err = createBoolPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, fmt.Errorf("creating attribute predicate: %w", err)
			}
			valPath = boolPath
			valCol = "bool"
			vt = attributeIndexBool
		default:
			// Generic attributes don't support special types (e.g. duration, status, kind)
			// If we get here, it means we're trying to search for a special type in a generic attribute
			// e.g. { span.foo = 1s }
			// This is not supported. Condition will be ignored.
			continue
		}

		if planner != nil {
			idxIter, ok, err := planner.planDistinctCondition(
				cond.Attribute.Name, vt, pred, definitionLevel,
				keyPath, valPath,
				selectAs("key", cond.Attribute), selectAs(valCol, cond.Attribute),
			)
			if err != nil {
				return nil, err
			}
			if ok {
				iters = append(iters, idxIter)
				continue
			}
		}

		keyIter := makeIter(keyPath, parquetquery.NewStringInPredicate([]string{cond.Attribute.Name}), selectAs("key", cond.Attribute))
		valIter := makeIter(valPath, pred, selectAs(valCol, cond.Attribute))
		iters = append(iters, parquetquery.NewJoinIterator(definitionLevel, []parquetquery.Iterator{keyIter, valIter}, nil))
	}

	numTypes := 0
	var strPred, intPred, fltPred, boolPred parquetquery.Predicate
	if len(attrStringPreds) > 0 {
		numTypes++
		strPred = orIfNeeded(attrStringPreds)
	}
	if len(attrIntPreds) > 0 {
		numTypes++
		intPred = orIfNeeded(attrIntPreds)
	}
	if len(attrFltPreds) > 0 {
		numTypes++
		fltPred = orIfNeeded(attrFltPreds)
	}
	if len(boolPreds) > 0 {
		numTypes++
		boolPred = orIfNeeded(boolPreds)
	}

	scope := scopeFromDefinitionLevel(definitionLevel, keyPath)
	if numTypes > 0 || len(iters) > 0 || tr.keysRequested(scope) {
		if numTypes > 0 {
			collector := newDistinctAttrCollector(scope, false, tr.existsTagName, tr.existsTagValue)
			var tagIter parquetquery.Iterator
			var usedIndex bool
			if planner != nil {
				var err error
				tagIter, usedIndex, err = planner.planAttributeIterator(
					attrKeys,
					strPred, intPred, fltPred, boolPred,
					len(attrStringPreds) > 0, len(attrIntPreds) > 0, len(attrFltPreds) > 0, len(boolPreds) > 0,
					false,
					definitionLevel,
					keyPath, strPath, intPath, floatPath, boolPath,
					collector, nil,
				)
				if err != nil {
					return nil, err
				}
			}
			if !usedIndex {
				var valueIters []parquetquery.Iterator
				if len(attrStringPreds) > 0 {
					valueIters = append(valueIters, makeIter(strPath, strPred, "string"))
				}
				if len(attrIntPreds) > 0 {
					valueIters = append(valueIters, makeIter(intPath, intPred, "int"))
				}
				if len(attrFltPreds) > 0 {
					valueIters = append(valueIters, makeIter(floatPath, fltPred, "float"))
				}
				if len(boolPreds) > 0 {
					valueIters = append(valueIters, makeIter(boolPath, boolPred, "bool"))
				}
				var err error
				tagIter, err = parquetquery.NewLeftJoinIterator(
					definitionLevel,
					[]parquetquery.Iterator{makeIter(keyPath, parquetquery.NewStringInPredicate(attrKeys), "key")},
					valueIters,
					collector,
				)
				if err != nil {
					return nil, fmt.Errorf("creating left join iterator: %w", err)
				}
			}
			iters = append(iters, tagIter)
		}

		if tr.keysRequested(scope) {
			return keyNameIterator(makeIter, tr, definitionLevel, keyPath, iters)
		}

		return parquetquery.NewJoinIterator(
			oneLevelUp(definitionLevel),
			iters,
			nil,
		), nil
	}

	return nil, nil
}

// isTagAttribute reports whether a is the looked-up tag, which an unscoped tag matches in span and resource scope.
func isTagAttribute(tr tagRequest, a traceql.Attribute) bool {
	return a == tr.tag || (a.Name == tr.tag.Name && tr.tag.Scope == traceql.AttributeScopeNone)
}

// createDistinctDedicatedIterator also reads generic attributes for select, != nil and = nil, because values of another type than the dedicated column are written there.
func createDistinctDedicatedIterator(makeIter, makeNilIter makeIterFn, tr tagRequest, cond traceql.Condition, isTag bool, columnPath string,
	definitionLevel, attrDefinitionLevel int, keyPath, strPath, intPath, floatPath, boolPath string,
	planner *attributeIndexPlanner,
) (parquetquery.Iterator, error) {
	selectAs := ""
	if isTag {
		selectAs = cond.Attribute.Name
	}

	if planner != nil && planner.isCleanDedicatedKey(keyPath, cond.Attribute.Name) {
		switch cond.Op {
		case traceql.OpNone:
			if !isTag {
				return makeIter(columnPath, nil, ""), nil
			}
			return makeIter(columnPath, nil, selectAs), nil
		case traceql.OpExists:
			return makeIter(columnPath, &parquetquery.SkipNilsPredicate{}, selectAs), nil
		case traceql.OpNotExists:
			return newDefinedAtLevelIterator(makeIter(columnPath, parquetquery.NewNilValuePredicate(), selectAs), definitionLevel), nil
		default:
			return nil, nil
		}
	}

	var dedicatedIter parquetquery.Iterator
	switch cond.Op {
	case traceql.OpNone:
		if !isTag {
			return makeIter(columnPath, nil, ""), nil
		}
		dedicatedIter = makeIter(columnPath, nil, selectAs)
	case traceql.OpExists:
		dedicatedIter = makeIter(columnPath, &parquetquery.SkipNilsPredicate{}, selectAs)
	case traceql.OpNotExists:
		return parquetquery.NewJoinIterator(definitionLevel, []parquetquery.Iterator{
			makeIter(columnPath, parquetquery.NewNilValuePredicate(), selectAs),
			makeNilIter(keyPath, parquetquery.NewIncludeNilStringEqualPredicate([]byte(cond.Attribute.Name)), ""),
		}, nil), nil
	default:
		return nil, nil
	}

	// Only the looked-up tag needs generic values, other conditions only filter.
	var genericIter parquetquery.Iterator
	if isTag {
		var err error
		genericIter, err = createDistinctAttributeIterator(makeIter, tr, []traceql.Condition{cond}, attrDefinitionLevel, keyPath, strPath, intPath, floatPath, boolPath, planner)
		if err != nil {
			return nil, err
		}
	} else {
		var usedIndex bool
		if planner != nil {
			var err error
			genericIter, usedIndex, err = planner.planGenericKeyExists(cond.Attribute.Name, attrDefinitionLevel, keyPath)
			if err != nil {
				return nil, err
			}
		}
		if !usedIndex {
			genericIter = makeIter(keyPath, parquetquery.NewStringInPredicate([]string{cond.Attribute.Name}), "")
		}
	}
	return parquetquery.NewUnionIterator(definitionLevel, []parquetquery.Iterator{
		dedicatedIter,
		// Only rows with a nil dedicated column can hold the value in generic attributes, so the rest are skipped.
		parquetquery.NewJoinIterator(definitionLevel, []parquetquery.Iterator{
			makeIter(columnPath, parquetquery.NewNilValuePredicate(), ""),
			genericIter,
		}, nil),
	}, nil), nil
}

func keyNameIterator(makeIter makeIterFn, tr tagRequest, definitionLevel int, keyPath string, attrIters []parquetquery.Iterator) (parquetquery.Iterator, error) {
	scope := scopeFromDefinitionLevel(definitionLevel, keyPath)
	if len(attrIters) == 0 {
		return parquetquery.NewJoinIterator(
			oneLevelUp(definitionLevel),
			[]parquetquery.Iterator{makeIter(keyPath, nil, "key")},
			newDistinctAttrCollector(scope, true, tr.existsTagName, tr.existsTagValue),
		), nil
	}

	return parquetquery.NewLeftJoinIterator(
		oneLevelUp(definitionLevel),
		attrIters,
		[]parquetquery.Iterator{makeIter(keyPath, nil, "key")},
		newDistinctAttrCollector(scope, true, tr.existsTagName, tr.existsTagValue),
	)
}

func oneLevelUp(definitionLevel int) int {
	switch definitionLevel {
	case DefinitionLevelResourceSpansILSSpanAttrs:
		return DefinitionLevelResourceSpansILSSpan
	case DefinitionLevelResourceAttrs:
		return DefinitionLevelResourceSpans
	case DefinitionLevelResourceSpansILSSpanEventAttrs: // should cover links as well
		return DefinitionLevelResourceSpansILSSpanEvent

	}
	return definitionLevel
}

func createDistinctScopeIterator(
	makeIter, makeNilIter makeIterFn,
	tr tagRequest,
	primaryIter parquetquery.Iterator,
	conditions []traceql.Condition,
	planner *attributeIndexPlanner,
) (parquetquery.Iterator, error) {
	var (
		iters             []parquetquery.Iterator
		genericConditions []traceql.Condition
	)

	for _, cond := range conditions {
		// Intrinsic?
		switch cond.Attribute.Intrinsic {
		case traceql.IntrinsicInstrumentationName:
			pred, err := createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			selectAs := ""
			if tr.tag == cond.Attribute {
				selectAs = columnPathInstrumentationName
			}
			iters = append(iters, makeIter(columnPathInstrumentationName, pred, selectAs))
			continue
		case traceql.IntrinsicInstrumentationVersion:
			pred, err := createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			selectAs := ""
			if tr.tag == cond.Attribute {
				selectAs = columnPathInstrumentationVersion
			}
			iters = append(iters, makeIter(columnPathInstrumentationVersion, pred, selectAs))
			continue
		}

		if cond.Op == traceql.OpNotExists {
			pred := parquetquery.NewIncludeNilStringEqualPredicate([]byte(cond.Attribute.Name))
			iters = append(iters, makeNilIter(columnPathInstrumentationAttrKey, pred, "")) // don't select just filter nils
			continue
		}

		// Else: generic attribute lookup
		genericConditions = append(genericConditions, cond)
	}

	attrIter, err := createDistinctAttributeIterator(makeIter, tr, genericConditions, DefinitionLevelInstrumentationScopeAttrs,
		columnPathInstrumentationAttrKey, columnPathInstrumentationAttrString, columnPathInstrumentationAttrInt, columnPathInstrumentationAttrDouble, columnPathInstrumentationAttrBool, planner)
	if err != nil {
		return nil, fmt.Errorf("creating instrumentation attribute iterator: %w", err)
	}

	// if no intrinsics and no events then we can just return the attribute iterator
	if len(iters) == 0 && primaryIter == nil {
		return attrIter, nil
	}

	if attrIter != nil {
		iters = append(iters, attrIter)
	}

	if primaryIter != nil {
		iters = append(iters, primaryIter)
	}

	instrumentationCol := newDistinctValueCollector(mapInstrumentationAttr, "instrumentation")

	return parquetquery.NewJoinIterator(DefinitionLevelInstrumentationScope, iters, instrumentationCol), nil
}

func createDistinctResourceIterator(
	makeIter, makeNilIter makeIterFn,
	tr tagRequest,
	spanIterator parquetquery.Iterator,
	conditions []traceql.Condition,
	dedicatedColumns backend.DedicatedColumns,
	planner *attributeIndexPlanner,
) (parquetquery.Iterator, error) {
	var (
		columnSelectAs    = map[string]string{}
		columnPredicates  = map[string][]parquetquery.Predicate{}
		iters             = []parquetquery.Iterator{}
		genericConditions []traceql.Condition
		columnMapping     = dedicatedColumnsToColumnMapping(dedicatedColumns, backend.DedicatedColumnScopeResource)
	)

	addPredicate := func(columnPath string, p parquetquery.Predicate) {
		columnPredicates[columnPath] = append(columnPredicates[columnPath], p)
	}

	addSelectAs := func(attr traceql.Attribute, columnPath string, selectAs string) {
		if attr == tr.tag || (attr.Name == tr.tag.Name && tr.tag.Scope == traceql.AttributeScopeNone) {
			columnSelectAs[columnPath] = selectAs
		} else {
			columnSelectAs[columnPath] = "" // Don't select, just filter
		}
	}

	for _, cond := range conditions {
		// Well-known selector?
		if entry, ok := wellKnownColumnLookups[cond.Attribute.Name]; ok && entry.level != traceql.AttributeScopeSpan {
			// Operands that need special handling.
			switch cond.Op {
			case traceql.OpNone:
				addPredicate(entry.columnPath, nil) // No filtering
				addSelectAs(cond.Attribute, entry.columnPath, cond.Attribute.Name)
				continue
			case traceql.OpExists:
				addPredicate(entry.columnPath, &parquetquery.SkipNilsPredicate{})
				addSelectAs(cond.Attribute, entry.columnPath, cond.Attribute.Name)
				continue

				// this should not happen since resource only has one wellknown attribute which is service.name
				// and that cannot ever be nil, the check is in the parser already
				// case traceql.OpNotExists:
				// 	pred := parquetquery.NewNilValuePredicate()
				// 	addPredicate(entry.columnPath, pred)
				// 	addSelectAs(cond.Attribute, entry.columnPath, cond.Attribute.Name)
				// 	continue
			}

			// Compatible type?
			if isMatchingColumnType(entry.typ, operandType(cond.Operands)) {
				pred, err := createPredicate(cond.Op, cond.Operands)
				if err != nil {
					return nil, fmt.Errorf("creating predicate: %w", err)
				}
				selectAs := cond.Attribute.Name
				if tr.tag != cond.Attribute {
					selectAs = ""
				}
				iters = append(iters, makeIter(entry.columnPath, pred, selectAs))
				continue
			}
		}

		// Attributes stored in dedicated columns
		if c, ok := columnMapping.get(cond.Attribute.Name); ok {
			iter, err := createDistinctDedicatedIterator(makeIter, makeNilIter, tr, cond, isTagAttribute(tr, cond.Attribute), c.ColumnPath,
				DefinitionLevelResourceSpans, DefinitionLevelResourceAttrs, columnPathResourceAttrKey, columnPathResourceAttrString, columnPathResourceAttrInt, columnPathResourceAttrDouble, columnPathResourceAttrBool, planner)
			if err != nil {
				return nil, fmt.Errorf("creating dedicated column iterator: %w", err)
			}
			if iter != nil {
				iters = append(iters, iter)
				continue
			}

			// Compatible type?
			typ, _ := c.Type.ToStaticType()
			if isMatchingColumnType(typ, operandType(cond.Operands)) {
				pred, err := createPredicate(cond.Op, cond.Operands)
				if err != nil {
					return nil, fmt.Errorf("creating predicate: %w", err)
				}
				addPredicate(c.ColumnPath, pred)
				addSelectAs(cond.Attribute, c.ColumnPath, cond.Attribute.Name)
				continue
			}
		}

		// nil
		if cond.Op == traceql.OpNotExists {
			pred := parquetquery.NewIncludeNilStringEqualPredicate([]byte(cond.Attribute.Name))
			iters = append(iters, makeNilIter(columnPathResourceAttrKey, pred, "")) // don't select just filter nils
			continue
		}

		// Else: generic attribute lookup
		genericConditions = append(genericConditions, cond)
	}

	for columnPath, predicates := range columnPredicates {
		iters = append(iters, makeIter(columnPath, orIfNeeded(predicates), columnSelectAs[columnPath]))
	}

	attrIter, err := createDistinctAttributeIterator(makeIter, tr, genericConditions, DefinitionLevelResourceAttrs,
		columnPathResourceAttrKey, columnPathResourceAttrString, columnPathResourceAttrInt, columnPathResourceAttrDouble, columnPathResourceAttrBool, planner)
	if err != nil {
		return nil, fmt.Errorf("creating span attribute iterator: %w", err)
	}
	if attrIter != nil {
		iters = append(iters, attrIter)
	}

	batchCol := newDistinctValueCollector(mapResourceAttr, "resource")

	// Put span iterator last, so it is only read when
	// the resource conditions are met.
	if spanIterator != nil {
		iters = append(iters, spanIterator)
	}

	// Nothing to join
	if len(iters) == 0 {
		return nil, nil
	}

	return parquetquery.NewJoinIterator(DefinitionLevelResourceSpans, iters, batchCol), nil
}

func createDistinctTraceIterator(
	makeIter makeIterFn,
	tr tagRequest,
	resourceIter parquetquery.Iterator,
	conds []traceql.Condition,
) (parquetquery.Iterator, error) {
	var err error
	traceIters := make([]parquetquery.Iterator, 0, 3)

	selectAs := func(attr traceql.Attribute, columnPath string) string {
		if attr == tr.tag {
			return columnPath
		}
		return ""
	}

	// add conditional iterators first. this way if someone searches for { traceDuration > 1s && span.foo = "bar"} the query will
	// be sped up by searching for traceDuration first. note that we can only set the predicates if all conditions is true.
	// otherwise we just pass the info up to the engine to make a choice
	for _, cond := range conds {
		switch cond.Attribute.Intrinsic {
		case traceql.IntrinsicTraceID:
			var pred parquetquery.Predicate
			pred, err = createBytesPredicate(cond.Op, cond.Operands, false)
			if err != nil {
				return nil, err
			}
			traceIters = append(traceIters, makeIter(columnPathTraceID, pred, selectAs(cond.Attribute, columnPathTraceID)))

		case traceql.IntrinsicTraceStartTime:
			// Not supported in TraceQL, nothing to fetch

		case traceql.IntrinsicTraceDuration:
			var pred parquetquery.Predicate
			pred, err = createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			traceIters = append(traceIters, makeIter(columnPathDurationNanos, pred, selectAs(cond.Attribute, columnPathDurationNanos)))

		case traceql.IntrinsicTraceRootSpan:
			var pred parquetquery.Predicate
			pred, err = createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			traceIters = append(traceIters, makeIter(columnPathRootSpanName, pred, selectAs(cond.Attribute, columnPathRootSpanName)))

		case traceql.IntrinsicTraceRootService:
			var pred parquetquery.Predicate
			pred, err = createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, err
			}
			traceIters = append(traceIters, makeIter(columnPathRootServiceName, pred, selectAs(cond.Attribute, columnPathRootServiceName)))
		}
	}

	// order is interesting here. would it be more efficient to grab the span/resource conditions first
	// or the time range filtering first?
	if resourceIter != nil {
		traceIters = append(traceIters, resourceIter)
	}

	// Nothing to join
	if len(traceIters) == 0 {
		return nil, nil
	}

	// Final trace iterator
	// Join iterator means it requires matching resources to have been found
	// TraceCollor adds trace-level data to the spansets
	return parquetquery.NewJoinIterator(DefinitionLevelTrace, traceIters, newDistinctValueCollector(mapTraceAttr, "trace")), nil
}

var _ parquetquery.GroupPredicate = (*distinctAttrCollector)(nil)

type distinctAttrCollector struct {
	scope          traceql.AttributeScope
	attrNames      bool
	existsTagName  func(key tagNameKey) bool
	existsTagValue func(val traceql.Static) bool
}

func newDistinctAttrCollector(scope traceql.AttributeScope, attrNames bool, existsTagName func(key tagNameKey) bool, existsTagValue func(val traceql.Static) bool) *distinctAttrCollector {
	return &distinctAttrCollector{
		scope:          scope,
		attrNames:      attrNames,
		existsTagName:  existsTagName,
		existsTagValue: existsTagValue,
	}
}

func (d *distinctAttrCollector) String() string {
	return "distinctAttrCollector"
}

func (d *distinctAttrCollector) KeepGroup(result *parquetquery.IteratorResult) bool {
	var val traceql.Static

	for _, e := range result.Entries {
		// Ignore nulls, this leaves val as the remaining found value,
		// or nil if the key was found but no matching values
		if e.Value.Kind() < 0 {
			continue
		}

		if d.attrNames {
			if e.Key == "key" {
				name := unsafeToString(e.Value.ByteArray())
				key := tagNameKey{name: name, scope: d.scope}
				if !d.existsTagName(key) {
					result.AppendOtherValue(name, d.scope)
				}
			}
		} else {
			switch e.Key {
			case "string":
				val = traceql.NewStaticString(unsafeToString(e.Value.ByteArray()))
			case "int":
				val = traceql.NewStaticInt(int(e.Value.Int64()))
			case "float":
				val = traceql.NewStaticFloat(e.Value.Double())
			case "bool":
				val = traceql.NewStaticBool(e.Value.Boolean())
			}
		}
	}

	if val.Type != traceql.TypeNil {
		if !d.existsTagValue(val) {
			result.AppendOtherValue("", val)
		}
	}

	result.Entries = result.Entries[:0]

	return true
}

type entry struct {
	Key   string
	Value parquet.Value
}

var _ parquetquery.GroupPredicate = (*distinctValueCollector)(nil)

type distinctValueCollector struct {
	mapToStatic func(entry) traceql.Static
	sentVals    map[traceql.StaticMapKey]struct{}
	name        string
}

func newDistinctValueCollector(mapToStatic func(entry) traceql.Static, name string) *distinctValueCollector {
	return &distinctValueCollector{
		mapToStatic: mapToStatic,
		sentVals:    make(map[traceql.StaticMapKey]struct{}),
		name:        name,
	}
}

func (d distinctValueCollector) String() string { return "distinctValueCollector(" + d.name + ")" }

func (d distinctValueCollector) KeepGroup(result *parquetquery.IteratorResult) bool {
	for _, e := range result.Entries {
		if e.Value.IsNull() {
			continue
		}
		static := d.mapToStatic(e)

		mk := static.MapKey()
		if _, ok := d.sentVals[mk]; !ok {
			result.AppendOtherValue("", static)
			d.sentVals[mk] = struct{}{}
		}
	}
	result.Entries = result.Entries[:0]
	return true
}

func mapEventAttr(e entry) traceql.Static {
	switch e.Key {
	case ColumnPathEventName:
		return traceql.NewStaticString(unsafeToString(e.Value.ByteArray()))
	default:
		// This exists for event-level dedicated columns
		switch e.Value.Kind() {
		case parquet.Boolean:
			return traceql.NewStaticBool(e.Value.Boolean())
		case parquet.Int32, parquet.Int64:
			return traceql.NewStaticInt(int(e.Value.Int64()))
		case parquet.Float:
			return traceql.NewStaticFloat(e.Value.Double())
		case parquet.ByteArray, parquet.FixedLenByteArray:
			return traceql.NewStaticString(unsafeToString(e.Value.ByteArray()))
		}
	}

	return traceql.NewStaticNil()
}

func mapLinkAttr(_ entry) traceql.Static {
	return traceql.Static{}
}

func mapSpanAttr(e entry) traceql.Static {
	switch e.Key {
	case columnPathSpanID:
		return traceql.NewStaticString(util.SpanIDToHexString(e.Value.ByteArray()))
	case columnPathSpanParentID,
		columnPathSpanNestedSetLeft,
		columnPathSpanNestedSetRight,
		columnPathSpanStartTime:
	case columnPathSpanDuration:
		return traceql.NewStaticDuration(time.Duration(e.Value.Int64()))
	case ColumnPathSpanName:
		return traceql.NewStaticString(unsafeToString(e.Value.ByteArray()))
	case columnPathSpanStatusCode:
		// Map OTLP status code back to TraceQL enum.
		// For other values, use the raw integer.
		var status traceql.Status
		switch e.Value.Uint64() {
		case uint64(v1.Status_STATUS_CODE_UNSET):
			status = traceql.StatusUnset
		case uint64(v1.Status_STATUS_CODE_OK):
			status = traceql.StatusOk
		case uint64(v1.Status_STATUS_CODE_ERROR):
			status = traceql.StatusError
		default:
			status = traceql.Status(e.Value.Uint64())
		}
		return traceql.NewStaticStatus(status)
	case columnPathSpanStatusMessage:
		return traceql.NewStaticString(unsafeToString(e.Value.ByteArray()))
	case columnPathSpanKind:
		var kind traceql.Kind
		switch e.Value.Uint64() {
		case uint64(v1.Span_SPAN_KIND_UNSPECIFIED):
			kind = traceql.KindUnspecified
		case uint64(v1.Span_SPAN_KIND_INTERNAL):
			kind = traceql.KindInternal
		case uint64(v1.Span_SPAN_KIND_SERVER):
			kind = traceql.KindServer
		case uint64(v1.Span_SPAN_KIND_CLIENT):
			kind = traceql.KindClient
		case uint64(v1.Span_SPAN_KIND_PRODUCER):
			kind = traceql.KindProducer
		case uint64(v1.Span_SPAN_KIND_CONSUMER):
			kind = traceql.KindConsumer
		default:
			kind = traceql.Kind(e.Value.Uint64())
		}
		return traceql.NewStaticKind(kind)
	default:
		// This exists for span-level dedicated columns like http.status_code
		switch e.Value.Kind() {
		case parquet.Boolean:
			return traceql.NewStaticBool(e.Value.Boolean())
		case parquet.Int32, parquet.Int64:
			return traceql.NewStaticInt(int(e.Value.Int64()))
		case parquet.Float:
			return traceql.NewStaticFloat(e.Value.Double())
		case parquet.ByteArray, parquet.FixedLenByteArray:
			return traceql.NewStaticString(unsafeToString(e.Value.ByteArray()))
		}
	}
	return traceql.NewStaticNil()
}

func mapInstrumentationAttr(e entry) traceql.Static {
	switch e.Key {
	case columnPathInstrumentationName, columnPathInstrumentationVersion:
		return traceql.NewStaticString(unsafeToString(e.Value.ByteArray()))
	}
	return traceql.Static{}
}

func mapResourceAttr(e entry) traceql.Static {
	switch e.Value.Kind() {
	case parquet.Boolean:
		return traceql.NewStaticBool(e.Value.Boolean())
	case parquet.Int32, parquet.Int64:
		return traceql.NewStaticInt(int(e.Value.Int64()))
	case parquet.Float:
		return traceql.NewStaticFloat(e.Value.Double())
	case parquet.ByteArray, parquet.FixedLenByteArray:
		return traceql.NewStaticString(unsafeToString(e.Value.ByteArray()))
	default:
		return traceql.NewStaticNil()
	}
}

func mapTraceAttr(e entry) traceql.Static {
	switch e.Key {
	case columnPathTraceID:
		return traceql.NewStaticString(util.TraceIDToHexString(e.Value.ByteArray()))
	case columnPathEndTimeUnixNano, columnPathStartTimeUnixNano: // No TraceQL intrinsics for these
	case columnPathDurationNanos:
		return traceql.NewStaticDuration(time.Duration(e.Value.Int64()))
	case columnPathRootSpanName:
		return traceql.NewStaticString(unsafeToString(e.Value.ByteArray()))
	case columnPathRootServiceName:
		return traceql.NewStaticString(unsafeToString(e.Value.ByteArray()))
	}
	return traceql.NewStaticNil()
}

func scopeFromDefinitionLevel(lvl int, keyPath string) traceql.AttributeScope {
	switch lvl {
	case DefinitionLevelResourceSpansILSSpanAttrs:
		return traceql.AttributeScopeSpan
	case DefinitionLevelResourceAttrs:
		return traceql.AttributeScopeResource
	case DefinitionLevelInstrumentationScopeAttrs:
		return traceql.AttributeScopeInstrumentation
	case DefinitionLevelResourceSpansILSSpanEventAttrs:
		switch keyPath {
		case columnPathEventAttrKey:
			return traceql.AttributeScopeEvent
		default: // columnPathLinkAttrKey
			return traceql.AttributeScopeLink
		}
	default:
		return traceql.AttributeScopeNone
	}
}
