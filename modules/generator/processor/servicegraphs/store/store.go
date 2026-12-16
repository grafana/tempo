package store

import (
	"encoding/hex"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	ErrTooManyItems    = errors.New("too many items")
	ErrDroppedSpanSide = errors.New("dropped span side")
)

// Store builds service graph edges from paired client/server spans.
type Store struct {
	mtx sync.Mutex
	m   map[edgeKey]*Edge
	// d is allocated on first use: most tenants have no filter policies.
	d map[droppedSpanSideKey]int64

	head *Edge
	tail *Edge

	onComplete Callback
	onExpire   Callback

	ttl      time.Duration
	maxItems int
	// items and droppedSides count the pending edges and dropped span sides
	// that maxItems caps. The shards of a Sharded store share them, so the cap
	// applies to all shards together.
	items        *atomic.Int64
	droppedSides *atomic.Int64

	droppedSpanSideOverflowCounter prometheus.Counter
}

type droppedSpanSideKey struct {
	key  edgeKey
	side Side
}

const (
	maxTraceIDLen = 16
	maxSpanIDLen  = 8
)

// edgeKey keeps valid OTLP IDs inline. Oversized malformed IDs use an encoded
// fallback so their full contents still participate in matching.
type edgeKey struct {
	traceID  [maxTraceIDLen]byte
	spanID   [maxSpanIDLen]byte
	fallback string

	traceIDLen uint8
	spanIDLen  uint8
	root       bool
}

func edgeKeyFromBytes(traceID, spanID []byte) edgeKey {
	key := edgeKey{root: len(spanID) == 0}
	if len(traceID) > maxTraceIDLen || len(spanID) > maxSpanIDLen {
		key.fallback = encodeKey(traceID, spanID)
		return key
	}

	key.traceIDLen = uint8(len(traceID))
	key.spanIDLen = uint8(len(spanID))
	copy(key.traceID[:], traceID)
	copy(key.spanID[:], spanID)
	return key
}

func (k edgeKey) String() string {
	if k.fallback != "" {
		return k.fallback
	}
	return encodeKey(k.traceID[:k.traceIDLen], k.spanID[:k.spanIDLen])
}

// NewStore creates a Store to build service graphs. The store caches edges, each representing a
// request between two services. Once an edge is complete its metrics can be collected. Edges that
// have not found their pair are deleted after ttl time.
func NewStore(ttl time.Duration, maxItems int, onComplete, onExpire Callback, droppedSpanSideOverflowCounter prometheus.Counter) *Store {
	return newStore(ttl, maxItems, onComplete, onExpire, droppedSpanSideOverflowCounter, new(atomic.Int64), new(atomic.Int64))
}

func newStore(ttl time.Duration, maxItems int, onComplete, onExpire Callback, droppedSpanSideOverflowCounter prometheus.Counter, items, droppedSides *atomic.Int64) *Store {
	return &Store{
		m: make(map[edgeKey]*Edge),

		onComplete: onComplete,
		onExpire:   onExpire,

		ttl:          ttl,
		maxItems:     maxItems,
		items:        items,
		droppedSides: droppedSides,

		droppedSpanSideOverflowCounter: droppedSpanSideOverflowCounter,
	}
}

