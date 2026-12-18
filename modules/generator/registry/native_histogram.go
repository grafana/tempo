package registry

import (
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/exemplar"
	promhistogram "github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/storage"
	"go.uber.org/multierr"

	tempo_util "github.com/grafana/tempo/v3/pkg/util"
)

type nativeHistogram struct {
	metricName string

	// TODO: we can also switch to a HistrogramVec and let prometheus handle the labels. This would remove the series map
	//  and all locking around it.
	//  Downside: you need to list labels at creation time while our interfaces only pass labels at observe time, this
	//  will requires a bigger refactor, maybe something for a second pass?
	//  Might break processors that have variable amount of labels...
	//  promHistogram prometheus.HistogramVec

	seriesMtx    sync.Mutex
	series       map[uint64]*nativeHistogramSeries
	seriesDemand *Cardinality

	lifecycler Limiter

	buckets []float64

	traceIDLabelName string

	// opts are the histogram options of the current overrides. bucketLabels is a
	// scratch builder for the labels of the classic buckets. Both are guarded by
	// seriesMtx.
	opts         *sparseHistogramOpts
	bucketLabels *labels.Builder

	// Can be "native", classic", "both" to determine which histograms to
	// generate.  A diff in the configured value on the processors will cause a
	// reload of the process, and a new instance of the histogram to be created.
	histogramOverride HistogramMode

	overrides Overrides
	// The tenant for this registry instance is received at create time and does not change.
	tenant string

	externalLabels map[string]string

	// classic
	nameCount  string
	nameSum    string
	nameBucket string
}

type nativeHistogramSeries struct {
	// labels should not be modified after creation
	labels      labels.Labels
	lastUpdated int64

	// opts are the options hist was created with. The series is recreated when
	// the overrides they were built from change.
	opts *sparseHistogramOpts
	hist sparseHistogram

	// firstSeries is used to track if this series is new to the counter.
	// This is used in classic histograms to ensure that new counters begin with 0.
	// This avoids Prometheus throwing away the first value in the series,
	// due to the transition from null -> x.
	firstSeries bool

	// classic, empty if the classic histograms are not emitted
	countLabels labels.Labels
	sumLabels   labels.Labels
}

func (hs *nativeHistogramSeries) isNew() bool {
	return hs.firstSeries
}

func (hs *nativeHistogramSeries) registerSeenSeries() {
	hs.firstSeries = false
}

var (
	_ Histogram = (*nativeHistogram)(nil)
	_ metric    = (*nativeHistogram)(nil)
)

func newNativeHistogram(name string, buckets []float64, lifecycler Limiter, traceIDLabelName string, histogramOverride HistogramMode, externalLabels map[string]string, tenant string, overrides Overrides, staleDuration time.Duration) *nativeHistogram {
	if traceIDLabelName == "" {
		traceIDLabelName = "traceID"
	}

	// Defensively copy and sort the classic buckets, matching newHistogram. In
	// hybrid/both mode these reach prometheus.NewHistogram, which panics on
	// non-monotonic buckets, and classic le buckets must be ascending anyway. A
	// static histogram_buckets config is not validated upstream. Copying avoids
	// mutating the caller's slice.
	sorted := make([]float64, len(buckets))
	copy(sorted, buckets)
	sort.Float64s(sorted)
	buckets = sorted

	return &nativeHistogram{
		metricName:        name,
		series:            make(map[uint64]*nativeHistogramSeries),
		seriesDemand:      NewCardinality(staleDuration, removeStaleSeriesInterval),
		lifecycler:        lifecycler,
		traceIDLabelName:  traceIDLabelName,
		bucketLabels:      labels.NewBuilder(labels.EmptyLabels()),
		buckets:           buckets,
		histogramOverride: histogramOverride,
		externalLabels:    externalLabels,
		overrides:         overrides,
		tenant:            tenant,

		// classic
		nameCount:  fmt.Sprintf("%s_count", name),
		nameSum:    fmt.Sprintf("%s_sum", name),
		nameBucket: fmt.Sprintf("%s_bucket", name),
	}
}

