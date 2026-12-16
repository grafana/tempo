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

// VisitColumn calls visit with the sources of column (t, c) over file rows [lo, hi), a batch
// of pages at a time (decoded pages are dropped after their batch). visit returning true stops.
func VisitColumn(q *cg.Request, ctx context.Context, t, c int, lo, hi uint32, _ bool, visit func(ColumnSource) bool) error {
	col, err := q.Column(t, c)
	if err != nil || col.Group == nil || lo >= hi {
		return err
	}
	g := col.Group
	p0 := g.PageOf(lo)
	if p0 < 0 {
		return nil
	}
	const batchPages = 64
	for p := p0; p < len(g.Pages) && g.Pages[p].First < hi; {
		var pages []int
		for ; p < len(g.Pages) && g.Pages[p].First < hi && len(pages) < batchPages; p++ {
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
func RunDistinct(q *cg.Request, ctx context.Context, refs []cg.RunRef) ([]RunValues, error) {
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
