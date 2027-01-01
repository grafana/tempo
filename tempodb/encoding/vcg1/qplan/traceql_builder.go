package qplan

import (
	"fmt"
	"time"

	"github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/grafana/tempo/v3/pkg/traceql"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

// outRole identifies how serialize.go maps one Batch.Column to traceql.Span / *traceql.Spanset.
type outRole uint8

const (
	roleAttr         outRole = iota // generic (attr, staticVal) -> span scope slice
	roleTraceRow                    // trace row ID per span (for Fetch trace grouping)
	roleSpanID                      // sp.id + span:id attr
	roleParentID                    // span:parentID attr (hex)
	roleSpanStart                   // sp.startTimeUnixNanos (+ optional periodSec rounding)
	roleDuration                    // sp.durationNanos + duration attr
	roleNestedLeft                  // sp.nestedSetLeft (+ optional explicit attr)
	roleNestedRight                 // sp.nestedSetRight (+ optional explicit attr)
	roleNestedParent                // sp.nestedSetParent (+ optional explicit attr)
	roleStatus                      // otlpStatusToTraceqlStatus + status attr
	roleKind                        // otlpKindToTraceqlKind + kind attr
	roleMultiplier                  // sampling.MultiplierFromTraceState + multiplier attr
	roleTraceID                     // ss.TraceID + trace:id attr
	roleTraceStart                  // ss.StartTimeUnixNanos
	roleTraceDur                    // ss.DurationNanos + trace:duration attr
	roleRootSpan                    // ss.RootSpanName + trace:rootName attr
	roleRootService                 // ss.RootServiceName + trace:rootService attr
	roleServiceStats                // ss.ServiceStats
	roleEventTime                   // time.Duration + event:timeSinceStart attr
	roleLinkTraceID                 // traceIDHex + link:traceID attr
	roleLinkSpanID                  // spanIDHex + link:spanID attr
	roleRowMajor                    // all row-major attrs of scope -> scope slice
)

// outField is the opaque OutTag attached to each ProjectItem by traceql_builder.go and consumed
// exclusively by serialize.go (qplan execution never inspects it).
type outField struct {
	role      outRole
	attr      traceql.Attribute
	scope     traceql.AttributeScope
	periodSec uint64
	explicit  bool
}

// traceQLSpec holds the compiled LogicalNode tree + ProjectNode spec for Fetch / FetchSpans.
type traceQLSpec struct {
	logical        LogicalNode
	proj           ProjectNode
	selectAll      bool
	requireOne     bool // true when len(conds) > 0 and no trace-level conditions (matches vparquet5)
	notExistsAttrs []outField
}

// BuildLogicalPlan translates a traceql.FetchSpansRequest into an optimized LogicalNode tree
// (merging Pass 1 and Pass 2 projections via MergeAdjacentProjects when SecondPass is nil).
func BuildLogicalPlan(req traceql.FetchSpansRequest) LogicalNode {
	spec, err := buildTraceQLSpec(req.Conditions, req.AllConditions, req.TraceStartTimeUnixNanos, req.TraceEndTimeUnixNanos, false, true)
	if err != nil || spec == nil {
		return nil
	}
	var root LogicalNode = spec.proj
	if len(req.SecondPassConditions) > 0 || req.SecondPassSelectAll {
		p2, err := buildTraceQLSpec(req.SecondPassConditions, false, 0, 0, req.SecondPassSelectAll, true)
		if err == nil && p2 != nil {
			root = ProjectNode{Table: cgtrace.TSpans, Items: p2.proj.Items, Child: root}
		}
	}
	return Optimize(root)
}

func buildTraceQLSpec(conds []traceql.Condition, all bool, startNanos, endNanos uint64, selectAll, spanOnly bool) (*traceQLSpec, error) {
	spec := &traceQLSpec{selectAll: selectAll}
	seenItem := map[string]int{}
	addItem := func(key string, it ProjectItem) {
		if idx, dup := seenItem[key]; dup {
			// Upgrade explicit nested-set flag if an explicit NestedSet* condition follows a structural one.
			if prev, ok := spec.proj.Items[idx].OutTag.(outField); ok {
				if next, ok := it.OutTag.(outField); ok && next.explicit && !prev.explicit {
					prev.explicit = true
					spec.proj.Items[idx].OutTag = prev
				}
			}
			return
		}
		seenItem[key] = len(spec.proj.Items)
		spec.proj.Items = append(spec.proj.Items, it)
	}
	addCol := func(t, c int, tag outField) {
		addItem(fmt.Sprintf("col:%d:%d:%d", t, c, tag.role), ProjectItem{Kind: SourceColumn, Table: t, Col: c, OutTag: tag})
	}
	addChildCol := func(t, c int, tag outField) {
		addItem(fmt.Sprintf("child:%d:%d:%d", t, c, tag.role), ProjectItem{Kind: SourceChildColumn, Table: t, Col: c, OutTag: tag})
	}
	addAttr := func(table int, key string, attr traceql.Attribute) {
		addItem(fmt.Sprintf("attr:%d:%s", table, key), ProjectItem{
			Kind:   SourceAttribute,
			Table:  table,
			Key:    key,
			OutTag: outField{role: roleAttr, attr: attr, scope: attr.Scope},
		})
	}

	if !spanOnly {
		addItem("anc:trace", ProjectItem{Kind: SourceAncestorRow, Table: cgtrace.TTraces, OutTag: outField{role: roleTraceRow}})
	}

	if selectAll {
		addCol(cgtrace.TTraces, cgtrace.TrTraceID, outField{role: roleTraceID, attr: traceql.IntrinsicTraceIDAttribute, scope: traceql.AttributeScopeTrace})
		addCol(cgtrace.TTraces, cgtrace.TrStart, outField{role: roleTraceStart, scope: traceql.AttributeScopeTrace})
		addCol(cgtrace.TTraces, cgtrace.TrDuration, outField{role: roleTraceDur, attr: traceql.IntrinsicTraceDurationAttribute, scope: traceql.AttributeScopeTrace})
		addCol(cgtrace.TTraces, cgtrace.TrRootSpan, outField{role: roleRootSpan, attr: traceql.IntrinsicTraceRootSpanAttribute, scope: traceql.AttributeScopeTrace})
		addCol(cgtrace.TTraces, cgtrace.TrRootService, outField{role: roleRootService, attr: traceql.IntrinsicTraceRootServiceAttribute, scope: traceql.AttributeScopeTrace})
		addCol(cgtrace.TResources, cgtrace.ResServiceName, outField{role: roleAttr, attr: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, vparquet5.LabelServiceName), scope: traceql.AttributeScopeResource})
		addCol(cgtrace.TScopes, cgtrace.ScName, outField{role: roleAttr, attr: traceql.IntrinsicInstrumentationNameAttribute, scope: traceql.AttributeScopeInstrumentation})
		addCol(cgtrace.TScopes, cgtrace.ScVersion, outField{role: roleAttr, attr: traceql.IntrinsicInstrumentationVersionAttribute, scope: traceql.AttributeScopeInstrumentation})
		addCol(cgtrace.TSpans, cgtrace.SpSpanID, outField{role: roleSpanID, attr: traceql.IntrinsicSpanIDAttribute, scope: traceql.AttributeScopeSpan})
		addItem("derived:parentID", ProjectItem{Kind: SourceDerivedParentID, OutTag: outField{role: roleParentID, attr: traceql.IntrinsicParentIDAttribute, scope: traceql.AttributeScopeSpan}})
		addCol(cgtrace.TSpans, cgtrace.SpStart, outField{role: roleSpanStart, scope: traceql.AttributeScopeSpan})
		addCol(cgtrace.TSpans, cgtrace.SpDuration, outField{role: roleDuration, attr: traceql.IntrinsicDurationAttribute, scope: traceql.AttributeScopeSpan})
		addCol(cgtrace.TSpans, cgtrace.SpName, outField{role: roleAttr, attr: traceql.IntrinsicNameAttribute, scope: traceql.AttributeScopeSpan})
		addCol(cgtrace.TSpans, cgtrace.SpStatusCode, outField{role: roleStatus, attr: traceql.IntrinsicStatusAttribute, scope: traceql.AttributeScopeSpan})
		addCol(cgtrace.TSpans, cgtrace.SpStatusMessage, outField{role: roleAttr, attr: traceql.IntrinsicStatusMessageAttribute, scope: traceql.AttributeScopeSpan})
		addCol(cgtrace.TSpans, cgtrace.SpKind, outField{role: roleKind, attr: traceql.IntrinsicKindAttribute, scope: traceql.AttributeScopeSpan})
		addCol(cgtrace.TSpans, cgtrace.SpChildCount, outField{role: roleAttr, attr: traceql.IntrinsicChildCountAttribute, scope: traceql.AttributeScopeSpan})
		addCol(cgtrace.TSpans, cgtrace.SpNestedLeft, outField{role: roleNestedLeft, attr: traceql.IntrinsicNestedSetLeftAttribute, scope: traceql.AttributeScopeSpan})
		addCol(cgtrace.TSpans, cgtrace.SpNestedRight, outField{role: roleNestedRight, attr: traceql.IntrinsicNestedSetRightAttribute, scope: traceql.AttributeScopeSpan})
		addCol(cgtrace.TSpans, cgtrace.SpParentID, outField{role: roleNestedParent, attr: traceql.IntrinsicNestedSetParentAttribute, scope: traceql.AttributeScopeSpan})
		addChildCol(cgtrace.TEvents, cgtrace.EvName, outField{role: roleAttr, attr: traceql.IntrinsicEventNameAttribute, scope: traceql.AttributeScopeEvent})
		addChildCol(cgtrace.TEvents, cgtrace.EvTime, outField{role: roleEventTime, attr: traceql.IntrinsicEventTimeSinceStartAttribute, scope: traceql.AttributeScopeEvent})
		addChildCol(cgtrace.TLinks, cgtrace.LnTraceID, outField{role: roleLinkTraceID, attr: traceql.NewIntrinsic(traceql.IntrinsicLinkTraceID), scope: traceql.AttributeScopeLink})
		addChildCol(cgtrace.TLinks, cgtrace.LnSpanID, outField{role: roleLinkSpanID, attr: traceql.NewIntrinsic(traceql.IntrinsicLinkSpanID), scope: traceql.AttributeScopeLink})
		for _, ts := range []struct {
			table int
			scope traceql.AttributeScope
		}{
			{cgtrace.TResources, traceql.AttributeScopeResource},
			{cgtrace.TScopes, traceql.AttributeScopeInstrumentation},
			{cgtrace.TSpans, traceql.AttributeScopeSpan},
			{cgtrace.TEvents, traceql.AttributeScopeEvent},
			{cgtrace.TLinks, traceql.AttributeScopeLink},
		} {
			addItem(fmt.Sprintf("rm:%d", ts.table), ProjectItem{Kind: SourceRowMajor, Table: ts.table, OutTag: outField{role: roleRowMajor, scope: ts.scope}})
		}
	}

	var filters []LogicalNode
	hasUnfilteredBranch := len(conds) == 0
	hasTraceCond := false

	for _, c := range conds {
		if c.Attribute.Scope == traceql.AttributeScopeTrace ||
			c.Attribute.Intrinsic == traceql.IntrinsicTraceID ||
			c.Attribute.Intrinsic == traceql.IntrinsicTraceStartTime ||
			c.Attribute.Intrinsic == traceql.IntrinsicTraceDuration ||
			c.Attribute.Intrinsic == traceql.IntrinsicTraceRootSpan ||
			c.Attribute.Intrinsic == traceql.IntrinsicTraceRootService ||
			c.Attribute.Intrinsic == traceql.IntrinsicServiceStats {
			hasTraceCond = true
		}
		fNode, isFilter, err := lowerTraceQLCondition(c, spec, addItem, addCol, addChildCol, addAttr)
		if err != nil {
			return nil, err
		}
		if !isFilter {
			if !all {
				hasUnfilteredBranch = true
			}
			continue
		}
		if fNode != nil {
			filters = append(filters, fNode)
		}
	}
	spec.requireOne = len(conds) > 0 && !hasTraceCond

	var filterRoot LogicalNode
	switch {
	case !all && hasUnfilteredBranch, len(filters) == 0:
		filterRoot = ScanAllNode{Table: cgtrace.TSpans}
	case len(filters) == 1:
		filterRoot = filters[0]
	case all:
		filterRoot = CombineNode{Op: OpAnd, Kids: filters}
	default:
		filterRoot = CombineNode{Op: OpOr, Kids: filters}
	}

	if startNanos > 0 || endNanos > 0 {
		timeNode := TraceTimeFilterNode{StartNanos: startNanos, EndNanos: endNanos}
		if _, isAll := filterRoot.(ScanAllNode); isAll {
			filterRoot = timeNode
		} else {
			filterRoot = CombineNode{Op: OpAnd, Kids: []LogicalNode{filterRoot, timeNode}}
		}
	}

	spec.proj.Table = cgtrace.TSpans
	spec.proj.Child = filterRoot
	spec.logical = Optimize(spec.proj)
	return spec, nil
}

