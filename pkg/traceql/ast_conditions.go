package traceql

func (r RootExpr) extractConditions(request FetchSpansRequest) map[string]FetchSpansRequest {
	out := make(map[string]FetchSpansRequest, len(r.Pipeline))
	for key, p := range r.Pipeline {
		req := request
		p.extractConditions(&req)
		if sp := r.BatchSpanProcessor[key]; sp != nil {
			sp.extractConditions(&req)
		}
		out[key] = req
	}
	return out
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

	// Requiring every condition drops the spans that the negation can match without all of the
	// attributes: !(.a > 1 && .b > 1) is true for a span with .a = 0 and no .b, and !(.a != nil)
	// is true for a span without .a. A single comparison, or an || of them, is only true when
	// all of its attributes are present, so those can keep requiring them.
	allConditions := !containsAnd(o.Expression)

	for _, c := range inner.Conditions {
		// The operands aren't used to filter. They tell the fetch layer which value types the
		// engine can compare, so it can skip the others.
		request.appendCondition(Condition{
			Attribute: c.Attribute,
			Op:        OpNone,
			Operands:  c.Operands,
		})
		if c.Op == OpExists && c.Attribute.Intrinsic == IntrinsicNone {
			request.appendCondition(Condition{
				Attribute: c.Attribute,
				Op:        OpNotExists,
			})
			allConditions = false
		}
	}
	request.AllConditions = request.AllConditions && allConditions
}

// containsAnd returns true if there is an && anywhere in the expression.
func containsAnd(e FieldExpression) bool {
	switch e := e.(type) {
	case *BinaryOperation:
		return e.Op == OpAnd || containsAnd(e.LHS) || containsAnd(e.RHS)
	case UnaryOperation:
		return containsAnd(e.Expression)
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
