package traceql

import (
	"fmt"
	"regexp"
)

// unsupportedError is returned for traceql features that are not yet supported.
type unsupportedError struct {
	feature string
}

func newUnsupportedError(feature string) *unsupportedError {
	return &unsupportedError{feature: feature}
}

func (e *unsupportedError) Error() string {
	return e.feature + " not yet supported"
}

func (r RootExpr) validate() error {
	for _, p := range r.Pipeline {
		if err := p.validate(); err != nil {
			return err
		}
	}

	for _, sp := range r.BatchSpanProcessor {
		if e, ok := sp.(Element); ok {
			if err := e.validate(); err != nil {
				return err
			}
		}
	}

	if r.expression != nil {
		if err := r.expression.validate(); err != nil {
			return err
		}
	}

	// Disallow compare() with second stage functions or math.
	if r.expression != nil && (r.expression.filter != nil || r.expression.op != OpNone) {
		for _, sp := range r.BatchSpanProcessor {
			if _, ok := sp.(*MetricsCompare); ok {
				return fmt.Errorf("`compare()` cannot be used with second stage functions")
			}
		}
	}

	return nil
}

func (p Pipeline) validate() error {
	seenSelect := false
	for _, e := range p.Elements {
		if err := e.validate(); err != nil {
			return err
		}
		switch e.(type) {
		case SelectOperation:
			seenSelect = true
		case *SpansetFilter:
			if seenSelect {
				return newUnsupportedError("spanset filter after select")
			}
		}
	}
	return nil
}

func (o GroupOperation) validate() error {
	// todo: once grouping is supported the below validation will apply
	if !o.Expression.referencesSpan() {
		return fmt.Errorf("grouping field expressions must reference the span: %s", o.String())
	}

	return o.Expression.validate()
}

func (o CoalesceOperation) validate() error {
	return nil
}

func (o SelectOperation) validate() error {
	for _, e := range o.attrs {
		if err := e.validate(); err != nil {
			return err
		}
	}

	return nil
}

func (o ScalarOperation) validate() error {
	if err := o.LHS.validate(); err != nil {
		return err
	}
	if err := o.RHS.validate(); err != nil {
		return err
	}

	if o.Op == OpNotExists || o.Op == OpExists {
		return fmt.Errorf("illegal operation for the given type: %s", o.String())
	}

	lhsT := o.LHS.impliedType()
	rhsT := o.RHS.impliedType()
	if !lhsT.isMatchingOperand(rhsT) {
		return fmt.Errorf("binary operations must operate on the same type: %s", o.String())
	}

	if !o.Op.binaryTypesValid(lhsT, rhsT) {
		return fmt.Errorf("illegal operation for the given types: %s", o.String())
	}

	return nil
}

func (a Aggregate) validate() error {
	if a.e == nil {
		return nil
	}

	if err := a.e.validate(); err != nil {
		return err
	}

	// aggregate field expressions require a type of a number or attribute
	t := a.e.impliedType()
	if t != TypeAttribute && !t.isNumeric() {
		return fmt.Errorf("aggregate field expressions must resolve to a number type: %s", a.String())
	}

	if !a.e.referencesSpan() {
		return fmt.Errorf("aggregate field expressions must reference the span: %s", a.String())
	}

	switch a.op {
	case aggregateCount, aggregateAvg, aggregateMin, aggregateMax, aggregateSum:
	default:
		return newUnsupportedError(fmt.Sprintf("aggregate operation (%v)", a.op))
	}

	return nil
}

func (o SpansetOperation) validate() error {
	if err := o.LHS.validate(); err != nil {
		return err
	}

	if o.Op == OpNotExists || o.Op == OpExists {
		return fmt.Errorf("illegal operation for the given type: %s", o.String())
	}

	return o.RHS.validate()
}

func (f SpansetFilter) validate() error {
	if err := f.Expression.validate(); err != nil {
		return err
	}

	t := f.Expression.impliedType()
	if t != TypeAttribute && t != TypeBoolean {
		return fmt.Errorf("span filter field expressions must resolve to a boolean: %s", f.String())
	}

	return nil
}

