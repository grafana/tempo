package qplan

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

// FetchTagNames executes a filtered tag-name autocomplete query on request via the 4-step qplan
// pipeline: build logical plan -> optimize -> ExecuteWindowed -> serialize distinct tag names.
func FetchTagNames(ctx context.Context, request *cg.Request, req traceql.FetchTagsRequest, callback traceql.FetchTagsCallback, metricsCallback common.MetricsCallback) error {
	unfiltered := func() error {
		return SearchTags(ctx, request, req.Scope, func(name string, scope traceql.AttributeScope) { callback(name, scope) }, metricsCallback)
	}
	if len(req.ConditionGroups) == 0 {
		return unfiltered()
	}
	for _, group := range req.ConditionGroups {
		if err := checkConditions(group); err != nil {
			return fmt.Errorf("conditions invalid: %w", err)
		}
		if len(req.ConditionGroups) == 1 && len(group) < 1 {
			return unfiltered()
		}
	}

	filter, hasFilter, err := buildGroupsFilter(req.ConditionGroups)
	if err != nil {
		return err
	}
	if !hasFilter {
		return unfiltered()
	}
	defer func() { metricsCallback(uint64(request.Stats().Bytes)) }()

	sent := map[tagNameKey]struct{}{}
	emitName := func(name string, scope traceql.AttributeScope) bool {
		key := tagNameKey{name, scope}
		if _, dup := sent[key]; dup {
			return false
		}
		sent[key] = struct{}{}
		return callback(name, scope)
	}

	stopped := false
	for _, entry := range entityTagTables {
		if req.Scope != traceql.AttributeScopeNone && req.Scope != entry.scope {
			continue
		}
		logical := Optimize(ProjectNode{Table: entry.table, Child: filter})
		err := ExecuteWindowed(ctx, request, logical, func(batch *Batch) (bool, error) {
			if entry.table == cgtrace.TResources && batch.Len() > 0 {
				if emitName(vparquet5.LabelServiceName, entry.scope) {
					stopped = true
					return true, nil
				}
			}
			stop, err := scanRowMajorTagNames(ctx, request, entry.table, entry.scope, batch.Rows, emitName)
			if stop {
				stopped = true
			}
			return stop, err
		})
		if err != nil || stopped {
			return err
		}
	}
	if !stopped {
		specialTagNames(request.F, req.Scope, emitName)
	}
	return nil
}

// FetchTagValues executes a filtered tag-value autocomplete query on request via the 4-step qplan
// pipeline: build logical plan -> optimize -> ExecuteWindowed -> serialize distinct tag values.
func FetchTagValues(ctx context.Context, request *cg.Request, req traceql.FetchTagValuesRequest, callback traceql.FetchTagValuesCallback, metricsCallback common.MetricsCallback) error {
	unfiltered := func() error {
		return SearchTagValuesV2(ctx, request, req.TagName, common.TagValuesCallbackV2(callback), metricsCallback)
	}
	if len(req.ConditionGroups) == 0 {
		return unfiltered()
	}
	for _, group := range req.ConditionGroups {
		if err := checkConditions(group); err != nil {
			return fmt.Errorf("conditions invalid: %w", err)
		}
		if len(req.ConditionGroups) == 1 && len(group) < 1 {
			return unfiltered()
		}
	}

	filter, hasFilter, err := buildGroupsFilter(req.ConditionGroups)
	if err != nil {
		return err
	}
	if !hasFilter {
		return unfiltered()
	}
	defer func() { metricsCallback(uint64(request.Stats().Bytes)) }()

	targets := resolveTagTargets(req.TagName)
	if len(targets) == 0 {
		return nil
	}

	const valOutTag = "val"
	stopped := false
	for _, target := range targets {
		project := ProjectNode{Table: target.table, Child: filter}
		switch {
		case target.intrinsic == traceql.IntrinsicParentID:
			project.Items = []ProjectItem{{Kind: SourceDerivedParentID, OutTag: valOutTag}}
		case target.isColumn:
			project.Items = []ProjectItem{{Kind: SourceColumn, Table: target.table, Col: target.column, OutTag: valOutTag}}
		default:
			project.Items = []ProjectItem{{Kind: SourceAttribute, Table: target.table, Key: target.key, OutTag: valOutTag}}
		}
		logical := Optimize(project)
		err = ExecuteWindowed(ctx, request, logical, func(batch *Batch) (bool, error) {
			if len(batch.Columns) == 0 {
				return false, nil
			}
			column := &batch.Columns[0]
			if target.isColumn {
				if column.Vec == nil {
					return false, nil
				}
				for rowIdx := 0; rowIdx < batch.Len(); rowIdx++ {
					if !column.Vec.Valid[rowIdx] {
						continue
					}
					val := staticFromColumnVector(target.intrinsic, column.Vec, rowIdx)
					if callback(val) {
						stopped = true
						return true, nil
					}
				}
				return false, nil
			}
			for _, attrEntry := range column.Attrs {
				if callback(staticFromAttributeEntry(attrEntry)) {
					stopped = true
					return true, nil
				}
			}
			return false, nil
		})
		if err != nil || stopped {
			return err
		}
	}
	return nil
}

