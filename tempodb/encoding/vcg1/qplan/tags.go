package qplan

import (
	"context"

	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

// translateTagToAttribute maps v1 tag names to typed TraceQL attributes.
var translateTagToAttribute = map[string]traceql.Attribute{
	vparquet5.LabelName:                   traceql.NewIntrinsic(traceql.IntrinsicName),
	vparquet5.LabelStatusCode:             traceql.NewIntrinsic(traceql.IntrinsicStatus),
	vparquet5.LabelTraceQLRootName:        traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan),
	vparquet5.LabelTraceQLRootServiceName: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService),
	vparquet5.LabelTraceID:                traceql.NewIntrinsic(traceql.IntrinsicTraceID),
	vparquet5.LabelSpanID:                 traceql.NewIntrinsic(traceql.IntrinsicSpanID),

	vparquet5.LabelServiceName:      traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, vparquet5.LabelServiceName),
	vparquet5.LabelCluster:          traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, vparquet5.LabelCluster),
	vparquet5.LabelNamespace:        traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, vparquet5.LabelNamespace),
	vparquet5.LabelPod:              traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, vparquet5.LabelPod),
	vparquet5.LabelContainer:        traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, vparquet5.LabelContainer),
	vparquet5.LabelK8sNamespaceName: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, vparquet5.LabelK8sNamespaceName),
	vparquet5.LabelK8sClusterName:   traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, vparquet5.LabelK8sClusterName),
	vparquet5.LabelK8sPodName:       traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, vparquet5.LabelK8sPodName),
	vparquet5.LabelK8sContainerName: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, vparquet5.LabelK8sContainerName),
	vparquet5.LabelHTTPMethod:       traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, vparquet5.LabelHTTPMethod),
	vparquet5.LabelHTTPUrl:          traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, vparquet5.LabelHTTPUrl),
	vparquet5.LabelHTTPStatusCode:   traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, vparquet5.LabelHTTPStatusCode),
}

// tagColumn identifies a fixed structured column holding an intrinsic's values.
type tagColumn struct {
	table  int
	column int
}

// intrinsicTagCols maps TraceQL intrinsics to their structured CG tracing columns.
var intrinsicTagCols = map[traceql.Intrinsic]tagColumn{
	traceql.IntrinsicName:            {cgtrace.TSpans, cgtrace.SpName},
	traceql.IntrinsicStatus:          {cgtrace.TSpans, cgtrace.SpStatusCode},
	traceql.IntrinsicStatusMessage:   {cgtrace.TSpans, cgtrace.SpStatusMessage},
	traceql.IntrinsicDuration:        {cgtrace.TSpans, cgtrace.SpDuration},
	traceql.IntrinsicKind:            {cgtrace.TSpans, cgtrace.SpKind},
	traceql.IntrinsicSpanID:          {cgtrace.TSpans, cgtrace.SpSpanID},
	traceql.IntrinsicParentID:        {cgtrace.TSpans, cgtrace.SpParentSpanID},
	traceql.IntrinsicSpanStartTime:   {cgtrace.TSpans, cgtrace.SpStart},
	traceql.IntrinsicNestedSetLeft:   {cgtrace.TSpans, cgtrace.SpNestedLeft},
	traceql.IntrinsicNestedSetRight:  {cgtrace.TSpans, cgtrace.SpNestedRight},
	traceql.IntrinsicNestedSetParent: {cgtrace.TSpans, cgtrace.SpParentID},
	traceql.IntrinsicChildCount:      {cgtrace.TSpans, cgtrace.SpChildCount},
	traceql.IntrinsicSpanMultiplier:  {cgtrace.TSpans, cgtrace.SpTraceState},

	traceql.IntrinsicTraceRootService: {cgtrace.TTraces, cgtrace.TrRootService},
	traceql.IntrinsicTraceRootSpan:    {cgtrace.TTraces, cgtrace.TrRootSpan},
	traceql.IntrinsicTraceDuration:    {cgtrace.TTraces, cgtrace.TrDuration},
	traceql.IntrinsicTraceID:          {cgtrace.TTraces, cgtrace.TrTraceID},
	traceql.IntrinsicTraceStartTime:   {cgtrace.TTraces, cgtrace.TrStart},

	traceql.IntrinsicEventName:           {cgtrace.TEvents, cgtrace.EvName},
	traceql.IntrinsicEventTimeSinceStart: {cgtrace.TEvents, cgtrace.EvTime},
	traceql.IntrinsicLinkTraceID:         {cgtrace.TLinks, cgtrace.LnTraceID},
	traceql.IntrinsicLinkSpanID:          {cgtrace.TLinks, cgtrace.LnSpanID},

	traceql.IntrinsicInstrumentationName:    {cgtrace.TScopes, cgtrace.ScName},
	traceql.IntrinsicInstrumentationVersion: {cgtrace.TScopes, cgtrace.ScVersion},
}

