package vcg1

import (
	"context"
	"sort"

	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

// Tag search follows vparquet5 (block_search_tags.go): the same scopes, intrinsic and
// well-known columns and dedicated-column rules. Every attribute key of a level is in the
// footer's key dictionary and every value of a key is in that key's scan-copy runs, so
// unfiltered tag names cost the footer and the values of a key cost its runs' dictionaries
// (or value buffers). vparquet5 stores dedicated attributes in their own columns; CG keeps
// them as ordinary attributes, so the union vparquet5 reads (dedicated column + generic
// attributes) is every entry of the key.

// translateTagToAttribute is vparquet5's mapping of v1 tag names.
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

// tagCol is a fixed column holding an intrinsic's values.
type tagCol struct{ t, c int }

// intrinsicTagCols are vparquet5's intrinsicColumnLookups columns (IntrinsicParentID is
// derived where the writer left it null).
var intrinsicTagCols = map[traceql.Intrinsic]tagCol{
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

// nonTraceQLTagCols are vparquet5's nonTraceQLAttributes.
var nonTraceQLTagCols = map[string]tagCol{
	vparquet5.LabelRootServiceName: {cgtrace.TTraces, cgtrace.TrRootService},
	vparquet5.LabelRootSpanName:    {cgtrace.TTraces, cgtrace.TrRootSpan},
}

// tagLevels are the attribute levels in vparquet5's SearchTags order.
var tagLevels = []struct {
	l     int
	scope traceql.AttributeScope
}{
	{cgtrace.LResource, traceql.AttributeScopeResource},
	{cgtrace.LScope, traceql.AttributeScopeInstrumentation},
	{cgtrace.LSpan, traceql.AttributeScopeSpan},
	{cgtrace.LEvent, traceql.AttributeScopeEvent},
	{cgtrace.LLink, traceql.AttributeScopeLink},
}

// tagReq holds the per-request state for tag name and tag value queries.
type tagReq struct {
	ctx   context.Context
	q     *cg.Request
	sz    *cgtrace.SemiZones
	whole bool
}

func (b *backendBlock) tagRequest(ctx context.Context, opts common.SearchOptions) (*tagReq, error) {
	q, err := b.request(ctx, opts)
	if err != nil {
		return nil, err
	}
	sz, err := cgtrace.LoadSemiZones(q.F)
	if err != nil {
		return nil, err
	}
	r := &tagReq{ctx: ctx, q: q, sz: sz, whole: true}
	return r, nil
}

func (r *tagReq) bytes() uint64 { return uint64(r.q.Stats().Bytes) }

// rows is the file-row range of tracing table t (t < 7).
func (r *tagReq) rows(t int) (uint32, uint32) { return 0, r.q.Rows(t) }

func (b *backendBlock) SearchTags(ctx context.Context, scope traceql.AttributeScope, cb common.TagsCallback, mcb common.MetricsCallback, opts common.SearchOptions) error {
	r, err := b.tagRequest(ctx, opts)
	if err != nil {
		return err
	}
	defer func() { mcb(r.bytes()) }()
	return r.searchTags(scope, func(t string, s traceql.AttributeScope) bool { cb(t, s); return false })
}

func (r *tagReq) searchTags(scope traceql.AttributeScope, cb func(string, traceql.AttributeScope) bool) error {
	for _, tl := range tagLevels {
		if scope != traceql.AttributeScopeNone && scope != tl.scope {
			continue
		}
		if tl.l == cgtrace.LResource {
			// the well-known column has a value for every resource
			if lo, hi := r.rows(cgtrace.TResources); hi > lo && cb(vparquet5.LabelServiceName, tl.scope) {
				return nil
			}
		}
		keys, err := r.levelKeys(tl.l)
		if err != nil {
			return err
		}
		for _, k := range keys {
			if cb(k, tl.scope) {
				return nil
			}
		}
	}
	return nil
}

// levelKeys are the generic attribute keys vparquet5 lists for level l in the request's range.
// Span and resource levels also list their dedicated columns, so every key counts; event
// dedicated columns are not listed, so an event key routed to one counts only for entries of
// another type (vparquet5's generic event attributes).
func (r *tagReq) levelKeys(l int) ([]string, error) {
	f := r.q.F
	if l >= len(f.Keys) {
		return nil, nil
	}
	var keys []string
	if r.whole {
		keys = f.Keys[l]
	} else {
		ta := cgtrace.AttrsTable(l)
		olo, ohi := r.rows(cgtrace.OwnerTable[l])
		iv, err := cgtrace.SortedBounds(r.ctx, r.q, ta, cg.AtRow, cg.Interval{Lo: olo, Hi: ohi})
		if err != nil {
			return nil, err
		}
		lo, hi := iv.Lo, iv.Hi
		seen := map[string]struct{}{}
		err = cgtrace.VisitColumn(r.q, r.ctx, ta, cg.AtKey, lo, hi, true, func(src cgtrace.ColumnSource) bool {
			add := func(b []byte) {
				if _, ok := seen[string(b)]; !ok {
					seen[string(b)] = struct{}{}
				}
			}
			for _, e := range src.Entries {
				add(e)
			}
			if v := src.Page; v != nil {
				for i := src.Lo; i < src.Hi; i++ {
					if !v.IsNull(i) {
						add(v.Bytes(i, src.Dict))
					}
				}
			}
			return false
		})
		if err != nil {
			return nil, err
		}
		keys = make([]string, 0, len(seen))
		for k := range seen {
			keys = append(keys, k)
		}
		sort.Strings(keys)
	}
	return keys, nil
}

// kmHas reports whether key has a scan-copy entry of a value type keep accepts among the
// owners of the request's range.
func (r *tagReq) kmHas(l int, key string, keep func(uint8) bool) (bool, error) {
	full, part, err := r.keyRuns(l, key, keep, false)
	if err != nil || len(full) > 0 || len(part) == 0 {
		return len(full) > 0, err
	}
	lo, hi := r.rows(cgtrace.OwnerTable[l])
	if err := r.q.Load(r.ctx, nil, part); err != nil {
		return false, err
	}
	for _, ref := range part {
		rd := r.q.Run(ref)
		i := sort.Search(len(rd.Rows), func(i int) bool { return rd.Rows[i] >= lo })
		r.q.DropRun(ref)
		if i < len(rd.Rows) && rd.Rows[i] < hi {
			return true, nil
		}
	}
	return false, nil
}

// keyRuns are the scan-copy runs of key at level l, of value types keep accepts, in flushes
// meeting the request's owners: those of flushes wholly inside the range, and the others.
func (r *tagReq) keyRuns(l int, key string, keep func(uint8) bool, values bool) (full, part []cg.RunRef, err error) {
	id, ok := r.q.F.KeyID(l, key)
	if !ok {
		return nil, nil, nil
	}
	km, err := r.q.Km(l)
	if err != nil {
		return nil, nil, err
	}
	lo, hi := r.rows(cgtrace.OwnerTable[l])
	for fi := range km {
		fl := &km[fi]
		if fl.Row0 >= hi || fl.Row0+fl.Rows <= lo {
			continue
		}
		inside := fl.Row0 >= lo && fl.Row0+fl.Rows <= hi
		a, b := fl.KeyRuns(id)
		for i := a; i < b; i++ {
			run := &fl.Runs[i]
			if !keep(run.VType) || (values && run.VCol == cg.VColNone) {
				continue
			}
			ref := cg.RunRef{Km: l, Flush: fi, Run: i}
			if inside {
				full = append(full, ref)
			} else {
				part = append(part, ref)
			}
		}
	}
	return full, part, nil
}

func (b *backendBlock) SearchTagValues(ctx context.Context, tag string, cb common.TagValuesCallback, mcb common.MetricsCallback, opts common.SearchOptions) error {
	att, ok := translateTagToAttribute[tag]
	if !ok {
		att = traceql.NewAttribute(tag)
	}
	return b.SearchTagValuesV2(ctx, att, func(v traceql.Static) bool {
		cb(v.EncodeToString(false))
		return false
	}, mcb, opts)
}

func (b *backendBlock) SearchTagValuesV2(ctx context.Context, tag traceql.Attribute, cb common.TagValuesCallbackV2, mcb common.MetricsCallback, opts common.SearchOptions) error {
	r, err := b.tagRequest(ctx, opts)
	if err != nil {
		return err
	}
	defer func() { mcb(r.bytes()) }()
	_, err = r.searchTagValues(tag, cb)
	return err
}

// searchTagValues reports every value of tag in the request's range (duplicates possible, as
// vparquet5's per-row-group reads) and whether cb stopped it.
func (r *tagReq) searchTagValues(tag traceql.Attribute, cb func(traceql.Static) bool) (bool, error) {
	if tag.Intrinsic != traceql.IntrinsicNone {
		c, ok := intrinsicTagCols[tag.Intrinsic]
		if !ok {
			return false, nil
		}
		if tag.Intrinsic == traceql.IntrinsicParentID {
			return r.parentIDValues(cb)
		}
		return r.columnValues(c, cb)
	}
	if c, ok := nonTraceQLTagCols[tag.Name]; ok {
		return r.columnValues(c, cb)
	}
	unscoped := tag.Scope == traceql.AttributeScopeNone
	if tag.Name == vparquet5.LabelServiceName && (unscoped || tag.Scope == traceql.AttributeScopeResource) {
		if stop, err := r.columnValues(tagCol{cgtrace.TResources, cgtrace.ResServiceName}, cb); stop || err != nil {
			return stop, err
		}
	}
	all := func(uint8) bool { return true }
	levels := []struct {
		l    int
		ok   bool
		keep func(uint8) bool
	}{
		{cgtrace.LResource, unscoped || tag.Scope == traceql.AttributeScopeResource, all},
		{cgtrace.LSpan, unscoped || tag.Scope == traceql.AttributeScopeSpan, all},
		{cgtrace.LScope, unscoped || tag.Scope == traceql.AttributeScopeInstrumentation, all},
		{cgtrace.LEvent, tag.Scope == traceql.AttributeScopeEvent, all},
		{cgtrace.LLink, tag.Scope == traceql.AttributeScopeLink, all},
	}
	for _, lv := range levels {
		if !lv.ok {
			continue
		}
		keep := lv.keep
		if stop, err := r.kmValues(lv.l, tag.Name, keep, cb); stop || err != nil {
			return stop, err
		}
	}
	return false, nil
}

// columnValues reports the values of a fixed column in the range: chunk dictionaries for
// byte-array columns, decoded pages otherwise.
func (r *tagReq) columnValues(c tagCol, cb func(traceql.Static) bool) (bool, error) {
	lo, hi := r.rows(c.t)
	stop := false
	err := cgtrace.VisitColumn(r.q, r.ctx, c.t, c.c, lo, hi, true, func(src cgtrace.ColumnSource) bool {
		for _, e := range src.Entries {
			if cb(traceql.NewStaticString(bstr(e))) {
				stop = true
				return true
			}
		}
		if v := src.Page; v != nil {
			for i := src.Lo; i < src.Hi; i++ {
				if v.IsNull(i) {
					continue
				}
				if cb(staticOfValues(v, i, src.Dict)) {
					stop = true
					return true
				}
			}
		}
		return false
	})
	return stop, err
}

// staticOfValues is vparquet5's tag value of a raw column value (callback): strings, ints,
// floats and bools by physical type.
func staticOfValues(v *cg.Values, i int, d *cg.Dict) traceql.Static {
	switch v.Phys {
	case cg.PhysBytes:
		return traceql.NewStaticString(bstr(v.Bytes(i, d)))
	case cg.PhysBool:
		return traceql.NewStaticBool(v.Bools[i])
	case cg.PhysDouble:
		return traceql.NewStaticFloat(v.Floats[i])
	default:
		return traceql.NewStaticInt(int(v.Ints[i]))
	}
}

// parentIDValues reports every span's parent span id (derived where the writer left it null).
func (r *tagReq) parentIDValues(cb func(traceql.Static) bool) (bool, error) {
	wit := newWindowIter(r.q, r.sz)
	for {
		w, err := wit.next(r.ctx)
		if err != nil || w == nil {
			return false, err
		}
		ld := newLoader(w)
		for _, c := range []int{cgtrace.SpParentSpanID, cgtrace.SpParentID, cgtrace.SpNestedLeft, cgtrace.SpSpanID} {
			ld.allRows(cgtrace.TSpans, c)
		}
		ld.allRows(cgtrace.TTraces, cgtrace.TrFirstSpan)
		if err := ld.exec(r.ctx); err != nil {
			return false, err
		}
		cur, err := w.cursor(cgtrace.TSpans, cgtrace.SpParentSpanID)
		if err != nil {
			return false, err
		}
		pid, err := newParentIDs(w)
		if err != nil {
			return false, err
		}
		for o := w.lo[cgtrace.TSpans]; o < w.hi[cgtrace.TSpans]; o++ {
			b, ok := cur.bytes(o)
			if !ok {
				b = pid.derive(o)
			}
			if cb(traceql.NewStaticString(bstr(b))) {
				return true, nil
			}
		}
		w.dropPages()
	}
	return false, nil
}

// kmValues reports the values of key's scan-copy runs (of value types keep accepts) for the
// owners in the range: a run of a flush inside the range by its dictionary or value buffer
// alone, a run of a flush crossing the range's ends decoded whole and filtered by owner.
func (r *tagReq) kmValues(l int, key string, keep func(uint8) bool, cb func(traceql.Static) bool) (bool, error) {
	full, part, err := r.keyRuns(l, key, keep, true)
	if err != nil {
		return false, err
	}
	const batch = 64
	for i := 0; i < len(full); i += batch {
		rvs, err := cgtrace.RunDistinct(r.q, r.ctx, full[i:min(i+batch, len(full))])
		if err != nil {
			return false, err
		}
		for _, rv := range rvs {
			for _, e := range rv.Entries {
				if cb(traceql.NewStaticString(bstr(e))) {
					return true, nil
				}
			}
			if v := rv.Vals; v != nil {
				for j := 0; j < v.N; j++ {
					if !v.IsNull(j) && cb(staticOfValues(v, j, rv.Dict)) {
						return true, nil
					}
				}
			}
		}
	}
	lo, hi := r.rows(cgtrace.OwnerTable[l])
	for i := 0; i < len(part); i += batch {
		refs := part[i:min(i+batch, len(part))]
		if err := r.q.Load(r.ctx, nil, refs); err != nil {
			return false, err
		}
		for _, ref := range refs {
			rd := r.q.Run(ref)
			r.q.DropRun(ref)
			if rd.Vals == nil {
				continue
			}
			j := sort.Search(len(rd.Rows), func(i int) bool { return rd.Rows[i] >= lo })
			for ; j < len(rd.Rows) && rd.Rows[j] < hi; j++ {
				if !rd.Vals.IsNull(j) && cb(staticOfValues(rd.Vals, j, rd.Dict)) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
