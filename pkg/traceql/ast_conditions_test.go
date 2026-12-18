package traceql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpansetFilter_extractConditions(t *testing.T) {
	tests := []struct {
		query           string
		conditions      []Condition
		allSpanRequired bool
	}{
		{
			query: `{ .foo = "bar" && "bzz" = .fzz }`,
			conditions: []Condition{
				newSpanReqCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
				newSpanReqCondition(NewAttribute("fzz"), OpEqual, NewStaticString("bzz")),
			},
			allSpanRequired: true,
		},
		{
			query: `{ .foo = "bar" || "bzz" = .fzz }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
				newCondition(NewAttribute("fzz"), OpEqual, NewStaticString("bzz")),
			},
			allSpanRequired: false,
		},
		{
			query:           `{ "foo" = "bar" }`,
			conditions:      []Condition{},
			allSpanRequired: false,
		},
		{
			query: `{ .foo = .bar }`,
			conditions: []Condition{
				newSpanReqCondition(NewAttribute("foo"), OpNone),
				newSpanReqCondition(NewAttribute("bar"), OpNone),
			},
			allSpanRequired: true,
		},
		{
			query: `{ (.foo = "bar") = true }`,
			conditions: []Condition{
				newSpanReqCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
			},
			allSpanRequired: true,
		},
		{
			query: `{ true = (.foo = "bar") }`,
			conditions: []Condition{
				newSpanReqCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
			},
			allSpanRequired: true,
		},
		{
			query: `{ (.foo = "bar") = .bar }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
				newCondition(NewAttribute("bar"), OpNone),
			},
			allSpanRequired: false,
		},
		{
			query: `{ .bar = (.foo = "bar") }`,
			conditions: []Condition{
				newSpanReqCondition(NewAttribute("bar"), OpNone),
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
			},
			allSpanRequired: false,
		},
		// TODO we need a smarter engine to handle this - we can either negate OpEqual or just fetch .fzz
		// {
		// 	query: `{ (.foo = "bar") = !(.fzz = "bzz") }`,
		// 	conditions: []Condition{
		// 		newCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
		// 		newCondition(NewAttribute("fzz"), OpNotEqual, NewStaticString("bzz")),
		// 	},
		// 	allSpanRequired: false,
		// },
		{
			query: `{ (.foo = "bar") = !.bar }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
				newCondition(NewAttribute("bar"), OpNone),
			},
			allSpanRequired: false,
		},
		{
			query: `{ .foo = .bar + 1 }`,
			conditions: []Condition{
				newSpanReqCondition(NewAttribute("foo"), OpNone),
				newCondition(NewAttribute("bar"), OpNone),
			},
			allSpanRequired: false,
		},
		{
			query: `{ (.foo = 2) && (.bar / 1 > 3) }`,
			conditions: []Condition{
				newSpanReqCondition(NewAttribute("foo"), OpEqual, NewStaticInt(2)),
				newCondition(NewAttribute("bar"), OpNone),
			},
			allSpanRequired: false,
		},
		{
			query: `{ .foo && true }`,
			conditions: []Condition{
				newSpanReqCondition(NewAttribute("foo"), OpEqual, NewStaticBool(true)),
			},
			allSpanRequired: true,
		},
		{
			query: `{ true || .foo }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticBool(true)),
			},
			allSpanRequired: false,
		},
		{
			query: `{ span.foo = nil }`,
			conditions: []Condition{
				newSpanReqCondition(NewScopedAttribute(AttributeScopeSpan, false, "foo"), OpNotExists),
			},
			allSpanRequired: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			expr, err := Parse(tt.query)
			require.NoError(t, err)

			pipeline, ok := expr.SinglePipeline()
			require.True(t, ok)
			spansetFilter := pipeline.Elements[0].(*SpansetFilter)

			req := &FetchSpansRequest{
				Conditions: []Condition{},
			}
			spansetFilter.extractConditions(req, ConditionSpanRequired)

			assert.Equal(t, tt.conditions, req.Conditions)
			assert.Nil(t, req.SecondPassConditions)
			assert.Equal(t, tt.allSpanRequired, req.AllSpanRequired(), "FetchSpansRequest.AllSpanRequired()")
		})
	}
}