type tagNameKey struct {
	name  string
	scope traceql.AttributeScope
}

type tagTarget struct {
	table     int
	isColumn  bool
	column    int
	intrinsic traceql.Intrinsic
	key       string
}

func resolveTagTargets(attribute traceql.Attribute) []tagTarget {
	if attribute.Intrinsic != traceql.IntrinsicNone {
		colSpec, ok := intrinsicTagCols[attribute.Intrinsic]
		if !ok {
			return nil
		}
		return []tagTarget{{table: colSpec.table, isColumn: true, column: colSpec.column, intrinsic: attribute.Intrinsic}}
	}
	if attribute.Name == "" {
		return nil
	}
	if colSpec, ok := nonTraceQLTagCols[attribute.Name]; ok && attribute.Scope == traceql.AttributeScopeNone {
		return []tagTarget{{table: colSpec.table, isColumn: true, column: colSpec.column}}
	}
	if attribute.Scope == traceql.AttributeScopeResource && attribute.Name == vparquet5.LabelServiceName {
		return []tagTarget{{table: cgtrace.TResources, isColumn: true, column: cgtrace.ResServiceName}}
	}
	if ref, ok := scopedAttributeRef(attribute); ok {
		return []tagTarget{{table: ref.Table, key: ref.Key}}
	}
	// Unscoped attribute: collect across all entity tables (+ resources.service_name when service.name).
	var targets []tagTarget
	if attribute.Name == vparquet5.LabelServiceName {
		targets = append(targets, tagTarget{table: cgtrace.TResources, isColumn: true, column: cgtrace.ResServiceName})
	}
	for _, entry := range entityTagTables {
		if entry.table == cgtrace.TResources && attribute.Name == vparquet5.LabelServiceName {
			continue
		}
		targets = append(targets, tagTarget{table: entry.table, key: attribute.Name})
	}
	return targets
}

// buildGroupsFilter lowers ConditionGroups (OR of AND-groups) into table-scoped LogicalNodes.
// InsertScopeLifts aligns child tables to ProjectNode.Table automatically.
func buildGroupsFilter(groups [][]traceql.Condition) (LogicalNode, bool, error) {
	var groupNodes []LogicalNode
	for _, group := range groups {
		var children []LogicalNode
		for _, condition := range group {
			if condition.Op == traceql.OpNone {
				continue
			}
			node, ok, err := conditionToFullLogical(condition)
			if err != nil {
				return nil, false, err
			}
			if !ok {
				// Unsupported / mingled condition -> fall back to unfiltered (matches vparquet5).
				return nil, false, nil
			}
			children = append(children, node)
		}
		if len(children) == 0 {
			return nil, false, nil
		}
		if len(children) == 1 {
			groupNodes = append(groupNodes, children[0])
		} else {
			groupNodes = append(groupNodes, CombineNode{Op: OpAnd, Kids: children})
		}
	}
	if len(groupNodes) == 0 {
		return nil, false, nil
	}
	if len(groupNodes) == 1 {
		return groupNodes[0], true, nil
	}
	return CombineNode{Op: OpOr, Kids: groupNodes}, true, nil
}

