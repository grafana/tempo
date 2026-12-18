package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/snappy"
	"github.com/prometheus/client_golang/prometheus"
	prometheus_config "github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/storage/remote"

	"github.com/grafana/tempo/v3/modules/overrides"
)

const tenantLabel = "tenant"

var errDirectStorageClosed = errors.New("storage is closed")

// directStorage remote writes appended metrics straight from memory. There is no
// WAL: committed data is encoded into remote write requests and handed to an
// in-memory queue per endpoint. Data that has not been sent is lost on a crash.
type directStorage struct {
	cfg      *Config
	tenantID string

	endpoints []*directEndpoint

	// Cached from the overrides
	currentHeaders       map[string]string
	sendNativeHistograms atomic.Bool

	// staleMarkers holds the timestamp of recently appended staleness markers by
	// series hash, see isBehindStaleMarker.
	staleMtx      sync.Mutex
	staleMarkers  map[uint64]int64
	newestStaleMs atomic.Int64

	overrides   Overrides
	closeOnce   sync.Once
	closeCh     chan struct{}
	watcherDone chan struct{}

	logger *slog.Logger
}

// directEndpoint is a single remote write destination.
type directEndpoint struct {
	name                 string
	relabelConfigs       []*relabel.Config
	maxSamplesPerRequest int

	queue   *directQueue
	metrics *directMetrics

	// builders recycles request builders, and with them their buffers, between
	// appenders.
	builders sync.Pool
}

var _ Storage = (*directStorage)(nil)

func newDirectStorage(cfg *Config, o Overrides, tenant string, reg prometheus.Registerer) (Storage, error) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		AddSource: true,
	})).With(tenantLabel, tenant)
	reg = prometheus.WrapRegistererWith(prometheus.Labels{tenantLabel: tenant}, reg)

	headers := o.MetricsGeneratorRemoteWriteHeaders(tenant)
	sendNativeHistograms := overrides.HasNativeHistograms(o.MetricsGeneratorGenerateNativeHistograms(tenant))

	s := &directStorage{
		cfg:            cfg,
		tenantID:       tenant,
		currentHeaders: headers,
		staleMarkers:   make(map[uint64]int64),
		overrides:      o,
		closeCh:        make(chan struct{}),
		watcherDone:    make(chan struct{}),
		logger:         logger,
	}
	s.sendNativeHistograms.Store(sendNativeHistograms)

	rwConfigs := generateTenantRemoteWriteConfigs(cfg.RemoteWrite, tenant, headers, cfg.RemoteWriteAddOrgIDHeader, logger, sendNativeHistograms)
	for i, rwCfg := range rwConfigs {
		ep, err := newDirectEndpoint(i, rwCfg, cfg.Direct, reg, logger)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("failed to create remote write endpoint: %w", err), s.closeEndpoints(0))
		}
		s.endpoints = append(s.endpoints, ep)
	}

	go s.watchOverrides()

	return s, nil
}

func newDirectEndpoint(index int, rwCfg *prometheus_config.RemoteWriteConfig, cfg DirectConfig, reg prometheus.Registerer, logger *slog.Logger) (*directEndpoint, error) {
	// Like Prometheus, fall back to a short hash when the endpoint is not named so
	// that endpoints sharing a URL can still be told apart.
	name := rwCfg.Name
	if name == "" {
		sum := sha256.Sum256(fmt.Appendf(nil, "%d/%s", index, rwCfg.URL))
		name = hex.EncodeToString(sum[:])[:6]
	}

	client, err := newDirectWriteClient(name, rwCfg, cfg.RetryOnRateLimit)
	if err != nil {
		return nil, err
	}

	// Redacted to remove any passwords in the URL since this is used as a label.
	metrics, err := newDirectMetrics(reg, name, rwCfg.URL.Redacted())
	if err != nil {
		return nil, fmt.Errorf("failed to register remote write metrics: %w", err)
	}

	return &directEndpoint{
		name:                 name,
		relabelConfigs:       rwCfg.WriteRelabelConfigs,
		maxSamplesPerRequest: cfg.MaxSamplesPerRequest,
		queue:                newDirectQueue(cfg, client, metrics, logger.With("remote_name", name)),
		metrics:              metrics,
	}, nil
}

