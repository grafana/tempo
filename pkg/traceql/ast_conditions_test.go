package traceql

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fetchAll sets the FetchAllElements hint on c.
func fetchAll(c Condition) Condition {
	c.FetchAllElements = true
	return c
}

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
		{
			query: `{ (.foo = "bar") = !(.fzz = "bzz") }`,
			conditions: []Condition{
				newCondition(NewAttribute("foo"), OpEqual, NewStaticString("bar")),
				fetchAll(newCondition(NewAttribute("fzz"), OpNotEqual, NewStaticString("bzz"))),
			},
			allConditions: true,
		},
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

func TestRootExpr_extractConditionsFetchAllElements(t *testing.T) {
	// The attributes of the conditions with the FetchAllElements hint, in both passes.
	tests := map[string][]string{
		`{ span.foo = "a" } | rate() by (span.foo)`:                          {"span.foo"},
		`{ span.foo = "a" } | rate() by (span.bar)`:                          nil,
		`{ .foo = "a" } | rate() by (span.foo)`:                              {".foo"},
		`{ span.foo = "a" } | rate() by (.foo)`:                              {"span.foo"},
		`{ span.foo = "a" } | rate() by (resource.foo)`:                      {"span.foo"},
		`{ event.foo = "a" } | rate() by (event.foo)`:                        {"event.foo"},
		`{ name = "a" } | rate() by (name)`:                                  nil,
		`{ span.foo > 1 } | quantile_over_time(span.foo, .9)`:                {"span.foo"},
		`{ event.foo > 1 } | sum_over_time(.foo)`:                            {"event.foo"},
		`{ span.foo > 1 } | avg_over_time(span.foo) by (span.bar)`:           {"span.foo"},
		`{ span.foo = "a" } | avg_over_time(duration) by (span.foo)`:         {"span.foo"},
		`{ span.foo = "a" } | avg_over_time(duration) by (span.bar)`:         nil,
		`{ span.foo = "a" && name = "b" } | compare({ span.bar = "c" })`:     {"span.foo"},
		`{ span.foo = "a" || name = "b" } | rate() by (span.foo)`:            {"span.foo"},
		`{ span.a = 1 } >> { span.foo = "a" } | rate() by (span.foo)`:        {"span.foo"},
		`{ } | select(span.bar) | { span.foo = "a" } | rate() by (span.foo)`: {"span.foo"},
		`{ span.foo = "a" || span.foo != "a" } | rate() by (span.foo)`:       {"span.foo"}, // coalesced
		`{ span.foo != "a" } | rate()`:                                       {"span.foo"},
		`{ span.foo !~ "a" } | rate()`:                                       {"span.foo"},
		`{ !(span.foo = "a" || span.foo = "b") } | rate()`:                   {"span.foo"},
		`{ !(span.foo =~ "a" || span.foo =~ "b") } | rate()`:                 {"span.foo"},
		`{ name != "a" } | rate()`:                                           nil,
		`{ event.foo = "a" } | rate()`:                                       {"event.foo"},
		`{ link.foo = "a" } | rate()`:                                        {"link.foo"},
		`{ event:name = "a" } | rate()`:                                      nil,
	}
	for q, want := range tests {
		t.Run(q, func(t *testing.T) {
			expr, err := Parse(q)
			require.NoError(t, err)

			subReq := expr.extractConditions(FetchSpansRequest{AllConditions: true})
			require.Len(t, subReq, 1, "must have only one sub-query")

			var got []string
			for _, req := range subReq {
				for _, c := range slices.Concat(req.Conditions, req.SecondPassConditions) {
					if c.FetchAllElements {
						got = append(got, c.Attribute.String())
					}
				}
			}
			require.Equal(t, want, got)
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
				fetchAll(newCondition(NewAttribute("attr"), OpNotRegex, NewStaticStringArray([]string{"a.*", "b.*"}))),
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
			// The negation is pushed down to the comparison, which flips the operator.
			query: `{ !(name = "hello") }`,
			conditions: []Condition{
				newCondition(IntrinsicNameAttribute, OpNotEqual, NewStaticString("hello")),
			},
			allConditions: true,
		},
		{
			query: `{ !(name =~ "h.*") }`,
			conditions: []Condition{
				newCondition(IntrinsicNameAttribute, OpNotRegex, NewStaticString("h.*")),
			},
			allConditions: true,
		},
		{
			// De Morgan: !(a || b) = !a && !b
			query: `{ !(name = "hello" || duration > 1s) }`,
			conditions: []Condition{
				newCondition(IntrinsicNameAttribute, OpNotEqual, NewStaticString("hello")),
				newCondition(IntrinsicDurationAttribute, OpLessEqual, NewStaticDuration(time.Second)),
			},
			allConditions: true,
		},
		{
			// De Morgan: !(a && b) = !a || !b
			query: `{ !(name = "hello" && duration > 1s) }`,
			conditions: []Condition{
				newCondition(IntrinsicNameAttribute, OpNotEqual, NewStaticString("hello")),
				newCondition(IntrinsicDurationAttribute, OpLessEqual, NewStaticDuration(time.Second)),
			},
			allConditions: false,
		},
		{
			// Attributes work like intrinsics: spans without the attribute don't match either side.
			query: `{ !(name = "hello" || span.a = "a") }`,
			conditions: []Condition{
				newCondition(IntrinsicNameAttribute, OpNotEqual, NewStaticString("hello")),
				fetchAll(newCondition(NewScopedAttribute(AttributeScopeSpan, false, "a"), OpNotEqual, NewStaticString("a"))),
			},
			allConditions: true,
		},
		{
			query: `{ !(span.a = "a" || span.a = "c") }`,
			conditions: []Condition{
				fetchAll(newCondition(NewScopedAttribute(AttributeScopeSpan, false, "a"), OpNotIn, NewStaticStringArray([]string{"a", "c"}))),
			},
			allConditions: true,
		},
		{
			// An ordering operator can't be flipped for attributes that may be arrays. The columns
			// are fetched but nothing is filtered. The operand only limits the fetched types.
			// The negation is only true for spans that have the attribute, so it stays required.
			query: `{ !(span.n > 1) }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "n"), OpNone, NewStaticInt(1)),
			},
			allConditions: true,
		},
		{
			query: `{ !(name = "hello" || span.n > 1) }`,
			conditions: []Condition{
				newCondition(IntrinsicNameAttribute, OpNotEqual, NewStaticString("hello")),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "n"), OpNone, NewStaticInt(1)),
			},
			allConditions: true,
		},
		{
			// !(a && b) is true for a span with only one of the attributes, when the other comparison is
			// false, so they can't all be required.
			query: `{ !(span.m > 1 && span.n > 1) }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "m"), OpNone, NewStaticInt(1)),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "n"), OpNone, NewStaticInt(1)),
			},
			allConditions: false,
		},
		{
			// Spans can be returned for span.n without span.foo being fetched, so its values are
			// fetched too. Coalescing merges OpNotExists + OpNone into OpNone plus a match-all
			// intrinsic so spans without span.foo are still returned.
			query: `{ span.foo = nil || span.n > 3 }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "foo"), OpNone),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "n"), OpGreater, NewStaticInt(3)),
				newCondition(NewIntrinsic(IntrinsicSpanStartTime), OpNone),
			},
			allConditions: false,
		},
		{
			query: `{ !(span.foo != nil) || !(span.n > 3) }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "foo"), OpNone),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "n"), OpNone, NewStaticInt(3)),
				newCondition(NewIntrinsic(IntrinsicSpanStartTime), OpNone),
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