// tryReserve increments counter unless it has reached limit, and reports
// whether it did.
func tryReserve(counter *atomic.Int64, limit int) bool {
	for {
		n := counter.Load()
		if n >= int64(limit) {
			return false
		}
		if counter.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

func (s *Store) len() int {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	return len(s.m)
}

// detachEdge removes an edge from the map and list and releases its max_items
// slot. A detached edge can't be reached from the store, so the caller owns
// it and may use it without the lock.
//
// Must be called holding lock.
func (s *Store) detachEdge(edge *Edge) {
	delete(s.m, edge.key)
	s.removeEdge(edge)
	s.items.Add(-1)
}

// UpsertEdgeFromBytes fetches an Edge from the store and updates it using the
// given callback. If the Edge doesn't exist yet, it creates a new one with the
// default TTL. If the Edge is complete after applying the callback, it's
// completed and removed.
func (s *Store) UpsertEdgeFromBytes(traceID, spanID []byte, side Side, update Callback) (isNew bool, err error) {
	return s.upsertEdge(edgeKeyFromBytes(traceID, spanID), side, update)
}

func (s *Store) upsertEdge(key edgeKey, side Side, update Callback) (isNew bool, err error) {
	completed, isNew, err := s.applyUpsert(key, side, update)
	if completed != nil {
		s.onComplete(completed)
		s.returnEdge(completed)
	}
	return isNew, err
}

// applyUpsert applies update to key's edge under the lock. If that completes
// the edge, applyUpsert detaches it and returns it, so the caller can pass it
// to onComplete after the lock is released.
func (s *Store) applyUpsert(key edgeKey, side Side, update Callback) (completed *Edge, isNew bool, err error) {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	if edge, ok := s.m[key]; ok {
		update(edge)

		if edge.isComplete() {
			s.detachEdge(edge)
			return edge, false, nil
		}

		return nil, false, nil
	}

	if s.hasDroppedCounterpart(key, side) {
		return nil, true, ErrDroppedSpanSide
	}

	edge := s.grabEdge(key)
	update(edge)

	if edge.isComplete() {
		return edge, true, nil
	}

	// Check we can add new edges
	if !tryReserve(s.items, s.maxItems) {
		// todo: try to evict expired items
		s.returnEdge(edge)
		return nil, false, ErrTooManyItems
	}

	s.pushBack(edge)
	s.m[key] = edge

	return nil, true, nil
}

func (s *Store) pushBack(edge *Edge) {
	edge.prev = s.tail
	edge.next = nil
	if s.tail != nil {
		s.tail.next = edge
	} else {
		s.head = edge
	}
	s.tail = edge
}

func (s *Store) removeEdge(edge *Edge) {
	if edge.prev != nil {
		edge.prev.next = edge.next
	} else {
		s.head = edge.next
	}
	if edge.next != nil {
		edge.next.prev = edge.prev
	} else {
		s.tail = edge.prev
	}
	edge.prev = nil
	edge.next = nil
}

func encodedKeyLen(k1, k2 []byte) int {
	return hex.EncodedLen(len(k1)) + 1 + hex.EncodedLen(len(k2))
}

func encodeKey(k1, k2 []byte) string {
	buf := make([]byte, encodedKeyLen(k1, k2))
	k1Len := hex.EncodedLen(len(k1))
	hex.Encode(buf[:k1Len], k1)
	buf[k1Len] = '-'
	hex.Encode(buf[k1Len+1:], k2)
	return string(buf)
}

// Expire evicts the expired edges and dropped span sides. It detaches the
// expired edges under the lock and passes them to onExpire after the lock is
// released.
func (s *Store) Expire() {
	s.mtx.Lock()
	expired := s.detachExpired(time.Now().Unix())
	s.expireDroppedSpanSides()
	s.mtx.Unlock()

	for e := expired; e != nil; {
		next := e.next
		e.next = nil
		s.onExpire(e)
		s.returnEdge(e)
		e = next
	}
}

// detachExpired detaches the edges expired at now from the head of the list,
// oldest first, and returns them linked through next.
//
// Must be called holding lock.
func (s *Store) detachExpired(now int64) (expired *Edge) {
	var last *Edge
	for s.head != nil && s.head.isExpiredAt(now) {
		e := s.head
		s.detachEdge(e)
		if last == nil {
			expired = e
		} else {
			last.next = e
		}
		last = e
	}
	return expired
}

// AddDroppedSpanSideFromBytes records a filtered edge side using trace/span ID bytes.
func (s *Store) AddDroppedSpanSideFromBytes(traceID, spanID []byte, side Side) bool {
	return s.addDroppedSpanSide(edgeKeyFromBytes(traceID, spanID), side)
}

func (s *Store) addDroppedSpanSide(key edgeKey, side Side) bool {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	droppedCounterpartEdge := false
	if edge, ok := s.m[key]; ok {
		// If a counterpart edge is already buffered, drop it immediately instead of
		// waiting for TTL expiration.
		if !edge.isComplete() && getEdgeSide(edge) != side {
			s.detachEdge(edge)
			s.returnEdge(edge)
			droppedCounterpartEdge = true
		}
	}

	k := droppedSpanSideKey{
		key:  key,
		side: side,
	}

	// Refresh TTL for existing entries
	if _, ok := s.d[k]; ok {
		s.d[k] = time.Now().Add(s.ttl).UnixNano()
		return droppedCounterpartEdge
	}

	if !tryReserve(s.droppedSides, s.maxItems) {
		s.droppedSpanSideOverflowCounter.Inc()
		return droppedCounterpartEdge
	}

	if s.d == nil {
		s.d = make(map[droppedSpanSideKey]int64)
	}
	s.d[k] = time.Now().Add(s.ttl).UnixNano()
	return droppedCounterpartEdge
}

// HasDroppedSpanSideFromBytes reports whether a trace/span ID side is recorded as dropped.
func (s *Store) HasDroppedSpanSideFromBytes(traceID, spanID []byte, side Side) bool {
	return s.hasDroppedSpanSide(edgeKeyFromBytes(traceID, spanID), side)
}

func (s *Store) hasDroppedSpanSide(key edgeKey, side Side) bool {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	_, ok := s.d[droppedSpanSideKey{
		key:  key,
		side: side,
	}]
	return ok
}

func (s *Store) expireDroppedSpanSides() {
	if len(s.d) == 0 {
		return
	}
	now := time.Now().UnixNano()
	for k, expiration := range s.d {
		if now >= expiration {
			delete(s.d, k)
			// Release each slot as it is freed: other shards check the shared
			// count while this one is being swept.
			s.droppedSides.Add(-1)
		}
	}
}

func (s *Store) hasDroppedCounterpart(key edgeKey, side Side) bool {
	counterpart := Client
	if side == Client {
		counterpart = Server
	}

	_, ok := s.d[droppedSpanSideKey{key: key, side: counterpart}]
	return ok
}

var edgePool = sync.Pool{
	New: func() interface{} {
		return &Edge{
			Dimensions: make(map[string]string),
		}
	},
}

// grabEdge returns a new Edge from the pool, clearing its state and setting the key and expiration.
func (s *Store) grabEdge(key edgeKey) *Edge {
	edge := edgePool.Get().(*Edge)
	resetEdge(edge)
	edge.key = key
	edge.expiration = time.Now().Add(s.ttl).Unix()
	return edge
}

// returnEdge returns an Edge to the pool.
func (s *Store) returnEdge(e *Edge) {
	// Do not retain request-owned keys or malformed request-sized trace IDs in
	// the global pool while an edge is idle.
	e.key = edgeKey{}
	if cap(e.traceID) > maxTraceIDLen {
		e.traceID = nil
	}
	edgePool.Put(e)
}

func getEdgeSide(e *Edge) Side {
	if e.ServerService != "" {
		return Server
	}
	return Client
}