// nonTraceQLTagCols maps legacy non-TraceQL tag names to their trace columns.
var nonTraceQLTagCols = map[string]tagColumn{
	vparquet5.LabelRootServiceName: {cgtrace.TTraces, cgtrace.TrRootService},
	vparquet5.LabelRootSpanName:    {cgtrace.TTraces, cgtrace.TrRootSpan},
}

// entityTagTables lists the tracing entity tables that carry semi-structured attributes,
// in SearchTags output order.
var entityTagTables = []struct {
	table int
	scope traceql.AttributeScope
}{
	{cgtrace.TResources, traceql.AttributeScopeResource},
	{cgtrace.TScopes, traceql.AttributeScopeInstrumentation},
	{cgtrace.TSpans, traceql.AttributeScopeSpan},
	{cgtrace.TEvents, traceql.AttributeScopeEvent},
	{cgtrace.TLinks, traceql.AttributeScopeLink},
}

// tagQueryContext holds per-request state for unfiltered tag name and tag value queries.
type tagQueryContext struct {
	ctx       context.Context
	request   *cg.Request
	semiZones *cgtrace.SemiZones
}

func newTagQueryContext(ctx context.Context, request *cg.Request) (*tagQueryContext, error) {
	semiZones, err := cgtrace.LoadSemiZones(request.F)
	if err != nil {
		return nil, err
	}
	return &tagQueryContext{
		ctx:       ctx,
		request:   request,
		semiZones: semiZones,
	}, nil
}

func (tagCtx *tagQueryContext) bytesRead() uint64 {
	return uint64(tagCtx.request.Stats().Bytes)
}

// SearchTags reports all attribute tag names present in request within scope (footer-only, 0 data I/O).
func SearchTags(ctx context.Context, request *cg.Request, scope traceql.AttributeScope, callback common.TagsCallback, metricsCallback common.MetricsCallback) error {
	tagCtx, err := newTagQueryContext(ctx, request)
	if err != nil {
		return err
	}
	defer func() { metricsCallback(tagCtx.bytesRead()) }()
	return tagCtx.searchTags(scope, func(tagName string, tagScope traceql.AttributeScope) bool {
		callback(tagName, tagScope)
		return false
	})
}

func (tagCtx *tagQueryContext) searchTags(scope traceql.AttributeScope, callback func(string, traceql.AttributeScope) bool) error {
	footer := tagCtx.request.F
	for _, entry := range entityTagTables {
		if scope != traceql.AttributeScopeNone && scope != entry.scope {
			continue
		}
		if entry.table == cgtrace.TResources {
			if tagCtx.request.Rows(cgtrace.TResources) > 0 && callback(vparquet5.LabelServiceName, entry.scope) {
				return nil
			}
		}
		kmSection, ok := tableToKeyMajorSection(entry.table)
		if !ok || kmSection >= len(footer.Keys) {
			continue
		}
		for _, key := range footer.Keys[kmSection] {
			if callback(key, entry.scope) {
				return nil
			}
		}
	}
	return nil
}

