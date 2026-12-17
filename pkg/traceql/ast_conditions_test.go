package traceql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpansetFilter_extractConditions(t *testing.T) {
	tests := []struct {
		query         string
		conditions    []Condition
		allConditions bool
	}{
		{
			query: `{ .foo = "bar" && "bzz" = .fzz }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
				newCondition(NewAttribute("fzz"), OpEqual, NewStaticString("bzz")),
			},
			allConditions: true,
		},
		{
			query: `{ .foo = "bar" || "bzz" = .fzz }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
				newCondition(NewAttribute("fzz"), OpEqual, NewStaticString("bzz")),
			},
			allConditions: false,
		},
		{
			query:         `{ "foo" = "bar" }`,
			conditions:    []Condition{},
			allConditions: true,
		},
		{
			query: `{ .foo = .bar }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpNone),
				newCondition(NewAttribute("bar"), OpNone),
			},
			allConditions: true,
		},
		{
			query: `{ (.foo = "bar") = true }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
			},
			allConditions: true,
		},
		{
			query: `{ true = (.foo = "bar") }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
			},
			allConditions: true,
		},
		{
			query: `{ (.foo = "bar") = .bar }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
				newCondition(NewAttribute("bar"), OpNone),
			},
			allConditions: true,
		},
		{
			query: `{ .bar = (.foo = "bar") }`,
			conditions: []Condition{
				newCondition(NewAttribute("bar"), OpNone),
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
			},
			allConditions: true,
		},
		// TODO we need a smarter engine to handle this - we can either negate OpEqual or just fetch .fzz
		// {
		// 	query: `{ (.foo = "bar") = !(.fzz = "bzz") }`,
		// 	conditions: []Condition{
		// 		newCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
		// 		newCondition(NewAttribute("fzz"), OpNotEqual, NewStaticString("bzz")),
		// 	},
		// 	allConditions: true,
		// },
		{
			query: `{ (.foo = "bar") = !.bar }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
				newCondition(NewAttribute("bar"), OpNone),
			},
			allConditions: true,
		},
		{
			query: `{ .foo = .bar + 1 }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpNone),
				newCondition(NewAttribute("bar"), OpNone),
			},
			allConditions: true,
		},
		{
			query: `{ (.foo = 2) && (.bar / 1 > 3) }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticInt(2)),
				newCondition(NewAttribute("bar"), OpNone),
			},
			allConditions: true,
		},
		{
			query: `{ .foo && true }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticBool(true)),
			},
			allConditions: true,
		},
		{
			query: `{ true || .foo }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticBool(true)),
			},
			allConditions: true,
		},
		{
			query: `{ span.foo = nil }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "foo"), OpNotExists),
			},
			allConditions: true,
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
				Conditions:    []Condition{},
				AllConditions: true,
			}
			spansetFilter.extractConditions(req)

			assert.Equal(t, tt.conditions, req.Conditions)
			assert.Nil(t, req.SecondPassConditions)
			assert.Equal(t, tt.allConditions, req.AllConditions, "FetchSpansRequest.AllConditions")
		})
	}
}

func TestScalarFilter_extractConditions(t *testing.T) {
	tests := []struct {
		query         string
		conditions    []Condition
		allConditions bool
	}{
		{
			query: `{ .foo = "a" } | count() > 10`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("a")),
			},
			allConditions: false,
		},
		{
			query: `{ .foo = "a" } | avg(duration) > 10ms`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("a")),
				newCondition(NewIntrinsic(IntrinsicDuration), OpNone),
			},
			allConditions: false,
		},
		{
			query: `({ span.http.status_code = 200 } | count()) > ({ span.http.status_code = 500 } | count())`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "http.status_code"), OpEqual, NewStaticInt(200)),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "http.status_code"), OpEqual, NewStaticInt(500)),
			},
			allConditions: false,
		},
		{
			query: `{ .foo = "a" } | count() > 2`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("a")),
			},
			allConditions: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			expr, err := Parse(tt.query)
			require.NoError(t, err)

			req := &FetchSpansRequest{
				Conditions:    []Condition{},
				AllConditions: true,
			}
			pipeline, ok := expr.SinglePipeline()
			require.True(t, ok)
			pipeline.extractConditions(req)

			assert.Equal(t, tt.conditions, req.Conditions)
			assert.Nil(t, req.SecondPassConditions)
			assert.Equal(t, tt.allConditions, req.AllConditions, "FetchSpansRequest.AllConditions")
		})
	}
}

