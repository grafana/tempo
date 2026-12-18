package vparquet5

import (
	"context"

	"github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/parquet-go/parquet-go"
)

type closeableIter[T comparable] interface {
	Next(context.Context) (T, error)
	Close()
}

// prunedRowGroupIter lazily applies Phase 2 dictionary pruning one row group at a time,
// opening the underlying iterator only for row groups that pass and respecting ctx.
type prunedRowGroupIter[T comparable, I closeableIter[T]] struct {
	rgs    []parquet.RowGroup
	rgIdx  int
	checks []conditionPruneCheck
	openRG func([]parquet.RowGroup) (I, error)
	cur    I
	hasCur bool
}

func (p *prunedRowGroupIter[T, I]) Next(ctx context.Context) (T, error) {
	var zero T
	for {
		if !p.hasCur {
			for p.rgIdx < len(p.rgs) {
				if err := ctx.Err(); err != nil {
					return zero, err
				}
				rg := p.rgs[p.rgIdx]
				p.rgIdx++
				if !rowGroupMayMatchDict(rg.ColumnChunks(), p.checks) {
					continue
				}
				iter, err := p.openRG([]parquet.RowGroup{rg})
				if err != nil {
					return zero, err
				}
				p.cur = iter
				p.hasCur = true
				break
			}
			if !p.hasCur {
				return zero, nil
			}
		}

		item, err := p.cur.Next(ctx)
		if err != nil {
			return zero, err
		}
		if item == zero {
			p.cur.Close()
			p.hasCur = false
			continue
		}
		return item, nil
	}
}

func (p *prunedRowGroupIter[T, I]) Close() {
	if p.hasCur {
		p.cur.Close()
		p.hasCur = false
	}
}

// fetchWithRowGroupPruning runs Phase 1 (zero-I/O footer stats) up front, then either
// short-circuits, delegates directly when no pruning checks apply, or wraps open in a
// lazy per-row-group dictionary pruner.
func fetchWithRowGroupPruning[T comparable, I closeableIter[T]](
	pf *parquet.File,
	rowGroups []parquet.RowGroup,
	req traceql.FetchSpansRequest,
	dc backend.DedicatedColumns,
	open func([]parquet.RowGroup) (I, error),
) (closeableIter[T], error) {
	rowGroups, checks := prepareRowGroupPruner(pf, rowGroups, req, dc)
	if len(rowGroups) == 0 {
		return &prunedRowGroupIter[T, I]{}, nil
	}
	if len(checks) == 0 {
		return open(rowGroups)
	}
	return &prunedRowGroupIter[T, I]{
		rgs:    rowGroups,
		checks: checks,
		openRG: open,
	}, nil
}

// maxExactFloatInt is the largest integer magnitude (2^53) exactly representable in float64.
const maxExactFloatInt = 1 << 53

type columnCheck struct {
	colIdx int
	pred   parquetquery.Predicate
}

// conditionPruneCheck holds OR-of-ANDs column checks for one required condition.
// Scoped attributes have 1 branch (or 2 for numeric types that can match int/double);
// unscoped (.foo) attributes include branches for all attribute scopes.
type conditionPruneCheck struct {
	anyOf [][]columnCheck
}

type scopeAttrConfig struct {
	key, str, intCol, dbl, boolCol string
	dedicatedScope                 backend.DedicatedColumnScope
	hasDedicated                   bool
	checkWellKnown                 bool
}

var scopeAttrConfigs = map[traceql.AttributeScope]scopeAttrConfig{
	traceql.AttributeScopeResource: {
		columnPathResourceAttrKey, columnPathResourceAttrString, columnPathResourceAttrInt, columnPathResourceAttrDouble, columnPathResourceAttrBool,
		backend.DedicatedColumnScopeResource, true, true,
	},
	traceql.AttributeScopeSpan: {
		columnPathSpanAttrKey, columnPathSpanAttrString, columnPathSpanAttrInt, columnPathSpanAttrDouble, columnPathSpanAttrBool,
		backend.DedicatedColumnScopeSpan, true, false,
	},
	traceql.AttributeScopeEvent: {
		columnPathEventAttrKey, columnPathEventAttrString, columnPathEventAttrInt, columnPathEventAttrDouble, columnPathEventAttrBool,
		backend.DedicatedColumnScopeEvent, true, false,
	},
	traceql.AttributeScopeLink: {
		columnPathLinkAttrKey, columnPathLinkAttrString, columnPathLinkAttrInt, columnPathLinkAttrDouble, columnPathLinkAttrBool,
		"", false, false,
	},
	traceql.AttributeScopeInstrumentation: {
		columnPathInstrumentationAttrKey, columnPathInstrumentationAttrString, columnPathInstrumentationAttrInt, columnPathInstrumentationAttrDouble, columnPathInstrumentationAttrBool,
		"", false, false,
	},
}