// SearchTagValues reports all string-encoded values of tagName present in request.
func SearchTagValues(ctx context.Context, request *cg.Request, tagName string, callback common.TagValuesCallback, metricsCallback common.MetricsCallback) error {
	attribute, ok := translateTagToAttribute[tagName]
	if !ok {
		attribute = traceql.NewAttribute(tagName)
	}
	return SearchTagValuesV2(ctx, request, attribute, func(val traceql.Static) bool {
		return callback(val.EncodeToString(false))
	}, metricsCallback)
}

// SearchTagValuesV2 reports all typed values of attribute present in request.
func SearchTagValuesV2(ctx context.Context, request *cg.Request, attribute traceql.Attribute, callback common.TagValuesCallbackV2, metricsCallback common.MetricsCallback) error {
	tagCtx, err := newTagQueryContext(ctx, request)
	if err != nil {
		return err
	}
	defer func() { metricsCallback(tagCtx.bytesRead()) }()
	_, err = tagCtx.searchTagValues(attribute, callback)
	return err
}

func (tagCtx *tagQueryContext) searchTagValues(attribute traceql.Attribute, callback func(traceql.Static) bool) (bool, error) {
	if attribute.Intrinsic != traceql.IntrinsicNone {
		colSpec, ok := intrinsicTagCols[attribute.Intrinsic]
		if !ok {
			return false, nil
		}
		if attribute.Intrinsic == traceql.IntrinsicParentID {
			return tagCtx.parentIDValues(callback)
		}
		return tagCtx.columnValues(colSpec, callback)
	}
	if colSpec, ok := nonTraceQLTagCols[attribute.Name]; ok {
		return tagCtx.columnValues(colSpec, callback)
	}
	unscoped := attribute.Scope == traceql.AttributeScopeNone
	if attribute.Name == vparquet5.LabelServiceName && (unscoped || attribute.Scope == traceql.AttributeScopeResource) {
		if stop, err := tagCtx.columnValues(tagColumn{cgtrace.TResources, cgtrace.ResServiceName}, callback); stop || err != nil {
			return stop, err
		}
	}
	candidates := []struct {
		table   int
		include bool
	}{
		{cgtrace.TResources, unscoped || attribute.Scope == traceql.AttributeScopeResource},
		{cgtrace.TSpans, unscoped || attribute.Scope == traceql.AttributeScopeSpan},
		{cgtrace.TScopes, unscoped || attribute.Scope == traceql.AttributeScopeInstrumentation},
		{cgtrace.TEvents, attribute.Scope == traceql.AttributeScopeEvent},
		{cgtrace.TLinks, attribute.Scope == traceql.AttributeScopeLink},
	}
	for _, candidate := range candidates {
		if !candidate.include {
			continue
		}
		if stop, err := tagCtx.keyMajorValues(candidate.table, attribute.Name, callback); stop || err != nil {
			return stop, err
		}
	}
	return false, nil
}

// columnValues reports distinct values of a fixed structured column using chunk dictionaries
// for byte-array columns and decoded pages otherwise.
func (tagCtx *tagQueryContext) columnValues(colSpec tagColumn, callback func(traceql.Static) bool) (bool, error) {
	rowCount := tagCtx.request.Rows(colSpec.table)
	stopped := false
	err := cgtrace.VisitColumn(tagCtx.ctx, tagCtx.request, colSpec.table, colSpec.column, 0, rowCount, true, func(source cgtrace.ColumnSource) bool {
		for _, entry := range source.Entries {
			if callback(traceql.NewStaticString(string(entry))) {
				stopped = true
				return true
			}
		}
		if page := source.Page; page != nil {
			for idx := source.Lo; idx < source.Hi; idx++ {
				if page.IsNull(idx) {
					continue
				}
				if callback(staticFromCGValues(page, idx, source.Dict)) {
					stopped = true
					return true
				}
			}
		}
		return false
	})
	return stopped, err
}

func staticFromCGValues(values *cg.Values, rowIdx int, dict *cg.Dict) traceql.Static {
	switch values.Phys {
	case cg.PhysBytes:
		return traceql.NewStaticString(string(values.Bytes(rowIdx, dict)))
	case cg.PhysBool:
		return traceql.NewStaticBool(values.Bools[rowIdx])
	case cg.PhysDouble:
		return traceql.NewStaticFloat(values.Floats[rowIdx])
	default:
		return traceql.NewStaticInt(int(values.Ints[rowIdx]))
	}
}

