package vparquet5

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/stretchr/testify/require"
)

func TestAttributeIndexPlannerDecisions(t *testing.T) {
	const numTraces = 200
	traces := make([]*Trace, numTraces)
	for i := range numTraces {
		id := common.ID{byte(i >> 8), byte(i)}
		var seed [8]byte
		binary.LittleEndian.PutUint64(seed[:], uint64(i+1))
		sum := sha256.Sum256(seed[:])
		guid := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
		attrs := []Attribute{
			{Key: "env", Value: []string{"prod"}},
			{Key: "req.guid", Value: []string{guid}},
		}
		if i == 50 {
			attrs = append(attrs, Attribute{Key: "tier", Value: []string{"vip"}})
		}
		traces[i] = &Trace{
			TraceID: id[:],
			ResourceSpans: []ResourceSpans{{
				Resource: Resource{
					ServiceName: "svc",
					Attrs:       []Attribute{{Key: "res.only", Value: []string{"r1"}}},
				},
				ScopeSpans: []ScopeSpans{{
					Spans: []Span{{
						SpanID: makeWriteTestSpanID(i, 0),
						Name:   "op",
						Attrs:  attrs,
					}},
				}},
			}},
		}
	}

	block := makeBackendBlockWithTraces(t, traces)
	ctx := context.Background()
	pf, _, err := block.openForSearch(ctx, common.DefaultSearchOptions())
	require.NoError(t, err)

	var indexBuf bytes.Buffer
	_, err = BuildAttributeIndexWithOptions(pf, block.meta, &indexBuf, [32]byte{}, attributeIndexWriterOptions{
		SkipHighCardinalityRuns: true,
		IncludeIterators:        true,
	})
	require.NoError(t, err)

	indexed := newBackendBlock(block.meta, &attributeIndexBackendReader{Reader: block.r, object: indexBuf.Bytes()})
	opts := common.DefaultSearchOptions()
	opts.AttributeIndexSize = uint64(indexBuf.Len())

	planner, err := indexed.openAttributeIndexPlanner(ctx, pf, opts)
	require.NoError(t, err)
	require.NotNil(t, planner)
	planner.forceIndex = true

	// 1. Clean dedicated check (#8109): http.method has zero generic attributes in span scope.
	require.True(t, planner.isCleanDedicatedKey(FieldSpanAttrKey, "http.method"))
	require.False(t, planner.isCleanDedicatedKey(FieldSpanAttrKey, "env"))

	// 2. Unscoped scope narrowing: res.only resolves to Resource, tier resolves to Span.
	scope, narrowed := planner.resolveUnscopedScope(traceql.Condition{
		Attribute: traceql.NewScopedAttribute(traceql.AttributeScopeNone, false, "res.only"),
		Op:        traceql.OpEqual,
		Operands:  []traceql.Static{traceql.NewStaticString("r1")},
	})
	require.True(t, narrowed)
	require.Equal(t, traceql.AttributeScopeResource, scope)

	scope, narrowed = planner.resolveUnscopedScope(traceql.Condition{
		Attribute: traceql.NewScopedAttribute(traceql.AttributeScopeNone, false, "tier"),
		Op:        traceql.OpEqual,
		Operands:  []traceql.Static{traceql.NewStaticString("vip")},
	})
	require.True(t, narrowed)
	require.Equal(t, traceql.AttributeScopeSpan, scope)

	// 3. Absent key prunes immediately to empty iterator.
	pred, err := createStringPredicate(traceql.OpEqual, []traceql.Static{traceql.NewStaticString("x")})
	require.NoError(t, err)
	iter, used := planner.planAttributeIterator(
		[]string{"does.not.exist"}, pred, nil, nil, nil,
		true, false, false, false, true, DefinitionLevelResourceSpansILSSpanAttrs,
		FieldSpanAttrKey, FieldSpanAttrVal, "", "", "", nil, nil,
	)
	require.True(t, used)
	res, err := iter.Next()
	require.NoError(t, err)
	require.Nil(t, res)
	iter.Close()

	// 4. Present low-cardinality key streams exact matching row.
	vipPred, err := createStringPredicate(traceql.OpEqual, []traceql.Static{traceql.NewStaticString("vip")})
	require.NoError(t, err)
	iter, used = planner.planAttributeIterator(
		[]string{"tier"}, vipPred, nil, nil, nil,
		true, false, false, false, true, DefinitionLevelResourceSpansILSSpanAttrs,
		FieldSpanAttrKey, FieldSpanAttrVal, "", "", "", nil, nil,
	)
	require.True(t, used)
	var rows []parquetquery.RowNumber
	for {
		r, nextErr := iter.Next()
		require.NoError(t, nextErr)
		if r == nil {
			break
		}
		rows = append(rows, r.RowNumber)
	}
	iter.Close()
	require.Len(t, rows, 1)
	require.Equal(t, int32(50), rows[0][DefinitionLevelTrace])

	// 5. Distinct condition and generic key existence planning work directly.
	distIter, used := planner.planDistinctCondition(
		"tier", attributeIndexString, vipPred, DefinitionLevelResourceSpansILSSpanAttrs,
		FieldSpanAttrKey, FieldSpanAttrVal, attrIndexSelectKey, attrIndexSelectString,
	)
	require.True(t, used)
	wrapped := newDefinedAtLevelIterator(distIter, DefinitionLevelResourceSpansILSSpan)
	r, err := wrapped.Next()
	require.NoError(t, err)
	require.NotNil(t, r)
	require.Equal(t, int32(50), r.RowNumber[DefinitionLevelTrace])
	wrapped.Close()

	existsIter, used := planner.planGenericKeyExists("tier", DefinitionLevelResourceSpansILSSpanAttrs, FieldSpanAttrKey)
	require.True(t, used)
	r, err = existsIter.Next()
	require.NoError(t, err)
	require.NotNil(t, r)
	require.Equal(t, int32(50), r.RowNumber[DefinitionLevelTrace])
	existsIter.Close()

	// 6. High-cardinality skipped GUID run falls back cleanly to Parquet (returns used=false, iter=nil)
	// even when forceIndex=true.
	guidPred, err := createStringPredicate(traceql.OpEqual, []traceql.Static{traceql.NewStaticString("anything")})
	require.NoError(t, err)
	iter, used = planner.planAttributeIterator(
		[]string{"req.guid"}, guidPred, nil, nil, nil,
		true, false, false, false, true, DefinitionLevelResourceSpansILSSpanAttrs,
		FieldSpanAttrKey, FieldSpanAttrVal, "", "", "", nil, nil,
	)
	require.False(t, used)
	require.Nil(t, iter)
	require.Positive(t, planner.reader.iteratorsFallbackParquet.Load())
}
