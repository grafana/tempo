package traceql

func (r RootExpr) extractConditions(request FetchSpansRequest) map[string]FetchSpansRequest {
	out := make(map[string]FetchSpansRequest, len(r.Pipeline))
	for key, p := range r.Pipeline {
		req := request
		p.extractConditions(&req, ConditionSpanRequired)
		if sp := r.BatchSpanProcessor[key]; sp != nil {
			sp.extractConditions(&req)
		}
		out[key] = req
	}
	return out
}

func (f SpansetFilter) extractConditions(request *FetchSpansRequest, reqLevel ConditionRequirement) {
	f.Expression.extractConditions(request, reqLevel)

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
			Required:  reqLevel,
		})
	}
}

// extractConditions on Select puts its conditions into the SecondPassConditions
func (o SelectOperation) extractConditions(request *FetchSpansRequest, _ ConditionRequirement) {
	selectR := &FetchSpansRequest{}
	for _, expr := range o.attrs {
		expr.extractConditions(selectR, ConditionOptional)
	}
	// copy any conditions to the normal request's SecondPassConditions
	request.SecondPassConditions = append(request.SecondPassConditions, selectR.Conditions...)
}

func (o *BinaryOperation) extractConditions(request *FetchSpansRequest, reqLevel ConditionRequirement) {
	// TODO we can further optimise this by attempting to execute every FieldExpression, if they only contain statics it should resolve
	switch l := o.LHS.(type) {
	case Attribute:
		switch r := o.RHS.(type) {
		case Static:
			switch {
			case (r.Type == TypeNil && o.Op == OpNotEqual) || !o.Op.isBoolean(): // the fetch layer can't build predicates on operators that are not boolean
				request.appendCondition(Condition{
					Attribute: l,
					Op:        OpNone,
					Operands:  nil,
					Required:  reqLevel,
				})
			case r.Type == TypeBoolean && (o.Op == OpOr || o.Op == OpAnd):
				req := reqLevel
				if o.Op == OpOr {
					req = ConditionOptional
				}
				request.appendCondition(Condition{
					Attribute: l,
					Op:        OpNone,
					Operands:  nil,
					Required:  req,
				})
			default:
				request.appendCondition(Condition{
					Attribute: l,
					Op:        o.Op,
					Operands:  []Static{r},
					Required:  reqLevel,
				})
			}
		case Attribute:
			// Both sides are attributes, just fetch both
			request.appendCondition(Condition{
				Attribute: l,
				Op:        OpNone,
				Operands:  nil,
				Required:  reqLevel,
			})
			request.appendCondition(Condition{
				Attribute: r,
				Op:        OpNone,
				Operands:  nil,
				Required:  reqLevel,
			})
		default:
			// Just fetch LHS and try to do something smarter with RHS.
			// Only OpAnd guarantees RHS must also hold on its own.
			rhsReq := ConditionOptional
			if o.Op == OpAnd {
				rhsReq = reqLevel
			}
			request.appendCondition(Condition{
				Attribute: l,
				Op:        OpNone,
				Operands:  nil,
				Required:  reqLevel,
			})
			o.RHS.extractConditions(request, rhsReq)
		}
	case Static:
		switch r := o.RHS.(type) {
		case Static:
			return // if both are Static, don't need to send any conditions
		case Attribute:
			switch {
			case (l.Type == TypeNil && o.Op == OpNotEqual) || !o.Op.isBoolean(): // the fetch layer can't build predicates on operators that are not boolean
				request.appendCondition(Condition{
					Attribute: r,
					Op:        OpNone,
					Operands:  nil,
					Required:  reqLevel,
				})
			case l.Type == TypeBoolean && (o.Op == OpOr || o.Op == OpAnd):
				req := reqLevel
				if o.Op == OpOr {
					req = ConditionOptional
				}
				request.appendCondition(Condition{
					Attribute: r,
					Op:        OpNone,
					Operands:  nil,
					Required:  req,
				})
			default:
				req := reqLevel
				// Ordering operators with Static on the LHS (e.g. 10 < .x) are kept
				// un-flipped here, so do not mark them required.
				if o.Op == OpLess || o.Op == OpLessEqual || o.Op == OpGreater || o.Op == OpGreaterEqual {
					req = ConditionOptional
				}
				request.appendCondition(Condition{
					Attribute: r,
					Op:        o.Op,
					Operands:  []Static{l},
					Required:  req,
				})
			}
		default:
			rhsReq := ConditionOptional
			if o.Op == OpAnd {
				rhsReq = reqLevel
			} else if o.Op == OpEqual {
				if b, ok := l.Bool(); ok && b {
					rhsReq = reqLevel
				}
			}
			o.RHS.extractConditions(request, rhsReq)
		}
	default:
		childReq := ConditionOptional
		switch {
		case o.Op == OpAnd || !o.Op.isBoolean():
			childReq = reqLevel
		case o.Op == OpEqual:
			if r, ok := o.RHS.(Static); ok {
				if b, ok := r.Bool(); ok && b {
					childReq = reqLevel
				}
			}
		}
		o.LHS.extractConditions(request, childReq)
		o.RHS.extractConditions(request, childReq)
	}
}

func (o UnaryOperation) extractConditions(request *FetchSpansRequest, reqLevel ConditionRequirement) {
	// TODO when Op is Not we should just either negate all inner Operands or just fetch the columns with OpNone
	if o.Op == OpNot {
		reqLevel = ConditionOptional
	}

	switch expr := o.Expression.(type) {
	case Attribute:
		switch o.Op {
		case OpExists, OpNotExists:
			request.appendCondition(Condition{
				Attribute: expr,
				Op:        o.Op,
				Operands:  nil,
				Required:  reqLevel,
			})
			return
		default:
			expr.extractConditions(request, reqLevel)
		}
	default:
		expr.extractConditions(request, reqLevel)
	}
}

func (s Static) extractConditions(*FetchSpansRequest, ConditionRequirement) {
}

func (a Attribute) extractConditions(request *FetchSpansRequest, reqLevel ConditionRequirement) {
	request.appendCondition(Condition{
		Attribute: a,
		Op:        OpNone,
		Operands:  nil,
		Required:  reqLevel,
	})
}