func TestScalarFilter_extractConditions(t *testing.T) {
	tests := []struct {
		query           string
		conditions      []Condition
		allSpanRequired bool
	}{
		{
			query: `{ .foo = "a" } | count() > 10`,
			conditions: []Condition{
				newSpanReqCondition(NewAttribute("foo"), OpEqual, NewStaticString("a")),
			},
			allSpanRequired: true,
		},
		{
			query: `{ .foo = "a" } | avg(duration) > 10ms`,
			conditions: []Condition{
				newSpanReqCondition(NewAttribute("foo"), OpEqual, NewStaticString("a")),
				newCondition(NewIntrinsic(IntrinsicDuration), OpNone),
			},
			allSpanRequired: false,
		},
		{
			query: `({ span.http.status_code = 200 } | count()) > ({ span.http.status_code = 500 } | count())`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "http.status_code"), OpEqual, NewStaticInt(200)),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "http.status_code"), OpEqual, NewStaticInt(500)),
			},
			allSpanRequired: false,
		},
		{
			query: `{ .foo = "a" } | count() > 2`,
			conditions: []Condition{
				newSpanReqCondition(NewAttribute("foo"), OpEqual, NewStaticString("a")),
			},
			allSpanRequired: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			expr, err := Parse(tt.query)
			require.NoError(t, err)

			req := &FetchSpansRequest{
				Conditions: []Condition{},
			}
			pipeline, ok := expr.SinglePipeline()
			require.True(t, ok)
			pipeline.extractConditions(req, ConditionSpanRequired)

			assert.Equal(t, tt.conditions, req.Conditions)
			assert.Nil(t, req.SecondPassConditions)
			assert.Equal(t, tt.allSpanRequired, req.AllSpanRequired(), "FetchSpansRequest.AllSpanRequired()")
		})
	}
}

func TestStructuralNestedSet_extractConditions(t *testing.T) {
	tests := []struct {
		query           string
		conditions      []Condition
		allSpanRequired bool
	}{
		{
			query: `{} >> {}`,
			conditions: []Condition{
				newCondition(NewIntrinsic(IntrinsicStructuralDescendant), OpNone),
			},
			allSpanRequired: false,
		},
		{
			query: `{ nestedSetRight = 2 }`,
			conditions: []Condition{
				newSpanReqCondition(NewIntrinsic(IntrinsicNestedSetRight), OpEqual, NewStaticInt(2)),
			},
			allSpanRequired: true,
		},

		{
			query: `{ nestedSetParent = 1 } > { nestedSetLeft < 3 }`,
			conditions: []Condition{
				newCondition(NewIntrinsic(IntrinsicStructuralChild), OpNone),
				newTraceReqCondition(NewIntrinsic(IntrinsicNestedSetParent), OpEqual, NewStaticInt(1)),
				newTraceReqCondition(NewIntrinsic(IntrinsicNestedSetLeft), OpLess, NewStaticInt(3)),
			},
			allSpanRequired: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			expr, err := Parse(tt.query)
			require.NoError(t, err)

			req := &FetchSpansRequest{
				Conditions: []Condition{},
			}
			pipeline, ok := expr.SinglePipeline()
			require.True(t, ok)
			pipeline.extractConditions(req, ConditionSpanRequired)

			assert.Equal(t, tt.conditions, req.Conditions)
			assert.Nil(t, req.SecondPassConditions)
			assert.Equal(t, tt.allSpanRequired, req.AllSpanRequired(), "FetchSpansRequest.AllSpanRequired()")
		})
	}
}

