package traceql

import (
	"bytes"
	"cmp"
	"fmt"
	"iter"
	"math"
	"slices"
	"strings"
	"time"
	"unsafe"

	"github.com/cespare/xxhash/v2"
	"github.com/grafana/tempo/v3/pkg/regexp"
)

type Element interface {
	fmt.Stringer
	validate() error
}

type PipelineElement interface {
	Element
	extractConditions(request *FetchSpansRequest, reqLevel ConditionRequirement)
	evaluate([]*Spanset) ([]*Spanset, error)
}

type typedExpression interface {
	impliedType() StaticType
}

type RootExpr struct {
	Pipeline           map[string]Pipeline        // spanset filters
	BatchSpanProcessor map[string]spanProcessor   // span processing
	SeriesProcessor    map[string]seriesProcessor // time series processing
	expression         *MathExpression            // query expression structure (second stage)
	Hints              *Hints
	OptimizationCount  int
}

// SinglePipeline returns the pipeline when there is exactly one sub-query.
// Returns false for math expressions (multiple pipelines).
func (r *RootExpr) SinglePipeline() (Pipeline, bool) {
	if len(r.Pipeline) > 1 || len(r.BatchSpanProcessor) > 1 || (r.expression != nil && r.expression.op != OpNone) {
		return Pipeline{}, false
	}
	for _, p := range r.Pipeline {
		return p, true
	}
	return Pipeline{}, false
}

func (r *RootExpr) MetricsSecondStage() secondStageElement {
	if r.expression == nil {
		return nil
	}
	if r.expression.op == OpNone { // flat expression
		return r.expression.filter
	}
	return r.expression
}

func (r *RootExpr) Expression() *MathExpression {
	return r.expression
}

func NeedsFullTrace(e ...Element) bool {
	for _, e := range e {
		switch x := e.(type) {
		case Pipeline:
			// Sub-pipelines: Example: ({} | count()) = ({} | count())
			for _, e := range x.Elements {
				if NeedsFullTrace(e) {
					return true
				}
			}
		case SpansetOperation:
			// Example: {} >> {}
			return true
		case Aggregate:
			// Example: {} | count() > 123
			return true
		case ScalarFilter:
			if NeedsFullTrace(x.LHS, x.RHS) {
				return true
			}
		}
	}

	return false
}

// subQueryKey is used to route time series
func subQueryKey(p Pipeline, m1 firstStageElement) string {
	key := p.String()
	if m1 != nil {
		key += " | " + m1.String()
	}
	return key
}

func newRootExpr(e PipelineElement) *RootExpr {
	p, ok := e.(Pipeline)
	if !ok {
		p = newPipeline(e)
	}

	key := subQueryKey(p, nil)
	return &RootExpr{
		Pipeline:   map[string]Pipeline{key: p},
		expression: newFlatExpression(key, nil),
	}
}

func newRootExprWithMetrics(e PipelineElement, m firstStageElement) *RootExpr {
	p, ok := e.(Pipeline)
	if !ok {
		p = newPipeline(e)
	}

	key := subQueryKey(p, m)
	return &RootExpr{
		Pipeline:           map[string]Pipeline{key: p},
		BatchSpanProcessor: map[string]spanProcessor{key: m},
		SeriesProcessor:    map[string]seriesProcessor{key: m},
		expression:         newFlatExpression(key, nil),
	}
}

func newRootExprWithMetricsTwoStage(e PipelineElement, m1 firstStageElement, m2 secondStageElement) *RootExpr {
	p, ok := e.(Pipeline)
	if !ok {
		p = newPipeline(e)
	}

	key := subQueryKey(p, m1)
	return &RootExpr{
		Pipeline:           map[string]Pipeline{key: p},
		BatchSpanProcessor: map[string]spanProcessor{key: m1},
		SeriesProcessor:    map[string]seriesProcessor{key: m1},
		expression:         newFlatExpression(key, m2),
	}
}

func newRootExprMath(op Operator, lhs, rhs *RootExpr) *RootExpr {
	// Merge maps from both sides
	pipelines := make(map[string]Pipeline, len(lhs.Pipeline)+len(rhs.Pipeline))
	spanProcs := make(map[string]spanProcessor, len(lhs.BatchSpanProcessor)+len(rhs.BatchSpanProcessor))
	seriesProcs := make(batchSeriesProcessor, len(lhs.BatchSpanProcessor)+len(rhs.BatchSpanProcessor))
	for k, v := range lhs.Pipeline {
		pipelines[k] = v
	}
	for k, v := range rhs.Pipeline {
		pipelines[k] = v
	}
	for k, v := range lhs.BatchSpanProcessor {
		spanProcs[k] = v
	}
	for k, v := range rhs.BatchSpanProcessor {
		spanProcs[k] = v
	}
	for k, v := range lhs.SeriesProcessor {
		seriesProcs[k] = v
	}
	for k, v := range rhs.SeriesProcessor {
		seriesProcs[k] = v
	}

	return &RootExpr{
		Pipeline:           pipelines,
		BatchSpanProcessor: spanProcs,
		SeriesProcessor:    seriesProcs,
		expression: &MathExpression{
			op:  op,
			lhs: lhs.expression,
			rhs: rhs.expression,
		},
	}
}