func TestStructuralNestedSet_extractConditions(t *testing.T) {
	tests := []struct {
		query         string
		conditions    []Condition
		allConditions bool
	}{
		{
			query: `{} >> {}`,
			conditions: []Condition{
				newCondition(NewIntrinsic(IntrinsicStructuralDescendant), OpNone),
			},
			allConditions: false,
		},
		{
			query: `{ nestedSetRight = 2 }`,
			conditions: []Condition{
				newCondition(NewIntrinsic(IntrinsicNestedSetRight), OpEqual, NewStaticInt(2)),
			},
			allConditions: true,
		},

		{
			query: `{ nestedSetParent = 1 } > { nestedSetLeft < 3 }`,
			conditions: []Condition{
				newCondition(NewIntrinsic(IntrinsicStructuralChild), OpNone),
				newCondition(NewIntrinsic(IntrinsicNestedSetParent), OpEqual, NewStaticInt(1)),
				newCondition(NewIntrinsic(IntrinsicNestedSetLeft), OpLess, NewStaticInt(3)),
			},
			allConditions: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			expr, err := Parse(tt.query)
			require.NoError(t, err)

			req := &FetchSpansRequest{
				Conditions:    []Condition{},
				AllConditions: true,
			}
			pipeline, ok := expr.SinglePipeline()
			require.True(t, ok)
			pipeline.extractConditions(req)

			assert.Equal(t, tt.conditions, req.Conditions)
			assert.Nil(t, req.SecondPassConditions)
			assert.Equal(t, tt.allConditions, req.AllConditions, "FetchSpansRequest.AllConditions")
		})
	}
}

func TestSelect_extractConditions(t *testing.T) {
	tests := []struct {
		query                string
		conditions           []Condition
		secondPassConditions []Condition
		allConditions        bool
	}{
		{
			query: `{ .foo = "a" } | select(resource.service.name)`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("a")),
			},
			secondPassConditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeResource, false, "service.name"), OpNone),
			},
			allConditions: true,
		},
		{
			query: `{ } | select(.name,name)`,
			conditions: []Condition{
				newCondition(NewIntrinsic(IntrinsicSpanStartTime), OpNone),
			},
			secondPassConditions: []Condition{
				newCondition(NewAttribute("name"), OpNone),
				newCondition(NewIntrinsic(IntrinsicName), OpNone),
			},
			allConditions: true,
		},
		{
			// Pipleline elements after a select are always directed to the second pass
			query: `{ } | select(span.foo) | { span.foo = "a" && span.bar = "b"}`,
			conditions: []Condition{
				newCondition(NewIntrinsic(IntrinsicSpanStartTime), OpNone),
			},
			secondPassConditions: []Condition{
				// span.foo=a has no effect because it's already covered by the select statement
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "foo"), OpNone),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "bar"), OpEqual, NewStaticString("b")),
			},
			allConditions: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			expr, err := Parse(tt.query)
			require.NoError(t, err)

			req := &FetchSpansRequest{
				Conditions:    []Condition{},
				AllConditions: true,
			}
			pipeline, ok := expr.SinglePipeline()
			require.True(t, ok)
			pipeline.extractConditions(req)

			assert.Equal(t, tt.conditions, req.Conditions)
			assert.Equal(t, tt.secondPassConditions, req.SecondPassConditions)
			assert.Equal(t, tt.allConditions, req.AllConditions, "FetchSpansRequest.AllConditions")
		})
	}
}