func (ep *directEndpoint) getBuilder() *requestBuilder {
	if b, ok := ep.builders.Get().(*requestBuilder); ok {
		return b
	}
	return &requestBuilder{endpoint: ep}
}

func (ep *directEndpoint) putBuilder(b *requestBuilder) {
	b.reset()
	b.requests = nil
	b.err = nil
	ep.builders.Put(b)
}

func newDirectWriteClient(name string, rwCfg *prometheus_config.RemoteWriteConfig, retryOnRateLimit bool) (remote.WriteClient, error) {
	return remote.NewWriteClient(name, &remote.ClientConfig{
		URL:              rwCfg.URL,
		WriteProtoMsg:    rwCfg.ProtobufMessage,
		Timeout:          rwCfg.RemoteTimeout,
		HTTPClientConfig: rwCfg.HTTPClientConfig,
		SigV4Config:      rwCfg.SigV4Config,
		AzureADConfig:    rwCfg.AzureADConfig,
		GoogleIAMConfig:  rwCfg.GoogleIAMConfig,
		Headers:          rwCfg.Headers,
		RetryOnRateLimit: retryOnRateLimit,
		RoundRobinDNS:    rwCfg.RoundRobinDNS,
	})
}

func (s *directStorage) Appender(context.Context) storage.Appender {
	s.pruneStaleMarkers(time.Now())

	a := &directAppender{
		storage:              s,
		sendNativeHistograms: s.sendNativeHistograms.Load(),
		builders:             make([]*requestBuilder, 0, len(s.endpoints)),
	}
	for _, ep := range s.endpoints {
		a.builders = append(a.builders, ep.getBuilder())
		if len(ep.relabelConfigs) > 0 && a.labelsBuilder == nil {
			a.labelsBuilder = labels.NewBuilder(labels.EmptyLabels())
		}
	}
	return a
}

// staleMarkerRetention is how long a staleness marker is remembered. Samples that
// could land behind a marker are at most a couple of minutes old.
const staleMarkerRetention = 5 * time.Minute

func (s *directStorage) recordStaleMarker(l labels.Labels, timestampMs int64) {
	s.staleMtx.Lock()
	s.staleMarkers[l.Hash()] = timestampMs
	s.staleMtx.Unlock()

	for {
		newest := s.newestStaleMs.Load()
		if timestampMs <= newest || s.newestStaleMs.CompareAndSwap(newest, timestampMs) {
			return
		}
	}
}

// isBehindStaleMarker reports if a sample is not newer than the staleness marker
// that was last appended for its series.
//
// When a series is removed as stale and then shows up again, the registry starts it
// with a zero sample timestamped in the past, which can be older than the marker. It
// counts on the storage to reject that sample as out of order, like the WAL does.
func (s *directStorage) isBehindStaleMarker(l labels.Labels, timestampMs int64) bool {
	// Fast path: samples are nearly always newer than any marker.
	if timestampMs > s.newestStaleMs.Load() {
		return false
	}

	s.staleMtx.Lock()
	defer s.staleMtx.Unlock()

	marker, ok := s.staleMarkers[l.Hash()]
	return ok && timestampMs <= marker
}

func (s *directStorage) pruneStaleMarkers(now time.Time) {
	s.staleMtx.Lock()
	defer s.staleMtx.Unlock()

	cutoff := now.Add(-staleMarkerRetention).UnixMilli()
	for hash, timestampMs := range s.staleMarkers {
		if timestampMs < cutoff {
			delete(s.staleMarkers, hash)
		}
	}
}