func newWrappedMetricsPipeline(e PipelineElement, m1 firstStageElement, m2 secondStageElement) *RootExpr {
	p, ok := e.(Pipeline)
	if !ok {
		p = newPipeline(e)
	}

	key := subQueryKey(p, m1)
	return &RootExpr{
		Pipeline:           map[string]Pipeline{key: p},
		BatchSpanProcessor: map[string]spanProcessor{key: m1},
		SeriesProcessor:    map[string]seriesProcessor{key: m1},
		expression:         newFlatExpression(key, m2),
	}
}

func chainMathSecondStage(r *RootExpr, stage ChainedSecondStage) *RootExpr {
	if len(stage) == 0 {
		return r
	}
	if r.expression.filter == nil {
		r.expression.filter = stage
	} else {
		r.expression.filter = append(ChainedSecondStage{r.expression.filter}, stage...)
	}
	return r
}

func newRootExprScalarMath(op Operator, value float64, rhs *RootExpr, scalarOnLeft bool) *RootExpr {
	scalarOp := newMetricsScalarOp(op, value, scalarOnLeft)
	if rhs.expression.filter == nil {
		rhs.expression.filter = scalarOp
		return rhs
	}
	if chain, ok := rhs.expression.filter.(ChainedSecondStage); ok {
		chain = append(chain, scalarOp)
		rhs.expression.filter = chain
		return rhs
	}
	rhs.expression.filter = ChainedSecondStage{rhs.expression.filter, scalarOp}
	return rhs
}

func (r *RootExpr) withHints(h *Hints) *RootExpr {
	r.Hints = h
	return r
}

// IsNoop detects trivial noop queries like {false} which never return
// results and can be used to exit early.
func (r *RootExpr) IsNoop() bool {
	isNoopFilter := func(x any) bool {
		f, ok := x.(*SpansetFilter)
		if !ok {
			return false
		}

		if f.Expression.referencesSpan() {
			return false
		}

		// Else check for static evaluation to false
		v, _ := f.Expression.execute(nil)
		return v.Equals(&StaticFalse)
	}

	for _, p := range r.Pipeline {
		// Any spanset filter that references the span or something other
		// than static false means the expression isn't noop.
		// This checks one layer deep which covers most expressions.
		for _, el := range p.Elements {
			switch x := el.(type) {
			case SpansetOperation:
				if !isNoopFilter(x.LHS) {
					return false
				}
				if !isNoopFilter(x.RHS) {
					return false
				}
			case *SpansetFilter:
				if !isNoopFilter(x) {
					return false
				}
			// Lots of other expressions here which aren't checked
			// for noops yet.
			default:
				return false
			}
		}
	}
	return true
}

// **********************
// Pipeline
// **********************

type Pipeline struct {
	Elements []PipelineElement
}

// nolint: revive
func (Pipeline) __scalarExpression() {}

// nolint: revive
func (Pipeline) __spansetExpression() {}

func newPipeline(i ...PipelineElement) Pipeline {
	return Pipeline{
		Elements: i,
	}
}

func (p Pipeline) addItem(i PipelineElement) Pipeline {
	p.Elements = append(p.Elements, i)
	return p
}

func (p Pipeline) impliedType() StaticType {
	if len(p.Elements) == 0 {
		return TypeSpanset
	}

	finalItem := p.Elements[len(p.Elements)-1]
	aggregate, ok := finalItem.(Aggregate)
	if ok {
		return aggregate.impliedType()
	}

	return TypeSpanset
}

func (p Pipeline) extractConditions(req *FetchSpansRequest, reqLevel ConditionRequirement) {
	forceSecondPass := false

	for _, element := range p.Elements {
		if forceSecondPass {
			extractToSecondPass(req, element)
		} else {
			element.extractConditions(req, reqLevel)
		}

		// Once a pipeline evaluates a full-trace element (structural op, aggregate,
		// or scalar filter), later spanset filters still must match at least one span
		// in a matching trace, but cannot pre-filter spans before the earlier stage runs.
		if NeedsFullTrace(element) {
			reqLevel = min(reqLevel, ConditionTraceRequired)
		}

		// If we just processed a select operation,
		// then switch all remaining elements to the second pass.
		if _, ok := element.(SelectOperation); ok {
			forceSecondPass = true
		}
	}
}

func extractToSecondPass(req *FetchSpansRequest, element PipelineElement) {
	req2 := &FetchSpansRequest{}
	element.extractConditions(req2, ConditionOptional)

	// Copy all to second pass, except if there is already an OpNone then it suffices for all cases.
	for _, c := range req2.Conditions {
		if !req.HasAttributeWithOp(c.Attribute, OpNone) {
			req.SecondPassConditions = append(req.SecondPassConditions, c)
		}
	}
	for _, c := range req2.SecondPassConditions {
		if !req.HasAttributeWithOp(c.Attribute, OpNone) {
			req.SecondPassConditions = append(req.SecondPassConditions, c)
		}
	}
}

func (p Pipeline) evaluate(input []*Spanset) (result []*Spanset, err error) {
	result = input

	for _, element := range p.Elements {
		result, err = element.evaluate(result)
		if err != nil {
			return nil, err
		}

		if len(result) == 0 {
			return []*Spanset{}, nil
		}
	}

	return result, nil
}

type GroupOperation struct {
	Expression FieldExpression

	groupBuffer map[StaticMapKey]*Spanset
}

