package tempodb

import (
	"context"
	"fmt"
	"math"
	"sort"
	"testing"
	"time"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	v1_common "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	v1_resource "github.com/grafana/tempo/v3/pkg/tempopb/resource/v1"
	v1_trace "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/stretchr/testify/require"
)

// traceWithResourceAttr builds a single-batch trace carrying a specific resource
// attribute, so a TraceQL query can select it and leave others untouched.
func traceWithResourceAttr(id []byte, key, val string) *tempopb.Trace {
	attrs := []*v1_common.KeyValue{{
		Key:   key,
		Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: val}},
	}}
	return &tempopb.Trace{
		ResourceSpans: []*v1_trace.ResourceSpans{test.MakeBatchWithAttributes(2, id, attrs)},
	}
}

// windowTestNamespace is the resource.namespace value the window fixtures carry and the window tests
// query on; the tests distinguish traces by TIME, not by attribute.
const windowTestNamespace = "checkout"

// traceAtTime builds a trace whose spans sit at a chosen instant, carrying windowTestNamespace.
//
// Controlling the span timestamps is the whole point. MakeBatchWithAttributes leaves span times at
// whatever MakeSpan produces, so every trace built on it lands at effectively the same instant and no
// redaction window can separate them — a window test using that fixture passes whether or not the
// window is applied.
func traceAtTime(id []byte, startNano, endNano uint64) *tempopb.Trace {
	attrs := []*v1_common.KeyValue{{
		Key:   "namespace",
		Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: windowTestNamespace}},
	}}
	return &tempopb.Trace{ResourceSpans: []*v1_trace.ResourceSpans{{
		Resource: &v1_resource.Resource{Attributes: attrs},
		ScopeSpans: []*v1_trace.ScopeSpans{{
			Scope: &v1_common.InstrumentationScope{Name: "redaction window test"},
			Spans: []*v1_trace.Span{test.MakeSpanWithTimeWindow(id, startNano, endNano)},
		}},
	}}}
}

// survivingTraceIDs returns the hex IDs of traces still present in a block and matching a query,
// scanned with no time bound.
//
// This is a query-scoped census, not a block census: a surviving trace that does not satisfy the query
// is not reported. Callers therefore pair it with an assertion on newMeta.TotalObjects, so a fixture
// containing a non-matching trace cannot hide that trace being over-deleted.
//
// Window tests must assert WHICH trace remains, not how many. With two candidate traces that both
// satisfy the query and differ only in time, "one was deleted" holds whichever of them went — so a
// count-only assertion passes even when the window is applied backwards. Transposing the two bounds
// inside fetchBounds is a one-character mistake, and on a redaction the wrong outcome cannot be undone.
func survivingTraceIDs(t *testing.T, r Reader, meta *backend.BlockMeta, query string) []string {
	t.Helper()

	_, _, filter, req, err := traceql.Compile(query)
	require.NoError(t, err)

	req.SecondPassConditions = traceql.SearchMetaConditionsWithout(req.Conditions, req.AllConditions)
	req.SecondPass = func(inSS *traceql.Spanset) ([]*traceql.Spanset, error) {
		if inSS == nil || len(inSS.Spans) == 0 {
			return nil, nil
		}
		return filter([]*traceql.Spanset{inSS})
	}

	ctx := context.Background()
	resp, err := r.Fetch(ctx, meta, *req, common.DefaultSearchOptions())
	require.NoError(t, err)
	defer resp.Results.Close()

	var ids []string
	for {
		ss, err := resp.Results.Next(ctx)
		require.NoError(t, err)
		if ss == nil {
			break
		}
		ids = append(ids, util.TraceIDToHexString(ss.TraceID))
		if ss.ReleaseFn != nil {
			ss.ReleaseFn(ss)
		}
	}

	sort.Strings(ids)
	return ids
}

// TestRedactBlockQuerySelector verifies the TraceQL query path of RedactBlock: exactly the
// traces matching the query are dropped (no over-deletion), and dry-run counts without
// rewriting.
func TestRedactBlockQuerySelector(t *testing.T) {
	_, w, c, _ := testConfig(t, 0)
	ctx := context.Background()

	idMatch := test.ValidTraceID(nil)
	idKeep := test.ValidTraceID(nil)
	now := uint32(time.Now().Unix())

	// Two traces distinguished by resource.namespace; the query targets only one.
	data := []testData{
		{idMatch, traceWithResourceAttr(idMatch, "namespace", "checkout"), now, now},
		{idKeep, traceWithResourceAttr(idKeep, "namespace", "keep"), now, now},
	}
	query := `{resource.namespace = "checkout"}`

	t.Run("apply drops only the matching trace", func(t *testing.T) {
		blk := cutTestBlockWithTraces(t, w, data)
		meta := blk.BlockMeta()
		require.Equal(t, int64(2), meta.TotalObjects)

		rewrote, found, newMeta, err := c.RedactBlock(ctx, meta, testTenantID, nil, query, tempopb.RedactionMode_REDACTION_MODE_APPLY, RedactionWindow{})
		require.NoError(t, err)
		require.True(t, rewrote)
		require.Equal(t, 1, found, "exactly one trace matches the query")
		require.NotNil(t, newMeta)
		require.Equal(t, int64(1), newMeta.TotalObjects, "the non-matching trace must survive")
	})

	t.Run("dry-run counts without rewriting", func(t *testing.T) {
		blk := cutTestBlockWithTraces(t, w, data)
		meta := blk.BlockMeta()

		rewrote, found, newMeta, err := c.RedactBlock(ctx, meta, testTenantID, nil, query, tempopb.RedactionMode_REDACTION_MODE_DRY_RUN, RedactionWindow{})
		require.NoError(t, err)
		require.False(t, rewrote, "dry-run must not rewrite")
		require.Equal(t, 1, found, "dry-run still reports the match count")
		require.Nil(t, newMeta)
	})
}

