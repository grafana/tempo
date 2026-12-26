package qplan

import (
	"context"
	"sort"

	"github.com/parquet-go/parquet-go"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
)

const (
	// windowSpans bounds the span count of a single processing window.
	windowSpans = 1 << 19
	// maxWindowBytes bounds the compressed data bytes of a processing window (16 MiB).
	maxWindowBytes = 16 << 20
)

// window is a trace-aligned processing slice: the rows of every table for a contiguous batch of
// traces. Row-major attribute tables are a page-aligned superset: readers filter by row ID.
type window struct {
	q            *cg.Request
	lo, hi, keep [cgtrace.NumTables]uint32
}

// dropPages forgets the decoded pages no later window needs.
func (w *window) dropPages() {
	for t := 0; t < cgtrace.NumTables; t++ {
		w.q.DropPagesBefore(t, w.keep[t])
	}
}

func (w *window) all(t int) []cg.Interval { return []cg.Interval{{Lo: w.lo[t], Hi: w.hi[t]}} }

// windowIter streams trace-aligned windows across a block bounding each window
// by both span count (windowSpans) and file byte size (maxWindowBytes).
type windowIter struct {
	q          *cg.Request
	sz         *cgtrace.SemiZones
	cur        [7]uint32
	done       bool
	wholeBlock bool
}

func newWindowIter(q *cg.Request, sz *cgtrace.SemiZones) *windowIter {
	it := &windowIter{q: q, sz: sz}
	if q.Rows(cgtrace.TTraces) == 0 {
		it.done = true
		return it
	}
	// Fast path: if the entire block fits within the span and byte budgets, process it in one
	// window without reading traces.first_* up front.
	if q.Rows(cgtrace.TSpans) <= windowSpans && q.F.Schema != nil {
		// Estimate block data size from footer/reader; if <= maxWindowBytes, single window.
		// (A block whose total span count <= windowSpans and compressed size <= maxWindowBytes
		// fits comfortably in one window.)
		it.wholeBlock = blockDataBytes(q.F) <= maxWindowBytes
	}
	return it
}

func blockDataBytes(f *cg.Footer) int64 {
	var total int64
	for t := 0; t < f.NumTables(); t++ {
		for gi := range f.Groups[t] {
			g, err := f.DecodeGroup(t, gi)
			if err != nil {
				continue
			}
			for i := range g.Chunks {
				total += g.Chunks[i].Len
			}
		}
	}
	return total
}

var traceFirstCols = [6]int{
	cgtrace.TrFirstStat,
	cgtrace.TrFirstResource,
	cgtrace.TrFirstScope,
	cgtrace.TrFirstSpan,
	cgtrace.TrFirstEvent,
	cgtrace.TrFirstLink,
}

var traceChildTables = [6]int{
	cgtrace.TServiceStats,
	cgtrace.TResources,
	cgtrace.TScopes,
	cgtrace.TSpans,
	cgtrace.TEvents,
	cgtrace.TLinks,
}