// parentIDValues reports every span's parent span ID, deriving it where the stored column is null.
func (tagCtx *tagQueryContext) parentIDValues(callback func(traceql.Static) bool) (bool, error) {
	iter := newWindowIter(tagCtx.request, tagCtx.semiZones)
	for {
		win, err := iter.next(tagCtx.ctx)
		if err != nil || win == nil {
			return false, err
		}
		loader := newLoader(win)
		for _, col := range []int{cgtrace.SpParentSpanID, cgtrace.SpParentID, cgtrace.SpNestedLeft, cgtrace.SpSpanID} {
			loader.allRows(cgtrace.TSpans, col)
		}
		loader.allRows(cgtrace.TTraces, cgtrace.TrFirstSpan)
		if err := loader.exec(tagCtx.ctx); err != nil {
			return false, err
		}
		parentCursor, err := win.cursor(cgtrace.TSpans, cgtrace.SpParentSpanID)
		if err != nil {
			return false, err
		}
		var missingRows []uint32
		for row := win.lo[cgtrace.TSpans]; row < win.hi[cgtrace.TSpans]; row++ {
			if _, ok := parentCursor.bytes(row); !ok {
				missingRows = append(missingRows, row)
			}
		}
		if parentCursor.err != nil {
			return false, parentCursor.err
		}
		var derived map[uint32][]byte
		if len(missingRows) > 0 {
			if derived, err = deriveParentIDs(tagCtx.ctx, tagCtx.request, missingRows); err != nil {
				return false, err
			}
		}
		for row := win.lo[cgtrace.TSpans]; row < win.hi[cgtrace.TSpans]; row++ {
			parentBytes, ok := parentCursor.bytes(row)
			if parentCursor.err != nil {
				return false, parentCursor.err
			}
			if !ok {
				parentBytes = derived[row]
			}
			if callback(traceql.NewStaticString(string(parentBytes))) {
				return true, nil
			}
		}
		win.dropPages()
	}
}

// keyMajorValues reports distinct values of key on entityTable directly from its key-major runs.
func (tagCtx *tagQueryContext) keyMajorValues(entityTable int, key string, callback func(traceql.Static) bool) (bool, error) {
	kmSection, ok := tableToKeyMajorSection(entityTable)
	if !ok {
		return false, nil
	}
	keyID, found := tagCtx.request.F.KeyID(kmSection, key)
	if !found {
		return false, nil
	}
	flushes, err := tagCtx.request.Km(kmSection)
	if err != nil {
		return false, err
	}
	var runRefs []cg.RunRef
	for flushIdx := range flushes {
		flush := &flushes[flushIdx]
		startRun, endRun := flush.KeyRuns(keyID)
		for runIdx := startRun; runIdx < endRun; runIdx++ {
			if flush.Runs[runIdx].VCol == cg.VColNone {
				continue
			}
			runRefs = append(runRefs, cg.RunRef{Km: kmSection, Flush: flushIdx, Run: runIdx})
		}
	}
	const batchSize = 64
	for offset := 0; offset < len(runRefs); offset += batchSize {
		runBatch, err := cgtrace.RunDistinct(tagCtx.ctx, tagCtx.request, runRefs[offset:min(offset+batchSize, len(runRefs))])
		if err != nil {
			return false, err
		}
		for _, runValues := range runBatch {
			if len(runValues.Entries) > 0 {
				for _, entry := range runValues.Entries {
					if callback(traceql.NewStaticString(string(entry))) {
						return true, nil
					}
				}
				continue
			}
			if values := runValues.Vals; values != nil {
				for rowIdx := 0; rowIdx < values.N; rowIdx++ {
					if !values.IsNull(rowIdx) && callback(staticFromCGValues(values, rowIdx, runValues.Dict)) {
						return true, nil
					}
				}
			}
		}
	}
	return false, nil
}