// TestRedactBlockTwoSidedWindowBoundsTheScan verifies a fully-specified window bounds which traces inside a
// block are matched, not only which blocks are selected.
//
// Both traces satisfy the query and differ only in their span timestamps. Without the window applied to
// the fetch, the out-of-window trace is matched and dropped too — over-deletion of data the operator did
// not ask to remove, on a path with no recovery.
func TestRedactBlockTwoSidedWindowBoundsTheScan(t *testing.T) {
	r, w, c, _ := testConfig(t, 0)
	ctx := context.Background()

	idOld := test.ValidTraceID(nil)
	idRecent := test.ValidTraceID(nil)

	oldNano := uint64(time.Now().Add(-72 * time.Hour).UnixNano())
	recentNano := uint64(time.Now().Add(-1 * time.Hour).UnixNano())

	data := []testData{
		{idOld, traceAtTime(idOld, oldNano, oldNano), uint32(oldNano / 1e9), uint32(oldNano / 1e9)},
		{idRecent, traceAtTime(idRecent, recentNano, recentNano), uint32(recentNano / 1e9), uint32(recentNano / 1e9)},
	}
	query := `{resource.namespace = "checkout"}`

	// A window covering only the recent trace.
	startNano := time.Now().Add(-2 * time.Hour).UnixNano()
	endNano := time.Now().UnixNano()

	blk := cutTestBlockWithTraces(t, w, data)
	meta := blk.BlockMeta()
	require.Equal(t, int64(2), meta.TotalObjects)

	rewrote, found, newMeta, err := c.RedactBlock(ctx, meta, testTenantID, nil, query, tempopb.RedactionMode_REDACTION_MODE_APPLY, RedactionWindow{StartNano: startNano, EndNano: endNano})
	require.NoError(t, err)
	require.True(t, rewrote)
	require.Equal(t, 1, found, "only the in-window trace is matched, even though both satisfy the query")
	require.NotNil(t, newMeta)
	require.Equal(t, int64(1), newMeta.TotalObjects, "the out-of-window trace must survive")
	require.Equal(t, []string{util.TraceIDToHexString(idOld)}, survivingTraceIDs(t, r, newMeta, query),
		"the OLD trace must be the one left behind; a count alone cannot tell the window from its inverse")
}

// TestRedactBlockQueryDisjunction checks that a query joining conditions with || matches traces
// satisfying EITHER side. validateRedactionQuery explicitly permits ||, and an operator redacting on
// several attribute values in one pass is the natural use — so an under-match here means traces the
// operator asked to delete survive, which is the failure they cannot detect.
func TestRedactBlockQueryDisjunction(t *testing.T) {
	_, w, c, _ := testConfig(t, 0)
	ctx := context.Background()

	idA := test.ValidTraceID(nil)
	idB := test.ValidTraceID(nil)
	idKeep := test.ValidTraceID(nil)
	now := uint32(time.Now().Unix())

	data := []testData{
		{idA, traceWithResourceAttr(idA, "namespace", "checkout"), now, now},
		{idB, traceWithResourceAttr(idB, "namespace", "payments"), now, now},
		{idKeep, traceWithResourceAttr(idKeep, "namespace", "keep"), now, now},
	}
	query := `{resource.namespace = "checkout" || resource.namespace = "payments"}`

	blk := cutTestBlockWithTraces(t, w, data)
	meta := blk.BlockMeta()
	require.Equal(t, int64(3), meta.TotalObjects)

	rewrote, found, newMeta, err := c.RedactBlock(ctx, meta, testTenantID, nil, query, tempopb.RedactionMode_REDACTION_MODE_APPLY, RedactionWindow{})
	require.NoError(t, err)
	require.True(t, rewrote)
	require.Equal(t, 2, found, "both sides of the || must match")
	require.NotNil(t, newMeta)
	require.Equal(t, int64(1), newMeta.TotalObjects, "only the non-matching trace survives")
}

// traceWithSpanAttr puts the attribute on the span rather than the resource, so a test can build a
// query that mixes resource.* and span.* scopes — both of which validateRedactionQuery permits.
func traceWithSpanAttr(id []byte, key, val string) *tempopb.Trace {
	sp := test.MakeSpan(id)
	sp.Attributes = append(sp.Attributes, test.MakeAttribute(key, val))
	return &tempopb.Trace{ResourceSpans: []*v1_trace.ResourceSpans{{
		Resource: &v1_resource.Resource{Attributes: []*v1_common.KeyValue{
			test.MakeAttribute("service.name", "test-service"),
		}},
		ScopeSpans: []*v1_trace.ScopeSpans{{
			Scope: &v1_common.InstrumentationScope{Name: "redaction scope test"},
			Spans: []*v1_trace.Span{sp},
		}},
	}}}
}

