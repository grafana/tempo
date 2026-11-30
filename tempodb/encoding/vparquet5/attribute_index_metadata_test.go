package vparquet5

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/stretchr/testify/require"
)

type attributeIndexBackendReader struct {
	backend.Reader
	object []byte
}

func (r *attributeIndexBackendReader) ReadRange(ctx context.Context, name string, blockID uuid.UUID, tenantID string, offset uint64, buffer []byte, cacheInfo *backend.CacheInfo) error {
	if name != AttributeIndexFileName {
		return r.Reader.ReadRange(ctx, name, blockID, tenantID, offset, buffer, cacheInfo)
	}
	if offset > uint64(len(r.object)) || len(buffer) > len(r.object)-int(offset) {
		return io.ErrUnexpectedEOF
	}
	copy(buffer, r.object[offset:])
	return nil
}

func makeIndexedBackendBlock(t *testing.T, block *backendBlock) (*backendBlock, common.SearchOptions) {
	t.Helper()
	ctx := context.Background()
	pf, _, err := block.openForSearch(ctx, common.DefaultSearchOptions())
	require.NoError(t, err)
	var object bytes.Buffer
	_, err = BuildAttributeIndex(pf, block.meta, &object, AttributeIndexBuildOptions{})
	require.NoError(t, err)

	indexed := newBackendBlock(block.meta, &attributeIndexBackendReader{Reader: block.r, object: object.Bytes()})
	opts := common.DefaultSearchOptions()
	opts.AttributeIndexSize = uint64(object.Len())
	return indexed, opts
}

func TestAttributeIndexSearchTagsMatchesParquet(t *testing.T) {
	block := makeBackendBlockWithTraces(t, []*Trace{fullyPopulatedTestTrace(common.ID{1}), fullyPopulatedTestTrace(common.ID{2})})
	indexed, opts := makeIndexedBackendBlock(t, block)
	ctx := context.Background()

	for _, scope := range []traceql.AttributeScope{
		traceql.AttributeScopeNone,
		traceql.AttributeScopeResource,
		traceql.AttributeScopeInstrumentation,
		traceql.AttributeScopeSpan,
		traceql.AttributeScopeEvent,
		traceql.AttributeScopeLink,
	} {
		t.Run(scope.String(), func(t *testing.T) {
			collect := func(block *backendBlock, opts common.SearchOptions) map[string]struct{} {
				values := make(map[string]struct{})
				var bytesRead uint64
				err := block.SearchTags(ctx, scope, func(name string, scope traceql.AttributeScope) {
					values[scope.String()+"."+name] = struct{}{}
				}, func(bytes uint64) { bytesRead += bytes }, opts)
				require.NoError(t, err)
				if opts.AttributeIndexSize == 0 {
					require.Positive(t, bytesRead)
				}
				return values
			}
			require.Equal(t, collect(block, common.DefaultSearchOptions()), collect(indexed, opts))
		})
	}
}

func TestAttributeIndexSearchTagValuesMatchesParquet(t *testing.T) {
	block := makeBackendBlockWithTraces(t, []*Trace{fullyPopulatedTestTrace(common.ID{1}), fullyPopulatedTestTrace(common.ID{2})})
	indexed, opts := makeIndexedBackendBlock(t, block)
	ctx := context.Background()

	for _, identifier := range []string{
		".foo", ".float", ".str-array", ".int-array", ".double-array", ".bool-array",
		".http.status_code", ".dedicated.resource.3", ".dedicated.span.1",
		"resource.service.name", "span.service.name", "instrumentation.scope-attr-str",
		"event.event-attr-key-1", "link.opentracing.ref_type", ".event-attr-key-1",
		".unsupported-mixed-array", ".absent", "name", "rootServiceName",
	} {
		t.Run(identifier, func(t *testing.T) {
			tag := traceql.MustParseIdentifier(identifier)
			collect := func(block *backendBlock, opts common.SearchOptions) map[string]struct{} {
				values := make(map[string]struct{})
				var bytesRead uint64
				err := block.SearchTagValuesV2(ctx, tag, func(value traceql.Static) bool {
					values[fmt.Sprintf("%d:%s", value.Type, value.EncodeToString(false))] = struct{}{}
					return false
				}, func(bytes uint64) { bytesRead += bytes }, opts)
				require.NoError(t, err)
				if opts.AttributeIndexSize == 0 {
					require.Positive(t, bytesRead)
				}
				return values
			}
			require.Equal(t, collect(block, common.DefaultSearchOptions()), collect(indexed, opts))
		})
	}
}

