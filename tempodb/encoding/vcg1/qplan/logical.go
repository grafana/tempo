// Package qplan implements a Logical/Physical Query Plan tree and rule-based optimizer
// for Tempo's vCG1 tracing blocks (on top of cgfile and cgtrace).
//
// Separation of concerns:
//   - Logical Plan (logical.go, rules.go): footer-agnostic query tree + pure logical rewrite rules
//     (NotExists lowering, Combine flattening, Empty propagation, scan deduplication, Carry shortcut,
//     selectivity ordering).
//   - Physical Plan (physical.go, physical_rules.go): binds a logical plan to a specific
//     *cgfile.Footer, applies physical optimization rules (missing-key pruning, zone-map pruning,
//     empty simplification, wave I/O coalescing), and executes it into a columnar *Batch.
package qplan

import (
	"fmt"
	"strings"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
)

// CombineOp is a boolean set combinator over sorted child row-ID sets.
type CombineOp uint8

const (
	OpAnd CombineOp = iota
	OpOr
	OpDifference // Kids[0] \ Kids[1] (set difference for NotExists / null checks)
)

func (op CombineOp) String() string {
	switch op {
	case OpAnd:
		return "AND"
	case OpOr:
		return "OR"
	default:
		return "DIFF"
	}
}

// Predicate tests scalar values and optional footer zones during physical binding & execution.
type Predicate interface {
	String() string
	MatchZone(z cg.Zone) bool
	MatchInt(v int64) bool
	MatchBytes(v []byte) bool
	MatchDouble(v float64) bool
	MatchBool(v bool) bool
}

// LogicalNode is a node in the footer-agnostic logical query plan tree.
type LogicalNode interface {
	Children() []LogicalNode
	WithChildren(children []LogicalNode) LogicalNode
	String() string
}

// EmptyNode represents an empty row set (0 matching rows).
type EmptyNode struct{}

func (EmptyNode) Children() []LogicalNode                  { return nil }
func (e EmptyNode) WithChildren([]LogicalNode) LogicalNode { return e }
func (EmptyNode) String() string                           { return "Empty" }

// ScanAllNode yields every row of Table within the active window.
type ScanAllNode struct {
	Table int
}

func (ScanAllNode) Children() []LogicalNode                  { return nil }
func (n ScanAllNode) WithChildren([]LogicalNode) LogicalNode { return n }
func (n ScanAllNode) String() string                         { return fmt.Sprintf("ScanAll(%s)", cgtrace.TableName(n.Table)) }

// ColumnFilterNode filters a structured column (Table, Col) using Pred.
// When KeepNull is true, rows where the column is null are matched (e.g. OpNotExists / = nil).
type ColumnFilterNode struct {
	Table    int
	Col      int
	Pred     Predicate
	KeepNull bool
}

func (ColumnFilterNode) Children() []LogicalNode                  { return nil }
func (n ColumnFilterNode) WithChildren([]LogicalNode) LogicalNode { return n }
func (n ColumnFilterNode) String() string {
	name := colLabel(n.Table, n.Col)
	if n.KeepNull {
		return fmt.Sprintf("ColumnFilter(%s, IS NULL)", name)
	}
	if n.Pred == nil {
		return fmt.Sprintf("ColumnFilter(%s, EXISTS)", name)
	}
	return fmt.Sprintf("ColumnFilter(%s, %s)", name, n.Pred)
}

// KeyMajorFilterNode filters a key-major semi-structured attribute on entity Table
// (resources, scopes, spans, events, or links).
// When NotExists is true, RewriteNotExists lowers it into Combine(DIFF, ScanAll(Table), KeyMajorFilter).
// When UseCarry is true (set by EnableCarryShortcut), execution emits the carried span row IDs
// directly instead of the attribute owner's row IDs.
type KeyMajorFilterNode struct {
	Table     int
	Key       string
	VTypes    []uint8 // empty = all value types
	Pred      Predicate
	NotExists bool
	UseCarry  bool
}

func (KeyMajorFilterNode) Children() []LogicalNode                  { return nil }
func (n KeyMajorFilterNode) WithChildren([]LogicalNode) LogicalNode { return n }
func (n KeyMajorFilterNode) String() string {
	name := attrLabel(n.Table, n.Key)
	carry := ""
	if n.UseCarry {
		carry = ", carry->spans"
	}
	if n.NotExists {
		return fmt.Sprintf("KeyMajorFilter(%s, NOT EXISTS%s)", name, carry)
	}
	if n.Pred == nil {
		return fmt.Sprintf("KeyMajorFilter(%s, EXISTS%s)", name, carry)
	}
	return fmt.Sprintf("KeyMajorFilter(%s, %s%s)", name, n.Pred, carry)
}

