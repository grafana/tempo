package vparquet5

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/grafana/tempo/v3/pkg/sampling"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/parquet-go/parquet-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func (b *backendBlock) FetchSpans(ctx context.Context, req traceql.FetchSpansRequest, opts common.SearchOptions) (traceql.FetchSpansOnlyResponse, error) {
	ctx, span := tracer.Start(ctx, "parquet.backendBlock.FetchSpans", trace.WithAttributes(
		attribute.String("blockID", b.meta.BlockID.String()),
		attribute.String("tenantID", b.meta.TenantID),
		attribute.Int64("blockSize", int64(b.meta.Size_)),
		attribute.Int("numConditions", len(req.Conditions)),
		attribute.Bool("allConditions", req.AllConditions),
		attribute.Bool("secondPassSelectAll", req.SecondPassSelectAll),
	))
	defer span.End()

	req.CoalesceConditions()

	pf, rr, err := b.openForSearch(ctx, opts)
	if err != nil {
		return traceql.FetchSpansOnlyResponse{}, err
	}
	iter, err := fetchSpans(ctx, req, pf, rowGroupsFromFile(pf, opts), b.meta.DedicatedColumns)
	if err != nil {
		return traceql.FetchSpansOnlyResponse{}, err
	}

	// Span covers planning + iterator creation; iteration consumes lazily after
	// return. End-attribute reflects bytes read at function exit.
	defer func() {
		span.SetAttributes(attribute.Int64("inspectedBytes", int64(rr.BytesRead())))
	}()

	return traceql.FetchSpansOnlyResponse{
		Results: iter,
		Stats: func() traceql.FetchSpansStats {
			// TODO(issue/1274): populate per-iterator and per-role counters.
			return traceql.FetchSpansStats{Bytes: rr.BytesRead()}
		},
	}, nil
}

// fetchSpans is the core logic for span-only fetch, like fetch is for Fetch. Callers open the parquet file and pass row groups.
func fetchSpans(ctx context.Context, req traceql.FetchSpansRequest, pf *parquet.File, rowGroups []parquet.RowGroup, dc backend.DedicatedColumns) (*spanOnlyIterator, error) {
	makeIter := makeIterFunc(ctx, rowGroups, pf)
	makeNilIter := makeNilIterFunc(ctx, rowGroups, pf)
	firstPassIter, secondPassIter := makeIter, makeIter
	if req.ArrayFetch {
		firstPassIter = makeArrayIterFunc(makeIter, hintedArrayColumns(req.Conditions, dc))
		secondPassIter = makeArrayIterFunc(makeIter, hintedArrayColumns(req.SecondPassConditions, dc))
	}
	iter, span, err := create(firstPassIter, makeNilIter, nil, req.Conditions, req.SecondPass, req.TraceStartTimeUnixNanos, req.TraceEndTimeUnixNanos, req.SpanStartTimeUnixNanos, req.SpanEndTimeUnixNanos, req.AllConditions, false, dc, req.SpanSampler)
	if err != nil {
		return nil, err
	}
	if len(req.SecondPassConditions) > 0 || req.SecondPassSelectAll {
		iter, span, err = create(secondPassIter, makeNilIter, iter, req.SecondPassConditions, nil, 0, 0, 0, 0, false, req.SecondPassSelectAll, dc, nil)
		if err != nil {
			return nil, err
		}
	}
	return &spanOnlyIterator{iter: iter, span: span}, nil
}

type spanOnlyIterator struct {
	iter parquetquery.Iterator
	span *span
}

var _ traceql.SpanIterator = (*spanOnlyIterator)(nil)

func (i *spanOnlyIterator) Next(_ context.Context) (traceql.Span, error) {
	res, err := i.iter.Next()
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	// There is always exactly one buffer span and we reuse it.
	// return res.OtherEntries[0].Value.(traceql.Span), nil
	return i.span, nil
}

func (i *spanOnlyIterator) Close() {
	i.iter.Close()
}

func create(makeIter, makeNilIter makeIterFn,
	// driver is iterator 0, and defines the rows for the LeftJoinIterator and Collector.  Collector.Reset()
	// is called once for each row returned by the driver. Because we want spans, this is always something at the
	// the span level, like StartTimeUnixNanos for metrics, or the virtual row number iterator for other cases.
	driver parquetquery.Iterator,
	conditions []traceql.Condition,
	secondPass traceql.SecondPassFn,
	traceStart, traceEnd uint64,
	spanStart, spanEnd uint64,
	allConditions bool,
	selectAll bool,
	dedicatedColumns backend.DedicatedColumns,
	sampler traceql.Sampler,
) (parquetquery.Iterator, *span, error) {
	catConditions, mingledConditions, err := categorizeConditions(conditions)
	if err != nil {
		return nil, nil, err
	}

	// Optimization for queries like {resource.x... && span.y ...}
	// Requires no mingled scopes like .foo=x, which could be satisfied
	// by either resource or span.
	allConditions = allConditions && !mingledConditions

	// Don't return the final spanset upstream unless it matched at least 1 condition
	// anywhere, except in the case of the empty query: {}
	batchRequireAtLeastOneMatchOverall := len(conditions) > 0 && len(catConditions.trace) == 0

	traceIters, traceOptional, err := createTraceIterators(makeIter, catConditions.trace, traceStart, traceEnd, allConditions, dedicatedColumns, selectAll)
	if err != nil {
		return nil, nil, err
	}

	resIters, resOptional, err := createResourceIterators(makeIter, makeNilIter, catConditions.resource, allConditions, dedicatedColumns, selectAll)
	if err != nil {
		return nil, nil, err
	}

	alternateDriver, spanIters, spanOptional, err := createSpanIterators(makeIter, makeNilIter, driver == nil, catConditions.span, spanStart, spanEnd, allConditions, selectAll, dedicatedColumns, sampler)
	if err != nil {
		return nil, nil, err
	}

	eventIters, eventOptional, err := createEventIterators(makeIter, makeNilIter, catConditions.event, allConditions, dedicatedColumns, selectAll)
	if err != nil {
		return nil, nil, err
	}

	linkIters, linkOptional, err := createLinkIterators(makeIter, makeNilIter, catConditions.link, allConditions, selectAll)
	if err != nil {
		return nil, nil, err
	}

	instIters, instOptional, err := createInstrumentationIterators(makeIter, makeNilIter, catConditions.instrumentation, allConditions, selectAll)
	if err != nil {
		return nil, nil, err
	}

	debugName := "firstPass"
	if selectAll {
		debugName = "secondPass"
	}

	spanCol := newSpanCollector2()
	spanCol.secondPass = secondPass
	spanCol.name = debugName
	switch {
	case selectAll:
		// We are selecting everything so don't assert any restrictions on the number of attributes.
		spanCol.minAttributes = 0
	case allConditions:
		// Asserting that every condition is met.
		// So the number of matched attributes should match every distinct condition.
		distinct := map[string]struct{}{}
		for _, cond := range conditions {
			if cond.CallBack != nil {
				// This condition is expected to quit early so it is not required.
				continue
			}
			distinct[cond.Attribute.Name] = struct{}{}
		}
		spanCol.minAttributes = len(distinct)
	case batchRequireAtLeastOneMatchOverall:
		// TODO - Do we still need this?
		spanCol.minAttributes = 1
	}

	options := []parquetquery.LeftJoinIteratorOption{
		parquetquery.WithPool(pqSpanPool),
		parquetquery.WithCollector(spanCol),
		parquetquery.WithName(debugName),
	}

	// Use either the given driver or created alternate.
	// Divers are always first, which has special meaning to the LeftJoinIterator.
	switch {
	case driver != nil:
		options = append(options, parquetquery.WithIterator(DefinitionLevelResourceSpansILSSpan, driver, false, traceql.AttributeScopeSpan))
	case alternateDriver != nil:
		options = append(options, parquetquery.WithIterator(DefinitionLevelResourceSpansILSSpan, alternateDriver, false, traceql.AttributeScopeSpan))
	}

	for _, iter := range traceIters {
		options = append(options, parquetquery.WithIterator(DefinitionLevelTrace, iter, false, traceql.AttributeScopeTrace))
	}
	for _, iter := range resIters {
		options = append(options, parquetquery.WithIterator(DefinitionLevelResourceSpans, iter, false, traceql.AttributeScopeResource))
	}
	for _, iter := range instIters {
		options = append(options, parquetquery.WithIterator(DefinitionLevelInstrumentationScope, iter, false, traceql.AttributeScopeInstrumentation))
	}
	for _, iter := range spanIters {
		options = append(options, parquetquery.WithIterator(DefinitionLevelResourceSpansILSSpan, iter, false, traceql.AttributeScopeSpan))
	}
	for _, iter := range eventIters {
		options = append(options, parquetquery.WithIterator(DefinitionLevelResourceSpansILSSpan, iter, false, traceql.AttributeScopeEvent))
	}
	for _, iter := range linkIters {
		options = append(options, parquetquery.WithIterator(DefinitionLevelResourceSpansILSSpan, iter, false, traceql.AttributeScopeLink))
	}

	for _, iter := range traceOptional {
		options = append(options, parquetquery.WithIterator(DefinitionLevelTrace, iter, true, traceql.AttributeScopeTrace))
	}
	for _, iter := range resOptional {
		options = append(options, parquetquery.WithIterator(DefinitionLevelResourceSpans, iter, true, traceql.AttributeScopeResource))
	}
	for _, iter := range instOptional {
		options = append(options, parquetquery.WithIterator(DefinitionLevelInstrumentationScope, iter, true, traceql.AttributeScopeInstrumentation))
	}
	for _, iter := range spanOptional {
		options = append(options, parquetquery.WithIterator(DefinitionLevelResourceSpansILSSpan, iter, true, traceql.AttributeScopeSpan))
	}
	for _, iter := range eventOptional {
		options = append(options, parquetquery.WithIterator(DefinitionLevelResourceSpansILSSpan, iter, true, traceql.AttributeScopeEvent))
	}
	for _, iter := range linkOptional {
		options = append(options, parquetquery.WithIterator(DefinitionLevelResourceSpansILSSpan, iter, true, traceql.AttributeScopeLink))
	}

	iter, err := parquetquery.NewLeftJoinIterator(DefinitionLevelResourceSpansILSSpan, nil, nil, nil, options...)
	if err != nil {
		return nil, nil, err
	}

	return iter, &spanCol.at, nil
}