// conditionToFullLogical lowers a single TraceQL Condition to a LogicalNode on its entity table.
func conditionToFullLogical(condition traceql.Condition) (LogicalNode, bool, error) {
	if condition.Attribute.Intrinsic != traceql.IntrinsicNone {
		if condition.Attribute.Intrinsic == traceql.IntrinsicParentID {
			pred, err := wrapBytesPred(condition.Op, condition.Operands, true)
			if err != nil {
				return nil, false, err
			}
			return DerivedParentIDFilterNode{Pred: pred}, true, nil
		}
		colSpec, ok := intrinsicTagCols[condition.Attribute.Intrinsic]
		if !ok {
			return nil, false, nil
		}
		if condition.Op == traceql.OpNotExists {
			return ColumnFilterNode{Table: colSpec.table, Col: colSpec.column, KeepNull: true}, true, nil
		}
		var (
			pred Predicate
			err  error
		)
		switch condition.Attribute.Intrinsic {
		case traceql.IntrinsicSpanID, traceql.IntrinsicLinkSpanID:
			pred, err = wrapBytesPred(condition.Op, condition.Operands, true)
		case traceql.IntrinsicTraceID, traceql.IntrinsicLinkTraceID:
			pred, err = wrapBytesPred(condition.Op, condition.Operands, false)
		case traceql.IntrinsicDuration, traceql.IntrinsicTraceDuration, traceql.IntrinsicEventTimeSinceStart:
			pred, err = wrapDurationPred(condition.Op, condition.Operands)
		case traceql.IntrinsicStatus, traceql.IntrinsicKind, traceql.IntrinsicSpanStartTime,
			traceql.IntrinsicNestedSetLeft, traceql.IntrinsicNestedSetRight, traceql.IntrinsicNestedSetParent:
			pred, err = wrapIntPred(condition.Op, condition.Operands)
		default:
			pred, err = wrapStrPred(condition.Op, condition.Operands)
		}
		if err != nil {
			return nil, false, err
		}
		return ColumnFilterNode{Table: colSpec.table, Col: colSpec.column, Pred: pred}, true, nil
	}

	if condition.Attribute.Scope == traceql.AttributeScopeResource && condition.Attribute.Name == vparquet5.LabelServiceName {
		if condition.Op == traceql.OpNotExists {
			return ColumnFilterNode{Table: cgtrace.TResources, Col: cgtrace.ResServiceName, KeepNull: true}, true, nil
		}
		pred, err := NewTraceQLPredicate(condition.Op, condition.Operands)
		if err != nil {
			return nil, false, err
		}
		return ColumnFilterNode{Table: cgtrace.TResources, Col: cgtrace.ResServiceName, Pred: pred}, true, nil
	}

	if ref, ok := scopedAttributeRef(condition.Attribute); ok {
		if condition.Op == traceql.OpNotExists {
			return KeyMajorFilterNode{Table: ref.Table, Key: ref.Key, NotExists: true}, true, nil
		}
		pred, err := NewTraceQLPredicate(condition.Op, condition.Operands)
		if err != nil {
			return nil, false, err
		}
		return KeyMajorFilterNode{Table: ref.Table, Key: ref.Key, Pred: pred}, true, nil
	}

	// Unscoped filter conditions fall back to unfiltered (matches vparquet5 contract).
	return nil, false, nil
}

