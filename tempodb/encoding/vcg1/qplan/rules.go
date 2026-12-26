package qplan

import (
	"fmt"
	"sort"

	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
)

// LogicalRule transforms a LogicalNode (applied bottom-up across the plan tree).
type LogicalRule func(LogicalNode) LogicalNode

// DefaultLogicalRules is the standard sequence of footer-agnostic logical optimizations.
var DefaultLogicalRules = []LogicalRule{
	RewriteNotExists,
	FlattenCombine,
	SimplifyEmpty,
	MergeAdjacentProjects,
	InsertScopeLifts,
	PullUpScopeLift,
	DeduplicateScans,
	EnableCarryShortcut,
	OrderBySelectivity,
}

// MergeAdjacentProjects collapses Project(P2, Project(P1, X)) into a single Project(P1 ∪ P2, X)
// when both projects target the same entity table and no callback sits between them
// (e.g., `{} | rate() by (resource.plan)` where Pass 1 and Pass 2 load in one coalesced fetch).
func MergeAdjacentProjects(node LogicalNode) LogicalNode {
	outer, ok := node.(ProjectNode)
	if !ok {
		return node
	}
	inner, ok := outer.Child.(ProjectNode)
	if !ok {
		return node
	}
	outerTable := outer.Table
	if outerTable == 0 {
		outerTable = cgtrace.TSpans
	}
	innerTable := inner.Table
	if innerTable == 0 {
		innerTable = cgtrace.TSpans
	}
	if outerTable != innerTable {
		return node
	}
	type itemKey struct {
		desc   string
		outTag string
	}
	merged := make([]ProjectItem, 0, len(inner.Items)+len(outer.Items))
	seen := make(map[itemKey]struct{}, len(inner.Items)+len(outer.Items))
	for _, item := range inner.Items {
		key := itemKey{desc: item.describe(), outTag: fmt.Sprintf("%#v", item.OutTag)}
		seen[key] = struct{}{}
		merged = append(merged, item)
	}
	for _, item := range outer.Items {
		key := itemKey{desc: item.describe(), outTag: fmt.Sprintf("%#v", item.OutTag)}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		merged = append(merged, item)
	}
	return ProjectNode{
		Table: outerTable,
		Items: merged,
		Child: inner.Child,
	}
}

// nodeTable returns the entity table whose row IDs node produces, or -1 if mixed/empty.
func nodeTable(node LogicalNode) int {
	switch n := node.(type) {
	case ScanAllNode:
		return n.Table
	case RowListNode:
		return n.Table
	case ColumnFilterNode:
		return n.Table
	case KeyMajorFilterNode:
		if n.UseCarry {
			return cgtrace.TSpans
		}
		return n.Table
	case TraceTimeFilterNode:
		return cgtrace.TTraces
	case DerivedParentIDFilterNode:
		return cgtrace.TSpans
	case ScopeLiftNode:
		return n.ToTable
	case ProjectNode:
		if n.Table == 0 {
			return cgtrace.TSpans
		}
		return n.Table
	case CombineNode:
		tbl := -1
		for _, ch := range n.Kids {
			if _, isEmpty := ch.(EmptyNode); isEmpty {
				continue
			}
			ct := nodeTable(ch)
			if ct < 0 {
				return -1 // child has mixed tables; must recurse in alignToTable
			}
			if tbl < 0 {
				tbl = ct
			} else if tbl != ct {
				return -1 // mixed child tables; aligned by enclosing ProjectNode/ScopeLiftNode
			}
		}
		return tbl
	default:
		return -1
	}
}

// InsertScopeLifts aligns child tables to their parent's target table by inserting
// ScopeLiftNode automatically wherever a child's home table differs from the target table.
// This lets query builders emit pure home-table predicates without manual lift(...) calls.
func InsertScopeLifts(node LogicalNode) LogicalNode {
	switch n := node.(type) {
	case ProjectNode:
		target := n.Table
		if target == 0 {
			target = cgtrace.TSpans
		}
		n.Child = alignToTable(n.Child, target)
		return n
	case ScopeLiftNode:
		if ct := nodeTable(n.Child); ct >= 0 && ct == n.ToTable {
			return n.Child
		}
		n.Child = alignToTable(n.Child, n.FromTable)
		return n
	}
	return node
}

func alignToTable(node LogicalNode, target int) LogicalNode {
	if node == nil {
		return nil
	}
	if _, isEmpty := node.(EmptyNode); isEmpty {
		return node
	}
	if ct := nodeTable(node); ct >= 0 {
		if ct == target {
			return node
		}
		return ScopeLiftNode{FromTable: ct, ToTable: target, Child: node}
	}
	// Mixed-table CombineNode: align each child to target recursively.
	if comb, ok := node.(CombineNode); ok {
		kids := make([]LogicalNode, len(comb.Kids))
		for i, ch := range comb.Kids {
			kids[i] = alignToTable(ch, target)
		}
		comb.Kids = kids
		return comb
	}
	return node
}

