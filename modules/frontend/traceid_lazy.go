package frontend

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/grafana/tempo/v3/modules/frontend/combiner"
	"github.com/grafana/tempo/v3/modules/frontend/pipeline"
	tempo_io "github.com/grafana/tempo/v3/pkg/io"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	// lazyInitialWindowFactor sizes the first wave: it covers lazyInitialWindowFactor * safety window
	// back from now. A trace whose oldest part is less than half a safety window old is found, and
	// its search is over, in this wave.
	lazyInitialWindowFactor = 1.5

	// lazyMaxTrackedSpans bounds the span ids that a search remembers per request, and the spans that
	// are read from a response. A trace that has more spans is searched for in full, like today.
	lazyMaxTrackedSpans = 100_000

	// lazyMaxWindow is the largest window, about 146 years. A window of this size covers every block.
	// It is halved, so that sizes can be compared and added to now without overflowing.
	lazyMaxWindow = math.MaxInt64 / 2
)

// End reasons of a lazy search.
const (
	lazyEndStopRule          = "stop_rule"          // the blocks that are left are all older than the safety window
	lazyEndExhausted         = "exhausted"          // a trace was found and every block was searched
	lazyEndOrphansUnresolved = "orphans_unresolved" // as exhausted, spans were left without their parent
	lazyEndUnknown           = "unknown"            // as exhausted, a response could not be used
	lazyEndNotFound          = "not_found"          // every block was searched and there was no trace
	lazyEndError             = "error"              // a job failed or returned a status that ends the query
	lazyEndCancelled         = "cancelled"          // the context ended before the search did
)

var _ pipeline.WavePlanner = (*lazyTraceIDPlanner)(nil)

type fullTraceByIDSearchKey struct{}

// lazyJob is attached to a job as its response data, so that Inspect can read it.
type lazyJob struct {
	// external is set for the job that searches the external backend. It is not part of the search
	// and is never counted as a hit.
	external bool
	// oldestStart is the oldest start of the blocks of the job. A trace that a job without blocks
	// finds, like the live job, is as recent as now. The zero value stands for unknown, which extends
	// the search to all blocks.
	oldestStart time.Time
}

type lazyMetrics struct {
	waves    prometheus.Histogram
	blocks   *prometheus.CounterVec
	ends     *prometheus.CounterVec
	duration prometheus.Histogram
}

// lazySummary is what lazyTraceIDPlanner.Inspect found in a response.
type lazySummary struct {
	// stop is set if more jobs don't help, because the query ends with this response.
	stop bool
	// hit is set if the response has a trace that counts.
	hit bool
	// unknown is set if the response can't be used to tell the oldest part and the orphans.
	unknown bool
	// from is the oldest of the block starts of the job and of the span starts.
	from time.Time

	spanIDs   [][8]byte
	parentIDs [][8]byte
}

// lazyTraceIDPlanner plans the jobs of a trace by id request without time range, wave by wave.
//
// Blocks are searched newest first. A wave covers the blocks within a window back from now, and the
// windows grow with every wave. Blocks are ordered by the time they were ingested, so the parts of
// a trace are expected to be in blocks that are close to each other.
//
// F is the oldest of the starts of the blocks of every job that found the trace, and of the starts
// of the spans that were found. A job doesn't say which of its blocks had the trace, so the oldest
// block counts. The children of a long-running span can be ingested as early as its start, so
// counting the span starts makes the search reach back that far. W is the safety window.
//
// Stop rule: once the trace is found, the search ends when the newest block that is left ended no
// later than F - W. Blocks are ordered by their end, so all older blocks are skipped as well.
//
// Orphan rule: while a span that was found has a parent that was not found, the stop rule is off. A
// parent can be ingested long after its children, or never, so the search goes on until the parent
// is found or until all blocks are searched.
type lazyTraceIDPlanner struct {
	cfg     LazySearchConfig
	metrics *lazyMetrics
	// jobsPerQuery observes the number of jobs that were sent
	jobsPerQuery prometheus.Observer
	span         trace.Span

	// buildLive and buildBlocks create the jobs, with their lazyJob as response data. buildBlocks gets
	// blocks that are ordered newest first.
	buildLive   func() ([]pipeline.Request, error)
	buildBlocks func(blocks []*backend.BlockMeta) (pipeline.Request, error)
	// blocksPerJob returns the number of blocks per job for a wave of n blocks.
	blocksPerJob func(n int) int

	started time.Time
	now     time.Time
	blocks  []*backend.BlockMeta // ordered newest first
	cursor  int
	// window is the index of the next window. It is ahead of waves, because windows without blocks
	// are skipped.
	window int

	hit         bool
	hitFrom     time.Time // F, see above
	stopped     bool      // a job failed or the query ends
	ruleStopped bool      // the stop rule ended the search
	runErr      error     // why the query ended, if it failed
	// unknown is set if a response could not be used. The search can't end early.
	unknown bool
	// seen are the ids of the spans that were found, and pending the ids of parents that are not
	// found yet. Both are nil once unknown is set.
	seen    map[[8]byte]struct{}
	pending map[[8]byte]struct{}

	// results
	err      error
	waves    int
	searched int
	jobs     int
}