func (f ScalarFilter) validate() error {
	if err := f.LHS.validate(); err != nil {
		return err
	}
	if err := f.RHS.validate(); err != nil {
		return err
	}

	lhsT := f.LHS.impliedType()
	rhsT := f.RHS.impliedType()
	if !lhsT.isMatchingOperand(rhsT) {
		return fmt.Errorf("binary operations must operate on the same type: %s", f.String())
	}

	if !f.Op.binaryTypesValid(lhsT, rhsT) {
		return fmt.Errorf("illegal operation for the given types: %s", f.String())
	}

	// Only supported expression types
	switch f.LHS.(type) {
	case Aggregate:
	default:
		return newUnsupportedError("scalar filter lhs of type (%v)")
	}

	switch f.RHS.(type) {
	case Static:
	default:
		return newUnsupportedError("scalar filter rhs of type (%v)")
	}

	return nil
}

func (o *BinaryOperation) validate() error {
	if !o.validateComputed {
		o.validateComputed = true
		o.validateCache = o.computeValidate()
	}
	return o.validateCache
}

func (o *BinaryOperation) computeValidate() error {
	if err := o.LHS.validate(); err != nil {
		return err
	}
	if err := o.RHS.validate(); err != nil {
		return err
	}

	lhsT := o.LHS.impliedType()
	rhsT := o.RHS.impliedType()

	if o.Op == OpNotExists || o.Op == OpExists {
		return fmt.Errorf("illegal operation for the given type: %s", o.String())
	}

	if !lhsT.isMatchingOperand(rhsT) {
		return fmt.Errorf("binary operations must operate on the same type: %s", o.String())
	}

	if !o.Op.binaryTypesValid(lhsT, rhsT) {
		return fmt.Errorf("illegal operation for the given types: %s", o.String())
	}

	// if this is a regex operator confirm the RHS is a valid regex
	if o.Op == OpRegex || o.Op == OpNotRegex {
		static, ok := o.RHS.(Static)
		if !ok {
			return fmt.Errorf("invalid type for %s or %s: %s", OpRegex, OpNotRegex, o.RHS.String())
		}

		switch rhsT {
		case TypeString:
			_, err := regexp.Compile(static.EncodeToString(false))
			if err != nil {
				return fmt.Errorf("invalid regex: %s", o.RHS.String())
			}
		case TypeStringArray:
			strs, _ := static.StringArray()
			for _, str := range strs {
				_, err := regexp.Compile(str)
				if err != nil {
					return fmt.Errorf("invalid regex: %s", o.RHS.String())
				}
			}
		default:
			return fmt.Errorf("invalid type for %s or %s: %s", OpRegex, OpNotRegex, o.RHS.String())
		}
	}

	// Static on the LHS of ordering comparisons is not flipped during condition extraction
	// (e.g. `{ 2s < duration }`, `{ 5 > span.num }`).
	if _, lhsStatic := o.LHS.(Static); lhsStatic {
		if _, rhsAttr := o.RHS.(Attribute); rhsAttr && o.Op.isOrdering() {
			return newUnsupportedError("static on lhs of ordering comparison")
		}
	}

	// Static boolean operands in || do not fetch all spans or clear AllConditions properly
	// (e.g. `{ .a || true }`, `{ span.foo = "bar" || true }`).
	if o.Op == OpOr && o.referencesSpan() {
		_, lhsStatic := o.LHS.(Static)
		_, rhsStatic := o.RHS.(Static)
		if lhsStatic || rhsStatic {
			return newUnsupportedError("static boolean in OR expression")
		}
	}

	// Comparing a static-boolean && can evaluate to true even when every referenced attribute
	// is absent (e.g. `{ (span.foo = "bar" && false) = false }`, `{ !((span.foo = "bar" && false) = true) }`).
	switch o.Op {
	case OpEqual, OpNotEqual, OpIn, OpNotIn:
		if containsStaticAnd(o.LHS) || containsStaticAnd(o.RHS) {
			return newUnsupportedError("static boolean in AND comparison")
		}
	}

	// this condition may not be possible to hit since it's not parseable.
	// however, if we did somehow end up this situation, it would be good to return
	// a reasonable error
	switch o.Op {
	case OpSpansetChild,
		OpSpansetParent,
		OpSpansetDescendant,
		OpSpansetAncestor,
		OpSpansetSibling,
		OpSpansetNotChild,
		OpSpansetNotParent,
		OpSpansetNotSibling,
		OpSpansetNotAncestor,
		OpSpansetNotDescendant,
		OpSpansetUnionChild,
		OpSpansetUnionParent,
		OpSpansetUnionSibling,
		OpSpansetUnionAncestor,
		OpSpansetUnionDescendant:
		return newUnsupportedError(fmt.Sprintf("binary operation (%v)", o.Op))
	}

	return nil
}