func newGroupOperation(e FieldExpression) GroupOperation {
	return GroupOperation{
		Expression:  e,
		groupBuffer: make(map[StaticMapKey]*Spanset),
	}
}

func (o GroupOperation) extractConditions(request *FetchSpansRequest, _ ConditionRequirement) {
	o.Expression.extractConditions(request, ConditionOptional)
}

type CoalesceOperation struct{}

func newCoalesceOperation() CoalesceOperation {
	return CoalesceOperation{}
}

func (o CoalesceOperation) extractConditions(*FetchSpansRequest, ConditionRequirement) {
}

type SelectOperation struct {
	attrs []Attribute
}

func newSelectOperation(exprs []Attribute) SelectOperation {
	return SelectOperation{
		attrs: exprs,
	}
}

// **********************
// Scalars
// **********************
type ScalarExpression interface {
	// PipelineElement
	Element
	typedExpression
	__scalarExpression()

	extractConditions(request *FetchSpansRequest, reqLevel ConditionRequirement)
}

type ScalarOperation struct {
	Op  Operator
	LHS ScalarExpression
	RHS ScalarExpression
}

func newScalarOperation(op Operator, lhs, rhs ScalarExpression) ScalarOperation {
	return ScalarOperation{
		Op:  op,
		LHS: lhs,
		RHS: rhs,
	}
}

// nolint: revive
func (ScalarOperation) __scalarExpression() {}

func (o ScalarOperation) impliedType() StaticType {
	if o.Op.isBoolean() {
		return TypeBoolean
	}

	// remaining operators will be based on the operands
	// opAdd, opSub, opDiv, opMod, opMult
	t := o.LHS.impliedType()
	if t != TypeAttribute {
		return t
	}

	return o.RHS.impliedType()
}

func (o ScalarOperation) extractConditions(request *FetchSpansRequest, _ ConditionRequirement) {
	o.LHS.extractConditions(request, ConditionOptional)
	o.RHS.extractConditions(request, ConditionOptional)
}

type Aggregate struct {
	op AggregateOp
	e  FieldExpression
}

func newAggregate(agg AggregateOp, e FieldExpression) Aggregate {
	return Aggregate{
		op: agg,
		e:  e,
	}
}

// nolint: revive
func (Aggregate) __scalarExpression() {}

func (a Aggregate) impliedType() StaticType {
	if a.op == aggregateCount || a.e == nil {
		return TypeInt
	}

	return a.e.impliedType()
}

func (a Aggregate) extractConditions(request *FetchSpansRequest, _ ConditionRequirement) {
	if a.e != nil {
		a.e.extractConditions(request, ConditionOptional)
	}
}

// **********************
// Spansets
// **********************
type SpansetExpression interface {
	PipelineElement
	__spansetExpression()
}

type SpansetOperation struct {
	Op                  Operator
	LHS                 SpansetExpression
	RHS                 SpansetExpression
	matchingSpansBuffer []Span
}

func (o SpansetOperation) extractConditions(request *FetchSpansRequest, reqLevel ConditionRequirement) {
	switch o.Op {
	case OpSpansetDescendant, OpSpansetAncestor, OpSpansetNotDescendant, OpSpansetNotAncestor, OpSpansetUnionDescendant, OpSpansetUnionAncestor:
		request.Conditions = append(request.Conditions, Condition{
			Attribute: NewIntrinsic(IntrinsicStructuralDescendant),
		})
	case OpSpansetChild, OpSpansetParent, OpSpansetNotChild, OpSpansetNotParent, OpSpansetUnionChild, OpSpansetUnionParent:
		request.Conditions = append(request.Conditions, Condition{
			Attribute: NewIntrinsic(IntrinsicStructuralChild),
		})
	case OpSpansetSibling, OpSpansetNotSibling, OpSpansetUnionSibling:
		request.Conditions = append(request.Conditions, Condition{
			Attribute: NewIntrinsic(IntrinsicStructuralSibling),
		})
	}

	traceReq := min(reqLevel, ConditionTraceRequired)
	switch o.Op {
	case OpSpansetAnd,
		OpSpansetDescendant, OpSpansetAncestor,
		OpSpansetChild, OpSpansetParent,
		OpSpansetSibling,
		OpSpansetUnionDescendant, OpSpansetUnionAncestor,
		OpSpansetUnionChild, OpSpansetUnionParent,
		OpSpansetUnionSibling:
		o.LHS.extractConditions(request, traceReq)
		o.RHS.extractConditions(request, traceReq)
	case OpSpansetNotDescendant, OpSpansetNotAncestor,
		OpSpansetNotChild, OpSpansetNotParent,
		OpSpansetNotSibling:
		// Negated structural ops return RHS spans not matching LHS; LHS may be empty.
		o.LHS.extractConditions(request, ConditionOptional)
		o.RHS.extractConditions(request, traceReq)
	default:
		o.LHS.extractConditions(request, ConditionOptional)
		o.RHS.extractConditions(request, ConditionOptional)
	}
}

func newSpansetOperation(op Operator, lhs, rhs SpansetExpression) SpansetOperation {
	return SpansetOperation{
		Op:  op,
		LHS: lhs,
		RHS: rhs,
	}
}

// nolint: revive
func (SpansetOperation) __spansetExpression() {}