// CombineNode intersects (OpAnd), unions (OpOr), or subtracts (OpDifference) sorted child row-ID sets.
type CombineNode struct {
	Op   CombineOp
	Kids []LogicalNode
}

func (n CombineNode) Children() []LogicalNode { return n.Kids }
func (n CombineNode) WithChildren(children []LogicalNode) LogicalNode {
	n.Kids = children
	return n
}
func (n CombineNode) String() string { return fmt.Sprintf("Combine(%s)", n.Op) }

// ScopeLiftNode maps row IDs between any two tables in the tracing hierarchy
// (traces <-> resources <-> scopes <-> spans <-> events/links).
type ScopeLiftNode struct {
	FromTable int
	ToTable   int
	Child     LogicalNode
}

func (n ScopeLiftNode) Children() []LogicalNode { return []LogicalNode{n.Child} }
func (n ScopeLiftNode) WithChildren(children []LogicalNode) LogicalNode {
	if len(children) > 0 {
		n.Child = children[0]
	}
	return n
}

func (n ScopeLiftNode) String() string {
	return fmt.Sprintf("ScopeLift(%s -> %s)", cgtrace.TableName(n.FromTable), cgtrace.TableName(n.ToTable))
}

// RowListNode yields a pre-computed sorted selection vector of row IDs (0 Wave 1 I/O).
// Used by Pass 2 projection over the surviving rows from an outer EngineCallback.
type RowListNode struct {
	Table int
	Rows  []uint32
}

func (RowListNode) Children() []LogicalNode                  { return nil }
func (n RowListNode) WithChildren([]LogicalNode) LogicalNode { return n }
func (n RowListNode) String() string {
	return fmt.Sprintf("RowList(%s, rows=%d)", cgtrace.TableName(n.Table), len(n.Rows))
}

// TraceTimeFilterNode filters TTraces rows overlapping [StartNanos, EndNanos]
// (TrStart <= EndNanos && TrStart + TrDuration >= StartNanos).
type TraceTimeFilterNode struct {
	StartNanos uint64
	EndNanos   uint64
}

func (TraceTimeFilterNode) Children() []LogicalNode                  { return nil }
func (n TraceTimeFilterNode) WithChildren([]LogicalNode) LogicalNode { return n }
func (n TraceTimeFilterNode) String() string {
	return fmt.Sprintf("TraceTimeFilter([%d, %d])", n.StartNanos, n.EndNanos)
}

// DerivedParentIDFilterNode filters TSpans rows by their effective 8-byte parent span ID
// (SpParentSpanID when non-null, otherwise derived from nestedSetParent).
type DerivedParentIDFilterNode struct {
	Pred Predicate
}

func (DerivedParentIDFilterNode) Children() []LogicalNode                  { return nil }
func (n DerivedParentIDFilterNode) WithChildren([]LogicalNode) LogicalNode { return n }
func (n DerivedParentIDFilterNode) String() string {
	return fmt.Sprintf("DerivedParentIDFilter(%s)", n.Pred)
}

// ProjectNode materializes uniform output Columns (Items) for the surviving row IDs of Child.
// Each item's OutTag is passed verbatim into Batch.Columns[k].OutTag.
type ProjectNode struct {
	Table int           // table of Child's row IDs (0 defaults to cgtrace.TSpans)
	Items []ProjectItem // ordered output columns to materialize in Wave 2
	Child LogicalNode
}

func (n ProjectNode) Children() []LogicalNode { return []LogicalNode{n.Child} }
func (n ProjectNode) WithChildren(children []LogicalNode) LogicalNode {
	if len(children) > 0 {
		n.Child = children[0]
	}
	return n
}

func (n ProjectNode) String() string {
	names := make([]string, len(n.Items))
	for i, it := range n.Items {
		names[i] = it.describe()
	}
	return fmt.Sprintf("Project(%s)", strings.Join(names, ", "))
}

// Explain formats a LogicalNode tree as an indented multi-line string.
func Explain(node LogicalNode) string {
	var b strings.Builder
	explainIndent(&b, node, 0)
	return strings.TrimRight(b.String(), "\n")
}

func explainIndent(b *strings.Builder, node LogicalNode, depth int) {
	if node == nil {
		return
	}
	for i := 0; i < depth; i++ {
		b.WriteString("  ")
	}
	b.WriteString(node.String())
	b.WriteByte('\n')
	for _, ch := range node.Children() {
		explainIndent(b, ch, depth+1)
	}
}
