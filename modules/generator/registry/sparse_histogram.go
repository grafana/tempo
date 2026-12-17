package registry

import (
	"math"
	"slices"
	"sort"
	"time"

	promhistogram "github.com/prometheus/prometheus/model/histogram"
)

const (
	sparseSchemaMax = 8
	sparseSchemaMin = -4

	// sparseZeroThreshold is the width of the zero bucket. It is never widened.
	sparseZeroThreshold = 2.938735877055719e-39

	sparseDefaultMaxExemplars = 10
	sparseExemplarTTL         = 5 * time.Minute
)

// sparseDefaultBuckets are the classic buckets used when none are configured and
// native buckets are disabled.
var sparseDefaultBuckets = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}

// sparseBounds holds, per schema from 1 to 8, the upper bounds of the native
// buckets in [0.5, 1).
var sparseBounds = func() (bounds [sparseSchemaMax + 1][]float64) {
	for schema := 1; schema <= sparseSchemaMax; schema++ {
		step := 1 << (sparseSchemaMax - schema)
		for i := 0; i < len(sparseBoundsSchema8); i += step {
			bounds[schema] = append(bounds[schema], sparseBoundsSchema8[i])
		}
	}
	return bounds
}()

// sparseHistogramOpts is the configuration of a sparseHistogram. It is immutable
// and shared between all series that were created with it.
type sparseHistogramOpts struct {
	// hash identifies the overrides the options were built from.
	hash uint64

	// classic is set if the classic buckets are emitted. upperBounds are their
	// upper bounds in increasing order, without +Inf.
	classic     bool
	upperBounds []float64

	// sparse is set if native buckets are kept. schema is their initial
	// resolution.
	sparse bool
	schema int32

	// maxBuckets limits the number of native buckets, 0 for no limit. Over the
	// limit the histogram is reset if the last reset is at least minResetMs ago,
	// and otherwise its resolution is halved until it can be reset. A minResetMs
	// of 0 means the histogram is never reset, a negative one that it always is.
	maxBuckets uint32
	minResetMs int64

	// maxExemplars is the number of exemplars kept for the native histogram, 0 to
	// keep none.
	maxExemplars int
}

func newSparseHistogramOpts(hash uint64, classic bool, buckets []float64, bucketFactor float64, maxBuckets uint32, minResetDuration time.Duration) *sparseHistogramOpts {
	o := &sparseHistogramOpts{
		hash:       hash,
		classic:    classic,
		sparse:     bucketFactor > 1,
		maxBuckets: maxBuckets,
		minResetMs: minResetDuration.Milliseconds(),
	}
	// Times are tracked in milliseconds, so that is the shortest reset duration.
	if o.minResetMs == 0 {
		switch {
		case minResetDuration > 0:
			o.minResetMs = 1
		case minResetDuration < 0:
			o.minResetMs = -1
		}
	}

	if classic {
		o.upperBounds = buckets
		if len(o.upperBounds) == 0 && !o.sparse {
			o.upperBounds = sparseDefaultBuckets
		}
		// The +Inf bucket is implicit.
		if n := len(o.upperBounds); n > 0 && math.IsInf(o.upperBounds[n-1], +1) {
			o.upperBounds = o.upperBounds[:n-1]
		}
	}

	if o.sparse {
		o.schema = pickSparseSchema(bucketFactor)
		// With classic buckets the exemplars are attached to those instead.
		if !classic {
			o.maxExemplars = sparseDefaultMaxExemplars
		}
	}

	return o
}

// pickSparseSchema returns the highest resolution whose buckets grow by no more
// than bucketFactor, which has to be greater than 1.
func pickSparseSchema(bucketFactor float64) int32 {
	floor := math.Floor(math.Log2(math.Log2(bucketFactor)))
	switch {
	case floor <= -sparseSchemaMax:
		return sparseSchemaMax
	case floor >= -sparseSchemaMin:
		return sparseSchemaMin
	default:
		return -int32(floor)
	}
}

