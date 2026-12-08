package traceql

func (r RootExpr) extractConditions(request FetchSpansRequest) map[string]FetchSpansRequest {
	out := make(map[string]FetchSpansRequest, len(r.Pipeline))
	for key, p := range r.Pipeline {
		req := request
		p.extractConditions(&req)
		if sp := r.BatchSpanProcessor[key]; sp != nil {
			sp.extractConditions(&req)
		}
		req.fetchNilCheckedValues()
		out[key] = req
	}
	return out
}

// fetchNilCheckedValues fetches the values of the attributes that are checked for nil, when spans can
// be returned by other conditions. OpNotExists only marks the spans that are missing the attribute, so
// a span that has it, but is returned for another condition, would look like it's missing it too.
// With the values fetched, every span has either the value or the marker.
func (f *FetchSpansRequest) fetchNilCheckedValues() {
	if f.AllConditions {
		return
	}
	for _, c := range f.Conditions {
		if c.Op == OpNotExists && c.Attribute.Intrinsic == IntrinsicNone && !f.fetchesValues(c.Attribute) {
			f.appendCondition(Condition{Attribute: c.Attribute, Op: OpNone})
		}
	}
}

// fetchesValues returns true if the request fetches every value of the attribute.
func (f *FetchSpansRequest) fetchesValues(a Attribute) bool {
	for _, c := range f.Conditions {
		if c.Attribute == a && c.Op == OpNone && len(c.Operands) == 0 {
			return true
		}
	}
	return false
}

func (f SpansetFilter) extractConditions(request *FetchSpansRequest) {
	f.Expression.extractConditions(request)

	// For empty spansets { } ensure there is something that matches all spans.
	// Use start time which would have been selected as part of the second pass
	// metadata, and is still fairly efficient to pull back.
	if s, ok := f.Expression.(Static); ok {
		if b, ok := s.Bool(); !ok || !b {
			return
		}

		for _, c := range request.Conditions {
			if c.Attribute.Intrinsic != IntrinsicNone && c.Op == OpNone {
				// A different match-all intrinsic is already present.
				return
			}
		}

		request.appendCondition(Condition{
			Attribute: NewIntrinsic(IntrinsicSpanStartTime),
			Op:        OpNone,
		})
	}
}

// extractConditions on Select puts its conditions into the SecondPassConditions
func (o SelectOperation) extractConditions(request *FetchSpansRequest) {
	selectR := &FetchSpansRequest{}
	for _, expr := range o.attrs {
		expr.extractConditions(selectR)
	}
	// copy any conditions to the normal request's SecondPassConditions
	request.SecondPassConditions = append(request.SecondPassConditions, selectR.Conditions...)
}

func (o *BinaryOperation) extractConditions(request *FetchSpansRequest) {
	// TODO we can further optimise this by attempting to execute every FieldExpression, if they only contain statics it should resolve
	switch l := o.LHS.(type) {
	case Attribute:
		switch r := o.RHS.(type) {
		case Static:
			switch {
			case (o.RHS.(Static).Type == TypeNil && o.Op == OpNotEqual) || !o.Op.isBoolean(): // the fetch layer can't build predicates on operators that are not boolean
				request.appendCondition(Condition{
					Attribute: l,
					Op:        OpNone,
					Operands:  nil,
				})
			case r.Type == TypeBoolean && (o.Op == OpOr || o.Op == OpAnd):
				request.appendCondition(Condition{
					Attribute: l,
					Op:        OpNone,
					Operands:  nil,
				})
			default:
				request.appendCondition(Condition{
					Attribute: l,
					Op:        o.Op,
					Operands:  []Static{r},
				})
			}
		case Attribute:
			// Both sides are attributes, just fetch both
			request.appendCondition(Condition{
				Attribute: o.LHS.(Attribute),
				Op:        OpNone,
				Operands:  nil,
			})
			request.appendCondition(Condition{
				Attribute: o.RHS.(Attribute),
				Op:        OpNone,
				Operands:  nil,
			})
		default:
			// Just fetch LHS and try to do something smarter with RHS
			request.appendCondition(Condition{
				Attribute: o.LHS.(Attribute),
				Op:        OpNone,
				Operands:  nil,
			})
			o.RHS.extractConditions(request)
		}
	case Static:
		switch r := o.RHS.(type) {
		case Static:
			return // if both are Static, don't need to send any conditions
		case Attribute:
			switch {
			case (o.LHS.(Static).Type == TypeNil && o.Op == OpNotEqual) || !o.Op.isBoolean(): // the fetch layer can't build predicates on operators that are not boolean
				request.appendCondition(Condition{
					Attribute: r,
					Op:        OpNone,
					Operands:  nil,
				})
			case l.Type == TypeBoolean && (o.Op == OpOr || o.Op == OpAnd):
				request.appendCondition(Condition{
					Attribute: r,
					Op:        OpNone,
					Operands:  nil,
				})
			default:
				request.appendCondition(Condition{
					Attribute: r,
					Op:        o.Op,
					Operands:  []Static{l},
				})
			}
		default:
			o.RHS.extractConditions(request)
		}
	default:
		o.LHS.extractConditions(request)
		o.RHS.extractConditions(request)
		request.AllConditions = request.AllConditions && (o.Op != OpOr)
	}
}