func TestSelect_extractConditions(t *testing.T) {
	tests := []struct {
		query                string
		conditions           []Condition
		secondPassConditions []Condition
		allSpanRequired      bool
	}{
		{
			query: `{ .foo = "a" } | select(resource.service.name)`,
			conditions: []Condition{
				newSpanReqCondition(NewAttribute("foo"), OpEqual, NewStaticString("a")),
			},
			secondPassConditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeResource, false, "service.name"), OpNone),
			},
			allSpanRequired: true,
		},
		{
			query: `{ } | select(.name,name)`,
			conditions: []Condition{
				newSpanReqCondition(NewIntrinsic(IntrinsicSpanStartTime), OpNone),
			},
			secondPassConditions: []Condition{
				newCondition(NewAttribute("name"), OpNone),
				newCondition(NewIntrinsic(IntrinsicName), OpNone),
			},
			allSpanRequired: true,
		},
		{
			// Pipleline elements after a select are always directed to the second pass
			query: `{ } | select(span.foo) | { span.foo = "a" && span.bar = "b"}`,
			conditions: []Condition{
				newSpanReqCondition(NewIntrinsic(IntrinsicSpanStartTime), OpNone),
			},
			secondPassConditions: []Condition{
				// span.foo=a has no effect because it's already covered by the select statement
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "foo"), OpNone),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "bar"), OpEqual, NewStaticString("b")),
			},
			allSpanRequired: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			expr, err := Parse(tt.query)
			require.NoError(t, err)

			req := &FetchSpansRequest{
				Conditions: []Condition{},
			}
			pipeline, ok := expr.SinglePipeline()
			require.True(t, ok)
			pipeline.extractConditions(req, ConditionSpanRequired)

			assert.Equal(t, tt.conditions, req.Conditions)
			assert.Equal(t, tt.secondPassConditions, req.SecondPassConditions)
			assert.Equal(t, tt.allSpanRequired, req.AllSpanRequired(), "FetchSpansRequest.AllSpanRequired()")
		})
	}
}

func TestMetricsAggregate_extractConditions(t *testing.T) {
	tests := map[string]struct {
		first           []Condition
		second          []Condition
		allSpanRequired bool
	}{
		`{} | rate() by (name)`: {
			// Empty spanset implies start time
			[]Condition{newSpanReqCondition(IntrinsicSpanStartTimeAttribute, OpNone)},
			[]Condition{newCondition(IntrinsicNameAttribute, OpNone)},
			true,
		},
		`{name="foo"} | rate() by (name)`: {
			// by() clause doesn't overwrite existing span-required condition
			[]Condition{newSpanReqCondition(IntrinsicNameAttribute, OpEqual, NewStaticString("foo"))},
			nil,
			true,
		},
		`{name="foo" && (status=ok || status=error)} | rate() by (name)`: {
			// name is ConditionSpanRequired even though status is inside ||, so by(name) reuses it
			[]Condition{
				newSpanReqCondition(IntrinsicNameAttribute, OpEqual, NewStaticString("foo")),
				newCondition(NewIntrinsic(IntrinsicStatus), OpEqual, NewStaticStatus(StatusOk)),
				newCondition(NewIntrinsic(IntrinsicStatus), OpEqual, NewStaticStatus(StatusError)),
			},
			nil,
			false,
		},
		`{name="foo" || status=error} | rate() by (name)`: {
			// name is ConditionOptional inside ||, so by(name) must add it to SecondPassConditions
			[]Condition{
				newCondition(IntrinsicNameAttribute, OpEqual, NewStaticString("foo")),
				newCondition(NewIntrinsic(IntrinsicStatus), OpEqual, NewStaticStatus(StatusError)),
			},
			[]Condition{newCondition(IntrinsicNameAttribute, OpNone)},
			false,
		},
	}
	for q, tt := range tests {
		t.Run(q, func(t *testing.T) {
			expr, err := Parse(q)
			require.NoError(t, err)

			subReq := expr.extractConditions(FetchSpansRequest{})
			require.Len(t, subReq, 1, "must have only one sub-query")
			var req FetchSpansRequest
			for _, v := range subReq {
				req = v
			}

			require.Equal(t, tt.first, req.Conditions)
			require.Equal(t, tt.second, req.SecondPassConditions)
			require.Equal(t, tt.allSpanRequired, req.AllSpanRequired(), "FetchSpansRequest.AllSpanRequired()")
		})
	}
}

