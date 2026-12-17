package qplan

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/grafana/tempo/v3/pkg/traceql"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
)

// PhysicalNode is a footer-bound, executable plan node.
type PhysicalNode interface {
	collectIO(pages *[]cg.PageSel, runs *[]cg.RunRef)
	eval(ctx context.Context, req *cg.Request) ([]uint32, error)
	describe() string
	children() []PhysicalNode
	withChildren(kids []PhysicalNode) PhysicalNode
}

// ExplainPhysical formats a bound PhysicalNode tree as an indented multi-line string.
func ExplainPhysical(node PhysicalNode) string {
	var b strings.Builder
	explainPhysIndent(&b, node, 0)
	return strings.TrimRight(b.String(), "\n")
}

func explainPhysIndent(b *strings.Builder, node PhysicalNode, depth int) {
	if node == nil {
		return
	}
	for i := 0; i < depth; i++ {
		b.WriteString("  ")
	}
	b.WriteString(node.describe())
	b.WriteByte('\n')
	for _, ch := range node.children() {
		explainPhysIndent(b, ch, depth+1)
	}
}

// PhysicalEmpty yields 0 rows with 0 I/O.
type PhysicalEmpty struct{}

func (PhysicalEmpty) collectIO(*[]cg.PageSel, *[]cg.RunRef)               {}
func (PhysicalEmpty) eval(context.Context, *cg.Request) ([]uint32, error) { return nil, nil }
func (PhysicalEmpty) describe() string                                    { return "PhysicalEmpty" }
func (PhysicalEmpty) children() []PhysicalNode                            { return nil }
func (e PhysicalEmpty) withChildren([]PhysicalNode) PhysicalNode          { return e }

// PhysicalRowList yields a caller-supplied sorted row list with 0 Wave 1 I/O.
type PhysicalRowList struct {
	Rows []uint32
}

func (PhysicalRowList) collectIO(*[]cg.PageSel, *[]cg.RunRef)                 {}
func (n PhysicalRowList) eval(context.Context, *cg.Request) ([]uint32, error) { return n.Rows, nil }
func (n PhysicalRowList) describe() string {
	return fmt.Sprintf("PhysicalRowList(rows=%d)", len(n.Rows))
}
func (PhysicalRowList) children() []PhysicalNode                   { return nil }
func (n PhysicalRowList) withChildren([]PhysicalNode) PhysicalNode { return n }

// PhysicalScanAll yields all rows in [Lo, Hi).
type PhysicalScanAll struct {
	Interval cg.Interval
}

func (PhysicalScanAll) collectIO(*[]cg.PageSel, *[]cg.RunRef) {}
func (n PhysicalScanAll) describe() string {
	return fmt.Sprintf("PhysicalScanAll([%d,%d))", n.Interval.Lo, n.Interval.Hi)
}
func (PhysicalScanAll) children() []PhysicalNode                   { return nil }
func (n PhysicalScanAll) withChildren([]PhysicalNode) PhysicalNode { return n }
func (n PhysicalScanAll) eval(context.Context, *cg.Request) ([]uint32, error) {
	if n.Interval.Lo >= n.Interval.Hi {
		return nil, nil
	}
	out := make([]uint32, n.Interval.Hi-n.Interval.Lo)
	for i := range out {
		out[i] = n.Interval.Lo + uint32(i)
	}
	return out, nil
}

// PhysicalColumnScan scans only the zone-surviving Pages of structured column (Table, Col).
type PhysicalColumnScan struct {
	Table    int
	Col      int
	Pages    []int
	Interval cg.Interval
	Pred     Predicate
	KeepNull bool
}

func (n PhysicalColumnScan) describe() string {
	name := colLabel(n.Table, n.Col)
	if n.KeepNull {
		return fmt.Sprintf("PhysicalColumnScan(%s, pages=%d, IS NULL)", name, len(n.Pages))
	}
	if n.Pred == nil {
		return fmt.Sprintf("PhysicalColumnScan(%s, pages=%d, EXISTS)", name, len(n.Pages))
	}
	return fmt.Sprintf("PhysicalColumnScan(%s, pages=%d, %s)", name, len(n.Pages), n.Pred)
}
func (PhysicalColumnScan) children() []PhysicalNode                   { return nil }
func (n PhysicalColumnScan) withChildren([]PhysicalNode) PhysicalNode { return n }

func (n PhysicalColumnScan) collectIO(pages *[]cg.PageSel, _ *[]cg.RunRef) {
	if len(n.Pages) > 0 {
		*pages = append(*pages, cg.PageSel{T: n.Table, C: n.Col, Pages: n.Pages})
	}
}

func (n PhysicalColumnScan) eval(_ context.Context, req *cg.Request) ([]uint32, error) {
	col, err := req.Column(n.Table, n.Col)
	if err != nil {
		return nil, err
	}
	var out []uint32
	for _, pi := range n.Pages {
		vals := col.Values(pi)
		if vals == nil {
			continue
		}
		for i := 0; i < vals.N; i++ {
			row := vals.First + uint32(i)
			if row < n.Interval.Lo || row >= n.Interval.Hi {
				continue
			}
			isNull := vals.IsNull(i)
			if n.KeepNull {
				if isNull {
					out = append(out, row)
				}
				continue
			}
			if isNull {
				continue
			}
			if matchValue(vals, i, col.Dict(), n.Pred) {
				out = append(out, row)
			}
		}
	}
	return out, nil
}

// PhysicalKeyMajorScan scans key-major runs for (Table, Key).
type PhysicalKeyMajorScan struct {
	Table    int
	Key      string
	KeyFound bool
	Runs     []cg.RunRef
	Interval cg.Interval
	Pred     Predicate
	UseCarry bool
}

func (n PhysicalKeyMajorScan) describe() string {
	algo := "KeyMajorScan"
	if n.UseCarry {
		algo = "CarryJoin->spans"
	}
	pred := "EXISTS"
	if n.Pred != nil {
		pred = n.Pred.String()
	}
	return fmt.Sprintf("PhysicalKeyMajorScan(%s, runs=%d, algorithm=%s, %s)", attrLabel(n.Table, n.Key), len(n.Runs), algo, pred)
}
func (PhysicalKeyMajorScan) children() []PhysicalNode                   { return nil }
func (n PhysicalKeyMajorScan) withChildren([]PhysicalNode) PhysicalNode { return n }

func (n PhysicalKeyMajorScan) collectIO(_ *[]cg.PageSel, runs *[]cg.RunRef) {
	*runs = append(*runs, n.Runs...)
}

func (n PhysicalKeyMajorScan) eval(_ context.Context, req *cg.Request) ([]uint32, error) {
	var out []uint32
	for _, ref := range n.Runs {
		rd := req.Run(ref)
		if rd == nil {
			continue
		}
		for i, ownerRow := range rd.Rows {
			if ownerRow < n.Interval.Lo || ownerRow >= n.Interval.Hi {
				continue
			}
			if n.Pred != nil && rd.Vals != nil && !matchValue(rd.Vals, i, rd.Dict, n.Pred) {
				continue
			}
			if !n.UseCarry {
				out = append(out, ownerRow)
				continue
			}
			switch n.Table {
			case cgtrace.TResources, cgtrace.TScopes:
				if len(rd.Carry) >= 2 {
					firstSpan, spanCount := rd.Carry[0][i], rd.Carry[1][i]
					for s := uint32(0); s < spanCount; s++ {
						out = append(out, firstSpan+s)
					}
				}
			case cgtrace.TEvents, cgtrace.TLinks:
				if len(rd.Carry) >= 1 {
					out = append(out, rd.Carry[0][i])
				}
			}
		}
	}
	return sortUnique(out), nil
}

