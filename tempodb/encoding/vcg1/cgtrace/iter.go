package cgtrace

import (
	"context"
	"errors"
	"fmt"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"unsafe"

	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

// DefaultIterWindowSpans is the target span count of a TraceIterator window.
const DefaultIterWindowSpans = 1 << 16

// TraceIterator walks the traces of a block in file (trace-ID) order and rebuilds each as a
// vParquet5 row.
//
// It streams every table sequentially, 1 page at a time (no anchors): each table holds its
// own cg.Request and drops previous pages (and rotates the Request on chunk boundaries) as
// rows advance, so memory is strictly bounded by ~1 page per table regardless of block or
// trace size. Key-major (scan copy) tables are not read.
//
// Not safe for concurrent use.
type TraceIterator struct {
	reader        *cg.Reader
	footer        *cg.Footer
	ctx           context.Context
	tableRequests [NumTables]*cg.Request
	currentChunk  [NumTables]int32
	prevPageFirst [NumTables]uint32
	rowStart      [NumTables]uint32
	rowEnd        [NumTables]uint32
	traceRow      uint32 // next trace row
	attrRow       [NumLevels]uint32
	elemRow       [NumLevels]uint32
	colCursors    [NumTables][]colCur
	stats         cg.Stats
	err           error

	byLeft map[int32][]byte

	attrs  slab[vparquet5.Attribute]
	strs   slab[string]
	ints   slab[int64]
	dbls   slab[float64]
	bools  slab[bool]
	sstats slab[vparquet5.ServiceStats]
	rss    slab[vparquet5.ResourceSpans]
	sss    slab[vparquet5.ScopeSpans]
	spans  slab[vparquet5.Span]
	events slab[vparquet5.Event]
	links  slab[vparquet5.Link]
}

// NewTraceIterator returns a page-streaming iterator over the block of f.
func NewTraceIterator(reader *cg.Reader, footer *cg.Footer, _ int) *TraceIterator {
	it := &TraceIterator{reader: reader, footer: footer, byLeft: map[int32][]byte{}}
	for t := 0; t < NumTables; t++ {
		it.currentChunk[t] = -1
		if t < len(footer.Rows) {
			it.rowEnd[t] = footer.Rows[t]
		}
	}
	return it
}

// Stats returns the backend requests issued so far.
func (it *TraceIterator) Stats() cg.Stats {
	s := it.stats
	for _, q := range it.tableRequests {
		if q != nil {
			s.Add(q.Stats())
		}
	}
	return s
}

// Close drops all open table requests and buffered pages.
func (it *TraceIterator) Close() { it.drop() }

func (it *TraceIterator) drop() {
	it.resetSlabs()
	for t, q := range it.tableRequests {
		if q != nil {
			it.stats.Add(q.Stats())
			it.tableRequests[t] = nil
		}
		it.colCursors[t] = nil
		it.currentChunk[t] = -1
		it.prevPageFirst[t] = 0
	}
}

func (it *TraceIterator) ensure(ctx context.Context) (bool, error) {
	if it.err != nil {
		return false, it.err
	}
	if it.traceRow >= it.rowEnd[TTraces] {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		it.err = err
		return false, err
	}
	it.ctx = ctx
	return true, nil
}

func (it *TraceIterator) initTableReq(t int) error {
	if it.tableRequests[t] != nil {
		it.stats.Add(it.tableRequests[t].Stats())
	}
	q := it.reader.NewRequestWithFooter(it.footer)
	it.tableRequests[t] = q
	cs := it.footer.Cols(t)
	it.colCursors[t] = make([]colCur, len(cs))
	for _, c := range it.footer.StoredCols(t) {
		col, err := q.Column(t, c)
		if err != nil {
			return err
		}
		it.colCursors[t][c].c = col
	}
	return nil
}

// loadTablePage ensures the page holding row r of table t is loaded for all stored columns of t,
// dropping earlier pages (and rotating the table's Request when advancing to a new chunk).
func (it *TraceIterator) loadTablePage(t, c int, r uint32) error {
	if it.tableRequests[t] == nil {
		if err := it.initTableReq(t); err != nil {
			return err
		}
	}
	col := it.colCursors[t][c].c
	if col == nil || col.Group == nil {
		return fmt.Errorf("%w: %s.%d", errNotLoaded, TableName(t), c)
	}
	pi := col.Group.PageOf(r)
	if pi < 0 {
		return fmt.Errorf("cgfile: %s row %d out of range", TableName(t), r)
	}
	pg := &col.Group.Pages[pi]
	if it.currentChunk[t] >= 0 && pg.Chunk != it.currentChunk[t] {
		if err := it.initTableReq(t); err != nil {
			return err
		}
		col = it.colCursors[t][c].c
		pg = &col.Group.Pages[pi]
		it.prevPageFirst[t] = 0
	} else if it.prevPageFirst[t] > 0 && pg.First > it.prevPageFirst[t] {
		it.tableRequests[t].DropPagesBefore(t, it.prevPageFirst[t])
	}

	stored := it.footer.StoredCols(t)
	sels := make([]cg.PageSel, 0, len(stored))
	for _, sc := range stored {
		scol := it.colCursors[t][sc].c
		if scol == nil || scol.Group == nil {
			continue
		}
		spi := scol.Group.PageOf(r)
		if spi >= 0 && scol.Values(spi) == nil {
			sels = append(sels, cg.PageSel{T: t, C: sc, Pages: []int{spi}})
		}
	}
	if len(sels) > 0 {
		if err := it.tableRequests[t].Load(it.ctx, sels, nil); err != nil {
			return err
		}
	}
	it.currentChunk[t] = pg.Chunk
	it.prevPageFirst[t] = pg.First
	return nil
}

// Peek returns the id of the next trace (nil at the end) without consuming it.
func (it *TraceIterator) Peek(ctx context.Context) ([]byte, error) {
	ok, err := it.ensure(ctx)
	if !ok || err != nil {
		return nil, err
	}
	b, _ := it.bytes(TTraces, TrTraceID, it.traceRow)
	return b, it.err
}

// Skip consumes the next trace.
func (it *TraceIterator) Skip(ctx context.Context) error {
	ok, err := it.ensure(ctx)
	if !ok || err != nil {
		return err
	}
	it.resetSlabs()
	it.trace(it.traceRow) // advances attribute/element cursors
	if it.err != nil {
		return it.err
	}
	it.traceRow++
	return nil
}

// Next rebuilds and consumes the next trace (nil at the end).
func (it *TraceIterator) Next(ctx context.Context) (*vparquet5.Trace, error) {
	ok, err := it.ensure(ctx)
	if !ok || err != nil {
		return nil, err
	}
	it.resetSlabs()
	tr := it.trace(it.traceRow)
	if it.err != nil {
		return nil, it.err
	}
	it.traceRow++
	return tr, nil
}

func (it *TraceIterator) resetSlabs() {
	it.attrs.reset()
	it.strs.reset()
	it.ints.reset()
	it.dbls.reset()
	it.bools.reset()
	it.sstats.reset()
	it.rss.reset()
	it.sss.reset()
	it.spans.reset()
	it.events.reset()
	it.links.reset()
}

// colCur reads a loaded column by file row, caching the current page.
type colCur struct {
	c      *cg.Column
	v      *cg.Values
	lo, hi uint32
}

var errNotLoaded = errors.New("cgfile: column not loaded")

func (it *TraceIterator) at(t, c int, r uint32) (*cg.Values, int, *cg.Column) {
	if it.colCursors[t] == nil {
		if err := it.loadTablePage(t, c, r); err != nil {
			it.fail(err)
			return nil, 0, nil
		}
	}
	k := &it.colCursors[t][c]
	if k.v == nil || r < k.lo || r >= k.hi {
		if k.c == nil {
			it.fail(fmt.Errorf("%w: %s.%d", errNotLoaded, TableName(t), c))
			return nil, 0, nil
		}
		v, i, err := k.c.At(r)
		if err != nil {
			if err := it.loadTablePage(t, c, r); err != nil {
				it.fail(err)
				return nil, 0, nil
			}
			k = &it.colCursors[t][c]
			v, i, err = k.c.At(r)
			if err != nil {
				it.fail(err)
				return nil, 0, nil
			}
		}
		k.v, k.lo, k.hi = v, v.First, v.First+uint32(v.N)
		return v, i, k.c
	}
	return k.v, int(r - k.lo), k.c
}

func (it *TraceIterator) fail(err error) {
	if it.err == nil {
		it.err = err
	}
}

func (it *TraceIterator) i64(t, c int, r uint32) int64 {
	v, i, _ := it.at(t, c, r)
	if v == nil || v.IsNull(i) {
		return 0
	}
	return v.Ints[i]
}

func (it *TraceIterator) bytes(t, c int, r uint32) ([]byte, bool) {
	v, i, col := it.at(t, c, r)
	if v == nil || v.IsNull(i) {
		return nil, false
	}
	return v.Bytes(i, col.Dict()), true
}

func (it *TraceIterator) str(t, c int, r uint32) string {
	b, _ := it.bytes(t, c, r)
	return zstr(b)
}

func (it *TraceIterator) f64(t, c int, r uint32) (float64, bool) {
	v, i, _ := it.at(t, c, r)
	if v == nil || v.IsNull(i) {
		return 0, false
	}
	return v.Floats[i], true
}

func (it *TraceIterator) bool(t, c int, r uint32) (bool, bool) {
	v, i, _ := it.at(t, c, r)
	if v == nil || v.IsNull(i) {
		return false, false
	}
	return v.Bools[i], true
}

func (it *TraceIterator) isNull(t, c int, r uint32) bool {
	v, i, _ := it.at(t, c, r)
	return v == nil || v.IsNull(i)
}

// zstr is a zero-copy string over immutable decoded bytes.
func zstr(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// kids returns the child rows [first[p], end) of parent row p of table pt through its offset
// column c: end is the next parent row's offset, or the window end of the child table.
func (it *TraceIterator) kids(pt, c int, p uint32, child int) (uint32, uint32) {
	a := uint32(it.i64(pt, c, p))
	b := it.rowEnd[child]
	if p+1 < it.rowEnd[pt] {
		b = uint32(it.i64(pt, c, p+1))
	}
	if a > b || a < it.rowStart[child] || b > it.rowEnd[child] {
		it.fail(fmt.Errorf("cgfile: %s row %d: child range [%d,%d) outside window [%d,%d) of %s", TableName(pt), p, a, b, it.rowStart[child], it.rowEnd[child], TableName(child)))
		return 0, 0
	}
	return a, b
}

func (it *TraceIterator) trace(t uint32) *vparquet5.Trace {
	tr := &vparquet5.Trace{
		StartTimeUnixNano: uint64(it.i64(TTraces, TrStart, t)),
		EndTimeUnixNano:   uint64(it.i64(TTraces, TrEnd, t)),
		DurationNano:      uint64(it.i64(TTraces, TrDuration, t)),
		RootServiceName:   it.str(TTraces, TrRootService, t),
		RootSpanName:      it.str(TTraces, TrRootSpan, t),
	}
	tr.TraceID, _ = it.bytes(TTraces, TrTraceID, t)
	tr.TraceIDText = util.TraceIDToHexString(tr.TraceID)

	if a, b := it.kids(TTraces, TrFirstStat, t, TServiceStats); b > a {
		for r := a; r < b; r++ {
			it.sstats.push(vparquet5.ServiceStats{
				ServiceName: it.str(TServiceStats, SsServiceName, r),
				SpanCount:   uint32(it.i64(TServiceStats, SsSpanCount, r)),
				ErrorCount:  uint32(it.i64(TServiceStats, SsErrorCount, r)),
			})
		}
		tr.ServiceStats = it.sstats.end()
	}

	// derived parent span ids: the first span of the trace (trace order) per nested_left
	if len(it.byLeft) > 1024 {
		// clear costs the map's capacity, which a big trace leaves large for every later trace
		it.byLeft = make(map[int32][]byte)
	} else {
		clear(it.byLeft)
	}
	s0, s1 := it.kids(TTraces, TrFirstSpan, t, TSpans)
	for s := s0; s < s1; s++ {
		left := int32(it.i64(TSpans, SpNestedLeft, s))
		if _, ok := it.byLeft[left]; !ok {
			it.byLeft[left], _ = it.bytes(TSpans, SpSpanID, s)
		}
	}

	r0, r1 := it.kids(TTraces, TrFirstResource, t, TResources)
	if it.err != nil {
		return nil
	}
	ap0 := it.attrRow[LSpan]
	// Resources are built in the slab first, then filled in place (their scopes use the
	// slabs too).
	for r := r0; r < r1; r++ {
		it.rss.push(vparquet5.ResourceSpans{})
	}
	rss := it.rss.end()
	for r := r0; r < r1; r++ {
		rs := &rss[r-r0]
		rs.Resource.ServiceName = it.str(TResources, ResServiceName, r)
		rs.Resource.DroppedAttributesCount = int32(it.i64(TResources, ResDropped, r))
		rs.Resource.Attrs = it.ownerAttrs(LResource, r)

		c0, c1 := it.kids(TResources, ResFirstScope, r, TScopes)
		for c := c0; c < c1; c++ {
			it.sss.push(vparquet5.ScopeSpans{})
		}
		sss := it.sss.end()
		for c := c0; c < c1; c++ {
			ss := &sss[c-c0]
			ss.Scope.Name = it.str(TScopes, ScName, c)
			ss.Scope.Version = it.str(TScopes, ScVersion, c)
			ss.Scope.DroppedAttributesCount = int32(it.i64(TScopes, ScDropped, c))
			ss.Scope.Attrs = it.ownerAttrs(LScope, c)

			p0, p1 := it.kids(TScopes, ScFirstSpan, c, TSpans)
			for s := p0; s < p1; s++ {
				it.spans.push(vparquet5.Span{})
			}
			sps := it.spans.end()
			for s := p0; s < p1; s++ {
				it.span(s, &sps[s-p0])
			}
			ss.Spans = sps
			ss.SpanCount = int32(len(sps))
		}
		rs.ScopeSpans = sss
	}
	tr.ResourceSpans = rss
	// A big trace gets backing arrays of its own: the next traces' rows must not share (and so
	// keep alive) the arrays holding it.
	if s1-s0 > slabN/4 || it.attrRow[LSpan]-ap0 > slabN {
		it.resetSlabs()
	}
	return tr
}

func (it *TraceIterator) span(s uint32, sp *vparquet5.Span) {
	sp.SpanID, _ = it.bytes(TSpans, SpSpanID, s)
	sp.ParentID = int32(it.i64(TSpans, SpParentID, s))
	if b, ok := it.bytes(TSpans, SpParentSpanID, s); ok {
		sp.ParentSpanID = b
	} else if sp.ParentID > 0 {
		sp.ParentSpanID = it.byLeft[sp.ParentID]
	}
	sp.NestedSetLeft = int32(it.i64(TSpans, SpNestedLeft, s))
	sp.NestedSetRight = int32(it.i64(TSpans, SpNestedRight, s))
	sp.ChildCount = int32(it.i64(TSpans, SpChildCount, s))
	sp.Name = it.str(TSpans, SpName, s)
	sp.Kind = int(it.i64(TSpans, SpKind, s))
	sp.TraceState = it.str(TSpans, SpTraceState, s)
	sp.StartTimeUnixNano = uint64(it.i64(TSpans, SpStart, s))
	sp.DurationNano = uint64(it.i64(TSpans, SpDuration, s))
	sp.StatusCode = int(it.i64(TSpans, SpStatusCode, s))
	sp.StatusMessage = it.str(TSpans, SpStatusMessage, s)
	sp.DroppedAttributesCount = int32(it.i64(TSpans, SpDroppedAttrs, s))
	sp.DroppedEventsCount = int32(it.i64(TSpans, SpDroppedEvents, s))
	sp.DroppedLinksCount = int32(it.i64(TSpans, SpDroppedLinks, s))
	sp.StartTimeRounded15 = uint32(it.i64(TSpans, SpRounded15, s))
	sp.StartTimeRounded60 = uint32(it.i64(TSpans, SpRounded60, s))
	sp.StartTimeRounded300 = uint32(it.i64(TSpans, SpRounded300, s))
	sp.StartTimeRounded3600 = uint32(it.i64(TSpans, SpRounded3600, s))
	sp.Attrs = it.ownerAttrs(LSpan, s)

	if e0, e1 := it.kids(TSpans, SpFirstEvent, s, TEvents); e1 > e0 {
		for e := e0; e < e1; e++ {
			it.events.push(vparquet5.Event{})
		}
		evs := it.events.end()
		for e := e0; e < e1; e++ {
			ev := &evs[e-e0]
			ev.TimeSinceStartNano = uint64(it.i64(TEvents, EvTime, e))
			ev.Name = it.str(TEvents, EvName, e)
			ev.DroppedAttributesCount = int32(it.i64(TEvents, EvDropped, e))
			ev.Attrs = it.ownerAttrs(LEvent, e)
		}
		sp.Events = evs
	}
	if k0, k1 := it.kids(TSpans, SpFirstLink, s, TLinks); k1 > k0 {
		for k := k0; k < k1; k++ {
			it.links.push(vparquet5.Link{})
		}
		lns := it.links.end()
		for k := k0; k < k1; k++ {
			ln := &lns[k-k0]
			ln.TraceID, _ = it.bytes(TLinks, LnTraceID, k)
			ln.SpanID, _ = it.bytes(TLinks, LnSpanID, k)
			ln.TraceState = it.str(TLinks, LnTraceState, k)
			ln.DroppedAttributesCount = int32(it.i64(TLinks, LnDropped, k))
			ln.Attrs = it.ownerAttrs(LLink, k)
		}
		sp.Links = lns
	}
}

// ownerAttrs rebuilds the attributes of owner row o of level l (the attribute rows are sorted
// by owner and read in order) and folds the dedicated ones into ded.
func (it *TraceIterator) ownerAttrs(l int, o uint32) []vparquet5.Attribute {
	ta, te := AttrsTable(l), ElemsTable(l)
	for it.attrRow[l] < it.rowEnd[ta] {
		a := it.attrRow[l]
		owner := uint32(it.i64(ta, cg.AtRow, a))
		if owner > o {
			break
		}
		if owner < o {
			it.fail(fmt.Errorf("cgfile: %s row %d: owner %d before owner %d", TableName(ta), a, owner, o))
			return nil
		}
		it.attrs.push(it.attr(l, a, te))
		it.attrRow[l]++
	}
	return it.attrs.end()
}

// attr rebuilds attribute row a of level l (consuming its element rows).
func (it *TraceIterator) attr(l int, a uint32, te int) vparquet5.Attribute {
	ta := AttrsTable(l)
	at := vparquet5.Attribute{Key: it.str(ta, cg.AtKey, a)}
	switch vt := it.i64(ta, cg.AtVType, a); vt {
	case cg.VTStr:
		b, ok := it.bytes(ta, cg.AtStr, a)
		if !ok {
			b, _ = it.bytes(ta, cg.AtStrRaw, a)
		}
		it.strs.push(zstr(b))
		at.Value = it.strs.end()
	case cg.VTInt:
		it.ints.push(it.i64(ta, cg.AtInt, a))
		at.ValueInt = it.ints.end()
	case cg.VTDouble:
		v, _ := it.f64(ta, cg.AtDbl, a)
		it.dbls.push(v)
		at.ValueDouble = it.dbls.end()
	case cg.VTBool:
		v, _ := it.bool(ta, cg.AtBool, a)
		it.bools.push(v)
		at.ValueBool = it.bools.end()
	case cg.VTStrArr, cg.VTIntArr, cg.VTDoubleArr, cg.VTBoolArr, cg.VTEmptyArr:
		at.IsArray = true
		for it.elemRow[l] < it.rowEnd[te] {
			e := it.elemRow[l]
			ar := uint32(it.i64(te, cg.ElAttrRow, e))
			if ar > a {
				break
			}
			if ar < a {
				it.fail(fmt.Errorf("cgfile: %s row %d: attribute row %d before %d", TableName(te), e, ar, a))
				return at
			}
			switch vt {
			case cg.VTStrArr:
				b, ok := it.bytes(te, cg.ElStr, e)
				if !ok {
					b, _ = it.bytes(te, cg.ElStrRaw, e)
				}
				it.strs.push(zstr(b))
			case cg.VTIntArr:
				it.ints.push(it.i64(te, cg.ElInt, e))
			case cg.VTDoubleArr:
				v, _ := it.f64(te, cg.ElDbl, e)
				it.dbls.push(v)
			case cg.VTBoolArr:
				v, _ := it.bool(te, cg.ElBool, e)
				it.bools.push(v)
			}
			it.elemRow[l]++
		}
		switch vt {
		case cg.VTStrArr:
			at.Value = it.strs.end()
		case cg.VTIntArr:
			at.ValueInt = it.ints.end()
		case cg.VTDoubleArr:
			at.ValueDouble = it.dbls.end()
		case cg.VTBoolArr:
			at.ValueBool = it.bools.end()
		}
	case cg.VTUnsupported:
		b, _ := it.bytes(ta, cg.AtUnsupported, a)
		s := zstr(b)
		at.ValueUnsupported = &s
	case cg.VTEmpty:
	default:
		it.fail(fmt.Errorf("cgfile: %s row %d: unknown vtype %d", TableName(ta), a, vt))
	}
	return at
}

const slabN = 4096

// slab hands out capacity-limited sub-slices of shared backing arrays, so rebuilding a trace
// costs a few large allocations instead of one per list.
type slab[T any] struct {
	buf   []T
	start int
}

func (s *slab[T]) push(v T) {
	if len(s.buf) == cap(s.buf) {
		n := make([]T, 0, max(slabN, 2*(len(s.buf)-s.start)))
		n = append(n, s.buf[s.start:]...)
		s.buf, s.start = n, 0
	}
	s.buf = append(s.buf, v)
}

// end returns the values pushed since the last end (nil if none). A backing array grown past
// slabN for one big list is not reused: kept as the current array, it would keep alive every
// later row cut from it (and all that those rows reference).
func (s *slab[T]) end() []T {
	if len(s.buf) == s.start {
		return nil
	}
	out := s.buf[s.start:len(s.buf):len(s.buf)]
	s.start = len(s.buf)
	if cap(s.buf) > slabN {
		s.reset()
	}
	return out
}

// reset drops the backing array (the rows cut from it keep it as long as they need it).
func (s *slab[T]) reset() { s.buf, s.start = nil, 0 }