func (s *directStorage) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.logger.Info("closing remote write storage")
		close(s.closeCh)
		<-s.watcherDone

		err = s.closeEndpoints(s.cfg.RemoteWriteFlushDeadline)
	})
	return err
}

// closeEndpoints stops all queues, giving them flushDeadline to drain.
func (s *directStorage) closeEndpoints(flushDeadline time.Duration) error {
	var wg sync.WaitGroup
	for _, ep := range s.endpoints {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ep.queue.stop(flushDeadline)
		}()
	}
	wg.Wait()

	var errs []error
	for _, ep := range s.endpoints {
		errs = append(errs, ep.metrics.unregister())
	}
	return errors.Join(errs...)
}

func (s *directStorage) watchOverrides() {
	defer close(s.watcherDone)

	t := time.NewTicker(30 * time.Second)
	defer t.Stop()

	for {
		select {
		case <-t.C:
			s.updateFromOverrides()
		case <-s.closeCh:
			return
		}
	}
}

// updateFromOverrides swaps the write clients if the tenant's remote write headers
// changed. Requests that are already encoded keep their contents but are sent with
// the new client.
func (s *directStorage) updateFromOverrides() {
	newHeaders := s.overrides.MetricsGeneratorRemoteWriteHeaders(s.tenantID)
	newSendNativeHistograms := overrides.HasNativeHistograms(s.overrides.MetricsGeneratorGenerateNativeHistograms(s.tenantID))

	s.sendNativeHistograms.Store(newSendNativeHistograms)

	if headersEqual(s.currentHeaders, newHeaders) {
		return
	}

	s.logger.Info("updating remote write configuration")

	rwConfigs := generateTenantRemoteWriteConfigs(s.cfg.RemoteWrite, s.tenantID, newHeaders, s.cfg.RemoteWriteAddOrgIDHeader, s.logger, newSendNativeHistograms)

	clients := make([]remote.WriteClient, 0, len(rwConfigs))
	for i, rwCfg := range rwConfigs {
		client, err := newDirectWriteClient(s.endpoints[i].name, rwCfg, s.cfg.Direct.RetryOnRateLimit)
		if err != nil {
			metricStorageRemoteWriteUpdateFailed.WithLabelValues(s.tenantID).Inc()
			s.logger.Warn("Failed to update remote write configuration. Remote write will continue with previous configuration", "err", err.Error())
			return
		}
		clients = append(clients, client)
	}

	for i, client := range clients {
		s.endpoints[i].queue.setClient(client)
	}
	s.currentHeaders = newHeaders
}

// directAppender encodes appended data into remote write requests as it arrives, so
// a collection is only ever held in memory in its compressed form.
//
// An appender must not be used concurrently, or after Commit or Rollback.
type directAppender struct {
	storage              *directStorage
	builders             []*requestBuilder
	sendNativeHistograms bool

	// seq numbers the appended series. It is returned as the series reference so
	// that AppendExemplar can tell if it follows the Append of the same series.
	seq uint64

	// The labels and kind of the series appended last. Consecutive appends to the
	// same series are merged into one series so that they stay in one request:
	// requests of a collection are sent concurrently, which must not reorder the
	// samples of a series.
	lastLabels labels.Labels
	lastKind   sampleKind

	// labelsBuilder is only set if an endpoint has write relabel configs.
	labelsBuilder *labels.Builder
}

type sampleKind int

const (
	sampleKindNone sampleKind = iota
	sampleKindFloat
	sampleKindHistogram
)

var _ storage.Appender = (*directAppender)(nil)

// continuesSeries reports if an append is for the series that was appended last.
// If it is not, it starts a new series.
func (a *directAppender) continuesSeries(l labels.Labels, kind sampleKind) bool {
	if a.lastKind == kind && labels.Equal(a.lastLabels, l) {
		return true
	}
	a.seq++
	a.lastLabels = l
	a.lastKind = kind
	return false
}