func (o UnaryOperation) extractConditions(request *FetchSpansRequest) {
	switch expr := o.Expression.(type) {
	case Attribute:
		switch o.Op {
		case OpExists, OpNotExists:
			request.appendCondition(Condition{
				Attribute: expr,
				Op:        o.Op,
				Operands:  nil,
			})
			return
		default:
			expr.extractConditions(request)
		}
	default:
		if o.Op == OpNot {
			o.extractForcedOpNone(request)
			return
		}
		expr.extractConditions(request)
	}
}

// extractForcedOpNone extracts the conditions for a negation that the demorgan rewrite
// could not eliminate. Pushing the inner predicates down as-is would return exactly the spans
// that the negation excludes, so the columns are fetched without filtering and the engine
// evaluates the negation itself. The negation is only true when the inner expression is false,
// which needs either the attribute to be present, or for an exists check like !(.a != nil),
// the attribute to be missing. So those get an OpNotExists condition too.
func (o UnaryOperation) extractForcedOpNone(request *FetchSpansRequest) {
	inner := &FetchSpansRequest{}
	o.Expression.extractConditions(inner)

	// Requiring every condition drops spans that the negation can match when an attribute is
	// missing (e.g. !(.a > 1 && .b > 1) or !!(.a > 1 || .b > 1)).
	allConditions := !needsOptionalConditions(o.Expression, true)

	for _, c := range inner.Conditions {
		if c.Attribute.Intrinsic == IntrinsicNone {
			switch c.Op {
			case OpExists:
				request.appendCondition(
					Condition{Attribute: c.Attribute, Op: OpNone},
					Condition{Attribute: c.Attribute, Op: OpNotExists},
				)
				allConditions = false
				continue
			case OpNotExists:
				// !(.a = nil) is only true when .a is present, which is the same fetch as OpNone. An
				// enclosing negation like !!(.a = nil) still sees that it's an exists check.
				request.appendCondition(Condition{Attribute: c.Attribute, Op: OpExists})
				continue
			}
		}
		// The operands aren't used to filter. They tell the fetch layer which value types the
		// engine can compare, so it can skip the others.
		request.appendCondition(Condition{
			Attribute: c.Attribute,
			Op:        OpNone,
			Operands:  c.Operands,
		})
	}
	request.AllConditions = request.AllConditions && allConditions
}

// anyFieldExpr reports whether pred holds for e or any of its child expressions.
func anyFieldExpr(e FieldExpression, pred func(FieldExpression) bool) bool {
	if pred(e) {
		return true
	}
	switch e := e.(type) {
	case *BinaryOperation:
		return anyFieldExpr(e.LHS, pred) || anyFieldExpr(e.RHS, pred)
	case UnaryOperation:
		return anyFieldExpr(e.Expression, pred)
	}
	return false
}

// needsOptionalConditions reports whether e (under the given negation parity) can match a span
// when one of its referenced attributes is missing, requiring AllConditions to be false.
func needsOptionalConditions(e FieldExpression, negated bool) bool {
	switch e := e.(type) {
	case *BinaryOperation:
		if (e.Op == OpAnd && negated) || (e.Op == OpOr && !negated) {
			return true
		}
		return needsOptionalConditions(e.LHS, negated) || needsOptionalConditions(e.RHS, negated)
	case UnaryOperation:
		if e.Op == OpNot {
			return needsOptionalConditions(e.Expression, !negated)
		}
		return needsOptionalConditions(e.Expression, negated)
	}
	return false
}

func (s Static) extractConditions(*FetchSpansRequest) {
}

func (a Attribute) extractConditions(request *FetchSpansRequest) {
	request.appendCondition(Condition{
		Attribute: a,
		Op:        OpNone,
		Operands:  nil,
	})
}