// PhysicalScopeLift maps row IDs between FromTable and ToTable using parent-offset columns.
type PhysicalScopeLift struct {
	FromTable  int
	ToTable    int
	RowRanges  [7]cg.Interval
	OffsetSels []cg.PageSel
	Child      PhysicalNode
}

func (n PhysicalScopeLift) describe() string {
	offs := make([]string, len(n.OffsetSels))
	for i, s := range n.OffsetSels {
		offs[i] = colLabel(s.T, s.C)
	}
	return fmt.Sprintf("PhysicalScopeLift(%s -> %s, algorithm=OffsetLiftJoin, offsets=[%s])", cgtrace.TableName(n.FromTable), cgtrace.TableName(n.ToTable), strings.Join(offs, ", "))
}
func (n PhysicalScopeLift) children() []PhysicalNode { return []PhysicalNode{n.Child} }
func (n PhysicalScopeLift) withChildren(kids []PhysicalNode) PhysicalNode {
	if len(kids) > 0 {
		n.Child = kids[0]
	}
	return n
}

// PhysicalFetch represents one coalesced parallel I/O read (column pages + key-major runs)
// over Child.
type PhysicalFetch struct {
	Pages     []cg.PageSel
	Runs      []cg.RunRef
	RunLabels []string // human-readable "<table.key>(<n>r)" summaries for ExplainPhysical
	Child     PhysicalNode
}

func (n PhysicalFetch) describe() string {
	cols := make([]string, len(n.Pages))
	for i, s := range n.Pages {
		cols[i] = fmt.Sprintf("%s(%dp)", colLabel(s.T, s.C), len(s.Pages))
	}
	return fmt.Sprintf("PhysicalFetch(cols=[%s], keyMajorRuns=[%s])", strings.Join(cols, ", "), strings.Join(n.RunLabels, ", "))
}
func (n PhysicalFetch) children() []PhysicalNode { return []PhysicalNode{n.Child} }
func (n PhysicalFetch) withChildren(kids []PhysicalNode) PhysicalNode {
	if len(kids) > 0 {
		n.Child = kids[0]
	}
	return n
}

func (n PhysicalFetch) collectIO(pages *[]cg.PageSel, runs *[]cg.RunRef) {
	*pages = append(*pages, n.Pages...)
	*runs = append(*runs, n.Runs...)
}

func (n PhysicalFetch) eval(ctx context.Context, req *cg.Request) ([]uint32, error) {
	return n.Child.eval(ctx, req)
}

func (n PhysicalScopeLift) collectIO(pages *[]cg.PageSel, runs *[]cg.RunRef) {
	n.Child.collectIO(pages, runs)
	*pages = append(*pages, n.OffsetSels...)
}

func (n PhysicalScopeLift) eval(ctx context.Context, req *cg.Request) ([]uint32, error) {
	srcRows, err := n.Child.eval(ctx, req)
	if err != nil || len(srcRows) == 0 {
		return nil, err
	}
	return liftRows(req, n.FromTable, n.ToTable, srcRows, n.RowRanges)
}

// liftSteps returns the ordered (parentTable, offsetCol, childTable) edges connecting fromTable
// and toTable in the tracing hierarchy (traces <-> resources <-> scopes <-> spans <-> events/links).
type liftEdge struct {
	parentTbl int
	offCol    int
	childTbl  int
	down      bool // true: parent -> child; false: child -> parent
}

func parentEdge(tbl int) (parentTbl, offCol int, ok bool) {
	switch tbl {
	case cgtrace.TResources:
		return cgtrace.TTraces, cgtrace.TrFirstResource, true
	case cgtrace.TScopes:
		return cgtrace.TResources, cgtrace.ResFirstScope, true
	case cgtrace.TSpans:
		return cgtrace.TScopes, cgtrace.ScFirstSpan, true
	case cgtrace.TEvents:
		return cgtrace.TSpans, cgtrace.SpFirstEvent, true
	case cgtrace.TLinks:
		return cgtrace.TSpans, cgtrace.SpFirstLink, true
	default:
		return 0, 0, false
	}
}

func liftPath(fromTable, toTable int) ([]liftEdge, error) {
	if fromTable == toTable {
		return nil, nil
	}
	// Direct 1-hop offset columns stored on traces and resources avoid traversing intermediate
	// tables (cutting 2/3 of offset-column I/O on spans <-> resources and spans <-> traces).
	switch {
	case fromTable == cgtrace.TTraces && toTable == cgtrace.TSpans:
		return []liftEdge{{parentTbl: cgtrace.TTraces, offCol: cgtrace.TrFirstSpan, childTbl: cgtrace.TSpans, down: true}}, nil
	case fromTable == cgtrace.TSpans && toTable == cgtrace.TTraces:
		return []liftEdge{{parentTbl: cgtrace.TTraces, offCol: cgtrace.TrFirstSpan, childTbl: cgtrace.TSpans, down: false}}, nil
	case fromTable == cgtrace.TResources && toTable == cgtrace.TSpans:
		return []liftEdge{{parentTbl: cgtrace.TResources, offCol: cgtrace.ResFirstSpan, childTbl: cgtrace.TSpans, down: true}}, nil
	case fromTable == cgtrace.TSpans && toTable == cgtrace.TResources:
		return []liftEdge{{parentTbl: cgtrace.TResources, offCol: cgtrace.ResFirstSpan, childTbl: cgtrace.TSpans, down: false}}, nil
	}
	// Compute ancestor chain from each table up to TTraces.
	anc := func(t int) []int {
		out := []int{t}
		for cur := t; cur != cgtrace.TTraces; {
			p, _, ok := parentEdge(cur)
			if !ok {
				return nil
			}
			out = append(out, p)
			cur = p
		}
		return out
	}
	aFrom := anc(fromTable)
	aTo := anc(toTable)
	if len(aFrom) == 0 || len(aTo) == 0 {
		return nil, fmt.Errorf("qplan: unsupported ScopeLift %d -> %d", fromTable, toTable)
	}
	// Find lowest common ancestor (LCA).
	toIdx := make(map[int]int, len(aTo))
	for i, t := range aTo {
		toIdx[t] = i
	}
	lcaFrom, lcaTo := -1, -1
	for i, t := range aFrom {
		if j, ok := toIdx[t]; ok {
			lcaFrom, lcaTo = i, j
			break
		}
	}
	var edges []liftEdge
	// Upward edges: fromTable -> LCA
	for i := 0; i < lcaFrom; i++ {
		child := aFrom[i]
		p, offCol, _ := parentEdge(child)
		edges = append(edges, liftEdge{parentTbl: p, offCol: offCol, childTbl: child, down: false})
	}
	// Downward edges: LCA -> toTable
	for j := lcaTo; j > 0; j-- {
		child := aTo[j-1]
		p, offCol, _ := parentEdge(child)
		edges = append(edges, liftEdge{parentTbl: p, offCol: offCol, childTbl: child, down: true})
	}
	return edges, nil
}

func liftRows(req *cg.Request, fromTable, toTable int, rows []uint32, rowRanges [7]cg.Interval) ([]uint32, error) {
	if fromTable == toTable || len(rows) == 0 {
		return rows, nil
	}
	edges, err := liftPath(fromTable, toTable)
	if err != nil {
		return nil, err
	}
	cur := rows
	for _, e := range edges {
		col, err := req.Column(e.parentTbl, e.offCol)
		if err != nil {
			return nil, err
		}
		parentRows := req.Rows(e.parentTbl)
		childRows := req.Rows(e.childTbl)
		if e.down {
			var next []uint32
			for _, r := range cur {
				lo, _, err := col.Int(r)
				if err != nil {
					return nil, err
				}
				hi := int64(childRows)
				if r+1 < parentRows {
					hi, _, err = col.Int(r + 1)
					if err != nil {
						return nil, err
					}
				}
				for c := uint32(lo); c < uint32(hi); c++ {
					next = append(next, c)
				}
			}
			cur = sortUnique(next)
		} else {
			// Upward lift scoped to parent window [pLo, pHi).
			pLo := rowRanges[e.parentTbl].Lo
			pHi := rowRanges[e.parentTbl].Hi
			if pHi == 0 || pHi > parentRows {
				pHi = parentRows
			}
			var next []uint32
			p := pLo
			for _, c := range cur {
				for p+1 < pHi {
					nxtFirst, _, err := col.Int(p + 1)
					if err != nil {
						return nil, err
					}
					if uint32(nxtFirst) > c {
						break
					}
					p++
				}
				if len(next) == 0 || next[len(next)-1] != p {
					next = append(next, p)
				}
			}
			cur = next
		}
		if len(cur) == 0 {
			return nil, nil
		}
	}
	return cur, nil
}