func TestBinaryOperation_extractConditions(t *testing.T) {
	tests := []struct {
		name string
		op   *BinaryOperation
		want []Condition
	}{
		{
			name: "string array equal",
			op:   &BinaryOperation{Op: OpEqual, LHS: NewAttribute("attr"), RHS: NewStaticStringArray([]string{"a", "b"})},
			want: []Condition{
				newSpanReqCondition(NewAttribute("attr"), OpEqual, NewStaticStringArray([]string{"a", "b"})),
			},
		},
		{
			name: "string IN array",
			op:   &BinaryOperation{Op: OpIn, LHS: NewAttribute("attr"), RHS: NewStaticStringArray([]string{"a", "b"})},
			want: []Condition{
				newSpanReqCondition(NewAttribute("attr"), OpIn, NewStaticStringArray([]string{"a", "b"})),
			},
		},
		{
			name: "int array equal",
			op:   &BinaryOperation{Op: OpEqual, LHS: NewAttribute("attr"), RHS: NewStaticIntArray([]int{1, 2, 3})},
			want: []Condition{
				newSpanReqCondition(NewAttribute("attr"), OpEqual, NewStaticIntArray([]int{1, 2, 3})),
			},
		},
		{
			name: "int IN array",
			op:   &BinaryOperation{Op: OpIn, LHS: NewAttribute("attr"), RHS: NewStaticIntArray([]int{1, 2, 3})},
			want: []Condition{
				newSpanReqCondition(NewAttribute("attr"), OpIn, NewStaticIntArray([]int{1, 2, 3})),
			},
		},
		{
			name: "string array not regex",
			op:   &BinaryOperation{Op: OpNotRegex, LHS: NewAttribute("attr"), RHS: NewStaticStringArray([]string{"a.*", "b.*"})},
			want: []Condition{
				newSpanReqCondition(NewAttribute("attr"), OpNotRegex, NewStaticStringArray([]string{"a.*", "b.*"})),
			},
		},
		{
			name: "string array MATCH ANY regex",
			op:   &BinaryOperation{Op: OpRegexMatchAny, LHS: NewAttribute("attr"), RHS: NewStaticStringArray([]string{"a.*", "b.*"})},
			want: []Condition{
				newSpanReqCondition(NewAttribute("attr"), OpRegexMatchAny, NewStaticStringArray([]string{"a.*", "b.*"})),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &FetchSpansRequest{}
			tt.op.extractConditions(req, ConditionSpanRequired)
			require.Equal(t, tt.want, req.Conditions)
			require.True(t, req.AllSpanRequired(), "AllSpanRequired() should be true")
		})

		t.Run(tt.name+" inverted", func(t *testing.T) {
			req := &FetchSpansRequest{}
			tt.op.RHS, tt.op.LHS = tt.op.LHS, tt.op.RHS
			tt.op.extractConditions(req, ConditionSpanRequired)
			require.Equal(t, tt.want, req.Conditions)
			require.True(t, req.AllSpanRequired(), "AllSpanRequired() should be true")
		})
	}
}

func TestUnaryOperation_extractConditions(t *testing.T) {
	tests := []struct {
		query           string
		conditions      []Condition
		allSpanRequired bool
	}{
		{
			query: `{ span.foo != nil }`,
			conditions: []Condition{
				newSpanReqCondition(NewScopedAttribute(AttributeScopeSpan, false, "foo"), OpExists),
			},
			allSpanRequired: true,
		},
		{
			query: `{ span.foo = nil }`,
			conditions: []Condition{
				newSpanReqCondition(NewScopedAttribute(AttributeScopeSpan, false, "foo"), OpNotExists),
			},
			allSpanRequired: true,
		},
		{
			query: `{ span.foo }`,
			conditions: []Condition{
				newSpanReqCondition(NewScopedAttribute(AttributeScopeSpan, false, "foo"), OpNone),
			},
			allSpanRequired: true,
		},
		{
			query: `{ !span.foo }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "foo"), OpNone),
			},
			allSpanRequired: false,
		},
		{
			query: `{ !(span.a = "a" || span.a = "c") }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "a"), OpEqual, NewStaticString("a")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "a"), OpEqual, NewStaticString("c")),
			},
			allSpanRequired: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			expr, err := Parse(tt.query)
			require.NoError(t, err)

			subReq := expr.extractConditions(FetchSpansRequest{
				Conditions: []Condition{},
			})
			require.Len(t, subReq, 1, "must have only one sub-query")
			var req FetchSpansRequest
			for _, v := range subReq {
				req = v
			}

			assert.Equal(t, tt.conditions, req.Conditions)
			assert.Nil(t, req.SecondPassConditions)
			assert.Equal(t, tt.allSpanRequired, req.AllSpanRequired(), "FetchSpansRequest.AllSpanRequired()")
		})
	}
}

