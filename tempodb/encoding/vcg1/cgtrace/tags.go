package cgtrace

import (
	"context"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
)

// ColumnSource is one source of a column's values in a row range: either dictionary Entries
// or rows [Lo, Hi) of a decoded Page (Dict resolves its codes).
type ColumnSource struct {
	Entries [][]byte
	Page    *cg.Values
	Lo, Hi  int
	Dict    *cg.Dict
}

// VisitColumn calls visit with the sources of column (t, c) over file rows [lo, hi).
// For dictionary-encoded byte chunks wholly inside [lo, hi), it loads a single page per chunk
// to populate the chunk dictionary and visits the dictionary entries directly (avoiding
// reading and decoding every page in the chunk). visit returning true stops.
func VisitColumn(ctx context.Context, q *cg.Request, t, c int, lo, hi uint32, useDict bool, visit func(ColumnSource) bool) error {
	col, err := q.Column(t, c)
	if err != nil || col.Group == nil || lo >= hi {
		return err
	}
	g := col.Group

	// Fast path for byte columns with chunk dictionaries: load 1 probe page per dictionary-only
	// chunk wholly inside [lo, hi) so cgfile merges the chunk's dictionary, then emit entries.
	// Only use this fast path when no chunk dictionary has been merged into col.Dict() yet;
	// otherwise chunks already loaded earlier on this request would already sit in Values[:prevLen]
	// and be omitted when slicing Values[prevLen:curLen].
	if useDict && col.Spec.Phys == cg.PhysBytes && len(g.Chunks) > 0 && col.Dict().Len() == 0 {
		dictChunks := make([]bool, len(g.Chunks))
		var probePages []int
		pageOffset := 0
		for ci := range g.Chunks {
			ch := &g.Chunks[ci]
			nPages := len(ch.Pages)
			if nPages == 0 {
				continue
			}
			firstRow := ch.Pages[0].First
			lastPg := &ch.Pages[nPages-1]
			lastRow := lastPg.First + lastPg.Rows
			if firstRow >= lo && lastRow <= hi && ch.Dicts[col.K].Present() {
				allDict := true
				firstNonNull := -1
				for i := range ch.Pages {
					pg := &ch.Pages[i]
					if col.AllNull(pageOffset + i) {
						continue
					}
					if pg.Bufs[col.K].Encoding() != cg.EncRLEDict {
						allDict = false
						break
					}
					if firstNonNull < 0 {
						firstNonNull = pageOffset + i
					}
				}
				if allDict {
					dictChunks[ci] = true
					if firstNonNull >= 0 {
						probePages = append(probePages, firstNonNull)
					}
				}
			}
			pageOffset += nPages
		}
		if len(probePages) > 0 {
			prevLen := col.Dict().Len()
			if err := q.Load(ctx, []cg.PageSel{{T: t, C: c, Pages: probePages}}, nil); err != nil {
				return err
			}
			if curLen := col.Dict().Len(); curLen > prevLen {
				if visit(ColumnSource{Entries: col.Dict().Values[prevLen:curLen]}) {
					return nil
				}
			}
		}
		// Visit any remaining non-dict or boundary chunks page-by-page.
		return visitPages(ctx, q, col, t, c, lo, hi, dictChunks, visit)
	}
	return visitPages(ctx, q, col, t, c, lo, hi, nil, visit)
}

func visitPages(ctx context.Context, q *cg.Request, col *cg.Column, t, c int, lo, hi uint32, skipChunk []bool, visit func(ColumnSource) bool) error {
	g := col.Group
	p0 := g.PageOf(lo)
	if p0 < 0 {
		return nil
	}
	const batchPages = 64
	for p := p0; p < len(g.Pages) && g.Pages[p].First < hi; {
		var pages []int
		for ; p < len(g.Pages) && g.Pages[p].First < hi && len(pages) < batchPages; p++ {
			if skipChunk != nil && int(g.Pages[p].Chunk) < len(skipChunk) && skipChunk[g.Pages[p].Chunk] {
				continue
			}
			if col.AllNull(p) {
				continue
			}
			pages = append(pages, p)
		}
		if len(pages) == 0 {
			continue
		}
		if err := q.Load(ctx, []cg.PageSel{{T: t, C: c, Pages: pages}}, nil); err != nil {
			return err
		}
		stop := false
		for _, pi := range pages {
			pg := &g.Pages[pi]
			a, b := 0, int(pg.Rows)
			if pg.First < lo {
				a = int(lo - pg.First)
			}
			if pg.First+pg.Rows > hi {
				b = int(hi - pg.First)
			}
			if a < b && visit(ColumnSource{Page: col.Values(pi), Lo: a, Hi: b, Dict: col.Dict()}) {
				stop = true
				break
			}
		}
		if last := g.Pages[pages[len(pages)-1]]; last.First+last.Rows <= hi {
			q.DropPagesBefore(t, last.First+last.Rows)
		}
		if stop {
			return nil
		}
	}
	return nil
}

// RunValues holds the values of one key-major run for tag-value lookups.
type RunValues struct {
	Ref     cg.RunRef
	Meta    cg.Run
	Entries [][]byte
	Vals    *cg.Values
	Dict    *cg.Dict
}

// RunDistinct loads the requested key-major runs in one wave and returns their values.
func RunDistinct(ctx context.Context, q *cg.Request, refs []cg.RunRef) ([]RunValues, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if err := q.Load(ctx, nil, refs); err != nil {
		return nil, err
	}
	out := make([]RunValues, len(refs))
	for i, ref := range refs {
		rd := q.Run(ref)
		rv := RunValues{Ref: ref, Meta: rd.Meta, Vals: rd.Vals, Dict: rd.Dict}
		if rd.Dict != nil && rd.Dict.Len() > 0 && rd.Vals != nil && rd.Vals.Dict {
			rv.Entries = rd.Dict.Values
		}
		out[i] = rv
		q.DropRun(ref)
	}
	return out, nil
}