// Without the demorgan rewrite a negation is evaluated by the engine. Existence checks flip
// directly between OpExists and OpNotExists, and fetchNilCheckedValues adds OpNone when
// AllConditions is false.
func TestUnaryOperation_extractConditionsWithoutDeMorgan(t *testing.T) {
	foo := NewScopedAttribute(AttributeScopeSpan, false, "foo")
	bar := NewScopedAttribute(AttributeScopeSpan, false, "bar")

	tests := []struct {
		query         string
		conditions    []Condition
		allConditions bool
	}{
		{
			query:         `{ !(span.foo != nil) }`,
			conditions:    []Condition{newCondition(foo, OpNotExists)},
			allConditions: true,
		},
		{
			// only true when span.foo is present
			query:         `{ !(span.foo = nil) }`,
			conditions:    []Condition{newCondition(foo, OpExists)},
			allConditions: true,
		},
		{
			query:         `{ !(!(span.foo = nil)) }`,
			conditions:    []Condition{newCondition(foo, OpNotExists)},
			allConditions: true,
		},
		{
			// negated AND needs AllConditions=false, so fetchNilCheckedValues + CoalesceConditions
			// turn span.foo OpNotExists into OpNone plus a match-all intrinsic
			query: `{ !(span.foo != nil && span.bar = "a") }`,
			conditions: []Condition{
				newCondition(foo, OpNone),
				newCondition(bar, OpNone, NewStaticString("a")),
				newCondition(NewIntrinsic(IntrinsicSpanStartTime), OpNone),
			},
			allConditions: false,
		},
		{
			// double negation flips || back to ||, so a span with only one attribute can match
			query: `{ !(!(span.a > 1 || span.b > 1)) }`,
			conditions: []Condition{
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "a"), OpNone, NewStaticInt(1)),
				newCondition(NewScopedAttribute(AttributeScopeSpan, false, "b"), OpNone, NewStaticInt(1)),
			},
			allConditions: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			expr, err := Parse(tt.query, WithSkipOptimization(TransformationDeMorgan))
			require.NoError(t, err)

			subReq := expr.extractConditions(FetchSpansRequest{AllConditions: true})
			require.Len(t, subReq, 1, "must have only one sub-query")
			for _, req := range subReq {
				assert.Equal(t, tt.conditions, req.Conditions)
				assert.Equal(t, tt.allConditions, req.AllConditions, "FetchSpansRequest.AllConditions")
			}
		})
	}
}
