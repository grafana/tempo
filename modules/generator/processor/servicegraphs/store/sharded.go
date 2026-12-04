package store

import (
	"encoding/binary"
	"hash/maphash"
	"math/bits"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// defaultShards is the number of Stores a Sharded store spreads edges across.
// A Store runs its callbacks under its lock, so a push that waits on the
// registry still holds its shard: up to every ingest worker can hold one at
// once, whatever GOMAXPROCS is. Twice the default ingest concurrency keeps
// pushes from often waiting on each other, while the fixed cost per tenant
// stays a few tens of kilobytes. In benchmarks, fewer shards gave up much of
// the gain and more gained little.
const defaultShards = 32

// Sharded spreads edges across independent Stores by trace and span ID, so a
// tenant's pushes do not all wait on one lock. Both halves of an edge carry the
// same IDs, so they always reach the same Store. maxItems caps the pending
// edges, and separately the dropped span sides, across all shards together.
type Sharded struct {
	shards []*Store
	// shift keeps the top log2(len(shards)) bits of an ID hash.
	shift uint
	seed  maphash.Seed

	items        atomic.Int64
	droppedSides atomic.Int64
}

// NewSharded creates a Sharded store. The arguments mean the same as for
// NewStore.
func NewSharded(ttl time.Duration, maxItems int, onComplete, onExpire Callback, droppedSpanSideOverflowCounter prometheus.Counter) *Sharded {
	return newSharded(defaultShards, ttl, maxItems, onComplete, onExpire, droppedSpanSideOverflowCounter)
}

// newSharded creates a Sharded store with at least the given number of
// shards, rounded up to a power of two.
func newSharded(shards int, ttl time.Duration, maxItems int, onComplete, onExpire Callback, droppedSpanSideOverflowCounter prometheus.Counter) *Sharded {
	n, shift := 1, uint(64)
	for n < shards {
		n <<= 1
		shift--
	}

	s := &Sharded{
		shards: make([]*Store, n),
		shift:  shift,
		seed:   maphash.MakeSeed(),
	}
	for i := range s.shards {
		s.shards[i] = newStore(ttl, maxItems, onComplete, onExpire, droppedSpanSideOverflowCounter, &s.items, &s.droppedSides)
	}
	return s
}

// shardFor returns the Store that owns key. Equal keys always pick the same
// Store, so both halves of an edge, and its dropped sides, meet there.
func (s *Sharded) shardFor(key *edgeKey) *Store {
	var h uint64
	if key.fallback != "" {
		h = maphash.String(s.seed, key.fallback)
	} else {
		// The rotations keep IDs whose 8-byte words repeat, or are zero, from
		// cancelling out. Span IDs differ between the edges of one trace, so
		// they are mixed in too.
		h = binary.LittleEndian.Uint64(key.traceID[:8])
		h ^= bits.RotateLeft64(binary.LittleEndian.Uint64(key.traceID[8:]), 21)
		h ^= bits.RotateLeft64(binary.LittleEndian.Uint64(key.spanID[:]), 42)
	}
	// Fibonacci hashing: the multiply carries every bit of h into the top
	// bits, which pick the shard. A shift of 64 picks shard 0.
	return s.shards[(h*0x9e3779b97f4a7c15)>>s.shift]
}

// UpsertEdgeFromBytes is Store.UpsertEdgeFromBytes on the edge's shard.
func (s *Sharded) UpsertEdgeFromBytes(traceID, spanID []byte, side Side, update Callback) (isNew bool, err error) {
	key := edgeKeyFromBytes(traceID, spanID)
	return s.shardFor(&key).upsertEdge(key, side, update)
}

// AddDroppedSpanSideFromBytes is Store.AddDroppedSpanSideFromBytes on the
// edge's shard.
func (s *Sharded) AddDroppedSpanSideFromBytes(traceID, spanID []byte, side Side) bool {
	key := edgeKeyFromBytes(traceID, spanID)
	return s.shardFor(&key).addDroppedSpanSide(key, side)
}

// HasDroppedSpanSideFromBytes is Store.HasDroppedSpanSideFromBytes on the
// edge's shard.
func (s *Sharded) HasDroppedSpanSideFromBytes(traceID, spanID []byte, side Side) bool {
	key := edgeKeyFromBytes(traceID, spanID)
	return s.shardFor(&key).hasDroppedSpanSide(key, side)
}

// Expire evicts all expired items, one shard at a time. A shard's sweep holds
// only that shard's lock, so pushes to the other shards continue.
func (s *Sharded) Expire() {
	for _, shard := range s.shards {
		shard.Expire()
	}
}

func (s *Sharded) len() int {
	n := 0
	for _, shard := range s.shards {
		n += shard.len()
	}
	return n
}