func (h *nativeHistogram) ObserveWithExemplar(lbls labels.Labels, value float64, traceID string, multiplier float64) {
	h.observeWithExemplarWithHashAt(lbls, lbls.Hash(), value, traceID, multiplier, time.Now().UnixMilli())
}

func (h *nativeHistogram) ObserveBorrowed(lbls *BorrowedLabels, value float64, traceID []byte, multiplier float64, timeMs int64) {
	h.observeWithExemplarWithHashAt(lbls.Labels, lbls.Hash, value, tempo_util.TraceIDToHexString(traceID), multiplier, timeMs)
}

func (h *nativeHistogram) ObserveBorrowedWithEncodedTraceID(lbls *BorrowedLabels, value float64, traceID string, multiplier float64, timeMs int64) {
	h.observeWithExemplarWithHashAt(lbls.Labels, lbls.Hash, value, traceID, multiplier, timeMs)
}

func (h *nativeHistogram) observeWithExemplarWithHashAt(lbls labels.Labels, hash uint64, value float64, traceID string, multiplier float64, timeMs int64) {
	h.seriesDemand.Insert(hash)

	h.seriesMtx.Lock()
	defer h.seriesMtx.Unlock()

	s, lbls, hash := resolveSeries(h.series, hash, lbls, h.lifecycler, h.activeSeriesPerHistogramSerie())
	if s != nil {
		h.updateSeries(hash, s, value, traceID, multiplier, timeMs)
		return
	}
	h.series[hash] = h.newSeries(lbls, hash, value, traceID, multiplier, timeMs)
}

func (h *nativeHistogram) newSeries(lbls labels.Labels, hash uint64, value float64, traceID string, multiplier float64, timeMs int64) *nativeHistogramSeries {
	opts := h.currentOpts()

	newSeries := &nativeHistogramSeries{
		lastUpdated: 0,
		firstSeries: true,
		opts:        opts,
		hist:        newSparseHistogram(opts, timeMs),
	}

	h.updateSeries(hash, newSeries, value, traceID, multiplier, timeMs)

	lb := newSeriesLabelsBuilder(lbls, h.externalLabels)

	lb.Set(model.MetricNameLabel, h.metricName)
	newSeries.labels = lb.Labels()

	if opts.classic {
		// _count
		lb.Set(model.MetricNameLabel, h.nameCount)
		newSeries.countLabels = lb.Labels()

		// _sum
		lb.Set(model.MetricNameLabel, h.nameSum)
		newSeries.sumLabels = lb.Labels()
	}

	return newSeries
}

// currentOpts returns the histogram options for the current overrides. The
// options are shared by all series created while the overrides stay the same.
// seriesMtx has to be held.
func (h *nativeHistogram) currentOpts() *sparseHistogramOpts {
	hsh, bucketFactor, maxBucketNum, minResetDur := h.hashOverrides()
	if h.opts == nil || h.opts.hash != hsh {
		// The native histogram only uses the static buckets when the classic
		// histograms are enabled.
		h.opts = newSparseHistogramOpts(hsh, hasClassicHistograms(h.histogramOverride), h.buckets, bucketFactor, maxBucketNum, minResetDur)
	}
	return h.opts
}

func (h *nativeHistogram) updateSeries(hash uint64, s *nativeHistogramSeries, value float64, traceID string, multiplier float64, timeMs int64) {
	// multiplier is 1 on the common path, so this loop runs exactly once.
	//
	// Interface contract: empty trace ID (including all-zero IDs, which
	// hex-encode to "") means no exemplar.
	for i := 0.0; i < multiplier; i++ {
		s.hist.observe(s.opts, value, traceID, timeMs)
	}

	// lastUpdated rides the observation call (timeMs is supplied by the
	// caller: the batch timestamp on the borrowed path, time.Now() on the
	// owned path) instead of a per-observation time.Now(); removeStaleSeries
	// compares against it under the same seriesMtx.
	s.lastUpdated = timeMs
	h.lifecycler.OnUpdate(hash, h.activeSeriesPerHistogramSerie())
}

func (h *nativeHistogram) name() string {
	return h.metricName
}

