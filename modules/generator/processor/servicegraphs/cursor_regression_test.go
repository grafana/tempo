package servicegraphs

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/modules/generator/registry"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	tracev1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
)

// Enabling all-span matching must not reinterpret a tenant's existing edge
// budget as a much smaller span budget, even for an already complete pair.
func TestRelaxedCapacityIndependentOfMaxItems(t *testing.T) {
	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)
	cfg.EnableServiceGraphEdgeStorage = true
	cfg.MaxItems = 1
	cfg.Workers = 0
	p, err := New(cfg, "independent-span-budget", registry.NewTestRegistry(), log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	t.Cleanup(func() { p.Shutdown(context.Background()) })
	require.NoError(t, p.(*Processor).consume([]*tracev1.ResourceSpans{
		makeServiceGraphBatch("A", tracev1.Span_SPAN_KIND_CLIENT, []byte{1}, []byte{1}, nil),
		makeServiceGraphBatch("B", tracev1.Span_SPAN_KIND_SERVER, []byte{1}, []byte{2}, []byte{1}),
	}))
}

// A stop before the wait deadline is not evidence that a remote endpoint is
// uninstrumented. It must not manufacture virtual/peer edges for pending spans.
func TestRelaxedShutdownDoesNotForceVirtualEdges(t *testing.T) {
	for _, kind := range []tracev1.Span_SpanKind{tracev1.Span_SPAN_KIND_CLIENT, tracev1.Span_SPAN_KIND_PRODUCER, tracev1.Span_SPAN_KIND_SERVER, tracev1.Span_SPAN_KIND_CONSUMER} {
		t.Run(kind.String(), func(t *testing.T) {
			cfg := Config{}
			cfg.RegisterFlagsAndApplyDefaults("", nil)
			cfg.EnableServiceGraphEdgeStorage = true
			cfg.Workers = 0
			cfg.Wait = time.Hour
			metrics := registry.NewTestRegistry()
			p, err := New(cfg, "shutdown-no-virtual", metrics, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
			require.NoError(t, err)
			p.PushSpans(context.Background(), &tempopb.PushSpansRequest{Batches: []*tracev1.ResourceSpans{
				makeServiceGraphBatch("A", kind, []byte{1}, []byte{1}, nil, tempopb.MakeKeyValueStringPtr("peer.service", "B")),
			}})
			p.Shutdown(context.Background())
			require.Empty(t, metrics.String(), "shutdown must not advance matching deadlines")
		})
	}
}

// The span budget remains bounded independently of the strict-mode edge budget;
// only a genuinely expired matching window frees capacity for new identities.
func TestRelaxedSpanBudget(t *testing.T) {
	for _, maxSpans := range []int{1, 3} {
		t.Run(fmt.Sprint(maxSpans), func(t *testing.T) {
			cfg := Config{}
			cfg.RegisterFlagsAndApplyDefaults("", nil)
			cfg.EnableServiceGraphEdgeStorage = true
			cfg.MaxSpans = maxSpans
			cfg.MaxItems = 1
			cfg.Workers = 0
			p, err := New(cfg, "explicit-span-budget", registry.NewTestRegistry(), log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
			require.NoError(t, err)
			t.Cleanup(func() { p.Shutdown(context.Background()) })
			add := func(id byte) error {
				return p.(*Processor).consume([]*tracev1.ResourceSpans{makeServiceGraphBatch("A", tracev1.Span_SPAN_KIND_INTERNAL, []byte{1}, []byte{id}, nil)})
			}
			for i := 1; i <= maxSpans; i++ {
				require.NoError(t, add(byte(i)))
			}
			require.NoError(t, add(1), "duplicates do not use additional capacity")
			require.Error(t, add(byte(maxSpans+1)), "the span limit must still enforce a memory bound")
			p.(*Processor).relaxedStore.Expire(time.Now().Add(2 * cfg.Wait))
			require.NoError(t, add(byte(maxSpans+1)), "expiry frees capacity")
		})
	}
}

func TestRelaxedInvalidMaxSpans(t *testing.T) {
	for _, maxSpans := range []int{0, -1} {
		t.Run(fmt.Sprint(maxSpans), func(t *testing.T) {
			cfg := Config{}
			cfg.RegisterFlagsAndApplyDefaults("", nil)
			cfg.EnableServiceGraphEdgeStorage = true
			cfg.MaxSpans = maxSpans
			require.ErrorContains(t, cfg.Validate(), "max_spans must be greater than zero")
			cfg.EnableServiceGraphEdgeStorage = false
			require.NoError(t, cfg.Validate(), "strict matching does not use a span cache")
		})
	}
}
