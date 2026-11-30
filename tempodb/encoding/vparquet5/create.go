package vparquet5

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/go-kit/log/level"
	"github.com/google/uuid"
	"github.com/grafana/tempo/v3/pkg/dataquality"
	tempo_io "github.com/grafana/tempo/v3/pkg/io"
	util_log "github.com/grafana/tempo/v3/pkg/util/log"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/parquet-go/parquet-go"
)

// AWS S3 requires every multipart upload part except the last to be at least 5 MiB.
const minAttributeIndexBackendFlushBytes = 5 * 1024 * 1024

type backendWriter struct {
	ctx      context.Context
	w        backend.Writer
	name     string
	blockID  uuid.UUID
	tenantID string
	tracker  backend.AppendTracker
}

var _ io.WriteCloser = (*backendWriter)(nil)

func (b *backendWriter) Write(p []byte) (n int, err error) {
	b.tracker, err = b.w.Append(b.ctx, b.name, b.blockID, b.tenantID, b.tracker, p)
	return len(p), err
}

func (b *backendWriter) Close() error {
	return b.w.CloseAppend(b.ctx, b.tracker)
}

// maxRowGroupSizeBytes forces a row group to be cut regardless of the size
// estimate. It keeps every column dictionary below parquet-go's 1GiB byte array
// dictionary limit, past which the column falls back to PLAIN encoding.
var maxRowGroupSizeBytes int64 = 800 * 1024 * 1024

func CreateBlock(ctx context.Context, cfg *common.BlockConfig, meta *backend.BlockMeta, i common.Iterator, r backend.Reader, to backend.Writer) (*backend.BlockMeta, error) {
	s, newMeta := newStreamingBlock(ctx, cfg, meta, r, to, tempo_io.NewBufferedWriter)

	var next func(context.Context) error

	if ii, ok := i.(*commonIterator); ok {
		next = func(ctx context.Context) error {
			// Use interal iterator and avoid translation to/from proto
			id, row, err := ii.NextRow(ctx)
			if err != nil {
				return err
			}
			if row == nil {
				return io.EOF
			}
			err = s.AddRaw(id, row, 0, 0) // start and end time of the wal meta are used.
			if err != nil {
				return err
			}

			completeBlockRowPool.Put(row)
			return nil
		}
	} else {
		// Need to convert from proto->parquet obj
		var (
			buffer       = &Trace{}
			connected    bool
			resMapping   = dedicatedColumnsToColumnMapping(newMeta.DedicatedColumns, backend.DedicatedColumnScopeResource)
			spanMapping  = dedicatedColumnsToColumnMapping(newMeta.DedicatedColumns, backend.DedicatedColumnScopeSpan)
			eventMapping = dedicatedColumnsToColumnMapping(newMeta.DedicatedColumns, backend.DedicatedColumnScopeEvent)
		)
		next = func(context.Context) error {
			id, tr, err := i.Next(ctx)
			if err != nil {
				return err
			}
			if tr == nil {
				return io.EOF
			}

			// Copy ID to allow it to escape the iterator.
			id = append([]byte(nil), id...)

			buffer, connected = traceToParquetWithMapping(id, tr, buffer, resMapping, spanMapping, eventMapping)
			if !connected {
				dataquality.WarnDisconnectedTrace(meta.TenantID, dataquality.PhaseTraceWalToComplete)
			}
			if buffer.RootSpanName == "" {
				dataquality.WarnRootlessTrace(meta.TenantID, dataquality.PhaseTraceWalToComplete)
			}

			err = s.Add(buffer, 0, 0) // start and end time are set outside
			if err != nil {
				return err
			}

			return nil
		}
	}

	for {
		err := next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}

		if s.EstimatedBufferedBytes() > cfg.RowGroupSizeBytes || s.RowGroupFull() {
			_, err = s.Flush()
			if err != nil {
				return nil, err
			}

		}
	}

	_, err := s.Complete()
	if err != nil {
		return nil, err
	}

	return newMeta, nil
}