// newLazyTraceIDPlanner returns a planner for blocks. The blocks are ordered by the planner.
func newLazyTraceIDPlanner(cfg LazySearchConfig, now time.Time, blocks []*backend.BlockMeta) *lazyTraceIDPlanner {
	blocks = slices.Clone(blocks)
	slices.SortStableFunc(blocks, func(a, b *backend.BlockMeta) int {
		return lazyBlockEnd(b, now).Compare(lazyBlockEnd(a, now))
	})

	return &lazyTraceIDPlanner{
		cfg:     cfg,
		started: time.Now(),
		now:     now,
		blocks:  blocks,
		seen:    map[[8]byte]struct{}{},
		pending: map[[8]byte]struct{}{},
	}
}

// NextWave implements pipeline.WavePlanner.
func (p *lazyTraceIDPlanner) NextWave() ([]pipeline.Request, error) {
	if p.stopped || p.err != nil {
		return nil, p.err
	}

	var reqs []pipeline.Request

	// the first wave also has the live jobs. it is sent even if it has no blocks, because the
	// live jobs may find the trace and end the search
	first := p.waves == 0
	if first {
		live, err := p.buildLive()
		if err != nil {
			p.err = err
			return nil, err
		}
		reqs = append(reqs, live...)
	}

	blocks := p.nextBlocks(!first)
	if len(blocks) == 0 && !first {
		return nil, nil
	}

	perJob := max(p.blocksPerJob(len(blocks)), 1)
	for chunk := range slices.Chunk(blocks, perJob) {
		req, err := p.buildBlocks(chunk)
		if err != nil {
			p.err = err
			return nil, err
		}
		reqs = append(reqs, req)
	}

	p.jobs += len(reqs)
	p.searched += len(blocks)
	p.waves++
	return reqs, nil
}

// Inspect implements pipeline.WavePlanner. It only uses the state that doesn't change after the
// planner was created, so it can run for many responses at once.
func (p *lazyTraceIDPlanner) Inspect(req pipeline.Request, resp combiner.PipelineResponse) any {
	job, _ := req.ResponseData().(lazyJob)
	res := resp.HTTPResponse()

	switch res.StatusCode {
	case http.StatusNotFound: // a v1 response without the trace
		return lazySummary{}
	case http.StatusOK:
		// read the body below
	default:
		// the combiner ends the query, or the status is unknown. either way more jobs don't help.
		return lazySummary{stop: true}
	}

	if job.external {
		return lazySummary{}
	}

	if res.Body == nil || res.Body == http.NoBody {
		// there is nothing to read, so nothing to rely on
		return p.unknownHit(job)
	}

	buff, err := tempo_io.ReadAllWithEstimate(res.Body, res.ContentLength)
	_ = res.Body.Close()
	if err != nil {
		// the consumer reads the same error from the body
		res.Body = io.NopCloser(&failingReader{err: err})
		return lazySummary{stop: true}
	}
	res.Body = io.NopCloser(bytes.NewReader(buff))

	scan := scanTraceByIDResponse(buff, lazyMaxTrackedSpans)
	if !scan.found {
		return lazySummary{}
	}
	if !scan.ok || scan.partial || scan.truncated {
		return p.unknownHit(job)
	}

	return lazySummary{hit: true, from: p.oldestStart(job, scan), spanIDs: scan.spanIDs, parentIDs: scan.parentIDs}
}

