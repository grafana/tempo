package benchmark

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/benchmark/internal/benchtest"
	"github.com/grafana/tempo/v3/pkg/benchmark/metrics"
	"github.com/grafana/tempo/v3/pkg/benchmark/profile"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
	"github.com/parquet-go/parquet-go"
)

func blockPath(bucket string, meta *backend.BlockMeta) string {
	return filepath.Join(bucket, meta.TenantID, meta.BlockID.String())
}

func TestRun(t *testing.T) {
	ctx := context.Background()
	meta, r, bucket := benchtest.Block(t, 300)

	prof, err := profile.Build(ctx, meta, r, profile.Options{NumTraceIDs: 25})
	require.NoError(t, err)

	result, err := Run(ctx, blockPath(bucket, meta), prof, RunOptions{})
	require.NoError(t, err)

	require.Equal(t, ResultSchemaVersion, result.SchemaVersion)
	require.Positive(t, result.DurationNs)
	// A sharded case runs one execution per shard per pass, so the shard count
	// is what makes an execution count legible next to Repeat.
	require.Positive(t, result.Shards)
	require.Equal(t, result.Shards, byAPI(t, result, apiSearch).Executions)
	// 2 trace-by-ID + 1 search + 2 metrics + 4 drilldown + 6 tag name scopes.
	require.Len(t, result.Cases, 15)

	byID := map[string]CaseResult{}
	for _, c := range result.Cases {
		require.Empty(t, c.Error, "case %s", c.ID)
		require.Positive(t, c.Executions, "case %s", c.ID)

		// Every measurement has the same shape, whatever it came from, so one
		// loop checks them all.
		for key, m := range c.Metrics {
			require.Contains(t, []metrics.Kind{metrics.Counter, metrics.Gauge}, m.Kind, "%s/%s", c.ID, key)
			require.Positive(t, m.Summary.Count, "%s/%s has no summary", c.ID, key)
			require.LessOrEqual(t, m.Summary.Min, m.Summary.P25, "%s/%s", c.ID, key)
			require.LessOrEqual(t, m.Summary.P25, m.Summary.P50, "%s/%s", c.ID, key)
			require.LessOrEqual(t, m.Summary.P50, m.Summary.P75, "%s/%s", c.ID, key)
			require.LessOrEqual(t, m.Summary.P75, m.Summary.P99, "%s/%s", c.ID, key)
			require.LessOrEqual(t, m.Summary.P99, m.Summary.Max, "%s/%s", c.ID, key)
		}

		wall := c.Metrics[metrics.KeyWallNs]
		require.Positive(t, wall.Summary.Max, "case %s", c.ID)
		require.Equal(t, c.Executions, wall.Summary.Count, "case %s", c.ID)

		byID[c.ID] = c
	}

	// Every present ID must be found, and no absent one.
	present := byID["traceid/present"]
	require.Equal(t, 25, present.Executions)
	require.Equal(t, int64(25), present.Matched)

	absent := byID["traceid/absent"]
	require.Equal(t, 25, absent.Executions)
	require.Zero(t, absent.Matched, "an absent ID was found, so the profile is wrong")
	// A bloom miss still reports the bytes read from the bloom filter, and
	// the backend counter observes a read as well.
	require.Positive(t, absent.Metrics[metrics.PrefixResponse+"inspectedBytes"].Total)
	require.Positive(t, absent.Metrics[metrics.KeyBackendReads].Total)

	search := byID["search/nopredicate"]
	require.Positive(t, search.Matched)
	// Keyed by Tempo's own name under its source prefix.
	require.Positive(t, search.Metrics[metrics.PrefixResponse+"inspectedBytes"].Total)

	// The block is read through a counting reader, so I/O must be observed,
	// and per execution rather than only as a case total.
	require.Positive(t, present.Metrics[metrics.KeyBackendReads].Total)
	require.Positive(t, present.Metrics[metrics.KeyBackendBytes].Total)
	require.Positive(t, present.Metrics[metrics.KeyBackendTimeNs].Summary.Count)

	// CPU and allocations are measured per execution too.
	require.Positive(t, present.Metrics[metrics.KeyAllocBytes].Total)
	require.Positive(t, present.Metrics[metrics.KeyCPUNs].Summary.Count)

	// Whatever Tempo emitted to the default registry is picked up without the
	// runner naming any metric, and with a distribution like everything else.
	var processKeys int
	for key, m := range search.Metrics {
		if strings.HasPrefix(key, metrics.PrefixProcess) {
			processKeys++
			require.Equal(t, search.Executions, m.Summary.Count, key)
		}
	}
	require.Positive(t, processKeys)

	// The metrics path reports through a different type, so check it lands
	// under the same keys as search rather than the evaluator's field names.
	rate := byID["metrics/rate"]
	require.Positive(t, rate.Matched, "a metrics query returned no series")
	require.Positive(t, rate.Metrics[metrics.PrefixResponse+"inspectedBytes"].Total)
	require.Positive(t, rate.Metrics[metrics.PrefixResponse+"inspectedSpans"].Total)

	// Tag names shard like the frontend's tag jobs.
	for id, c := range byID {
		if c.API == apiMetadata {
			require.Equal(t, result.Shards, c.Executions, "%s must shard", id)
		}
	}

	// Tag names report bytes through a callback, keyed the way responses are.
	unscoped := byID["metadata/tagnames/none"]
	require.Positive(t, unscoped.Matched, "no tag names were found")
	require.Positive(t, unscoped.Metrics[metrics.PrefixResponse+"inspectedBytes"].Total)

	// A scope with no attributes still costs a read, which is worth measuring.
	require.Positive(t, byID["metadata/tagnames/instrumentation"].Metrics[metrics.PrefixResponse+"inspectedBytes"].Total)
}

