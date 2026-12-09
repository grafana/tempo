package traceql

const (
	// TransformationDeMorgan is the name of the rewriter that pushes ! down to the comparisons.
	TransformationDeMorgan = "demorgan"
)

// newDeMorganRewriter creates an ASTRewriter that pushes ! down to the comparisons using De Morgan's laws.
func newDeMorganRewriter() *fieldExpressionRewriter {
	return &fieldExpressionRewriter{
		rewriteFunctions: []fieldExpressionRewriteFn{
			rewriteDeMorgan,
		},
	}
}

// rewriteDeMorgan is a fieldExpressionRewriteFn that pushes a negation down to the comparisons using
// De Morgan's laws and by flipping the comparison operators:
//
//	{ !(.a = "a") }             => { .a != "a" }
//	{ !(.a = "a" && .b = "b") } => { .a != "a" || .b != "b" }
//
// A comparison with a missing attribute or with a mismatched type is false. The negated comparison is
// false as well, like NULL in SQL: { !(.a = "a") } doesn't match spans without .a. This differs from
// evaluating the ! as written, which is true for a missing attribute. Only nil checks match a
// missing attribute, and they are never false for both: { !(.a != nil) } is { .a = nil }.
//
// Comparisons that can't be flipped keep their negation, and with it the evaluation as written.
// For example { !(.a > 1) } still matches spans without .a, because an attribute can be an array
// and the opposite operator is not the complement.
func rewriteDeMorgan(fe FieldExpression) (rewritten FieldExpression, rewriteCount int) {
	u, ok := fe.(UnaryOperation)
	if !ok || u.Op != OpNot {
		return fe, 0
	}

	negated, ok := negateExpression(u.Expression)
	if !ok {
		return fe, 0
	}
	return negated, 1
}

// negateExpression returns the negation of e with the negation pushed down to the comparisons. The
// returned bool is false when nothing could be pushed down.
func negateExpression(e FieldExpression) (FieldExpression, bool) {
	switch e := e.(type) {
	case *BinaryOperation:
		if e.Op == OpAnd || e.Op == OpOr {
			lhs, lhsOk := negateExpression(e.LHS)
			if !lhsOk {
				lhs = newUnaryOperation(OpNot, e.LHS)
			}
			rhs, rhsOk := negateExpression(e.RHS)
			if !rhsOk {
				rhs = newUnaryOperation(OpNot, e.RHS)
			}

			op := OpAnd
			if e.Op == OpAnd {
				op = OpOr
			}
			return newBinaryOperation(op, lhs, rhs), true
		}

		op, ok := negateComparison(e)
		if !ok {
			return nil, false
		}
		return newBinaryOperation(op, e.LHS, e.RHS), true

	case UnaryOperation:
		if e.Op == OpNot && e.Expression.impliedType() == TypeBoolean && !containsEventOrLinkAttr(e.Expression) {
			return e.Expression, true
		}

		// { .a != nil } and { .a = nil } check that the attribute exists. They are never false for both.
		attr, ok := e.Expression.(Attribute)
		if !ok || attr.isEventOrLink() {
			return nil, false
		}
		if op, ok := flipExistsOp(e.Op); ok {
			return newUnaryOperation(op, attr), true
		}
	}

	return nil, false
}

// negateComparison returns the operator that is the complement of the comparison, if there is one.
func negateComparison(b *BinaryOperation) (Operator, bool) {
	attr, ok := b.LHS.(Attribute)
	static, sOk := b.RHS.(Static)
	if !ok || !sOk {
		attr, ok = b.RHS.(Attribute)
		static, sOk = b.LHS.(Static)
	}
	if !ok || !sOk || static.Type == TypeNil || attr.isEventOrLink() {
		return OpNone, false
	}

	// Attributes can be arrays, which match when any element matches. For them the opposite ordering
	// operator is not the complement, so it's only flipped for the intrinsics that are never arrays.
	if b.Op.isOrdering() && !isScalarIntrinsic(attr) {
		return OpNone, false
	}

	return b.Op.Complement()
}

// isEventOrLink reports whether the attribute belongs to a span's events or links
// (a span can have multiple events or links, so one span can have multiple values).
func (a Attribute) isEventOrLink() bool {
	switch a.Scope {
	case AttributeScopeEvent, AttributeScopeLink:
		return true
	}

	switch a.Intrinsic {
	case IntrinsicEventName, IntrinsicEventTimeSinceStart, IntrinsicLinkSpanID, IntrinsicLinkTraceID:
		return true
	}

	return false
}

// isScalarIntrinsic returns true for intrinsics that have a single scalar value, never an array.
func isScalarIntrinsic(a Attribute) bool {
	switch a.Intrinsic {
	case IntrinsicDuration,
		IntrinsicName,
		IntrinsicStatusMessage,
		IntrinsicChildCount,
		IntrinsicTraceRootService,
		IntrinsicTraceRootSpan,
		IntrinsicTraceDuration,
		IntrinsicNestedSetLeft,
		IntrinsicNestedSetRight,
		IntrinsicNestedSetParent,
		IntrinsicInstrumentationName,
		IntrinsicInstrumentationVersion:
		return true
	}
	return false
}
