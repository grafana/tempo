package vparquet5

import (
	"context"
	"fmt"

	"github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/parquet-go/parquet-go"
)

// attributeIndexPlanner decides per iterator whether to prune via the directory,
// stream from attribute.index, or fall back to Parquet based on compressed byte cost.
type attributeIndexPlanner struct {
	ctx        context.Context
	reader     *attributeIndexReader
	expReader  *expAttributeIndexReader
	job        attributeIndexJob
	pf         *parquet.File
	forceIndex bool

	// Optional experimental hooks for row-group bitset pruning and value-major inverted postings.
	pruneRowGroups func(req traceql.FetchSpansRequest, rgs []parquet.RowGroup, dc backend.DedicatedColumns) ([]parquet.RowGroup, error)
	wrapMakeIter   func(base makeIterFn, rgs []parquet.RowGroup) makeIterFn
	planExpGeneric func(spec attributeIndexIteratorSpec, keyPath string, valPaths []string) (parquetquery.Iterator, bool, error)
	expHasGeneric  func(scope attributeIndexScope, key string) bool
	expHasAny      func(scope attributeIndexScope, key string) bool
}

func (b *backendBlock) openAttributeIndexPlanner(ctx context.Context, pf *parquet.File, opts common.SearchOptions) (*attributeIndexPlanner, error) {
	if opts.AttributeIndexSize == 0 {
		return nil, nil
	}
	index, expIndex, err := b.getAnyAttributeIndex(ctx, opts)
	if err != nil {
		return nil, err
	}
	if expIndex != nil {
		startRG := 0
		if opts.TotalPages > 0 && opts.StartPage > 0 {
			startRG = opts.StartPage
		}
		return expIndex.newExpPlanner(ctx, pf, b.meta.DedicatedColumns, startRG), nil
	}
	if !index.hasIterators() {
		return nil, nil
	}
	job, err := index.job(opts)
	if err != nil {
		return nil, err
	}
	return &attributeIndexPlanner{
		ctx:    ctx,
		reader: index,
		job:    job,
		pf:     pf,
	}, nil
}

func attributeIndexScopeForKeyPath(keyPath string) (attributeIndexScope, bool) {
	switch keyPath {
	case FieldResourceAttrKey:
		return attributeIndexScopeResource, true
	case columnPathInstrumentationAttrKey:
		return attributeIndexScopeInstrumentation, true
	case FieldSpanAttrKey:
		return attributeIndexScopeSpan, true
	case columnPathEventAttrKey:
		return attributeIndexScopeEvent, true
	case columnPathLinkAttrKey:
		return attributeIndexScopeLink, true
	default:
		return 0, false
	}
}

// isCleanDedicatedKey reports whether keyName has zero generic attributes at the scope of keyPath
// across the entire block, allowing #8109 dedicated existence/select/by paths to skip generic scans.
func (p *attributeIndexPlanner) isCleanDedicatedKey(keyPath, keyName string) bool {
	if p == nil {
		return false
	}
	scope, ok := attributeIndexScopeForKeyPath(keyPath)
	if !ok {
		return false
	}
	if p.expHasGeneric != nil {
		return !p.expHasGeneric(scope, keyName)
	}
	if p.reader == nil || !p.reader.hasIterators() {
		return false
	}
	if p.reader.hasGenericKey(scope, keyName) {
		return false
	}
	p.reader.dedicatedPrunedClean.Add(1)
	return true
}

func isPositiveUnscopedNarrowable(op traceql.Operator) bool {
	switch op {
	case traceql.OpEqual, traceql.OpExists,
		traceql.OpGreater, traceql.OpGreaterEqual,
		traceql.OpLess, traceql.OpLessEqual,
		traceql.OpRegex, traceql.OpIn, traceql.OpRegexMatchAny:
		return true
	default:
		return false
	}
}