func (h *nativeHistogram) collectMetrics(appender storage.Appender, timeMs int64) error {
	h.seriesMtx.Lock()
	defer h.seriesMtx.Unlock()

	for _, s := range h.series {
		s.hist.resetIfDue(s.opts, timeMs)

		// If we are in "both" or "classic" mode, also emit classic histograms.
		if hasClassicHistograms(h.histogramOverride) {
			classicErr := h.classicHistograms(appender, timeMs, s)
			if classicErr != nil {
				return classicErr
			}
		}

		// If we are in "both" or "native" mode, also emit native histograms.
		if hasNativeHistograms(h.histogramOverride) {
			nativeErr := h.nativeHistograms(appender, timeMs, s)
			if nativeErr != nil {
				return nativeErr
			}
		}

		// Mark the series as seen after all histogram types have been emitted.
		if s.isNew() {
			s.registerSeenSeries()
		}
	}

	return nil
}

func (h *nativeHistogram) countActiveSeries() int {
	h.seriesMtx.Lock()
	defer h.seriesMtx.Unlock()

	return len(h.series) * int(h.activeSeriesPerHistogramSerie())
}

func (h *nativeHistogram) countSeriesDemand() int {
	est := h.seriesDemand.Estimate()
	return int(est) * int(h.activeSeriesPerHistogramSerie())
}

func (h *nativeHistogram) removeStaleSeries(appender storage.Appender, timeMs, staleTimeMs int64) error {
	overridesHash, _, _, _ := h.hashOverrides()

	h.seriesMtx.Lock()
	defer h.seriesMtx.Unlock()

	errs := []error{}
	for hash, s := range h.series {
		if s.opts.hash != overridesHash {
			// The overrides have changed, so we need to recreate the series.
			delete(h.series, hash)
			h.lifecycler.OnDelete(hash, h.activeSeriesPerHistogramSerie())
			continue
		}

		if s.lastUpdated < staleTimeMs {
			if appender == nil {
				delete(h.series, hash)
				h.lifecycler.OnDelete(hash, h.activeSeriesPerHistogramSerie())
				continue
			}

			appendStale := func(lbls labels.Labels) {
				staleValue := math.Float64frombits(value.StaleNaN)
				_, err := appender.Append(0, lbls, timeMs, staleValue)
				if err != nil {
					errs = append(errs, err)
				}
			}

			if s.opts.classic {
				appendStale(s.countLabels)
				appendStale(s.sumLabels)

				// Build bucket labels from the native series' base labels,
				// preserving dimensions and external labels.
				lb := h.bucketLabels
				lb.Reset(s.labels)
				lb.Set(model.MetricNameLabel, h.nameBucket)

				for _, upperBound := range s.opts.upperBounds {
					lb.Set(labels.BucketLabel, formatFloat(upperBound))
					appendStale(lb.Labels())
				}
				lb.Set(labels.BucketLabel, "+Inf")
				appendStale(lb.Labels())
			}

			if hasNativeHistograms(h.histogramOverride) {
				appendStale(s.labels)
			}

			delete(h.series, hash)
			h.lifecycler.OnDelete(hash, h.activeSeriesPerHistogramSerie())
		}
	}
	h.seriesDemand.Advance()

	if len(errs) > 0 {
		return multierr.Combine(errs...)
	}
	return nil
}

func (h *nativeHistogram) hashOverrides() (uint64, float64, uint32, time.Duration) {
	var (
		bucketFactor = h.overrides.MetricsGeneratorNativeHistogramBucketFactor(h.tenant)
		maxBucketNum = h.overrides.MetricsGeneratorNativeHistogramMaxBucketNumber(h.tenant)
		minResetDur  = h.overrides.MetricsGeneratorNativeHistogramMinResetDuration(h.tenant)
	)

	hsh := fnv.New64a()

	_ = binary.Write(hsh, binary.LittleEndian, bucketFactor)
	_ = binary.Write(hsh, binary.LittleEndian, maxBucketNum)
	_ = binary.Write(hsh, binary.LittleEndian, minResetDur)

	return hsh.Sum64(), bucketFactor, maxBucketNum, minResetDur
}