// shouldPruneRowGroups reports whether req has at least one trace- or span-required
// condition worth pruning row groups against up front. Single-condition scoped
// AllSpanRequired queries skip the separate pruner because SyncIterator already checks
// footer stats and dictionary pages on that sole required column.
func shouldPruneRowGroups(req traceql.FetchSpansRequest) bool {
	if req.AllSpanRequired() && len(req.Conditions) == 1 && req.Conditions[0].Attribute.Scope != traceql.AttributeScopeNone {
		return false
	}
	for _, cond := range req.Conditions {
		if cond.Required >= traceql.ConditionTraceRequired && isPrunableCondition(cond) {
			return true
		}
	}
	return false
}

// prepareRowGroupPruner builds pruning checks for conditions with
// Required >= ConditionTraceRequired and runs Phase 1 (zero-I/O footer statistics)
// eagerly across rowGroups. Callers then apply Phase 2 (rowGroupMayMatchDict)
// lazily as iteration advances to each surviving row group.
func prepareRowGroupPruner(pf *parquet.File, rowGroups []parquet.RowGroup, req traceql.FetchSpansRequest, dc backend.DedicatedColumns) ([]parquet.RowGroup, []conditionPruneCheck) {
	if len(rowGroups) == 0 || len(req.Conditions) == 0 {
		return rowGroups, nil
	}

	checks := make([]conditionPruneCheck, 0, len(req.Conditions))
	for _, cond := range req.Conditions {
		if cond.Required < traceql.ConditionTraceRequired || !isPrunableCondition(cond) {
			continue
		}
		if chk, ok := buildConditionCheck(pf, cond, dc); ok {
			checks = append(checks, chk)
		}
	}
	if len(checks) == 0 {
		return rowGroups, nil
	}

	kept := make([]parquet.RowGroup, 0, len(rowGroups))
	for _, rg := range rowGroups {
		if rowGroupMayMatchFooter(rg.ColumnChunks(), checks) {
			kept = append(kept, rg)
		}
	}
	return kept, checks
}

// pruneRowGroups runs both footer-stats and dictionary pruning across all rowGroups.
func pruneRowGroups(pf *parquet.File, rowGroups []parquet.RowGroup, req traceql.FetchSpansRequest, dc backend.DedicatedColumns) []parquet.RowGroup {
	rgs, checks := prepareRowGroupPruner(pf, rowGroups, req, dc)
	if len(rgs) == 0 || len(checks) == 0 {
		return rgs
	}
	kept := make([]parquet.RowGroup, 0, len(rgs))
	for _, rg := range rgs {
		if rowGroupMayMatchDict(rg.ColumnChunks(), checks) {
			kept = append(kept, rg)
		}
	}
	return kept
}

// isPrunableCondition returns true for positive, non-nil conditions.
func isPrunableCondition(cond traceql.Condition) bool {
	if cond.CallBack != nil {
		return false
	}
	switch cond.Op {
	case traceql.OpExists:
		return true
	case traceql.OpEqual, traceql.OpIn,
		traceql.OpGreater, traceql.OpGreaterEqual,
		traceql.OpLess, traceql.OpLessEqual,
		traceql.OpRegex, traceql.OpRegexMatchAny:
		return len(cond.Operands) > 0 && cond.Operands[0].Type != traceql.TypeNil
	default:
		return false
	}
}

func rowGroupMayMatchFooter(chunks []parquet.ColumnChunk, checks []conditionPruneCheck) bool {
	for _, chk := range checks {
		if !conditionMayMatch(chunks, chk, parquetquery.ColumnChunkMayMatchFooter) {
			return false
		}
	}
	return true
}

func rowGroupMayMatchDict(chunks []parquet.ColumnChunk, checks []conditionPruneCheck) bool {
	for _, chk := range checks {
		if !conditionMayMatch(chunks, chk, parquetquery.ColumnChunkMayMatch) {
			return false
		}
	}
	return true
}