// Observe implements pipeline.WavePlanner.
func (p *lazyTraceIDPlanner) Observe(summary any) {
	s, _ := summary.(lazySummary)

	if s.stop {
		p.stopped = true
		return
	}
	if !s.hit {
		return
	}

	if !p.hit || s.from.Before(p.hitFrom) {
		p.hitFrom = s.from
	}
	p.hit = true

	if s.unknown {
		p.setUnknown()
	}
	if p.unknown {
		return
	}

	// the order of the responses doesn't matter: a parent that is found later is removed from pending
	for _, id := range s.spanIDs {
		p.seen[id] = struct{}{}
		delete(p.pending, id)
	}
	for _, id := range s.parentIDs {
		if _, ok := p.seen[id]; !ok {
			p.pending[id] = struct{}{}
		}
	}
	if len(p.seen)+len(p.pending) > lazyMaxTrackedSpans {
		p.setUnknown()
	}
}

// Done implements pipeline.WavePlanner. It records what the query did.
func (p *lazyTraceIDPlanner) Done(err error) {
	p.runErr = err

	skipped := len(p.blocks) - p.cursor
	end := p.endReason()
	p.seen, p.pending = nil, nil

	if p.jobsPerQuery != nil {
		p.jobsPerQuery.Observe(float64(p.jobs))
	}
	if p.metrics != nil {
		p.metrics.waves.Observe(float64(p.waves))
		p.metrics.blocks.WithLabelValues("searched").Add(float64(p.searched))
		p.metrics.blocks.WithLabelValues("skipped").Add(float64(skipped))
		p.metrics.ends.WithLabelValues(end).Inc()
		p.metrics.duration.Observe(time.Since(p.started).Seconds())
	}
	if p.span != nil {
		if p.err != nil {
			p.span.RecordError(p.err)
		}
		p.span.SetAttributes(
			attribute.Bool("lazy", true),
			attribute.Int("lazyWaves", p.waves),
			attribute.Int("lazyJobs", p.jobs),
			attribute.Int("blocksSearched", p.searched),
			attribute.Int("blocksSkipped", skipped),
			attribute.Bool("lazyFound", p.hit),
			attribute.String("lazyEnd", end),
		)
		p.span.End()
	}
}

// unknownHit is the summary of a response that has a trace but can't be scanned for its spans.
func (p *lazyTraceIDPlanner) unknownHit(job lazyJob) lazySummary {
	return lazySummary{hit: true, unknown: true, from: p.oldestStart(job, traceScan{})}
}

// oldestStart returns the oldest of the start of the blocks of the job and of the spans.
func (p *lazyTraceIDPlanner) oldestStart(job lazyJob, scan traceScan) time.Time {
	from := job.oldestStart
	if scan.spanCount > 0 {
		// a start above the range of int64 turns negative, which can only extend the search
		if start := time.Unix(0, int64(scan.minStart)); start.Before(from) {
			from = start
		}
	}
	if from.After(p.now) {
		// nothing is more recent than now, and a wrong start in the future must not end the search
		return p.now
	}
	return from
}

func (p *lazyTraceIDPlanner) setUnknown() {
	p.unknown = true
	p.seen, p.pending = nil, nil
}

// hasOrphans reports whether a span that was found has a parent that was not found, or whether that
// can't be told.
func (p *lazyTraceIDPlanner) hasOrphans() bool {
	return p.unknown || len(p.pending) > 0
}

// nextBlocks returns the blocks of the next wave, and moves on to the following window. The wave is
// cut short at the end of the search. If skipEmpty is false, the wave may have no blocks. Else
// windows without blocks are skipped.
func (p *lazyTraceIDPlanner) nextBlocks(skipEmpty bool) []*backend.BlockMeta {
	for p.cursor < len(p.blocks) {
		// lower is the exclusive lower bound of the block ends of this wave
		size := p.windowSize(p.window)
		lower := p.now.Add(-size)
		if size >= lazyMaxWindow {
			// the largest window covers every block, even those older than now - lazyMaxWindow
			lower = time.Time{}
		}
		if p.hit && !p.hasOrphans() {
			// stop rule, see the type comment
			boundary := p.hitFrom.Add(-p.cfg.SafetyWindow)
			if !lazyBlockEnd(p.blocks[p.cursor], p.now).After(boundary) {
				p.ruleStopped = true
				return nil
			}
			// the wave is cut short at F - W
			if lower.Before(boundary) {
				lower = boundary
			}
		}

		end := p.cursor
		for end < len(p.blocks) && lazyBlockEnd(p.blocks[end], p.now).After(lower) {
			end++
		}
		p.window++

		if end > p.cursor || !skipEmpty {
			wave := p.blocks[p.cursor:end]
			p.cursor = end
			return wave
		}
	}
	return nil
}

