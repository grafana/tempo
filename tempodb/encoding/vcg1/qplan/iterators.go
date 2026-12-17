package qplan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"

	"github.com/grafana/tempo/v3/pkg/traceql"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
)

const firstPassBatchSize = 32

// Fetch runs the 4-step qplan pipeline (build -> optimize -> ExecuteBatch per window ->
// serialize to *traceql.Spanset) for trace-oriented TraceQL search queries.
func Fetch(ctx context.Context, request *cg.Request, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
	if err := checkConditions(req.Conditions); err != nil {
		return traceql.FetchSpansResponse{}, fmt.Errorf("conditions invalid: %w", err)
	}
	coalesceConditions(&req)

	firstPass, err := buildTraceQLSpec(req.Conditions, req.AllConditions, req.TraceStartTimeUnixNanos, req.TraceEndTimeUnixNanos, false, false)
	if err != nil {
		return traceql.FetchSpansResponse{}, err
	}
	var secondPass *traceQLSpec
	if req.SecondPass != nil && (len(req.SecondPassConditions) > 0 || req.SecondPassSelectAll) {
		if secondPass, err = buildTraceQLSpec(req.SecondPassConditions, false, 0, 0, req.SecondPassSelectAll, false); err != nil {
			return traceql.FetchSpansResponse{}, err
		}
	}
	semiZones, err := cgtrace.LoadSemiZones(request.F)
	if err != nil {
		return traceql.FetchSpansResponse{}, err
	}
	iter := &traceIter{
		ctx:        ctx,
		request:    request,
		firstPass:  firstPass,
		secondPass: secondPass,
		callback:   req.SecondPass,
		runner:     newWaveRunner(request, semiZones),
	}
	return traceql.FetchSpansResponse{
		Results: iter,
		Stats:   func() traceql.FetchSpansStats { return traceql.FetchSpansStats{Bytes: uint64(request.Stats().Bytes)} },
	}, nil
}

// FetchSpans runs the 4-step qplan pipeline (build -> optimize -> ExecuteBatch per window ->
// serialize to traceql.Span) for span-oriented TraceQL metrics queries.
func FetchSpans(ctx context.Context, request *cg.Request, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
	if err := checkConditions(req.Conditions); err != nil {
		return traceql.FetchSpansOnlyResponse{}, fmt.Errorf("conditions invalid: %w", err)
	}
	coalesceConditions(&req)

	firstPass, err := buildTraceQLSpec(req.Conditions, req.AllConditions, req.TraceStartTimeUnixNanos, req.TraceEndTimeUnixNanos, false, true)
	if err != nil {
		return traceql.FetchSpansOnlyResponse{}, err
	}
	var secondPass *traceQLSpec
	if len(req.SecondPassConditions) > 0 || req.SecondPassSelectAll {
		if secondPass, err = buildTraceQLSpec(req.SecondPassConditions, false, 0, 0, req.SecondPassSelectAll, true); err != nil {
			return traceql.FetchSpansOnlyResponse{}, err
		}
	}
	// When no callback sits between Pass 1 and Pass 2 (e.g. `{} | rate() by (...)`),
	// merge Pass 2's projection into Pass 1 via MergeAdjacentProjects so both execute in one
	// coalesced read and stream through one reused span struct.
	if req.SecondPass == nil && secondPass != nil {
		merged := Optimize(ProjectNode{
			Table: cgtrace.TSpans,
			Items: secondPass.proj.Items,
			Child: firstPass.proj,
		})
		if proj, ok := merged.(ProjectNode); ok {
			firstPass.proj = proj
		}
		firstPass.selectAll = firstPass.selectAll || secondPass.selectAll
		firstPass.logical = merged
		secondPass = nil
	}
	semiZones, err := cgtrace.LoadSemiZones(request.F)
	if err != nil {
		return traceql.FetchSpansOnlyResponse{}, err
	}
	iter := &spanIter{
		ctx:        ctx,
		request:    request,
		firstPass:  firstPass,
		secondPass: secondPass,
		callback:   req.SecondPass,
		runner:     newWaveRunner(request, semiZones),
	}
	return traceql.FetchSpansOnlyResponse{
		Results: iter,
		Stats:   func() traceql.FetchSpansStats { return traceql.FetchSpansStats{Bytes: uint64(request.Stats().Bytes)} },
	}, nil
}

type traceIter struct {
	ctx        context.Context
	request    *cg.Request
	firstPass  *traceQLSpec
	secondPass *traceQLSpec
	callback   func(*traceql.Spanset) ([]*traceql.Spanset, error)
	runner     *waveRunner
	win        *window
	pending    [][]*traceql.Spanset
	pendingIdx int
	batchSize  int
	output     []*traceql.Spanset
	outputIdx  int
	done       bool
}

var _ traceql.SpansetIterator = (*traceIter)(nil)