func lowerTraceQLCondition(
	c traceql.Condition,
	spec *traceQLSpec,
	addItem func(key string, it ProjectItem),
	addCol func(t, c int, tag outField),
	addChildCol func(t, c int, tag outField),
	addAttr func(table int, key string, attr traceql.Attribute),
) (LogicalNode, bool, error) {
	isFilter := c.Op != traceql.OpNone

	if c.Attribute.Intrinsic != traceql.IntrinsicNone {
		switch c.Attribute.Intrinsic {
		case traceql.IntrinsicSpanID:
			addCol(cgtrace.TSpans, cgtrace.SpSpanID, outField{role: roleSpanID, attr: traceql.IntrinsicSpanIDAttribute, scope: traceql.AttributeScopeSpan})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapBytesPred(c.Op, c.Operands, true)
			return ColumnFilterNode{Table: cgtrace.TSpans, Col: cgtrace.SpSpanID, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicParentID:
			addItem("derived:parentID", ProjectItem{Kind: SourceDerivedParentID, OutTag: outField{role: roleParentID, attr: traceql.IntrinsicParentIDAttribute, scope: traceql.AttributeScopeSpan}})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapBytesPred(c.Op, c.Operands, true)
			return DerivedParentIDFilterNode{Pred: p}, true, err

		case traceql.IntrinsicSpanStartTime:
			cid, period := cgtrace.SpStart, uint64(0)
			switch pr := c.Precision; {
			case pr >= 3600*time.Second && pr%(3600*time.Second) == 0:
				cid, period = cgtrace.SpRounded3600, 3600
			case pr >= 300*time.Second && pr%(300*time.Second) == 0:
				cid, period = cgtrace.SpRounded300, 300
			case pr >= 60*time.Second && pr%(60*time.Second) == 0:
				cid, period = cgtrace.SpRounded60, 60
			case pr >= 15*time.Second && pr%(15*time.Second) == 0:
				cid, period = cgtrace.SpRounded15, 15
			}
			addCol(cgtrace.TSpans, cid, outField{role: roleSpanStart, periodSec: period, scope: traceql.AttributeScopeSpan})
			if !isFilter {
				return nil, false, nil
			}
			// Rounded start columns store bucket indices, whereas c.Operands are exact nanoseconds.
			// Always filter against the exact SpStart column.
			p, err := wrapIntPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TSpans, Col: cgtrace.SpStart, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicName:
			addCol(cgtrace.TSpans, cgtrace.SpName, outField{role: roleAttr, attr: traceql.IntrinsicNameAttribute, scope: traceql.AttributeScopeSpan})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapStrPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TSpans, Col: cgtrace.SpName, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicDuration:
			addCol(cgtrace.TSpans, cgtrace.SpDuration, outField{role: roleDuration, attr: traceql.IntrinsicDurationAttribute, scope: traceql.AttributeScopeSpan})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapDurationPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TSpans, Col: cgtrace.SpDuration, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicKind:
			addCol(cgtrace.TSpans, cgtrace.SpKind, outField{role: roleKind, attr: traceql.IntrinsicKindAttribute, scope: traceql.AttributeScopeSpan})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapIntPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TSpans, Col: cgtrace.SpKind, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicStatus:
			addCol(cgtrace.TSpans, cgtrace.SpStatusCode, outField{role: roleStatus, attr: traceql.IntrinsicStatusAttribute, scope: traceql.AttributeScopeSpan})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapIntPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TSpans, Col: cgtrace.SpStatusCode, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicStatusMessage:
			addCol(cgtrace.TSpans, cgtrace.SpStatusMessage, outField{role: roleAttr, attr: traceql.IntrinsicStatusMessageAttribute, scope: traceql.AttributeScopeSpan})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapStrPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TSpans, Col: cgtrace.SpStatusMessage, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicChildCount:
			addCol(cgtrace.TSpans, cgtrace.SpChildCount, outField{role: roleAttr, attr: traceql.IntrinsicChildCountAttribute, scope: traceql.AttributeScopeSpan})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapIntPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TSpans, Col: cgtrace.SpChildCount, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicSpanMultiplier:
			addCol(cgtrace.TSpans, cgtrace.SpTraceState, outField{role: roleMultiplier, attr: traceql.IntrinsicSpanMultiplierAttribute, scope: traceql.AttributeScopeSpan})
			return nil, false, nil

		case traceql.IntrinsicStructuralDescendant:
			addCol(cgtrace.TSpans, cgtrace.SpNestedLeft, outField{role: roleNestedLeft, attr: traceql.IntrinsicNestedSetLeftAttribute, scope: traceql.AttributeScopeSpan})
			addCol(cgtrace.TSpans, cgtrace.SpNestedRight, outField{role: roleNestedRight, attr: traceql.IntrinsicNestedSetRightAttribute, scope: traceql.AttributeScopeSpan})
			return nil, false, nil

		case traceql.IntrinsicStructuralChild:
			addCol(cgtrace.TSpans, cgtrace.SpNestedLeft, outField{role: roleNestedLeft, attr: traceql.IntrinsicNestedSetLeftAttribute, scope: traceql.AttributeScopeSpan})
			addCol(cgtrace.TSpans, cgtrace.SpParentID, outField{role: roleNestedParent, attr: traceql.IntrinsicNestedSetParentAttribute, scope: traceql.AttributeScopeSpan})
			return nil, false, nil

		case traceql.IntrinsicStructuralSibling:
			addCol(cgtrace.TSpans, cgtrace.SpParentID, outField{role: roleNestedParent, attr: traceql.IntrinsicNestedSetParentAttribute, scope: traceql.AttributeScopeSpan})
			return nil, false, nil

		case traceql.IntrinsicNestedSetLeft:
			addCol(cgtrace.TSpans, cgtrace.SpNestedLeft, outField{role: roleNestedLeft, attr: traceql.IntrinsicNestedSetLeftAttribute, scope: traceql.AttributeScopeSpan, explicit: true})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapIntPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TSpans, Col: cgtrace.SpNestedLeft, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicNestedSetRight:
			addCol(cgtrace.TSpans, cgtrace.SpNestedRight, outField{role: roleNestedRight, attr: traceql.IntrinsicNestedSetRightAttribute, scope: traceql.AttributeScopeSpan, explicit: true})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapIntPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TSpans, Col: cgtrace.SpNestedRight, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicNestedSetParent:
			addCol(cgtrace.TSpans, cgtrace.SpParentID, outField{role: roleNestedParent, attr: traceql.IntrinsicNestedSetParentAttribute, scope: traceql.AttributeScopeSpan, explicit: true})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapIntPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TSpans, Col: cgtrace.SpParentID, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicTraceID:
			addCol(cgtrace.TTraces, cgtrace.TrTraceID, outField{role: roleTraceID, attr: traceql.IntrinsicTraceIDAttribute, scope: traceql.AttributeScopeTrace})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapBytesPred(c.Op, c.Operands, false)
			return ColumnFilterNode{Table: cgtrace.TTraces, Col: cgtrace.TrTraceID, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicTraceStartTime:
			addCol(cgtrace.TTraces, cgtrace.TrStart, outField{role: roleTraceStart, scope: traceql.AttributeScopeTrace})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapIntPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TTraces, Col: cgtrace.TrStart, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicTraceDuration:
			addCol(cgtrace.TTraces, cgtrace.TrDuration, outField{role: roleTraceDur, attr: traceql.IntrinsicTraceDurationAttribute, scope: traceql.AttributeScopeTrace})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapDurationPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TTraces, Col: cgtrace.TrDuration, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicTraceRootSpan:
			addCol(cgtrace.TTraces, cgtrace.TrRootSpan, outField{role: roleRootSpan, attr: traceql.IntrinsicTraceRootSpanAttribute, scope: traceql.AttributeScopeTrace})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapStrPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TTraces, Col: cgtrace.TrRootSpan, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicTraceRootService:
			addCol(cgtrace.TTraces, cgtrace.TrRootService, outField{role: roleRootService, attr: traceql.IntrinsicTraceRootServiceAttribute, scope: traceql.AttributeScopeTrace})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapStrPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TTraces, Col: cgtrace.TrRootService, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicServiceStats:
			addItem("stats", ProjectItem{Kind: SourceServiceStats, OutTag: outField{role: roleServiceStats}})
			return nil, false, nil

		case traceql.IntrinsicInstrumentationName:
			addCol(cgtrace.TScopes, cgtrace.ScName, outField{role: roleAttr, attr: traceql.IntrinsicInstrumentationNameAttribute, scope: traceql.AttributeScopeInstrumentation})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapStrPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TScopes, Col: cgtrace.ScName, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicInstrumentationVersion:
			addCol(cgtrace.TScopes, cgtrace.ScVersion, outField{role: roleAttr, attr: traceql.IntrinsicInstrumentationVersionAttribute, scope: traceql.AttributeScopeInstrumentation})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapStrPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TScopes, Col: cgtrace.ScVersion, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicEventName:
			addChildCol(cgtrace.TEvents, cgtrace.EvName, outField{role: roleAttr, attr: traceql.IntrinsicEventNameAttribute, scope: traceql.AttributeScopeEvent})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapStrPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TEvents, Col: cgtrace.EvName, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicEventTimeSinceStart:
			addChildCol(cgtrace.TEvents, cgtrace.EvTime, outField{role: roleEventTime, attr: traceql.IntrinsicEventTimeSinceStartAttribute, scope: traceql.AttributeScopeEvent})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapIntPred(c.Op, c.Operands)
			return ColumnFilterNode{Table: cgtrace.TEvents, Col: cgtrace.EvTime, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicLinkTraceID:
			addChildCol(cgtrace.TLinks, cgtrace.LnTraceID, outField{role: roleLinkTraceID, attr: traceql.NewIntrinsic(traceql.IntrinsicLinkTraceID), scope: traceql.AttributeScopeLink})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapBytesPred(c.Op, c.Operands, false)
			return ColumnFilterNode{Table: cgtrace.TLinks, Col: cgtrace.LnTraceID, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err

		case traceql.IntrinsicLinkSpanID:
			addChildCol(cgtrace.TLinks, cgtrace.LnSpanID, outField{role: roleLinkSpanID, attr: traceql.NewIntrinsic(traceql.IntrinsicLinkSpanID), scope: traceql.AttributeScopeLink})
			if !isFilter {
				return nil, false, nil
			}
			p, err := wrapBytesPred(c.Op, c.Operands, true)
			return ColumnFilterNode{Table: cgtrace.TLinks, Col: cgtrace.LnSpanID, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err
		}
		return nil, false, nil
	}

	if c.Attribute.Scope == traceql.AttributeScopeResource && c.Attribute.Name == vparquet5.LabelServiceName {
		addCol(cgtrace.TResources, cgtrace.ResServiceName, outField{
			role:  roleAttr,
			attr:  traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, vparquet5.LabelServiceName),
			scope: traceql.AttributeScopeResource,
		})
		if !isFilter {
			return nil, false, nil
		}
		p, err := wrapStrPred(c.Op, c.Operands)
		return ColumnFilterNode{Table: cgtrace.TResources, Col: cgtrace.ResServiceName, Pred: p, KeepNull: c.Op == traceql.OpNotExists}, true, err
	}

	if ref, ok := scopedAttributeRef(c.Attribute); ok {
		addAttr(ref.Table, ref.Key, c.Attribute)
		if !isFilter {
			return nil, false, nil
		}
		if isNilComparison(c) {
			spec.notExistsAttrs = append(spec.notExistsAttrs, outField{role: roleAttr, attr: c.Attribute, scope: c.Attribute.Scope})
			return KeyMajorFilterNode{Table: ref.Table, Key: ref.Key, NotExists: true}, true, nil
		}
		if isNotNilComparison(c) {
			return KeyMajorFilterNode{Table: ref.Table, Key: ref.Key}, true, nil
		}
		p, err := NewTraceQLPredicate(c.Op, c.Operands)
		if err != nil {
			return nil, false, err
		}
		return KeyMajorFilterNode{Table: ref.Table, Key: ref.Key, VTypes: vtypesForOperands(c.Op, c.Operands), Pred: p}, true, nil
	}

	if c.Attribute.Scope == traceql.AttributeScopeNone && c.Attribute.Name != "" {
		if c.Attribute.Name == vparquet5.LabelServiceName {
			addCol(cgtrace.TResources, cgtrace.ResServiceName, outField{
				role:  roleAttr,
				attr:  traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, vparquet5.LabelServiceName),
				scope: traceql.AttributeScopeResource,
			})
		}
		addAttr(cgtrace.TSpans, c.Attribute.Name, traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, c.Attribute.Name))
		if c.Attribute.Name != vparquet5.LabelServiceName {
			addAttr(cgtrace.TResources, c.Attribute.Name, traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, c.Attribute.Name))
		}
		if !isFilter {
			return nil, false, nil
		}
		if isNilComparison(c) {
			spanNE := KeyMajorFilterNode{Table: cgtrace.TSpans, Key: c.Attribute.Name, NotExists: true}
			var resNE LogicalNode
			if c.Attribute.Name == vparquet5.LabelServiceName {
				// ResServiceName is stored as "" (empty string) when resource.service.name is absent.
				eqEmpty, err := wrapStrPred(traceql.OpEqual, traceql.Operands{traceql.NewStaticString("")})
				if err != nil {
					return nil, false, err
				}
				resNE = CombineNode{Op: OpOr, Kids: []LogicalNode{
					ColumnFilterNode{Table: cgtrace.TResources, Col: cgtrace.ResServiceName, KeepNull: true},
					ColumnFilterNode{Table: cgtrace.TResources, Col: cgtrace.ResServiceName, Pred: eqEmpty},
				}}
			} else {
				resNE = KeyMajorFilterNode{Table: cgtrace.TResources, Key: c.Attribute.Name, NotExists: true}
			}
			return CombineNode{Op: OpAnd, Kids: []LogicalNode{spanNE, resNE}}, true, nil
		}
		if isNotNilComparison(c) {
			branches := []LogicalNode{KeyMajorFilterNode{Table: cgtrace.TSpans, Key: c.Attribute.Name}}
			if c.Attribute.Name == vparquet5.LabelServiceName {
				neqEmpty, err := wrapStrPred(traceql.OpNotEqual, traceql.Operands{traceql.NewStaticString("")})
				if err != nil {
					return nil, false, err
				}
				branches = append(branches, ColumnFilterNode{Table: cgtrace.TResources, Col: cgtrace.ResServiceName, Pred: neqEmpty})
			} else {
				branches = append(branches, KeyMajorFilterNode{Table: cgtrace.TResources, Key: c.Attribute.Name})
			}
			return CombineNode{Op: OpOr, Kids: branches}, true, nil
		}
		p, err := NewTraceQLPredicate(c.Op, c.Operands)
		if err != nil {
			return nil, false, err
		}
		vtypes := vtypesForOperands(c.Op, c.Operands)
		branches := []LogicalNode{KeyMajorFilterNode{Table: cgtrace.TSpans, Key: c.Attribute.Name, VTypes: vtypes, Pred: p}}
		if c.Attribute.Name == vparquet5.LabelServiceName {
			sp, err := wrapStrPred(c.Op, c.Operands)
			if err != nil {
				return nil, false, err
			}
			branches = append(branches, ColumnFilterNode{Table: cgtrace.TResources, Col: cgtrace.ResServiceName, Pred: sp})
		} else {
			branches = append(branches, KeyMajorFilterNode{Table: cgtrace.TResources, Key: c.Attribute.Name, VTypes: vtypes, Pred: p})
		}
		return CombineNode{Op: OpOr, Kids: branches}, true, nil
	}

	return nil, false, nil
}

func isNilComparison(c traceql.Condition) bool {
	return c.Op == traceql.OpNotExists || (c.Op == traceql.OpEqual && len(c.Operands) == 1 && c.Operands[0].Type == traceql.TypeNil)
}

func isNotNilComparison(c traceql.Condition) bool {
	return c.Op == traceql.OpExists || (c.Op == traceql.OpNotEqual && len(c.Operands) == 1 && c.Operands[0].Type == traceql.TypeNil)
}

func vtypesForOperands(op traceql.Operator, ops traceql.Operands) []uint8 {
	if op == traceql.OpExists || len(ops) == 0 {
		return nil
	}
	switch ops[0].Type {
	case traceql.TypeString, traceql.TypeStringArray:
		return []uint8{cg.VTStr}
	case traceql.TypeInt, traceql.TypeIntArray:
		return []uint8{cg.VTInt}
	case traceql.TypeFloat, traceql.TypeFloatArray:
		return []uint8{cg.VTDouble, cg.VTInt}
	case traceql.TypeBoolean, traceql.TypeBooleanArray:
		return []uint8{cg.VTBool}
	default:
		return nil
	}
}

func wrapPred(p parquetquery.Predicate, op traceql.Operator, ops traceql.Operands) Predicate {
	if p == nil {
		return nil
	}
	return traceQLPredicate{p: p, desc: fmt.Sprintf("%v %v", op, ops)}
}

func wrapStrPred(op traceql.Operator, ops traceql.Operands) (Predicate, error) {
	if op == traceql.OpExists || op == traceql.OpNotExists {
		return nil, nil
	}
	p, err := createStringPredicate(op, ops)
	return wrapPred(p, op, ops), err
}

func wrapIntPred(op traceql.Operator, ops traceql.Operands) (Predicate, error) {
	if op == traceql.OpExists || op == traceql.OpNotExists {
		return nil, nil
	}
	p, err := createIntPredicate(op, ops)
	return wrapPred(p, op, ops), err
}

func wrapDurationPred(op traceql.Operator, ops traceql.Operands) (Predicate, error) {
	if op == traceql.OpExists || op == traceql.OpNotExists {
		return nil, nil
	}
	p, err := createDurationPredicate(op, ops)
	return wrapPred(p, op, ops), err
}

func wrapBytesPred(op traceql.Operator, ops traceql.Operands, isSpan bool) (Predicate, error) {
	if op == traceql.OpExists || op == traceql.OpNotExists {
		return nil, nil
	}
	p, err := createBytesPredicate(op, ops, isSpan)
	return wrapPred(p, op, ops), err
}

func scopedAttributeRef(a traceql.Attribute) (AttributeRef, bool) {
	if a.Name == "" || a.Intrinsic != traceql.IntrinsicNone {
		return AttributeRef{}, false
	}
	switch a.Scope {
	case traceql.AttributeScopeResource:
		if a.Name == vparquet5.LabelServiceName {
			return AttributeRef{}, false
		}
		return AttributeRef{Table: cgtrace.TResources, Key: a.Name}, true
	case traceql.AttributeScopeInstrumentation:
		return AttributeRef{Table: cgtrace.TScopes, Key: a.Name}, true
	case traceql.AttributeScopeSpan:
		return AttributeRef{Table: cgtrace.TSpans, Key: a.Name}, true
	case traceql.AttributeScopeEvent:
		return AttributeRef{Table: cgtrace.TEvents, Key: a.Name}, true
	case traceql.AttributeScopeLink:
		return AttributeRef{Table: cgtrace.TLinks, Key: a.Name}, true
	default:
		return AttributeRef{}, false
	}
}
