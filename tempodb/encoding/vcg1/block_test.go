package vcg1

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

// Queries on a real block, skipped unless CG_BLOCK_DIR names a vCG1 block directory
// (<root>/<tenant>/<uuid> with meta.json and block.cg). For profiling:
//
//	CG_BLOCK_DIR=... CG_QUERY='{ span.node = "2" }' CG_METRICS=1 go test -run TestBlockQuery -cpuprofile cpu.out
func TestBlockQuery(t *testing.T) {
	dir := os.Getenv("CG_BLOCK_DIR")
	if dir == "" {
		t.Skip("CG_BLOCK_DIR not set")
	}
	ctx := context.Background()
	tenant := filepath.Base(filepath.Dir(dir))
	raw, _, _, err := local.New(&local.Config{Path: filepath.Dir(filepath.Dir(dir))})
	require.NoError(t, err)
	r := backend.NewReader(raw)
	meta, err := r.BlockMeta(ctx, uuid.MustParse(filepath.Base(dir)), tenant)
	require.NoError(t, err)
	query := os.Getenv("CG_QUERY")
	if query == "" {
		query = `{ span.node = "2" }`
	}
	opts := common.DefaultSearchOptions()
	opts.StartPage, opts.TotalPages = atoi(os.Getenv("CG_START_PAGE")), atoi(os.Getenv("CG_PAGES"))
	blk, err := Encoding{}.OpenBlock(meta, r)
	require.NoError(t, err)
	fetcher := traceql.NewSpansetFetcherWrapperBoth(
		func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return blk.Fetch(ctx, req, opts)
		},
		func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
			return blk.FetchSpans(ctx, req, opts)
		})
	for range max(1, atoi(os.Getenv("CG_ITERS"))) {
		t0 := time.Now()
		if os.Getenv("CG_METRICS") != "" {
			step := uint64(5 * time.Minute)
			start, end, step := traceql.TrimToBlockOverlap(&tempopb.QueryRangeRequest{Query: query, End: math.MaxInt64, Step: step}, meta.StartTime, meta.EndTime)
			req := &tempopb.QueryRangeRequest{Query: query, Start: start, End: end, Step: step}
			eval, err := traceql.NewEngine().CompileMetricsQueryRange(req)
			require.NoError(t, err)
			require.NoError(t, eval.Do(ctx, fetcher, uint64(meta.StartTime.UnixNano()), uint64(meta.EndTime.UnixNano()), 0))
			t.Logf("%s: %d series, %d spans, %v", query, len(eval.Results()), eval.Metrics().SpansTotal, time.Since(t0))
			continue
		}
		resp, err := traceql.NewEngine().ExecuteSearch(ctx, &tempopb.SearchRequest{Query: query, SpansPerSpanSet: 1_000_000}, fetcher)
		require.NoError(t, err)
		t.Logf("%s: %d traces, %d bytes, %v", query, len(resp.Traces), resp.Metrics.InspectedBytes, time.Since(t0))
	}
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
	}
	return n
}
