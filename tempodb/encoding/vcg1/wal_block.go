package vcg1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/grafana/dskit/multierror"
	"go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/grafana/tempo/v3/pkg/dataquality"
	"github.com/grafana/tempo/v3/pkg/model"
	"github.com/grafana/tempo/v3/pkg/model/trace"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

var _ common.WALBlock = (*walBlock)(nil)

// walSegment represents one flushed, immutable .cg segment file in a vCG1 WAL block directory.
type walSegment struct {
	path  string
	block *backendBlock
}

type walBlock struct {
	meta           *backend.BlockMeta
	path           string
	decoder        model.ObjectDecoder // nil when opened read-only via openWALBlock
	ingestionSlack time.Duration
	conv           *vparquet5.TraceConverter

	mtx           sync.Mutex
	pending       []*vparquet5.Trace
	unflushedSize int64
	flushedSize   int64
	nextSeg       int

	flushedMtx sync.RWMutex
	flushed    []*walSegment
}

func (b *walBlock) walPath() string {
	return filepath.Join(b.path, fmt.Sprintf("%s+%s+%s", b.meta.BlockID, b.meta.TenantID, VersionString))
}

func (b *walBlock) segmentPath(n int) string {
	return filepath.Join(b.walPath(), fmt.Sprintf("%010d", n))
}

func (b *walBlock) readSegments() []*walSegment {
	b.flushedMtx.RLock()
	defer b.flushedMtx.RUnlock()
	out := make([]*walSegment, len(b.flushed))
	copy(out, b.flushed)
	return out
}

func (b *walBlock) addSegment(seg *walSegment) {
	b.flushedMtx.Lock()
	defer b.flushedMtx.Unlock()
	b.flushed = append(b.flushed, seg)
}

// parseWALName validates <blockID>+<tenantID>+vCG1.
func parseWALName(filename string) error {
	splits := strings.Split(filename, "+")
	if len(splits) != 3 {
		return fmt.Errorf("unable to parse %s: unexpected number of segments", filename)
	}
	if _, err := uuid.Parse(splits[0]); err != nil {
		return fmt.Errorf("unable to parse %s: error parsing uuid: %w", filename, err)
	}
	if len(splits[1]) == 0 {
		return fmt.Errorf("unable to parse %s: 0 length tenant", filename)
	}
	if splits[2] != VersionString {
		return fmt.Errorf("unable to parse %s: unexpected version %s", filename, splits[2])
	}
	return nil
}

func ownsWALBlock(entry fs.DirEntry) bool {
	if !entry.IsDir() {
		return false
	}
	return parseWALName(entry.Name()) == nil
}

func createWALBlock(meta *backend.BlockMeta, path, dataEncoding string, ingestionSlack time.Duration) (*walBlock, error) {
	if meta == nil {
		return nil, errors.New("meta must not be nil")
	}
	m := *meta
	m.Version = VersionString
	m.DedicatedColumns = nil

	dec, err := model.NewObjectDecoder(dataEncoding)
	if err != nil {
		return nil, err
	}

	b := &walBlock{
		meta:           &m,
		path:           path,
		decoder:        dec,
		ingestionSlack: ingestionSlack,
		conv:           vparquet5.NewTraceConverter(),
	}

	if err := os.MkdirAll(b.walPath(), 0o700); err != nil {
		return nil, fmt.Errorf("error creating vCG1 wal dir: %w", err)
	}

	metaBytes, err := json.Marshal(b.meta)
	if err != nil {
		return nil, fmt.Errorf("error marshaling wal meta json: %w", err)
	}
	metaPath := filepath.Join(b.walPath(), backend.MetaName)
	if err := os.WriteFile(metaPath, metaBytes, 0o600); err != nil {
		return nil, fmt.Errorf("error writing wal meta json: %w", err)
	}

	return b, nil
}