func (it *windowIter) next(ctx context.Context) (*window, error) {
	if it.done {
		return nil, nil
	}
	if it.wholeBlock {
		it.done = true
		return it.buildWindow(it.cur, [7]uint32{
			it.q.Rows(cgtrace.TTraces),
			it.q.Rows(cgtrace.TServiceStats),
			it.q.Rows(cgtrace.TResources),
			it.q.Rows(cgtrace.TScopes),
			it.q.Rows(cgtrace.TSpans),
			it.q.Rows(cgtrace.TEvents),
			it.q.Rows(cgtrace.TLinks),
		}), nil
	}

	nTraces := it.q.Rows(cgtrace.TTraces)
	t0 := it.cur[cgtrace.TTraces]
	if t0 >= nTraces {
		it.done = true
		return nil, nil
	}

	// Step across tmeta (traces.first_span) page boundaries using ONLY footer zone metadata
	// (0 data I/O on tmeta!) until spans >= windowSpans.
	colSpan, err := it.q.Column(cgtrace.TTraces, cgtrace.TrFirstSpan)
	if err != nil {
		return nil, err
	}
	colRes, err := it.q.Column(cgtrace.TTraces, cgtrace.TrFirstResource)
	if err != nil {
		return nil, err
	}

	nextT := nTraces
	var hiSpan, hiRes uint32
	haveMetaBounds := false
	startPage := colSpan.Group.PageOf(t0)
	if startPage < 0 {
		startPage = 0
	}
	for p := startPage + 1; p < colSpan.NumPages(); p++ {
		pg := colSpan.Page(p)
		if pg.First <= t0 {
			continue
		}
		zSpan := colSpan.Zone(p)
		zRes := colRes.Zone(p)
		if zSpan.Kind != cg.ZoneInt || zRes.Kind != cg.ZoneInt {
			// Fallback to data-page scan if zone metadata is missing.
			nextT = t0 + 1
			haveMetaBounds = false
			break
		}
		if uint32(zSpan.Min)-it.cur[cgtrace.TSpans] >= windowSpans {
			nextT = pg.First
			hiSpan = uint32(zSpan.Min)
			hiRes = uint32(zRes.Min)
			haveMetaBounds = true
			break
		}
	}

	var hi [7]uint32
	hi[cgtrace.TTraces] = nextT
	switch {
	case nextT >= nTraces:
		for _, ct := range traceChildTables {
			hi[ct] = it.q.Rows(ct)
		}
		it.done = true
	case haveMetaBounds:
		hi[cgtrace.TSpans] = hiSpan
		hi[cgtrace.TResources] = hiRes
		// Resolve the remaining 4 child tables from tcuts (never reading tmeta!).
		tcutsCols := []struct {
			col   int
			table int
		}{
			{cgtrace.TrFirstStat, cgtrace.TServiceStats},
			{cgtrace.TrFirstScope, cgtrace.TScopes},
			{cgtrace.TrFirstEvent, cgtrace.TEvents},
			{cgtrace.TrFirstLink, cgtrace.TLinks},
		}
		var needCols []int
		resolved := make([]bool, len(tcutsCols))
		for i, tc := range tcutsCols {
			col, err := it.q.Column(cgtrace.TTraces, tc.col)
			if err != nil {
				return nil, err
			}
			// If nextT is also a page start in tcuts with an int zone, read directly from footer (0 I/O!).
			if p := col.Group.PageOf(nextT); p >= 0 && col.Page(p).First == nextT && col.Zone(p).Kind == cg.ZoneInt {
				hi[tc.table] = uint32(col.Zone(p).Min)
				resolved[i] = true
				continue
			}
			needCols = append(needCols, tc.col)
		}
		if len(needCols) > 0 {
			if err := it.q.LoadRows(ctx, []cg.RowSel{{
				T:    cgtrace.TTraces,
				Cols: needCols,
				Ivs:  []cg.Interval{{Lo: nextT, Hi: nextT + 1}},
			}}); err != nil {
				return nil, err
			}
			for i, tc := range tcutsCols {
				if resolved[i] {
					continue
				}
				col, err := it.q.Column(cgtrace.TTraces, tc.col)
				if err != nil {
					return nil, err
				}
				v, _, err := col.Int(nextT)
				if err != nil {
					return nil, err
				}
				hi[tc.table] = uint32(v)
			}
		}
	default:
		// Fallback when zone metadata is unavailable: read trace row nextT.
		if err := it.q.LoadRows(ctx, []cg.RowSel{{
			T:    cgtrace.TTraces,
			Cols: traceFirstCols[:],
			Ivs:  []cg.Interval{{Lo: nextT, Hi: nextT + 1}},
		}}); err != nil {
			return nil, err
		}
		for i, fc := range traceFirstCols {
			col, err := it.q.Column(cgtrace.TTraces, fc)
			if err != nil {
				return nil, err
			}
			v, _, err := col.Int(nextT)
			if err != nil {
				return nil, err
			}
			hi[traceChildTables[i]] = uint32(v)
		}
	}

	w := it.buildWindow(it.cur, hi)
	it.cur = hi
	return w, nil
}

func (it *windowIter) buildWindow(lo, hi [7]uint32) *window {
	w := &window{q: it.q}
	for t := 0; t < 7; t++ {
		w.lo[t], w.hi[t], w.keep[t] = lo[t], hi[t], hi[t]
	}
	for l := 0; l < cgtrace.NumLevels; l++ {
		ta, te, o := cgtrace.AttrsTable(l), cgtrace.ElemsTable(l), cgtrace.OwnerTable[l]
		w.lo[ta], w.hi[ta], w.keep[ta] = it.sz.EntryRange(l, w.lo[o], w.hi[o])
		w.lo[te], w.hi[te], w.keep[te] = it.sz.ElemRange(l, w.lo[ta], w.hi[ta])
	}
	return w
}

// waveRunner owns the shared per-query window iterator and decoded-run tracking across
// Search (iterators.go), Metrics (iterators.go), and Tag Autocomplete (tags_autocomplete.go).
type waveRunner struct {
	q    *cg.Request
	wit  *windowIter
	live map[cg.RunRef]struct{}
}

func newWaveRunner(q *cg.Request, sz *cgtrace.SemiZones) *waveRunner {
	return &waveRunner{
		q:    q,
		wit:  newWindowIter(q, sz),
		live: map[cg.RunRef]struct{}{},
	}
}

func (wr *waveRunner) nextWindow(ctx context.Context) (*window, error) {
	return wr.wit.next(ctx)
}