// seriesFor returns the series to append to in a builder, or nil if the series was
// dropped by relabeling.
func (a *directAppender) seriesFor(b *requestBuilder, l labels.Labels, continues bool) *prompb.TimeSeries {
	if !continues {
		return b.addSeries(a, l)
	}
	if !b.lastKept {
		return nil
	}
	return &b.series[b.used-1]
}

func (a *directAppender) Append(_ storage.SeriesRef, l labels.Labels, t int64, v float64) (storage.SeriesRef, error) {
	if a.storage.isBehindStaleMarker(l, t) {
		return 0, storage.ErrOutOfOrderSample
	}
	if value.IsStaleNaN(v) {
		a.storage.recordStaleMarker(l, t)
	}

	continues := a.continuesSeries(l, sampleKindFloat)
	for _, b := range a.builders {
		ts := a.seriesFor(b, l, continues)
		if ts == nil {
			continue
		}
		ts.Samples = append(ts.Samples, prompb.Sample{Timestamp: t, Value: v})
		b.added(requestCounts{samples: 1}, t)
	}
	return storage.SeriesRef(a.seq), nil
}

func (a *directAppender) AppendHistogram(_ storage.SeriesRef, l labels.Labels, t int64, h *histogram.Histogram, fh *histogram.FloatHistogram) (storage.SeriesRef, error) {
	if h == nil && fh == nil {
		return 0, errors.New("no histogram to append")
	}
	if a.storage.isBehindStaleMarker(l, t) {
		return 0, storage.ErrOutOfOrderSample
	}

	continues := a.continuesSeries(l, sampleKindHistogram)
	for _, b := range a.builders {
		if !a.sendNativeHistograms {
			b.lastKept = false
			continue
		}
		ts := a.seriesFor(b, l, continues)
		if ts == nil {
			continue
		}
		if h != nil {
			ts.Histograms = append(ts.Histograms, prompb.FromIntHistogram(t, h))
		} else {
			ts.Histograms = append(ts.Histograms, prompb.FromFloatHistogram(t, fh))
		}
		b.added(requestCounts{histograms: 1}, t)
	}
	return storage.SeriesRef(a.seq), nil
}

// AppendExemplar attaches the exemplar to the series that was appended last if ref
// is the reference returned by that append. Otherwise the exemplar is sent as a
// series of its own.
func (a *directAppender) AppendExemplar(ref storage.SeriesRef, l labels.Labels, e exemplar.Exemplar) (storage.SeriesRef, error) {
	followsAppend := ref != 0 && uint64(ref) == a.seq
	if !followsAppend {
		a.seq++
		a.lastKind = sampleKindNone
		ref = storage.SeriesRef(a.seq)
	}

	for _, b := range a.builders {
		var ts *prompb.TimeSeries
		if followsAppend {
			if !b.lastKept {
				continue
			}
			ts = &b.series[b.used-1]
		} else if ts = b.addSeries(a, l); ts == nil {
			continue
		}

		ts.Exemplars = append(ts.Exemplars, prompb.Exemplar{
			Labels:    prompb.FromLabels(e.Labels, nil),
			Value:     e.Value,
			Timestamp: e.Ts,
		})
		b.added(requestCounts{exemplars: 1}, e.Ts)
	}
	return ref, nil
}

func (a *directAppender) Commit() error {
	defer a.release()

	for _, b := range a.builders {
		b.seal()
		if b.err != nil {
			return fmt.Errorf("failed to encode remote write request: %w", b.err)
		}
	}

	var err error
	for _, b := range a.builders {
		if !b.endpoint.queue.enqueue(b.requests) {
			err = errDirectStorageClosed
		}
	}
	return err
}

func (a *directAppender) Rollback() error {
	a.release()
	return nil
}