func openWALBlock(filename, path string, ingestionSlack, _ time.Duration) (common.WALBlock, error, error) {
	if err := parseWALName(filename); err != nil {
		return nil, nil, err
	}

	dir := filepath.Join(path, filename)
	metaPath := filepath.Join(dir, backend.MetaName)
	metaBytes, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, nil, fmt.Errorf("error reading wal meta json: %s: %w", metaPath, err)
	}

	meta := &backend.BlockMeta{}
	if err := json.Unmarshal(metaBytes, meta); err != nil {
		return nil, nil, fmt.Errorf("error unmarshaling wal meta json: %s: %w", metaPath, err)
	}
	meta.Version = VersionString
	meta.TotalObjects = 0

	b := &walBlock{
		meta:           meta,
		path:           path,
		ingestionSlack: ingestionSlack,
		conv:           vparquet5.NewTraceConverter(),
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("error reading wal dir %s: %w", dir, err)
	}

	var warnings multierror.MultiError
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == backend.MetaName || name == backend.DeletedMetaName || strings.HasSuffix(name, ".tmp") {
			continue
		}
		if segNum, parseErr := strconv.Atoi(name); parseErr == nil && segNum > b.nextSeg {
			b.nextSeg = segNum
		}
		segPath := filepath.Join(dir, name)
		seg, nTraces, segSize, err := openWALSegment(segPath, b.meta)
		if err != nil {
			warnings.Add(fmt.Errorf("error opening vCG1 wal segment %s: %w", segPath, err))
			continue
		}
		b.flushed = append(b.flushed, seg)
		b.flushedSize += segSize
		b.meta.TotalObjects += int64(nTraces)
	}

	return b, warnings.Err(), nil
}

func openWALSegment(segPath string, parentMeta *backend.BlockMeta) (*walSegment, uint32, int64, error) {
	st, err := os.Stat(segPath)
	if err != nil {
		return nil, 0, 0, err
	}
	if st.Size() < cg.TrailerLen {
		return nil, 0, 0, fmt.Errorf("segment too small (%d bytes)", st.Size())
	}
	f, err := os.Open(segPath)
	if err != nil {
		return nil, 0, 0, err
	}
	defer f.Close()

	var trBuf [cg.TrailerLen]byte
	if _, err := f.ReadAt(trBuf[:], st.Size()-cg.TrailerLen); err != nil {
		return nil, 0, 0, fmt.Errorf("reading trailer: %w", err)
	}
	trailer, err := cg.ParseTrailer(trBuf[:])
	if err != nil {
		return nil, 0, 0, fmt.Errorf("parsing trailer: %w", err)
	}
	if int64(trailer.FooterLen)+cg.TrailerLen > st.Size() {
		return nil, 0, 0, fmt.Errorf("footer length %d exceeds file size %d", trailer.FooterLen, st.Size())
	}
	footerBuf := make([]byte, trailer.FooterLen)
	if _, err := f.ReadAt(footerBuf, st.Size()-cg.TrailerLen-int64(trailer.FooterLen)); err != nil {
		return nil, 0, 0, fmt.Errorf("reading footer: %w", err)
	}
	dec, err := decoder()
	if err != nil {
		return nil, 0, 0, err
	}
	footer, err := cg.DecodeFooter(dec, footerBuf)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("decoding footer: %w", err)
	}

	nTraces := footer.Rows[cgtrace.TTraces]
	segMeta := *parentMeta
	segMeta.Version = VersionString
	segMeta.Size_ = uint64(st.Size())
	segMeta.FooterSize = trailer.FooterLen
	segMeta.TotalObjects = int64(nTraces)
	segMeta.TotalRecords = 1

	seg := &walSegment{
		path:  segPath,
		block: &backendBlock{meta: &segMeta, reader: &walFileReader{path: segPath}},
	}
	return seg, nTraces, st.Size(), nil
}

func (b *walBlock) BlockMeta() *backend.BlockMeta {
	return b.meta
}

func (b *walBlock) MetaSnapshot() *backend.BlockMeta {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	out := *b.meta
	return &out
}

func (b *walBlock) IngestionSlack() time.Duration {
	return b.ingestionSlack
}

func (b *walBlock) Validate(context.Context) error {
	return util.ErrUnsupported
}

func (b *walBlock) Append(id common.ID, buff []byte, start, end uint32, adjustIngestionSlack bool) error {
	if b.decoder == nil {
		return fmt.Errorf("vCG1 wal block %s is read-only", b.meta.BlockID)
	}
	tr, err := b.decoder.PrepareForRead(buff)
	if err != nil {
		return fmt.Errorf("error preparing trace for read: %w", err)
	}
	return b.AppendTrace(id, tr, start, end, adjustIngestionSlack)
}

func (b *walBlock) AppendTrace(id common.ID, tr *tempopb.Trace, start, end uint32, adjustIngestionSlack bool) error {
	if b.decoder == nil {
		return fmt.Errorf("vCG1 wal block %s is read-only", b.meta.BlockID)
	}
	idCopy := append([]byte(nil), id...)
	row, connected := b.conv.Convert(idCopy, tr, nil)
	if !connected {
		dataquality.WarnDisconnectedTrace(b.meta.TenantID, dataquality.PhaseTraceFlushedToWal)
	}
	if row != nil && row.RootSpanName == "" {
		dataquality.WarnRootlessTrace(b.meta.TenantID, dataquality.PhaseTraceFlushedToWal)
	}
	if adjustIngestionSlack {
		start, end = common.AdjustTimeRangeForSlack(b.meta.TenantID, b.ingestionSlack, start, end)
	}

	b.mtx.Lock()
	defer b.mtx.Unlock()
	b.pending = append(b.pending, row)
	b.meta.ObjectAdded(start, end)
	b.unflushedSize += int64(estimateProtoSize(row))
	return nil
}