func conditionMayMatch(chunks []parquet.ColumnChunk, chk conditionPruneCheck, matchFn func(parquet.ColumnChunk, parquetquery.Predicate) bool) bool {
	for _, branch := range chk.anyOf {
		ok := true
		for _, cc := range branch {
			if cc.colIdx >= 0 && cc.colIdx < len(chunks) && !matchFn(chunks[cc.colIdx], cc.pred) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func isNumericType(t traceql.StaticType) bool {
	switch t {
	case traceql.TypeInt, traceql.TypeIntArray, traceql.TypeFloat, traceql.TypeFloatArray:
		return true
	default:
		return false
	}
}

func buildConditionCheck(pf *parquet.File, cond traceql.Condition, dc backend.DedicatedColumns) (conditionPruneCheck, bool) {
	if cond.Attribute.Intrinsic != traceql.IntrinsicNone {
		switch cond.Attribute.Intrinsic {
		case traceql.IntrinsicName, traceql.IntrinsicStatusMessage,
			traceql.IntrinsicTraceRootService, traceql.IntrinsicTraceRootSpan,
			traceql.IntrinsicEventName,
			traceql.IntrinsicInstrumentationName, traceql.IntrinsicInstrumentationVersion:
			lookup := intrinsicColumnLookups[cond.Attribute.Intrinsic]
			if cc, ok := makeColumnCheck(pf, lookup.columnPath, cond); ok {
				return conditionPruneCheck{anyOf: [][]columnCheck{{cc}}}, true
			}
		}
		return conditionPruneCheck{}, false
	}

	if cond.Attribute.Scope == traceql.AttributeScopeNone {
		var branches [][]columnCheck
		for _, cfg := range scopeAttrConfigs {
			b, ok := buildScopeBranches(pf, cond, cfg, dc)
			if !ok {
				return conditionPruneCheck{}, false
			}
			branches = append(branches, b...)
		}
		return conditionPruneCheck{anyOf: branches}, true
	}

	cfg, ok := scopeAttrConfigs[cond.Attribute.Scope]
	if !ok {
		return conditionPruneCheck{}, false
	}
	branches, ok := buildScopeBranches(pf, cond, cfg, dc)
	if !ok {
		return conditionPruneCheck{}, false
	}
	return conditionPruneCheck{anyOf: branches}, true
}

func buildScopeBranches(pf *parquet.File, cond traceql.Condition, cfg scopeAttrConfig, dc backend.DedicatedColumns) ([][]columnCheck, bool) {
	if cfg.checkWellKnown {
		if entry, ok := wellKnownColumnLookups[cond.Attribute.Name]; ok && entry.level != traceql.AttributeScopeSpan {
			if cond.Op == traceql.OpExists || isMatchingColumnType(entry.typ, operandType(cond.Operands)) {
				if cc, ok := makeColumnCheck(pf, entry.columnPath, cond); ok {
					return [][]columnCheck{{cc}}, true
				}
				return nil, false
			}
		}
	}

	if cfg.hasDedicated {
		cm := dedicatedColumnsToColumnMapping(dc, cfg.dedicatedScope)
		if c, ok := cm.get(cond.Attribute.Name); ok {
			if cond.Op == traceql.OpExists {
				genericB, gOK := buildGenericBranches(pf, cond, cfg)
				dedCC, dOK := makeColumnCheck(pf, c.ColumnPath, cond)
				if !gOK || !dOK {
					return nil, false
				}
				return append([][]columnCheck{{dedCC}}, genericB...), true
			}
			typ, _ := c.Type.ToStaticType()
			opType := operandType(cond.Operands)
			if isNumericType(typ) && isNumericType(opType) {
				// Numeric literals compare across int/float, so check both the dedicated
				// column and the generic int/double columns.
				dedCC, dOK := makeNumericColumnCheck(pf, c.ColumnPath, typ, cond)
				genericB, gOK := buildGenericBranches(pf, cond, cfg)
				if !dOK || !gOK {
					return nil, false
				}
				return append([][]columnCheck{{dedCC}}, genericB...), true
			}
			if isMatchingColumnType(typ, opType) {
				if cc, ok := makeColumnCheck(pf, c.ColumnPath, cond); ok {
					return [][]columnCheck{{cc}}, true
				}
				return nil, false
			}
		}
	}

	return buildGenericBranches(pf, cond, cfg)
}

func buildGenericBranches(pf *parquet.File, cond traceql.Condition, cfg scopeAttrConfig) ([][]columnCheck, bool) {
	keyIdx, _, _ := parquetquery.GetColumnIndexByPath(pf, cfg.key)
	if keyIdx < 0 {
		return nil, false
	}
	keyCheck := columnCheck{colIdx: keyIdx, pred: parquetquery.NewStringEqualPredicate(cond.Attribute.Name)}
	if cond.Op == traceql.OpExists {
		return [][]columnCheck{{keyCheck}}, true
	}

	opType := cond.Operands[0].Type
	if isNumericType(opType) {
		// TraceQL compares int and float across types (e.g. int 500 == float 500.0),
		// so a numeric literal may match either ValueInt or ValueDouble.
		intCC, intOK := makeNumericColumnCheck(pf, cfg.intCol, traceql.TypeInt, cond)
		dblCC, dblOK := makeNumericColumnCheck(pf, cfg.dbl, traceql.TypeFloat, cond)
		if !intOK || !dblOK {
			return nil, false
		}
		return [][]columnCheck{
			{keyCheck, intCC},
			{keyCheck, dblCC},
		}, true
	}

	var valPath string
	switch opType {
	case traceql.TypeString, traceql.TypeStringArray:
		valPath = cfg.str
	case traceql.TypeBoolean, traceql.TypeBooleanArray:
		valPath = cfg.boolCol
	default:
		return nil, false
	}
	valCC, ok := makeColumnCheck(pf, valPath, cond)
	if !ok {
		return nil, false
	}
	return [][]columnCheck{{keyCheck, valCC}}, true
}

func makeNumericColumnCheck(pf *parquet.File, path string, colType traceql.StaticType, cond traceql.Condition) (columnCheck, bool) {
	colIdx, _, _ := parquetquery.GetColumnIndexByPath(pf, path)
	if colIdx < 0 {
		return columnCheck{}, false
	}

	var (
		pred parquetquery.Predicate
		err  error
	)
	switch colType {
	case traceql.TypeInt:
		if cond.Operands[0].Type == traceql.TypeFloat || cond.Operands[0].Type == traceql.TypeFloatArray {
			pred, err = createIntPredicateFromFloat(cond.Op, cond.Operands)
		} else {
			pred, err = createIntPredicate(cond.Op, cond.Operands)
		}
	case traceql.TypeFloat:
		pred, err = createFloatPredicateFromNumeric(cond.Op, cond.Operands)
	default:
		return columnCheck{}, false
	}
	if err != nil {
		return columnCheck{}, false
	}
	if pred == nil {
		// Unprunable numeric predicate (e.g. NaN or precision-losing int64->float64):
		// still require at least one non-null value in the column.
		pred = &parquetquery.SkipNilsPredicate{}
	}
	return columnCheck{colIdx: colIdx, pred: pred}, true
}

func createFloatPredicateFromNumeric(op traceql.Operator, operands traceql.Operands) (parquetquery.Predicate, error) {
	switch operands[0].Type {
	case traceql.TypeFloat, traceql.TypeFloatArray:
		return createFloatPredicate(op, operands)
	case traceql.TypeInt:
		v, ok := operands[0].Int()
		if !ok || v < -maxExactFloatInt || v > maxExactFloatInt {
			return nil, nil
		}
		return createFloatPredicate(op, traceql.Operands{traceql.NewStaticFloat(float64(v))})
	case traceql.TypeIntArray:
		ints, _ := operands[0].IntArray()
		floats := make([]float64, len(ints))
		for i, v := range ints {
			if v < -maxExactFloatInt || v > maxExactFloatInt {
				return nil, nil
			}
			floats[i] = float64(v)
		}
		return createFloatPredicate(op, traceql.Operands{traceql.NewStaticFloatArray(floats)})
	default:
		return nil, nil
	}
}

func makeColumnCheck(pf *parquet.File, path string, cond traceql.Condition) (columnCheck, bool) {
	colIdx, _, _ := parquetquery.GetColumnIndexByPath(pf, path)
	if colIdx < 0 {
		return columnCheck{}, false
	}
	pred, err := createPredicate(cond.Op, cond.Operands)
	if err != nil || pred == nil {
		return columnCheck{}, false
	}
	return columnCheck{colIdx: colIdx, pred: pred}, true
}