// windowSize is how far back from now the window with the index covers:
// SafetyWindow * lazyInitialWindowFactor * WindowGrowthFactor^window.
func (p *lazyTraceIDPlanner) windowSize(window int) time.Duration {
	size := float64(p.cfg.SafetyWindow) * lazyInitialWindowFactor * math.Pow(p.cfg.WindowGrowthFactor, float64(window))
	if size >= lazyMaxWindow {
		return lazyMaxWindow
	}
	return time.Duration(size)
}

func (p *lazyTraceIDPlanner) endReason() string {
	switch {
	case p.err != nil || p.stopped:
		return lazyEndError
	case p.runErr != nil && !errors.Is(p.runErr, context.Canceled) && !errors.Is(p.runErr, context.DeadlineExceeded):
		return lazyEndError
	case p.runErr != nil:
		return lazyEndCancelled
	case p.cursor == len(p.blocks):
		switch {
		case !p.hit:
			return lazyEndNotFound
		case p.unknown:
			return lazyEndUnknown
		case len(p.pending) > 0:
			return lazyEndOrphansUnresolved
		default:
			return lazyEndExhausted
		}
	case p.ruleStopped:
		return lazyEndStopRule
	default:
		// the context ended before the search did
		return lazyEndCancelled
	}
}

// lazyBlockEnd is the time a block is ordered by. Blocks without an end, or from the future, are
// as recent as it gets, so they are always searched first.
func lazyBlockEnd(b *backend.BlockMeta, now time.Time) time.Time {
	if b.EndTime.IsZero() || b.EndTime.After(now) {
		return now
	}
	return b.EndTime
}

// failingReader makes the error of a body that could not be read available to the consumer.
type failingReader struct{ err error }

func (r *failingReader) Read([]byte) (int, error) { return 0, r.err }

// withFullTraceByIDSearch makes trace by id requests search all blocks, even if lazy search is enabled.
// It is for callers that can't work with a trace that is missing its oldest spans.
func withFullTraceByIDSearch(ctx context.Context) context.Context {
	return context.WithValue(ctx, fullTraceByIDSearchKey{}, true)
}

func fullTraceByIDSearchRequested(ctx context.Context) bool {
	full, _ := ctx.Value(fullTraceByIDSearchKey{}).(bool)
	return full
}

func newLazyMetrics(registerer prometheus.Registerer) *lazyMetrics {
	return &lazyMetrics{
		waves: promauto.With(registerer).NewHistogram(prometheus.HistogramOpts{
			Namespace:                       metricNamespace,
			Name:                            "query_frontend_trace_by_id_lazy_waves",
			Help:                            "Number of waves of jobs sent per lazy trace by id query.",
			Buckets:                         prometheus.LinearBuckets(1, 1, 8),
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 1 * time.Hour,
		}),
		blocks: promauto.With(registerer).NewCounterVec(prometheus.CounterOpts{
			Namespace: metricNamespace,
			Name:      "query_frontend_trace_by_id_lazy_blocks_total",
			Help:      "Blocks of lazy trace by id queries, by whether they were searched or skipped.",
		}, []string{metricLabelResult}),
		ends: promauto.With(registerer).NewCounterVec(prometheus.CounterOpts{
			Namespace: metricNamespace,
			Name:      "query_frontend_trace_by_id_lazy_total",
			Help:      "Lazy trace by id queries, by how the search ended.",
		}, []string{"end"}),
		duration: promauto.With(registerer).NewHistogram(prometheus.HistogramOpts{
			Namespace:                       metricNamespace,
			Name:                            "query_frontend_trace_by_id_lazy_duration_seconds",
			Help:                            "Time the jobs of a lazy trace by id query took, from the first wave to the end of the search.",
			Buckets:                         prometheus.ExponentialBuckets(0.05, 2, 10),
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 1 * time.Hour,
		}),
	}
}

// lazyJobFromBlocks returns the data of a job that searches blocks.
func lazyJobFromBlocks(blocks []*backend.BlockMeta) lazyJob {
	var oldest time.Time
	for i, b := range blocks {
		// a block without start could be from any time
		if i == 0 || b.StartTime.Before(oldest) {
			oldest = b.StartTime
		}
	}
	return lazyJob{oldestStart: oldest}
}