func (b *walBlock) Flush() error {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	if len(b.pending) == 0 {
		return nil
	}

	rows := b.pending

	// Sort by trace ID and combine duplicates within this flush batch so the segment is valid CG.
	sort.SliceStable(rows, func(i, j int) bool {
		return bytes.Compare(rows[i].TraceID, rows[j].TraceID) < 0
	})

	nextSeg := b.nextSeg + 1
	segPath := b.segmentPath(nextSeg)
	tmpPath := segPath + ".tmp"

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("error creating vCG1 wal segment %s: %w", tmpPath, err)
	}

	w, err := cgtrace.NewWriter(f, cgtrace.Options{})
	if err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("error initializing vCG1 wal writer: %w", err)
	}

	var written uint32
	for i := 0; i < len(rows); {
		j := i + 1
		for j < len(rows) && bytes.Equal(rows[j].TraceID, rows[i].TraceID) {
			j++
		}
		var out *vparquet5.Trace
		if j-i == 1 {
			out = rows[i]
		} else {
			cmb := vparquet5.NewCombiner()
			for k := i; k < j; k++ {
				cmb.ConsumeWithFinal(rows[k], k == j-1)
			}
			out, _, _ = cmb.Result()
		}
		if err := w.Add(out); err != nil {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			return fmt.Errorf("error writing trace to vCG1 wal segment: %w", err)
		}
		written++
		i = j
	}

	res, err := w.Close()
	if err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("error closing vCG1 wal writer: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("error closing vCG1 wal segment file: %w", err)
	}
	if err := os.Rename(tmpPath, segPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("error renaming vCG1 wal segment: %w", err)
	}

	b.pending = nil
	b.unflushedSize = 0
	b.nextSeg = nextSeg

	segMeta := *b.meta
	segMeta.Version = VersionString
	segMeta.Size_ = res.Size
	segMeta.FooterSize = res.FooterLen
	segMeta.TotalObjects = int64(written)
	segMeta.TotalRecords = 1

	b.addSegment(&walSegment{
		path:  segPath,
		block: &backendBlock{meta: &segMeta, reader: &walFileReader{path: segPath}},
	})
	b.flushedSize += int64(res.Size)
	return nil
}

func (b *walBlock) DataLength() uint64 {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	return uint64(b.flushedSize + b.unflushedSize)
}

func (b *walBlock) Clear() error {
	return os.RemoveAll(b.walPath())
}

// Tombstone renames meta.json to meta.deleted.json (idempotent if already tombstoned).
func (b *walBlock) Tombstone() error {
	from := filepath.Join(b.walPath(), backend.MetaName)
	to := filepath.Join(b.walPath(), backend.DeletedMetaName)
	if err := os.Rename(from, to); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to tombstone wal block %s: %w", b.meta.BlockID, err)
	}
	return nil
}

// walIterator merges all flushed segments in ascending trace-ID order.
// It implements both common.Iterator and RowIterator.
type walIterator struct {
	meta  *backend.BlockMeta
	iters []*cgtrace.TraceIterator
	mg    *merger
}

var (
	_ common.Iterator = (*walIterator)(nil)
	_ RowIterator     = (*walIterator)(nil)
)

func (b *walBlock) Iterator(ctx context.Context) (common.Iterator, error) {
	segs := b.readSegments()
	iters := make([]*cgtrace.TraceIterator, 0, len(segs))
	for _, seg := range segs {
		rd, err := seg.block.openReader(0)
		if err != nil {
			for _, it := range iters {
				it.Close()
			}
			return nil, fmt.Errorf("error opening vCG1 wal segment %s: %w", seg.path, err)
		}
		q, err := rd.NewRequest(ctx)
		if err != nil {
			for _, it := range iters {
				it.Close()
			}
			return nil, fmt.Errorf("error reading footer of vCG1 wal segment %s: %w", seg.path, err)
		}
		iters = append(iters, cgtrace.NewTraceIterator(rd, q.F))
	}

	mg := &merger{
		c:     NewCompactor(common.CompactionOptions{}),
		iters: iters,
	}
	return &walIterator{meta: b.meta, iters: iters, mg: mg}, nil
}