// PhysicalTraceTimeScan filters TTraces rows overlapping [StartNanos, EndNanos].
type PhysicalTraceTimeScan struct {
	StartNanos uint64
	EndNanos   uint64
	StartPages []int
	DurPages   []int
	Interval   cg.Interval
}

func (n PhysicalTraceTimeScan) describe() string {
	return fmt.Sprintf("PhysicalTraceTimeScan([%d,%d], startPages=%d, durPages=%d)", n.StartNanos, n.EndNanos, len(n.StartPages), len(n.DurPages))
}
func (PhysicalTraceTimeScan) children() []PhysicalNode                   { return nil }
func (n PhysicalTraceTimeScan) withChildren([]PhysicalNode) PhysicalNode { return n }

func (n PhysicalTraceTimeScan) collectIO(pages *[]cg.PageSel, _ *[]cg.RunRef) {
	if len(n.StartPages) > 0 {
		*pages = append(*pages, cg.PageSel{T: cgtrace.TTraces, C: cgtrace.TrStart, Pages: n.StartPages})
	}
	if n.StartNanos > 0 && len(n.DurPages) > 0 {
		*pages = append(*pages, cg.PageSel{T: cgtrace.TTraces, C: cgtrace.TrDuration, Pages: n.DurPages})
	}
}