// resolveUnscopedScope uses the cached attribute.index directory to narrow an unscoped positive
// condition (.k OP v) to a single scope when the block proves the key cannot exist in the other scope.
// Returns (resolvedScope, narrowed). When narrowed is false, the caller keeps the condition mingled
// across both span and resource scopes (preserving span-shadows-resource LeftJoin semantics).
func (p *attributeIndexPlanner) resolveUnscopedScope(cond traceql.Condition) (traceql.AttributeScope, bool) {
	if p == nil {
		return traceql.AttributeScopeNone, false
	}
	if cond.Attribute.Scope != traceql.AttributeScopeNone || cond.Attribute.Intrinsic != traceql.IntrinsicNone {
		return traceql.AttributeScopeNone, false
	}
	if !isPositiveUnscopedNarrowable(cond.Op) {
		return traceql.AttributeScopeNone, false
	}
	var inSpan, inRes bool
	if p.expHasAny != nil {
		inSpan = p.expHasAny(attributeIndexScopeSpan, cond.Attribute.Name)
		inRes = p.expHasAny(attributeIndexScopeResource, cond.Attribute.Name)
	} else {
		if p.reader == nil || !p.reader.hasIterators() {
			return traceql.AttributeScopeNone, false
		}
		inSpan = p.reader.hasAnyKey(attributeIndexScopeSpan, cond.Attribute.Name)
		inRes = p.reader.hasAnyKey(attributeIndexScopeResource, cond.Attribute.Name)
	}
	switch {
	case inSpan && !inRes:
		if p.reader != nil {
			p.reader.unscopedNarrowed.Add(1)
		}
		return traceql.AttributeScopeSpan, true
	case !inSpan && inRes:
		if p.reader != nil {
			p.reader.unscopedNarrowed.Add(1)
		}
		return traceql.AttributeScopeResource, true
	case !inSpan && !inRes:
		if p.reader != nil {
			p.reader.unscopedNarrowed.Add(1)
		}
		return traceql.AttributeScopeSpan, true
	default:
		return traceql.AttributeScopeNone, false
	}
}

// definedAtLevelIterator filters a nil-value dedicated column iterator to rows where the
// owning scope at definitionLevel actually exists (RowNumber[definitionLevel] >= 0).
// Without this, spans with zero events would match event.foo = nil.
type definedAtLevelIterator struct {
	inner           parquetquery.Iterator
	definitionLevel int
}

func newDefinedAtLevelIterator(inner parquetquery.Iterator, definitionLevel int) parquetquery.Iterator {
	return &definedAtLevelIterator{inner: inner, definitionLevel: definitionLevel}
}

func (d *definedAtLevelIterator) Next() (*parquetquery.IteratorResult, error) {
	for {
		res, err := d.inner.Next()
		if err != nil || res == nil {
			return res, err
		}
		if res.RowNumber[d.definitionLevel] >= 0 {
			return res, nil
		}
	}
}

func (d *definedAtLevelIterator) SeekTo(to parquetquery.RowNumber, definitionLevel int) (*parquetquery.IteratorResult, error) {
	res, err := d.inner.SeekTo(to, definitionLevel)
	for err == nil && res != nil && res.RowNumber[d.definitionLevel] < 0 {
		res, err = d.inner.Next()
	}
	return res, err
}

func (d *definedAtLevelIterator) Close()         { d.inner.Close() }
func (d *definedAtLevelIterator) String() string { return d.inner.String() }

func (p *attributeIndexPlanner) planAttributeIterator(
	attrKeys []string,
	strPred, intPred, fltPred, boolPred parquetquery.Predicate,
	hasStr, hasInt, hasFlt, hasBool bool,
	innerJoin bool,
	definitionLevel int,
	keyPath, strPath, intPath, floatPath, boolPath string,
	groupPred parquetquery.GroupPredicate,
	collector parquetquery.Collector,
) (parquetquery.Iterator, bool, error) {
	if p == nil || (p.planExpGeneric == nil && (p.reader == nil || !p.reader.hasIterators())) {
		return nil, false, nil
	}
	scope, ok := attributeIndexScopeForKeyPath(keyPath)
	if !ok {
		return nil, false, nil
	}

	spec := attributeIndexIteratorSpec{
		scope:           scope,
		definitionLevel: definitionLevel,
		keys:            attrKeys,
		innerJoin:       innerJoin,
		selectKey:       "key",
		groupPred:       groupPred,
		collector:       collector,
	}
	var valPaths []string
	if hasStr {
		spec.hasPred[attributeIndexString] = true
		spec.preds[attributeIndexString] = strPred
		spec.selectVal[attributeIndexString] = "string"
		valPaths = append(valPaths, strPath)
	}
	if hasInt {
		spec.hasPred[attributeIndexInt] = true
		spec.preds[attributeIndexInt] = intPred
		spec.selectVal[attributeIndexInt] = "int"
		valPaths = append(valPaths, intPath)
	}
	if hasFlt {
		spec.hasPred[attributeIndexDouble] = true
		spec.preds[attributeIndexDouble] = fltPred
		spec.selectVal[attributeIndexDouble] = "float"
		valPaths = append(valPaths, floatPath)
	}
	if hasBool {
		spec.hasPred[attributeIndexBool] = true
		spec.preds[attributeIndexBool] = boolPred
		spec.selectVal[attributeIndexBool] = "bool"
		valPaths = append(valPaths, boolPath)
	}

	if p.planExpGeneric != nil {
		return p.planExpGeneric(spec, keyPath, valPaths)
	}

	iter, err := p.reader.newAttributeIndexIterator(p.ctx, spec, p.job, p.pf, keyPath, valPaths, p.forceIndex)
	if err != nil {
		return nil, false, err
	}
	if iter == nil {
		return nil, false, nil
	}
	return iter, true, nil
}