func createTraceIterators(
	makeIter makeIterFn,
	conditions []traceql.Condition,
	start, end uint64,
	allConditions bool,
	_ backend.DedicatedColumns,
	selectAll bool,
) (required, optional []parquetquery.Iterator, err error) {
	var alwaysOptional []parquetquery.Iterator

	for _, cond := range conditions {
		switch cond.Attribute.Intrinsic {
		case traceql.IntrinsicTraceID:
			if cond.Op == traceql.OpNone && cond.CallBack != nil {
				// This is expected to quit early, so it is always optional below.
				alwaysOptional = append(alwaysOptional, makeIter(columnPathTraceID, parquetquery.NewCallbackPredicate(cond.CallBack), columnPathTraceID))
			} else {
				pred, err := createBytesPredicate(cond.Op, cond.Operands, false)
				if err != nil {
					return nil, nil, err
				}
				optional = append(optional, makeIter(columnPathTraceID, pred, columnPathTraceID))
			}
		case traceql.IntrinsicTraceRootService:
			pred, err := createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, err
			}
			optional = append(optional, makeIter(columnPathRootServiceName, pred, columnPathRootServiceName))
		case traceql.IntrinsicTraceRootSpan:
			pred, err := createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, err
			}
			optional = append(optional, makeIter(columnPathRootSpanName, pred, columnPathRootSpanName))
		case traceql.IntrinsicTraceDuration:
			pred, err := createDurationPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, err
			}
			optional = append(optional, makeIter(columnPathDurationNanos, pred, columnPathDurationNanos))
		case traceql.IntrinsicTraceStartTime:
			if start == 0 && end == 0 {
				optional = append(optional, makeIter(columnPathStartTimeUnixNano, nil, columnPathStartTimeUnixNano))
			}
		case traceql.IntrinsicServiceStats:
			optional = append(optional, createServiceStatsIterator(makeIter))
		}
	}

	// evaluate time range
	// Time range filtering?
	if start > 0 && end > 0 {
		// Here's how we detect the span overlaps the time window:
		// Span start <= req.End
		// Span end >= req.Start
		var startFilter, endFilter parquetquery.Predicate
		startFilter = parquetquery.NewIntBetweenPredicate(0, int64(end))
		endFilter = parquetquery.NewIntBetweenPredicate(int64(start), math.MaxInt64)

		required = append(required, makeIter(columnPathStartTimeUnixNano, startFilter, columnPathStartTimeUnixNano))
		required = append(required, makeIter(columnPathEndTimeUnixNano, endFilter, columnPathEndTimeUnixNano))
	}

	if selectAll {
		for intrins, entry := range intrinsicColumnLookups {
			if entry.scope != intrinsicScopeTrace {
				continue
			}
			// These intrinsics aren't included in select all because they are not
			// useful for filtering or grouping.
			switch intrins {
			case traceql.IntrinsicTraceStartTime,
				traceql.IntrinsicServiceStats:
				continue
			}
			required = append(required, makeIter(entry.columnPath, nil, entry.columnPath))
		}
	}

	// If all conditions move them to required
	if allConditions {
		required = append(required, optional...)
		optional = nil
	}

	optional = append(optional, alwaysOptional...)

	return required, optional, nil
}

func createResourceIterators(
	makeIter, makeNilIter makeIterFn,
	conditions []traceql.Condition,
	// requireAtLeastOneMatchOverall,
	allConditions bool,
	dedicatedColumns backend.DedicatedColumns,
	selectAll bool,
) (required, optional []parquetquery.Iterator, err error) {
	var (
		columnSelectAs    = map[string]string{}
		columnPredicates  = map[string][]parquetquery.Predicate{}
		genericConditions []traceql.Condition
		columnMapping     = dedicatedColumnsToColumnMapping(dedicatedColumns, backend.DedicatedColumnScopeResource)
	)

	addPredicate := func(columnPath string, p parquetquery.Predicate) {
		columnPredicates[columnPath] = append(columnPredicates[columnPath], p)
	}

	specialCase := func(cond traceql.Condition, columnPath string) (handled bool) {
		// Operands that need special handling.
		switch cond.Op {
		case traceql.OpNone:
			addPredicate(columnPath, nil) // No filtering
			columnSelectAs[columnPath] = cond.Attribute.Name
			return true
		case traceql.OpExists:
			addPredicate(columnPath, &parquetquery.SkipNilsPredicate{})
			columnSelectAs[columnPath] = cond.Attribute.Name
			return true
		case traceql.OpNotExists:
			optional = append(optional, makeIter(columnPath, parquetquery.NewNilValuePredicate(), cond.Attribute.Name))
			return true
		default:
			return false
		}
	}

	existsIters := existenceIters{}
	for _, cond := range conditions {

		// Well-known selector?
		if entry, ok := wellKnownColumnLookups[cond.Attribute.Name]; ok && entry.level != traceql.AttributeScopeSpan {
			if specialCase(cond, entry.columnPath) {
				continue
			}

			// Compatible type?
			if isMatchingColumnType(entry.typ, operandType(cond.Operands)) {
				pred, err := createPredicate(cond.Op, cond.Operands)
				if err != nil {
					return nil, nil, fmt.Errorf("creating predicate: %w", err)
				}
				optional = append(optional, makeIter(entry.columnPath, pred, entry.columnPath))
				continue
			}
		}

		// Attributes stored in dedicated columns
		if c, ok := columnMapping.get(cond.Attribute.Name); ok {
			if existsCond, ok := dedicatedExistenceCondition(conditions, cond); ok {
				if !existsIters.add(c.ColumnPath, existsCond.Op) {
					continue
				}
				existsIter, err := createDedicatedExistenceIterator(makeIter, makeNilIter, existsCond, c.ColumnPath,
					DefinitionLevelResourceSpans, columnPathResourceAttrKey, func() (parquetquery.Iterator, error) {
						return detachScopedAttributes(createScopedAttributeIterator(makeIter, []traceql.Condition{existsCond}, DefinitionLevelResourceAttrs,
							columnPathResourceAttrKey, columnPathResourceAttrString, columnPathResourceAttrInt, columnPathResourceAttrDouble, columnPathResourceAttrBool,
							false, false, traceql.AttributeScopeResource))
					})
				if err != nil {
					return nil, nil, fmt.Errorf("creating resource existence iterator: %w", err)
				}
				optional = append(optional, existsIter)
				continue
			}

			// Compatible type?
			typ, _ := c.Type.ToStaticType()
			if isMatchingColumnType(typ, operandType(cond.Operands)) {
				pred, err := createPredicate(cond.Op, cond.Operands)
				if err != nil {
					return nil, nil, fmt.Errorf("creating predicate: %w", err)
				}
				addPredicate(c.ColumnPath, pred)
				columnSelectAs[c.ColumnPath] = cond.Attribute.Name
				continue
			}
		}

		// check attr not exists
		if cond.Op == traceql.OpNotExists {
			pred := parquetquery.NewIncludeNilStringEqualPredicate([]byte(cond.Attribute.Name))
			optional = append(optional, makeNilIter(columnPathResourceAttrKey, pred, cond.Attribute.Name))
			continue
		}

		// Else: generic attribute lookup
		genericConditions = append(genericConditions, cond)
	}

	// SecondPass SelectAll
	if selectAll {
		for wellKnownAttr, entry := range wellKnownColumnLookups {
			if entry.level != traceql.AttributeScopeResource {
				continue
			}

			addPredicate(entry.columnPath, nil)
			columnSelectAs[entry.columnPath] = wellKnownAttr
		}

		for k, v := range columnMapping.mapping {
			addPredicate(v.ColumnPath, nil)
			columnSelectAs[v.ColumnPath] = k
		}
	}

	for columnPath, predicates := range columnPredicates {
		optional = append(optional, makeIter(columnPath, orIfNeeded(predicates), columnSelectAs[columnPath]))
	}

	attrIter, err := createScopedAttributeIterator(
		makeIter,
		genericConditions,
		DefinitionLevelResourceAttrs,
		columnPathResourceAttrKey,
		columnPathResourceAttrString,
		columnPathResourceAttrInt,
		columnPathResourceAttrDouble,
		columnPathResourceAttrBool,
		allConditions,
		selectAll,
		traceql.AttributeScopeResource,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("creating span attribute iterator: %w", err)
	}
	if attrIter != nil {
		optional = append(optional, attrIter)
	}

	// This is an optimization for when all of the resource conditions must be met.
	// We simply move all iterators into the required list.
	if allConditions {
		required = append(required, optional...)
		optional = nil
	}

	return required, optional, nil
}