func TestAttributeIndexMetadataMatchesParquetForJobShard(t *testing.T) {
	block := makeBackendBlockWithTraces(t, []*Trace{fullyPopulatedTestTrace(common.ID{1}), fullyPopulatedTestTrace(common.ID{2})})
	indexed, opts := makeIndexedBackendBlock(t, block)
	ctx := context.Background()

	for _, shard := range []struct{ start, total int }{{0, 1}, {1, 1}} {
		t.Run(fmt.Sprintf("row-group-%d", shard.start), func(t *testing.T) {
			parquetOpts := common.DefaultSearchOptions()
			parquetOpts.StartPage, parquetOpts.TotalPages = shard.start, shard.total
			indexOpts := opts
			indexOpts.StartPage, indexOpts.TotalPages = shard.start, shard.total

			parquetTags := make(map[string]struct{})
			indexTags := make(map[string]struct{})
			require.NoError(t, block.SearchTags(ctx, traceql.AttributeScopeNone, func(name string, scope traceql.AttributeScope) {
				parquetTags[scope.String()+"."+name] = struct{}{}
			}, func(uint64) {}, parquetOpts))
			require.NoError(t, indexed.SearchTags(ctx, traceql.AttributeScopeNone, func(name string, scope traceql.AttributeScope) {
				indexTags[scope.String()+"."+name] = struct{}{}
			}, func(uint64) {}, indexOpts))
			require.Equal(t, parquetTags, indexTags)

			for _, identifier := range []string{".foo", "resource.service.name", ".str-array"} {
				tag := traceql.MustParseIdentifier(identifier)
				collect := func(block *backendBlock, opts common.SearchOptions) map[string]struct{} {
					values := make(map[string]struct{})
					require.NoError(t, block.SearchTagValuesV2(ctx, tag, func(value traceql.Static) bool {
						values[fmt.Sprintf("%d:%s", value.Type, value.EncodeToString(false))] = struct{}{}
						return false
					}, func(uint64) {}, opts))
					return values
				}
				require.Equal(t, collect(block, parquetOpts), collect(indexed, indexOpts), identifier)
			}
		})
	}
}

func TestAttributeIndexTagValuesStopsAtCallback(t *testing.T) {
	block := makeBackendBlockWithTraces(t, []*Trace{fullyPopulatedTestTrace(common.ID{1})})
	indexed, opts := makeIndexedBackendBlock(t, block)
	calls := 0
	require.NoError(t, indexed.SearchTagValuesV2(context.Background(), traceql.MustParseIdentifier(".foo"), func(traceql.Static) bool {
		calls++
		return true
	}, func(uint64) {}, opts))
	require.Equal(t, 1, calls)
}

func TestInspectAttributeIndex(t *testing.T) {
	block := makeBackendBlockWithTraces(t, []*Trace{fullyPopulatedTestTrace(common.ID{1}), fullyPopulatedTestTrace(common.ID{2})})
	indexed, opts := makeIndexedBackendBlock(t, block)
	inspection, err := InspectAttributeIndex(context.Background(), indexed.r, block.meta, opts.AttributeIndexSize)
	require.NoError(t, err)
	require.Equal(t, opts.AttributeIndexSize, inspection.ObjectSizeBytes)
	require.Positive(t, inspection.DirectorySizeBytes)
	require.Positive(t, inspection.Entries)
	require.Positive(t, inspection.Runs)
	require.Equal(t, uint64(2), inspection.RowGroups)
	require.Equal(t, block.meta.TenantID, inspection.TenantID)
	require.Contains(t, inspection.Scopes, "resource")
	require.Contains(t, inspection.Scopes, "span")
}

func TestAttributeIndexRejectsMismatchedBlock(t *testing.T) {
	block := makeBackendBlockWithTraces(t, []*Trace{fullyPopulatedTestTrace(common.ID{1})})
	indexed, opts := makeIndexedBackendBlock(t, block)
	meta := *block.meta
	meta.Size_++
	indexed.meta = &meta
	require.ErrorContains(t, indexed.SearchTags(context.Background(), traceql.AttributeScopeNone, func(string, traceql.AttributeScope) {}, func(uint64) {}, opts), "source does not match")
}

