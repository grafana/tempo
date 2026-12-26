package vcg1

import (
	"bytes"
	"context"
	"fmt"
	"sync"

	"github.com/bits-and-blooms/bloom/v3"
	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"

	"github.com/grafana/tempo/v3/pkg/cache"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
)

type backendBlock struct {
	meta   *backend.BlockMeta
	reader backend.Reader
}

var _ common.BackendBlock = (*backendBlock)(nil)

var (
	zstdOnce sync.Once
	zstdDec  *zstd.Decoder
	zstdErr  error
)

func decoder() (*zstd.Decoder, error) {
	zstdOnce.Do(func() {
		zstdDec, zstdErr = zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(0),
			zstd.WithDecoderMaxMemory(cgfile.DefaultMaxDecodedBytes),
		)
	})
	return zstdDec, zstdErr
}

// openReader opens block.cg (no I/O: the block meta carries the object and footer sizes).
// Data reads go through the page cache role: windows are aligned to chunk starts, so their
// keys repeat across queries.
func (block *backendBlock) openReader(readWindow int) (*cgfile.Reader, error) {
	if block.meta.Size_ == 0 || block.meta.FooterSize == 0 {
		return nil, fmt.Errorf("vCG1 block %s: meta has no size/footerSize", block.meta.BlockID)
	}
	dec, err := decoder()
	if err != nil {
		return nil, err
	}
	rangeReader := cgtrace.BackendRangeReader{
		R:         block.reader,
		Name:      cgtrace.ObjectName,
		BlockID:   uuid.UUID(block.meta.BlockID),
		TenantID:  block.meta.TenantID,
		CacheInfo: &backend.CacheInfo{Meta: block.meta, Role: cache.RoleParquetPage},
	}
	opts := []cgfile.Option{cgfile.WithDecoder(dec)}
	if readWindow > 0 {
		opts = append(opts, cgfile.WithWindow(int64(readWindow)))
	}
	return cgfile.OpenKnown(rangeReader, int64(block.meta.Size_), block.meta.FooterSize, opts...)
}

// request starts a request on the block: one read of the footer and trailer through the footer
// cache role, using opts.ReadBufferSize as the read window.
func (block *backendBlock) request(ctx context.Context, opts common.SearchOptions) (*cgfile.Request, error) {
	cgReader, err := block.openReader(opts.ReadBufferSize)
	if err != nil {
		return nil, err
	}
	footerLen := int(block.meta.FooterSize)
	if uint64(footerLen)+cgfile.TrailerLen > block.meta.Size_ || uint64(footerLen) > cgfile.DefaultMaxDecodedBytes {
		return nil, fmt.Errorf("vCG1 block %s: invalid footer size %d (block size %d)", block.meta.BlockID, block.meta.FooterSize, block.meta.Size_)
	}
	buf := make([]byte, footerLen+cgfile.TrailerLen)
	cacheInfo := &backend.CacheInfo{Meta: block.meta, Role: cache.RoleParquetFooter}
	if err := block.reader.ReadRange(ctx, cgtrace.ObjectName, uuid.UUID(block.meta.BlockID), block.meta.TenantID, block.meta.Size_-uint64(len(buf)), buf, cacheInfo); err != nil {
		return nil, fmt.Errorf("vCG1 block %s: reading footer: %w", block.meta.BlockID, err)
	}
	trailer, err := cgfile.ParseTrailer(buf[footerLen:])
	if err != nil {
		return nil, err
	}
	if trailer.FooterLen != block.meta.FooterSize {
		return nil, fmt.Errorf("vCG1 block %s: footer is %d bytes, meta says %d", block.meta.BlockID, trailer.FooterLen, block.meta.FooterSize)
	}
	dec, err := decoder()
	if err != nil {
		return nil, err
	}
	footer, err := cgfile.DecodeFooter(dec, buf[:footerLen])
	if err != nil {
		return nil, err
	}
	request := cgReader.NewRequestWithFooter(footer)
	request.CountRead(len(buf))
	return request, nil
}

func (block *backendBlock) BlockMeta() *backend.BlockMeta { return block.meta }

func (block *backendBlock) Validate(ctx context.Context) error {
	return validate(ctx, block.meta, block.reader)
}

// checkBloom reports whether the block's bloom filter may hold id.
func (block *backendBlock) checkBloom(ctx context.Context, id common.ID) (bool, error) {
	name := common.BloomName(common.ShardKeyForTraceID(id, int(block.meta.BloomShardCount)))
	raw, err := block.reader.Read(ctx, name, uuid.UUID(block.meta.BlockID), block.meta.TenantID, &backend.CacheInfo{Meta: block.meta, Role: cache.RoleBloom})
	if err != nil {
		return false, fmt.Errorf("error retrieving bloom %s (%s, %s): %w", name, block.meta.TenantID, block.meta.BlockID, err)
	}
	filter := &bloom.BloomFilter{}
	if _, err := filter.ReadFrom(bytes.NewReader(raw)); err != nil {
		return false, fmt.Errorf("error parsing bloom (%s, %s): %w", block.meta.TenantID, block.meta.BlockID, err)
	}
	return filter.Test(id), nil
}

// FindTraceByID checks the bloom filter first, then reads the footer and the trace.
func (block *backendBlock) FindTraceByID(ctx context.Context, id common.ID, opts common.SearchOptions) (*tempopb.TraceByIDResponse, error) {
	found, err := block.checkBloom(ctx, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	return block.findTraceByIDNoBloom(ctx, id, opts)
}

func (block *backendBlock) findTraceByIDNoBloom(ctx context.Context, id common.ID, opts common.SearchOptions) (*tempopb.TraceByIDResponse, error) {
	if opts.TraceByIDReadBufferSize > 0 {
		opts.ReadBufferSize = opts.TraceByIDReadBufferSize
	}
	request, err := block.request(ctx, opts)
	if err != nil {
		return nil, err
	}
	trace, err := cgtrace.FindTraceByIDWithRequest(ctx, request, util.PadTraceIDTo16Bytes(id))
	if err != nil {
		return nil, err
	}
	return &tempopb.TraceByIDResponse{Trace: trace, Metrics: &tempopb.TraceByIDMetrics{InspectedBytes: uint64(request.Stats().Bytes)}}, nil
}