func (it *walIterator) NextRow(ctx context.Context) (*vparquet5.Trace, error) {
	_, row, err := it.mg.next(ctx)
	return row, err
}

func (it *walIterator) Next(ctx context.Context) (common.ID, *tempopb.Trace, error) {
	id, row, err := it.mg.next(ctx)
	if err != nil || row == nil {
		return nil, nil, err
	}
	return id, vparquet5.ParquetTraceToTempopbTrace(it.meta, row), nil
}

func (it *walIterator) Close() {
	for _, s := range it.iters {
		s.Close()
	}
}

func (b *walBlock) FindTraceByID(ctx context.Context, id common.ID, opts common.SearchOptions) (*tempopb.TraceByIDResponse, error) {
	ctx, span := tracer.Start(ctx, "vcg1.walBlock.FindTraceByID")
	defer span.End()

	metrics := &tempopb.TraceByIDMetrics{}
	var traces []*tempopb.Trace

	for _, seg := range b.readSegments() {
		resp, err := seg.block.findTraceByIDNoBloom(ctx, id, opts)
		if err != nil {
			return nil, err
		}
		if resp == nil {
			continue
		}
		metrics.InspectedBytes += resp.Metrics.GetInspectedBytes()
		if resp.Trace != nil {
			traces = append(traces, resp.Trace)
		}
	}

	if len(traces) == 0 {
		return &tempopb.TraceByIDResponse{Metrics: metrics}, nil
	}

	combiner := trace.NewCombiner(opts.MaxBytes, false)
	for i, tr := range traces {
		if _, err := combiner.ConsumeWithFinal(tr, i == len(traces)-1); err != nil {
			return nil, err
		}
	}
	tr, _ := combiner.Result()
	return &tempopb.TraceByIDResponse{Trace: tr, Metrics: metrics}, nil
}

func (b *walBlock) Search(ctx context.Context, req *tempopb.SearchRequest, opts common.SearchOptions) (*tempopb.SearchResponse, error) {
	ctx, span := tracer.Start(ctx, "vcg1.walBlock.Search")
	defer span.End()

	var combined *tempopb.SearchResponse
	seen := make(map[string]struct{})
	for _, seg := range b.readSegments() {
		resp, err := seg.block.Search(ctx, req, opts)
		if err != nil {
			return nil, err
		}
		if combined == nil {
			combined = &tempopb.SearchResponse{Metrics: resp.Metrics}
		} else {
			combined.Metrics.InspectedTraces += resp.Metrics.InspectedTraces
			combined.Metrics.InspectedBytes += resp.Metrics.InspectedBytes
			combined.Metrics.InspectedSpans += resp.Metrics.InspectedSpans
		}
		for _, tr := range resp.Traces {
			if _, dup := seen[tr.TraceID]; dup {
				continue
			}
			seen[tr.TraceID] = struct{}{}
			combined.Traces = append(combined.Traces, tr)
			if req.Limit > 0 && len(combined.Traces) >= int(req.Limit) {
				return combined, nil
			}
		}
	}
	if combined == nil {
		return &tempopb.SearchResponse{}, nil
	}
	return combined, nil
}

func (b *walBlock) SearchTags(ctx context.Context, scope traceql.AttributeScope, cb common.TagsCallback, mcb common.MetricsCallback, opts common.SearchOptions) error {
	for _, seg := range b.readSegments() {
		if err := seg.block.SearchTags(ctx, scope, cb, mcb, opts); err != nil {
			return err
		}
	}
	return nil
}

func (b *walBlock) SearchTagValues(ctx context.Context, tag string, cb common.TagValuesCallback, mcb common.MetricsCallback, opts common.SearchOptions) error {
	for _, seg := range b.readSegments() {
		if err := seg.block.SearchTagValues(ctx, tag, cb, mcb, opts); err != nil {
			return err
		}
	}
	return nil
}

func (b *walBlock) SearchTagValuesV2(ctx context.Context, tag traceql.Attribute, cb common.TagValuesCallbackV2, mcb common.MetricsCallback, opts common.SearchOptions) error {
	for _, seg := range b.readSegments() {
		if err := seg.block.SearchTagValuesV2(ctx, tag, cb, mcb, opts); err != nil {
			return err
		}
	}
	return nil
}

func (b *walBlock) FetchTagValues(ctx context.Context, req traceql.FetchTagValuesRequest, cb traceql.FetchTagValuesCallback, mcb common.MetricsCallback, opts common.SearchOptions) error {
	for _, seg := range b.readSegments() {
		if err := seg.block.FetchTagValues(ctx, req, cb, mcb, opts); err != nil {
			return err
		}
	}
	return nil
}