type SpansetFilter struct {
	Expression          FieldExpression
	matchingSpansBuffer []Span
}

func newSpansetFilter(e FieldExpression) *SpansetFilter {
	f := &SpansetFilter{
		Expression: e,
	}
	return f
}

// nolint: revive
func (*SpansetFilter) __spansetExpression() {}

func (f *SpansetFilter) evaluate(input []*Spanset) ([]*Spanset, error) {
	var (
		// When evaluating the input, it is most efficient to return the input when we can.
		// This is possible when every input spanset and span passes the filter.
		// If anything fails, then we use a copy-on-write approach, copying the input up to the mismatch and then
		// appending further spansets after.
		outputBuffer []*Spanset
		forked       bool
	)

	fork := func(i int) {
		if !forked {
			// The output is being initially forked, so copy all previously identical spansets into the output.
			if i > 0 {
				outputBuffer = append(outputBuffer, input[:i]...)
			}
		}
		forked = true
	}

	for i, ss := range input {
		if ss == nil || len(ss.Spans) == 0 {
			// This spanset is nil or empty so it's dropped.
			fork(i)
			continue
		}

		f.matchingSpansBuffer = f.matchingSpansBuffer[:0]

		for _, s := range ss.Spans {
			result, err := f.Expression.execute(s)
			if err != nil {
				return nil, err
			}

			if b, ok := result.Bool(); !ok || !b {
				continue
			}

			f.matchingSpansBuffer = append(f.matchingSpansBuffer, s)
		}

		if len(f.matchingSpansBuffer) == 0 {
			// All spans were filtered out of this spanset.
			fork(i)
			continue
		}

		if len(f.matchingSpansBuffer) == len(ss.Spans) {
			// All matched, so we can use this input spanset exactly as-is.
			// If we have forked the overall input previously,
			// then copy it to the new output.
			// Otherwise we are continuing to use the input and nothing do to.
			if forked {
				outputBuffer = append(outputBuffer, ss)
			}
			continue
		}

		// If we get here then the spanset is being partially filtered.
		fork(i)
		matchingSpanset := ss.clone()
		matchingSpanset.Spans = append([]Span(nil), f.matchingSpansBuffer...)
		outputBuffer = append(outputBuffer, matchingSpanset)
	}

	if forked {
		return outputBuffer, nil
	}

	return input, nil
}

type ScalarFilter struct {
	Op  Operator
	LHS ScalarExpression
	RHS ScalarExpression
}

func newScalarFilter(op Operator, lhs, rhs ScalarExpression) ScalarFilter {
	return ScalarFilter{
		Op:  op,
		LHS: lhs,
		RHS: rhs,
	}
}

// nolint: revive
func (ScalarFilter) __spansetExpression() {}

func (f ScalarFilter) extractConditions(request *FetchSpansRequest, _ ConditionRequirement) {
	f.LHS.extractConditions(request, ConditionOptional)
	f.RHS.extractConditions(request, ConditionOptional)
}

// **********************
// Expressions
// **********************
type FieldExpression interface {
	Element
	typedExpression

	// referencesSpan returns true if this field expression has any attributes or intrinsics. i.e. it references the span itself
	referencesSpan() bool
	__fieldExpression()

	extractConditions(request *FetchSpansRequest, reqLevel ConditionRequirement)
	execute(span Span) (Static, error)
}

type BinaryOperation struct {
	Op  Operator
	LHS FieldExpression
	RHS FieldExpression

	compiledExpressions []*regexp.Regexp

	b branchOptimizer
}

func newBinaryOperation(op Operator, lhs, rhs FieldExpression) FieldExpression {
	if op == OpAnd || op == OpOr {
		lhs = impliedBoolOperand(lhs)
		rhs = impliedBoolOperand(rhs)
	}

	binop := &BinaryOperation{
		Op:  op,
		LHS: lhs,
		RHS: rhs,
	}

	if attr, ok := lhs.(Attribute); ok && attr.Intrinsic == IntrinsicTraceID {
		if static, ok := rhs.(Static); ok {
			binop.RHS = normalizeTraceIDOperand(static)
		}
	}
	if attr, ok := rhs.(Attribute); ok && attr.Intrinsic == IntrinsicTraceID {
		if static, ok := lhs.(Static); ok {
			binop.LHS = normalizeTraceIDOperand(static)
		}
	}

	// AST rewrite for simplification
	if !binop.referencesSpan() && binop.validate() == nil {
		if simplified, err := binop.execute(nil); err == nil {
			return simplified
		}
	}

	if (op == OpAnd || op == OpOr) && binop.referencesSpan() {
		binop.b = newBranchPredictor(2, 1000)
	}

	return binop
}

// impliedBoolOperand rewrites a bare attribute used as an operand of && or ||
// into `.foo = true`. This always gives the operand a boolean result, even when
// the attribute is missing, and lets the fetch layer search only for bools.
func impliedBoolOperand(e FieldExpression) FieldExpression {
	if attr, ok := e.(Attribute); ok && attr.impliedType() == TypeAttribute {
		return newBinaryOperation(OpEqual, attr, StaticTrue)
	}
	return e
}

// normalizeTraceIDOperand normalizes a Static operand for trace ID
func normalizeTraceIDOperand(operand Static) Static {
	if operand.Type != TypeString {
		return operand
	}
	traceID := operand.EncodeToString(false)
	traceID = strings.TrimLeft(traceID, "0")
	return NewStaticString(traceID)
}