func TestExtractConditionRequirements(t *testing.T) {
	tests := []struct {
		name            string
		query           string
		conditions      []Condition
		allSpanRequired bool
	}{
		{
			name:  "single condition is span-required",
			query: `{ resource.a = "x" }`,
			conditions: []Condition{
				newSpanReqCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("x")),
			},
			allSpanRequired: true,
		},
		{
			name:  "conjunction marks all terms span-required",
			query: `{ resource.a = "x" && span.b = 1 }`,
			conditions: []Condition{
				newSpanReqCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("x")),
				newSpanReqCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticInt(1)),
			},
			allSpanRequired: true,
		},
		{
			name:  "conjunction with inner OR keeps required branch span-required",
			query: `{ resource.a = "1" && (span.b = 2 || span.c = 3) }`,
			conditions: []Condition{
				newSpanReqCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("1")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticInt(2)),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "c"), OpEqual, NewStaticInt(3)),
			},
			allSpanRequired: false,
		},
		{
			name:  "conjunction with unary NOT marks negated term optional",
			query: `{ resource.a = "x" && !(span.b = "y") }`,
			conditions: []Condition{
				newSpanReqCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("x")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticString("y")),
			},
			allSpanRequired: false,
		},
		{
			name:  "structural descendant marks both sides trace-required",
			query: `{ resource.a = "x" } >> { span.b = 500 }`,
			conditions: []Condition{
				newCondition(NewIntrinsic(IntrinsicStructuralDescendant), OpNone),
				newTraceReqCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("x")),
				newTraceReqCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticInt(500)),
			},
			allSpanRequired: false,
		},
		{
			name:  "structural with inner OR keeps outer terms trace-required and OR terms optional",
			query: `{ resource.a = "1" && (span.b = 2 || span.c = 3) } >> { span.d = 4 }`,
			conditions: []Condition{
				newCondition(NewIntrinsic(IntrinsicStructuralDescendant), OpNone),
				newTraceReqCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("1")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticInt(2)),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "c"), OpEqual, NewStaticInt(3)),
				newTraceReqCondition(NewScopedAttribute(AttributeScopeSpan, false, "d"), OpEqual, NewStaticInt(4)),
			},
			allSpanRequired: false,
		},
		{
			name:  "negated structural marks LHS optional and RHS trace-required",
			query: `{ resource.a = "1" } !>> { span.b = "2" }`,
			conditions: []Condition{
				newCondition(NewIntrinsic(IntrinsicStructuralDescendant), OpNone),
				newCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("1")),
				newTraceReqCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticString("2")),
			},
			allSpanRequired: false,
		},
		{
			name:  "spanset union marks both sides optional",
			query: `{ resource.a = "1" } || { span.b = "2" }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("1")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticString("2")),
			},
			allSpanRequired: false,
		},
		{
			name:  "spanset conjunction marks both sides trace-required",
			query: `{ resource.a = "1" } && { span.b = "2" }`,
			conditions: []Condition{
				newTraceReqCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("1")),
				newTraceReqCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticString("2")),
			},
			allSpanRequired: false,
		},
		{
			name:  "structural child and union-descendant mark all sides trace-required",
			query: `{ resource.a = "1" } > { span.b = "2" } &>> { span.c = "3" }`,
			conditions: []Condition{
				newCondition(NewIntrinsic(IntrinsicStructuralDescendant), OpNone),
				newCondition(NewIntrinsic(IntrinsicStructuralChild), OpNone),
				newTraceReqCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("1")),
				newTraceReqCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticString("2")),
				newTraceReqCondition(NewScopedAttribute(AttributeScopeSpan, false, "c"), OpEqual, NewStaticString("3")),
			},
			allSpanRequired: false,
		},
		{
			name:  "structural inside spanset union downgrades inner structural ops to optional",
			query: `({ resource.a = "1" } >> { span.b = "2" }) || { span.c = "3" }`,
			conditions: []Condition{
				newCondition(NewIntrinsic(IntrinsicStructuralDescendant), OpNone),
				newCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("1")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticString("2")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "c"), OpEqual, NewStaticString("3")),
			},
			allSpanRequired: false,
		},
		{
			name:  "static on LHS of ordering op is optional",
			query: `{ 10 < span.x }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "x"), OpLess, NewStaticInt(10)),
			},
			allSpanRequired: false,
		},
		{
			name:  "spanset filter after structural op is trace-required, not span-required",
			query: `{ resource.a = "1" } >> { span.b = "2" } | { span.c = "3" }`,
			conditions: []Condition{
				newCondition(NewIntrinsic(IntrinsicStructuralDescendant), OpNone),
				newTraceReqCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("1")),
				newTraceReqCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticString("2")),
				newTraceReqCondition(NewScopedAttribute(AttributeScopeSpan, false, "c"), OpEqual, NewStaticString("3")),
			},
			allSpanRequired: false,
		},
		{
			name:  "spanset filter after scalar filter is trace-required, not span-required",
			query: `count() = 1 | { span.a = "1" }`,
			conditions: []Condition{
				newTraceReqCondition(NewScopedAttribute(AttributeScopeSpan, false, "a"), OpEqual, NewStaticString("1")),
			},
			allSpanRequired: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expr, err := Parse(tt.query)
			require.NoError(t, err)

			subReq := expr.extractConditions(FetchSpansRequest{})
			require.Len(t, subReq, 1)
			var req FetchSpansRequest
			for _, v := range subReq {
				req = v
			}

			assert.Equal(t, tt.conditions, req.Conditions)
			assert.Equal(t, tt.allSpanRequired, req.AllSpanRequired())
		})
	}
}