// findBucket returns the index of the classic bucket of v, which is
// len(o.upperBounds) for the +Inf bucket.
func (o *sparseHistogramOpts) findBucket(v float64) int {
	for i, bound := range o.upperBounds {
		if v <= bound {
			return i
		}
	}
	return len(o.upperBounds)
}

// sparseExemplar is an exemplar of an observation. An empty traceID means there
// is no exemplar.
type sparseExemplar struct {
	traceID string
	value   float64
	timeMs  int64
}

// sparseBucket is a populated native bucket.
type sparseBucket struct {
	key   int32
	count int64
}

// sparseBuckets are the populated native buckets, ordered by key.
type sparseBuckets []sparseBucket

// add increments the bucket at key and reports if the bucket had to be created.
func (b *sparseBuckets) add(key int32, increment int64) bool {
	buckets := *b
	i := sort.Search(len(buckets), func(i int) bool { return buckets[i].key >= key })
	if i < len(buckets) && buckets[i].key == key {
		buckets[i].count += increment
		return false
	}
	*b = slices.Insert(buckets, i, sparseBucket{key: key, count: increment})
	return true
}

// halve merges the buckets into buckets of twice the width.
func (b *sparseBuckets) halve() {
	buckets := *b
	n := 0
	for _, bucket := range buckets {
		key := bucket.key
		if key > 0 {
			key++
		}
		key /= 2

		if n > 0 && buckets[n-1].key == key {
			buckets[n-1].count += bucket.count
			continue
		}
		buckets[n] = sparseBucket{key: key, count: bucket.count}
		n++
	}
	*b = buckets[:n]
}

// spans encodes the buckets as spans of consecutive buckets and the differences
// between the counts of consecutive buckets.
func (b sparseBuckets) spans() ([]promhistogram.Span, []int64) {
	if len(b) == 0 {
		return nil, nil
	}

	var (
		spans     []promhistogram.Span
		deltas    = make([]int64, 0, len(b))
		prevCount int64
		nextKey   int32
	)
	appendDelta := func(count int64) {
		spans[len(spans)-1].Length++
		deltas = append(deltas, count-prevCount)
		prevCount = count
	}

	for n, bucket := range b {
		gap := bucket.key - nextKey
		if n == 0 || gap > 2 {
			spans = append(spans, promhistogram.Span{Offset: gap})
		} else {
			// A gap of one or two buckets is cheaper to encode as empty buckets
			// than as a new span.
			for range gap {
				appendDelta(0)
			}
		}
		appendDelta(bucket.count)
		nextKey = bucket.key + 1
	}
	return spans, deltas
}

// sparseHistogram is the histogram of a single series: classic buckets, native
// buckets, or both. It behaves like a client_golang histogram does when it is
// only accessed by one goroutine at a time, without the bookkeeping that makes
// that one safe for concurrent use.
//
// A sparseHistogram is not safe for concurrent use. Every method has to be given
// the options the histogram was created with.
type sparseHistogram struct {
	sum   float64
	count uint64

	// buckets are the counts of the classic buckets, without the +Inf bucket.
	// bucketExemplars holds the last exemplar of each classic bucket including
	// +Inf, and is nil until there is one.
	buckets         []uint64
	bucketExemplars []sparseExemplar

	// schema is the current resolution of the native buckets, which is lowered
	// when there are too many of them.
	schema    int32
	zeroCount uint64
	positive  sparseBuckets
	negative  sparseBuckets
	// exemplars are the exemplars of the native histogram, ordered by value.
	exemplars []sparseExemplar

	lastResetMs int64
	// resetAtMs is when the histogram is reset to restore its resolution, if
	// resetScheduled is set.
	resetScheduled bool
	resetAtMs      int64
}

func newSparseHistogram(o *sparseHistogramOpts, nowMs int64) sparseHistogram {
	h := sparseHistogram{
		schema:      o.schema,
		lastResetMs: nowMs,
	}
	if len(o.upperBounds) > 0 {
		h.buckets = make([]uint64, len(o.upperBounds))
	}
	return h
}