// nolint: revive
func (BinaryOperation) __fieldExpression() {}

func (o *BinaryOperation) impliedType() StaticType {
	if o.Op.isBoolean() {
		return TypeBoolean
	}

	// remaining operators will be based on the operands
	// opAdd, opSub, opDiv, opMod, opMult
	t := o.LHS.impliedType()
	if t != TypeAttribute {
		return t
	}

	return o.RHS.impliedType()
}

func (o *BinaryOperation) referencesSpan() bool {
	return o.LHS.referencesSpan() || o.RHS.referencesSpan()
}

type UnaryOperation struct {
	Op         Operator
	Expression FieldExpression
}

func newUnaryOperation(op Operator, e FieldExpression) FieldExpression {
	unop := UnaryOperation{
		Op:         op,
		Expression: e,
	}

	// AST rewrite for simplification
	if !unop.referencesSpan() && unop.validate() == nil {
		if simplified, err := unop.execute(nil); err == nil {
			return simplified
		}
	}

	return unop
}

// nolint: revive
func (UnaryOperation) __fieldExpression() {}

func (o UnaryOperation) impliedType() StaticType {
	if o.Op == OpExists || o.Op == OpNotExists {
		return TypeBoolean
	}

	// opPower and opNot will just be based on the operand type
	return o.Expression.impliedType()
}

func (o UnaryOperation) referencesSpan() bool {
	return o.Expression.referencesSpan()
}

// **********************
// Statics
// **********************

type Static struct {
	Type StaticType

	valScalar  uint64   // used for int, float64, bool, time.Duration, Kind, and Status
	valBytes   []byte   // used for string, []int, []float64, []bool
	valStrings []string // used for []string
}

type StaticMapKey struct {
	typ  StaticType
	code uint64
	str  string
}

func NewStaticNil() Static {
	return Static{Type: TypeNil}
}

func NewStaticInt(i int) Static {
	return Static{
		Type:      TypeInt,
		valScalar: uint64(i),
	}
}

func NewStaticFloat(f float64) Static {
	return Static{
		Type:      TypeFloat,
		valScalar: math.Float64bits(f),
	}
}

func NewStaticString(s string) Static {
	return Static{
		Type:     TypeString,
		valBytes: unsafe.Slice(unsafe.StringData(s), len(s)),
	}
}

func NewStaticBool(b bool) Static {
	var val uint64
	if b {
		val = 1
	}
	return Static{
		Type:      TypeBoolean,
		valScalar: val,
	}
}

func NewStaticDuration(d time.Duration) Static {
	return Static{
		Type:      TypeDuration,
		valScalar: uint64(d),
	}
}

func NewStaticStatus(s Status) Static {
	return Static{
		Type:      TypeStatus,
		valScalar: uint64(s),
	}
}

func NewStaticKind(k Kind) Static {
	return Static{
		Type:      TypeKind,
		valScalar: uint64(k),
	}
}

func NewStaticIntArray(i []int) Static {
	if i == nil {
		return Static{Type: TypeIntArray}
	}
	if len(i) == 0 {
		return Static{Type: TypeIntArray, valBytes: []byte{}}
	}

	numBytes := uintptr(len(i)) * unsafe.Sizeof(i[0])
	return Static{
		Type:     TypeIntArray,
		valBytes: unsafe.Slice((*byte)(unsafe.Pointer(&i[0])), numBytes),
	}
}

func NewStaticFloatArray(f []float64) Static {
	if f == nil {
		return Static{Type: TypeFloatArray}
	}
	if len(f) == 0 {
		return Static{Type: TypeFloatArray, valBytes: []byte{}}
	}

	numBytes := uintptr(len(f)) * unsafe.Sizeof(f[0])
	return Static{
		Type:     TypeFloatArray,
		valBytes: unsafe.Slice((*byte)(unsafe.Pointer(&f[0])), numBytes),
	}
}

func NewStaticStringArray(s []string) Static {
	if s == nil {
		return Static{Type: TypeStringArray}
	}
	if len(s) == 0 {
		return Static{Type: TypeStringArray, valStrings: []string{}}
	}

	return Static{
		Type:       TypeStringArray,
		valStrings: s,
	}
}

func NewStaticBooleanArray(b []bool) Static {
	if b == nil {
		return Static{Type: TypeBooleanArray}
	}
	if len(b) == 0 {
		return Static{Type: TypeBooleanArray, valBytes: []byte{}}
	}

	return Static{
		Type:     TypeBooleanArray,
		valBytes: unsafe.Slice((*byte)(unsafe.Pointer(&b[0])), len(b)),
	}
}

var (
	seedBytes = []byte{204, 38, 247, 160, 15, 37, 67, 77}
	// separatorByte is a byte that cannot occur in valid UTF-8 sequences
	separatorByte = []byte{255}
)