func (h *nativeHistogram) activeSeriesPerHistogramSerie() uint32 {
	total := uint32(0)
	if hasClassicHistograms(h.histogramOverride) {
		// sum + count + #buckets
		total += 2 + uint32(len(h.buckets))
		// check for +Inf bucket
		if len(h.buckets) > 0 && !math.IsInf(h.buckets[len(h.buckets)-1], 1) {
			total++ // +Inf bucket
		}
	}
	if hasNativeHistograms(h.histogramOverride) {
		total++
	}
	return total
}

func (h *nativeHistogram) nativeHistograms(appender storage.Appender, timeMs int64, s *nativeHistogramSeries) error {
	lbls := s.labels

	// If this is a new series, append a zero histogram at the end of the last minute.
	// This avoids Prometheus throwing away the first value when a metric is aged out
	// and recreated (the transition from null -> x).
	if s.isNew() {
		endOfLastMinuteMs := getEndOfLastMinuteMs(timeMs)
		zeroHist := &promhistogram.Histogram{
			Schema: s.hist.schema,
		}
		_, err := appender.AppendHistogram(0, lbls, endOfLastMinuteMs, zeroHist, nil)
		if err != nil && !isOutOfOrderError(err) {
			return err
		}
	}

	ref, err := appender.AppendHistogram(0, lbls, timeMs, s.hist.native(s.opts), nil)
	if err != nil {
		return err
	}

	// The exemplars stay with the histogram until newer ones replace them, so they
	// are sent again with every collection. With classic buckets there are none
	// here: the exemplars are attached to the classic buckets instead.
	for _, ex := range s.hist.exemplars {
		_, err = appender.AppendExemplar(ref, lbls, exemplar.Exemplar{
			Labels: labels.FromStrings(h.traceIDLabelName, ex.traceID),
			Value:  ex.value,
			Ts:     timeMs,
		})
		if err != nil {
			return err
		}
	}

	return nil
}

func (h *nativeHistogram) classicHistograms(appender storage.Appender, timeMs int64, s *nativeHistogramSeries) error {
	// A new series gets a zero sample at the end of the last minute before its
	// first value, like the native histogram does.
	endOfLastMinuteMs := getEndOfLastMinuteMs(timeMs)
	appendZero := func(lbls labels.Labels) error {
		if !s.isNew() {
			return nil
		}
		_, err := appender.Append(0, lbls, endOfLastMinuteMs, 0)
		if err != nil && !isOutOfOrderError(err) {
			return err
		}
		return nil
	}

	if err := appendZero(s.sumLabels); err != nil {
		return err
	}
	if err := appendZero(s.countLabels); err != nil {
		return err
	}

	// sum
	if _, err := appender.Append(0, s.sumLabels, timeMs, s.hist.sum); err != nil {
		return err
	}

	// count
	if _, err := appender.Append(0, s.countLabels, timeMs, float64(s.hist.count)); err != nil {
		return err
	}

	// bucket
	lb := h.bucketLabels
	lb.Reset(s.labels)
	lb.Set(model.MetricNameLabel, h.nameBucket)

	appendBucket := func(i int, le string, cumulativeCount uint64) error {
		lb.Set(labels.BucketLabel, le)
		lbls := lb.Labels()

		if err := appendZero(lbls); err != nil {
			return err
		}
		ref, err := appender.Append(0, lbls, timeMs, float64(cumulativeCount))
		if err != nil {
			return err
		}

		// An exemplar is sent once, then it makes room for the next one.
		if i >= len(s.hist.bucketExemplars) || s.hist.bucketExemplars[i].traceID == "" {
			return nil
		}
		ex := &s.hist.bucketExemplars[i]
		_, err = appender.AppendExemplar(ref, lbls, exemplar.Exemplar{
			Labels: labels.FromStrings(h.traceIDLabelName, ex.traceID),
			Value:  ex.value,
			Ts:     timeMs,
		})
		if err != nil {
			// Keep the exemplar for the next collection.
			return err
		}
		*ex = sparseExemplar{}
		return nil
	}

	var cumulativeCount uint64
	for i, upperBound := range s.opts.upperBounds {
		cumulativeCount += s.hist.buckets[i]
		if err := appendBucket(i, formatFloat(upperBound), cumulativeCount); err != nil {
			return err
		}
	}
	return appendBucket(len(s.opts.upperBounds), "+Inf", s.hist.count)
}