func TestMetricsAggregate_extractConditions(t *testing.T) {
	tests := map[string]struct {
		first  []Condition
		second []Condition
		all    bool
	}{
		`{} | rate() by (name)`: {
			// Empty spanset implies start time
			[]Condition{newCondition(IntrinsicSpanStartTimeAttribute, OpNone)},
			[]Condition{newCondition(IntrinsicNameAttribute, OpNone)},
			true,
		},
		`{name="foo"} | rate() by (name)`: {
			// by() clause doesn't overwrite existing condition
			[]Condition{newCondition(IntrinsicNameAttribute, OpEqual, NewStaticString("foo"))},
			nil,
			true,
		},
	}
	for q, tt := range tests {
		t.Run(q, func(t *testing.T) {
			expr, err := Parse(q)
			require.NoError(t, err)

			req := FetchSpansRequest{
				AllConditions: true,
			}
			subReq := expr.extractConditions(req)
			require.Len(t, subReq, 1, "must have only one sub-query")
			for _, v := range subReq {
				req = v
			}

			require.Equal(t, tt.first, req.Conditions)
			require.Equal(t, tt.second, req.SecondPassConditions)
			require.Equal(t, tt.all, req.AllConditions, "FetchSpansRequest.AllConditions")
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
				newCondition(NewAttribute("attr"), OpEqual, NewStaticStringArray([]string{"a", "b"})),
			},
		},
		{
			name: "string IN array",
			op:   &BinaryOperation{Op: OpIn, LHS: NewAttribute("attr"), RHS: NewStaticStringArray([]string{"a", "b"})},
			want: []Condition{
				newCondition(NewAttribute("attr"), OpIn, NewStaticStringArray([]string{"a", "b"})),
			},
		},
		{
			name: "int array equal",
			op:   &BinaryOperation{Op: OpEqual, LHS: NewAttribute("attr"), RHS: NewStaticIntArray([]int{1, 2, 3})},
			want: []Condition{
				newCondition(NewAttribute("attr"), OpEqual, NewStaticIntArray([]int{1, 2, 3})),
			},
		},
		{
			name: "int IN array",
			op:   &BinaryOperation{Op: OpIn, LHS: NewAttribute("attr"), RHS: NewStaticIntArray([]int{1, 2, 3})},
			want: []Condition{
				newCondition(NewAttribute("attr"), OpIn, NewStaticIntArray([]int{1, 2, 3})),
			},
		},
		{
			name: "string array not regex",
			op:   &BinaryOperation{Op: OpNotRegex, LHS: NewAttribute("attr"), RHS: NewStaticStringArray([]string{"a.*", "b.*"})},
			want: []Condition{
				newCondition(NewAttribute("attr"), OpNotRegex, NewStaticStringArray([]string{"a.*", "b.*"})),
			},
		},
		{
			name: "string array MATCH ANY regex",
			op:   &BinaryOperation{Op: OpRegexMatchAny, LHS: NewAttribute("attr"), RHS: NewStaticStringArray([]string{"a.*", "b.*"})},
			want: []Condition{
				newCondition(NewAttribute("attr"), OpRegexMatchAny, NewStaticStringArray([]string{"a.*", "b.*"})),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &FetchSpansRequest{
				AllConditions: true,
			}
			tt.op.extractConditions(req)
			require.Equal(t, tt.want, req.Conditions)
			require.Equal(t, true, req.AllConditions, "allConditions should be true")
		})

		t.Run(tt.name+" inverted", func(t *testing.T) {
			req := &FetchSpansRequest{
				AllConditions: true,
			}
			tt.op.RHS, tt.op.LHS = tt.op.LHS, tt.op.RHS
			tt.op.extractConditions(req)
			require.Equal(t, tt.want, req.Conditions)
			require.Equal(t, true, req.AllConditions, "allConditions should be true")
		})
	}
}