func TestAttributeIndexSkipHighCardinalityRuns(t *testing.T) {
	const numTraces = 600
	traces := make([]*Trace, numTraces)
	for i := range numTraces {
		id := common.ID{byte(i >> 8), byte(i)}
		var seed [8]byte
		binary.LittleEndian.PutUint64(seed[:], uint64(i+1))
		sum := sha256.Sum256(seed[:])
		guid := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
			sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
		traces[i] = &Trace{
			TraceID: id[:],
			ResourceSpans: []ResourceSpans{{
				Resource: Resource{ServiceName: "svc-a"},
				ScopeSpans: []ScopeSpans{{
					Spans: []Span{{
						SpanID: []byte{1, 2, 3, 4, 5, 6, byte(i >> 8), byte(i)},
						Name:   "op",
						Attrs: []Attribute{
							{Key: "env", Value: []string{"prod"}},
							{Key: "request_id", Value: []string{guid}},
							{Key: "span_seq", ValueInt: []int64{int64(binary.LittleEndian.Uint64(sum[16:24]))}},
						},
					}},
				}},
			}},
		}
	}

	block := makeBackendBlockWithTraces(t, traces)
	ctx := context.Background()
	pf, _, err := block.openForSearch(ctx, common.DefaultSearchOptions())
	require.NoError(t, err)

	var fullBuf, skippedBuf bytes.Buffer
	_, err = BuildAttributeIndexWithOptions(pf, block.meta, &fullBuf, [32]byte{}, attributeIndexWriterOptions{
		IncludeIterators: true,
	})
	require.NoError(t, err)
	_, err = BuildAttributeIndexWithOptions(pf, block.meta, &skippedBuf, [32]byte{}, attributeIndexWriterOptions{
		IncludeIterators:        true,
		SkipHighCardinalityRuns: true,
	})
	require.NoError(t, err)

	// Dropping 100%-unique GUID and sequence payloads eliminates the bloat.
	require.Less(t, skippedBuf.Len()*4, fullBuf.Len(), "skipped index=%d full index=%d", skippedBuf.Len(), fullBuf.Len())

	indexed := newBackendBlock(block.meta, &attributeIndexBackendReader{Reader: block.r, object: skippedBuf.Bytes()})
	indexOpts := common.DefaultSearchOptions()
	indexOpts.AttributeIndexSize = uint64(skippedBuf.Len())
	parquetOpts := common.DefaultSearchOptions()

	// Verify directory marks request_id and span_seq runs as skipped while env stays indexed.
	idx, err := openAttributeIndex(ctx, indexed.r, block.meta, indexOpts.AttributeIndexSize)
	require.NoError(t, err)
	skippedKeys := make(map[string]bool)
	for _, run := range idx.directory.Runs {
		if run.Skipped {
			skippedKeys[idx.directory.Keys[run.KeyID].Key] = true
			require.Zero(t, run.Length)
		}
	}
	require.True(t, skippedKeys["request_id"])
	require.True(t, skippedKeys["span_seq"])
	require.False(t, skippedKeys["env"])

	// SearchTags still returns skipped keys accurately from the index directory.
	collectTags := func(b *backendBlock, o common.SearchOptions) map[string]struct{} {
		out := make(map[string]struct{})
		require.NoError(t, b.SearchTags(ctx, traceql.AttributeScopeNone, func(name string, scope traceql.AttributeScope) {
			out[scope.String()+"."+name] = struct{}{}
		}, func(uint64) {}, o))
		return out
	}
	require.Equal(t, collectTags(block, parquetOpts), collectTags(indexed, indexOpts))

	// SearchTagValuesV2 serves env from the index and falls back cleanly to Parquet for skipped keys.
	for _, identifier := range []string{"span.env", "span.request_id", "span.span_seq"} {
		tag := traceql.MustParseIdentifier(identifier)
		collectValues := func(b *backendBlock, o common.SearchOptions) map[string]struct{} {
			out := make(map[string]struct{})
			require.NoError(t, b.SearchTagValuesV2(ctx, tag, func(v traceql.Static) bool {
				out[fmt.Sprintf("%d:%s", v.Type, v.EncodeToString(false))] = struct{}{}
				return false
			}, func(uint64) {}, o))
			return out
		}
		require.Equal(t, collectValues(block, parquetOpts), collectValues(indexed, indexOpts), identifier)
	}
}

func TestAttributeIndexEmptyServiceNameAndOutOfRangeShard(t *testing.T) {
	id := common.ID{9}
	block := makeBackendBlockWithTraces(t, []*Trace{{
		TraceID: id[:],
		ResourceSpans: []ResourceSpans{{
			Resource: Resource{ServiceName: ""},
			ScopeSpans: []ScopeSpans{{
				Spans: []Span{{
					SpanID: []byte{1, 2, 3, 4, 5, 6, 7, 8},
					Name:   "op",
				}},
			}},
		}},
	}})
	indexed, indexOpts := makeIndexedBackendBlock(t, block)
	parquetOpts := common.DefaultSearchOptions()
	ctx := context.Background()

	// Empty service.name must still be emitted in SearchTags and SearchTagValuesV2 to match Parquet.
	collectTags := func(b *backendBlock, o common.SearchOptions) map[string]struct{} {
		out := make(map[string]struct{})
		require.NoError(t, b.SearchTags(ctx, traceql.AttributeScopeResource, func(name string, scope traceql.AttributeScope) {
			out[scope.String()+"."+name] = struct{}{}
		}, func(uint64) {}, o))
		return out
	}
	require.Equal(t, collectTags(block, parquetOpts), collectTags(indexed, indexOpts))
	require.Contains(t, collectTags(indexed, indexOpts), "resource.service.name")

	tag := traceql.MustParseIdentifier("resource.service.name")
	collectVals := func(b *backendBlock, o common.SearchOptions) []string {
		var out []string
		require.NoError(t, b.SearchTagValuesV2(ctx, tag, func(v traceql.Static) bool {
			out = append(out, v.EncodeToString(false))
			return false
		}, func(uint64) {}, o))
		return out
	}
	require.Equal(t, collectVals(block, parquetOpts), collectVals(indexed, indexOpts))

	// Out-of-range shard (StartPage >= RowGroups) must clamp to an empty range without error.
	oobOpts := indexOpts
	oobOpts.StartPage = 10
	oobOpts.TotalPages = 5
	require.Empty(t, collectTags(indexed, oobOpts))
	require.Empty(t, collectVals(indexed, oobOpts))
}