func (s Static) MapKey() StaticMapKey {
	switch s.Type {
	case TypeNil:
		return StaticMapKey{typ: TypeNil}
	case TypeString:
		var str string
		if len(s.valBytes) > 0 {
			str = unsafe.String(unsafe.SliceData(s.valBytes), len(s.valBytes))
		}
		return StaticMapKey{typ: s.Type, str: str}
	case TypeIntArray, TypeFloatArray, TypeBooleanArray:
		if len(s.valBytes) == 0 {
			return StaticMapKey{typ: s.Type}
		}

		h := xxhash.New()
		_, _ = h.Write(s.valBytes)
		return StaticMapKey{typ: s.Type, code: h.Sum64()}
	case TypeStringArray:
		if len(s.valStrings) == 0 {
			return StaticMapKey{typ: s.Type}
		}

		h := xxhash.New()
		_, _ = h.Write(seedBytes)
		for _, str := range s.valStrings {
			_, _ = h.Write([]byte(str))
			_, _ = h.Write(separatorByte)
		}

		return StaticMapKey{typ: s.Type, code: h.Sum64()}
	default:
		return StaticMapKey{typ: s.Type, code: s.valScalar}
	}
}

func (s Static) Equals(o *Static) bool {
	// if one is nil, they are not equal
	if s.Type == TypeNil || o.Type == TypeNil {
		return false
	}

	switch s.Type {
	case TypeInt, TypeDuration:
		switch o.Type {
		case TypeInt, TypeDuration:
			return s.valScalar == o.valScalar
		case TypeStatus:
			// only int can be compared to status
			return s.Type == TypeInt && s.valScalar == o.valScalar
		case TypeFloat:
			of := math.Float64frombits(o.valScalar)
			return s.Float() == of
		default:
			return false
		}
	case TypeStatus:
		switch o.Type {
		case TypeInt, TypeStatus:
			return s.valScalar == o.valScalar
		default:
			return false
		}
	case TypeFloat:
		sf := math.Float64frombits(s.valScalar)
		return sf == o.Float()
	case TypeKind, TypeBoolean:
		return s.Type == o.Type && s.valScalar == o.valScalar
	case TypeString, TypeIntArray, TypeFloatArray, TypeBooleanArray:
		return s.Type == o.Type && bytes.Equal(s.valBytes, o.valBytes)
	case TypeStringArray:
		return s.Type == o.Type && slices.Equal(s.valStrings, o.valStrings)
	default:
		// should not be reached
		return false
	}
}

func (s Static) NotEquals(o *Static) bool {
	if s.Type == TypeNil || o.Type == TypeNil {
		return false
	}

	return !s.Equals(o)
}

func (s Static) StrictEquals(o *Static) bool {
	if s.Type != o.Type {
		return false
	}

	switch s.Type {
	case TypeFloat:
		sf := math.Float64frombits(s.valScalar)
		of := math.Float64frombits(o.valScalar)
		return sf == of
	case TypeString, TypeIntArray, TypeFloatArray, TypeBooleanArray:
		return bytes.Equal(s.valBytes, o.valBytes)
	case TypeStringArray:
		return slices.Equal(s.valStrings, o.valStrings)
	case TypeNil:
		return true
	default:
		return s.valScalar == o.valScalar
	}
}

func (s Static) IsNil() bool {
	return s.Type == TypeNil
}

func (s Static) compare(o *Static) int {
	if s.Type != o.Type {
		if s.isNumeric() && o.isNumeric() {
			return cmp.Compare(s.Float(), o.Float())
		}
		return cmp.Compare(s.Type, o.Type)
	}

	switch s.Type {
	case TypeString, TypeBooleanArray:
		return bytes.Compare(s.valBytes, o.valBytes)
	case TypeIntArray:
		sa, _ := s.IntArray()
		oa, _ := o.IntArray()
		return slices.Compare(sa, oa)
	case TypeFloatArray:
		sa, _ := s.FloatArray()
		oa, _ := o.FloatArray()
		return slices.Compare(sa, oa)
	case TypeStringArray:
		return slices.Compare(s.valStrings, o.valStrings)
	case TypeNil:
		return 0
	default:
		return cmp.Compare(int64(s.valScalar), int64(o.valScalar))
	}
}

// Elements iterate over the elements of a Static value. If the Static is not an array,
// it will loop over itself as the only element
func (s Static) Elements() iter.Seq2[int, Static] {
	return func(fn func(int, Static) bool) {
		switch s.Type {
		case TypeIntArray:
			ints, _ := s.IntArray()
			for i, n := range ints {
				if !fn(i, NewStaticInt(n)) {
					return
				}
			}
		case TypeFloatArray:
			floats, _ := s.FloatArray()
			for i, f := range floats {
				if !fn(i, NewStaticFloat(f)) {
					return
				}
			}
		case TypeStringArray:
			strs, _ := s.StringArray()
			for i, str := range strs {
				if !fn(i, NewStaticString(str)) {
					return
				}
			}
		case TypeBooleanArray:
			bools, _ := s.BooleanArray()
			for i, b := range bools {
				if !fn(i, NewStaticBool(b)) {
					return
				}
			}
		default:
			fn(0, s)
		}
	}
}

func (s Static) Int() (int, bool) {
	if s.Type != TypeInt {
		return 0, false
	}
	return int(s.valScalar), true
}

func (s Static) Float() float64 {
	switch s.Type {
	case TypeFloat:
		return math.Float64frombits(s.valScalar)
	case TypeInt:
		return float64(int(s.valScalar))
	case TypeDuration:
		return float64(int64(s.valScalar))
	default:
		return math.NaN()
	}
}

func (s Static) Bool() (bool, bool) {
	return s.valScalar != 0, s.Type == TypeBoolean
}