type streamingBlock struct {
	ctx   context.Context
	bloom *common.ShardedBloomFilter
	meta  *backend.BlockMeta
	bw    tempo_io.BufferedWriteFlusher
	pw    *parquet.GenericWriter[*Trace]
	w     *backendWriter
	r     backend.Reader
	to    backend.Writer
	index *index

	// Optional inline streaming attribute.index writer (fail-open).
	attrIndex             *attributeIndexWriter
	attrIndexBW           tempo_io.BufferedWriteFlusher
	attrIndexW            *backendWriter
	attrIndexSize         uint64
	attrIndexPeakBufBytes int
	attrIndexMidRGFlushes int
	attrIndexErr          error

	withNoCompactFlag bool

	currentBufferedTraces int
	currentBufferedBytes  int

	// pw.Size() when the current row group was started.
	rowGroupStartSize int64
}

func newStreamingBlock(ctx context.Context, cfg *common.BlockConfig, meta *backend.BlockMeta, r backend.Reader, to backend.Writer, createBufferedWriter func(w io.Writer) tempo_io.BufferedWriteFlusher) (*streamingBlock, *backend.BlockMeta) {
	newMeta := backend.NewBlockMeta(meta.TenantID, uuid.UUID(meta.BlockID), VersionString)
	newMeta.StartTime = meta.StartTime
	newMeta.EndTime = meta.EndTime
	newMeta.ReplicationFactor = meta.ReplicationFactor
	newMeta.DedicatedColumns = filterDedicatedColumns(meta.DedicatedColumns)
	newMeta.Options = meta.Options

	// TotalObjects is used here an an estimated count for the bloom filter.
	// The real number of objects is tracked below.
	bloom := common.NewBloom(cfg.BloomFP, uint(cfg.BloomShardSizeBytes), uint(meta.TotalObjects))

	var (
		w                        = &backendWriter{ctx, to, DataFileName, uuid.UUID(meta.BlockID), meta.TenantID, nil}
		bw                       = createBufferedWriter(w)
		schema, writerOptions, _ = SchemaWithDynamicChanges(TraceSchemaConfig{
			DedicatedColumns: meta.DedicatedColumns,
			Options:          meta.Options,
		})
		pw = parquet.NewGenericWriter[*Trace](bw, writerOptions...)
	)

	sb := &streamingBlock{
		ctx:               ctx,
		meta:              newMeta,
		bloom:             bloom,
		bw:                bw,
		pw:                pw,
		w:                 w,
		r:                 r,
		to:                to,
		index:             &index{},
		withNoCompactFlag: cfg.CreateWithNoCompactFlag,
	}

	if cfg.AttributeIndexEnabled {
		maxBuffered := cfg.AttributeIndexMaxBufferedBytes
		if maxBuffered == 0 {
			maxBuffered = defaultAttributeIndexMaxBuffered
		}
		maxKeys := cfg.AttributeIndexMaxUniqueKeys
		if maxKeys == 0 {
			maxKeys = defaultAttributeIndexMaxKeys
		}
		aiW := &backendWriter{ctx, to, AttributeIndexFileName, uuid.UUID(meta.BlockID), meta.TenantID, nil}
		aiBW := createBufferedWriter(aiW)
		aiWriter, err := newAttributeIndexWriter(newMeta, schema, aiBW, attributeIndexWriterOptions{
			FlushBudgetBytes:        0, // RG-aligned flushes with mid-RG safety cap
			MaxBufferedBytes:        maxBuffered,
			MaxUniqueKeys:           maxKeys,
			MaxIndexBytes:           cfg.AttributeIndexMaxBytes,
			SkipHighCardinalityRuns: true,
			IncludeIterators:        true,
		})
		if err != nil {
			sb.attrIndexErr = err
			level.Warn(util_log.Logger).Log("msg", "failed to initialize inline attribute.index writer (failing open)", "blockID", uuid.UUID(newMeta.BlockID).String(), "tenantID", newMeta.TenantID, "err", err)
			_ = aiBW.Close()
			_ = aiW.Close()
		} else {
			sb.attrIndex = aiWriter
			sb.attrIndexBW = aiBW
			sb.attrIndexW = aiW
		}
	}

	return sb, newMeta
}

func (b *streamingBlock) abortAttributeIndex(err error) {
	if b.attrIndex == nil {
		return
	}
	b.attrIndexErr = err
	level.Warn(util_log.Logger).Log("msg", "aborting inline attribute.index write (failing open)", "blockID", uuid.UUID(b.meta.BlockID).String(), "tenantID", b.meta.TenantID, "err", err)
	b.attrIndex = nil
	// Drop BufferedWriter without flushing buffered data to backend storage.
	b.attrIndexBW = nil
	if b.attrIndexW != nil {
		hadAppend := b.attrIndexW.tracker != nil
		_ = b.attrIndexW.Close()
		b.attrIndexW = nil
		if hadAppend {
			// Best-effort cleanup of any partial attribute.index object so blocks fail open cleanly.
			_ = b.to.Delete(b.ctx, AttributeIndexFileName, backend.KeyPathForBlock(uuid.UUID(b.meta.BlockID), b.meta.TenantID))
		}
	}
}

