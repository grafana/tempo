package store

import (
	"encoding/binary"
	"errors"
	"math/rand"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// edgeChecker counts callbacks and checks the edges they receive. Client and
// server halves carry the key name, so an edge mixed up with another, or
// recycled while still in use, fails the check. Callbacks for different
// shards run concurrently, so it only uses atomics.
type edgeChecker struct {
	completed atomic.Int64
	expired   atomic.Int64
	bad       atomic.Int64
}

func (c *edgeChecker) onComplete(e *Edge) {
	c.completed.Add(1)
	client, okClient := strings.CutPrefix(e.ClientService, "client-")
	server, okServer := strings.CutPrefix(e.ServerService, "server-")
	if !okClient || !okServer || client != server {
		c.bad.Add(1)
	}
}

func (c *edgeChecker) onExpire(e *Edge) {
	c.expired.Add(1)
	// A pending edge has exactly one half.
	if (e.ClientService == "") == (e.ServerService == "") {
		c.bad.Add(1)
	}
}

func clientUpdate(name string) Callback {
	return func(e *Edge) { e.ClientService = "client-" + name }
}

func serverUpdate(name string) Callback {
	return func(e *Edge) { e.ServerService = "server-" + name }
}

func testEdgeNames(prefix string, n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = prefix + strconv.Itoa(i)
	}
	return names
}

// splitShuffled splits names into parts disjoint shares, each in its own
// random order.
func splitShuffled(names []string, parts int, seed int64) [][]string {
	shares := make([][]string, parts)
	for i, name := range names {
		shares[i%parts] = append(shares[i%parts], name)
	}
	for i, share := range shares {
		r := rand.New(rand.NewSource(seed + int64(i)))
		r.Shuffle(len(share), func(a, b int) { share[a], share[b] = share[b], share[a] })
	}
	return shares
}

// runTogether runs fns on their own goroutines, released at once, and waits
// for them.
func runTogether(fns ...func()) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Go(func() {
			<-start
			fn()
		})
	}
	close(start)
	wg.Wait()
}

// upsertAll returns a func that upserts one side of each named edge.
func upsertAll(t *testing.T, s testStore, names []string, side Side) func() {
	update := clientUpdate
	if side == Server {
		update = serverUpdate
	}
	return func() {
		for _, name := range names {
			_, err := upsertTestEdge(s, name, side, update(name))
			assert.NoError(t, err)
		}
	}
}

func requireEmptySharded(t *testing.T, s *Sharded) {
	t.Helper()
	require.Equal(t, 0, s.len())
	require.Equal(t, int64(0), s.items.Load(), "the max_items count must match the edges left in the store")
}

func TestSharded_concurrentHalvesPairAcrossGoroutines(t *testing.T) {
	const (
		edges   = 20_000
		workers = 4 // per side
	)

	var c edgeChecker
	s := NewSharded(time.Hour, edges, c.onComplete, c.onExpire, newTestCounter())

	names := testEdgeNames("key-", edges)
	var fns []func()
	for _, share := range splitShuffled(names, workers, 1) {
		fns = append(fns, upsertAll(t, s, share, Client))
	}
	for _, share := range splitShuffled(names, workers, 100) {
		fns = append(fns, upsertAll(t, s, share, Server))
	}
	runTogether(fns...)

	assert.Equal(t, int64(edges), c.completed.Load())
	assert.Equal(t, int64(0), c.expired.Load())
	assert.Equal(t, int64(0), c.bad.Load())
	requireEmptySharded(t, s)
}

func TestSharded_concurrentExpireAndUpsert(t *testing.T) {
	const (
		edges   = 20_000
		workers = 4 // per side
	)

	var c edgeChecker
	// Every pending edge is already expired, so Expire races every pairing.
	s := NewSharded(-time.Second, 2*edges, c.onComplete, c.onExpire, newTestCounter())

	names := testEdgeNames("key-", edges)
	var pushers []func()
	for _, share := range splitShuffled(names, workers, 1) {
		pushers = append(pushers, upsertAll(t, s, share, Client))
	}
	for _, share := range splitShuffled(names, workers, 100) {
		pushers = append(pushers, upsertAll(t, s, share, Server))
	}

	stop := make(chan struct{})
	expireUntilStopped := func() {
		for {
			select {
			case <-stop:
				return
			default:
				s.Expire()
			}
		}
	}
	runTogether(expireUntilStopped, expireUntilStopped, func() {
		defer close(stop)
		runTogether(pushers...)
	})
	s.Expire()

	// Every upsert either completes an edge with its counterpart or leaves a
	// half that later expires, exactly once.
	assert.Equal(t, int64(2*edges), 2*c.completed.Load()+c.expired.Load())
	assert.Equal(t, int64(0), c.bad.Load())
	requireEmptySharded(t, s)
}