// release discards anything that was not enqueued and returns the builders for
// reuse.
func (a *directAppender) release() {
	for _, b := range a.builders {
		b.endpoint.putBuilder(b)
	}
	a.builders = nil
}

func (a *directAppender) SetOptions(*storage.AppendOptions) {}

func (a *directAppender) UpdateMetadata(storage.SeriesRef, labels.Labels, metadata.Metadata) (storage.SeriesRef, error) {
	return 0, nil
}

func (a *directAppender) AppendSTZeroSample(storage.SeriesRef, labels.Labels, int64, int64) (storage.SeriesRef, error) {
	return 0, nil
}

func (a *directAppender) AppendHistogramSTZeroSample(storage.SeriesRef, labels.Labels, int64, int64, *histogram.Histogram, *histogram.FloatHistogram) (storage.SeriesRef, error) {
	return 0, nil
}

// requestBuilder accumulates series for one endpoint and encodes them into a
// request every max_samples_per_request samples.
type requestBuilder struct {
	endpoint *directEndpoint

	// series is reused between requests, only the first used entries are valid.
	series []prompb.TimeSeries
	used   int
	// lastKept is false if the series appended last was dropped by relabeling.
	lastKept bool

	counts            requestCounts
	newestTimestampMs int64

	requests directCollection
	err      error

	// Scratch buffers for marshalling and compressing.
	marshalBuf  []byte
	compressBuf []byte
}

// addSeries starts a new series and returns it, or nil if relabeling dropped it.
func (b *requestBuilder) addSeries(a *directAppender, l labels.Labels) *prompb.TimeSeries {
	if len(b.endpoint.relabelConfigs) > 0 {
		a.labelsBuilder.Reset(l)
		if !relabel.ProcessBuilder(a.labelsBuilder, b.endpoint.relabelConfigs...) {
			b.lastKept = false
			return nil
		}
		l = a.labelsBuilder.Labels()
	}

	// Seal before adding, not after: exemplars are appended after their series and
	// have to end up in the same request.
	if b.counts.units() >= b.endpoint.maxSamplesPerRequest {
		b.seal()
	}

	if b.used == len(b.series) {
		b.series = append(b.series, prompb.TimeSeries{})
	}
	ts := &b.series[b.used]
	b.used++
	b.lastKept = true

	ts.Labels = prompb.FromLabels(l, ts.Labels)
	ts.Samples = ts.Samples[:0]
	ts.Exemplars = ts.Exemplars[:0]
	ts.Histograms = ts.Histograms[:0]

	return ts
}

func (b *requestBuilder) added(c requestCounts, timestampMs int64) {
	b.counts.add(c)
	b.newestTimestampMs = max(b.newestTimestampMs, timestampMs)
}

// seal encodes the accumulated series into a request.
func (b *requestBuilder) seal() {
	if b.used == 0 || b.err != nil {
		return
	}

	req := prompb.WriteRequest{Timeseries: b.series[:b.used]}

	size := req.Size()
	if cap(b.marshalBuf) < size {
		b.marshalBuf = make([]byte, size)
	}
	raw := b.marshalBuf[:size]
	if _, err := req.MarshalToSizedBuffer(raw); err != nil {
		b.err = err
		return
	}

	// Compress into the scratch buffer and keep a copy of the exact size, the
	// worst-case buffer snappy needs is much larger than the result.
	if n := snappy.MaxEncodedLen(size); len(b.compressBuf) < n {
		b.compressBuf = make([]byte, n)
	}
	body := slices.Clone(snappy.Encode(b.compressBuf, raw))

	b.requests = append(b.requests, &directRequest{
		body:              body,
		counts:            b.counts,
		newestTimestampMs: b.newestTimestampMs,
	})

	b.reset()
}

// reset drops the series accumulated so far, keeping the buffers.
func (b *requestBuilder) reset() {
	b.used = 0
	b.lastKept = false
	b.counts = requestCounts{}
	b.newestTimestampMs = 0
}