func (iter *traceIter) Next(ctx context.Context) (*traceql.Spanset, error) {
	if ctx == nil {
		ctx = iter.ctx
	}
	for iter.outputIdx >= len(iter.output) {
		iter.output, iter.outputIdx = iter.output[:0], 0
		if iter.pendingIdx < len(iter.pending) {
			count := min(iter.batchSize, len(iter.pending)-iter.pendingIdx)
			iter.batchSize *= 4
			slice := iter.pending[iter.pendingIdx : iter.pendingIdx+count]
			var survivingSpans []*span
			var spansets []*traceql.Spanset
			for _, resultGroup := range slice {
				for _, spanset := range resultGroup {
					spansets = append(spansets, spanset)
					for _, rawSpan := range spanset.Spans {
						sp, ok := rawSpan.(*span)
						if !ok {
							continue
						}
						sp.cbSpanset = spanset
						survivingSpans = append(survivingSpans, sp)
					}
				}
			}
			clear(slice)
			iter.pendingIdx += count
			var winRanges [7]cg.Interval
			for table := 0; table < 7; table++ {
				winRanges[table] = cg.Interval{Lo: iter.win.lo[table], Hi: iter.win.hi[table]}
			}
			if err := attachPass2(ctx, iter.request, iter.runner, survivingSpans, iter.secondPass, winRanges); err != nil {
				return nil, err
			}
			iter.output = append(iter.output, spansets...)
			continue
		}
		if iter.win != nil {
			iter.win.dropPages()
			iter.runner.release(iter.win)
			iter.win = nil
		}
		if iter.done {
			return nil, nil
		}
		win, err := iter.runner.nextWindow(ctx)
		if err != nil || win == nil {
			return nil, err
		}
		iter.win = win
		var rowRanges [7]cg.Interval
		for table := 0; table < 7; table++ {
			rowRanges[table] = cg.Interval{Lo: win.lo[table], Hi: win.hi[table]}
		}
		phys, err := Bind(iter.firstPass.logical, iter.request, rowRanges)
		if err != nil {
			return nil, err
		}
		if _, isEmpty := phys.(PhysicalEmpty); isEmpty {
			continue
		}
		trackPhysicalRuns(iter.runner, phys)
		batch, err := ExecuteBatch(ctx, iter.request, phys)
		if err != nil || batch.Len() == 0 {
			if err != nil {
				return nil, err
			}
			continue
		}
		spans := serializeSpans(batch, iter.firstPass, nil)
		sets := groupSpansToSpansets(batch, spans)
		if iter.callback == nil {
			iter.output = append(iter.output, sets...)
			continue
		}
		iter.pending, iter.pendingIdx, iter.batchSize = iter.pending[:0], 0, firstPassBatchSize
		for _, spanset := range sets {
			result, err := iter.callback(spanset)
			if errors.Is(err, io.EOF) {
				iter.done = true
				break
			}
			if err != nil {
				return nil, err
			}
			if len(result) == 0 {
				putSpansetAndSpans(spanset)
				continue
			}
			if iter.secondPass == nil {
				iter.output = append(iter.output, result...)
			} else {
				iter.pending = append(iter.pending, result)
			}
		}
	}
	spanset := iter.output[iter.outputIdx]
	iter.output[iter.outputIdx] = nil
	iter.outputIdx++
	return spanset, nil
}

func (iter *traceIter) Close() {}

type spanIter struct {
	ctx        context.Context
	request    *cg.Request
	firstPass  *traceQLSpec
	secondPass *traceQLSpec
	callback   func(*traceql.Spanset) ([]*traceql.Spanset, error)
	runner     *waveRunner
	win        *window

	// Zero-alloc streaming state: stream directly from Batch(es) into one reused span.
	firstReader  *spanBatchReader
	secondReader *spanBatchReader
	keptIndices  []int
	rowCursor    int
	reusedSpan   span
	callbackBuf  traceql.Spanset
	done         bool
}

var _ traceql.SpanIterator = (*spanIter)(nil)