// requireCountersMatch checks that the shared max_items counts equal what the
// shards hold.
func requireCountersMatch(t *testing.T, s *Sharded) {
	t.Helper()
	var edges, droppedSides int
	for _, shard := range s.shards {
		shard.mtx.Lock()
		edges += len(shard.m)
		droppedSides += len(shard.d)
		shard.mtx.Unlock()
	}
	require.Equal(t, int64(edges), s.items.Load(), "pending edges")
	require.Equal(t, int64(droppedSides), s.droppedSides.Load(), "dropped span sides")
}

func TestSharded_countersMatchContents(t *testing.T) {
	const maxItems = 4
	var c edgeChecker
	s := NewSharded(time.Hour, maxItems, c.onComplete, c.onExpire, newTestCounter())

	// Edges that complete on their first update, as database client spans
	// do, never take a slot.
	for _, name := range testEdgeNames("db-", 100) {
		isNew, err := upsertTestEdge(s, name, Client, func(e *Edge) {
			e.ClientService = "client-" + name
			e.ServerService = "server-" + name
		})
		require.NoError(t, err)
		require.True(t, isNew)
	}
	require.Equal(t, int64(100), c.completed.Load())
	requireCountersMatch(t, s)

	// Refreshing a dropped side does not take another slot.
	for range 50 {
		addDroppedTestSpanSide(s, "refreshed", Client)
	}
	require.Equal(t, int64(1), s.droppedSides.Load())
	requireCountersMatch(t, s)

	// A dropped side on the same side as a pending edge leaves the edge.
	_, err := upsertTestEdge(s, "pending", Client, clientUpdate("pending"))
	require.NoError(t, err)
	require.False(t, addDroppedTestSpanSide(s, "pending", Client))
	require.Equal(t, int64(1), s.items.Load())
	requireCountersMatch(t, s)

	// A dropped side on the other side removes the pending edge.
	require.True(t, addDroppedTestSpanSide(s, "pending", Server))
	require.Equal(t, int64(0), s.items.Load())
	requireCountersMatch(t, s)

	// The cap still admits exactly maxItems pending edges.
	for _, name := range testEdgeNames("fill-", maxItems) {
		_, err := upsertTestEdge(s, name, Client, clientUpdate(name))
		require.NoError(t, err)
	}
	_, err = upsertTestEdge(s, "one-too-many", Client, clientUpdate("one-too-many"))
	require.ErrorIs(t, err, ErrTooManyItems)
	requireCountersMatch(t, s)
}

func TestSharded_concurrentMaxItems(t *testing.T) {
	const (
		maxItems = 1_000
		attempts = 10_000
		workers  = 16
	)

	var c edgeChecker
	s := NewSharded(time.Hour, maxItems, c.onComplete, c.onExpire, newTestCounter())

	// fill inserts client halves concurrently and returns the names accepted.
	fill := func(names []string) (accepted []string, rejected int) {
		var mtx sync.Mutex
		var fns []func()
		for _, share := range splitShuffled(names, workers, 1) {
			fns = append(fns, func() {
				for _, name := range share {
					_, err := upsertTestEdge(s, name, Client, clientUpdate(name))
					mtx.Lock()
					switch {
					case err == nil:
						accepted = append(accepted, name)
					case errors.Is(err, ErrTooManyItems):
						rejected++
					default:
						t.Errorf("unexpected error: %v", err)
					}
					mtx.Unlock()
				}
			})
		}
		runTogether(fns...)
		return accepted, rejected
	}

	accepted, rejected := fill(testEdgeNames("key-", attempts))
	require.Len(t, accepted, maxItems, "the cap applies across all shards")
	require.Equal(t, attempts-maxItems, rejected)
	require.Equal(t, maxItems, s.len())
	require.Equal(t, int64(maxItems), s.items.Load())

	// Completing the accepted edges while new ones arrive must free exactly
	// their slots: the count stays exact under concurrency.
	var completers []func()
	for _, share := range splitShuffled(accepted, workers, 100) {
		completers = append(completers, upsertAll(t, s, share, Server))
	}
	var refilled []string
	runTogether(func() { runTogether(completers...) }, func() {
		refilled, _ = fill(testEdgeNames("refill-", attempts))
	})
	// Some refills may have been rejected while the store was still full.
	assert.Equal(t, int64(maxItems), c.completed.Load())
	assert.LessOrEqual(t, len(refilled), maxItems)
	assert.Equal(t, len(refilled), s.len())
	assert.Equal(t, int64(len(refilled)), s.items.Load())

	more, _ := fill(testEdgeNames("key-", attempts))
	assert.Len(t, more, maxItems-len(refilled), "freed slots are reusable")
	assert.Equal(t, int64(0), c.bad.Load())
}