// scanRowMajorTagNames loads the row-major attrs table for entityTable at pages whose row-zone
// overlaps owners, emitting each distinct attribute key found on those owners.
func scanRowMajorTagNames(ctx context.Context, request *cg.Request, entityTable int, scope traceql.AttributeScope, owners []uint32, emit func(string, traceql.AttributeScope) bool) (bool, error) {
	if len(owners) == 0 {
		return false, nil
	}
	kmSection, ok := tableToKeyMajorSection(entityTable)
	if !ok {
		return false, nil
	}
	attrsTable := cgtrace.AttrsTable(kmSection)
	if request.Rows(attrsTable) == 0 {
		return false, nil
	}
	rowCol, err := request.Column(attrsTable, cg.AtRow)
	if err != nil {
		return false, err
	}
	ownerSet := make(map[uint32]struct{}, len(owners))
	for _, ownerRow := range owners {
		ownerSet[ownerRow] = struct{}{}
	}
	intervals := rowCol.PageIntervals(func(pageIdx int) bool {
		if rowCol.AllNull(pageIdx) {
			return false
		}
		zone := rowCol.Zone(pageIdx)
		if zone.Kind != cg.ZoneInt {
			return true
		}
		minOwner, maxOwner := owners[0], owners[len(owners)-1]
		return int64(maxOwner) >= zone.Min && int64(minOwner) <= zone.Max
	})
	if len(intervals) == 0 {
		return false, nil
	}
	if err := request.LoadRows(ctx, []cg.RowSel{{T: attrsTable, Cols: []int{cg.AtRow, cg.AtKey}, Ivs: intervals}}); err != nil {
		return false, err
	}
	keyCol, err := request.Column(attrsTable, cg.AtKey)
	if err != nil {
		return false, err
	}
	for _, interval := range intervals {
		for row := interval.Lo; row < interval.Hi; row++ {
			ownerRow, ok, err := rowCol.Int(row)
			if err != nil {
				return false, err
			}
			if !ok {
				continue
			}
			if _, alive := ownerSet[uint32(ownerRow)]; !alive {
				continue
			}
			keyBytes, ok, err := keyCol.Bytes(row)
			if err != nil {
				return false, err
			}
			if ok && emit(string(keyBytes), scope) {
				return true, nil
			}
		}
	}
	return false, nil
}

func specialTagNames(footer *cg.Footer, scope traceql.AttributeScope, emit func(string, traceql.AttributeScope) bool) {
	if (scope == traceql.AttributeScopeNone || scope == traceql.AttributeScopeResource) && footer.Rows[cgtrace.TResources] > 0 {
		emit(vparquet5.LabelServiceName, traceql.AttributeScopeResource)
	}
}

func staticFromColumnVector(intrinsic traceql.Intrinsic, vec *ColumnVector, rowIdx int) traceql.Static {
	switch intrinsic {
	case traceql.IntrinsicStatus:
		return traceql.NewStaticStatus(otlpStatusToTraceqlStatus(uint64(vec.Ints[rowIdx])))
	case traceql.IntrinsicKind:
		return traceql.NewStaticKind(otlpKindToTraceqlKind(uint64(vec.Ints[rowIdx])))
	case traceql.IntrinsicDuration, traceql.IntrinsicTraceDuration, traceql.IntrinsicEventTimeSinceStart:
		return traceql.NewStaticDuration(time.Duration(vec.Ints[rowIdx]))
	case traceql.IntrinsicSpanID, traceql.IntrinsicParentID, traceql.IntrinsicTraceID, traceql.IntrinsicLinkTraceID, traceql.IntrinsicLinkSpanID:
		return traceql.NewStaticString(hex.EncodeToString(vec.Bytes[rowIdx]))
	}
	switch vec.Phys {
	case cg.PhysInt32, cg.PhysInt64:
		return traceql.NewStaticInt(int(vec.Ints[rowIdx]))
	case cg.PhysDouble:
		return traceql.NewStaticFloat(vec.Floats[rowIdx])
	case cg.PhysBool:
		return traceql.NewStaticBool(vec.Bools[rowIdx])
	case cg.PhysBytes:
		return traceql.NewStaticString(string(vec.Bytes[rowIdx]))
	default:
		return traceql.NewStaticNil()
	}
}

func staticFromAttributeEntry(entry AttributeEntry) traceql.Static {
	switch entry.VType {
	case cg.VTStr, cg.VTStrArr:
		return traceql.NewStaticString(string(entry.Bytes))
	case cg.VTInt, cg.VTIntArr:
		return traceql.NewStaticInt(int(entry.Int))
	case cg.VTDouble, cg.VTDoubleArr:
		return traceql.NewStaticFloat(entry.Float)
	case cg.VTBool, cg.VTBoolArr:
		return traceql.NewStaticBool(entry.Bool)
	default:
		if len(entry.Bytes) > 0 {
			return traceql.NewStaticString(string(entry.Bytes))
		}
		return traceql.NewStaticNil()
	}
}