func createSpanIterators(
	makeIter, makeNilIter makeIterFn,
	needDriver bool,
	conditions []traceql.Condition,
	spanStartMin, spanStartMax uint64,
	allConditions bool,
	selectAll bool,
	dedicatedColumns backend.DedicatedColumns,
	sampler traceql.Sampler,
) (driver parquetquery.Iterator, required, optional []parquetquery.Iterator, err error) {
	var (
		columnSelectAs    = map[string]string{}
		columnPredicates  = map[string][]parquetquery.Predicate{}
		genericConditions []traceql.Condition
		columnMapping     = dedicatedColumnsToColumnMapping(dedicatedColumns, backend.DedicatedColumnScopeSpan)
		// columnSyncIterOpts folds extra SyncIterator options into a specific column's
		// iterator when it is built below.
		columnSyncIterOpts = map[string][]parquetquery.SyncIteratorOpt{}
		// samplerPlaced records whether the sampler was attached to a real column; if
		// not it falls back to the span-count iterator built when nothing else is
		// required.
		samplerPlaced bool
		// spanStartCol is the start time column bounded by spanStartMin/Max. It is
		// always required, whatever allConditions says, so it can drive the scan.
		spanStartCol string
	)

	// todo: improve these methods. if addPredicate gets a nil predicate shouldn't it just wipe out the existing predicates instead of appending?
	// nil predicate matches everything. what's the point of also evaluating a "real" predicate?
	addPredicate := func(columnPath string, p parquetquery.Predicate) {
		columnPredicates[columnPath] = append(columnPredicates[columnPath], p)
	}

	addNilPredicateIfNotAlready := func(path string) {
		preds := columnPredicates[path]
		foundOpNone := false

		// check to see if there is a nil predicate and only add if it doesn't exist
		for _, pred := range preds {
			if pred == nil {
				foundOpNone = true
				break
			}
		}

		if !foundOpNone {
			addPredicate(path, nil)
			columnSelectAs[path] = path
		}
	}

	existsIters := existenceIters{}
	for _, cond := range conditions {
		// Intrinsic?
		switch cond.Attribute.Intrinsic {
		case traceql.IntrinsicNone:
		case traceql.IntrinsicSpanID:
			pred, err := createBytesPredicate(cond.Op, cond.Operands, true)
			if err != nil {
				return nil, nil, nil, err
			}
			addPredicate(columnPathSpanID, pred)
			columnSelectAs[columnPathSpanID] = columnPathSpanID
			continue

		case traceql.IntrinsicParentID:
			pred, err := createBytesPredicate(cond.Op, cond.Operands, true)
			if err != nil {
				return nil, nil, nil, err
			}
			addPredicate(columnPathSpanParentSpanID, pred)
			columnSelectAs[columnPathSpanParentSpanID] = columnPathSpanParentSpanID
			continue
		case traceql.IntrinsicSpanStartTime:
			// TODO - We also need to scale the operands if using lower precision.
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, nil, err
			}

			// Choose the least precise column possible.
			// The step interval must be an even multiple of the pre-rounded precision.
			var startCol string
			switch {
			case cond.Precision >= 3600*time.Second && cond.Precision%(3600*time.Second) == 0:
				startCol = columnPathSpanStartRounded3600
			case cond.Precision >= 300*time.Second && cond.Precision%(300*time.Second) == 0:
				startCol = columnPathSpanStartRounded300
			case cond.Precision >= 60*time.Second && cond.Precision%(60*time.Second) == 0:
				startCol = columnPathSpanStartRounded60
			case cond.Precision >= 15*time.Second && cond.Precision%(15*time.Second) == 0:
				startCol = columnPathSpanStartRounded15
			default:
				startCol = columnPathSpanStartTime
			}
			if pred == nil && spanStartMax > 0 {
				spanStartCol = startCol
			} else {
				addPredicate(startCol, pred)
			}
			columnSelectAs[startCol] = startCol

			if sampler != nil && !samplerPlaced {
				columnSyncIterOpts[startCol] = append(columnSyncIterOpts[startCol], parquetquery.SyncIteratorOptSampler(sampler))
				samplerPlaced = true
			}
			continue
		case traceql.IntrinsicName:
			pred, err := createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, nil, err
			}
			addPredicate(ColumnPathSpanName, pred)
			columnSelectAs[ColumnPathSpanName] = ColumnPathSpanName
			continue

		case traceql.IntrinsicKind:
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, nil, err
			}
			addPredicate(columnPathSpanKind, pred)
			columnSelectAs[columnPathSpanKind] = columnPathSpanKind
			continue

		case traceql.IntrinsicDuration:
			pred, err := createDurationPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, nil, err
			}
			addPredicate(columnPathSpanDuration, pred)
			columnSelectAs[columnPathSpanDuration] = columnPathSpanDuration
			continue

		case traceql.IntrinsicStatus:
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, nil, err
			}
			addPredicate(columnPathSpanStatusCode, pred)
			columnSelectAs[columnPathSpanStatusCode] = columnPathSpanStatusCode
			continue
		case traceql.IntrinsicStatusMessage:
			pred, err := createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, nil, err
			}
			addPredicate(columnPathSpanStatusMessage, pred)
			columnSelectAs[columnPathSpanStatusMessage] = columnPathSpanStatusMessage
			continue

		case traceql.IntrinsicStructuralDescendant:
			addNilPredicateIfNotAlready(columnPathSpanNestedSetLeft)
			addNilPredicateIfNotAlready(columnPathSpanNestedSetRight)
			continue

		case traceql.IntrinsicStructuralChild:
			addNilPredicateIfNotAlready(columnPathSpanNestedSetLeft)
			addNilPredicateIfNotAlready(columnPathSpanParentID)
			continue

		case traceql.IntrinsicStructuralSibling:
			addNilPredicateIfNotAlready(columnPathSpanParentID)
			continue

		case traceql.IntrinsicNestedSetLeft:
			// nestedSetLeftExplicit = true
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, nil, err
			}
			addPredicate(columnPathSpanNestedSetLeft, pred)
			columnSelectAs[columnPathSpanNestedSetLeft] = columnPathSpanNestedSetLeft
			continue
		case traceql.IntrinsicNestedSetRight:
			// nestedSetRightExplicit = true
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, nil, err
			}
			addPredicate(columnPathSpanNestedSetRight, pred)
			columnSelectAs[columnPathSpanNestedSetRight] = columnPathSpanNestedSetRight
			continue
		case traceql.IntrinsicNestedSetParent:
			// nestedSetParentExplicit = true
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, nil, err
			}
			addPredicate(columnPathSpanParentID, pred)
			columnSelectAs[columnPathSpanParentID] = columnPathSpanParentID
			continue
		case traceql.IntrinsicChildCount:
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, nil, err
			}
			addPredicate(columnPathSpanChildCount, pred)
			columnSelectAs[columnPathSpanChildCount] = columnPathSpanChildCount
			continue
		case traceql.IntrinsicSpanMultiplier:
			// Synthetic float intrinsic; the iterator reads the raw TraceState
			// column and the collector parses it into a per-span multiplier.
			addPredicate(columnPathSpanTraceState, nil)
			columnSelectAs[columnPathSpanTraceState] = columnPathSpanTraceState
			continue
		default:
			panic("unhandled intrinsic: " + cond.Attribute.String())
		}

		// Attributes stored in dedicated columns
		if c, ok := columnMapping.get(cond.Attribute.Name); ok {
			if existsCond, ok := dedicatedExistenceCondition(conditions, cond); ok {
				if !existsIters.add(c.ColumnPath, existsCond.Op) {
					continue
				}
				existsIter, err := createDedicatedExistenceIterator(makeIter, makeNilIter, existsCond, c.ColumnPath,
					DefinitionLevelResourceSpansILSSpan, columnPathSpanAttrKey, func() (parquetquery.Iterator, error) {
						return detachScopedAttributes(createScopedAttributeIterator(makeIter, []traceql.Condition{existsCond}, DefinitionLevelResourceSpansILSSpanAttrs,
							columnPathSpanAttrKey, columnPathSpanAttrString, columnPathSpanAttrInt, columnPathSpanAttrDouble, columnPathSpanAttrBool,
							false, false, traceql.AttributeScopeSpan))
					})
				if err != nil {
					return nil, nil, nil, fmt.Errorf("creating span existence iterator: %w", err)
				}
				optional = append(optional, existsIter)
				continue
			}

			// Compatible type?
			typ, _ := c.Type.ToStaticType()
			if isMatchingColumnType(typ, operandType(cond.Operands)) {
				pred, err := createPredicate(cond.Op, cond.Operands)
				if err != nil {
					return nil, nil, nil, fmt.Errorf("creating predicate: %w", err)
				}
				addPredicate(c.ColumnPath, pred)
				columnSelectAs[c.ColumnPath] = cond.Attribute.Name
				continue
			}
		}

		if cond.Op == traceql.OpNotExists {
			// Generic attr doesn't exist
			pred := parquetquery.NewIncludeNilStringEqualPredicate([]byte(cond.Attribute.Name))
			optional = append(optional, makeNilIter(columnPathSpanAttrKey, pred, cond.Attribute.Name))
			continue
		}

		// Else: generic attribute lookup
		genericConditions = append(genericConditions, cond)
	}

	// SecondPass SelectAll
	if selectAll {
		for wellKnownAttr, entry := range wellKnownColumnLookups {
			if entry.level != traceql.AttributeScopeSpan {
				continue
			}

			addPredicate(entry.columnPath, nil)
			columnSelectAs[entry.columnPath] = wellKnownAttr
		}

		for intrins, entry := range intrinsicColumnLookups {
			if entry.scope != intrinsicScopeSpan {
				continue
			}
			// These intrinsics aren't included in select all because they
			// aren't useful for compare().
			switch intrins {
			case traceql.IntrinsicSpanID,
				traceql.IntrinsicParentID,
				traceql.IntrinsicSpanStartTime,
				traceql.IntrinsicStructuralDescendant,
				traceql.IntrinsicStructuralChild,
				traceql.IntrinsicStructuralSibling,
				traceql.IntrinsicNestedSetLeft,
				traceql.IntrinsicNestedSetRight,
				traceql.IntrinsicNestedSetParent,
				traceql.IntrinsicSpanMultiplier: // synthetic; explicitly requested by metrics queries
				continue
			}
			addPredicate(entry.columnPath, nil)
			columnSelectAs[entry.columnPath] = entry.columnPath
		}

		for k, v := range columnMapping.mapping {
			addPredicate(v.ColumnPath, nil)
			columnSelectAs[v.ColumnPath] = k
		}
	}

	for columnPath, predicates := range columnPredicates {
		optional = append(optional, makeIter(columnPath, orIfNeeded(predicates), columnSelectAs[columnPath], columnSyncIterOpts[columnPath]...))
	}

	if spanStartCol != "" {
		lo, hi := spanStartBounds(spanStartCol, spanStartMin, spanStartMax)
		required = append(required, makeIter(spanStartCol, parquetquery.NewIntBetweenPredicate(lo, hi), spanStartCol, columnSyncIterOpts[spanStartCol]...))
	}

	attrIter, err := createScopedAttributeIterator(
		makeIter,
		genericConditions,
		DefinitionLevelResourceSpansILSSpanAttrs,
		columnPathSpanAttrKey,
		columnPathSpanAttrString,
		columnPathSpanAttrInt,
		columnPathSpanAttrDouble,
		columnPathSpanAttrBool,
		allConditions,
		selectAll,
		traceql.AttributeScopeSpan,
	)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("creating span attribute iterator: %w", err)
	}
	if attrIter != nil {
		optional = append(optional, attrIter)
	}

	// This is an optimization for when all of the span conditions must be met.
	// We simply move all iterators into the required list.
	if allConditions {
		required = append(required, optional...)
		optional = nil
	}

	// The driver is iterator 0, and defines the rows returned to the collector.  Reset()
	// is called for every row returned by the driver. Because we want spans, we always use
	// either a span intrinsic like StartTimeUnixNanos for metrics, or the virtual row number
	// iterator for other cases.
	if needDriver {
		if len(required) == 0 {
			var opt parquetquery.SyncIteratorOpt
			if sampler != nil && !samplerPlaced {
				opt = parquetquery.SyncIteratorOptSampler(sampler)
			}
			driver = newVirtualRowNumberIterator(makeIter(columnPathScopeSpansSpanCount, nil, "spanCount", opt), DefinitionLevelResourceSpansILSSpan)
		} else {
			// use the first required iterator as the driver
			driver = required[0]
			required = required[1:]
		}
	}

	return driver, required, optional, nil
}