func (b *streamingBlock) flushAttrIndexBufferIfLarge() {
	if b.attrIndex == nil || b.attrIndexBW == nil {
		return
	}
	limit := max(minAttributeIndexBackendFlushBytes, b.attrIndex.options.MaxBufferedBytes)
	if b.attrIndexBW.Len() >= limit {
		if err := b.attrIndexBW.Flush(); err != nil {
			b.abortAttributeIndex(err)
		}
	}
}

func (b *streamingBlock) Add(tr *Trace, start, end uint32) error {
	_, err := b.pw.Write([]*Trace{tr})
	if err != nil {
		return err
	}
	if b.attrIndex != nil {
		if err := b.attrIndex.AddTrace(tr); err != nil {
			b.abortAttributeIndex(err)
		} else {
			b.flushAttrIndexBufferIfLarge()
		}
	}
	id := tr.TraceID

	b.index.Add(id)
	b.bloom.Add(id)
	b.meta.ObjectAdded(start, end)
	b.currentBufferedTraces++
	b.currentBufferedBytes += estimateMarshalledSizeFromTrace(tr)

	return nil
}

func (b *streamingBlock) AddRaw(id []byte, row parquet.Row, start, end uint32) error {
	_, err := b.pw.WriteRows([]parquet.Row{row})
	if err != nil {
		return err
	}
	if b.attrIndex != nil {
		if err := b.attrIndex.AddRaw(row); err != nil {
			b.abortAttributeIndex(err)
		} else {
			b.flushAttrIndexBufferIfLarge()
		}
	}

	b.index.Add(id)
	b.bloom.Add(id)
	b.meta.ObjectAdded(start, end)
	b.currentBufferedTraces++
	b.currentBufferedBytes += estimateMarshalledSizeFromParquetRow(row)

	return nil
}

func (b *streamingBlock) EstimatedBufferedBytes() int {
	return b.currentBufferedBytes
}

// RowGroupFull reports whether the row group being written has reached
// maxRowGroupSizeBytes, as measured by the parquet writer. Unlike the estimate,
// this includes column dictionaries.
func (b *streamingBlock) RowGroupFull() bool {
	return b.pw.Size()-b.rowGroupStartSize >= maxRowGroupSizeBytes
}

func (b *streamingBlock) CurrentBufferedObjects() int {
	return b.currentBufferedTraces
}

func (b *streamingBlock) Flush() (int, error) {
	// Flush row group
	b.index.Flush()
	err := b.pw.Flush()
	if err != nil {
		return 0, err
	}
	if b.attrIndex != nil {
		if err := b.attrIndex.EndRowGroup(); err != nil {
			b.abortAttributeIndex(err)
		} else {
			b.flushAttrIndexBufferIfLarge()
		}
	}

	n := b.bw.Len()
	b.meta.Size_ += uint64(n)
	b.meta.TotalRecords++
	b.currentBufferedTraces = 0
	b.currentBufferedBytes = 0
	b.rowGroupStartSize = b.pw.Size()

	// Flush to underlying writer
	return n, b.bw.Flush()
}