func TestSharded_expiryReleasesMaxItems(t *testing.T) {
	const maxItems = 1_000

	var c edgeChecker
	s := NewSharded(-time.Second, maxItems, c.onComplete, c.onExpire, newTestCounter())
	for _, name := range testEdgeNames("key-", maxItems) {
		_, err := upsertTestEdge(s, name, Client, clientUpdate(name))
		require.NoError(t, err)
	}
	_, err := upsertTestEdge(s, "one-too-many", Client, clientUpdate("one-too-many"))
	require.ErrorIs(t, err, ErrTooManyItems)

	s.Expire()

	assert.Equal(t, int64(maxItems), c.expired.Load(), "Expire covers every shard")
	requireEmptySharded(t, s)
	_, err = upsertTestEdge(s, "one-too-many", Client, clientUpdate("one-too-many"))
	assert.NoError(t, err)
}

func TestSharded_concurrentDroppedSpanSidesMaxItems(t *testing.T) {
	const (
		maxItems = 1_000
		attempts = 10_000
		workers  = 16
	)

	overflow := prometheus.NewCounter(prometheus.CounterOpts{Name: "test_overflow_total", Help: "test"})
	s := NewSharded(time.Hour, maxItems, noopCallback, noopCallback, overflow)

	names := testEdgeNames("key-", attempts)
	var fns []func()
	for _, share := range splitShuffled(names, workers, 1) {
		fns = append(fns, func() {
			for _, name := range share {
				addDroppedTestSpanSide(s, name, Server)
			}
		})
	}
	runTogether(fns...)

	recorded := 0
	for _, name := range names {
		if hasDroppedTestSpanSide(s, name, Server) {
			recorded++
		}
	}
	assert.Equal(t, maxItems, recorded)
	assert.Equal(t, float64(attempts-maxItems), testutil.ToFloat64(overflow))
	assert.Equal(t, int64(maxItems), s.droppedSides.Load())
}

func TestSharded_droppedSideCapReleasedOnExpire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		overflow := prometheus.NewCounter(prometheus.CounterOpts{Name: "test_overflow_total", Help: "test"})
		s := NewSharded(time.Second, 2, noopCallback, noopCallback, overflow)

		addDroppedTestSpanSide(s, "k1", Client)
		addDroppedTestSpanSide(s, "k2", Client)
		require.Equal(t, int64(2), s.droppedSides.Load())

		time.Sleep(2 * time.Second)
		s.Expire()
		require.Equal(t, int64(0), s.droppedSides.Load())

		// The expired sides free their slots for new ones.
		addDroppedTestSpanSide(s, "k3", Client)
		addDroppedTestSpanSide(s, "k4", Client)
		assert.True(t, hasDroppedTestSpanSide(s, "k3", Client))
		assert.True(t, hasDroppedTestSpanSide(s, "k4", Client))
		assert.Equal(t, 0.0, testutil.ToFloat64(overflow))
	})
}