func (o UnaryOperation) validate() error {
	if o.Op == OpNot {
		inner, negated := o.Expression, true
		for u, ok := inner.(UnaryOperation); ok && u.Op == OpNot; u, ok = inner.(UnaryOperation) {
			inner, negated = u.Expression, !negated
		}

		// Validate negated nil/exists checks using their effective operator so validity does not
		// depend on whether demorgan ran.
		if u, ok := inner.(UnaryOperation); ok && (u.Op == OpExists || u.Op == OpNotExists) {
			if negated {
				u.Op, _ = flipExistsOp(u.Op)
			}
			if err := u.validate(); err != nil {
				return err
			}
			if containsEventOrLinkAttr(u.Expression) {
				return newUnsupportedError("negation of event or link attribute")
			}
			return nil
		}

		if err := inner.validate(); err != nil {
			return err
		}
		if t := inner.impliedType(); t != TypeAttribute && !OpNot.unaryTypesValid(t) {
			return fmt.Errorf("illegal operation for the given type: %s", o.String())
		}
		if containsEventOrLinkAttr(inner) {
			return newUnsupportedError("negation of event or link attribute")
		}
		if containsNegatedStaticAnd(inner, negated) {
			return newUnsupportedError("static boolean in negated AND expression")
		}
		return nil
	}

	if err := o.Expression.validate(); err != nil {
		return err
	}

	if o.Op == OpExists || o.Op == OpNotExists {
		attr, ok := o.Expression.(Attribute)
		if !ok {
			return newUnsupportedError("nil check on non-attribute expression")
		}
		if o.Op == OpNotExists {
			switch {
			case attr.Intrinsic != IntrinsicNone:
				return fmt.Errorf("%s=nil is not valid because intrinsics cannot be nil", attr.String())
			case attr == NewScopedAttribute(AttributeScopeResource, false, "service.name"):
				return fmt.Errorf("%s=nil is not valid because resource.service.name cannot be nil", attr.String())
			case attr.Scope == AttributeScopeNone:
				return newUnsupportedError("unscoped attribute nil check")
			}
		}
	}

	if t := o.Expression.impliedType(); t != TypeAttribute && !o.Op.unaryTypesValid(t) {
		return fmt.Errorf("illegal operation for the given type: %s", o.String())
	}

	return nil
}

func containsEventOrLinkAttr(e FieldExpression) bool {
	switch e := e.(type) {
	case Attribute:
		return e.isEventOrLink()
	case *BinaryOperation:
		return containsEventOrLinkAttr(e.LHS) || containsEventOrLinkAttr(e.RHS)
	case UnaryOperation:
		return containsEventOrLinkAttr(e.Expression)
	}
	return false
}

func isStaticAnd(e *BinaryOperation) bool {
	return e.Op == OpAnd && e.referencesSpan() && (!e.LHS.referencesSpan() || !e.RHS.referencesSpan())
}

func containsStaticAnd(e FieldExpression) bool {
	switch e := e.(type) {
	case *BinaryOperation:
		if isStaticAnd(e) {
			return true
		}
		return containsStaticAnd(e.LHS) || containsStaticAnd(e.RHS)
	case UnaryOperation:
		return containsStaticAnd(e.Expression)
	}
	return false
}

// containsNegatedStaticAnd reports whether e (under the given negation parity) contains a
// negated && with a static operand and a span reference, e.g. `!(span.foo = "bar" && false)`.
// Under De Morgan's law that becomes an || with a static boolean, and under 3VL a static false
// can make the negation true even when every referenced attribute is absent. It's blocked for
// now until we decide to implement it.
func containsNegatedStaticAnd(e FieldExpression, negated bool) bool {
	switch e := e.(type) {
	case *BinaryOperation:
		if negated && isStaticAnd(e) {
			return true
		}
		if e.Op == OpAnd || e.Op == OpOr {
			return containsNegatedStaticAnd(e.LHS, negated) || containsNegatedStaticAnd(e.RHS, negated)
		}
	case UnaryOperation:
		if e.Op == OpNot {
			return containsNegatedStaticAnd(e.Expression, !negated)
		}
	}
	return false
}

func (s Static) validate() error {
	return nil
}

func (a Attribute) validate() error {
	if a.Parent {
		return newUnsupportedError("parent")
	}
	switch a.Intrinsic {
	case IntrinsicParent:
		return newUnsupportedError(fmt.Sprintf("intrinsic (%v)", a.Intrinsic))
	}

	return nil
}

func (h *Hints) validate() error {
	return nil
}