func (wr *waveRunner) trackRuns(runs []cg.RunRef) {
	for _, ref := range runs {
		wr.live[ref] = struct{}{}
	}
}

// release drops decoded pages and any tracked key-major runs whose flush ends within window w.
func (wr *waveRunner) release(w *window) {
	if w != nil {
		w.dropPages()
	}
	for ref := range wr.live {
		km, err := wr.q.Km(ref.Km)
		if err != nil {
			continue
		}
		fl := km[ref.Flush]
		if w == nil || fl.Row0+fl.Rows <= w.hi[cgtrace.OwnerTable[ref.Km]] {
			wr.q.DropRun(ref)
			delete(wr.live, ref)
		}
	}
}

// loader collects the column rows and runs a stage needs, then reads them in ONE wave.
type loader struct {
	w    *window
	cols map[[2]int][]cg.Interval
	runs []cg.RunRef
}

func newLoader(w *window) *loader { return &loader{w: w, cols: map[[2]int][]cg.Interval{}} }

func (l *loader) col(t, c int, ivs []cg.Interval) {
	k := [2]int{t, c}
	l.cols[k] = append(l.cols[k], ivs...)
}

func (l *loader) allRows(t, c int) { l.col(t, c, l.w.all(t)) }

func (l *loader) exec(ctx context.Context) error {
	var ps []cg.PageSel
	for k, ivs := range l.cols {
		col, err := l.w.q.Column(k[0], k[1])
		if err != nil {
			return err
		}
		if pg := col.PagesForIntervals(mergeIvs(ivs), nil); len(pg) > 0 {
			ps = append(ps, cg.PageSel{T: k[0], C: k[1], Pages: pg})
		}
	}
	err := l.w.q.Load(ctx, ps, l.runs)
	l.cols, l.runs = map[[2]int][]cg.Interval{}, nil
	return err
}

func mergeIvs(ivs []cg.Interval) []cg.Interval {
	sort.Slice(ivs, func(i, j int) bool { return ivs[i].Lo < ivs[j].Lo })
	out := ivs[:0]
	for _, iv := range ivs {
		if iv.Lo >= iv.Hi {
			continue
		}
		if n := len(out); n > 0 && iv.Lo <= out[n-1].Hi {
			out[n-1].Hi = max(out[n-1].Hi, iv.Hi)
			continue
		}
		out = append(out, iv)
	}
	return out
}

// cursor reads a loaded column by file row, caching the current page (ascending access is
// O(1) amortized).
type cursor struct {
	c          *cg.Column
	v          *cg.Values
	first, end uint32
	err        error
}

func (w *window) cursor(t, c int) (*cursor, error) {
	col, err := w.q.Column(t, c)
	if err != nil {
		return nil, err
	}
	return &cursor{c: col}, nil
}

func (k *cursor) at(r uint32) (*cg.Values, int) {
	if k.err != nil {
		return nil, 0
	}
	if k.v == nil || r < k.first || r >= k.end {
		v, i, err := k.c.At(r)
		if err != nil {
			k.err = err
			return nil, 0
		}
		k.v, k.first, k.end = v, v.First, v.First+uint32(v.N)
		return v, i
	}
	return k.v, int(r - k.first)
}

func (k *cursor) int(r uint32) int64 {
	v, i := k.at(r)
	if v == nil {
		return 0
	}
	return v.Ints[i]
}

// bytes returns the value of a byte-array row (nil, false for null).
func (k *cursor) bytes(r uint32) ([]byte, bool) {
	v, i := k.at(r)
	if v == nil || v.IsNull(i) {
		return nil, false
	}
	return v.Bytes(i, k.c.Dict()), true
}

func (k *cursor) str(r uint32) string {
	b, _ := k.bytes(r)
	return bstr(b)
}

// value returns row r as a parquet value of the column's physical type.
func (k *cursor) value(r uint32) parquet.Value {
	v, i := k.at(r)
	if v == nil {
		return parquet.Value{}
	}
	return valueOf(v, i, k.c.Dict())
}

func valueOf(v *cg.Values, i int, d *cg.Dict) parquet.Value {
	if v.IsNull(i) {
		return parquet.Value{}
	}
	switch v.Phys {
	case cg.PhysBytes:
		return parquet.ByteArrayValue(v.Bytes(i, d))
	case cg.PhysBool:
		return parquet.BooleanValue(v.Bools[i])
	case cg.PhysDouble:
		return parquet.DoubleValue(v.Floats[i])
	case cg.PhysInt32:
		return parquet.Int32Value(int32(v.Ints[i]))
	default:
		return parquet.Int64Value(v.Ints[i])
	}
}

func bstr(b []byte) string {
	return string(b)
}