func TestSharded_concurrentDroppedSpanSideMatching(t *testing.T) {
	const (
		edges   = 20_000
		workers = 4 // per side
	)

	var c edgeChecker
	s := NewSharded(time.Hour, edges, c.onComplete, c.onExpire, newTestCounter())

	var errDropped, counterpartDropped atomic.Int64
	names := testEdgeNames("key-", edges)
	var fns []func()
	for _, share := range splitShuffled(names, workers, 1) {
		fns = append(fns, func() {
			for _, name := range share {
				_, err := upsertTestEdge(s, name, Client, clientUpdate(name))
				switch {
				case errors.Is(err, ErrDroppedSpanSide):
					errDropped.Add(1)
				case err != nil:
					t.Errorf("unexpected error: %v", err)
				}
			}
		})
	}
	for _, share := range splitShuffled(names, workers, 100) {
		fns = append(fns, func() {
			for _, name := range share {
				if addDroppedTestSpanSide(s, name, Server) {
					counterpartDropped.Add(1)
				}
			}
		})
	}
	runTogether(fns...)

	// For each edge, either the dropped side was recorded first and the client
	// half is rejected, or the client half was buffered first and is removed
	// when its dropped counterpart arrives. Never both, never neither.
	assert.Equal(t, int64(edges), errDropped.Load()+counterpartDropped.Load())
	assert.Equal(t, int64(0), c.completed.Load())
	assert.Equal(t, int64(0), c.expired.Load())
	for _, name := range names {
		require.True(t, hasDroppedTestSpanSide(s, name, Server))
	}
	requireEmptySharded(t, s)
}

func TestSharded_idShapesPair(t *testing.T) {
	ids := func(n int, first byte) []byte {
		id := make([]byte, n)
		for i := range id {
			id[i] = first + byte(i)
		}
		return id
	}
	tests := []struct {
		name            string
		traceID, spanID []byte
	}{
		{"valid", ids(maxTraceIDLen, 1), ids(maxSpanIDLen, 100)},
		{"short trace ID", ids(8, 1), ids(maxSpanIDLen, 100)},
		{"root", ids(maxTraceIDLen, 1), nil},
		{"oversized", ids(maxTraceIDLen+1, 1), ids(maxSpanIDLen+1, 100)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c edgeChecker
			s := NewSharded(time.Hour, 10, c.onComplete, c.onExpire, newTestCounter())

			isNew, err := s.UpsertEdgeFromBytes(tt.traceID, tt.spanID, Client, clientUpdate(tt.name))
			require.NoError(t, err)
			require.True(t, isNew)
			isNew, err = s.UpsertEdgeFromBytes(tt.traceID, tt.spanID, Server, serverUpdate(tt.name))
			require.NoError(t, err)
			require.False(t, isNew)
			assert.Equal(t, int64(1), c.completed.Load())
			assert.Equal(t, int64(0), c.bad.Load())
			requireEmptySharded(t, s)

			// A dropped side is found by the other half's IDs too.
			require.False(t, s.AddDroppedSpanSideFromBytes(tt.traceID, tt.spanID, Server))
			_, err = s.UpsertEdgeFromBytes(tt.traceID, tt.spanID, Client, clientUpdate(tt.name))
			require.ErrorIs(t, err, ErrDroppedSpanSide)
			require.True(t, s.HasDroppedSpanSideFromBytes(tt.traceID, tt.spanID, Server))
		})
	}
}

func TestSharded_shardForSpreadsKeys(t *testing.T) {
	s := NewSharded(time.Hour, 1, noopCallback, noopCallback, newTestCounter())
	// Fallback keys hash with a random seed. At 128 keys per shard, a shard
	// falls outside the ±50% band in about 1 run in a million.
	const keys = 128 * defaultShards

	check := func(t *testing.T, ids func(i int) (traceID, spanID []byte)) {
		counts := make(map[*Store]int)
		for i := 0; i < keys; i++ {
			key := edgeKeyFromBytes(ids(i))
			counts[s.shardFor(&key)]++
		}
		require.Len(t, counts, defaultShards)
		for _, n := range counts {
			assert.InDelta(t, keys/defaultShards, n, keys/defaultShards/2)
		}
	}

	t.Run("64-bit trace IDs", func(t *testing.T) {
		// Zero-padded to 16 bytes, varying only in the low word.
		check(t, func(i int) ([]byte, []byte) {
			traceID := make([]byte, maxTraceIDLen)
			binary.BigEndian.PutUint64(traceID[8:], uint64(i))
			return traceID, []byte{0, 0, 0, 0, 0, 0, 0, 1}
		})
	})
	t.Run("span IDs within one trace", func(t *testing.T) {
		check(t, func(i int) ([]byte, []byte) {
			traceID := make([]byte, maxTraceIDLen)
			binary.BigEndian.PutUint64(traceID[8:], 42)
			spanID := make([]byte, maxSpanIDLen)
			binary.BigEndian.PutUint64(spanID, uint64(i))
			return traceID, spanID
		})
	})
	t.Run("root spans", func(t *testing.T) {
		check(t, func(i int) ([]byte, []byte) {
			traceID, _ := testEdgeIDs("root-" + strconv.Itoa(i))
			return traceID, nil
		})
	})
	t.Run("oversized IDs", func(t *testing.T) {
		// Trace IDs one byte too long for the fixed-size key, varying only in
		// their last eight bytes.
		ids := func(i int) ([]byte, []byte) {
			traceID := make([]byte, maxTraceIDLen+1)
			binary.BigEndian.PutUint64(traceID[len(traceID)-8:], uint64(i))
			return traceID, []byte{0, 0, 0, 0, 0, 0, 0, 1}
		}
		key := edgeKeyFromBytes(ids(0))
		require.NotEmpty(t, key.fallback, "keys must take the fallback path")
		check(t, ids)
	})
}

