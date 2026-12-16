package vcg1

import (
	"context"
	"fmt"
	"sort"
	"unsafe"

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

func (w *window) n(t int) uint32 { return w.hi[t] - w.lo[t] }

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

	// Stream traces.first_* one page at a time to find the trace boundary where spans >= windowSpans
	// (always advancing at least 1 trace).
	colSpan, err := it.q.Column(cgtrace.TTraces, cgtrace.TrFirstSpan)
	if err != nil {
		return nil, err
	}
	nextT := t0 + 1
	for nextT < nTraces {
		p := colSpan.Group.PageOf(nextT)
		if p < 0 {
			break
		}
		if colSpan.Values(p) == nil {
			if err := it.q.Load(ctx, []cg.PageSel{{T: cgtrace.TTraces, C: cgtrace.TrFirstSpan, Pages: []int{p}}}, nil); err != nil {
				return nil, err
			}
		}
		pg := colSpan.Page(p)
		pgEnd := min(pg.First+pg.Rows, nTraces)
		hit := false
		for ; nextT < pgEnd; nextT++ {
			sp, _, err := colSpan.Int(nextT)
			if err != nil {
				return nil, err
			}
			if uint32(sp)-it.cur[cgtrace.TSpans] >= windowSpans {
				hit = true
				break
			}
		}
		if hit {
			break
		}
	}

	var hi [7]uint32
	hi[cgtrace.TTraces] = nextT
	if nextT >= nTraces {
		for i, ct := range traceChildTables {
			hi[ct] = it.q.Rows(ct)
			_ = i
		}
		it.done = true
	} else {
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
// Search (fetch.go), Metrics (fetchspans.go), and Tag Autocomplete (tags_autocomplete.go).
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

func (l *loader) run(refs ...cg.RunRef) { l.runs = append(l.runs, refs...) }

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

// rowIvs turns ascending file rows into intervals.
func rowIvs(rows []uint32) []cg.Interval {
	var out []cg.Interval
	for _, r := range rows {
		if n := len(out); n > 0 && out[n-1].Hi >= r {
			out[n-1].Hi = max(out[n-1].Hi, r+1)
			continue
		}
		out = append(out, cg.Interval{Lo: r, Hi: r + 1})
	}
	return out
}

// cursor reads a loaded column by file row, caching the current page (ascending access is
// O(1) amortized).
type cursor struct {
	c          *cg.Column
	v          *cg.Values
	first, end uint32
}

func (w *window) cursor(t, c int) (*cursor, error) {
	col, err := w.q.Column(t, c)
	if err != nil {
		return nil, err
	}
	return &cursor{c: col}, nil
}

func (k *cursor) at(r uint32) (*cg.Values, int) {
	if k.v == nil || r < k.first || r >= k.end {
		v, i, err := k.c.At(r)
		if err != nil {
			panic(fmt.Sprintf("vCG1: %v", err))
		}
		k.v, k.first, k.end = v, v.First, v.First+uint32(v.N)
		return v, i
	}
	return k.v, int(r - k.first)
}

func (k *cursor) int(r uint32) int64 {
	v, i := k.at(r)
	return v.Ints[i]
}

// bytes returns the value of a byte-array row (nil, false for null).
func (k *cursor) bytes(r uint32) ([]byte, bool) {
	v, i := k.at(r)
	if v.IsNull(i) {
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

// bstr is a zero-copy string over immutable decoded bytes (they live as long as the request
// holds them or a string points into them).
func bstr(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// firsts returns the parent offset column (t, c) over the window's parent rows as window-local
// child offsets, with the window end of the child table appended.
func (w *window) firsts(t, c, child int) ([]uint32, error) {
	k, err := w.cursor(t, c)
	if err != nil {
		return nil, err
	}
	out := make([]uint32, 0, w.n(t)+1)
	for r := w.lo[t]; r < w.hi[t]; r++ {
		out = append(out, uint32(k.int(r))-w.lo[child])
	}
	return append(out, w.n(child)), nil
}

// parentOf maps ascending window-local child rows to their parents through a firsts array.
type parentOf struct {
	first []uint32
	p     int
}

func (p *parentOf) of(child uint32) uint32 {
	if p.p > 0 && child < p.first[p.p] {
		p.p = sort.Search(len(p.first), func(i int) bool { return p.first[i] > child }) - 1
	}
	for p.p+1 < len(p.first)-1 && p.first[p.p+1] <= child {
		p.p++
	}
	return uint32(p.p)
}