// spanStartBounds turns a span start time range into a predicate range over column, which
// holds nanoseconds or, for the rounded columns, interval numbers. The range is widened by
// one interval each side, so it is a superset of the spans in [min, max].
func spanStartBounds(column string, minNanos, maxNanos uint64) (int64, int64) {
	var m traceql.IntervalMapper
	switch column {
	case columnPathSpanStartRounded15:
		m = intervalMapper15Seconds
	case columnPathSpanStartRounded60:
		m = intervalMapper60Seconds
	case columnPathSpanStartRounded300:
		m = intervalMapper300Seconds
	case columnPathSpanStartRounded3600:
		m = intervalMapper3600Seconds
	default:
		return int64(minNanos), int64(maxNanos)
	}
	lo, hi := m.Interval(minNanos), m.Interval(maxNanos)
	if lo < 0 || hi < 0 {
		// Outside the mapper's range: don't bound.
		return 0, math.MaxInt64
	}
	return int64(lo) - 1, int64(hi) + 1
}

func createEventIterators(
	makeIter, makeNilIter makeIterFn,
	conditions []traceql.Condition,
	allConditions bool,
	dedicatedColumns backend.DedicatedColumns,
	selectAll bool,
) (required, optional []parquetquery.Iterator, err error) {
	// TODO - Preserving compatibility with original fetch.
	// If there are no event-level conditions we do nothing.
	// Which means we are ignoring event data during select all.
	if len(conditions) == 0 {
		return nil, nil, nil
	}

	var (
		columnSelectAs    = map[string]string{}
		columnPredicates  = map[string][]parquetquery.Predicate{}
		genericConditions []traceql.Condition
		columnMapping     = dedicatedColumnsToColumnMapping(dedicatedColumns, backend.DedicatedColumnScopeEvent)
	)

	addPredicate := func(columnPath string, p parquetquery.Predicate) {
		columnPredicates[columnPath] = append(columnPredicates[columnPath], p)
	}

	existsIters := existenceIters{}
	for _, cond := range conditions {
		switch cond.Attribute.Intrinsic {
		case traceql.IntrinsicEventName:
			pred, err := createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, err
			}
			if pred == nil {
				// This column isn't nullable, so a null here means the span didn't have any events at all, so skip them.
				pred = parquetquery.NewSkipNilsPredicate()
			}
			optional = append(optional, makeIter(ColumnPathEventName, pred, ColumnPathEventName))
			continue
		case traceql.IntrinsicEventTimeSinceStart:
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, err
			}
			if pred == nil {
				// This column isn't nullable, so a null here means the span didn't have any events at all, so skip them.
				pred = parquetquery.NewSkipNilsPredicate()
			}
			optional = append(optional, makeIter(columnPathEventTimeSinceStart, pred, columnPathEventTimeSinceStart))
			continue
		}

		// Attributes stored in dedicated columns
		if c, ok := columnMapping.get(cond.Attribute.Name); ok {
			if existsCond, ok := dedicatedExistenceCondition(conditions, cond); ok {
				if !existsIters.add(c.ColumnPath, existsCond.Op) {
					continue
				}
				existsIter, err := createDedicatedExistenceIterator(makeIter, makeNilIter, existsCond, c.ColumnPath,
					DefinitionLevelResourceSpansILSSpanEvent, columnPathEventAttrKey, func() (parquetquery.Iterator, error) {
						return detachScopedAttributes(createScopedAttributeIterator(makeIter, []traceql.Condition{existsCond}, DefinitionLevelResourceSpansILSSpanEventAttrs,
							columnPathEventAttrKey, columnPathEventAttrString, columnPathEventAttrInt, columnPathEventAttrDouble, columnPathEventAttrBool,
							false, false, traceql.AttributeScopeEvent))
					})
				if err != nil {
					return nil, nil, fmt.Errorf("creating event existence iterator: %w", err)
				}
				optional = append(optional, existsIter)
				continue
			}

			// Compatible type?
			typ, _ := c.Type.ToStaticType()
			if isMatchingColumnType(typ, operandType(cond.Operands)) {
				pred, err := createPredicate(cond.Op, cond.Operands)
				if err != nil {
					return nil, nil, fmt.Errorf("creating predicate: %w", err)
				}
				addPredicate(c.ColumnPath, pred)
				columnSelectAs[c.ColumnPath] = cond.Attribute.Name
				continue
			}
		}

		if cond.Op == traceql.OpNotExists {
			// Generic attr doesn't exist
			pred := parquetquery.NewIncludeNilStringEqualPredicate([]byte(cond.Attribute.Name))
			optional = append(optional, makeNilIter(columnPathEventAttrKey, pred, cond.Attribute.Name))
			continue
		}

		genericConditions = append(genericConditions, cond)
	}

	for columnPath, predicates := range columnPredicates {
		optional = append(optional, makeIter(columnPath, orIfNeeded(predicates), columnSelectAs[columnPath]))
	}

	attrIter, err := createScopedAttributeIterator(
		makeIter,
		genericConditions,
		DefinitionLevelResourceSpansILSSpanEventAttrs,
		columnPathEventAttrKey,
		columnPathEventAttrString,
		columnPathEventAttrInt,
		columnPathEventAttrDouble,
		columnPathEventAttrBool, allConditions, selectAll, traceql.AttributeScopeEvent,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("creating event attribute iterator: %w", err)
	}

	if attrIter != nil {
		optional = append(optional, attrIter)
	}

	// This is an optimization for when all of the span conditions must be met.
	// We simply move all iterators into the required list.
	if allConditions {
		required = append(required, optional...)
		optional = nil
	}

	return required, optional, nil
}

