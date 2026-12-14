package store

import (
	"hash/maphash"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// defaultShards is the number of Stores a Sharded store spreads edges across.
// It was picked with BenchmarkServiceGraphsPushSpansParallel: fewer shards gave
// up part of the throughput gain, and more shards added little. Together the
// shards cost about 15 KB per tenant.
const defaultShards = 32

// Sharded spreads edges across independent Stores by trace and span ID, so a
// tenant's pushes do not all wait on one lock. Both halves of an edge carry the
// same IDs, so they always reach the same Store. maxItems caps the pending
// edges, and separately the dropped span sides, across all shards together.
type Sharded struct {
	shards []*Store
	seed   maphash.Seed

	items        atomic.Int64
	droppedSides atomic.Int64
}

// NewSharded creates a Sharded store. The arguments mean the same as for
// NewStore.
func NewSharded(ttl time.Duration, maxItems int, onComplete, onExpire Callback, droppedSpanSideOverflowCounter prometheus.Counter) *Sharded {
	s := &Sharded{
		shards: make([]*Store, defaultShards),
		seed:   maphash.MakeSeed(),
	}
	for i := range s.shards {
		s.shards[i] = newStore(ttl, maxItems, onComplete, onExpire, droppedSpanSideOverflowCounter, &s.items, &s.droppedSides)
	}
	return s
}

// shardIDs is the part of an edgeKey that picks its shard. It holds no
// pointers, so maphash hashes it as plain memory. Hashing the whole key is
// several times slower, because its fallback string makes maphash hash it
// field by field.
type shardIDs struct {
	traceID [maxTraceIDLen]byte
	spanID  [maxSpanIDLen]byte
}

// shardFor returns the Store that owns key. Equal keys always pick the same
// Store, so both halves of an edge, and its dropped sides, meet there. The
// span ID is part of the key, so the edges of one large trace spread across
// shards.
func (s *Sharded) shardFor(key *edgeKey) *Store {
	var h uint64
	if key.fallback != "" {
		// Oversized IDs are kept only in the fallback string.
		h = maphash.String(s.seed, key.fallback)
	} else {
		h = maphash.Comparable(s.seed, shardIDs{key.traceID, key.spanID})
	}
	return s.shards[h%uint64(len(s.shards))]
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
