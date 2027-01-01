// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package spanpruningprocessor // import "github.com/open-telemetry/opentelemetry-collector-contrib/processor/spanpruningprocessor"

import (
	"encoding/binary"
	"math/rand/v2"
	"sort"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

// aggregationGroup captures the spans to aggregate along with execution
// metadata (tree depth, preassigned summary ID, and attribute loss info).
type aggregationGroup struct {
	nodes                  []*spanNode            // nodes to aggregate (replaces []spanInfo for efficiency)
	depth                  int                    // tree depth (0 = leaf, 1 = parent of leaf, etc.)
	summarySpanID          pcommon.SpanID         // SpanID of the summary span (assigned before creation)
	lossInfo               attributeLossSummary   // attribute loss info (diverse + missing)
	templateNode           *spanNode              // node to use as summary template (longest duration)
	outlierAnalysis        *outlierAnalysisResult // outlier analysis results
	preservedOutliers      []*spanNode            // outliers to keep as individual spans
	exemplars              []*spanNode            // randomly sampled exemplars to keep as siblings of the summary
	exemplarPopulationSize int                    // full group size (N), denominator for exemplar threshold composition
	exemplarSampleSize     int                    // trees drawn from the group (D), numerator for exemplar threshold composition
}

// aggregationPlan orders aggregation groups for top-down execution and
// carries precomputed summary span IDs.
type aggregationPlan struct {
	groups []aggregationGroup
}

// findLongestDurationNode returns the node with the longest duration.
func findLongestDurationNode(nodes []*spanNode) *spanNode {
	if len(nodes) == 0 {
		return nil
	}
	longest := nodes[0] // #nosec G602 -- len==0 is both returned above
	// pcommon.Timestamp is uint64 nanoseconds; direct subtraction avoids
	// creating intermediate time.Time objects (2 per span otherwise).
	longestDuration := int64(longest.span.EndTimestamp()) - int64(longest.span.StartTimestamp())
	for _, node := range nodes[1:] { // #nosec G602 -- len==0 is both returned above
		duration := int64(node.span.EndTimestamp()) - int64(node.span.StartTimestamp())
		if duration > longestDuration {
			longest = node
			longestDuration = duration
		}
	}
	return longest
}

// generateSpanID produces a non-cryptographic span ID suitable for summary
// spans; uniqueness is sufficient, not randomness strength.
func generateSpanID() pcommon.SpanID {
	var id [8]byte
	binary.BigEndian.PutUint64(id[:], rand.Uint64())
	return pcommon.SpanID(id)
}

// buildAggregationPlan sorts aggregation groups by depth (parents before
// children) and preassigns summary SpanIDs to avoid conflicts during writes.
func (*spanPruningProcessor) buildAggregationPlan(groups map[string]aggregationGroup) aggregationPlan {
	// Convert map to slice with pre-allocation
	groupSlice := make([]aggregationGroup, 0, len(groups))
	for key := range groups {
		groupSlice = append(groupSlice, groups[key])
	}

	// Sort by depth descending (highest depth first = top-down)
	sort.Slice(groupSlice, func(i, j int) bool {
		return groupSlice[i].depth > groupSlice[j].depth
	})

	// Pre-assign SpanIDs for all summary spans
	for i := range groupSlice {
		groupSlice[i].summarySpanID = generateSpanID()
	}

	return aggregationPlan{groups: groupSlice}
}

// executeAggregations performs the top-down creation of summary spans, removes
// originals using the tree's markedForRemoval flags, and returns the number of
// pruned spans.
func (p *spanPruningProcessor) executeAggregations(plan aggregationPlan, tree *traceTree) int {
	prunedCount := 0
	prefix := p.config.AggregationAttributePrefix

	for i := range plan.groups {
		group := &plan.groups[i]
		// Calculate statistics and time range in single pass
		data := p.calculateAggregationData(group.nodes)

		// Determine the parent SpanID for the summary span.
		// Walk the tree: if the parent node was already replaced by a summary
		// span (from a higher-depth group), use that replacement ID.
		summaryParentID := group.nodes[0].span.ParentSpanID()
		if parentNode := group.nodes[0].parent; parentNode != nil && !parentNode.replacementSpanID.IsEmpty() {
			summaryParentID = parentNode.replacementSpanID
		}

		// Create summary span with correct parent
		p.createSummarySpanWithParent(*group, data, summaryParentID)

		// Mark preserved outliers with reference to summary span.
		for _, outlier := range group.preservedOutliers {
			// Outliers become siblings of the summary span.
			outlier.span.SetParentSpanID(summaryParentID)
			outlier.span.Attributes().PutBool(prefix+"is_preserved_outlier", true)
			outlier.span.Attributes().PutStr(prefix+"summary_span_id", group.summarySpanID.String())
		}

		// Mark randomly sampled exemplars with reference to summary span and
		// update their CPS sampling threshold to reflect the additional
		// sampling step (K kept of N).
		for _, exemplar := range group.exemplars {
			// Exemplars become siblings of the summary span.
			exemplar.span.SetParentSpanID(summaryParentID)
			updateExemplarThreshold(exemplar.span, group.exemplarSampleSize, group.exemplarPopulationSize)
			exemplar.span.Attributes().PutBool(prefix+"is_exemplar", true)
			exemplar.span.Attributes().PutStr(prefix+"summary_span_id", group.summarySpanID.String())
		}

		// Record replacement span ID on each node so child groups can find it
		for _, node := range group.nodes {
			node.replacementSpanID = group.summarySpanID
		}
		prunedCount += len(group.nodes)
	}

	// Collect unique ScopeSpans that contain marked nodes, then remove in a
	// single pass per ScopeSpans using the tree's flags set during analysis.
	seen := make(map[ptrace.ScopeSpans]struct{})
	for _, node := range tree.nodeByID {
		if node.markedForRemoval {
			seen[node.scopeSpans] = struct{}{}
		}
	}
	for scopeSpans := range seen {
		scopeSpans.Spans().RemoveIf(func(span ptrace.Span) bool {
			n, ok := tree.nodeByID[span.SpanID()]
			return ok && n.markedForRemoval
		})
	}

	return prunedCount
}

// createSummarySpanWithParent builds the summary span for an aggregation
// group, wiring it under the provided parent SpanID and attaching stats
// and attribute-loss annotations.
func (p *spanPruningProcessor) createSummarySpanWithParent(group aggregationGroup, data aggregationData, parentSpanID pcommon.SpanID) ptrace.Span {
	// Use the template node (longest duration span) as a template
	templateNode := group.templateNode
	templateSpan := templateNode.span
	scopeSpans := templateNode.scopeSpans

	// Create new span in the same ScopeSpans as the first span
	newSpan := scopeSpans.Spans().AppendEmpty()

	// Copy basic properties from template
	newSpan.SetName(templateSpan.Name())
	newSpan.SetTraceID(templateSpan.TraceID())
	newSpan.SetSpanID(group.summarySpanID)
	newSpan.SetParentSpanID(parentSpanID)
	newSpan.SetKind(templateSpan.Kind())

	// Set timestamps from aggregation data
	newSpan.SetStartTimestamp(data.earliestStart)
	newSpan.SetEndTimestamp(data.latestEnd)

	// Copy attributes from template
	templateSpan.Attributes().CopyTo(newSpan.Attributes())

	// Copy status from template
	templateSpan.Status().CopyTo(newSpan.Status())

	// Copy TraceState from template for Consistent Probability Sampling compatibility
	newSpan.TraceState().FromRaw(templateSpan.TraceState().AsRaw())

	// Copy events and links from template
	templateSpan.Events().CopyTo(newSpan.Events())
	templateSpan.Links().CopyTo(newSpan.Links())

	// Add aggregation statistics as attributes
	prefix := p.config.AggregationAttributePrefix
	newSpan.Attributes().PutBool(prefix+"is_summary", true)
	newSpan.Attributes().PutInt(prefix+"span_count", data.count)
	newSpan.Attributes().PutInt(prefix+"duration_min_ns", int64(data.minDuration))
	newSpan.Attributes().PutInt(prefix+"duration_max_ns", int64(data.maxDuration))
	newSpan.Attributes().PutInt(prefix+"duration_total_ns", int64(data.sumDuration))
	if data.count > 0 {
		newSpan.Attributes().PutInt(prefix+"duration_avg_ns", int64(data.sumDuration)/data.count)
	}

	// Add outlier analysis attributes when enabled.
	if group.outlierAnalysis != nil {
		newSpan.Attributes().PutInt(prefix+"duration_median_ns", int64(group.outlierAnalysis.median))

		if len(group.outlierAnalysis.correlations) > 0 {
			newSpan.Attributes().PutStr(prefix+"outlier_correlated_attributes", formatCorrelations(group.outlierAnalysis.correlations))
		}

		// Track preserved outliers.
		if len(group.preservedOutliers) > 0 {
			newSpan.Attributes().PutInt(prefix+"preserved_outlier_count", int64(len(group.preservedOutliers)))

			// List preserved outlier span IDs.
			outlierIDs := newSpan.Attributes().PutEmptySlice(prefix + "preserved_outlier_span_ids")
			for _, outlier := range group.preservedOutliers {
				outlierIDs.AppendEmpty().SetStr(outlier.span.SpanID().String())
			}
		}
	}

	// Track sampled exemplars.
	if len(group.exemplars) > 0 {
		newSpan.Attributes().PutInt(prefix+"exemplar_count", int64(len(group.exemplars)))

		exemplarIDs := newSpan.Attributes().PutEmptySlice(prefix + "exemplar_span_ids")
		for _, exemplar := range group.exemplars {
			exemplarIDs.AppendEmpty().SetStr(exemplar.span.SpanID().String())
		}
	}

	// Add histogram attributes if enabled.
	if len(p.config.AggregationHistogramBuckets) > 0 {
		// Add bucket bounds in seconds.
		bucketBoundsSlice := newSpan.Attributes().PutEmptySlice(prefix + "histogram_bucket_bounds_s")
		for _, bucket := range p.config.AggregationHistogramBuckets {
			bucketBoundsSlice.AppendEmpty().SetDouble(float64(bucket) / float64(time.Second))
		}

		// Add cumulative bucket counts.
		bucketCountsSlice := newSpan.Attributes().PutEmptySlice(prefix + "histogram_bucket_counts")
		for _, count := range data.bucketCounts {
			bucketCountsSlice.AppendEmpty().SetInt(count)
		}
	}

	if len(group.lossInfo.diverse) > 0 {
		newSpan.Attributes().PutStr(prefix+"diverse_attributes", formatAttributeCardinality(group.lossInfo.diverse))
	}
	if len(group.lossInfo.missing) > 0 {
		newSpan.Attributes().PutStr(prefix+"missing_attributes", formatAttributeCardinality(group.lossInfo.missing))
	}

	return newSpan
}