// observe records an observation. An exemplar is kept for it if traceID is not
// empty.
func (h *sparseHistogram) observe(o *sparseHistogramOpts, v float64, traceID string, nowMs int64) {
	h.resetIfDue(o, nowMs)

	bucket := o.findBucket(v)
	h.record(o, v, bucket)

	doSparse := o.sparse && !math.IsNaN(v)
	if doSparse {
		h.limitBuckets(o, v, bucket, nowMs)
	}

	if traceID == "" {
		return
	}
	e := sparseExemplar{traceID: traceID, value: v, timeMs: nowMs}
	if o.classic {
		if h.bucketExemplars == nil {
			h.bucketExemplars = make([]sparseExemplar, len(o.upperBounds)+1)
		}
		h.bucketExemplars[bucket] = e
	}
	if doSparse && o.maxExemplars > 0 {
		h.addExemplar(o, e)
	}
}

// record adds an observation to the counts.
func (h *sparseHistogram) record(o *sparseHistogramOpts, v float64, bucket int) {
	if bucket < len(h.buckets) {
		h.buckets[bucket]++
	}
	h.sum += v
	h.count++

	if !o.sparse || math.IsNaN(v) {
		return
	}

	isInf := false
	if math.IsInf(v, 0) {
		// Pretend v is MaxFloat64 but later increment key by one.
		if math.IsInf(v, +1) {
			v = math.MaxFloat64
		} else {
			v = -math.MaxFloat64
		}
		isInf = true
	}

	var key int
	frac, exp := math.Frexp(math.Abs(v))
	if h.schema > 0 {
		bounds := sparseBounds[h.schema]
		key = sort.SearchFloat64s(bounds, frac) + (exp-1)*len(bounds)
	} else {
		key = exp
		if frac == 0.5 {
			key--
		}
		offset := (1 << -h.schema) - 1
		key = (key + offset) >> -h.schema
	}
	if isInf {
		key++
	}

	switch {
	case v > sparseZeroThreshold:
		h.positive.add(int32(key), 1)
	case v < -sparseZeroThreshold:
		h.negative.add(int32(key), 1)
	default:
		h.zeroCount++
	}
}

// limitBuckets keeps the number of native buckets under the limit after the
// observation of v, as far as that is possible.
func (h *sparseHistogram) limitBuckets(o *sparseHistogramOpts, v float64, bucket int, nowMs int64) {
	if o.maxBuckets == 0 || uint32(len(h.positive)+len(h.negative)) <= o.maxBuckets {
		return
	}

	// Start over if the last reset is long enough ago. Whoever reads the
	// histogram sees a counter reset.
	if o.minResetMs != 0 && !h.resetScheduled && nowMs-h.lastResetMs >= o.minResetMs {
		h.reset(o, nowMs)
		// Repeat the latest observation to not lose it completely.
		h.record(o, v, bucket)
		return
	}

	// Otherwise lower the resolution, and undo that with a reset once enough
	// time has passed.
	if o.minResetMs > 0 && !h.resetScheduled {
		h.resetScheduled = true
		h.resetAtMs = h.lastResetMs + o.minResetMs
	}
	if h.schema == sparseSchemaMin {
		return
	}
	h.schema--
	h.positive.halve()
	h.negative.halve()
}

// resetIfDue carries out a scheduled reset once its time has come.
func (h *sparseHistogram) resetIfDue(o *sparseHistogramOpts, nowMs int64) {
	if h.resetScheduled && nowMs >= h.resetAtMs {
		h.reset(o, h.resetAtMs)
	}
}

// reset clears all counts and restores the initial resolution. Exemplars are
// kept.
func (h *sparseHistogram) reset(o *sparseHistogramOpts, nowMs int64) {
	h.sum = 0
	h.count = 0
	clear(h.buckets)
	h.schema = o.schema
	h.zeroCount = 0
	h.positive = h.positive[:0]
	h.negative = h.negative[:0]
	h.lastResetMs = nowMs
	h.resetScheduled = false
}