func TestNewSharded_shardCount(t *testing.T) {
	// The other tests derive their expectations from defaultShards, so they
	// would still pass with a single shard.
	require.Len(t, NewSharded(time.Hour, 1, noopCallback, noopCallback, newTestCounter()).shards, 32)

	// The count rounds up to a power of two, and shardFor reaches every shard.
	for _, tc := range []struct{ shards, want int }{{1, 1}, {3, 4}, {5, 8}, {32, 32}} {
		s := newSharded(tc.shards, time.Hour, 1, noopCallback, noopCallback, newTestCounter())
		require.Len(t, s.shards, tc.want, "newSharded(%d)", tc.shards)

		reached := make(map[*Store]bool)
		for i := 0; i < 64*tc.want; i++ {
			key := edgeKeyFromBytes(testEdgeIDs(strconv.Itoa(i)))
			reached[s.shardFor(&key)] = true
		}
		assert.Len(t, reached, tc.want, "shards reached by newSharded(%d)", tc.shards)
	}
}

func BenchmarkShardedUpsertEdge(b *testing.B) {
	s := NewSharded(10*time.Millisecond, 1, noopCallback, noopCallback, newTestCounter())
	traceID := []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
	spanID := []byte{0xa1, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6, 0xa7, 0xa8}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.UpsertEdgeFromBytes(traceID, spanID, Client, benchmarkUpdateClientEdge); err != nil {
			b.Fatal(err)
		}
		if _, err := s.UpsertEdgeFromBytes(traceID, spanID, Server, benchmarkUpdateServerEdge); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkUpsertEdgeParallel measures a Store and a Sharded store alone, with
// callbacks that do no work. Each operation upserts the client half of one
// edge and the server half of the previous one, so with more than one
// goroutine the two halves of an edge usually come from different goroutines.
func BenchmarkUpsertEdgeParallel(b *testing.B) {
	stores := []struct {
		name string
		new  func() testStore
	}{
		{"store", func() testStore {
			return NewStore(time.Hour, 1_000_000, noopCallback, noopCallback, newTestCounter())
		}},
		{"sharded", func() testStore {
			return NewSharded(time.Hour, 1_000_000, noopCallback, noopCallback, newTestCounter())
		}},
	}
	for _, st := range stores {
		for _, goroutines := range []int{1, 4, 16} {
			b.Run(st.name+"/goroutines="+strconv.Itoa(goroutines), func(b *testing.B) {
				s := st.new()

				b.ReportAllocs()
				b.ResetTimer()

				var next atomic.Int64
				var wg sync.WaitGroup
				for range goroutines {
					wg.Go(func() {
						var traceID [maxTraceIDLen]byte
						spanID := []byte{0xa1, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6, 0xa7, 0xa8}
						for {
							i := next.Add(1)
							if i > int64(b.N) {
								return
							}
							binary.BigEndian.PutUint64(traceID[8:], uint64(i))
							if _, err := s.UpsertEdgeFromBytes(traceID[:], spanID, Client, benchmarkUpdateClientEdge); err != nil {
								b.Error(err)
								return
							}
							binary.BigEndian.PutUint64(traceID[8:], uint64(i-1))
							if _, err := s.UpsertEdgeFromBytes(traceID[:], spanID, Server, benchmarkUpdateServerEdge); err != nil {
								b.Error(err)
								return
							}
						}
					})
				}
				wg.Wait()

				b.ReportMetric(float64(2*b.N)/b.Elapsed().Seconds(), "upserts/s")
			})
		}
	}
}