func (s Static) Duration() (time.Duration, bool) {
	if s.Type != TypeDuration {
		return 0, false
	}
	return time.Duration(s.valScalar), true
}

func (s Static) Status() (Status, bool) {
	if s.Type != TypeStatus {
		return 0, false
	}
	return Status(s.valScalar), true
}

func (s Static) Kind() (Kind, bool) {
	if s.Type != TypeKind {
		return 0, false
	}
	return Kind(s.valScalar), true
}

func (s Static) IntArray() ([]int, bool) {
	if s.Type != TypeIntArray {
		return nil, false
	}

	if s.valBytes == nil {
		return nil, true
	}
	if len(s.valBytes) == 0 {
		return []int{}, true
	}
	numInts := uintptr(len(s.valBytes)) / unsafe.Sizeof(int(0))
	return unsafe.Slice((*int)(unsafe.Pointer(&s.valBytes[0])), numInts), true
}

func (s Static) Int64Array() ([]int64, bool) {
	if s.Type != TypeIntArray {
		return nil, false
	}

	if s.valBytes == nil {
		return nil, true
	}
	if len(s.valBytes) == 0 {
		return []int64{}, true
	}
	numInts := uintptr(len(s.valBytes)) / unsafe.Sizeof(int64(0))
	return unsafe.Slice((*int64)(unsafe.Pointer(&s.valBytes[0])), numInts), true
}

func (s Static) FloatArray() ([]float64, bool) {
	if s.Type != TypeFloatArray {
		return nil, false
	}

	if s.valBytes == nil {
		return nil, true
	}
	if len(s.valBytes) == 0 {
		return []float64{}, true
	}
	numFloats := uintptr(len(s.valBytes)) / unsafe.Sizeof(float64(0))
	return unsafe.Slice((*float64)(unsafe.Pointer(&s.valBytes[0])), numFloats), true
}

func (s Static) StringArray() ([]string, bool) {
	if s.Type != TypeStringArray {
		return nil, false
	}

	return s.valStrings, true
}

func (s Static) BooleanArray() ([]bool, bool) {
	if s.Type != TypeBooleanArray {
		return nil, false
	}

	if s.valBytes == nil {
		return nil, true
	}
	if len(s.valBytes) == 0 {
		return []bool{}, true
	}
	return unsafe.Slice((*bool)(unsafe.Pointer(&s.valBytes[0])), len(s.valBytes)), true
}

// Clone returns a copy of s that shares no array memory with s.
func (s Static) Clone() Static {
	switch s.Type {
	case TypeIntArray, TypeFloatArray, TypeBooleanArray:
		s.valBytes = bytes.Clone(s.valBytes)
	case TypeStringArray:
		s.valStrings = slices.Clone(s.valStrings)
	}
	return s
}

func (s Static) isNumeric() bool {
	return s.Type.isNumeric()
}

func (s *Static) sumInto(o *Static) {
	if s.Type != o.Type {
		return
	}
	switch s.Type {
	case TypeInt:
		s.valScalar = uint64(int(s.valScalar) + int(o.valScalar))
	case TypeDuration:
		s.valScalar = uint64(time.Duration(s.valScalar) + time.Duration(o.valScalar))
	case TypeFloat:
		sf := math.Float64frombits(s.valScalar)
		of := math.Float64frombits(o.valScalar)
		s.valScalar = math.Float64bits(sf + of)
	}
}

func (s Static) divideBy(f float64) Static {
	switch s.Type {
	case TypeInt:
		return NewStaticFloat(float64(s.valScalar) / f) // there's no integer division in traceql
	case TypeDuration:
		return NewStaticDuration(time.Duration(s.valScalar) / time.Duration(f))
	case TypeFloat:
		sf := math.Float64frombits(s.valScalar)
		return NewStaticFloat(sf / f)
	}
	return s
}