func (p *attributeIndexPlanner) planDistinctCondition(
	keyName string,
	vt attributeIndexValueType,
	pred parquetquery.Predicate,
	definitionLevel int,
	keyPath, valPath string,
	selectKey, selectVal string,
) (parquetquery.Iterator, bool, error) {
	if p == nil || p.reader == nil || !p.reader.hasIterators() {
		return nil, false, nil
	}
	scope, ok := attributeIndexScopeForKeyPath(keyPath)
	if !ok {
		return nil, false, nil
	}

	spec := attributeIndexIteratorSpec{
		scope:           scope,
		definitionLevel: definitionLevel,
		keys:            []string{keyName},
		innerJoin:       true,
		selectKey:       selectKey,
	}
	spec.hasPred[vt] = true
	spec.preds[vt] = pred
	spec.selectVal[vt] = selectVal

	iter, err := p.reader.newAttributeIndexIterator(p.ctx, spec, p.job, p.pf, keyPath, []string{valPath}, p.forceIndex)
	if err != nil {
		return nil, false, err
	}
	if iter == nil {
		return nil, false, nil
	}
	return iter, true, nil
}

func (p *attributeIndexPlanner) planGenericKeyExists(keyName string, definitionLevel int, keyPath string) (parquetquery.Iterator, bool, error) {
	if p == nil || p.reader == nil || !p.reader.hasIterators() {
		return nil, false, nil
	}
	scope, ok := attributeIndexScopeForKeyPath(keyPath)
	if !ok {
		return nil, false, nil
	}
	spec := attributeIndexIteratorSpec{
		scope:           scope,
		definitionLevel: definitionLevel,
		keys:            []string{keyName},
		innerJoin:       false,
	}
	iter, err := p.reader.newAttributeIndexIterator(p.ctx, spec, p.job, p.pf, keyPath, nil, p.forceIndex)
	if err != nil {
		return nil, false, err
	}
	if iter == nil {
		return nil, false, nil
	}
	return iter, true, nil
}

// buildAttributePredicates parses TraceQL conditions into per-type Parquet predicates for an attribute iterator.
func buildAttributePredicates(conditions []traceql.Condition) (
	attrKeys []string,
	strPreds, intPreds, fltPreds, boolPreds []parquetquery.Predicate,
	err error,
) {
	skipNils := &parquetquery.SkipNilsPredicate{}
	for _, cond := range conditions {
		attrKeys = append(attrKeys, cond.Attribute.Name)

		switch cond.Op {
		case traceql.OpNone:
			strPreds = append(strPreds, nil)
			intPreds = append(intPreds, nil)
			fltPreds = append(fltPreds, nil)
			boolPreds = append(boolPreds, nil)
			continue
		case traceql.OpExists:
			strPreds = append(strPreds, skipNils)
			intPreds = append(intPreds, skipNils)
			fltPreds = append(fltPreds, skipNils)
			boolPreds = append(boolPreds, skipNils)
			continue
		}

		switch cond.Operands[0].Type {
		case traceql.TypeString, traceql.TypeStringArray:
			pred, err := createStringPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, nil, nil, nil, fmt.Errorf("creating attribute predicate: %w", err)
			}
			strPreds = append(strPreds, pred)
		case traceql.TypeInt, traceql.TypeIntArray:
			pred, err := createIntPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, nil, nil, nil, fmt.Errorf("creating attribute predicate: %w", err)
			}
			intPreds = append(intPreds, pred)
		case traceql.TypeFloat, traceql.TypeFloatArray:
			pred, err := createFloatPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, nil, nil, nil, fmt.Errorf("creating attribute predicate: %w", err)
			}
			fltPreds = append(fltPreds, pred)
		case traceql.TypeBoolean, traceql.TypeBooleanArray:
			pred, err := createBoolPredicate(cond.Op, cond.Operands)
			if err != nil {
				return nil, nil, nil, nil, nil, fmt.Errorf("creating attribute predicate: %w", err)
			}
			boolPreds = append(boolPreds, pred)
		}
	}
	return attrKeys, strPreds, intPreds, fltPreds, boolPreds, nil
}