// TestRedactBlockQueryDisjunctionAcrossScopes checks a || that mixes a resource attribute with a span
// attribute — both permitted by validateRedactionQuery, and the natural shape when an operator redacts
// on more than one signal in a single pass. Each trace satisfies exactly one side.
func TestRedactBlockQueryDisjunctionAcrossScopes(t *testing.T) {
	_, w, c, _ := testConfig(t, 0)
	ctx := context.Background()

	idRes := test.ValidTraceID(nil)
	idSpan := test.ValidTraceID(nil)
	idKeep := test.ValidTraceID(nil)
	now := uint32(time.Now().Unix())

	data := []testData{
		{idRes, traceWithResourceAttr(idRes, "namespace", "checkout"), now, now},
		{idSpan, traceWithSpanAttr(idSpan, "tenantref", "acme"), now, now},
		{idKeep, traceWithResourceAttr(idKeep, "namespace", "keep"), now, now},
	}
	query := `{resource.namespace = "checkout" || span.tenantref = "acme"}`

	blk := cutTestBlockWithTraces(t, w, data)
	meta := blk.BlockMeta()
	require.Equal(t, int64(3), meta.TotalObjects)

	_, found, newMeta, err := c.RedactBlock(ctx, meta, testTenantID, nil, query, tempopb.RedactionMode_REDACTION_MODE_APPLY, RedactionWindow{})
	require.NoError(t, err)
	require.Equal(t, 2, found, "a || across resource and span scopes must match both sides")
	require.NotNil(t, newMeta)
	require.Equal(t, int64(1), newMeta.TotalObjects, "only the non-matching trace survives")
}

// traceForService builds a single-span trace for a service, with optional span attributes.
func traceForService(id []byte, service string, spanAttrs ...*v1_common.KeyValue) *tempopb.Trace {
	sp := test.MakeSpan(id)
	sp.Attributes = append(sp.Attributes, spanAttrs...)
	return &tempopb.Trace{ResourceSpans: []*v1_trace.ResourceSpans{{
		Resource: &v1_resource.Resource{Attributes: []*v1_common.KeyValue{
			test.MakeAttribute("service.name", service),
		}},
		ScopeSpans: []*v1_trace.ScopeSpans{{
			Scope: &v1_common.InstrumentationScope{Name: "redaction service test"},
			Spans: []*v1_trace.Span{sp},
		}},
	}}}
}

// hexTraceIDs returns the sorted hex form of trace IDs, as survivingTraceIDs reports them.
func hexTraceIDs(ids ...[]byte) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, util.TraceIDToHexString(id))
	}
	sort.Strings(out)
	return out
}

// fullCommandColumnLayouts stores span.full_command in the generic, a dedicated and a dedicated array
// column; each takes a different predicate path in the fetch layer.
var fullCommandColumnLayouts = []struct {
	name string
	dc   backend.DedicatedColumns
}{
	{"generic column", nil},
	{"dedicated column", backend.DedicatedColumns{{Scope: "span", Name: "full_command", Type: "string"}}},
	{"dedicated array column", backend.DedicatedColumns{{Scope: "span", Name: "full_command", Type: "string", Options: backend.DedicatedColumnOptions{backend.DedicatedColumnOptionArray}}}},
}

// TestRedactBlockQueryNarrowingConditions pins which traces !=, =~ and !~ select under a positive
// filter. A span missing the attribute matches none of them, and regexes are fully anchored. Each case
// runs against every fullCommandColumnLayouts layout.
func TestRedactBlockQueryNarrowingConditions(t *testing.T) {
	idLs := test.ValidTraceID(nil)
	idLsla := test.ValidTraceID(nil)
	idEmpty := test.ValidTraceID(nil)
	idMissing := test.ValidTraceID(nil)
	idOtherService := test.ValidTraceID(nil)
	now := uint32(time.Now().Unix())

	data := []testData{
		{idLs, traceForService(idLs, "claude-code-cli", test.MakeAttribute("full_command", "ls")), now, now},
		{idLsla, traceForService(idLsla, "claude-code-cli", test.MakeAttribute("full_command", "xls -la")), now, now},
		{idEmpty, traceForService(idEmpty, "claude-code-cli", test.MakeAttribute("full_command", "")), now, now},
		{idMissing, traceForService(idMissing, "claude-code-cli"), now, now},
		{idOtherService, traceForService(idOtherService, "keep", test.MakeAttribute("full_command", "ls")), now, now},
	}

	hex := hexTraceIDs

	for _, layout := range fullCommandColumnLayouts {
		t.Run(layout.name, func(t *testing.T) {
			r, w, c, _ := testConfig(t, 0)
			ctx := context.Background()

			blk := cutTestBlockWithDedicatedColumns(t, w, layout.dc, data)
			require.Equal(t, int64(5), blk.BlockMeta().TotalObjects)
			require.ElementsMatch(t, layout.dc, blk.BlockMeta().DedicatedColumns)

			for _, tc := range []struct {
				name  string
				query string
				want  []string
			}{
				{"non-empty", `{resource.service.name = "claude-code-cli" && span.full_command != ""}`, hex(idLs, idLsla)},
				{"not equal", `{resource.service.name = "claude-code-cli" && span.full_command != "ls"}`, hex(idLsla, idEmpty)},
				{"regex is anchored", `{resource.service.name = "claude-code-cli" && span.full_command =~ "ls.*"}`, hex(idLs)},
				{"not-regex", `{resource.service.name = "claude-code-cli" && span.full_command !~ "ls.*"}`, hex(idLsla, idEmpty)},
				// An || across attributes disables storage-level enforcement of all conditions (an || on one
				// attribute is folded into a regex), so the narrowing condition is evaluated by the engine alone.
				{"not equal with or group", `{(resource.service.name = "claude-code-cli" || resource.namespace = "none") && span.full_command != "ls"}`, hex(idLsla, idEmpty)},
				{"not-regex with or group", `{(resource.service.name = "claude-code-cli" || resource.namespace = "none") && span.full_command !~ "ls.*"}`, hex(idLsla, idEmpty)},
				{"regex with or group", `{(resource.service.name = "claude-code-cli" || resource.namespace = "none") && span.full_command =~ "ls.*"}`, hex(idLs)},
				// Narrowing conditions joined by || next to the positive filter.
				{"or of equality and regex", `{resource.service.name = "claude-code-cli" && (span.full_command = "ls" || span.full_command =~ "xls.*")}`, hex(idLs, idLsla)},
				{"or of negation and existence", `{resource.service.name = "claude-code-cli" && (span.full_command != "ls" || span.nope != nil)}`, hex(idLsla, idEmpty)},
			} {
				t.Run(tc.name, func(t *testing.T) {
					_, found, _, err := c.RedactBlock(ctx, blk.BlockMeta(), testTenantID, nil, tc.query, tempopb.RedactionMode_REDACTION_MODE_DRY_RUN, RedactionWindow{})
					require.NoError(t, err)
					require.Equal(t, len(tc.want), found)
					require.Equal(t, tc.want, survivingTraceIDs(t, r, blk.BlockMeta(), tc.query))
				})
			}

			t.Run("apply", func(t *testing.T) {
				query := `{resource.service.name = "claude-code-cli" && span.full_command != ""}`
				_, found, newMeta, err := c.RedactBlock(ctx, blk.BlockMeta(), testTenantID, nil, query, tempopb.RedactionMode_REDACTION_MODE_APPLY, RedactionWindow{})
				require.NoError(t, err)
				require.Equal(t, 2, found)
				require.NotNil(t, newMeta)
				require.ElementsMatch(t, layout.dc, newMeta.DedicatedColumns)
				require.Equal(t, hex(idEmpty, idMissing, idOtherService), survivingTraceIDs(t, r, newMeta, `{resource.service.name != nil}`))
			})
		})
	}
}