// evalCondition evaluates a single extracted Condition against a span using the
// TraceQL expression evaluator so soundness tests can verify ConditionRequirement
// invariants directly against Pipeline.evaluate ground truth.
func evalCondition(t *testing.T, c Condition, s Span) bool {
	t.Helper()
	var expr FieldExpression
	switch c.Op {
	case OpNone:
		return true
	case OpExists, OpNotExists:
		expr = UnaryOperation{Op: c.Op, Expression: c.Attribute}
	default:
		require.Len(t, c.Operands, 1, "expected 1 operand for op %v", c.Op)
		expr = &BinaryOperation{Op: c.Op, LHS: c.Attribute, RHS: c.Operands[0]}
	}
	res, err := expr.execute(s)
	require.NoError(t, err)
	b, ok := res.Bool()
	return ok && b
}

// TestConditionRequirementSoundness checks that every ConditionSpanRequired and
// ConditionTraceRequired claim emitted by extractConditions holds on real traces
// matched by Pipeline.evaluate (ground truth without storage pushdown).
func TestConditionRequirementSoundness(t *testing.T) {
	resSvc := NewScopedAttribute(AttributeScopeResource, false, "service.name")
	spanCode := NewScopedAttribute(AttributeScopeSpan, false, "http.status_code")
	spanErr := NewScopedAttribute(AttributeScopeSpan, false, "error")
	spanTag := NewScopedAttribute(AttributeScopeSpan, false, "tag")

	// Construct diverse multi-span traces with parent/child/sibling structure so
	// every query shape below matches at least one trace.
	traces := []*Spanset{
		{
			TraceID: []byte{1},
			Spans: []Span{
				&mockSpan{
					id: []byte{1, 1}, parentID: -1, left: 0, right: 5,
					attributes: map[Attribute]Static{
						resSvc:   NewStaticString("frontend"),
						spanCode: NewStaticInt(200),
						spanErr:  NewStaticBool(false),
						spanTag:  NewStaticString("a"),
					},
				},
				&mockSpan{
					id: []byte{1, 2}, parentID: 0, left: 1, right: 2,
					attributes: map[Attribute]Static{
						resSvc:   NewStaticString("backend"),
						spanCode: NewStaticInt(500),
						spanErr:  NewStaticBool(true),
						spanTag:  NewStaticString("nil"),
					},
				},
				&mockSpan{
					id: []byte{1, 3}, parentID: 0, left: 3, right: 4,
					attributes: map[Attribute]Static{
						resSvc:   NewStaticString("db"),
						spanCode: NewStaticInt(200),
						spanErr:  NewStaticBool(false),
					},
				},
			},
		},
		{
			TraceID: []byte{2},
			Spans: []Span{
				&mockSpan{
					id: []byte{2, 1}, parentID: -1, left: 0, right: 3,
					attributes: map[Attribute]Static{
						resSvc:   NewStaticString("api"),
						spanCode: NewStaticInt(404),
						spanErr:  NewStaticBool(false),
					},
				},
				&mockSpan{
					id: []byte{2, 2}, parentID: 0, left: 1, right: 2,
					attributes: map[Attribute]Static{
						resSvc:  NewStaticString("worker"),
						spanErr: NewStaticBool(false),
						spanTag: NewStaticString("b"),
					},
				},
			},
		},
		{
			TraceID: []byte{3},
			Spans: []Span{
				&mockSpan{
					id: []byte{3, 1}, parentID: -1, left: 0, right: 1,
					attributes: map[Attribute]Static{
						resSvc:   NewStaticString("solo"),
						spanCode: NewStaticInt(200),
						spanErr:  NewStaticBool(false),
						spanTag:  NewStaticString("a"),
					},
				},
			},
		},
	}

	queries := []string{
		`{ resource.service.name = "frontend" }`,
		`{ resource.service.name = "frontend" && span.http.status_code = 200 }`,
		`{ resource.service.name = "frontend" && (span.http.status_code = 200 || span.http.status_code = 500) }`,
		`{ resource.service.name = "frontend" || span.http.status_code = 500 }`,
		`{ resource.service.name = "frontend" && !(span.http.status_code = 500) }`,
		`{ !(span.http.status_code = 500) }`,
		`{ span.error = false }`,
		`{ !span.error }`,
		`{ span.error = (span.http.status_code = 500) }`,
		`{ (span.http.status_code = 500) = span.error }`,
		`{ true || span.error }`,
		`{ 100 < span.http.status_code }`,
		`{ span.tag = nil && resource.service.name = "backend" }`,
		`{ span.tag != nil && (resource.service.name = "frontend" || resource.service.name = "solo") }`,
		`{ resource.service.name = "frontend" } >> { span.http.status_code = 500 }`,
		`{ resource.service.name = "frontend" } > { span.http.status_code = 500 }`,
		`{ resource.service.name = "backend" } ~ { resource.service.name = "db" }`,
		`{ resource.service.name = "nonexistent" } !>> { span.http.status_code = 200 }`,
		`{ resource.service.name = "frontend" } && { span.http.status_code = 500 }`,
		`{ resource.service.name = "nonexistent" } || { resource.service.name = "solo" }`,
		`({ resource.service.name = "nonexistent" } >> { span.http.status_code = 999 }) || { resource.service.name = "solo" }`,
		`{ resource.service.name = "frontend" } >> { span.http.status_code = 500 } | { span.error = true }`,
		`{ resource.service.name = "solo" } | count() = 1`,
		`count() = 1 | { resource.service.name = "solo" }`,
		`{ span.http.status_code = 200 } | avg(span.http.status_code) >= 200`,
		`{ span.http.status_code = 200 } | by(resource.service.name) | count() >= 1`,
	}

	for _, q := range queries {
		t.Run(q, func(t *testing.T) {
			_, pipeline, _, req, err := Compile(q)
			require.NoError(t, err)

			matchedTraces := 0
			for _, tr := range traces {
				out, err := pipeline.evaluate([]*Spanset{tr})
				require.NoError(t, err)
				if len(out) == 0 {
					continue
				}
				matchedTraces++

				// Check ConditionSpanRequired: every span in every output spanset must
				// satisfy every SpanRequired condition (and every TraceRequired condition
				// must hold on at least one span in the trace).
				for _, c := range req.Conditions {
					if c.Op == OpNone {
						continue
					}
					if c.Required == ConditionSpanRequired {
						for _, ss := range out {
							for _, sp := range ss.Spans {
								assert.Truef(t, evalCondition(t, c, sp),
									"query %q: SpanRequired condition %v failed on matched span %x", q, c, sp.ID())
							}
						}
					}
					if c.Required >= ConditionTraceRequired {
						anyMatch := false
						for _, sp := range tr.Spans {
							if evalCondition(t, c, sp) {
								anyMatch = true
								break
							}
						}
						assert.Truef(t, anyMatch,
							"query %q: TraceRequired condition %v matched no span in trace %x", q, c, tr.TraceID)
					}
				}
			}
			require.Greater(t, matchedTraces, 0, "query %q should match at least one test trace so invariants are exercised", q)
		})
	}
}