func TestUnaryOperation_extractConditions(t *testing.T) {
	tests := []struct {
		query         string
		conditions    []Condition
		allConditions bool
	}{
		{
			query: `{ span.foo != nil }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "foo"), OpExists),
			},
			allConditions: true,
		},
		{
			query: `{ span.foo = nil }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "foo"), OpNotExists),
			},
			allConditions: true,
		},
		{
			query: `{ span.foo }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "foo"), OpNone),
			},
			allConditions: true,
		},
		{
			query: `{ !span.foo }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "foo"), OpNone),
			},
			allConditions: true,
		},
		{
			query: `{ !(span.a = "a" || span.a = "c") }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "a"), OpEqual, NewStaticString("a")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "a"), OpEqual, NewStaticString("c")),
			},
			allConditions: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			expr, err := Parse(tt.query)
			require.NoError(t, err)

			req := FetchSpansRequest{
				Conditions:    []Condition{},
				AllConditions: true,
			}
			subReq := expr.extractConditions(req)
			require.Len(t, subReq, 1, "must have only one sub-query")
			for _, v := range subReq {
				req = v
			}

			assert.Equal(t, tt.conditions, req.Conditions)
			assert.Nil(t, req.SecondPassConditions)
			assert.Equal(t, tt.allConditions, req.AllConditions, "FetchSpansRequest.AllConditions")
		})
	}
}

func TestExtractRequiredConditions(t *testing.T) {
	tests := []struct {
		name               string
		query              string
		allConditions      bool
		requiredConditions []Condition
	}{
		{
			name:               "single condition with allConditions true leaves RequiredConditions nil",
			query:              `{ resource.a = "x" }`,
			allConditions:      true,
			requiredConditions: nil,
		},
		{
			name:          "multi-condition allConditions true populates RequiredConditions",
			query:         `{ resource.a = "x" && span.b = 1 }`,
			allConditions: true,
			requiredConditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("x")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticInt(1)),
			},
		},
		{
			name:          "multi-condition allConditions true with unary NOT excludes negated term",
			query:         `{ resource.a = "x" && !(span.b = "y") }`,
			allConditions: true,
			requiredConditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("x")),
			},
		},
		{
			name:          "structural descendant requires both sides",
			query:         `{ resource.k8s.pod.labels.solution = "1w3bc6rcn1m" } >> { span.http.status_code = 500 }`,
			allConditions: false,
			requiredConditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeResource, false, "k8s.pod.labels.solution"), OpEqual, NewStaticString("1w3bc6rcn1m")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "http.status_code"), OpEqual, NewStaticInt(500)),
			},
		},
		{
			name:          "structural descendant with empty rhs requires lhs",
			query:         `{ resource.solution = "abc" } >> {}`,
			allConditions: false,
			requiredConditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeResource, false, "solution"), OpEqual, NewStaticString("abc")),
			},
		},
		{
			name:          "structural child, parent, ancestor, sibling, and, union-descendant require both sides",
			query:         `{ resource.a = "1" } > { span.b = "2" } &>> { span.c = "3" }`,
			allConditions: false,
			requiredConditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("1")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticString("2")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "c"), OpEqual, NewStaticString("3")),
			},
		},
		{
			name:          "negated structural only requires rhs",
			query:         `{ resource.a = "1" } !>> { span.b = "2" }`,
			allConditions: false,
			requiredConditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticString("2")),
			},
		},
		{
			name:               "spanset union requires neither side",
			query:              `{ resource.a = "1" } || { span.b = "2" }`,
			allConditions:      false,
			requiredConditions: nil,
		},
		{
			name:          "conjunction with inner OR keeps required branch",
			query:         `{ resource.a = "1" && (span.b = 2 || span.c = 3) }`,
			allConditions: false,
			requiredConditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("1")),
			},
		},
		{
			name:          "structural with inner OR keeps required conditions from each side",
			query:         `{ resource.a = "1" && (span.b = 2 || span.c = 3) } >> { span.d = 4 }`,
			allConditions: false,
			requiredConditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("1")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "d"), OpEqual, NewStaticInt(4)),
			},
		},
		{
			name:          "negative and nil operators are excluded from required conditions",
			query:         `{ resource.a != "1" && resource.b = nil && resource.c != nil && resource.d !~ "foo.*" } >> { span.e = "ok" }`,
			allConditions: false,
			requiredConditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeResource, false, "c"), OpExists),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "e"), OpEqual, NewStaticString("ok")),
			},
		},
		{
			name:          "unary NOT excludes inner conditions",
			query:         `{ !(resource.a = "1") } >> { span.b = "2" }`,
			allConditions: false,
			requiredConditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticString("2")),
			},
		},
		{
			name:          "select stops required extraction for post-select elements",
			query:         `{ resource.a = "1" } >> { span.b = "2" } | select(span.c)`,
			allConditions: false,
			requiredConditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeResource, false, "a"), OpEqual, NewStaticString("1")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpEqual, NewStaticString("2")),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expr, err := Parse(tt.query)
			require.NoError(t, err)

			subReq := expr.extractConditions(FetchSpansRequest{AllConditions: true})
			require.Len(t, subReq, 1)
			var req FetchSpansRequest
			for _, v := range subReq {
				req = v
			}

			assert.Equal(t, tt.allConditions, req.AllConditions)
			assert.Equal(t, tt.requiredConditions, req.RequiredConditions)
		})
	}
}