func (s Static) append(o Static) (Static, bool) {
	switch s.Type {
	case TypeString:
		values := make([]string, 0, 2)
		values = append(values, s.EncodeToString(false))

		switch o.Type {
		case TypeString:
			values = append(values, o.EncodeToString(false))
		case TypeStringArray:
			arr, _ := o.StringArray()
			values = append(values, arr...)
		default:
			return StaticNil, false
		}
		return NewStaticStringArray(values), true
	case TypeStringArray:
		values := make([]string, 0, 2)
		arr, _ := s.StringArray()
		values = append(values, arr...)

		switch o.Type {
		case TypeString:
			values = append(values, o.EncodeToString(false))
		case TypeStringArray:
			arr, _ = o.StringArray()
			values = append(values, arr...)
		default:
			return StaticNil, false
		}
		return NewStaticStringArray(values), true
	case TypeInt:
		values := make([]int, 0, 2)
		n, _ := s.Int()
		values = append(values, n)

		switch o.Type {
		case TypeInt:
			n, _ = o.Int()
			values = append(values, n)
		case TypeIntArray:
			arr, _ := o.IntArray()
			values = append(values, arr...)
		default:
			return StaticNil, false
		}
		return NewStaticIntArray(values), true
	case TypeIntArray:
		values := make([]int, 0, 2)
		arr, _ := s.IntArray()
		values = append(values, arr...)

		switch o.Type {
		case TypeInt:
			n, _ := o.Int()
			values = append(values, n)
		case TypeIntArray:
			arr, _ := o.IntArray()
			values = append(values, arr...)
		default:
			return StaticNil, false
		}
		return NewStaticIntArray(values), true
	case TypeFloat:
		values := make([]float64, 0, 2)
		values = append(values, s.Float())

		switch o.Type {
		case TypeFloat:
			values = append(values, o.Float())
		case TypeFloatArray:
			arr, _ := o.FloatArray()
			values = append(values, arr...)
		default:
			return StaticNil, false
		}
		return NewStaticFloatArray(values), true
	case TypeFloatArray:
		values := make([]float64, 0, 2)
		arr, _ := s.FloatArray()
		values = append(values, arr...)

		switch o.Type {
		case TypeFloat:
			values = append(values, o.Float())
		case TypeFloatArray:
			arr, _ = o.FloatArray()
			values = append(values, arr...)
		default:
			return StaticNil, false
		}
		return NewStaticFloatArray(values), true
	case TypeBoolean:
		values := make([]bool, 0, 2)
		b, _ := s.Bool()
		values = append(values, b)

		switch o.Type {
		case TypeBoolean:
			b, _ = o.Bool()
			values = append(values, b)
		case TypeBooleanArray:
			arr, _ := o.BooleanArray()
			values = append(values, arr...)
		default:
			return StaticNil, false
		}
		return NewStaticBooleanArray(values), true
	case TypeBooleanArray:
		values := make([]bool, 0, 2)
		arr, _ := s.BooleanArray()
		values = append(values, arr...)

		switch o.Type {
		case TypeBoolean:
			b, _ := o.Bool()
			values = append(values, b)
		case TypeBooleanArray:
			arr, _ := o.BooleanArray()
			values = append(values, arr...)
		default:
			return StaticNil, false
		}
		return NewStaticBooleanArray(values), true
	}
	return StaticNil, false
}

func (Static) referencesSpan() bool {
	return false
}

func (s Static) impliedType() StaticType {
	return s.Type
}

// nolint: revive
func (Static) __fieldExpression() {}

// nolint: revive
func (Static) __scalarExpression() {}

// **********************
// Attributes
// **********************

type Attribute struct {
	Name      string         // 16 bytes
	Scope     AttributeScope // 1 byte - aligned with other fields
	Parent    bool           // 1 byte - aligned with other fields
	Intrinsic Intrinsic      // 1 byte - aligned with other fields
}

// NewAttribute creates a new attribute with the given identifier string.
func NewAttribute(att string) Attribute {
	return Attribute{
		Scope:     AttributeScopeNone,
		Parent:    false,
		Name:      att,
		Intrinsic: IntrinsicNone,
	}
}

// nolint: revive
func (Attribute) __fieldExpression() {}

func (a Attribute) impliedType() StaticType {
	switch a.Intrinsic {
	case IntrinsicDuration:
		return TypeDuration
	case IntrinsicChildCount:
		return TypeInt
	case IntrinsicName:
		return TypeString
	case IntrinsicStatus:
		return TypeStatus
	case IntrinsicStatusMessage:
		return TypeString
	case IntrinsicKind:
		return TypeKind
	case IntrinsicEventName:
		return TypeString
	case IntrinsicEventTimeSinceStart:
		return TypeDuration
	case IntrinsicLinkTraceID:
		return TypeString
	case IntrinsicLinkSpanID:
		return TypeString
	case IntrinsicParent:
		return TypeNil
	case IntrinsicTraceDuration:
		return TypeDuration
	case IntrinsicTraceRootService:
		return TypeString
	case IntrinsicTraceRootSpan:
		return TypeString
	case IntrinsicNestedSetLeft:
		return TypeInt
	case IntrinsicNestedSetRight:
		return TypeInt
	case IntrinsicNestedSetParent:
		return TypeInt
	case IntrinsicTraceID:
		return TypeString
	case IntrinsicSpanID:
		return TypeString
	case IntrinsicParentID:
		return TypeString
	}

	return TypeAttribute
}

func (Attribute) referencesSpan() bool {
	return true
}

// NewScopedAttribute creates a new scopedattribute with the given identifier string.
// this handles parent, span, and resource scopes.
func NewScopedAttribute(scope AttributeScope, parent bool, att string) Attribute {
	intrinsic := IntrinsicNone
	// if we are explicitly passed a resource or span scopes then we shouldn't parse for intrinsic
	if scope == AttributeScopeNone && !parent {
		intrinsic = intrinsicFromString(att)
	}

	return Attribute{
		Scope:     scope,
		Parent:    parent,
		Name:      att,
		Intrinsic: intrinsic,
	}
}

func NewIntrinsic(n Intrinsic) Attribute {
	return Attribute{
		Scope:     AttributeScopeNone,
		Parent:    false,
		Name:      n.String(),
		Intrinsic: n,
	}
}

var (
	_ PipelineElement = (*Pipeline)(nil)
	_ PipelineElement = (*Aggregate)(nil)
	_ PipelineElement = (*SpansetOperation)(nil)
	_ PipelineElement = (*SpansetFilter)(nil)
	_ PipelineElement = (*CoalesceOperation)(nil)
	_ PipelineElement = (*ScalarFilter)(nil)
	_ PipelineElement = (*GroupOperation)(nil)
)