// TestRedactBlockQueryArrayAttributes pins which array-valued spans each operator selects. = and =~
// match if any element does. != and !~ also match if any element does: the fetch layer keeps only the
// elements that satisfy the predicate, so [ls, pwd] != "ls" matches, unlike the none-of semantics the
// TraceQL docs describe. An array whose every element is excluded is kept. An empty array matches
// nothing, not even != nil.
func TestRedactBlockQueryArrayAttributes(t *testing.T) {
	idMixed := test.ValidTraceID(nil)
	idAllLs := test.ValidTraceID(nil)
	idNoLs := test.ValidTraceID(nil)
	idEmpty := test.ValidTraceID(nil)
	idIntMixed := test.ValidTraceID(nil)
	idIntAllZero := test.ValidTraceID(nil)
	now := uint32(time.Now().Unix())

	array := func(key string, vals ...*v1_common.AnyValue) *v1_common.KeyValue {
		return &v1_common.KeyValue{Key: key, Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_ArrayValue{ArrayValue: &v1_common.ArrayValue{Values: vals}}}}
	}
	strs := func(vals ...string) *v1_common.KeyValue {
		values := make([]*v1_common.AnyValue, 0, len(vals))
		for _, v := range vals {
			values = append(values, &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: v}})
		}
		return array("full_command", values...)
	}
	ints := func(vals ...int64) *v1_common.KeyValue {
		values := make([]*v1_common.AnyValue, 0, len(vals))
		for _, v := range vals {
			values = append(values, &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: v}})
		}
		return array("exit_code", values...)
	}
	data := []testData{
		{idMixed, traceForService(idMixed, "claude-code-cli", strs("ls", "pwd")), now, now},
		{idAllLs, traceForService(idAllLs, "claude-code-cli", strs("ls", "ls")), now, now},
		{idNoLs, traceForService(idNoLs, "claude-code-cli", strs("pwd", "cd")), now, now},
		{idEmpty, traceForService(idEmpty, "claude-code-cli", strs()), now, now},
		{idIntMixed, traceForService(idIntMixed, "claude-code-cli", ints(0, 1)), now, now},
		{idIntAllZero, traceForService(idIntAllZero, "claude-code-cli", ints(0, 0)), now, now},
	}

	for _, layout := range fullCommandColumnLayouts {
		t.Run(layout.name, func(t *testing.T) {
			r, w, c, _ := testConfig(t, 0)
			ctx := context.Background()

			blk := cutTestBlockWithDedicatedColumns(t, w, layout.dc, data)
			require.Equal(t, int64(6), blk.BlockMeta().TotalObjects)

			for _, tc := range []struct {
				name  string
				query string
				want  []string
				// genericErr is the error expected when full_command is in the generic column.
				genericErr string
			}{
				{name: "equal", query: `{resource.service.name = "claude-code-cli" && span.full_command = "ls"}`, want: hexTraceIDs(idMixed, idAllLs)},
				{name: "not equal", query: `{resource.service.name = "claude-code-cli" && span.full_command != "ls"}`, want: hexTraceIDs(idMixed, idNoLs)},
				{name: "regex", query: `{resource.service.name = "claude-code-cli" && span.full_command =~ "l.*"}`, want: hexTraceIDs(idMixed, idAllLs)},
				{name: "existence", query: `{resource.service.name = "claude-code-cli" && span.full_command != nil}`, want: hexTraceIDs(idMixed, idAllLs, idNoLs)},
				// The optimizer folds an || of = on one attribute into IN, which the engine refuses against an
				// array from the generic column. The job fails and nothing is deleted.
				{
					name:       "or of equalities",
					query:      `{resource.service.name = "claude-code-cli" && (span.full_command = "ls" || span.full_command = "cd")}`,
					want:       hexTraceIDs(idMixed, idAllLs, idNoLs),
					genericErr: "array operators must consist of a scalar and an array operand",
				},
				{name: "or of negation and equality", query: `{resource.service.name = "claude-code-cli" && (span.full_command != "ls" || span.full_command = "pwd")}`, want: hexTraceIDs(idMixed, idNoLs)},
				{name: "or across string and int arrays", query: `{resource.service.name = "claude-code-cli" && (span.full_command = "ls" || span.exit_code = 1)}`, want: hexTraceIDs(idMixed, idAllLs, idIntMixed)},
				{name: "not equal with or group", query: `{(resource.service.name = "claude-code-cli" || resource.namespace = "none") && span.full_command != "ls"}`, want: hexTraceIDs(idMixed, idNoLs)},
				{name: "int equal", query: `{resource.service.name = "claude-code-cli" && span.exit_code = 1}`, want: hexTraceIDs(idIntMixed)},
				{name: "int not equal", query: `{resource.service.name = "claude-code-cli" && span.exit_code != 1}`, want: hexTraceIDs(idIntMixed, idIntAllZero)},
			} {
				t.Run(tc.name, func(t *testing.T) {
					_, found, _, err := c.RedactBlock(ctx, blk.BlockMeta(), testTenantID, nil, tc.query, tempopb.RedactionMode_REDACTION_MODE_DRY_RUN, RedactionWindow{})
					if tc.genericErr != "" && layout.dc == nil {
						require.ErrorContains(t, err, tc.genericErr)
						return
					}
					require.NoError(t, err)
					require.Equal(t, len(tc.want), found)
					require.Equal(t, tc.want, survivingTraceIDs(t, r, blk.BlockMeta(), tc.query))
				})
			}
		})
	}
}