func createLinkIterators(makeIter, makeNilIter makeIterFn, conditions []traceql.Condition, allConditions, selectAll bool) (required, optional []parquetquery.Iterator, err error) {
	// TODO - Preserving compatibility with original fetch.
	// If there are no event-level conditions we do nothing.
	// Which means we are ignoring event data during select all.
	if len(conditions) == 0 {
		return nil, nil, nil
	}
	var genericConditions []traceql.Condition

	for _, cond := range conditions {
		switch cond.Attribute.Intrinsic {
		case traceql.IntrinsicLinkTraceID:
			pred, err := createBytesPredicate(cond.Op, cond.Operands, false)
			if err != nil {
				return nil, nil, err
			}
			if pred == nil {
				// This column isn't nullable, so a null here means the span didn't have any links at all, so skip them.
				pred = parquetquery.NewSkipNilsPredicate()
			}
			optional = append(optional, makeIter(columnPathLinkTraceID, pred, columnPathLinkTraceID))
			continue

		case traceql.IntrinsicLinkSpanID:
			pred, err := createBytesPredicate(cond.Op, cond.Operands, true)
			if err != nil {
				return nil, nil, err
			}
			if pred == nil {
				// This column isn't nullable, so a null here means the span didn't have any links at all, so skip them.
				pred = parquetquery.NewSkipNilsPredicate()
			}
			optional = append(optional, makeIter(columnPathLinkSpanID, pred, columnPathLinkSpanID))
			continue
		}

		if cond.Op == traceql.OpNotExists {
			// Generic attr doesn't exist
			pred := parquetquery.NewIncludeNilStringEqualPredicate([]byte(cond.Attribute.Name))
			optional = append(optional, makeNilIter(columnPathLinkAttrKey, pred, cond.Attribute.Name))
			continue
		}

		genericConditions = append(genericConditions, cond)
	}

	attrIter, err := createScopedAttributeIterator(
		makeIter, genericConditions, DefinitionLevelResourceSpansILSSpanLinkAttrs,
		columnPathLinkAttrKey,
		columnPathLinkAttrString,
		columnPathLinkAttrInt,
		columnPathLinkAttrDouble,
		columnPathLinkAttrBool,
		allConditions,
		selectAll,
		traceql.AttributeScopeLink,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("creating link attribute iterator: %w", err)
	}

	if attrIter != nil {
		optional = append(optional, attrIter)
	}

	if allConditions {
		required = append(required, optional...)
		optional = nil
	}

	return required, optional, nil
}

func createInstrumentationIterators(makeIter, makeNilIter makeIterFn, conditions []traceql.Condition, allConditions, selectAll bool) (required, optional []parquetquery.Iterator, err error) {
	var genericConditions []traceql.Condition
	for _, cond := range conditions {
		switch cond.Attribute.Intrinsic {
		case traceql.IntrinsicInstrumentationName:
			pred, err := createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, err
			}
			optional = append(optional, makeIter(columnPathInstrumentationName, pred, columnPathInstrumentationName))
			continue
		case traceql.IntrinsicInstrumentationVersion:
			pred, err := createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, err
			}
			optional = append(optional, makeIter(columnPathInstrumentationVersion, pred, columnPathInstrumentationVersion))
			continue
		}

		// check attr not exists
		if cond.Op == traceql.OpNotExists {
			// Generic attr doesn't exist
			pred := parquetquery.NewIncludeNilStringEqualPredicate([]byte(cond.Attribute.Name))
			optional = append(optional, makeNilIter(columnPathInstrumentationAttrKey, pred, cond.Attribute.Name))
			continue
		}

		// Else: generic attribute lookup
		genericConditions = append(genericConditions, cond)
	}

	if selectAll {
		for _, entry := range intrinsicColumnLookups {
			if entry.scope != intrinsicScopeInstrumentation {
				continue
			}
			optional = append(optional, makeIter(entry.columnPath, nil, entry.columnPath))
		}
	}

	attrIter, err := createScopedAttributeIterator(
		makeIter,
		genericConditions,
		DefinitionLevelInstrumentationScopeAttrs,
		columnPathInstrumentationAttrKey,
		columnPathInstrumentationAttrString,
		columnPathInstrumentationAttrInt,
		columnPathInstrumentationAttrDouble,
		columnPathInstrumentationAttrBool,
		allConditions,
		selectAll,
		traceql.AttributeScopeInstrumentation,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("creating instrumentation attribute iterator: %w", err)
	}
	if attrIter != nil {
		optional = append(optional, attrIter)
	}

	// This is an optimization for when all of the resource conditions must be met.
	// We simply move all iterators into the required list.
	if allConditions {
		required = append(required, optional...)
		optional = nil
	}

	return required, optional, nil
}

type scopedAttributeCollector struct {
	atRes parquetquery.IteratorResult
	at    attrVal

	strBuffer   []string
	intBuffer   []int
	floatBuffer []float64
	boolBuffer  []bool
}

var _ parquetquery.Collector = (*scopedAttributeCollector)(nil)

func newScopedAttributeCollector(scope traceql.AttributeScope) *scopedAttributeCollector {
	c := &scopedAttributeCollector{}
	c.at.a.Scope = scope
	c.atRes.AppendOtherValue("scopedAttribute", &c.at)
	return c
}

func (c *scopedAttributeCollector) String() string {
	return fmt.Sprintf("scopedAttributeCollector(%s)", c.at.a.Scope)
}

func (c *scopedAttributeCollector) Reset(rowNumber parquetquery.RowNumber) {
	c.atRes.RowNumber = rowNumber
	c.strBuffer = c.strBuffer[:0]
	c.intBuffer = c.intBuffer[:0]
	c.floatBuffer = c.floatBuffer[:0]
	c.boolBuffer = c.boolBuffer[:0]
}

func (c *scopedAttributeCollector) Collect(res *parquetquery.IteratorResult, _ any) {
	for _, e := range res.Entries {
		// Ignore nulls, this leaves val as the remaining found value,
		// or nil if the key was found but no matching values
		if e.Value.Kind() < 0 {
			continue
		}
		switch e.Key {
		case "key":
			c.at.a.Name = unsafeToString(e.Value.Bytes())
		case "string":
			c.strBuffer = append(c.strBuffer, unsafeToString(e.Value.Bytes()))
		case "int":
			c.intBuffer = append(c.intBuffer, int(e.Value.Int64()))
		case "float":
			c.floatBuffer = append(c.floatBuffer, e.Value.Double())
		case "bool":
			c.boolBuffer = append(c.boolBuffer, e.Value.Boolean())
		}
	}
}

func (c *scopedAttributeCollector) Result() *parquetquery.IteratorResult {
	c.at.mismatch = false
	// Assign value type based on length of the populated buffers.
	switch {
	// keep len == 1 cases first so we short-circuit early for non-array case
	case len(c.strBuffer) == 1:
		c.at.s = traceql.NewStaticString(c.strBuffer[0])
	case len(c.intBuffer) == 1:
		c.at.s = traceql.NewStaticInt(c.intBuffer[0])
	case len(c.floatBuffer) == 1:
		c.at.s = traceql.NewStaticFloat(c.floatBuffer[0])
	case len(c.boolBuffer) == 1:
		c.at.s = traceql.NewStaticBool(c.boolBuffer[0])
	case len(c.strBuffer) > 1:
		c.at.s = traceql.NewStaticStringArray(util.Clone(c.strBuffer))
	case len(c.intBuffer) > 1:
		c.at.s = traceql.NewStaticIntArray(util.Clone(c.intBuffer))
	case len(c.floatBuffer) > 1:
		c.at.s = traceql.NewStaticFloatArray(util.Clone(c.floatBuffer))
	case len(c.boolBuffer) > 1:
		c.at.s = traceql.NewStaticBooleanArray(util.Clone(c.boolBuffer))
	default:
		// Key existed, but its value did not match the pushed-down predicate.
		c.at.s = traceql.StaticNil
		c.at.mismatch = true
	}

	return &c.atRes
}

