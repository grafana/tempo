package traceql

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCoalesceConditions(t *testing.T) {
	tcs := []struct {
		f        *FetchSpansRequest
		expected *FetchSpansRequest
	}{
		{
			f:        &FetchSpansRequest{},
			expected: &FetchSpansRequest{},
		},
		{
			f: &FetchSpansRequest{
				AllConditions: true,
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpEqual, Operands: []Static{NewStaticString("foo")}},
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpEqual, Operands: []Static{NewStaticString("foo")}},
				},
			},
			expected: &FetchSpansRequest{
				AllConditions: true,
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpEqual, Operands: []Static{NewStaticString("foo")}},
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpEqual, Operands: []Static{NewStaticString("foo")}},
				},
			},
		},
		{
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpEqual, Operands: []Static{NewStaticString("foo")}},
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpNotEqual, Operands: []Static{NewStaticString("foo")}},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpNone, Operands: nil},
				},
			},
		},
		{
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpEqual, Operands: []Static{NewStaticString("foo")}},
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpNotEqual, Operands: []Static{NewStaticString("bar")}},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpEqual, Operands: []Static{NewStaticString("foo")}},
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpNotEqual, Operands: []Static{NewStaticString("bar")}},
				},
			},
		},
		{
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicKind), Op: OpEqual, Operands: []Static{NewStaticString("foo")}},
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpNotEqual, Operands: []Static{NewStaticString("foo")}},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicKind), Op: OpEqual, Operands: []Static{NewStaticString("foo")}},
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpNotEqual, Operands: []Static{NewStaticString("foo")}},
				},
			},
		},
		{
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpEqual, Operands: []Static{NewStaticString("foo")}},
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpNotEqual, Operands: []Static{NewStaticString("foo")}},
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpGreater, Operands: []Static{NewStaticString("foo")}},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpNone, Operands: nil},
				},
			},
		},
		{
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpGreater, Operands: []Static{NewStaticString("foo")}},
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpEqual, Operands: []Static{NewStaticString("foo")}},
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpNotEqual, Operands: []Static{NewStaticString("foo")}},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpNone, Operands: nil},
				},
			},
		},
		{
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpEqual, Operands: []Static{NewStaticString("foo")}},
					{Attribute: NewIntrinsic(IntrinsicChildCount), Op: OpEqual, Operands: []Static{NewStaticString("bar")}},
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpNotEqual, Operands: []Static{NewStaticString("foo")}},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpNone, Operands: nil},
					{Attribute: NewIntrinsic(IntrinsicChildCount), Op: OpEqual, Operands: []Static{NewStaticString("bar")}},
				},
			},
		},
		{
			// OpNone and OpNotExists together pull every span. OpNone only pulls the spans that have the
			// attribute, so a condition that matches every span is added.
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNone},
					{Attribute: NewAttribute("foo"), Op: OpNotExists},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNone},
					{Attribute: NewIntrinsic(IntrinsicSpanStartTime), Op: OpNone},
				},
			},
		},
		{
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNotExists},
					{Attribute: NewAttribute("foo"), Op: OpExists},
					{Attribute: NewIntrinsic(IntrinsicDuration), Op: OpNone},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNone},
					{Attribute: NewIntrinsic(IntrinsicDuration), Op: OpNone},
				},
			},
		},
		{
			// OpNone of one type doesn't pull the values of the others, so OpNotExists is kept
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNotExists},
					{Attribute: NewAttribute("foo"), Op: OpNone, Operands: []Static{NewStaticInt(1)}},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNotExists},
					{Attribute: NewAttribute("foo"), Op: OpNone, Operands: []Static{NewStaticInt(1)}},
				},
			},
		},
		{
			// opposite operators pull every value of the operand's type
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpGreater, Operands: []Static{NewStaticInt(5)}},
					{Attribute: NewAttribute("foo"), Op: OpLessEqual, Operands: []Static{NewStaticInt(5)}},
					{Attribute: NewAttribute("bar"), Op: OpNotRegex, Operands: []Static{NewStaticString("a.*")}},
					{Attribute: NewAttribute("bar"), Op: OpRegex, Operands: []Static{NewStaticString("a.*")}},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNone, Operands: []Static{NewStaticInt(5)}},
					{Attribute: NewAttribute("bar"), Op: OpNone, Operands: []Static{NewStaticString("a.*")}},
				},
			},
		},
		{
			// not opposite: the operands differ
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpGreater, Operands: []Static{NewStaticInt(5)}},
					{Attribute: NewAttribute("foo"), Op: OpLessEqual, Operands: []Static{NewStaticInt(3)}},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpGreater, Operands: []Static{NewStaticInt(5)}},
					{Attribute: NewAttribute("foo"), Op: OpLessEqual, Operands: []Static{NewStaticInt(3)}},
				},
			},
		},
		{
			// OpNone conditions of the same type fetch the same columns
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNone, Operands: []Static{NewStaticString("a")}},
					{Attribute: NewAttribute("foo"), Op: OpNone, Operands: []Static{NewStaticString("b")}},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNone, Operands: []Static{NewStaticString("a")}},
				},
			},
		},
		{
			// OpNone conditions of different types need the columns of both, so every type is fetched
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNone, Operands: []Static{NewStaticString("a")}},
					{Attribute: NewAttribute("foo"), Op: OpNone, Operands: []Static{NewStaticInt(1)}},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNone},
				},
			},
		},
		{
			// Event/link intrinsics only match spans with events/links, so they do not satisfy matchAll.
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNotExists},
					{Attribute: NewAttribute("foo"), Op: OpExists},
					{Attribute: NewIntrinsic(IntrinsicEventName), Op: OpNone},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNone},
					{Attribute: NewIntrinsic(IntrinsicEventName), Op: OpNone},
					{Attribute: NewIntrinsic(IntrinsicSpanStartTime), Op: OpNone},
				},
			},
		},
		{
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNotExists},
					{Attribute: NewAttribute("foo"), Op: OpExists},
					{Attribute: NewIntrinsic(IntrinsicLinkSpanID), Op: OpNone},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNone},
					{Attribute: NewIntrinsic(IntrinsicLinkSpanID), Op: OpNone},
					{Attribute: NewIntrinsic(IntrinsicSpanStartTime), Op: OpNone},
				},
			},
		},
		{
			// Instrumentation-scope intrinsics exist for every span and satisfy matchAll.
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNotExists},
					{Attribute: NewAttribute("foo"), Op: OpExists},
					{Attribute: NewIntrinsic(IntrinsicInstrumentationName), Op: OpNone},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNone},
					{Attribute: NewIntrinsic(IntrinsicInstrumentationName), Op: OpNone},
				},
			},
		},
		{
			// OpNone without operands fetches every type
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNone, Operands: []Static{NewStaticString("a")}},
					{Attribute: NewAttribute("foo"), Op: OpNone},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNone},
				},
			},
		},
		{
			// the FetchAllElements hint survives when equal conditions are merged
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpEqual, Operands: []Static{NewStaticString("a")}},
					{Attribute: NewAttribute("foo"), Op: OpEqual, Operands: []Static{NewStaticString("a")}, FetchAllElements: true},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpEqual, Operands: []Static{NewStaticString("a")}, FetchAllElements: true},
				},
			},
		},
		{
			// and when conditions are merged into a new one
			f: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpEqual, Operands: []Static{NewStaticString("a")}, FetchAllElements: true},
					{Attribute: NewAttribute("foo"), Op: OpNone},
				},
			},
			expected: &FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewAttribute("foo"), Op: OpNone, FetchAllElements: true},
				},
			},
		},
	}

	for i, tc := range tcs {
		t.Run(fmt.Sprintf("test-%d", i), func(t *testing.T) {
			tc.f.CoalesceConditions()
			require.Equal(t, tc.expected, tc.f)
			// CoalesceConditions must be idempotent because both the engine and storage layer call it.
			tc.f.CoalesceConditions()
			require.Equal(t, tc.expected, tc.f)
		})
	}
}