// TestRedactBlockQueryExistenceDisjunction checks an || of existence checks ANDed with an equality:
// a trace carrying either attribute is dropped, one carrying neither survives.
func TestRedactBlockQueryExistenceDisjunction(t *testing.T) {
	r, w, c, _ := testConfig(t, 0)
	ctx := context.Background()

	idA := test.ValidTraceID(nil)
	idB := test.ValidTraceID(nil)
	idKeep := test.ValidTraceID(nil)
	now := uint32(time.Now().Unix())

	data := []testData{
		{idA, traceWithSpanAttr(idA, "a", "x"), now, now},
		{idB, traceWithSpanAttr(idB, "b", "x"), now, now},
		{idKeep, traceWithSpanAttr(idKeep, "c", "x"), now, now},
	}
	query := `{resource.service.name = "test-service" && (span.a != nil || span.b != nil)}`

	blk := cutTestBlockWithTraces(t, w, data)
	require.Equal(t, int64(3), blk.BlockMeta().TotalObjects)

	_, found, newMeta, err := c.RedactBlock(ctx, blk.BlockMeta(), testTenantID, nil, query, tempopb.RedactionMode_REDACTION_MODE_APPLY, RedactionWindow{})
	require.NoError(t, err)
	require.Equal(t, 2, found)
	require.NotNil(t, newMeta)
	require.Equal(t, []string{util.TraceIDToHexString(idKeep)}, survivingTraceIDs(t, r, newMeta, `{resource.service.name = "test-service"}`))
}

// TestRedactBlockOneSidedWindowStillBounds verifies a window with only one bound set still bounds the
// per-block scan.
//
// vparquet{3,4,5} install the trace-time predicate only when both bounds are non-zero, so a half-set
// window removes the filter rather than narrowing it — scanning the block in full and dropping every
// query match regardless of timestamp. SubmitRedaction now rejects one-sided windows, but that guard
// runs at submit: a batch persisted by an older scheduler, or any future caller, can still deliver one
// here. Normalising the open side at the point of use keeps the scan bounded whatever the source.
func TestRedactBlockOneSidedWindowStillBounds(t *testing.T) {
	r, w, c, _ := testConfig(t, 0)
	ctx := context.Background()

	idOld := test.ValidTraceID(nil)
	idRecent := test.ValidTraceID(nil)
	oldNano := uint64(time.Now().Add(-72 * time.Hour).UnixNano())
	recentNano := uint64(time.Now().Add(-1 * time.Hour).UnixNano())

	data := []testData{
		{idOld, traceAtTime(idOld, oldNano, oldNano), uint32(oldNano / 1e9), uint32(oldNano / 1e9)},
		{idRecent, traceAtTime(idRecent, recentNano, recentNano), uint32(recentNano / 1e9), uint32(recentNano / 1e9)},
	}
	query := `{resource.namespace = "checkout"}`

	t.Run("start only excludes older traces", func(t *testing.T) {
		blk := cutTestBlockWithTraces(t, w, data)
		_, found, newMeta, err := c.RedactBlock(ctx, blk.BlockMeta(), testTenantID, nil, query,
			tempopb.RedactionMode_REDACTION_MODE_APPLY, RedactionWindow{StartNano: time.Now().Add(-2 * time.Hour).UnixNano()})
		require.NoError(t, err)
		require.Equal(t, 1, found, "a start-only window must still exclude the out-of-window trace")
		require.Equal(t, int64(1), newMeta.TotalObjects)
		require.Equal(t, []string{util.TraceIDToHexString(idOld)}, survivingTraceIDs(t, r, newMeta, query),
			"a start-only window must delete the RECENT trace and spare the older one")
	})

	t.Run("end only excludes newer traces", func(t *testing.T) {
		blk := cutTestBlockWithTraces(t, w, data)
		_, found, newMeta, err := c.RedactBlock(ctx, blk.BlockMeta(), testTenantID, nil, query,
			tempopb.RedactionMode_REDACTION_MODE_APPLY, RedactionWindow{EndNano: time.Now().Add(-48 * time.Hour).UnixNano()})
		require.NoError(t, err)
		require.Equal(t, 1, found, "an end-only window must still exclude the out-of-window trace")
		require.Equal(t, int64(1), newMeta.TotalObjects)
		require.Equal(t, []string{util.TraceIDToHexString(idRecent)}, survivingTraceIDs(t, r, newMeta, query),
			"an end-only window must delete the OLD trace and spare the recent one")
	})
}

