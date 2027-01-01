package qplan

import (
	"fmt"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
)

// PhysicalRule transforms a PhysicalNode (applied bottom-up across the physical plan tree).
type PhysicalRule func(node PhysicalNode, req *cg.Request) (PhysicalNode, error)

// DefaultPhysicalRules is the standard sequence of physical optimizations applied after Bind.
var DefaultPhysicalRules = []PhysicalRule{
	PruneMissingKeys,
	PruneByZoneMaps,
	SimplifyPhysicalEmpty,
	CoalesceIO,
}

// OptimizePhysical applies physical rules in order (bottom-up per rule) to root.
func OptimizePhysical(root PhysicalNode, req *cg.Request, rules ...PhysicalRule) (PhysicalNode, error) {
	if len(rules) == 0 {
		rules = DefaultPhysicalRules
	}
	cur := root
	var err error
	for _, rule := range rules {
		cur, err = rewritePhysBottomUp(cur, req, rule)
		if err != nil {
			return nil, err
		}
	}
	return cur, nil
}

func rewritePhysBottomUp(node PhysicalNode, req *cg.Request, rule PhysicalRule) (PhysicalNode, error) {
	if node == nil {
		return nil, nil
	}
	kids := node.children()
	if len(kids) > 0 {
		next := make([]PhysicalNode, len(kids))
		for i, ch := range kids {
			rw, err := rewritePhysBottomUp(ch, req, rule)
			if err != nil {
				return nil, err
			}
			next[i] = rw
		}
		node = node.withChildren(next)
	}
	return rule(node, req)
}

// PruneMissingKeys turns any PhysicalKeyMajorScan whose key does not exist in footer.Keys into
// PhysicalEmpty (0 I/O).
func PruneMissingKeys(node PhysicalNode, _ *cg.Request) (PhysicalNode, error) {
	km, ok := node.(PhysicalKeyMajorScan)
	if !ok {
		return node, nil
	}
	if !km.KeyFound || len(km.Runs) == 0 {
		return PhysicalEmpty{}, nil
	}
	return km, nil
}

// PruneByZoneMaps eliminates pages from PhysicalColumnScan and runs from PhysicalKeyMajorScan whose
// footer min/max zone maps cannot match Pred. If 0 pages/runs survive, returns PhysicalEmpty.
func PruneByZoneMaps(node PhysicalNode, req *cg.Request) (PhysicalNode, error) {
	switch n := node.(type) {
	case PhysicalColumnScan:
		if n.KeepNull {
			return n, nil
		}
		col, err := req.Column(n.Table, n.Col)
		if err != nil {
			return nil, err
		}
		kept := make([]int, 0, len(n.Pages))
		for _, pi := range n.Pages {
			if col.AllNull(pi) {
				continue
			}
			if n.Pred != nil && !n.Pred.MatchZone(col.Zone(pi)) {
				continue
			}
			kept = append(kept, pi)
		}
		if len(kept) == 0 {
			return PhysicalEmpty{}, nil
		}
		n.Pages = kept
		return n, nil

	case PhysicalTraceTimeScan:
		if n.EndNanos == 0 {
			return n, nil
		}
		col, err := req.Column(cgtrace.TTraces, cgtrace.TrStart)
		if err != nil {
			return nil, err
		}
		kept := make([]int, 0, len(n.StartPages))
		for _, pi := range n.StartPages {
			z := col.Zone(pi)
			if z.Kind == cg.ZoneInt && uint64(z.Min) > n.EndNanos {
				continue
			}
			kept = append(kept, pi)
		}
		if len(kept) == 0 {
			return PhysicalEmpty{}, nil
		}
		n.StartPages = kept
		return n, nil

	case PhysicalKeyMajorScan:
		if n.Pred == nil {
			return n, nil
		}
		kmIdx, ok := tableToKeyMajorSection(n.Table)
		if !ok {
			return PhysicalEmpty{}, nil
		}
		flushes, err := req.Km(kmIdx)
		if err != nil {
			return nil, err
		}
		kept := make([]cg.RunRef, 0, len(n.Runs))
		for _, ref := range n.Runs {
			run := &flushes[ref.Flush].Runs[ref.Run]
			if run.Zone.Kind != cg.ZoneNone && !n.Pred.MatchZone(run.Zone) {
				continue
			}
			kept = append(kept, ref)
		}
		if len(kept) == 0 {
			return PhysicalEmpty{}, nil
		}
		n.Runs = kept
		return n, nil
	}
	return node, nil
}