func (iter *spanIter) Next(ctx context.Context) (traceql.Span, error) {
	if ctx == nil {
		ctx = iter.ctx
	}
	if len(iter.callbackBuf.Spans) == 0 {
		iter.callbackBuf.Spans = make([]traceql.Span, 1)
	}
	for {
		if iter.firstReader != nil {
			if iter.secondReader != nil {
				if iter.rowCursor < len(iter.keptIndices) {
					idx := iter.rowCursor
					iter.rowCursor++
					iter.firstReader.fillRow(iter.keptIndices[idx], &iter.reusedSpan, true)
					iter.secondReader.fillRow(idx, &iter.reusedSpan, false)
					return &iter.reusedSpan, nil
				}
			} else if iter.rowCursor < iter.firstReader.batch.Len() {
				idx := iter.rowCursor
				iter.rowCursor++
				if !iter.firstReader.fillRow(idx, &iter.reusedSpan, true) {
					continue
				}
				if iter.callback != nil {
					iter.callbackBuf.StartTimeUnixNanos = 0
					iter.callbackBuf.ServiceStats = nil
					iter.callbackBuf.Spans[0] = &iter.reusedSpan
					applyTraceHeaders(&iter.callbackBuf, iter.firstReader.batch, idx)
					result, err := iter.callback(&iter.callbackBuf)
					if errors.Is(err, io.EOF) {
						iter.done = true
						iter.firstReader = nil
						return nil, nil
					}
					if err != nil {
						return nil, err
					}
					if len(result) == 0 {
						continue
					}
				}
				return &iter.reusedSpan, nil
			}
		}
		iter.firstReader, iter.secondReader, iter.keptIndices = nil, nil, iter.keptIndices[:0]
		if iter.win != nil {
			iter.win.dropPages()
			iter.runner.release(iter.win)
			iter.win = nil
		}
		if iter.done {
			return nil, nil
		}
		win, err := iter.runner.nextWindow(ctx)
		if err != nil || win == nil {
			return nil, err
		}
		iter.win = win
		var rowRanges [7]cg.Interval
		for table := 0; table < 7; table++ {
			rowRanges[table] = cg.Interval{Lo: win.lo[table], Hi: win.hi[table]}
		}
		phys, err := Bind(iter.firstPass.logical, iter.request, rowRanges)
		if err != nil {
			return nil, err
		}
		if _, isEmpty := phys.(PhysicalEmpty); isEmpty {
			continue
		}
		trackPhysicalRuns(iter.runner, phys)
		batch, err := ExecuteBatch(ctx, iter.request, phys)
		if err != nil || batch.Len() == 0 {
			if err != nil {
				return nil, err
			}
			continue
		}
		iter.firstReader = newSpanBatchReader(batch, iter.firstPass)
		iter.rowCursor = 0
		if iter.secondPass == nil {
			continue
		}
		var survivingRows []uint32
		for idx := 0; idx < batch.Len(); idx++ {
			if !iter.firstReader.fillRow(idx, &iter.reusedSpan, true) {
				continue
			}
			if iter.callback != nil {
				iter.callbackBuf.StartTimeUnixNanos = 0
				iter.callbackBuf.ServiceStats = nil
				iter.callbackBuf.Spans[0] = &iter.reusedSpan
				applyTraceHeaders(&iter.callbackBuf, batch, idx)
				result, err := iter.callback(&iter.callbackBuf)
				if errors.Is(err, io.EOF) {
					iter.done = true
					break
				}
				if err != nil {
					return nil, err
				}
				if len(result) == 0 {
					continue
				}
			}
			iter.keptIndices = append(iter.keptIndices, idx)
			survivingRows = append(survivingRows, batch.Rows[idx])
		}
		if len(survivingRows) == 0 {
			iter.firstReader = nil
			continue
		}
		secondProject := iter.secondPass.proj
		secondProject.Child = RowListNode{Table: cgtrace.TSpans, Rows: survivingRows}
		secondPhys, err := Bind(Optimize(secondProject), iter.request, rowRanges)
		if err != nil {
			return nil, err
		}
		trackPhysicalRuns(iter.runner, secondPhys)
		secondBatch, err := ExecuteBatch(ctx, iter.request, secondPhys)
		if err != nil {
			return nil, err
		}
		iter.secondReader = newSpanBatchReader(secondBatch, iter.secondPass)
	}
}

func (iter *spanIter) Close() {}

func trackPhysicalRuns(runner *waveRunner, phys PhysicalNode) {
	var pages []cg.PageSel
	var runs []cg.RunRef
	phys.collectIO(&pages, &runs)
	runner.trackRuns(runs)
	if proj, ok := phys.(PhysicalProject); ok {
		for _, runRefs := range proj.AttrRuns {
			runner.trackRuns(runRefs)
		}
	}
}

// attachPass2 executes a Pass 2 ProjectNode over ONLY the surviving span rows and enriches
// those spans (and their trace headers) via serializeSpans.
func attachPass2(ctx context.Context, request *cg.Request, runner *waveRunner, surviving []*span, secondPass *traceQLSpec, rowRanges [7]cg.Interval) error {
	if len(surviving) == 0 || secondPass == nil {
		return nil
	}
	sort.SliceStable(surviving, func(i, j int) bool { return surviving[i].row < surviving[j].row })
	uniqueCount := 0
	for i, sp := range surviving {
		if i == 0 || sp != surviving[uniqueCount-1] {
			surviving[uniqueCount] = sp
			uniqueCount++
		}
	}
	surviving = surviving[:uniqueCount]

	rows := make([]uint32, len(surviving))
	for i, sp := range surviving {
		rows[i] = sp.row
	}
	proj := secondPass.proj
	proj.Child = RowListNode{Table: cgtrace.TSpans, Rows: rows}
	phys, err := Bind(Optimize(proj), request, rowRanges)
	if err != nil {
		return err
	}
	if runner != nil {
		trackPhysicalRuns(runner, phys)
	}
	batch, err := ExecuteBatch(ctx, request, phys)
	if err != nil || batch.Len() == 0 {
		return err
	}
	serializeSpans(batch, secondPass, surviving)
	for i, sp := range surviving {
		if sp.cbSpanset != nil {
			applyTraceHeaders(sp.cbSpanset, batch, i)
		}
	}
	return nil
}