func TestRunAttributeIndex(t *testing.T) {
	ctx := context.Background()
	meta, r, bucket := benchtest.Block(t, 300)

	pf, err := parquet.OpenFile(vparquet5.NewBackendReaderAt(ctx, r, vparquet5.DataFileName, meta), int64(meta.Size_))
	require.NoError(t, err)
	var object bytes.Buffer
	_, err = vparquet5.BuildAttributeIndex(pf, meta, &object, vparquet5.AttributeIndexBuildOptions{})
	require.NoError(t, err)
	_, rawW, _, err := local.New(&local.Config{Path: bucket})
	require.NoError(t, err)
	require.NoError(t, backend.NewWriter(rawW).Write(ctx, vparquet5.AttributeIndexFileName, uuid.UUID(meta.BlockID), meta.TenantID, object.Bytes(), nil))

	prof, err := profile.Build(ctx, meta, r, profile.Options{NumTraceIDs: 5, NumAttributes: 100})
	require.NoError(t, err)
	cases := []string{"metadata/tagnames/*", "metadata/*/tagvalues/*"}
	baseline, err := Run(ctx, blockPath(bucket, meta), prof, RunOptions{Cases: cases})
	require.NoError(t, err)
	indexed, err := Run(ctx, blockPath(bucket, meta), prof, RunOptions{Cases: cases, AttributeIndex: true})
	require.NoError(t, err)
	require.True(t, indexed.Options.AttributeIndex)
	require.Len(t, indexed.Cases, len(baseline.Cases))
	for i := range baseline.Cases {
		require.Equal(t, baseline.Cases[i].ID, indexed.Cases[i].ID)
		require.Empty(t, indexed.Cases[i].Error, indexed.Cases[i].ID)
		require.Equal(t, baseline.Cases[i].Matched, indexed.Cases[i].Matched, indexed.Cases[i].ID)
	}
}

// A block reports a tag name once per row group that has it, so the count
// must be of distinct names or it would grow with the number of row groups.
var attributePatterns = []string{"metrics/ranked_*/*/*/*", "metadata/ranked_*/tagvalues/*"}