func (b *walBlock) FetchTagNames(ctx context.Context, req traceql.FetchTagsRequest, cb traceql.FetchTagsCallback, mcb common.MetricsCallback, opts common.SearchOptions) error {
	for _, seg := range b.readSegments() {
		if err := seg.block.FetchTagNames(ctx, req, cb, mcb, opts); err != nil {
			return err
		}
	}
	return nil
}

func (b *walBlock) Fetch(ctx context.Context, req traceql.FetchSpansRequest, opts common.SearchOptions) (traceql.FetchSpansResponse, error) {
	ctx, span := tracer.Start(ctx, "vcg1.walBlock.Fetch", oteltrace.WithAttributes(
		attribute.String("blockID", b.meta.BlockID.String()),
		attribute.String("tenantID", b.meta.TenantID),
	))
	defer span.End()

	segs := b.readSegments()
	iters := make([]traceql.CommonIterator[*traceql.Spanset], 0, len(segs))
	statFns := make([]func() traceql.FetchSpansStats, 0, len(segs))
	for _, seg := range segs {
		resp, err := seg.block.Fetch(ctx, req, opts)
		if err != nil {
			for _, it := range iters {
				it.Close()
			}
			return traceql.FetchSpansResponse{}, err
		}
		iters = append(iters, resp.Results)
		if resp.Stats != nil {
			statFns = append(statFns, resp.Stats)
		}
	}

	return traceql.FetchSpansResponse{
		Results: &walMergeIterator[*traceql.Spanset]{iters: iters},
		Stats: func() traceql.FetchSpansStats {
			var total traceql.FetchSpansStats
			for _, fn := range statFns {
				total.Bytes += fn().Bytes
			}
			return total
		},
	}, nil
}

func (b *walBlock) FetchSpans(ctx context.Context, req traceql.FetchSpansRequest, opts common.SearchOptions) (traceql.FetchSpansOnlyResponse, error) {
	ctx, span := tracer.Start(ctx, "vcg1.walBlock.FetchSpans", oteltrace.WithAttributes(
		attribute.String("blockID", b.meta.BlockID.String()),
		attribute.String("tenantID", b.meta.TenantID),
	))
	defer span.End()

	segs := b.readSegments()
	iters := make([]traceql.CommonIterator[traceql.Span], 0, len(segs))
	statFns := make([]func() traceql.FetchSpansStats, 0, len(segs))
	for _, seg := range segs {
		resp, err := seg.block.FetchSpans(ctx, req, opts)
		if err != nil {
			for _, it := range iters {
				it.Close()
			}
			return traceql.FetchSpansOnlyResponse{}, err
		}
		iters = append(iters, resp.Results)
		if resp.Stats != nil {
			statFns = append(statFns, resp.Stats)
		}
	}

	return traceql.FetchSpansOnlyResponse{
		Results: &walMergeIterator[traceql.Span]{iters: iters},
		Stats: func() traceql.FetchSpansStats {
			var total traceql.FetchSpansStats
			for _, fn := range statFns {
				total.Bytes += fn().Bytes
			}
			return total
		},
	}, nil
}

type walMergeIterator[T comparable] struct {
	iters []traceql.CommonIterator[T]
	idx   int
}

func (m *walMergeIterator[T]) Next(ctx context.Context) (T, error) {
	var zero T
	for m.idx < len(m.iters) {
		v, err := m.iters[m.idx].Next(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				m.iters[m.idx].Close()
				m.idx++
				continue
			}
			return zero, err
		}
		if v == zero {
			m.iters[m.idx].Close()
			m.idx++
			continue
		}
		return v, nil
	}
	return zero, nil
}

func (m *walMergeIterator[T]) Close() {
	for i := m.idx; i < len(m.iters); i++ {
		m.iters[i].Close()
	}
	m.idx = len(m.iters)
}

// walFileReader is a minimal backend.Reader that serves ReadRange from a single local .cg file.
type walFileReader struct {
	backend.Reader
	path string
}

func (r *walFileReader) Read(_ context.Context, _ string, _ uuid.UUID, _ string, _ *backend.CacheInfo) ([]byte, error) {
	return os.ReadFile(r.path)
}

func (r *walFileReader) ReadRange(_ context.Context, _ string, _ uuid.UUID, _ string, offset uint64, buffer []byte, _ *backend.CacheInfo) error {
	f, err := os.Open(r.path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.ReadAt(buffer, int64(offset))
	return err
}