// addExemplar keeps e as an exemplar of the native histogram. When there is no
// room left it replaces an exemplar that has expired, or else one of the two
// that are closest in value, to keep the exemplars spread out.
//
// Exemplars carry the time of their observation in milliseconds, which a whole
// batch of spans can share. Between exemplars of the same age the one with the
// lower value is replaced.
func (h *sparseHistogram) addExemplar(o *sparseHistogramOpts, e sparseExemplar) {
	exemplars := h.exemplars

	if len(exemplars) < o.maxExemplars {
		if exemplars == nil {
			exemplars = make([]sparseExemplar, 0, o.maxExemplars)
		}
		i := 0
		for ; i < len(exemplars); i++ {
			if e.value < exemplars[i].value {
				break
			}
		}
		h.exemplars = slices.Insert(exemplars, i, e)
		return
	}

	if len(exemplars) == 1 {
		exemplars[0] = e
		return
	}

	var (
		oldestMs   int64
		oldestIdx  = -1
		minDiff    = -1.0 // Distance between the closest pair of exemplars, on a log scale.
		insertIdx  = -1   // Where e belongs in the order by value.
		replaceIdx = -1
		curLog     float64
		prevLog    float64
	)
	for i, ex := range exemplars {
		if oldestIdx == -1 || ex.timeMs < oldestMs {
			oldestMs = ex.timeMs
			oldestIdx = i
		}
		if insertIdx == -1 && e.value <= ex.value {
			insertIdx = i
		}

		prevLog = curLog
		curLog = math.Log(ex.value)
		if i == 0 {
			continue
		}
		// Of the closest pair, the older exemplar is the one to replace.
		if diff := math.Abs(curLog - prevLog); minDiff == -1 || diff < minDiff {
			minDiff = diff
			if ex.timeMs < exemplars[i-1].timeMs {
				replaceIdx = i
			} else {
				replaceIdx = i - 1
			}
		}
	}
	if insertIdx == -1 {
		insertIdx = len(exemplars)
	}

	if e.timeMs-oldestMs > sparseExemplarTTL.Milliseconds() {
		replaceIdx = oldestIdx
	} else {
		// Inserting e may create a pair that is closer than the closest one so
		// far. Replace its neighbour then, to not make the spread worse.
		eLog := math.Log(e.value)
		if insertIdx > 0 {
			if diff := math.Abs(eLog - math.Log(exemplars[insertIdx-1].value)); diff < minDiff {
				minDiff = diff
				replaceIdx = insertIdx - 1
			}
		}
		if insertIdx < len(exemplars) {
			if diff := math.Abs(math.Log(exemplars[insertIdx].value) - eLog); diff < minDiff {
				replaceIdx = insertIdx
			}
		}
	}

	switch {
	case replaceIdx == insertIdx:
		exemplars[insertIdx] = e
	case replaceIdx < insertIdx:
		copy(exemplars[replaceIdx:], exemplars[replaceIdx+1:insertIdx])
		exemplars[insertIdx-1] = e
	default:
		copy(exemplars[insertIdx+1:], exemplars[insertIdx:replaceIdx])
		exemplars[insertIdx] = e
	}
}

// native returns the native histogram.
func (h *sparseHistogram) native(o *sparseHistogramOpts) *promhistogram.Histogram {
	hist := &promhistogram.Histogram{
		Schema: h.schema,
		Count:  h.count,
		Sum:    h.sum,
	}
	if o.sparse {
		hist.ZeroThreshold = sparseZeroThreshold
		hist.ZeroCount = h.zeroCount
		hist.PositiveSpans, hist.PositiveBuckets = h.positive.spans()
		hist.NegativeSpans, hist.NegativeBuckets = h.negative.spans()
	}
	return hist
}