func TestRunAttributeCases(t *testing.T) {
	ctx := context.Background()
	meta, r, bucket := benchtest.Block(t, 300)

	prof, err := profile.Build(ctx, meta, r, profile.Options{NumTraceIDs: 5, NumAttributes: 100})
	require.NoError(t, err)

	result, err := Run(ctx, blockPath(bucket, meta), prof, RunOptions{Cases: attributePatterns})
	require.NoError(t, err)
	require.Equal(t, attributePatterns, result.Options.Cases)

	cardinality := map[string]uint64{}
	for _, p := range prof.Attributes.Ranked {
		cardinality[p.Scope+"."+p.Name] = p.Cardinality
	}

	groups := map[string]int{}
	for _, c := range result.Cases {
		require.Empty(t, c.Error, "case %s", c.ID)
		require.Equal(t, result.Shards, c.Executions, "case %s must shard", c.ID)

		parts := strings.Split(c.ID, "/")
		// The pick group is the second part, and every attribute fits one.
		require.Contains(t, []string{"ranked_dedicated", "ranked_generic"}, parts[1], c.ID)
		group := parts[0] + "/" + parts[2]
		groups[group]++

		if group == "metadata/tagvalues" {
			// Each shard reports the values it holds, so a value spread over
			// shards is counted in each of them.
			n := cardinality[parts[len(parts)-1]]
			require.Positive(t, n, c.ID)
			require.GreaterOrEqual(t, c.Matched, int64(n), c.ID)
			require.LessOrEqual(t, c.Matched, int64(n)*int64(result.Shards), c.ID)
			require.Positive(t, c.Metrics[metrics.PrefixResponse+"inspectedBytes"].Total, c.ID)
			continue
		}
		require.Contains(t, []string{bandHigh, bandMedium, bandLow}, parts[3], c.ID)
		// rate() returns a series per shard even when nothing matches, so the
		// spans inspected are what show the filter matched.
		require.Positive(t, c.Metrics[metrics.PrefixResponse+"inspectedSpans"].Total, "%s matched nothing", c.ID)
	}

	var ranked int
	for _, p := range pickAttributes(prof.Attributes, rankedAttributesPerGroup, hasValues) {
		ranked += len(bandValues(p))
	}
	require.Positive(t, ranked)
	require.Equal(t, map[string]int{
		"metrics/rate":       ranked,
		"metrics/quantile":   ranked,
		"metadata/tagvalues": len(pickAttributes(prof.Attributes, tagValueAttributesPerGroup, isStringAttribute)),
	}, groups)
}

func TestRunRejectsInvalidCasePattern(t *testing.T) {
	ctx := context.Background()
	meta, r, bucket := benchtest.Block(t, 50)

	prof, err := profile.Build(ctx, meta, r, profile.Options{NumTraceIDs: 5})
	require.NoError(t, err)

	_, err = Run(ctx, blockPath(bucket, meta), prof, RunOptions{Cases: []string{"["}})
	require.ErrorContains(t, err, "invalid case pattern")
}

func TestTagNamesCountDistinctNames(t *testing.T) {
	ctx := context.Background()
	meta, r, bucket := benchtest.Block(t, 300)

	rowGroups, err := benchtest.RowGroupCount(ctx, meta, r)
	require.NoError(t, err)
	require.Greater(t, rowGroups, 1)

	_, raw, err := openLocalBlock(ctx, blockPath(bucket, meta))
	require.NoError(t, err)
	block, err := encoding.OpenBlock(meta, backend.NewReader(raw))
	require.NoError(t, err)

	var calls int
	distinct := map[string]struct{}{}
	require.NoError(t, block.SearchTags(ctx, traceql.AttributeScopeNone,
		func(name string, scope traceql.AttributeScope) {
			calls++
			distinct[scope.String()+"."+name] = struct{}{}
		},
		func(uint64) {},
		common.DefaultSearchOptions(),
	))
	require.Greater(t, calls, len(distinct), "fixture should repeat names across row groups")

	executions := tagNamesExecutions(traceql.AttributeScopeNone, []Shard{{Index: 0, StartPage: 0, TotalPages: rowGroups}}, common.DefaultSearchOptions())
	out, err := executions[0](ctx, block, RunOptions{})
	require.NoError(t, err)
	require.Equal(t, int64(len(distinct)), out.matched)
}