func (c *scopedAttributeCollector) Close() {
}

func createScopedAttributeIterator(makeIter makeIterFn, conditions []traceql.Condition,
	definitionLevel int,
	keyPath, strPath, intPath, floatPath, boolPath string,
	allConditions bool, selectAll bool, scope traceql.AttributeScope,
) (parquetquery.Iterator, error) {
	if selectAll {
		// Select all with no filtering
		// Levels such as resource/instrumentation/span may have no attributes. When that
		// occurs the columns are encoded as single null values, and the current attribute
		// collector reads them as Nils.  We could skip them in the attribute collector,
		// but this is more performant because it's at the lowest level.
		// Alternatively, JoinIterators don't pay attention to -1 (undefined) when checking
		// the definition level matches.  Fixing that would also work but would need wider testing first.
		skipNils := &parquetquery.SkipNilsPredicate{}

		return parquetquery.NewLeftJoinIterator(definitionLevel,
			nil, nil, nil,
			parquetquery.WithCollector(newScopedAttributeCollector(scope)),
			parquetquery.WithIterator(definitionLevel, makeIter(keyPath, skipNils, "key"), false, nil),
			parquetquery.WithIterator(definitionLevel, makeIter(strPath, skipNils, "string"), true, nil),
			parquetquery.WithIterator(definitionLevel, makeIter(intPath, skipNils, "int"), true, nil),
			parquetquery.WithIterator(definitionLevel, makeIter(floatPath, skipNils, "float"), true, nil),
			parquetquery.WithIterator(definitionLevel, makeIter(boolPath, skipNils, "bool"), true, nil),
			parquetquery.WithPool(pqAttrPool))
	}

	var (
		attrKeys        = []string{}
		attrStringPreds = []parquetquery.Predicate{}
		attrIntPreds    = []parquetquery.Predicate{}
		attrFltPreds    = []parquetquery.Predicate{}
		boolPreds       = []parquetquery.Predicate{}
	)
	for _, cond := range conditions {

		attrKeys = append(attrKeys, cond.Attribute.Name)

		switch cond.Op {
		case traceql.OpNone:
			// No filtering. Scan the value columns of the operand types if there are any, else
			// all of them since we don't know what type to expect.
			str, num, boolean := opNoneColumns(cond.Operands)
			if str {
				attrStringPreds = append(attrStringPreds, nil)
			}
			if num {
				attrIntPreds = append(attrIntPreds, nil)
				attrFltPreds = append(attrFltPreds, nil)
			}
			if boolean {
				boolPreds = append(boolPreds, nil)
			}
			continue
		case traceql.OpExists:
			// Similarly scan all value types, but we can skip nils.
			skipNils := &parquetquery.SkipNilsPredicate{}
			attrStringPreds = append(attrStringPreds, skipNils)
			attrIntPreds = append(attrIntPreds, skipNils)
			attrFltPreds = append(attrFltPreds, skipNils)
			boolPreds = append(boolPreds, skipNils)
			continue
		}

		switch cond.Operands[0].Type {

		case traceql.TypeString, traceql.TypeStringArray:
			pred, err := createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, fmt.Errorf("creating attribute predicate: %w", err)
			}
			attrStringPreds = append(attrStringPreds, pred)

		case traceql.TypeInt, traceql.TypeIntArray:
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, fmt.Errorf("creating attribute predicate: %w", err)
			}
			attrIntPreds = append(attrIntPreds, pred)

		case traceql.TypeFloat, traceql.TypeFloatArray:
			pred, err := createFloatPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, fmt.Errorf("creating attribute predicate: %w", err)
			}
			attrFltPreds = append(attrFltPreds, pred)

		case traceql.TypeBoolean, traceql.TypeBooleanArray:
			pred, err := createBoolPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, fmt.Errorf("creating attribute predicate: %w", err)
			}
			boolPreds = append(boolPreds, pred)
		}
	}

	var iters []parquetquery.Iterator

	if len(attrStringPreds) > 0 {
		iters = append(iters, makeIter(strPath, orIfNeeded(attrStringPreds), "string"))
	}
	if len(attrIntPreds) > 0 {
		iters = append(iters, makeIter(intPath, orIfNeeded(attrIntPreds), "int"))
	}
	if len(attrFltPreds) > 0 {
		iters = append(iters, makeIter(floatPath, orIfNeeded(attrFltPreds), "float"))
	}
	if len(boolPreds) > 0 {
		iters = append(iters, makeIter(boolPath, orIfNeeded(boolPreds), "bool"))
	}

	if len(iters) == 0 {
		// Nothing to read.
		return nil, nil
	}

	opts := []parquetquery.LeftJoinIteratorOption{
		parquetquery.WithIterator(definitionLevel, makeIter(keyPath, parquetquery.NewStringInPredicate(attrKeys), "key"), false, nil),
		parquetquery.WithPool(pqAttrPool),
		parquetquery.WithCollector(newScopedAttributeCollector(scope)),
	}
	if allConditions && len(iters) == 1 {
		// Add as required.
		opts = append(opts, parquetquery.WithIterator(definitionLevel, iters[0], false, nil))
	} else {
		// Add as optional.
		for _, iter := range iters {
			opts = append(opts, parquetquery.WithIterator(definitionLevel, iter, true, nil))
		}
	}
	return parquetquery.NewLeftJoinIterator(definitionLevel, nil, nil, nil, opts...)
}

// detachScopedAttributes wraps a scoped attribute iterator whose results a join or union holds while reading ahead.
func detachScopedAttributes(iter parquetquery.Iterator, err error) (parquetquery.Iterator, error) {
	if iter == nil || err != nil {
		return iter, err
	}
	return &detachedScopedAttributeIterator{Iterator: iter}, nil
}

// detachedScopedAttributeIterator copies each result, because scopedAttributeCollector reuses it for every row.
type detachedScopedAttributeIterator struct {
	parquetquery.Iterator
}

func (i *detachedScopedAttributeIterator) Next() (*parquetquery.IteratorResult, error) {
	return detachScopedAttributeResult(i.Iterator.Next())
}

func (i *detachedScopedAttributeIterator) SeekTo(t parquetquery.RowNumber, definitionLevel int) (*parquetquery.IteratorResult, error) {
	return detachScopedAttributeResult(i.Iterator.SeekTo(t, definitionLevel))
}

func detachScopedAttributeResult(res *parquetquery.IteratorResult, err error) (*parquetquery.IteratorResult, error) {
	if res == nil || err != nil {
		return res, err
	}

	out := &parquetquery.IteratorResult{RowNumber: res.RowNumber}
	for _, e := range res.OtherEntries {
		v := e.Value
		if a, ok := v.(*attrVal); ok {
			v = &attrVal{a: a.a, s: a.s.Clone(), mismatch: a.mismatch}
		}
		out.AppendOtherValue(e.Key, v)
	}
	return out, nil
}

type spanCollector2 struct {
	minAttributes           int
	nestedSetLeftExplicit   bool
	nestedSetRightExplicit  bool
	nestedSetParentExplicit bool

	secondPass    traceql.SecondPassFn
	spansetBuffer *traceql.Spanset

	at    span
	atRes parquetquery.IteratorResult

	// The first-pass span carries trace and resource attributes that are the same for every
	// span in the trace or batch, so they are copied once, not once per span.
	firstPassTraceCopied    bool
	firstPassResourceCopied bool

	// The elements of a dedicated column list can arrive in separate results. listAttrs[listIdx] is the value
	// that the last dedicated entry was added to, listRow the row number of that entry, and listStrs or
	// listInts hold the elements of the value once it is an array.
	listAttrs *[]attrVal
	listIdx   int
	listRow   parquetquery.RowNumber
	listStrs  []string
	listInts  []int

	name string
}

var _ parquetquery.Collector = (*spanCollector2)(nil)

func (c *spanCollector2) String() string {
	return fmt.Sprintf("spanCollector(%d)", c.minAttributes)
}

func newSpanCollector2() *spanCollector2 {
	c := &spanCollector2{}

	// We always return this result with the same span.
	c.atRes.AppendOtherValue(otherEntrySpanKey, &c.at)

	// We always return this spanset with the 1 span.
	c.spansetBuffer = &traceql.Spanset{
		Spans: make([]traceql.Span, 1),
	}
	c.spansetBuffer.Spans[0] = &c.at

	return c
}