// RewriteNotExists lowers KeyMajorFilterNode{NotExists: true} into
// Combine(DIFF, ScanAll(Table), KeyMajorFilterNode{NotExists: false}) so absent-key
// queries reuse the exact same scan + set-difference operators without special-case code.
func RewriteNotExists(node LogicalNode) LogicalNode {
	km, ok := node.(KeyMajorFilterNode)
	if !ok || !km.NotExists {
		return node
	}
	present := km
	present.NotExists = false
	present.Pred = nil
	return CombineNode{
		Op: OpDifference,
		Kids: []LogicalNode{
			ScanAllNode{Table: km.Table},
			present,
		},
	}
}

// PullUpScopeLift merges sibling ScopeLiftNodes with identical (FromTable, ToTable) under an
// OpAnd CombineNode into a single ScopeLiftNode(Combine(AND, ...)) so parent-to-child lifting
// runs once instead of once per predicate.
func PullUpScopeLift(node LogicalNode) LogicalNode {
	comb, ok := node.(CombineNode)
	if !ok || comb.Op != OpAnd || len(comb.Kids) < 2 {
		return node
	}
	type pair struct{ from, to int }
	groups := map[pair][]LogicalNode{}
	var order []pair
	var other []LogicalNode
	for _, ch := range comb.Kids {
		if lift, ok := ch.(ScopeLiftNode); ok {
			// Leave carry-eligible single KeyMajorFilter leaves unmerged so EnableCarryShortcut fires.
			if km, isKM := lift.Child.(KeyMajorFilterNode); isKM && lift.ToTable == cgtrace.TSpans && km.Table == lift.FromTable {
				other = append(other, ch)
				continue
			}
			p := pair{lift.FromTable, lift.ToTable}
			if _, seen := groups[p]; !seen {
				order = append(order, p)
			}
			groups[p] = append(groups[p], lift.Child)
			continue
		}
		other = append(other, ch)
	}
	merged := false
	for _, p := range order {
		if len(groups[p]) > 1 {
			merged = true
			other = append(other, ScopeLiftNode{
				FromTable: p.from,
				ToTable:   p.to,
				Child:     CombineNode{Op: OpAnd, Kids: groups[p]},
			})
		} else {
			other = append(other, ScopeLiftNode{FromTable: p.from, ToTable: p.to, Child: groups[p][0]})
		}
	}
	if !merged {
		return node
	}
	if len(other) == 1 {
		return other[0]
	}
	return CombineNode{Op: OpAnd, Kids: other}
}

// Optimize applies rules in order (bottom-up per rule) to root.
func Optimize(root LogicalNode, rules ...LogicalRule) LogicalNode {
	if len(rules) == 0 {
		rules = DefaultLogicalRules
	}
	cur := root
	for _, rule := range rules {
		cur = rewriteBottomUp(cur, rule)
	}
	return cur
}

func rewriteBottomUp(node LogicalNode, rule LogicalRule) LogicalNode {
	if node == nil {
		return nil
	}
	kids := node.Children()
	if len(kids) > 0 {
		next := make([]LogicalNode, len(kids))
		for i, ch := range kids {
			next[i] = rewriteBottomUp(ch, rule)
		}
		node = node.WithChildren(next)
	}
	return rule(node)
}

// FlattenCombine merges nested CombineNodes with the same Op: AND(AND(a,b), c) -> AND(a,b,c).
func FlattenCombine(node LogicalNode) LogicalNode {
	comb, ok := node.(CombineNode)
	if !ok || comb.Op == OpDifference {
		return node
	}
	flat := make([]LogicalNode, 0, len(comb.Kids))
	changed := false
	for _, ch := range comb.Kids {
		if inner, ok := ch.(CombineNode); ok && inner.Op == comb.Op {
			flat = append(flat, inner.Kids...)
			changed = true
		} else {
			flat = append(flat, ch)
		}
	}
	if !changed {
		return node
	}
	return CombineNode{Op: comb.Op, Kids: flat}
}