func TestRunRepeatMultipliesExecutions(t *testing.T) {
	ctx := context.Background()
	meta, r, bucket := benchtest.Block(t, 200)

	prof, err := profile.Build(ctx, meta, r, profile.Options{NumTraceIDs: 10})
	require.NoError(t, err)

	result, err := Run(ctx, blockPath(bucket, meta), prof, RunOptions{Repeat: 3})
	require.NoError(t, err)

	for _, c := range result.Cases {
		if c.API != apiTraceByID {
			continue
		}
		require.Equal(t, 30, c.Executions, "case %s", c.ID)
	}
}

// A profile with ranked attributes generates a search per attribute and
// selectivity band, each for a value the profile proves the block holds.
func TestRunGeneratesAttributeCases(t *testing.T) {
	ctx := context.Background()
	meta, r, bucket := benchtest.Block(t, 300)

	prof, err := profile.Build(ctx, meta, r, profile.Options{NumTraceIDs: 10, NumAttributes: 100})
	require.NoError(t, err)

	result, err := Run(ctx, blockPath(bucket, meta), prof, RunOptions{Cases: []string{"search/ranked_*/*/*"}})
	require.NoError(t, err)
	require.Len(t, result.Cases, len(casesOf(slices.Concat(attributeCases(prof), existenceCases(prof)), apiSearch)))

	// The fixture's span attributes take three bands of values: one value per
	// trace or one value across the block. The exists and select cases run too.
	kinds := map[string]bool{}
	for _, c := range result.Cases {
		kinds[strings.Split(c.ID, "/")[2]] = true

		require.Empty(t, c.Error, "case %s", c.ID)
		require.NotEmpty(t, c.Query, "case %s", c.ID)
		require.Equal(t, result.Shards, c.Executions, "case %s", c.ID)
		require.Positive(t, c.Matched, "case %s matched nothing; the profile's values were wrong", c.ID)
	}
	require.Equal(t, map[string]bool{bandHigh: true, bandMedium: true, bandLow: true, "exists": true, "select": true}, kinds)
}

// A profile from another block would make every lookup a miss, which would read
// as a fast run rather than a broken one.
func TestRunRejectsForeignProfile(t *testing.T) {
	ctx := context.Background()
	meta, r, bucket := benchtest.Block(t, 100)

	prof, err := profile.Build(ctx, meta, r, profile.Options{NumTraceIDs: 5})
	require.NoError(t, err)

	other := *prof.Block
	other.BlockID = backend.UUID(uuid.New())
	foreign := *prof
	foreign.Block = &other

	_, err = Run(ctx, blockPath(bucket, meta), &foreign, RunOptions{})
	require.ErrorContains(t, err, "profile is for block")
}

func TestRunSimulatesBackendLatency(t *testing.T) {
	ctx := context.Background()
	meta, r, bucket := benchtest.Block(t, 100)

	prof, err := profile.Build(ctx, meta, r, profile.Options{NumTraceIDs: 5})
	require.NoError(t, err)

	const latency = 2 * time.Millisecond
	result, err := Run(ctx, blockPath(bucket, meta), prof, RunOptions{BackendLatency: latency, BackendBandwidth: 1 << 30})
	require.NoError(t, err)
	require.Equal(t, latency, result.Options.BackendLatency)

	for _, c := range result.Cases {
		require.Empty(t, c.Error, "case %s", c.ID)
		reads, timeNs := c.Metrics[metrics.KeyBackendReads].Total, c.Metrics[metrics.KeyBackendTimeNs].Total
		require.Positive(t, reads, "case %s", c.ID)
		require.GreaterOrEqual(t, timeNs, reads*float64(latency), "case %s", c.ID)
	}
}

func TestRunRejectsAllMode(t *testing.T) {
	ctx := context.Background()
	meta, r, bucket := benchtest.Block(t, 100)

	prof, err := profile.Build(ctx, meta, r, profile.Options{NumTraceIDs: profile.TraceIDsAll})
	require.NoError(t, err)

	_, err = Run(ctx, blockPath(bucket, meta), prof, RunOptions{})
	require.ErrorContains(t, err, "embeds no IDs")
}