// TestRedactionWindowValidate covers the window predicate exhaustively: which windows RedactBlock will
// honour and which it refuses.
//
// The accept cases matter as much as the reject cases. A one-sided window must stay ACCEPTED here — a
// batch persisted by an older scheduler can still deliver one, and fetchBounds materialises the open
// side to keep the scan bounded. A guard that rejected one-sided windows would turn those in-flight
// batches into permanently failing jobs.
func TestRedactionWindowValidate(t *testing.T) {
	now := time.Now().UnixNano()
	hour := int64(time.Hour)

	for _, tc := range []struct {
		name    string
		window  RedactionWindow
		wantErr string
	}{
		{name: "unbounded", window: RedactionWindow{}},
		{name: "start only", window: RedactionWindow{StartNano: now}},
		{name: "end only", window: RedactionWindow{EndNano: now}},
		{name: "ordered two-sided", window: RedactionWindow{StartNano: now - hour, EndNano: now}},
		{
			name:    "transposed bounds",
			window:  RedactionWindow{StartNano: now, EndNano: now - hour},
			wantErr: "must be before",
		},
		{
			name:    "zero width",
			window:  RedactionWindow{StartNano: now, EndNano: now},
			wantErr: "must be before",
		},
		{
			name:    "negative start",
			window:  RedactionWindow{StartNano: -1, EndNano: now},
			wantErr: "non-negative",
		},
		{
			name:    "negative end",
			window:  RedactionWindow{EndNano: -1},
			wantErr: "non-negative",
		},

		// A one-sided window is materialised before the scan (fetchBounds pins the open side to 1ns or
		// MaxInt64). Validate must judge the MATERIALISED range, not the raw fields: an end bound of 1ns
		// materialises to [1,1], which installs no predicate at all, so the block would be scanned in
		// full and every query match dropped regardless of timestamp.
		{
			name:    "end bound that materialises to a zero-width range",
			window:  RedactionWindow{EndNano: 1},
			wantErr: "must be before",
		},
		{
			name:    "start bound at the maximum instant materialises to a zero-width range",
			window:  RedactionWindow{StartNano: math.MaxInt64},
			wantErr: "must be before",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.window.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err, "this window must remain usable")
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// TestRedactBlockRejectsUnusableWindow verifies RedactBlock refuses a window it cannot honour instead
// of scanning with it.
//
// A transposed window selects no traces at all. Without this guard the job completes, reports zero
// found, and the batch advances — the operator is told the block was processed when nothing was
// removed. That is the redaction failure with no external signal: over-deletion is visible in the
// data, under-deletion reported as success is not.
func TestRedactBlockRejectsUnusableWindow(t *testing.T) {
	_, w, c, _ := testConfig(t, 0)
	ctx := context.Background()

	id := test.ValidTraceID(nil)
	nano := uint64(time.Now().Add(-time.Hour).UnixNano())
	data := []testData{{id, traceAtTime(id, nano, nano), uint32(nano / 1e9), uint32(nano / 1e9)}}

	blk := cutTestBlockWithTraces(t, w, data)
	now := time.Now().UnixNano()

	rewrote, found, newMeta, err := c.RedactBlock(ctx, blk.BlockMeta(), testTenantID, nil,
		`{resource.namespace = "checkout"}`, tempopb.RedactionMode_REDACTION_MODE_APPLY,
		RedactionWindow{StartNano: now, EndNano: now - int64(time.Hour)})

	require.ErrorContains(t, err, "must be before")
	require.False(t, rewrote, "a refused window must not rewrite the block")
	require.Zero(t, found)
	require.Nil(t, newMeta)
}

// TestRedactionWindowFetchBounds covers the resolution of a window into block-fetch bounds directly.
//
// The unbounded case is the one that matters most and is invisible at the block level. If the zero
// window stopped reporting "no bound" and instead resolved to [1ns, MaxInt64], the vparquet trace-time
// predicate would be INSTALLED on every whole-tenant redaction — and any trace whose recorded trace-time
// is zero would then be excluded and silently survive. Blocks completed from a replayed WAL carry no
// times at all, which is exactly the population OverlapsBlock's indeterminate branch exists for,
// so that is a live under-deletion path reported as success.
func TestRedactionWindowFetchBounds(t *testing.T) {
	const day = int64(24 * time.Hour)

	for _, tc := range []struct {
		name           string
		window         RedactionWindow
		wantOK         bool
		wantLo, wantHi uint64
	}{
		{
			name:   "unbounded installs no predicate at all",
			window: RedactionWindow{},
			wantOK: false,
		},
		{
			name:   "both bounds pass through unchanged",
			window: RedactionWindow{StartNano: day, EndNano: 2 * day},
			wantOK: true, wantLo: uint64(day), wantHi: uint64(2 * day),
		},
		{
			// The open side is materialised rather than left at 0: vparquet gates the predicate on
			// start > 0 && end > 0, so a zero bound would remove the filter instead of widening it.
			name:   "start only materialises the upper bound",
			window: RedactionWindow{StartNano: day},
			wantOK: true, wantLo: uint64(day), wantHi: math.MaxInt64,
		},
		{
			name:   "end only materialises the lower bound at 1ns, not 0",
			window: RedactionWindow{EndNano: day},
			wantOK: true, wantLo: 1, wantHi: uint64(day),
		},
		// An inverted or degenerate window is rejected by Validate before it reaches here (covered by
		// TestRedactionWindowValidate), so fetchBounds does not absorb one. It deliberately has no
		// fail-open branch: returning ok=false for a non-zero window would install no predicate and scan
		// the block in full, which is over-deletion — worse than the case it would be guarding against.
	} {
		t.Run(tc.name, func(t *testing.T) {
			lo, hi, ok := tc.window.fetchBounds()
			require.Equal(t, tc.wantOK, ok, "ok decides whether a trace-time predicate is installed at all")
			if !tc.wantOK {
				require.Zero(t, lo)
				require.Zero(t, hi)
				return
			}
			require.Equal(t, tc.wantLo, lo)
			require.Equal(t, tc.wantHi, hi)
			require.Positive(t, lo, "a zero lower bound would disable the predicate instead of narrowing it")
			require.Less(t, lo, hi, "bounds must describe a non-empty range")
		})
	}
}

// TestRedactionWindowValidateImpliesBoundedScan pins the invariant that links the two methods: any
// non-zero window Validate accepts must produce installed fetch bounds.
//
// Break it and the failure is silent over-deletion rather than an error. fetchBounds reporting ok=false
// means redactionIDsFromQuery installs no trace-time predicate, so the block is scanned in full and
// every query match is dropped whatever its timestamp — the opposite of what the window asked for, on a
// path with no undo. Validate is the only gate before that, so it has to judge the materialised range.
func TestRedactionWindowValidateImpliesBoundedScan(t *testing.T) {
	const day = int64(24 * time.Hour)

	for _, w := range []RedactionWindow{
		{StartNano: 1},
		{EndNano: 1},
		{StartNano: 1, EndNano: 2},
		{StartNano: day},
		{EndNano: day},
		{StartNano: day, EndNano: 2 * day},
		{StartNano: math.MaxInt64},
		{EndNano: math.MaxInt64},
		{StartNano: math.MaxInt64 - 1, EndNano: math.MaxInt64},
	} {
		t.Run(fmt.Sprintf("start=%d_end=%d", w.StartNano, w.EndNano), func(t *testing.T) {
			if err := w.Validate(); err != nil {
				return // refused up front, which is the safe outcome
			}
			require.False(t, w.IsZero(), "guard only covers non-zero windows")

			lo, hi, ok := w.fetchBounds()
			require.True(t, ok, "a validated non-zero window must install a predicate, not silently scan the block in full")
			require.Less(t, lo, hi)
		})
	}
}

// TestRedactBlockRefusesWindowWithTraceIDs verifies a window alongside an explicit trace-ID list is an
// error rather than a validated-then-ignored parameter.
//
// The ID path resolves each trace with FindTraceByID, which takes no time bound, so the window cannot
// scope it. Accepting the pair deletes each listed trace from every selected block regardless of when its
// spans occurred, while the caller believes the window constrained the operation — under-deletion of the
// rest of the trace and over-deletion within these blocks, both unrecoverable and both reported as
// success. SubmitRedaction refuses the pair too; this is the layer that would do the deleting.
func TestRedactBlockRefusesWindowWithTraceIDs(t *testing.T) {
	_, w, c, _ := testConfig(t, 0)
	ctx := context.Background()

	id := test.ValidTraceID(nil)
	nano := uint64(time.Now().Add(-time.Hour).UnixNano())
	blk := cutTestBlockWithTraces(t, w, []testData{
		{id, traceAtTime(id, nano, nano), uint32(nano / 1e9), uint32(nano / 1e9)},
	})

	window := RedactionWindow{
		StartNano: time.Now().Add(-2 * time.Hour).UnixNano(),
		EndNano:   time.Now().UnixNano(),
	}

	rewrote, found, newMeta, err := c.RedactBlock(ctx, blk.BlockMeta(), testTenantID,
		[]common.ID{id}, "", tempopb.RedactionMode_REDACTION_MODE_APPLY, window)

	require.ErrorContains(t, err, "cannot be combined")
	require.False(t, rewrote, "a refused request must not rewrite the block")
	require.Zero(t, found)
	require.Nil(t, newMeta)

	// The same list without a window still works, so the guard is specific to the combination.
	rewrote, found, _, err = c.RedactBlock(ctx, blk.BlockMeta(), testTenantID,
		[]common.ID{id}, "", tempopb.RedactionMode_REDACTION_MODE_APPLY, RedactionWindow{})
	require.NoError(t, err)
	require.True(t, rewrote)
	require.Equal(t, 1, found)
}

func TestRedactionWindowOverlapsBlock(t *testing.T) {
	ts := func(s string) int64 {
		tm, err := time.Parse(time.RFC3339, s)
		require.NoError(t, err)
		return tm.UnixNano()
	}
	day := func(d int) time.Time { return time.Date(2026, 1, d, 0, 0, 0, 0, time.UTC) }
	// Most cases use a block holding data spanning Jan 10-20.
	blk := &backend.BlockMeta{StartTime: day(10), EndTime: day(20)}

	cases := []struct {
		name              string
		meta              *backend.BlockMeta
		start, end        int64
		wantOverlap       bool
		wantIndeterminate bool
	}{
		{name: "unbounded 0/0 matches everything", meta: blk, wantOverlap: true},
		{name: "window entirely before block", meta: blk, start: ts("2026-01-01T00:00:00Z"), end: ts("2026-01-05T00:00:00Z")},
		{name: "window entirely after block", meta: blk, start: ts("2026-01-25T00:00:00Z"), end: ts("2026-01-30T00:00:00Z")},
		{name: "window overlaps block start", meta: blk, start: ts("2026-01-05T00:00:00Z"), end: ts("2026-01-15T00:00:00Z"), wantOverlap: true},
		{name: "window inside block", meta: blk, start: ts("2026-01-12T00:00:00Z"), end: ts("2026-01-14T00:00:00Z"), wantOverlap: true},
		{name: "unbounded start, ends inside block", meta: blk, end: ts("2026-01-15T00:00:00Z"), wantOverlap: true},
		{name: "unbounded start, ends before block", meta: blk, end: ts("2026-01-05T00:00:00Z")},
		{name: "starts inside block, unbounded end", meta: blk, start: ts("2026-01-15T00:00:00Z"), wantOverlap: true},
		{name: "starts after block, unbounded end", meta: blk, start: ts("2026-01-25T00:00:00Z")},

		// Block metadata is second-granularity: ObjectAdded builds the times from uint32 epoch
		// SECONDS, so the recorded EndTime is the truncated second of the block's latest data and
		// real spans can extend into the following second. A window opening inside that second
		// must still select the block, or those traces are silently skipped.
		{
			name:        "window opens inside the block's final truncated second",
			meta:        &backend.BlockMeta{StartTime: day(10), EndTime: time.Date(2026, 1, 20, 0, 0, 5, 0, time.UTC)},
			start:       ts("2026-01-20T00:00:05.400Z"),
			end:         ts("2026-01-21T00:00:00Z"),
			wantOverlap: true,
		},

		// A block whose recorded range is unusable cannot be judged. Include it and say so: the
		// per-block scan bound decides what is actually deleted, so an extra block costs I/O, while
		// excluding one silently leaves data the operator asked to delete. Reachable in practice —
		// ObjectAdded skips zero timestamps, so a block completed from a replayed WAL carries none.
		{name: "zero start time is indeterminate", meta: &backend.BlockMeta{EndTime: day(20)}, start: ts("2026-01-12T00:00:00Z"), end: ts("2026-01-14T00:00:00Z"), wantOverlap: true, wantIndeterminate: true},
		{name: "zero end time is indeterminate", meta: &backend.BlockMeta{StartTime: day(10)}, start: ts("2026-01-12T00:00:00Z"), end: ts("2026-01-14T00:00:00Z"), wantOverlap: true, wantIndeterminate: true},
		{name: "both zero is indeterminate", meta: &backend.BlockMeta{}, start: ts("2026-01-12T00:00:00Z"), end: ts("2026-01-14T00:00:00Z"), wantOverlap: true, wantIndeterminate: true},
		{name: "both zero with no window is not indeterminate", meta: &backend.BlockMeta{}, wantOverlap: true},

		// An inverted recorded range describes no interval, so it is unusable for the same reason a zero
		// one is. Falling through to the padded comparisons can EXCLUDE such a block (its padded start
		// lands after the window end), which silently leaves behind data the operator asked to delete.
		{
			name:              "inverted recorded range is indeterminate, not excluded",
			meta:              &backend.BlockMeta{StartTime: day(20), EndTime: day(10)},
			start:             ts("2026-01-12T00:00:00Z"),
			end:               ts("2026-01-14T00:00:00Z"),
			wantOverlap:       true,
			wantIndeterminate: true,
		},
		{
			name:              "inverted range far from the window is still included",
			meta:              &backend.BlockMeta{StartTime: day(28), EndTime: day(2)},
			start:             ts("2026-01-12T00:00:00Z"),
			end:               ts("2026-01-14T00:00:00Z"),
			wantOverlap:       true,
			wantIndeterminate: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			overlaps, indeterminate := RedactionWindow{StartNano: tc.start, EndNano: tc.end}.OverlapsBlock(tc.meta)
			require.Equal(t, tc.wantOverlap, overlaps)
			require.Equal(t, tc.wantIndeterminate, indeterminate, "an unusable block range must be reported, not silently assumed")
		})
	}
}