func (n PhysicalTraceTimeScan) eval(_ context.Context, req *cg.Request) ([]uint32, error) {
	startCol, err := req.Column(cgtrace.TTraces, cgtrace.TrStart)
	if err != nil {
		return nil, err
	}
	var durCol *cg.Column
	if n.StartNanos > 0 {
		if durCol, err = req.Column(cgtrace.TTraces, cgtrace.TrDuration); err != nil {
			return nil, err
		}
	}
	var out []uint32
	for _, pi := range n.StartPages {
		vals := startCol.Values(pi)
		if vals == nil {
			continue
		}
		for i := 0; i < vals.N; i++ {
			r := vals.First + uint32(i)
			if r < n.Interval.Lo || r >= n.Interval.Hi || vals.IsNull(i) {
				continue
			}
			st := uint64(vals.Ints[i])
			if n.EndNanos > 0 && st > n.EndNanos {
				continue
			}
			if n.StartNanos > 0 {
				dur, _, err := durCol.Int(r)
				if err != nil {
					return nil, err
				}
				if st+uint64(dur) < n.StartNanos {
					continue
				}
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// PhysicalDerivedParentScan filters TSpans rows by their effective 8-byte parent span ID
// (stored SpParentSpanID when non-null, otherwise derived from nestedSetParent).
type PhysicalDerivedParentScan struct {
	Interval cg.Interval
	Pages    []int
	Pred     Predicate
}

func (n PhysicalDerivedParentScan) describe() string {
	return fmt.Sprintf("PhysicalDerivedParentScan(pages=%d, %s)", len(n.Pages), n.Pred)
}
func (PhysicalDerivedParentScan) children() []PhysicalNode                   { return nil }
func (n PhysicalDerivedParentScan) withChildren([]PhysicalNode) PhysicalNode { return n }

func (n PhysicalDerivedParentScan) collectIO(pages *[]cg.PageSel, _ *[]cg.RunRef) {
	if len(n.Pages) > 0 {
		*pages = append(*pages, cg.PageSel{T: cgtrace.TSpans, C: cgtrace.SpParentSpanID, Pages: n.Pages})
	}
}

func (n PhysicalDerivedParentScan) eval(ctx context.Context, req *cg.Request) ([]uint32, error) {
	if n.Interval.Lo >= n.Interval.Hi {
		return nil, nil
	}
	rows := make([]uint32, n.Interval.Hi-n.Interval.Lo)
	for i := range rows {
		rows[i] = n.Interval.Lo + uint32(i)
	}
	vec, err := materializeDerivedParentID(ctx, req, rows)
	if err != nil {
		return nil, err
	}
	var out []uint32
	for i, r := range rows {
		if n.Pred == nil || n.Pred.MatchBytes(vec.Bytes[i]) {
			out = append(out, r)
		}
	}
	return out, nil
}

// PhysicalProject executes Child to obtain surviving row IDs of Table, then loads
// and materializes Items into uniform Batch.Columns (0 I/O when 0 rows match).
type PhysicalProject struct {
	Table     int
	RowRanges [7]cg.Interval
	Items     []ProjectItem
	AttrRuns  map[AttributeRef][]cg.RunRef
	Child     PhysicalNode
}

func (n PhysicalProject) describe() string {
	parts := make([]string, len(n.Items))
	for i, it := range n.Items {
		if it.Kind == SourceAttribute {
			parts[i] = fmt.Sprintf("%s(%d runs)", it.describe(), len(n.AttrRuns[AttributeRef{Table: it.Table, Key: it.Key}]))
		} else {
			parts[i] = it.describe()
		}
	}
	return fmt.Sprintf("PhysicalProject([%s])", strings.Join(parts, ", "))
}
func (n PhysicalProject) children() []PhysicalNode { return []PhysicalNode{n.Child} }
func (n PhysicalProject) withChildren(kids []PhysicalNode) PhysicalNode {
	if len(kids) > 0 {
		n.Child = kids[0]
	}
	return n
}

func (n PhysicalProject) collectIO(pages *[]cg.PageSel, runs *[]cg.RunRef) {
	n.Child.collectIO(pages, runs)
}

func (n PhysicalProject) eval(ctx context.Context, req *cg.Request) ([]uint32, error) {
	return n.Child.eval(ctx, req)
}

// rowsToIntervals collapses sorted row IDs into contiguous half-open [Lo, Hi) intervals.
func rowsToIntervals(rows []uint32) []cg.Interval {
	if len(rows) == 0 {
		return nil
	}
	ivs := make([]cg.Interval, 0, 16)
	lo, hi := rows[0], rows[0]+1
	for _, r := range rows[1:] {
		if r == hi {
			hi++
			continue
		}
		if r < hi {
			continue
		}
		ivs = append(ivs, cg.Interval{Lo: lo, Hi: hi})
		lo, hi = r, r+1
	}
	ivs = append(ivs, cg.Interval{Lo: lo, Hi: hi})
	return ivs
}

// PhysicalCombine intersects (OpAnd) or unions (OpOr) child row-ID sets.
type PhysicalCombine struct {
	Op   CombineOp
	Kids []PhysicalNode
}

func (n PhysicalCombine) describe() string {
	var algo string
	switch n.Op {
	case OpAnd:
		algo = "MergeIntersect"
	case OpOr:
		algo = "MergeUnion"
	default:
		algo = "MergeDiff"
	}
	return fmt.Sprintf("PhysicalCombine(%s, algorithm=%s)", n.Op, algo)
}
func (n PhysicalCombine) children() []PhysicalNode { return n.Kids }
func (n PhysicalCombine) withChildren(kids []PhysicalNode) PhysicalNode {
	n.Kids = kids
	return n
}

func (n PhysicalCombine) collectIO(pages *[]cg.PageSel, runs *[]cg.RunRef) {
	for _, ch := range n.Kids {
		ch.collectIO(pages, runs)
	}
}

func (n PhysicalCombine) eval(ctx context.Context, req *cg.Request) ([]uint32, error) {
	if len(n.Kids) == 0 {
		return nil, nil
	}
	acc, err := n.Kids[0].eval(ctx, req)
	if err != nil {
		return nil, err
	}
	for _, ch := range n.Kids[1:] {
		if (n.Op == OpAnd || n.Op == OpDifference) && len(acc) == 0 {
			return nil, nil
		}
		next, err := ch.eval(ctx, req)
		if err != nil {
			return nil, err
		}
		switch n.Op {
		case OpAnd:
			acc = intersectSorted(acc, next)
		case OpOr:
			acc = unionSorted(acc, next)
		case OpDifference:
			acc = diffSorted(acc, next)
		}
	}
	return acc, nil
}

// Bind lowers a LogicalNode 1:1 against req (reusing req's cached decoded directories),
// then runs OptimizePhysical (PruneMissingKeys, PruneByZoneMaps, SimplifyPhysicalEmpty, CoalesceIO).
func Bind(node LogicalNode, req *cg.Request, rowRanges [7]cg.Interval) (PhysicalNode, error) {
	raw, err := bindRaw(node, req, rowRanges)
	if err != nil {
		return nil, err
	}
	return OptimizePhysical(raw, req)
}

func bindRaw(node LogicalNode, req *cg.Request, rowRanges [7]cg.Interval) (PhysicalNode, error) {
	footer := req.F
	switch n := node.(type) {
	case EmptyNode:
		return PhysicalEmpty{}, nil

	case RowListNode:
		if len(n.Rows) == 0 {
			return PhysicalEmpty{}, nil
		}
		return PhysicalRowList{Rows: n.Rows}, nil

	case ScanAllNode:
		iv := rowRanges[n.Table]
		if iv.Lo >= iv.Hi {
			return PhysicalEmpty{}, nil
		}
		return PhysicalScanAll{Interval: iv}, nil

	case ColumnFilterNode:
		iv := rowRanges[n.Table]
		if iv.Lo >= iv.Hi {
			return PhysicalEmpty{}, nil
		}
		col, err := req.Column(n.Table, n.Col)
		if err != nil {
			return nil, err
		}
		pages := col.PagesForIntervals([]cg.Interval{iv}, nil)
		return PhysicalColumnScan{Table: n.Table, Col: n.Col, Pages: pages, Interval: iv, Pred: n.Pred, KeepNull: n.KeepNull}, nil

	case KeyMajorFilterNode:
		iv := rowRanges[n.Table]
		if iv.Lo >= iv.Hi {
			return PhysicalEmpty{}, nil
		}
		kmIdx, ok := tableToKeyMajorSection(n.Table)
		if !ok {
			return PhysicalEmpty{}, nil
		}
		keyID, found := footer.KeyID(kmIdx, n.Key)
		if !found {
			return PhysicalKeyMajorScan{Table: n.Table, Key: n.Key, KeyFound: false, Interval: iv, Pred: n.Pred, UseCarry: n.UseCarry}, nil
		}
		flushes, err := req.Km(kmIdx)
		if err != nil {
			return nil, err
		}
		var refs []cg.RunRef
		for fi, fl := range flushes {
			if fl.Row0+fl.Rows <= iv.Lo || fl.Row0 >= iv.Hi {
				continue
			}
			a, b := fl.KeyRuns(keyID)
			for ri := a; ri < b; ri++ {
				run := &fl.Runs[ri]
				if len(n.VTypes) > 0 && !containsU8(n.VTypes, run.VType) {
					continue
				}
				refs = append(refs, cg.RunRef{Km: kmIdx, Flush: fi, Run: ri})
			}
		}
		return PhysicalKeyMajorScan{Table: n.Table, Key: n.Key, KeyFound: true, Runs: refs, Interval: iv, Pred: n.Pred, UseCarry: n.UseCarry}, nil

	case DerivedParentIDFilterNode:
		iv := rowRanges[cgtrace.TSpans]
		if iv.Lo >= iv.Hi {
			return PhysicalEmpty{}, nil
		}
		col, err := req.Column(cgtrace.TSpans, cgtrace.SpParentSpanID)
		if err != nil {
			return nil, err
		}
		pages := col.PagesForIntervals([]cg.Interval{iv}, nil)
		return PhysicalDerivedParentScan{Interval: iv, Pages: pages, Pred: n.Pred}, nil

	case TraceTimeFilterNode:
		iv := rowRanges[cgtrace.TTraces]
		if iv.Lo >= iv.Hi {
			return PhysicalEmpty{}, nil
		}
		stCol, err := req.Column(cgtrace.TTraces, cgtrace.TrStart)
		if err != nil {
			return nil, err
		}
		stPages := stCol.PagesForIntervals([]cg.Interval{iv}, nil)
		var durPages []int
		if n.StartNanos > 0 {
			durCol, err := req.Column(cgtrace.TTraces, cgtrace.TrDuration)
			if err != nil {
				return nil, err
			}
			durPages = durCol.PagesForIntervals([]cg.Interval{iv}, nil)
		}
		return PhysicalTraceTimeScan{
			StartNanos: n.StartNanos,
			EndNanos:   n.EndNanos,
			StartPages: stPages,
			DurPages:   durPages,
			Interval:   iv,
		}, nil

	case ScopeLiftNode:
		child, err := bindRaw(n.Child, req, rowRanges)
		if err != nil {
			return nil, err
		}
		edges, err := liftPath(n.FromTable, n.ToTable)
		if err != nil {
			return nil, err
		}
		var offSels []cg.PageSel
		for _, e := range edges {
			col, err := req.Column(e.parentTbl, e.offCol)
			if err != nil {
				return nil, err
			}
			iv := rowRanges[e.parentTbl]
			if iv.Hi < req.Rows(e.parentTbl) {
				iv.Hi++ // need parentRow+1 for exclusive child-range upper bound
			}
			pages := col.PagesForIntervals([]cg.Interval{iv}, nil)
			if len(pages) > 0 {
				offSels = append(offSels, cg.PageSel{T: e.parentTbl, C: e.offCol, Pages: pages})
			}
		}
		return PhysicalScopeLift{FromTable: n.FromTable, ToTable: n.ToTable, RowRanges: rowRanges, OffsetSels: offSels, Child: child}, nil

	case CombineNode:
		kids := make([]PhysicalNode, 0, len(n.Kids))
		for _, ch := range n.Kids {
			bound, err := bindRaw(ch, req, rowRanges)
			if err != nil {
				return nil, err
			}
			kids = append(kids, bound)
		}
		return PhysicalCombine{Op: n.Op, Kids: kids}, nil

	case ProjectNode:
		child, err := bindRaw(n.Child, req, rowRanges)
		if err != nil {
			return nil, err
		}
		attrRuns := make(map[AttributeRef][]cg.RunRef)
		for _, it := range n.Items {
			if it.Kind != SourceAttribute {
				continue
			}
			ref := AttributeRef{Table: it.Table, Key: it.Key}
			if _, seen := attrRuns[ref]; seen {
				continue
			}
			kmIdx, ok := tableToKeyMajorSection(ref.Table)
			if !ok {
				continue
			}
			keyID, found := footer.KeyID(kmIdx, ref.Key)
			if !found {
				continue
			}
			flushes, err := req.Km(kmIdx)
			if err != nil {
				return nil, err
			}
			iv := rowRanges[ref.Table]
			var refs []cg.RunRef
			for fi, fl := range flushes {
				if fl.Row0+fl.Rows <= iv.Lo || fl.Row0 >= iv.Hi {
					continue
				}
				a, b := fl.KeyRuns(keyID)
				for ri := a; ri < b; ri++ {
					refs = append(refs, cg.RunRef{Km: kmIdx, Flush: fi, Run: ri})
				}
			}
			if len(refs) > 0 {
				attrRuns[ref] = refs
			}
		}
		tbl := n.Table
		if tbl == 0 {
			tbl = cgtrace.TSpans
		}
		return PhysicalProject{
			Table:     tbl,
			RowRanges: rowRanges,
			Items:     n.Items,
			AttrRuns:  attrRuns,
			Child:     child,
		}, nil

	default:
		return nil, fmt.Errorf("qplan: unsupported logical node %T", node)
	}
}

// Execute runs a PhysicalNode on req and returns sorted matching row IDs.
// All filter leaf scans execute in Wave 1 (one coalesced req.Load); if plan is a
// PhysicalProject and rows survive, Wave 2 loads only the projected columns for those rows.
func Execute(ctx context.Context, req *cg.Request, plan PhysicalNode) ([]uint32, error) {
	if _, isEmpty := plan.(PhysicalEmpty); isEmpty {
		return nil, nil
	}
	var pages []cg.PageSel
	var runs []cg.RunRef
	plan.collectIO(&pages, &runs)
	if len(pages) > 0 || len(runs) > 0 {
		if err := req.Load(ctx, pages, runs); err != nil {
			return nil, err
		}
	}
	rows, err := plan.eval(ctx, req)
	if err != nil || len(rows) == 0 {
		return rows, err
	}
	proj, ok := plan.(PhysicalProject)
	if !ok || len(proj.Items) == 0 {
		return rows, nil
	}
	// Coalesce Wave 2: direct table columns + key-major runs in ONE req.Load wave.
	var wave2Pages []cg.PageSel
	ivs := rowsToIntervals(rows)
	seenCol := map[[2]int]bool{}
	seenAttr := map[AttributeRef]bool{}
	var wave2Runs []cg.RunRef
	for _, it := range proj.Items {
		switch it.Kind {
		case SourceColumn:
			if it.Table != proj.Table {
				continue
			}
			k := [2]int{it.Table, it.Col}
			if seenCol[k] {
				continue
			}
			seenCol[k] = true
			col, err := req.Column(it.Table, it.Col)
			if err != nil {
				return nil, err
			}
			if pages := col.PagesForIntervals(ivs, nil); len(pages) > 0 {
				wave2Pages = append(wave2Pages, cg.PageSel{T: it.Table, C: it.Col, Pages: pages})
			}
		case SourceDerivedParentID:
			k := [2]int{cgtrace.TSpans, cgtrace.SpParentSpanID}
			if !seenCol[k] {
				seenCol[k] = true
				col, err := req.Column(cgtrace.TSpans, cgtrace.SpParentSpanID)
				if err != nil {
					return nil, err
				}
				if pages := col.PagesForIntervals(ivs, nil); len(pages) > 0 {
					wave2Pages = append(wave2Pages, cg.PageSel{T: cgtrace.TSpans, C: cgtrace.SpParentSpanID, Pages: pages})
				}
			}
		case SourceAttribute:
			ref := AttributeRef{Table: it.Table, Key: it.Key}
			if !seenAttr[ref] {
				seenAttr[ref] = true
				wave2Runs = append(wave2Runs, proj.AttrRuns[ref]...)
			}
		}
	}
	if len(wave2Pages) > 0 || len(wave2Runs) > 0 {
		if err := req.Load(ctx, wave2Pages, wave2Runs); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// mapToAncestor computes for every row in childRows (of childTable) its owning parent row in
// ancestorTable, loading only the parent-offset pages overlapping rowRanges.
func mapToAncestor(ctx context.Context, req *cg.Request, childTable, ancestorTable int, childRows []uint32, rowRanges [7]cg.Interval) ([]uint32, error) {
	if childTable == ancestorTable {
		return childRows, nil
	}
	edges, err := liftPath(childTable, ancestorTable)
	if err != nil {
		return nil, err
	}
	var pageSels []cg.PageSel
	for _, e := range edges {
		col, err := req.Column(e.parentTbl, e.offCol)
		if err != nil {
			return nil, err
		}
		iv := rowRanges[e.parentTbl]
		if iv.Hi == 0 || iv.Hi > req.Rows(e.parentTbl) {
			iv = cg.Interval{Lo: 0, Hi: req.Rows(e.parentTbl)}
		} else if iv.Hi < req.Rows(e.parentTbl) {
			iv.Hi++
		}
		if ps := col.PagesForIntervals([]cg.Interval{iv}, nil); len(ps) > 0 {
			pageSels = append(pageSels, cg.PageSel{T: e.parentTbl, C: e.offCol, Pages: ps})
		}
	}
	if len(pageSels) > 0 {
		if err := req.Load(ctx, pageSels, nil); err != nil {
			return nil, err
		}
	}
	cur := childRows
	for _, e := range edges {
		col, err := req.Column(e.parentTbl, e.offCol)
		if err != nil {
			return nil, err
		}
		parentRows := req.Rows(e.parentTbl)
		pLo := rowRanges[e.parentTbl].Lo
		pHi := rowRanges[e.parentTbl].Hi
		if pHi == 0 || pHi > parentRows {
			pHi = parentRows
		}
		next := make([]uint32, len(cur))
		p := pLo
		for i, c := range cur {
			for p+1 < pHi {
				nxtFirst, _, err := col.Int(p + 1)
				if err != nil {
					return nil, err
				}
				if uint32(nxtFirst) > c {
					break
				}
				p++
			}
			next[i] = p
		}
		cur = next
	}
	return cur, nil
}

// ExecuteBatch runs plan (Wave 1 filter + optional Wave 2 projection) and returns a uniform
// columnar Batch{Table, Rows, Columns} aligned 1:1 with ProjectNode.Items.
func ExecuteBatch(ctx context.Context, req *cg.Request, plan PhysicalNode) (*Batch, error) {
	rows, err := Execute(ctx, req, plan)
	if err != nil || len(rows) == 0 {
		return &Batch{}, err
	}
	batch := &Batch{
		Table: cgtrace.TSpans,
		Rows:  rows,
	}
	proj, ok := plan.(PhysicalProject)
	if !ok {
		return batch, nil
	}
	batch.Table = proj.Table
	if len(proj.Items) == 0 {
		return batch, nil
	}

	// Lazily cached ancestor row mappings (table -> []uint32 aligned with rows) and child slices.
	ancRows := map[int][]uint32{proj.Table: rows}
	getAncestor := func(tbl int) ([]uint32, error) {
		if r, ok := ancRows[tbl]; ok {
			return r, nil
		}
		r, err := mapToAncestor(ctx, req, proj.Table, tbl, rows, proj.RowRanges)
		if err != nil {
			return nil, err
		}
		ancRows[tbl] = r
		return r, nil
	}

	childCache := map[int]*childRange{}
	getChildren := func(childTbl int) (*childRange, error) {
		if cr, ok := childCache[childTbl]; ok {
			return cr, nil
		}
		offCol := cgtrace.SpFirstEvent
		if childTbl == cgtrace.TLinks {
			offCol = cgtrace.SpFirstLink
		}
		cr, err := resolveChildRanges(ctx, req, childTbl, offCol, rows)
		if err != nil {
			return nil, err
		}
		childCache[childTbl] = cr
		return cr, nil
	}

	// Preload ancestor columns in one coalesced wave before materializing.
	var ancSels []cg.RowSel
	seenAnc := map[[2]int]bool{}
	for _, it := range proj.Items {
		if it.Kind != SourceColumn || it.Table == proj.Table {
			continue
		}
		k := [2]int{it.Table, it.Col}
		if seenAnc[k] {
			continue
		}
		seenAnc[k] = true
		ar, err := getAncestor(it.Table)
		if err != nil {
			return nil, err
		}
		if len(ar) > 0 {
			ancSels = append(ancSels, cg.RowSel{T: it.Table, Cols: []int{it.Col}, Ivs: rowsToIntervals(sortUnique(append([]uint32(nil), ar...)))})
		}
	}
	if len(ancSels) > 0 {
		if err := req.LoadRows(ctx, ancSels); err != nil {
			return nil, err
		}
	}

	// Zero-alloc row lookup for key-major attribute joins: O(1) arithmetic when rows is
	// contiguous (e.g. full-window metrics scans), lazy map otherwise.
	var rIdx *rowLookup
	getRowLookup := func() *rowLookup {
		if rIdx == nil {
			rIdx = newRowLookup(rows)
		}
		return rIdx
	}

	batch.Columns = make([]Column, len(proj.Items))
	for k, it := range proj.Items {
		col := Column{Kind: it.Kind, OutTag: it.OutTag}
		switch it.Kind {
		case SourceColumn:
			targetRows, err := getAncestor(it.Table)
			if err != nil {
				return nil, err
			}
			vec, err := materializeCol(req, ColumnRef{Table: it.Table, Col: it.Col}, targetRows)
			if err != nil {
				return nil, err
			}
			col.Vec = vec

		case SourceAncestorRow:
			ar, err := getAncestor(it.Table)
			if err != nil {
				return nil, err
			}
			ints := make([]int64, len(ar))
			valid := make([]bool, len(ar))
			for i, r := range ar {
				ints[i] = int64(r)
				valid[i] = true
			}
			col.Vec = &ColumnVector{Phys: cg.PhysInt32, Valid: valid, Ints: ints}

		case SourceDerivedParentID:
			vec, err := materializeDerivedParentID(ctx, req, rows)
			if err != nil {
				return nil, err
			}
			col.Vec = vec

		case SourceChildColumn:
			cr, err := getChildren(it.Table)
			if err != nil {
				return nil, err
			}
			col.ListOff = cr.off
			if len(cr.rows) > 0 {
				if err := req.LoadRows(ctx, []cg.RowSel{{T: it.Table, Cols: []int{it.Col}, Ivs: rowsToIntervals(cr.rows)}}); err != nil {
					return nil, err
				}
				vec, err := materializeCol(req, ColumnRef{Table: it.Table, Col: it.Col}, cr.rows)
				if err != nil {
					return nil, err
				}
				col.ListVec = vec
			}

		case SourceServiceStats:
			trRows, err := getAncestor(cgtrace.TTraces)
			if err != nil {
				return nil, err
			}
			col.RowKey = trRows
			if req.Rows(cgtrace.TServiceStats) > 0 && len(trRows) > 0 {
				stats, err := materializeServiceStats(ctx, req, sortUnique(append([]uint32(nil), trRows...)))
				if err != nil {
					return nil, err
				}
				col.Stats = stats
			}

		case SourceAttribute:
			ref := AttributeRef{Table: it.Table, Key: it.Key}
			runs := proj.AttrRuns[ref]
			if len(runs) > 0 {
				entries, err := materializeKeyMajorAttr(req, proj.Table, ref, runs, getRowLookup())
				if err != nil {
					return nil, err
				}
				col.Attrs = entries
			}

		case SourceRowMajor:
			ownerTbl := it.Table
			kmIdx, ok := tableToKeyMajorSection(ownerTbl)
			if !ok {
				break
			}
			var entries []AttributeEntry
			if ownerTbl == cgtrace.TEvents || ownerTbl == cgtrace.TLinks {
				cr, err := getChildren(ownerTbl)
				if err != nil {
					return nil, err
				}
				if len(cr.rows) > 0 {
					rm, err := pointCopy(ctx, wholeWindow(req), kmIdx, cr.rows, true)
					if err != nil {
						return nil, err
					}
					for i := 0; i < len(rows); i++ {
						for j := cr.off[i]; j < cr.off[i+1]; j++ {
							entries = appendPCAttrs(entries, i, rm[cr.rows[j]])
						}
					}
				}
			} else {
				ar, err := getAncestor(ownerTbl)
				if err != nil {
					return nil, err
				}
				uniq := sortUnique(append([]uint32(nil), ar...))
				if len(uniq) > 0 {
					rm, err := pointCopy(ctx, wholeWindow(req), kmIdx, uniq, true)
					if err != nil {
						return nil, err
					}
					for i, owner := range ar {
						entries = appendPCAttrs(entries, i, rm[owner])
					}
				}
			}
			col.Attrs = entries
		}
		batch.Columns[k] = col
	}
	return batch, nil
}

func appendPCAttrs(dst []AttributeEntry, rowIdx int, attrs []pcAttr) []AttributeEntry {
	for _, a := range attrs {
		for _, v := range a.vals {
			if v.IsNull() {
				continue
			}
			e := AttributeEntry{RowIdx: rowIdx, Key: a.key, VType: a.vt}
			switch a.vt {
			case cg.VTStr, cg.VTStrArr:
				e.Bytes = v.ByteArray()
			case cg.VTInt, cg.VTIntArr:
				e.Int = v.Int64()
			case cg.VTDouble, cg.VTDoubleArr:
				e.Float = v.Double()
			case cg.VTBool, cg.VTBoolArr:
				e.Bool = v.Boolean()
			}
			dst = append(dst, e)
		}
	}
	return dst
}

// rowLookup maps a file row ID to its index in sorted Batch.Rows without allocating a hash map
// when rows form a contiguous [base, base+n) interval (the common full-window scan case).
type rowLookup struct {
	contig bool
	base   uint32
	n      uint32
	m      map[uint32]int
}

func newRowLookup(rows []uint32) *rowLookup {
	rl := &rowLookup{n: uint32(len(rows))}
	if len(rows) == 0 {
		rl.contig = true
		return rl
	}
	if rows[len(rows)-1]-rows[0]+1 == uint32(len(rows)) {
		rl.contig = true
		rl.base = rows[0]
		return rl
	}
	rl.m = make(map[uint32]int, len(rows))
	for i, r := range rows {
		rl.m[r] = i
	}
	return rl
}

func (rl *rowLookup) get(r uint32) (int, bool) {
	if rl.contig {
		if r < rl.base || r-rl.base >= rl.n {
			return 0, false
		}
		return int(r - rl.base), true
	}
	idx, ok := rl.m[r]
	return idx, ok
}

func materializeKeyMajorAttr(req *cg.Request, projTable int, ref AttributeRef, runs []cg.RunRef, rowIdx *rowLookup) ([]AttributeEntry, error) {
	ownerTbl := ref.Table
	kmIdx, ok := tableToKeyMajorSection(ownerTbl)
	if !ok {
		return nil, nil
	}
	flushes, err := req.Km(kmIdx)
	if err != nil {
		return nil, err
	}
	total := 0
	for _, rr := range runs {
		rd := req.Run(rr)
		if rd == nil || rd.Vals == nil {
			continue
		}
		if ownerTbl == projTable {
			total += len(rd.Rows)
			continue
		}
		if projTable == cgtrace.TSpans {
			switch ownerTbl {
			case cgtrace.TResources, cgtrace.TScopes:
				if len(rd.Carry) >= 2 {
					for i := range rd.Rows {
						firstSpan, spanCount := rd.Carry[0][i], rd.Carry[1][i]
						if rowIdx.contig {
							lo := max(firstSpan, rowIdx.base)
							hi := min(firstSpan+spanCount, rowIdx.base+rowIdx.n)
							if hi > lo {
								total += int(hi - lo)
							}
						} else {
							total += int(spanCount)
						}
					}
				}
			case cgtrace.TEvents, cgtrace.TLinks:
				total += len(rd.Rows)
			}
		}
	}
	entries := make([]AttributeEntry, 0, total)
	for _, rr := range runs {
		rd := req.Run(rr)
		if rd == nil || rd.Vals == nil {
			continue
		}
		vtype := flushes[rr.Flush].Runs[rr.Run].VType
		for i, ownerRow := range rd.Rows {
			entry := extractAttributeEntry(rd.Vals, i, rd.Dict, vtype, ref.Key)
			if ownerTbl == projTable {
				if idx, ok := rowIdx.get(ownerRow); ok {
					entry.RowIdx = idx
					entries = append(entries, entry)
				}
				continue
			}
			if projTable == cgtrace.TSpans {
				switch ownerTbl {
				case cgtrace.TResources, cgtrace.TScopes:
					if len(rd.Carry) >= 2 {
						firstSpan, spanCount := rd.Carry[0][i], rd.Carry[1][i]
						if rowIdx.contig {
							lo := max(firstSpan, rowIdx.base)
							hi := min(firstSpan+spanCount, rowIdx.base+rowIdx.n)
							for s := lo; s < hi; s++ {
								e := entry
								e.RowIdx = int(s - rowIdx.base)
								entries = append(entries, e)
							}
						} else {
							for s := uint32(0); s < spanCount; s++ {
								if idx, ok := rowIdx.get(firstSpan + s); ok {
									e := entry
									e.RowIdx = idx
									entries = append(entries, e)
								}
							}
						}
					}
				case cgtrace.TEvents, cgtrace.TLinks:
					if len(rd.Carry) >= 1 {
						if idx, ok := rowIdx.get(rd.Carry[0][i]); ok {
							entry.RowIdx = idx
							entries = append(entries, entry)
						}
					}
				}
			}
		}
	}
	return entries, nil
}

// ExecuteWindowed streams a LogicalNode across bounded windows of req, running
// Bind -> OptimizePhysical -> ExecuteBatch per window and evicting decoded pages/runs
// between windows so peak memory stays bounded regardless of block size.
func ExecuteWindowed(ctx context.Context, req *cg.Request, logical LogicalNode, emit func(*Batch) (stop bool, err error)) error {
	sz, err := cgtrace.LoadSemiZones(req.F)
	if err != nil {
		return err
	}
	runner := newWaveRunner(req, sz)
	for {
		w, err := runner.nextWindow(ctx)
		if err != nil || w == nil {
			return err
		}
		var ranges [7]cg.Interval
		for tbl := 0; tbl < 7; tbl++ {
			ranges[tbl] = cg.Interval{Lo: w.lo[tbl], Hi: w.hi[tbl]}
		}
		phys, err := Bind(logical, req, ranges)
		if err != nil {
			w.dropPages()
			runner.release(w)
			return err
		}
		var batch *Batch
		if _, isEmpty := phys.(PhysicalEmpty); !isEmpty {
			var runs []cg.RunRef
			var pages []cg.PageSel
			phys.collectIO(&pages, &runs)
			runner.trackRuns(runs)
			if proj, ok := phys.(PhysicalProject); ok {
				for _, rs := range proj.AttrRuns {
					runner.trackRuns(rs)
				}
			}
			batch, err = ExecuteBatch(ctx, req, phys)
		}
		var stop bool
		if err == nil && batch.Len() > 0 {
			stop, err = emit(batch)
		}
		w.dropPages()
		runner.release(w)
		if err != nil || stop {
			return err
		}
	}
}

type childRange struct {
	off  []int    // len = len(spanRows)+1
	rows []uint32 // flattened child rows
}

func resolveChildRanges(ctx context.Context, req *cg.Request, childTbl, offCol int, spanRows []uint32) (*childRange, error) {
	cr := &childRange{off: make([]int, len(spanRows)+1)}
	if req.Rows(childTbl) == 0 || len(spanRows) == 0 {
		return cr, nil
	}
	spanTotal := req.Rows(cgtrace.TSpans)
	needSpans := make([]uint32, 0, len(spanRows)*2)
	for _, s := range spanRows {
		needSpans = append(needSpans, s)
		if s+1 < spanTotal {
			needSpans = append(needSpans, s+1)
		}
	}
	if err := req.LoadRows(ctx, []cg.RowSel{{T: cgtrace.TSpans, Cols: []int{offCol}, Ivs: rowsToIntervals(sortUnique(needSpans))}}); err != nil {
		return nil, err
	}
	col, err := req.Column(cgtrace.TSpans, offCol)
	if err != nil {
		return nil, err
	}
	childTotal := req.Rows(childTbl)
	for i, s := range spanRows {
		lo, _, err := col.Int(s)
		if err != nil {
			return nil, err
		}
		hi := int64(childTotal)
		if s+1 < spanTotal {
			if hi, _, err = col.Int(s + 1); err != nil {
				return nil, err
			}
		}
		for c := uint32(lo); c < uint32(hi); c++ {
			cr.rows = append(cr.rows, c)
		}
		cr.off[i+1] = len(cr.rows)
	}
	return cr, nil
}

// materializeDerivedParentID returns an 8-byte parent span ID ColumnVector for spanRows,
// reading SpParentSpanID where present and deriving it from (SpParentID, SpNestedLeft,
// SpSpanID, TrFirstSpan) where null.
func materializeDerivedParentID(ctx context.Context, req *cg.Request, spanRows []uint32) (*ColumnVector, error) {
	vec, err := materializeCol(req, ColumnRef{Table: cgtrace.TSpans, Col: cgtrace.SpParentSpanID}, spanRows)
	if err != nil {
		return nil, err
	}
	var missingIdx []int
	var missingRows []uint32
	for i, r := range spanRows {
		if !vec.Valid[i] {
			missingIdx = append(missingIdx, i)
			missingRows = append(missingRows, r)
		}
	}
	if len(missingRows) == 0 {
		return vec, nil
	}
	derived, err := deriveParentIDs(ctx, req, missingRows)
	if err != nil {
		return nil, err
	}
	if vec.Bytes == nil {
		vec.Phys = cg.PhysBytes
		vec.Bytes = make([][]byte, len(spanRows))
	}
	for k, idx := range missingIdx {
		vec.Bytes[idx] = derived[missingRows[k]]
		vec.Valid[idx] = true
	}
	return vec, nil
}

func deriveParentIDs(ctx context.Context, req *cg.Request, spanRows []uint32) (map[uint32][]byte, error) {
	var all [7]cg.Interval
	trOf, err := mapToAncestor(ctx, req, cgtrace.TSpans, cgtrace.TTraces, spanRows, all)
	if err != nil {
		return nil, err
	}
	trTotal := req.Rows(cgtrace.TTraces)
	spTotal := req.Rows(cgtrace.TSpans)
	uniqTr := sortUnique(append([]uint32(nil), trOf...))
	needTr := make([]uint32, 0, len(uniqTr)*2)
	for _, tr := range uniqTr {
		needTr = append(needTr, tr)
		if tr+1 < trTotal {
			needTr = append(needTr, tr+1)
		}
	}
	if err := req.LoadRows(ctx, []cg.RowSel{{T: cgtrace.TTraces, Cols: []int{cgtrace.TrFirstSpan}, Ivs: rowsToIntervals(sortUnique(needTr))}}); err != nil {
		return nil, err
	}
	trFirstCol, err := req.Column(cgtrace.TTraces, cgtrace.TrFirstSpan)
	if err != nil {
		return nil, err
	}
	var spIvs []cg.Interval
	trRange := make(map[uint32]cg.Interval, len(uniqTr))
	for _, tr := range uniqTr {
		lo, _, err := trFirstCol.Int(tr)
		if err != nil {
			return nil, err
		}
		hi := int64(spTotal)
		if tr+1 < trTotal {
			if hi, _, err = trFirstCol.Int(tr + 1); err != nil {
				return nil, err
			}
		}
		iv := cg.Interval{Lo: uint32(lo), Hi: uint32(hi)}
		trRange[tr] = iv
		spIvs = append(spIvs, iv)
	}
	if err := req.LoadRows(ctx, []cg.RowSel{{T: cgtrace.TSpans, Cols: []int{cgtrace.SpParentID, cgtrace.SpNestedLeft, cgtrace.SpSpanID}, Ivs: spIvs}}); err != nil {
		return nil, err
	}
	pidCol, err := req.Column(cgtrace.TSpans, cgtrace.SpParentID)
	if err != nil {
		return nil, err
	}
	leftCol, err := req.Column(cgtrace.TSpans, cgtrace.SpNestedLeft)
	if err != nil {
		return nil, err
	}
	idCol, err := req.Column(cgtrace.TSpans, cgtrace.SpSpanID)
	if err != nil {
		return nil, err
	}
	byTr := make(map[uint32]map[int64][]byte, len(uniqTr))
	for tr, iv := range trRange {
		m := make(map[int64][]byte, iv.Hi-iv.Lo)
		for r := iv.Lo; r < iv.Hi; r++ {
			l, _, err := leftCol.Int(r)
			if err != nil {
				return nil, err
			}
			if _, exists := m[l]; !exists {
				b, _, err := idCol.Bytes(r)
				if err != nil {
					return nil, err
				}
				m[l] = append([]byte(nil), b...)
			}
		}
		byTr[tr] = m
	}
	out := make(map[uint32][]byte, len(spanRows))
	for i, s := range spanRows {
		pid, _, err := pidCol.Int(s)
		if err != nil {
			return nil, err
		}
		if pid <= 0 {
			out[s] = []byte{}
			continue
		}
		if b, ok := byTr[trOf[i]][pid]; ok {
			out[s] = b
		} else {
			out[s] = []byte{}
		}
	}
	return out, nil
}

func materializeServiceStats(ctx context.Context, req *cg.Request, traceRows []uint32) (map[uint32]map[string]traceql.ServiceStats, error) {
	trTotal := req.Rows(cgtrace.TTraces)
	needTr := make([]uint32, 0, len(traceRows)*2)
	for _, tr := range traceRows {
		needTr = append(needTr, tr)
		if tr+1 < trTotal {
			needTr = append(needTr, tr+1)
		}
	}
	if err := req.LoadRows(ctx, []cg.RowSel{{T: cgtrace.TTraces, Cols: []int{cgtrace.TrFirstStat}, Ivs: rowsToIntervals(sortUnique(needTr))}}); err != nil {
		return nil, err
	}
	firstCol, err := req.Column(cgtrace.TTraces, cgtrace.TrFirstStat)
	if err != nil {
		return nil, err
	}
	ssTotal := req.Rows(cgtrace.TServiceStats)
	type spanRange struct{ tr, lo, hi uint32 }
	var ranges []spanRange
	var ssIvs []cg.Interval
	for _, tr := range traceRows {
		lo, _, err := firstCol.Int(tr)
		if err != nil {
			return nil, err
		}
		hi := int64(ssTotal)
		if tr+1 < trTotal {
			if hi, _, err = firstCol.Int(tr + 1); err != nil {
				return nil, err
			}
		}
		if lo < hi {
			ranges = append(ranges, spanRange{tr: tr, lo: uint32(lo), hi: uint32(hi)})
			ssIvs = append(ssIvs, cg.Interval{Lo: uint32(lo), Hi: uint32(hi)})
		}
	}
	if len(ssIvs) == 0 {
		return nil, nil
	}
	if err := req.LoadRows(ctx, []cg.RowSel{{T: cgtrace.TServiceStats, Cols: []int{cgtrace.SsServiceName, cgtrace.SsSpanCount, cgtrace.SsErrorCount}, Ivs: ssIvs}}); err != nil {
		return nil, err
	}
	nameCol, err := req.Column(cgtrace.TServiceStats, cgtrace.SsServiceName)
	if err != nil {
		return nil, err
	}
	cntCol, err := req.Column(cgtrace.TServiceStats, cgtrace.SsSpanCount)
	if err != nil {
		return nil, err
	}
	errCol, err := req.Column(cgtrace.TServiceStats, cgtrace.SsErrorCount)
	if err != nil {
		return nil, err
	}
	out := make(map[uint32]map[string]traceql.ServiceStats, len(ranges))
	for _, rg := range ranges {
		m := make(map[string]traceql.ServiceStats, rg.hi-rg.lo)
		for r := rg.lo; r < rg.hi; r++ {
			nm, _, err := nameCol.Bytes(r)
			if err != nil {
				return nil, err
			}
			cnt, _, err := cntCol.Int(r)
			if err != nil {
				return nil, err
			}
			ec, _, err := errCol.Int(r)
			if err != nil {
				return nil, err
			}
			m[string(nm)] = traceql.ServiceStats{SpanCount: uint32(cnt), ErrorCount: uint32(ec)}
		}
		out[rg.tr] = m
	}
	return out, nil
}

func wholeWindow(req *cg.Request) *window {
	w := &window{q: req}
	for t := 0; t < len(w.hi) && t < len(req.F.Rows); t++ {
		w.hi[t] = req.Rows(t)
	}
	return w
}

func extractAttributeEntry(vals *cg.Values, i int, dict *cg.Dict, vtype uint8, key string) AttributeEntry {
	e := AttributeEntry{Key: key, VType: vtype}
	switch vals.Phys {
	case cg.PhysInt32, cg.PhysInt64:
		e.Int = vals.Ints[i]
	case cg.PhysDouble:
		e.Float = vals.Floats[i]
	case cg.PhysBool:
		e.Bool = vals.Bools[i]
	case cg.PhysBytes:
		e.Bytes = vals.Bytes(i, dict)
	}
	return e
}

func matchValue(vals *cg.Values, i int, dict *cg.Dict, pred Predicate) bool {
	if pred == nil {
		return true
	}
	switch vals.Phys {
	case cg.PhysInt32, cg.PhysInt64:
		return pred.MatchInt(vals.Ints[i])
	case cg.PhysDouble:
		return pred.MatchDouble(vals.Floats[i])
	case cg.PhysBool:
		return pred.MatchBool(vals.Bools[i])
	case cg.PhysBytes:
		return pred.MatchBytes(vals.Bytes(i, dict))
	default:
		return false
	}
}

func containsU8(xs []uint8, v uint8) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func sortUnique(xs []uint32) []uint32 {
	if len(xs) < 2 {
		return xs
	}
	sort.Slice(xs, func(i, j int) bool { return xs[i] < xs[j] })
	out := xs[:1]
	for _, x := range xs[1:] {
		if x != out[len(out)-1] {
			out = append(out, x)
		}
	}
	return out
}

func intersectSorted(a, b []uint32) []uint32 {
	out := make([]uint32, 0, min(len(a), len(b)))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	return out
}

func diffSorted(a, b []uint32) []uint32 {
	out := make([]uint32, 0, len(a))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] < b[j]:
			out = append(out, a[i])
			i++
		case a[i] > b[j]:
			j++
		default:
			i++
			j++
		}
	}
	out = append(out, a[i:]...)
	return out
}

func unionSorted(a, b []uint32) []uint32 {
	out := make([]uint32, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		var v uint32
		switch {
		case a[i] < b[j]:
			v, i = a[i], i+1
		case a[i] > b[j]:
			v, j = b[j], j+1
		default:
			v, i, j = a[i], i+1, j+1
		}
		if len(out) == 0 || out[len(out)-1] != v {
			out = append(out, v)
		}
	}
	for ; i < len(a); i++ {
		if len(out) == 0 || out[len(out)-1] != a[i] {
			out = append(out, a[i])
		}
	}
	for ; j < len(b); j++ {
		if len(out) == 0 || out[len(out)-1] != b[j] {
			out = append(out, b[j])
		}
	}
	return out
}