func TestResultRoundTrip(t *testing.T) {
	ctx := context.Background()
	meta, r, bucket := benchtest.Block(t, 100)

	prof, err := profile.Build(ctx, meta, r, profile.Options{NumTraceIDs: 5})
	require.NoError(t, err)

	want, err := Run(ctx, blockPath(bucket, meta), prof, RunOptions{})
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, want.Write(&buf))

	got, err := LoadResult(&buf)
	require.NoError(t, err)
	require.Equal(t, want.Options, got.Options)
	require.Len(t, got.Cases, len(want.Cases))
}

func TestShardsForBlock(t *testing.T) {
	meta := func(size uint64, rowGroups uint32) *backend.BlockMeta {
		m := backend.NewBlockMeta("t", uuid.New(), "vParquet5")
		m.Size_, m.TotalRecords = size, rowGroups
		return m
	}

	for _, tc := range []struct {
		name        string
		meta        *backend.BlockMeta
		targetBytes int
		want        []Shard
	}{
		{"block smaller than the target is one shard", meta(50, 4), 100, []Shard{{0, 0, 4}}},
		{"one row group per shard when target-sized", meta(400, 4), 100, []Shard{{0, 0, 1}, {1, 1, 1}, {2, 2, 1}, {3, 3, 1}}},
		{"small row groups grouped up to the target", meta(400, 8), 100, []Shard{{0, 0, 2}, {1, 2, 2}, {2, 4, 2}, {3, 6, 2}}},
		{"last shard overruns when it does not divide, as production's does", meta(500, 5), 200, []Shard{{0, 0, 2}, {1, 2, 2}, {2, 4, 2}}},
		{"row groups larger than the target get one each", meta(1000, 2), 100, []Shard{{0, 0, 1}, {1, 1, 1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := shardsForBlock(tc.meta, tc.targetBytes)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	unsized := backend.NewBlockMeta("t", uuid.New(), "vParquet5")
	unsized.TotalRecords = 4
	_, err := shardsForBlock(unsized, DefaultTargetBytesPerRequest)
	require.ErrorContains(t, err, "cannot size a shard")
}

// byAPI returns the one case for an API, failing if there is not exactly one.
func byAPI(t *testing.T, result *Result, api string) CaseResult {
	t.Helper()
	var found []CaseResult
	for _, c := range result.Cases {
		if c.API == api {
			found = append(found, c)
		}
	}
	require.Len(t, found, 1, "expected one %s case", api)
	return found[0]
}

func TestRunAllAttributeIndexModes(t *testing.T) {
	ctx := context.Background()
	meta, r, bucket := benchtest.Block(t, 200)
	dir := blockPath(bucket, meta)

	prof, err := profile.Build(ctx, meta, r, profile.Options{NumTraceIDs: 10})
	require.NoError(t, err)

	base, err := Run(ctx, dir, prof, RunOptions{})
	require.NoError(t, err)

	dataPath := filepath.Join(dir, vparquet5.DataFileName)
	f, err := os.Open(dataPath)
	require.NoError(t, err)
	defer f.Close()
	stat, err := f.Stat()
	require.NoError(t, err)
	pf, err := parquet.OpenFile(f, stat.Size())
	require.NoError(t, err)

	for _, mode := range []vparquet5.AttributeIndexMode{
		vparquet5.AttributeIndexModeOwnerMajor,
		vparquet5.AttributeIndexModeRGBitset,
		vparquet5.AttributeIndexModeInverted,
	} {
		t.Run(string(mode), func(t *testing.T) {
			sidecar := "attribute." + string(mode) + ".index"
			out, err := os.Create(filepath.Join(dir, sidecar))
			require.NoError(t, err)
			_, err = vparquet5.BuildAttributeIndexByMode(pf, meta, out, mode, 0, [32]byte{})
			require.NoError(t, err)
			require.NoError(t, out.Close())

			got, err := Run(ctx, dir, prof, RunOptions{AttributeIndexFile: sidecar})
			require.NoError(t, err)
			require.Len(t, got.Cases, len(base.Cases))
			for i := range base.Cases {
				require.Empty(t, got.Cases[i].Error, "case %s", got.Cases[i].ID)
				require.Equal(t, base.Cases[i].Matched, got.Cases[i].Matched, "matched mismatch on case %s", base.Cases[i].ID)
			}
		})
	}
}
