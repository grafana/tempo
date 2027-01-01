package vparquet5

import (
	"cmp"
	"slices"

	v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"

	"github.com/grafana/tempo/v3/pkg/util"
)

// nestedSetRootParent is used for the root span's ParentID field. this allows the fetch layer (and
// other code) to distinguish between situations in which a span's parent is unknown due to a broken trace
// or simply known to not exist.
const nestedSetRootParent = -1

// spanNode is a wrapper around a span that is used to build and travers spans as a tree.
type spanNode struct {
	parent    *spanNode
	span      *Span
	children  []*spanNode
	nextChild int
}

// assignNestedSetModelBoundsAndServiceStats calculates and assigns the values Span.NestedSetLeft, Span.NestedSetRight,
// and Span.ParentID for all spans in a trace.
// Additionally, it calculates per-service statistics of the trace.
// Returns true if the trace tree is a connected graph which is useful for calculating data quality
func assignNestedSetModelBoundsAndServiceStats(trace *Trace) bool {
	// count spans in order be able to pre-allocate tree nodes
	var spanCount int
	for _, rs := range trace.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			spanCount += len(ss.Spans)
		}
	}

	// find root spans and map span IDs to tree nodes
	var (
		invalidIDs bool
		allNodes   = make([]spanNode, 0, spanCount)
		nodesByID  = make(map[uint64][]*spanNode, spanCount)
		rootNodes  []*spanNode
	)

	// initialize ServiceStats (spanCount and errorCount per service)
	// Map here for ease of accumulation.
	ss := map[string]ServiceStats{}

	for _, rs := range trace.ResourceSpans {
		serviceStats := ss[rs.Resource.ServiceName]

		for _, ss := range rs.ScopeSpans {
			serviceStats.SpanCount += uint32(len(ss.Spans))

			for i := range ss.Spans {
				s := &ss.Spans[i]
				// Compaction can combine previously numbered fragments. Clear stale
				// bounds even for spans we won't visit, such as those in a cycle.
				s.NestedSetLeft = 0
				s.NestedSetRight = 0
				s.ParentID = 0
				s.ChildCount = 0

				allNodes = append(allNodes, spanNode{span: s})
				node := &allNodes[len(allNodes)-1]

				if s.IsRoot() {
					rootNodes = append(rootNodes, node)
				}

				id := util.SpanIDToUint64(s.SpanID)
				if nodes, ok := nodesByID[id]; ok {
					// zipkin traces may contain client/server spans with the same IDs
					nodes = append(nodes, node)
					nodesByID[id] = nodes
					if len(nodes) > 2 {
						invalidIDs = true
					}
				} else {
					nodesByID[id] = []*spanNode{node}
				}

				if s.StatusCode == int(v1.Status_STATUS_CODE_ERROR) {
					serviceStats.ErrorCount++
				}
			}
		}

		ss[rs.Resource.ServiceName] = serviceStats
	}

	// Flatten to array and sort.
	trace.ServiceStats = make([]ServiceStats, 0, len(ss))
	for key, s := range ss {
		s.ServiceName = key
		trace.ServiceStats = append(trace.ServiceStats, s)
	}
	slices.SortFunc(trace.ServiceStats, func(a, b ServiceStats) int {
		return cmp.Compare(a.ServiceName, b.ServiceName)
	})

	if invalidIDs {
		return false
	}

	connected := len(rootNodes) > 0
	// build the tree
	for i := range allNodes {
		node := &allNodes[i]
		parent := findParentNodeInMap(nodesByID, node)
		if parent == nil {
			if node.span.IsRoot() {
				node.span.ParentID = nestedSetRootParent
			} else {
				// Visit orphaned subtrees after real roots to preserve existing
				// bounds. Leave ParentID zero because the parent is unknown.
				rootNodes = append(rootNodes, node)
				connected = false
			}
			continue
		}
		node.parent = parent
		parent.children = append(parent.children, node)
		// Count here because the traversal skips cycles and their descendants.
		parent.span.ChildCount++
	}

	// traverse the tree depth first. When going down the tree, assign NestedSetLeft
	// and assign NestedSetRight when going up.
	visited := 0
	nestedSetBound := int32(1)
	for _, root := range rootNodes {
		node := root
		node.span.NestedSetLeft = nestedSetBound
		nestedSetBound++

		for node != nil {
			if node.nextChild < len(node.children) {
				// the current node has children that were not visited: go down to next child

				next := node.children[node.nextChild]
				node.nextChild++

				next.span.NestedSetLeft = nestedSetBound
				next.span.ParentID = node.span.NestedSetLeft // the left bound of the parent serves as numeric span ID
				nestedSetBound++
				node = next
			} else {
				// all children of the current node were visited: go up

				visited++
				node.span.NestedSetRight = nestedSetBound
				nestedSetBound++

				node = node.parent
			}
		}
	}

	// A cycle has no subtree root, so its spans were never visited.
	return connected && visited == spanCount
}

// findParentNodeInMap finds the tree node containing the parent span for another node. zipkin traces can
// contain client/server span pairs with identical span IDs. In those cases the span kind is used to find
// the matching parent span.
func findParentNodeInMap(nodesByID map[uint64][]*spanNode, node *spanNode) *spanNode {
	if node.span.IsRoot() {
		return nil
	}

	parentID := util.SpanIDToUint64(node.span.ParentSpanID)
	nodes := nodesByID[parentID]

	switch len(nodes) {
	case 0:
		return nil
	case 1:
		return nodes[0]
	case 2:
		// handle client/server spans with the same span ID
		kindWant := int(v1.Span_SPAN_KIND_SERVER)
		if node.span.Kind == int(v1.Span_SPAN_KIND_SERVER) {
			kindWant = int(v1.Span_SPAN_KIND_CLIENT)
		}

		if nodes[0].span.Kind == kindWant {
			return nodes[0]
		}
		if nodes[1].span.Kind == kindWant {
			return nodes[1]
		}
	}

	return nil
}