func (c *spanCollector2) Reset(rowNumber parquetquery.RowNumber) {
	switch {
	case rowNumber[DefinitionLevelTrace] != c.at.rowNum[DefinitionLevelTrace]:
		// New trace
		c.at.traceAttrs = c.at.traceAttrs[:0]
		c.firstPassTraceCopied = false
		clear(c.spansetBuffer.ServiceStats)
		c.spansetBuffer.StartTimeUnixNanos = 0
		fallthrough
	case rowNumber[DefinitionLevelResourceSpans] != c.at.rowNum[DefinitionLevelResourceSpans]:
		// New batch
		c.at.resourceAttrs = c.at.resourceAttrs[:0]
		c.firstPassResourceCopied = false
		fallthrough
	case rowNumber[DefinitionLevelInstrumentationScope] != c.at.rowNum[DefinitionLevelInstrumentationScope]:
		// New instrumentation scope
		c.at.instrumentationAttrs = c.at.instrumentationAttrs[:0]
		fallthrough
	case rowNumber[DefinitionLevelResourceSpansILSSpan] != c.at.rowNum[DefinitionLevelResourceSpansILSSpan]:
		// New span
		// Reset all fields, except preserve attribute buffers.
		// Span-level attribute buffers are reset.
		c.at.id = nil
		c.at.startTimeUnixNanos = 0
		c.at.durationNanos = 0
		c.at.nestedSetParent = 0
		c.at.nestedSetLeft = 0
		c.at.nestedSetRight = 0
		c.at.spanAttrs = c.at.spanAttrs[:0]
		c.at.eventAttrs = c.at.eventAttrs[:0]
		c.at.linkAttrs = c.at.linkAttrs[:0]
	}
	c.at.rowNum = rowNumber
	c.atRes.RowNumber = rowNumber
	c.listAttrs = nil
}

