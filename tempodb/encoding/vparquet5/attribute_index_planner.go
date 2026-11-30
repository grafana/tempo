package vparquet5

import (
	"context"

	"github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/parquet-go/parquet-go"
)

const (
	attrIndexSelectKey    = "key"
	attrIndexSelectString = "string"
	attrIndexSelectInt    = "int"
	attrIndexSelectFloat  = "float"
	attrIndexSelectBool   = "bool"
)

// attributeIndexPlanner decides per iterator whether to prune via the directory,
// stream from attribute.index, or fall back to Parquet based on compressed byte cost.
type attributeIndexPlanner struct {
	ctx        context.Context
	reader     *attributeIndexReader
	job        attributeIndexJob
	pf         *parquet.File
	forceIndex bool
}

func (b *backendBlock) openAttributeIndexPlanner(ctx context.Context, pf *parquet.File, opts common.SearchOptions) (*attributeIndexPlanner, error) {
	if opts.AttributeIndexSize == 0 {
		return nil, nil
	}
	index, err := b.getAttributeIndex(ctx, opts)
	if err != nil {
		return nil, err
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
	if p == nil || !p.reader.hasIterators() {
		return false
	}
	scope, ok := attributeIndexScopeForKeyPath(keyPath)
	if !ok {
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
	if p == nil || !p.reader.hasIterators() {
		return traceql.AttributeScopeNone, false
	}
	if cond.Attribute.Scope != traceql.AttributeScopeNone || cond.Attribute.Intrinsic != traceql.IntrinsicNone {
		return traceql.AttributeScopeNone, false
	}
	if !isPositiveUnscopedNarrowable(cond.Op) {
		return traceql.AttributeScopeNone, false
	}
	inSpan := p.reader.hasAnyKey(attributeIndexScopeSpan, cond.Attribute.Name)
	inRes := p.reader.hasAnyKey(attributeIndexScopeResource, cond.Attribute.Name)
	switch {
	case inSpan && !inRes:
		p.reader.unscopedNarrowed.Add(1)
		return traceql.AttributeScopeSpan, true
	case !inSpan && inRes:
		p.reader.unscopedNarrowed.Add(1)
		return traceql.AttributeScopeResource, true
	case !inSpan && !inRes:
		p.reader.unscopedNarrowed.Add(1)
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
) (parquetquery.Iterator, bool) {
	if p == nil || !p.reader.hasIterators() {
		return nil, false
	}
	scope, ok := attributeIndexScopeForKeyPath(keyPath)
	if !ok {
		return nil, false
	}

	spec := attributeIndexIteratorSpec{
		scope:           scope,
		definitionLevel: definitionLevel,
		keys:            attrKeys,
		innerJoin:       innerJoin,
		selectKey:       attrIndexSelectKey,
		groupPred:       groupPred,
		collector:       collector,
	}
	var valPaths []string
	if hasStr {
		spec.hasPred[attributeIndexString] = true
		spec.preds[attributeIndexString] = strPred
		spec.selectVal[attributeIndexString] = attrIndexSelectString
		valPaths = append(valPaths, strPath)
	}
	if hasInt {
		spec.hasPred[attributeIndexInt] = true
		spec.preds[attributeIndexInt] = intPred
		spec.selectVal[attributeIndexInt] = attrIndexSelectInt
		valPaths = append(valPaths, intPath)
	}
	if hasFlt {
		spec.hasPred[attributeIndexDouble] = true
		spec.preds[attributeIndexDouble] = fltPred
		spec.selectVal[attributeIndexDouble] = attrIndexSelectFloat
		valPaths = append(valPaths, floatPath)
	}
	if hasBool {
		spec.hasPred[attributeIndexBool] = true
		spec.preds[attributeIndexBool] = boolPred
		spec.selectVal[attributeIndexBool] = attrIndexSelectBool
		valPaths = append(valPaths, boolPath)
	}

	iter := p.reader.newAttributeIndexIterator(p.ctx, spec, p.job, p.pf, keyPath, valPaths, p.forceIndex)
	if iter == nil {
		return nil, false
	}
	return iter, true
}

func (p *attributeIndexPlanner) planDistinctCondition(
	keyName string,
	vt attributeIndexValueType,
	pred parquetquery.Predicate,
	definitionLevel int,
	keyPath, valPath string,
	selectKey, selectVal string,
) (parquetquery.Iterator, bool) {
	if p == nil || !p.reader.hasIterators() {
		return nil, false
	}
	scope, ok := attributeIndexScopeForKeyPath(keyPath)
	if !ok {
		return nil, false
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

	iter := p.reader.newAttributeIndexIterator(p.ctx, spec, p.job, p.pf, keyPath, []string{valPath}, p.forceIndex)
	if iter == nil {
		return nil, false
	}
	return iter, true
}

func (p *attributeIndexPlanner) planGenericKeyExists(keyName string, definitionLevel int, keyPath string) (parquetquery.Iterator, bool) {
	if p == nil || !p.reader.hasIterators() {
		return nil, false
	}
	scope, ok := attributeIndexScopeForKeyPath(keyPath)
	if !ok {
		return nil, false
	}
	spec := attributeIndexIteratorSpec{
		scope:           scope,
		definitionLevel: definitionLevel,
		keys:            []string{keyName},
		innerJoin:       false,
	}
	iter := p.reader.newAttributeIndexIterator(p.ctx, spec, p.job, p.pf, keyPath, nil, p.forceIndex)
	if iter == nil {
		return nil, false
	}
	return iter, true
}
