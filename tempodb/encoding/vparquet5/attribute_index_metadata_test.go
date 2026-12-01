package vparquet5

import (
	"bytes"
	"context"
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

func TestAttributeIndexEmptyServiceNameAndOutOfRangeShard(t *testing.T) {
	trace := &Trace{
		TraceID: []byte{1, 2, 3, 4},
		ResourceSpans: []ResourceSpans{{
			Resource: Resource{ServiceName: ""},
			ScopeSpans: []ScopeSpans{{
				Spans: []Span{{
					SpanID: []byte{1, 2, 3, 4, 5, 6, 7, 8},
					Name:   "op",
				}},
			}},
		}},
	}
	block := makeBackendBlockWithTraces(t, []*Trace{trace})
	indexed, opts := makeIndexedBackendBlock(t, block)
	ctx := context.Background()

	collectTags := func(b *backendBlock, o common.SearchOptions) map[string]struct{} {
		tags := make(map[string]struct{})
		require.NoError(t, b.SearchTags(ctx, traceql.AttributeScopeResource, func(name string, scope traceql.AttributeScope) {
			tags[scope.String()+"."+name] = struct{}{}
		}, func(uint64) {}, o))
		return tags
	}
	require.Equal(t, collectTags(block, common.DefaultSearchOptions()), collectTags(indexed, opts))
	require.Contains(t, collectTags(indexed, opts), "resource.service.name")

	collectValues := func(b *backendBlock, o common.SearchOptions) map[string]struct{} {
		values := make(map[string]struct{})
		require.NoError(t, b.SearchTagValuesV2(ctx, traceql.MustParseIdentifier("resource.service.name"), func(v traceql.Static) bool {
			values[fmt.Sprintf("%d:%s", v.Type, v.EncodeToString(false))] = struct{}{}
			return false
		}, func(uint64) {}, o))
		return values
	}
	require.Equal(t, collectValues(block, common.DefaultSearchOptions()), collectValues(indexed, opts))

	// Boundary shard (StartPage == RowGroups) clamps to empty, matching Parquet.
	parquetShard := common.DefaultSearchOptions()
	parquetShard.StartPage, parquetShard.TotalPages = 1, 1
	indexShard := opts
	indexShard.StartPage, indexShard.TotalPages = 1, 1

	require.Equal(t, collectTags(block, parquetShard), collectTags(indexed, indexShard))
	require.Empty(t, collectTags(indexed, indexShard))
	require.Equal(t, collectValues(block, parquetShard), collectValues(indexed, indexShard))
	require.Empty(t, collectValues(indexed, indexShard))

	// Past-the-end shard (StartPage > RowGroups) also clamps to empty without erroring.
	pastEnd := opts
	pastEnd.StartPage, pastEnd.TotalPages = 10, 1
	require.Empty(t, collectTags(indexed, pastEnd))
	require.Empty(t, collectValues(indexed, pastEnd))
}

func TestAttributeIndexHighCardinalityGUIDSkip(t *testing.T) {
	makeTrace := func(idByte byte, start int) *Trace {
		spans := make([]Span, 100)
		for i := range spans {
			spans[i] = Span{
				SpanID: []byte{idByte, byte(i), 1, 2, 3, 4, 5, 6},
				Name:   "op",
				Attrs: []Attribute{
					{Key: "request.id", Value: []string{fmt.Sprintf("guid-%04d-%08x", start+i, (start+i)*2654435761)}},
					{Key: "env", Value: []string{"prod"}},
				},
			}
		}
		return &Trace{
			TraceID: []byte{idByte, 1, 2, 3},
			ResourceSpans: []ResourceSpans{{
				Resource:   Resource{ServiceName: "api"},
				ScopeSpans: []ScopeSpans{{Spans: spans}},
			}},
		}
	}

	block := makeBackendBlockWithTraces(t, []*Trace{makeTrace(1, 0), makeTrace(2, 100)})
	ctx := context.Background()
	pf, _, err := block.openForSearch(ctx, common.DefaultSearchOptions())
	require.NoError(t, err)

	var object bytes.Buffer
	stats, err := BuildAttributeIndex(pf, block.meta, &object, AttributeIndexBuildOptions{})
	require.NoError(t, err)
	require.Equal(t, uint64(1), stats.SkippedRuns)

	indexed := newBackendBlock(block.meta, &attributeIndexBackendReader{Reader: block.r, object: object.Bytes()})
	opts := common.DefaultSearchOptions()
	opts.AttributeIndexSize = uint64(object.Len())

	inspection, err := InspectAttributeIndex(ctx, indexed.r, block.meta, opts.AttributeIndexSize)
	require.NoError(t, err)
	require.Equal(t, uint64(1), inspection.SkippedRuns)
	require.Equal(t, uint64(1), inspection.Scopes["span"].SkippedRuns)

	reader, err := indexed.getAttributeIndex(ctx, opts)
	require.NoError(t, err)
	var sawSkipped bool
	for i := range reader.directory.Runs {
		run := &reader.directory.Runs[i]
		if run.key == "request.id" {
			sawSkipped = true
			require.True(t, run.Skipped)
			require.Zero(t, run.Length)
			require.Equal(t, uint64(200), run.EntryCount)
		}
	}
	require.True(t, sawSkipped)

	// SearchTags still reports the skipped key from the directory alone.
	collectTags := func(b *backendBlock, o common.SearchOptions) map[string]struct{} {
		tags := make(map[string]struct{})
		require.NoError(t, b.SearchTags(ctx, traceql.AttributeScopeNone, func(name string, scope traceql.AttributeScope) {
			tags[scope.String()+"."+name] = struct{}{}
		}, func(uint64) {}, o))
		return tags
	}
	require.Equal(t, collectTags(block, common.DefaultSearchOptions()), collectTags(indexed, opts))
	require.Contains(t, collectTags(indexed, opts), "span.request.id")

	// SearchTagValuesV2 falls back cleanly to Parquet for skipped GUID keys, and stays indexed for low-cardinality keys.
	collectValues := func(b *backendBlock, identifier string, o common.SearchOptions) map[string]struct{} {
		values := make(map[string]struct{})
		require.NoError(t, b.SearchTagValuesV2(ctx, traceql.MustParseIdentifier(identifier), func(v traceql.Static) bool {
			values[fmt.Sprintf("%d:%s", v.Type, v.EncodeToString(false))] = struct{}{}
			return false
		}, func(uint64) {}, o))
		return values
	}
	for _, identifier := range []string{"span.request.id", ".request.id", "span.env"} {
		want := collectValues(block, identifier, common.DefaultSearchOptions())
		got := collectValues(indexed, identifier, opts)
		require.Equal(t, want, got, identifier)
		if identifier != "span.env" {
			require.Len(t, got, 200, identifier)
		}
	}

	// Sharded SearchTagValuesV2 on a skipped key also falls back cleanly to Parquet.
	for _, shard := range []int{0, 1} {
		parquetShard := common.DefaultSearchOptions()
		parquetShard.StartPage, parquetShard.TotalPages = shard, 1
		indexShard := opts
		indexShard.StartPage, indexShard.TotalPages = shard, 1
		require.Equal(t, collectValues(block, "span.request.id", parquetShard), collectValues(indexed, "span.request.id", indexShard))
	}
}

func TestAttributeIndexRejectsInvalidSkippedRun(t *testing.T) {
	meta := backend.NewBlockMeta("tenant", uuid.MustParse("00000000-0000-0000-0000-000000000001"), VersionString)
	meta.Size_ = 100
	meta.FooterSize = 20

	baseDir := func(run attributeIndexRun) attributeIndexReader {
		return attributeIndexReader{
			dataEnd: 200,
			directory: attributeIndexDirectory{
				Source: attributeIndexSource{
					TenantID: meta.TenantID, BlockID: uuid.UUID(meta.BlockID),
					DataSize: meta.Size_, FooterSize: uint64(meta.FooterSize),
					DedicatedColumnsHash: meta.DedicatedColumnsHash(),
					WriterVersion:        1, Scopes: 1<<attributeIndexScopeCount - 1,
				},
				RowGroups: 1,
				Keys: []attributeIndexKey{{
					Key:          "request.id",
					GenericTypes: [attributeIndexScopeCount]uint8{0, 0, 1 << attributeIndexString},
				}},
				Flushes: []attributeIndexFlush{{
					Scope: attributeIndexScopeSpan, FirstRowGroup: 0, LastRowGroup: 0, FirstRun: 0, RunCount: 1, Offset: attributeIndexHeaderSize, Length: run.Length,
				}},
				Runs: []attributeIndexRun{run},
			},
		}
	}

	withPayload := baseDir(attributeIndexRun{
		KeyID: 0, Scope: attributeIndexScopeSpan, ValueType: attributeIndexString, EntryCount: 100,
		Offset: attributeIndexHeaderSize, Length: 10, Skipped: true, ValuesLength: 10, ValuesRawLength: 10,
		RowGroups: []attributeIndexRunRowGroup{{rowGroup: 0, firstEntry: 0}},
	})
	require.ErrorContains(t, withPayload.validate(meta), "skipped run has a value payload")

	withDictFlag := baseDir(attributeIndexRun{
		KeyID: 0, Scope: attributeIndexScopeSpan, ValueType: attributeIndexString, EntryCount: 100,
		Offset: attributeIndexHeaderSize, Length: 0, Dictionary: true, Skipped: true,
		RowGroups: []attributeIndexRunRowGroup{{rowGroup: 0, firstEntry: 0}},
	})
	require.ErrorContains(t, withDictFlag.validate(meta), "skipped run has a value payload")
}