func (b *streamingBlock) Complete() (int, error) {
	// Flush final row group
	b.index.Flush()
	b.meta.TotalRecords++
	err := b.pw.Flush()
	if err != nil {
		return 0, err
	}

	// Close parquet file. This writes the footer and metadata.
	err = b.pw.Close()
	if err != nil {
		return 0, err
	}

	// Now Flush and close out in-memory buffer
	n := b.bw.Len()
	b.meta.Size_ += uint64(n)
	err = b.bw.Flush()
	if err != nil {
		return 0, err
	}

	err = b.bw.Close()
	if err != nil {
		return 0, err
	}

	err = b.w.Close()
	if err != nil {
		return 0, err
	}

	// Read the footer size out of the parquet footer
	buf := make([]byte, 8)
	err = b.r.ReadRange(b.ctx, DataFileName, uuid.UUID(b.meta.BlockID), b.meta.TenantID, b.meta.Size_-8, buf, nil)
	if err != nil {
		return 0, fmt.Errorf("error reading parquet file footer: %w", err)
	}
	if string(buf[4:8]) != "PAR1" {
		return 0, errors.New("failed to confirm magic footer while writing a new parquet block")
	}
	b.meta.FooterSize = binary.LittleEndian.Uint32(buf[0:4])

	if b.attrIndex != nil {
		stats, aiErr := b.attrIndex.Complete(b.meta.Size_, b.meta.FooterSize, [32]byte{})
		if aiErr != nil {
			b.abortAttributeIndex(aiErr)
		} else if flushErr := b.attrIndexBW.Flush(); flushErr != nil {
			b.abortAttributeIndex(flushErr)
		} else if closeBWErr := b.attrIndexBW.Close(); closeBWErr != nil {
			b.abortAttributeIndex(closeBWErr)
		} else if closeWErr := b.attrIndexW.Close(); closeWErr != nil {
			b.abortAttributeIndex(closeWErr)
		} else {
			b.attrIndexSize = stats.SizeBytes
			b.attrIndexPeakBufBytes = b.attrIndex.peakBufferedBytes
			b.attrIndexMidRGFlushes = b.attrIndex.midRGFlushes
			b.attrIndex = nil
			b.attrIndexBW = nil
			b.attrIndexW = nil
		}
	}

	b.meta.BloomShardCount = uint32(b.bloom.GetShardCount())

	if b.withNoCompactFlag {
		// write nocompact flag first to prevent compaction before completion
		err := b.to.WriteNoCompactFlag(b.ctx, uuid.UUID(b.meta.BlockID), b.meta.TenantID)
		if err != nil {
			return 0, fmt.Errorf("unexpected error writing nocompact flag: %w", err)
		}
	}

	return n, writeBlockMeta(b.ctx, b.to, b.meta, b.bloom, b.index)
}

// estimateMarshalledSizeFromTrace estimates the size of this trace when written to parquet. This is used to
// determine when to cut a row group during block creation.   This function is about 85% accurate.
func estimateMarshalledSizeFromTrace(tr *Trace) (size int) {
	size += 7 // 7 trace lvl fields
	size += len(tr.TraceID)

	for _, rs := range tr.ResourceSpans {
		size += estimateAttrSize(rs.Resource.Attrs)
		size += 21 // 21 resource lvl fields including dedicated attributes
		size += 10 // 10 dedicated columns

		for _, ils := range rs.ScopeSpans {
			size += 2 // 2 scope span lvl fields
			size += 4 // 4 scope fields
			size += estimateAttrSize(ils.Scope.Attrs)

			for _, s := range ils.Spans {
				size += 35 // 35 span lvl fields including dedicated attributes
				size += 10 // 10 dedicated columns
				size += len(s.SpanID) + len(s.ParentSpanID)
				size += estimateAttrSize(s.Attrs)
				size += estimateEventsSize(s.Events)
				size += estimateLinksSize(s.Links)
			}
		}
	}
	return
}

func estimateAttrSize(attrs []Attribute) (size int) {
	size += len(attrs) * 7 // 7 attribute lvl fields

	for _, a := range attrs {
		// String values are unbounded. Count ~1 byte per 20 to account for
		// encoding and compression, like estimateMarshalledSizeFromParquetRow.
		for _, v := range a.Value {
			size += max(len(v)/20, 1)
		}
		if a.ValueUnsupported != nil {
			size += max(len(*a.ValueUnsupported)/20, 1)
		}

		// 1 byte for every entry in arrays after the first one.
		size += max(0, len(a.ValueInt)-1)
		size += max(0, len(a.ValueDouble)-1)
		size += max(0, len(a.ValueBool)-1)
	}

	return
}

func estimateEventsSize(events []Event) (size int) {
	for _, e := range events {
		size += 4  // 4 event lvl fields
		size += 10 // 10 dedicated columns
		size += estimateAttrSize(e.Attrs)
	}
	return
}

func estimateLinksSize(links []Link) (size int) {
	for _, l := range links {
		size += 5 // 5 link lvl fields
		size += len(l.TraceID) + len(l.SpanID)
		size += estimateAttrSize(l.Attrs)
	}
	return
}