// SimplifyEmpty propagates EmptyNode bottom-up and collapses 0- or 1-child CombineNodes.
func SimplifyEmpty(node LogicalNode) LogicalNode {
	switch n := node.(type) {
	case CombineNode:
		if len(n.Kids) == 0 {
			return EmptyNode{}
		}
		if n.Op == OpDifference {
			if len(n.Kids) < 2 {
				return n.Kids[0]
			}
			if _, leftEmpty := n.Kids[0].(EmptyNode); leftEmpty {
				return EmptyNode{}
			}
			if _, rightEmpty := n.Kids[1].(EmptyNode); rightEmpty {
				return n.Kids[0]
			}
			return n
		}
		if n.Op == OpAnd {
			for _, ch := range n.Kids {
				if _, isEmpty := ch.(EmptyNode); isEmpty {
					return EmptyNode{}
				}
			}
		} else {
			nonEmpty := make([]LogicalNode, 0, len(n.Kids))
			for _, ch := range n.Kids {
				if _, isEmpty := ch.(EmptyNode); !isEmpty {
					nonEmpty = append(nonEmpty, ch)
				}
			}
			if len(nonEmpty) == 0 {
				return EmptyNode{}
			}
			n.Kids = nonEmpty
		}
		if len(n.Kids) == 1 {
			return n.Kids[0]
		}
		return n
	case ScopeLiftNode:
		if _, isEmpty := n.Child.(EmptyNode); isEmpty {
			return EmptyNode{}
		}
	case ProjectNode:
		if _, isEmpty := n.Child.(EmptyNode); isEmpty {
			return EmptyNode{}
		}
	}
	return node
}

// dedupSignature returns a canonical structural key for DeduplicateScans that includes fields
// omitted from human-readable Explain output (such as KeyMajorFilterNode.VTypes).
func dedupSignature(node LogicalNode) string {
	sig := node.String()
	if km, ok := node.(KeyMajorFilterNode); ok && len(km.VTypes) > 0 {
		sig += fmt.Sprintf("[vtypes=%v]", km.VTypes)
	}
	kids := node.Children()
	if len(kids) == 0 {
		return sig
	}
	for _, ch := range kids {
		sig += "(" + dedupSignature(ch) + ")"
	}
	return sig
}

// DeduplicateScans drops identical sibling leaves under a CombineNode.
func DeduplicateScans(node LogicalNode) LogicalNode {
	comb, ok := node.(CombineNode)
	if !ok || comb.Op == OpDifference || len(comb.Kids) < 2 {
		return node
	}
	seen := make(map[string]struct{}, len(comb.Kids))
	out := make([]LogicalNode, 0, len(comb.Kids))
	for _, ch := range comb.Kids {
		sig := dedupSignature(ch)
		if _, dup := seen[sig]; dup {
			continue
		}
		seen[sig] = struct{}{}
		out = append(out, ch)
	}
	if len(out) == len(comb.Kids) {
		return node
	}
	if len(out) == 1 {
		return out[0]
	}
	return CombineNode{Op: comb.Op, Kids: out}
}

// EnableCarryShortcut replaces ScopeLift(table -> spans, KeyMajorFilter{Table}) with
// KeyMajorFilter{UseCarry: true} for tables whose key-major runs carry span row IDs
// (resources, scopes, events, links), avoiding reads on intermediate offset columns.
func EnableCarryShortcut(node LogicalNode) LogicalNode {
	lift, ok := node.(ScopeLiftNode)
	if !ok || lift.ToTable != cgtrace.TSpans {
		return node
	}
	if lift.FromTable == lift.ToTable {
		return lift.Child
	}
	km, ok := lift.Child.(KeyMajorFilterNode)
	if !ok || km.Table != lift.FromTable {
		return node
	}
	if km.Table == cgtrace.TResources || km.Table == cgtrace.TScopes || km.Table == cgtrace.TEvents || km.Table == cgtrace.TLinks {
		km.UseCarry = true
		return km
	}
	return node
}

// OrderBySelectivity sorts OpAnd children cheapest / most-selective first so short-circuiting
// and intersection minimize CPU work.
func OrderBySelectivity(node LogicalNode) LogicalNode {
	comb, ok := node.(CombineNode)
	if !ok || comb.Op != OpAnd || len(comb.Kids) < 2 {
		return node
	}
	kids := append([]LogicalNode(nil), comb.Kids...)
	sort.SliceStable(kids, func(i, j int) bool {
		return selectivityRank(kids[i]) < selectivityRank(kids[j])
	})
	return CombineNode{Op: comb.Op, Kids: kids}
}

func selectivityRank(n LogicalNode) int {
	switch n.(type) {
	case EmptyNode:
		return 0
	case KeyMajorFilterNode:
		return 1
	case ColumnFilterNode:
		return 2
	case ScopeLiftNode:
		return 3
	case CombineNode:
		return 4
	case ScanAllNode:
		return 5
	default:
		return 6
	}
}
