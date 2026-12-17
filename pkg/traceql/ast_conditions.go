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
	// TODO when Op is Not we should just either negate all inner Operands or just fetch the columns with OpNone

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
		expr.extractConditions(request)
	}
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

// extractTraceRequiredConditions collects conditions that must each be satisfied by
// at least one span in a matching trace. Only positive, non-nil-matching conditions
// are returned so callers can safely prune row groups or blocks where any condition
// cannot match.
func extractTraceRequiredConditions(p Pipeline) []Condition {
	var out []Condition
	extractRequiredFromPipeline(p, &out)
	return out
}

func extractRequiredFromPipeline(p Pipeline, out *[]Condition) {
	for _, element := range p.Elements {
		if _, ok := element.(SelectOperation); ok {
			return
		}
		extractRequiredFromElement(element, out)
	}
}

func extractRequiredFromElement(el PipelineElement, out *[]Condition) {
	switch e := el.(type) {
	case Pipeline:
		extractRequiredFromPipeline(e, out)
	case *SpansetFilter:
		if e != nil {
			extractRequiredFromFieldExpr(e.Expression, out)
		}
	case SpansetOperation:
		extractRequiredFromSpansetOp(e, out)
	case *SpansetOperation:
		if e != nil {
			extractRequiredFromSpansetOp(*e, out)
		}
	}
}

func extractRequiredFromSpansetOp(o SpansetOperation, out *[]Condition) {
	switch o.Op {
	case OpSpansetAnd,
		OpSpansetDescendant, OpSpansetAncestor,
		OpSpansetChild, OpSpansetParent,
		OpSpansetSibling,
		OpSpansetUnionDescendant, OpSpansetUnionAncestor,
		OpSpansetUnionChild, OpSpansetUnionParent,
		OpSpansetUnionSibling:
		extractRequiredFromElement(o.LHS, out)
		extractRequiredFromElement(o.RHS, out)
	case OpSpansetNotDescendant, OpSpansetNotAncestor,
		OpSpansetNotChild, OpSpansetNotParent,
		OpSpansetNotSibling:
		// Negated structural ops return RHS spans not matching LHS; LHS may be empty.
		extractRequiredFromElement(o.RHS, out)
	}
}

func isPositiveRequiredOp(op Operator) bool {
	switch op {
	case OpEqual, OpIn, OpGreater, OpGreaterEqual, OpLess, OpLessEqual, OpRegex, OpRegexMatchAny:
		return true
	default:
		return false
	}
}

func extractRequiredFromFieldExpr(expr FieldExpression, out *[]Condition) {
	switch e := expr.(type) {
	case *BinaryOperation:
		if e == nil {
			return
		}
		if l, ok := e.LHS.(Attribute); ok {
			if r, ok := e.RHS.(Static); ok {
				if r.Type != TypeNil && isPositiveRequiredOp(e.Op) {
					*out = append(*out, Condition{
						Attribute: l,
						Op:        e.Op,
						Operands:  []Static{r},
					})
				}
				return
			}
		}
		if l, ok := e.LHS.(Static); ok {
			if r, ok := e.RHS.(Attribute); ok {
				if l.Type != TypeNil && e.Op == OpEqual {
					*out = append(*out, Condition{
						Attribute: r,
						Op:        e.Op,
						Operands:  []Static{l},
					})
				}
				return
			}
		}
		if e.Op == OpAnd {
			extractRequiredFromFieldExpr(e.LHS, out)
			extractRequiredFromFieldExpr(e.RHS, out)
		}
	case UnaryOperation:
		if e.Op == OpExists {
			if attr, ok := e.Expression.(Attribute); ok {
				*out = append(*out, Condition{
					Attribute: attr,
					Op:        OpExists,
				})
			}
		}
	}
}