// SimplifyPhysicalEmpty propagates PhysicalEmpty bottom-up and collapses 1-child PhysicalCombine.
func SimplifyPhysicalEmpty(node PhysicalNode, _ *cg.Request) (PhysicalNode, error) {
	switch n := node.(type) {
	case PhysicalCombine:
		if len(n.Kids) == 0 {
			return PhysicalEmpty{}, nil
		}
		if n.Op == OpDifference {
			if len(n.Kids) < 2 {
				return n.Kids[0], nil
			}
			if _, leftEmpty := n.Kids[0].(PhysicalEmpty); leftEmpty {
				return PhysicalEmpty{}, nil
			}
			if _, rightEmpty := n.Kids[1].(PhysicalEmpty); rightEmpty {
				return n.Kids[0], nil
			}
			return n, nil
		}
		if n.Op == OpAnd {
			kept := make([]PhysicalNode, 0, len(n.Kids))
			for _, ch := range n.Kids {
				if _, isEmpty := ch.(PhysicalEmpty); isEmpty {
					return PhysicalEmpty{}, nil
				}
				if _, isAll := ch.(PhysicalScanAll); isAll {
					continue // ScanAll is the identity element for AND
				}
				kept = append(kept, ch)
			}
			if len(kept) == 0 {
				return n.Kids[0], nil // all children were ScanAll
			}
			n.Kids = kept
		} else {
			nonEmpty := make([]PhysicalNode, 0, len(n.Kids))
			for _, ch := range n.Kids {
				if _, isEmpty := ch.(PhysicalEmpty); !isEmpty {
					nonEmpty = append(nonEmpty, ch)
				}
			}
			if len(nonEmpty) == 0 {
				return PhysicalEmpty{}, nil
			}
			n.Kids = nonEmpty
		}
		if len(n.Kids) == 1 {
			return n.Kids[0], nil
		}
		return n, nil

	case PhysicalScopeLift:
		if _, isEmpty := n.Child.(PhysicalEmpty); isEmpty {
			return PhysicalEmpty{}, nil
		}
	case PhysicalProject:
		if _, isEmpty := n.Child.(PhysicalEmpty); isEmpty {
			return PhysicalEmpty{}, nil
		}
	case PhysicalFetch:
		if _, isEmpty := n.Child.(PhysicalEmpty); isEmpty {
			return PhysicalEmpty{}, nil
		}
	}
	return node, nil
}

// CoalesceIO wraps any filter subtree under PhysicalProject in a single PhysicalFetch node
// that coalesces and deduplicates all leaf page selections and key-major runs into one req.Load.
func CoalesceIO(node PhysicalNode, _ *cg.Request) (PhysicalNode, error) {
	n, ok := node.(PhysicalProject)
	if !ok {
		return node, nil
	}
	if _, already := n.Child.(PhysicalFetch); already {
		return n, nil
	}
	if _, isEmpty := n.Child.(PhysicalEmpty); isEmpty {
		return PhysicalEmpty{}, nil
	}
	var pages []cg.PageSel
	var runs []cg.RunRef
	n.Child.collectIO(&pages, &runs)
	pages = dedupePageSels(pages)
	runs = dedupeRunRefs(runs)
	if len(pages) > 0 || len(runs) > 0 {
		n.Child = PhysicalFetch{
			Pages:     pages,
			Runs:      runs,
			RunLabels: collectRunLabels(n.Child),
			Child:     n.Child,
		}
	}
	return n, nil
}

func collectRunLabels(root PhysicalNode) []string {
	counts := map[string]int{}
	var order []string
	var walk func(PhysicalNode)
	walk = func(node PhysicalNode) {
		if node == nil {
			return
		}
		if km, ok := node.(PhysicalKeyMajorScan); ok && len(km.Runs) > 0 {
			name := attrLabel(km.Table, km.Key)
			if _, seen := counts[name]; !seen {
				order = append(order, name)
			}
			counts[name] += len(km.Runs)
		}
		for _, ch := range node.children() {
			walk(ch)
		}
	}
	walk(root)
	labels := make([]string, len(order))
	for i, name := range order {
		labels[i] = fmt.Sprintf("%s(%dr)", name, counts[name])
	}
	return labels
}

func dedupePageSels(sels []cg.PageSel) []cg.PageSel {
	if len(sels) < 2 {
		return sels
	}
	type colKey struct{ t, c int }
	seen := make(map[colKey]int, len(sels))
	out := make([]cg.PageSel, 0, len(sels))
	for _, s := range sels {
		k := colKey{s.T, s.C}
		if idx, ok := seen[k]; ok {
			have := make(map[int]struct{}, len(out[idx].Pages))
			for _, p := range out[idx].Pages {
				have[p] = struct{}{}
			}
			for _, p := range s.Pages {
				if _, dup := have[p]; !dup {
					out[idx].Pages = append(out[idx].Pages, p)
					have[p] = struct{}{}
				}
			}
			continue
		}
		seen[k] = len(out)
		cp := s
		cp.Pages = append([]int(nil), s.Pages...)
		out = append(out, cp)
	}
	return out
}

func dedupeRunRefs(refs []cg.RunRef) []cg.RunRef {
	if len(refs) < 2 {
		return refs
	}
	seen := make(map[cg.RunRef]struct{}, len(refs))
	out := make([]cg.RunRef, 0, len(refs))
	for _, r := range refs {
		if _, dup := seen[r]; dup {
			continue
		}
		seen[r] = struct{}{}
		out = append(out, r)
	}
	return out
}