func (c *spanCollector2) Collect(res *parquetquery.IteratorResult, param any) {
	sp := &c.at

	if len(res.OtherEntries) > 0 {
		e := res.OtherEntries[0]
		switch v := e.Value.(type) {
		case *span:
			// Copy data from first pass span to this one.
			sp.rowNum = v.rowNum
			sp.id = v.id
			sp.startTimeUnixNanos = v.startTimeUnixNanos
			sp.durationNanos = v.durationNanos
			sp.spanAttrs = append(sp.spanAttrs, v.spanAttrs...)
			if !c.firstPassTraceCopied {
				sp.traceAttrs = append(sp.traceAttrs, v.traceAttrs...)
				c.firstPassTraceCopied = true
			}
			if !c.firstPassResourceCopied {
				sp.resourceAttrs = append(sp.resourceAttrs, v.resourceAttrs...)
				c.firstPassResourceCopied = true
			}
			sp.eventAttrs = append(sp.eventAttrs, v.eventAttrs...)
			sp.linkAttrs = append(sp.linkAttrs, v.linkAttrs...)
			sp.nestedSetParent = v.nestedSetParent
			sp.nestedSetLeft = v.nestedSetLeft
			sp.nestedSetRight = v.nestedSetRight
		case traceql.Static:
			switch {
			case res.RowNumber[DefinitionLevelResourceSpansILSSpanAttrs] >= 0:
				sp.spanAttrs = append(sp.spanAttrs, attrVal{
					a:        newSpanAttr(e.Key),
					s:        v,
					mismatch: v.Type == traceql.TypeNil,
				})
			case res.RowNumber[DefinitionLevelResourceSpans] >= 0:
				sp.resourceAttrs = append(sp.resourceAttrs, attrVal{
					a:        traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, e.Key),
					s:        v,
					mismatch: v.Type == traceql.TypeNil,
				})
			default:
				panic("unhandled static value: " + e.Key)
			}
		case *event:
			sp.setEventAttrs(v.attrs)
			putEvent(v)
		case *link:
			sp.setLinkAttrs(v.attrs)
			putLink(v)
		case *attrVal:
			switch v.a.Scope {
			case traceql.AttributeScopeTrace:
				sp.traceAttrs = append(sp.traceAttrs, *v)
			case traceql.AttributeScopeResource:
				sp.resourceAttrs = append(sp.resourceAttrs, *v)
			case traceql.AttributeScopeSpan:
				sp.spanAttrs = append(sp.spanAttrs, *v)
			case traceql.AttributeScopeEvent:
				sp.eventAttrs = append(sp.eventAttrs, *v)
			case traceql.AttributeScopeLink:
				sp.linkAttrs = append(sp.linkAttrs, *v)
			case traceql.AttributeScopeInstrumentation:
				sp.instrumentationAttrs = append(sp.instrumentationAttrs, *v)
			default:
				panic("unhandled scopedAttribute: " + v.a.Scope.String())
			}
		case traceql.ServiceStats:
			if c.spansetBuffer.ServiceStats == nil {
				c.spansetBuffer.ServiceStats = map[string]traceql.ServiceStats{}
			}
			c.spansetBuffer.ServiceStats[e.Key] = v
		default:
			panic("unhandled other entry value type: " + "key:" + e.Key)
		}
	}

	var durationNanos uint64

	// Merge all individual columns into the span
	if len(res.Entries) > 0 {
		// for _, kv := range res.Entries {
		kv := res.Entries[0]
		switch kv.Key {
		// --------------------
		// Trace-level columns:
		// --------------------
		case columnPathRootSpanName:
			sp.traceAttrs = append(sp.traceAttrs, attrVal{a: traceql.IntrinsicTraceRootSpanAttribute, s: traceql.NewStaticString(unsafeToString(kv.Value.Bytes()))})
		case columnPathRootServiceName:
			sp.traceAttrs = append(sp.traceAttrs, attrVal{a: traceql.IntrinsicTraceRootServiceAttribute, s: traceql.NewStaticString(unsafeToString(kv.Value.Bytes()))})
		case columnPathTraceID:
			sp.traceAttrs = append(sp.traceAttrs, attrVal{a: traceql.IntrinsicTraceIDAttribute, s: traceql.NewStaticString(util.TraceIDToHexString(kv.Value.ByteArray()))})
		case columnPathDurationNanos:
			sp.traceAttrs = append(sp.traceAttrs, attrVal{a: traceql.IntrinsicTraceDurationAttribute, s: traceql.NewStaticDuration(time.Duration(kv.Value.Uint64()))})
		case columnPathStartTimeUnixNano:
			c.spansetBuffer.StartTimeUnixNanos = kv.Value.Uint64()
		case columnPathEndTimeUnixNano:
			// TODO
			return
		// --------------------
		// Span-level columns:
		// --------------------
		case columnPathSpanID:
			sp.id = kv.Value.ByteArray()
			sp.addSpanAttr(traceql.IntrinsicSpanIDAttribute, traceql.NewStaticString(util.SpanIDToHexString(kv.Value.ByteArray())))
		case columnPathSpanParentSpanID:
			sp.addSpanAttr(traceql.IntrinsicParentIDAttribute, traceql.NewStaticString(util.SpanIDToHexString(kv.Value.ByteArray())))
		case columnPathSpanStartTime:
			sp.startTimeUnixNanos = kv.Value.Uint64()
		case columnPathSpanStartRounded15:
			sp.startTimeUnixNanos = intervalMapper15Seconds.TimestampOf(int(kv.Value.Int64()))
		case columnPathSpanStartRounded60:
			sp.startTimeUnixNanos = intervalMapper60Seconds.TimestampOf(int(kv.Value.Int64()))
		case columnPathSpanStartRounded300:
			sp.startTimeUnixNanos = intervalMapper300Seconds.TimestampOf(int(kv.Value.Int64()))
		case columnPathSpanStartRounded3600:
			sp.startTimeUnixNanos = intervalMapper3600Seconds.TimestampOf(int(kv.Value.Int64()))
		case columnPathSpanChildCount:
			sp.addSpanAttr(traceql.IntrinsicChildCountAttribute, traceql.NewStaticInt(int(kv.Value.Int32())))
		case columnPathSpanTraceState:
			// Parse OTel probability sampling threshold once per span. When
			// the tracestate carries an OTEP-235 R-value (`rv:` field), we
			// use it to stochastically round the multiplier to an integer
			// so count-style aggregates emit whole-number contributions.
			// Falls back to the raw float multiplier when no R-value is
			// present, and to 1.0 when the tracestate is absent or
			// unparseable. Also surfaced as a span attribute so the engine
			// reads it via AttributeFor and it counts toward attributesMatched().
			m := sampling.MultiplierFromTraceState(unsafeToString(kv.Value.Bytes()))
			if m <= 0 {
				m = 1.0
			}
			sp.addSpanAttr(traceql.IntrinsicSpanMultiplierAttribute, traceql.NewStaticFloat(m))
		case columnPathSpanDuration:
			durationNanos = kv.Value.Uint64()
			sp.durationNanos = durationNanos
			sp.addSpanAttr(traceql.IntrinsicDurationAttribute, traceql.NewStaticDuration(time.Duration(durationNanos)))
		case ColumnPathSpanName:
			sp.addSpanAttr(traceql.IntrinsicNameAttribute, traceql.NewStaticString(unsafeToString(kv.Value.Bytes())))
		case columnPathSpanStatusCode:
			sp.addSpanAttr(traceql.IntrinsicStatusAttribute, traceql.NewStaticStatus(otlpStatusToTraceqlStatus(kv.Value.Uint64())))
		case columnPathSpanStatusMessage:
			sp.addSpanAttr(traceql.IntrinsicStatusMessageAttribute, traceql.NewStaticString(unsafeToString(kv.Value.Bytes())))
		case columnPathSpanKind:
			sp.addSpanAttr(traceql.IntrinsicKindAttribute, traceql.NewStaticKind(otlpKindToTraceqlKind(kv.Value.Uint64())))
		case columnPathSpanParentID:
			sp.nestedSetParent = kv.Value.Int32()
			if c.nestedSetParentExplicit {
				sp.addSpanAttr(traceql.IntrinsicNestedSetParentAttribute, traceql.NewStaticInt(int(kv.Value.Int32())))
			}
		case columnPathSpanNestedSetLeft:
			sp.nestedSetLeft = kv.Value.Int32()
			if c.nestedSetLeftExplicit {
				sp.addSpanAttr(traceql.IntrinsicNestedSetLeftAttribute, traceql.NewStaticInt(int(kv.Value.Int32())))
			}
		case columnPathSpanNestedSetRight:
			sp.nestedSetRight = kv.Value.Int32()
			if c.nestedSetRightExplicit {
				sp.addSpanAttr(traceql.IntrinsicNestedSetRightAttribute, traceql.NewStaticInt(int(kv.Value.Int32())))
			}
		// -------------------------
		// Instrumentation-level columns:
		// -------------------------
		case columnPathInstrumentationName:
			sp.instrumentationAttrs = append(sp.instrumentationAttrs, attrVal{a: traceql.IntrinsicInstrumentationNameAttribute, s: traceql.NewStaticString(unsafeToString(kv.Value.Bytes()))})
		case columnPathInstrumentationVersion:
			sp.instrumentationAttrs = append(sp.instrumentationAttrs, attrVal{a: traceql.IntrinsicInstrumentationVersionAttribute, s: traceql.NewStaticString(unsafeToString(kv.Value.Bytes()))})
		// -------------------------
		// Resource-level columns:
		// -------------------------
		case ColumnPathResourceServiceName:
			sp.resourceAttrs = append(sp.resourceAttrs, attrVal{
				a: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "service.name"),
				s: traceql.NewStaticString(unsafeToString(kv.Value.Bytes())),
			})
		// --------------------
		// Event-level columns:
		// --------------------
		// These columns aren't nullable, so a null here means the span didn't have any events at all, so skip them.
		case ColumnPathEventName:
			if !kv.Value.IsNull() {
				sp.eventAttrs = append(sp.eventAttrs, attrVal{
					a: traceql.NewIntrinsic(traceql.IntrinsicEventName),
					s: traceql.NewStaticString(unsafeToString(kv.Value.Bytes())),
				})
			}
		case columnPathEventTimeSinceStart:
			if !kv.Value.IsNull() {
				sp.eventAttrs = append(sp.eventAttrs, attrVal{
					a: traceql.IntrinsicEventTimeSinceStartAttribute,
					s: traceql.NewStaticDuration(time.Duration(kv.Value.Int64())),
				})
			}
		// --------------------
		// Link-level columns:
		// --------------------
		// These columns aren't nullable, so a null here means the span didn't have any links at all, so skip them.
		case columnPathLinkTraceID:
			if !kv.Value.IsNull() {
				sp.linkAttrs = append(sp.linkAttrs, attrVal{
					a: traceql.NewIntrinsic(traceql.IntrinsicLinkTraceID),
					s: traceql.NewStaticString(util.TraceIDToHexString(kv.Value.Bytes())),
				})
			}
		case columnPathLinkSpanID:
			if !kv.Value.IsNull() {
				sp.linkAttrs = append(sp.linkAttrs, attrVal{
					a: traceql.NewIntrinsic(traceql.IntrinsicLinkSpanID),
					s: traceql.NewStaticString(util.SpanIDToHexString(kv.Value.Bytes())),
				})
			}
		// --------------------
		// --------------------
		default:
			// Decomposed attributes from dedicated columns. An existence iterator delivers all elements of a
			// list in one result, the other iterators one element per result.
			scope := param.(traceql.AttributeScope)
			var attrs *[]attrVal
			listLevel := -1
			switch scope {
			case traceql.AttributeScopeTrace:
				attrs = &sp.traceAttrs
			case traceql.AttributeScopeResource:
				attrs = &sp.resourceAttrs
				listLevel = DefinitionLevelResourceAttrs
			case traceql.AttributeScopeSpan:
				attrs = &sp.spanAttrs
				listLevel = DefinitionLevelResourceSpansILSSpanAttrs
			case traceql.AttributeScopeEvent:
				attrs = &sp.eventAttrs
				listLevel = DefinitionLevelResourceSpansILSSpanEventAttrs
			case traceql.AttributeScopeLink:
				attrs = &sp.linkAttrs
			case traceql.AttributeScopeInstrumentation:
				attrs = &sp.instrumentationAttrs
			default:
				panic("unhandled scopedAttribute: " + scope.String())
			}

			for _, e := range res.Entries {
				x := attrVal{
					a: traceql.NewScopedAttribute(scope, false, e.Key),
				}
				if e.Value.RepetitionLevel() == listLevel && c.extendList(attrs, x.a, e.Value, res.RowNumber, listLevel) {
					continue
				}

				switch e.Value.Kind() {
				case parquet.Boolean:
					x.s = traceql.NewStaticBool(e.Value.Boolean())
				case parquet.Int32, parquet.Int64:
					x.s = traceql.NewStaticInt(int(e.Value.Int64()))
				case parquet.Float:
					x.s = traceql.NewStaticFloat(e.Value.Double())
				case parquet.ByteArray:
					x.s = traceql.NewStaticString(unsafeToString(e.Value.Bytes()))
				default:
					if e.Value.IsNull() {
						// Record the null/missing-attribute match with StaticNil (mismatch: false)
						// so minAttributes counts it while AttributeFor treats the attribute as absent.
						x.s = traceql.StaticNil
					} else {
						panic("unhandled attribute value kind: " + e.Value.Kind().String())
					}
				}

				// A dedicated column nil must not hide a value of another type read from generic attributes.
				if e.Value.IsNull() && hasAttr(*attrs, x.a) {
					continue
				}
				*attrs = append(*attrs, x)
				c.listAttrs, c.listIdx, c.listRow = attrs, len(*attrs)-1, res.RowNumber
			}
		}
	}
}

// extendList appends v to the value of a, if that value is the last one in attrs, was added by the entry
// before and belongs to the same list. The first element of a list can be filtered out, so the row number
// must show that both elements have the same parent. The second element turns the scalar into an array
// with new storage, later elements are appended.
func (c *spanCollector2) extendList(attrs *[]attrVal, a traceql.Attribute, v parquet.Value, rowNumber parquetquery.RowNumber, listLevel int) bool {
	if c.listAttrs != attrs || c.listIdx != len(*attrs)-1 || (*attrs)[c.listIdx].a != a ||
		!parquetquery.EqualRowNumber(listLevel-1, c.listRow, rowNumber) {
		return false
	}

	last := &(*attrs)[c.listIdx]
	switch last.s.Type {
	case traceql.TypeString:
		c.listStrs = []string{last.s.EncodeToString(false), unsafeToString(v.Bytes())}
		last.s = traceql.NewStaticStringArray(c.listStrs)
	case traceql.TypeStringArray:
		c.listStrs = append(c.listStrs, unsafeToString(v.Bytes()))
		last.s = traceql.NewStaticStringArray(c.listStrs)
	case traceql.TypeInt:
		first, _ := last.s.Int()
		c.listInts = []int{first, int(v.Int64())}
		last.s = traceql.NewStaticIntArray(c.listInts)
	case traceql.TypeIntArray:
		c.listInts = append(c.listInts, int(v.Int64()))
		last.s = traceql.NewStaticIntArray(c.listInts)
	default:
		return false
	}
	return true
}

func (c *spanCollector2) Result() *parquetquery.IteratorResult {
	if c.minAttributes > 0 && !c.at.hasAtLeast(c.minAttributes) {
		return nil
	}

	if c.secondPass != nil {
		out, _ := c.secondPass(c.spansetBuffer)
		if len(out) == 0 {
			return nil
		}
	}

	return &c.atRes
}

func (c *spanCollector2) Close() {
}
