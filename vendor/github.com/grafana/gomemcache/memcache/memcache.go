/*
Copyright 2011 Google Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package memcache provides a client for the memcached cache server.
package memcache

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/cespare/xxhash/v2"
)

// Similar to:
// https://godoc.org/google.golang.org/appengine/memcache

var (
	// ErrCacheMiss means that a Get failed because the item wasn't present.
	ErrCacheMiss = errors.New("memcache: cache miss")

	// ErrCASConflict means that a CompareAndSwap call failed due to the
	// cached value being modified between the Get and the CompareAndSwap.
	// If the cached value was simply evicted rather than replaced,
	// ErrNotStored will be returned instead.
	ErrCASConflict = errors.New("memcache: compare-and-swap conflict")

	// ErrNotStored means that a conditional write operation (i.e. Add or
	// CompareAndSwap) failed because the condition was not satisfied.
	ErrNotStored = errors.New("memcache: item not stored")

	// ErrServerError means that a server error occurred.
	ErrServerError = errors.New("memcache: server error")

	// ErrNoStats means that no statistics were available.
	ErrNoStats = errors.New("memcache: no statistics available")

	// ErrMalformedKey is returned when an invalid key is used.
	// Keys must be at maximum 250 bytes long and not
	// contain whitespace or control characters.
	ErrMalformedKey = errors.New("malformed: key is too long or contains invalid characters")

	// ErrNoServers is returned when no servers are configured or available.
	ErrNoServers = errors.New("memcache: no servers configured or available")
)

const (
	// DefaultTimeout is the default socket read/write timeout.
	DefaultTimeout = 100 * time.Millisecond

	// DefaultMaxIdleConns is the default maximum number of idle connections
	// kept for any single address.
	DefaultMaxIdleConns = 2

	// DefaultGetMultiBatchSize is the default number of keys that are requested
	// from a single server at once when using GetMulti. If there are more keys than
	// the batch size, they are split into sequential batches.
	DefaultGetMultiBatchSize = 1024

	// DefaultSetMultiBatchSize is the default number of items that are set on a
	// single server at once when using SetMulti. If there are more items than the
	// batch size, they are split into sequential batches.
	DefaultSetMultiBatchSize = 32

	// releaseIdleConnsCheckFrequency is how frequently to check if there are idle
	// connections to release, in order to honor the configured min conns headroom.
	releaseIdleConnsCheckFrequency = time.Minute

	// defaultRecentlyUsedConnsThreshold is the default grace period given to an
	// idle connection to consider it "recently used". The default value has been
	// set equal to the default TCP TIME_WAIT timeout in linux.
	defaultRecentlyUsedConnsThreshold = 2 * time.Minute
)

const buffered = 8 // arbitrary buffered channel size, for readability

// resumableError returns true if err is only a protocol-level error.
// This is used to determine whether or not a server connection should
// be re-used or not. If an error occurs, by default we don't reuse the
// connection, unless it was just a protocol-level error.
//
// SERVER_ERROR replies are resumable: memcached sends them as complete,
// well-formed lines and keeps the connection in sync (on storage errors it
// even swallows the request's data block; see process_update_command in
// memcached's proto_text.c). The known exception is "out of memory reading
// request", which closes the connection server-side; reusing it costs one
// failed request, the same as any stale pooled connection.
func resumableError(err error) bool {
	switch {
	case errors.Is(err, ErrCacheMiss),
		errors.Is(err, ErrCASConflict),
		errors.Is(err, ErrNotStored),
		errors.Is(err, ErrMalformedKey),
		errors.Is(err, ErrServerError):
		return true
	}
	return false
}

// serverErrorFromLine returns an error wrapping ErrServerError if line is a
// SERVER_ERROR response, or nil otherwise.
func serverErrorFromLine(line []byte) error {
	if !bytes.HasPrefix(line, resultServerErrorPrefix) {
		return nil
	}
	msg := bytes.TrimSuffix(line[len(resultServerErrorPrefix):], crlf)
	return fmt.Errorf("%w: %s", ErrServerError, msg)
}

func nextPowerTwo(n int) int {
	if n <= 1 {
		return 1
	}
	u := uint(n - 1)
	return 1 << bits.Len(u)
}

var (
	crlf                = []byte("\r\n")
	metaNop             = []byte("mn\r\n")
	resultOK            = []byte("OK\r\n")
	resultMetaNop       = []byte("MN\r\n")
	resultMetaNotStored = []byte("NS\r\n")
	resultStored        = []byte("STORED\r\n")
	resultNotStored     = []byte("NOT_STORED\r\n")
	resultExists        = []byte("EXISTS\r\n")
	resultNotFound      = []byte("NOT_FOUND\r\n")
	resultDeleted       = []byte("DELETED\r\n")
	resultEnd           = []byte("END\r\n")
	resultOk            = []byte("OK\r\n")
	resultTouched       = []byte("TOUCHED\r\n")

	resultClientErrorPrefix = []byte("CLIENT_ERROR ")
	resultServerErrorPrefix = []byte("SERVER_ERROR ")
	versionPrefix           = []byte("VERSION")
	valuePrefix             = []byte("VALUE ")
)

// LegalKey returns true if the provided string is an allowed Memcached
// key, false otherwise.
func LegalKey(key string) bool {
	if len(key) > 250 {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] <= ' ' || key[i] == 0x7f {
			return false
		}
	}
	return true
}

// New returns a memcache client using the provided server(s)
// with equal weight. If a server is listed multiple times,
// it gets a proportional amount of weight.
func New(server ...string) *Client {
	ss := new(ServerList)
	_ = ss.SetServers(server...)
	return NewFromSelector(ss)
}

// NewFromSelector returns a new Client using the provided ServerSelector.
func NewFromSelector(ss ServerSelector) *Client {
	return NewStripedFromSelector(ss, 1)
}

// NewStripedFromSelector returns a new Client using the provided ServerSelector
// with the free connection lists split into numStripes stripes.
func NewStripedFromSelector(ss ServerSelector, numStripes int) *Client {
	numStripes = nextPowerTwo(numStripes)
	stripes := make([]*freeConnectionStripe, numStripes)
	for i := range numStripes {
		stripes[i] = &freeConnectionStripe{
			mtx:  sync.Mutex{},
			free: make(map[string][]*conn),
		}
	}

	c := &Client{
		selector: ss,
		closed:   make(chan struct{}),
		stripes:  stripes,
	}

	go c.releaseIdleConnectionsUntilClosed()

	return c
}

// Client is a memcache client.
// It is safe for unlocked use by multiple concurrent goroutines.
type Client struct {
	// DialTimeout specifies a custom dialer used to dial new connections to a server.
	DialTimeout func(network, address string, timeout time.Duration) (net.Conn, error)

	// Timeout specifies the socket read/write timeout.
	// If zero, DefaultTimeout is used.
	Timeout time.Duration

	// ConnectTimeout specifies the timeout for new connections.
	// If zero, DefaultTimeout is used.
	ConnectTimeout time.Duration

	// MinIdleConnsHeadroomPercentage specifies the percentage of minimum number of idle connections
	// that should be kept open, compared to the number of free but recently used connections.
	// If there are idle connections but none of them has been recently used, then all idle
	// connections get closed.
	//
	// If the configured value is negative, idle connections are never closed.
	MinIdleConnsHeadroomPercentage float64

	// MaxIdleConns specifies the maximum number of idle connections that will
	// be maintained per address. If less than one, DefaultMaxIdleConns will be
	// used.
	//
	// Consider your expected traffic rates and latency carefully. This should
	// be set to a number higher than your peak parallel requests.
	MaxIdleConns int

	// RecentlyUsedConnsThreshold is the grace period given to a free connection
	// to consider it "recently used". Recently used connections are never closed
	// by the idle connections reaper, and they are the basis for the headroom
	// computed from MinIdleConnsHeadroomPercentage.
	//
	// If zero, defaultRecentlyUsedConnsThreshold is used. It has no effect if
	// MinIdleConnsHeadroomPercentage is negative. Idle connections are checked
	// once a minute, so a connection may be closed up to a minute after it
	// exceeds this threshold.
	RecentlyUsedConnsThreshold time.Duration

	// GetMultiBatchSize controls how many items are requested from a single server
	// at once when multiple keys are requested using GetMulti. If there are more
	// keys than this for a server, they will be split into multiple sequential
	// batches. If unset, a default value is used.
	GetMultiBatchSize int

	// SetMultiBatchSize controls how many items are written to a single server at
	// once when multiple items are set at once using SetMulti. If there are more
	// items than this for a server, they will be split into multiple sequential
	// batches. If unset, a default value is used.
	SetMultiBatchSize int

	// closed channel gets closed once the Client.Close() is called. Once closed,
	// resources should be released.
	closed    chan struct{}
	closeOnce sync.Once

	selector ServerSelector
	stripes  []*freeConnectionStripe
}

// Item is an item to be got or stored in a memcached server.
type Item struct {
	// Key is the Item's key (250 bytes maximum).
	Key string

	// ShardKey is the Item's optional key used to pick its server. This
	// field is not populated for items read from cache. It is only used
	// for items to be stored in the cache. If not set, the per-method call
	// shard key option or the Item's Key is used to pick its server.
	ShardKey string

	// Value is the Item's value.
	Value []byte

	// Flags are server-opaque flags whose semantics are entirely
	// up to the app.
	Flags uint32

	// Expiration is the cache expiration time, in seconds: either a relative
	// time from now (up to 1 month), or an absolute Unix epoch time.
	// Zero means the Item has no expiration time.
	Expiration int32

	// CasID is the compare and swap ID.
	//
	// It's populated by get requests and then the same value is
	// required for a CompareAndSwap request to succeed.
	CasID uint64
}

const (
	cacheLineSize = 64                                     //nolint:unused
	mtxSize       = unsafe.Sizeof(sync.Mutex{})            //nolint:unused
	freeSize      = unsafe.Sizeof(map[string][]*conn(nil)) //nolint:unused
)

// freeConnectionStripe is a subset of free connections to a server. Stripes
// are picked using a cheap hash of the server address string. Stripes exist
// to reduce contention when locks are taken.
type freeConnectionStripe struct {
	mtx  sync.Mutex
	free map[string][]*conn

	// Pad the size of this struct so that each instance of it ends up on a separate
	// cache line. This ensures the locking/unlocking of the mutex for a single stripe
	// does not invalidate the cache line another stripe is on.
	_padding [cacheLineSize - mtxSize - freeSize]byte //nolint:unused
}

// conn is a connection to a server.
type conn struct {
	nc   net.Conn
	rw   *bufio.ReadWriter
	addr net.Addr
	c    *Client

	// The timestamp since when this connection is idle. This is used to close
	// idle connections.
	idleSince time.Time
}

// release returns this connection back to the client's free pool
func (cn *conn) release() {
	cn.c.putFreeConn(cn.addr, cn)
}

func (cn *conn) extendDeadline() {
	_ = cn.nc.SetDeadline(time.Now().Add(cn.c.netTimeout()))
}

func (cn *conn) extendDeadlineLong() {
	_ = cn.nc.SetDeadline(time.Now().Add(5 * cn.c.netTimeout()))
}

// condRelease releases this connection if the error pointed to by err
// is nil (not an error) or is only a protocol level error (e.g. a
// cache miss).  The purpose is to not recycle TCP connections that
// are bad.
func (cn *conn) condRelease(err *error) {
	if *err == nil || resumableError(*err) {
		cn.release()
	} else {
		_ = cn.nc.Close()
	}
}

func (c *Client) pickStripe(id string) *freeConnectionStripe {
	if len(c.stripes) == 1 {
		return c.stripes[0]
	}

	sum := xxhash.Sum64String(id)
	// We know the number of stripes is a power of two so this
	// is equivalent to a `%` operation on the length of stripes.
	idx := sum & uint64(len(c.stripes)-1)

	return c.stripes[idx]
}

func (c *Client) putFreeConn(addr net.Addr, cn *conn) {
	addrStr := addr.String()

	s := c.pickStripe(addrStr)
	s.mtx.Lock()
	defer s.mtx.Unlock()

	freelist := s.free[addrStr]
	if len(freelist) >= c.maxIdleConns() {
		_ = cn.nc.Close()
		return
	}

	cn.idleSince = time.Now()
	s.free[addrStr] = append(freelist, cn)
}

func (c *Client) getFreeConn(addr net.Addr) (cn *conn, ok bool) {
	addrStr := addr.String()

	s := c.pickStripe(addrStr)
	s.mtx.Lock()
	defer s.mtx.Unlock()

	if len(s.free) == 0 {
		return nil, false
	}
	freelist, ok := s.free[addrStr]
	if !ok || len(freelist) == 0 {
		return nil, false
	}

	// Pop the connection from the end of the list. This way we prefer to always reuse
	// the same connections, so that the min idle connections logic is effective.
	cn = freelist[len(freelist)-1]
	s.free[addrStr] = freelist[:len(freelist)-1]
	return cn, true
}

func (c *Client) netTimeout() time.Duration {
	if c.Timeout != 0 {
		return c.Timeout
	}
	return DefaultTimeout
}

func (c *Client) connectTimeout() time.Duration {
	if c.ConnectTimeout != 0 {
		return c.ConnectTimeout
	}
	return DefaultTimeout
}

func (c *Client) maxIdleConns() int {
	if c.MaxIdleConns > 0 {
		return c.MaxIdleConns
	}
	return DefaultMaxIdleConns
}

func (c *Client) getMultiBatchSize() int {
	if c.GetMultiBatchSize > 0 {
		return c.GetMultiBatchSize
	}

	return DefaultGetMultiBatchSize
}

func (c *Client) setMultiBatchSize() int {
	if c.SetMultiBatchSize > 0 {
		return c.SetMultiBatchSize
	}

	return DefaultSetMultiBatchSize
}

func (c *Client) Close() {
	c.closeOnce.Do(func() {
		close(c.closed)
	})
}

func (c *Client) releaseIdleConnectionsUntilClosed() {
	for {
		select {
		case <-time.After(releaseIdleConnsCheckFrequency):
			c.releaseIdleConnections()
		case <-c.closed:
			return
		}
	}
}

func (c *Client) releaseIdleConnections() {
	var toClose []io.Closer

	// Nothing to do if min idle connections headroom is disabled (negative value).
	minIdleHeadroomPercentage := c.MinIdleConnsHeadroomPercentage
	if minIdleHeadroomPercentage < 0 {
		return
	}

	// Get the recently used connections threshold, falling back to the default one.
	recentlyUsedThreshold := c.RecentlyUsedConnsThreshold
	if recentlyUsedThreshold == 0 {
		recentlyUsedThreshold = defaultRecentlyUsedConnsThreshold
	}

	for _, stripe := range c.stripes {
		stripe.mtx.Lock()

		for addr, freeConnections := range stripe.free {
			numIdle := 0

			// Count the number of idle connections. Since the least used connections are at the beginning
			// of the list, we can stop searching as soon as we find a non-idle connection.
			for _, freeConn := range freeConnections {
				if time.Since(freeConn.idleSince) < recentlyUsedThreshold {
					break
				}

				numIdle++
			}

			// Compute the number of connections to close. It keeps a number of idle connections equal to
			// the configured headroom.
			numRecentlyUsed := len(freeConnections) - numIdle
			numIdleToKeep := int(math.Max(0, math.Ceil(float64(numRecentlyUsed)*minIdleHeadroomPercentage/100)))
			numIdleToClose := numIdle - numIdleToKeep
			if numIdleToClose <= 0 {
				continue
			}

			// Close idle connections.
			for i := 0; i < numIdleToClose; i++ {
				toClose = append(toClose, freeConnections[i].nc)
			}
			stripe.free[addr] = stripe.free[addr][numIdleToClose:]
		}

		stripe.mtx.Unlock()
	}

	for _, freeConn := range toClose {
		_ = freeConn.Close()
	}
}

// ConnectTimeoutError is the error type used when it takes
// too long to connect to the desired host. This level of
// detail can generally be ignored.
type ConnectTimeoutError struct {
	Addr net.Addr
}

func (cte *ConnectTimeoutError) Error() string {
	return "memcache: connect timeout to " + cte.Addr.String()
}

func (c *Client) dial(addr net.Addr) (net.Conn, error) {
	dialTimeout := c.DialTimeout
	if dialTimeout == nil {
		dialTimeout = net.DialTimeout
	}
	nc, err := dialTimeout(addr.Network(), addr.String(), c.connectTimeout())
	if err == nil {
		return nc, nil
	}

	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		return nil, &ConnectTimeoutError{addr}
	}

	return nil, err
}

func (c *Client) getConn(addr net.Addr) (*conn, error) {
	var (
		writer *bufio.Writer
		reader *bufio.Reader
	)

	cn, ok := c.getFreeConn(addr)
	if ok {
		cn.extendDeadline()
		return cn, nil
	}
	nc, err := c.dial(addr)
	if err != nil {
		return nil, err
	}

	writer = bufio.NewWriter(nc)
	reader = bufio.NewReader(nc)

	cn = &conn{
		nc:   nc,
		addr: addr,
		rw:   bufio.NewReadWriter(reader, writer),
		c:    c,
	}
	cn.extendDeadline()
	return cn, nil
}

func (c *Client) onItem(item *Item, shardKey string, fn func(*Client, *bufio.ReadWriter, *Item) error) error {
	if !LegalKey(item.Key) || !LegalShardKey(item.ShardKey) || !LegalShardKey(shardKey) {
		return ErrMalformedKey
	}

	if item.ShardKey != "" {
		shardKey = item.ShardKey
	}

	addr, err := c.selector.PickServer(selectorKey(item.Key, shardKey))
	if err != nil {
		return err
	}
	cn, err := c.getConn(addr)
	if err != nil {
		return err
	}
	defer cn.condRelease(&err)
	if err = fn(c, cn.rw, item); err != nil {
		return err
	}
	return nil
}

func (c *Client) FlushAll() error {
	return c.selector.Each(c.flushAllFromAddr)
}

// Get gets the item for the given key. ErrCacheMiss is returned for a
// memcache cache miss. The key must be at most 250 bytes in length.
func (c *Client) Get(key string, opts ...Option) (item *Item, err error) {
	options := newOptions(opts...)
	err = c.withKeyAddr(key, options.ShardKey, func(addr net.Addr) error {
		return c.getFromAddr(context.Background(), addr, []string{key}, options, func(it *Item) { item = it })
	})
	if err == nil && item == nil {
		err = ErrCacheMiss
	}
	return
}

// Touch updates the expiry for the given key. The seconds parameter is either
// a Unix timestamp or, if seconds is less than 1 month, the number of seconds
// into the future at which time the item will expire. Zero means the item has
// no expiration time. ErrCacheMiss is returned if the key is not in the cache.
// The key must be at most 250 bytes in length.
func (c *Client) Touch(key string, seconds int32, opts ...Option) (err error) {
	return c.withKeyAddr(key, shardKeyOf(opts), func(addr net.Addr) error {
		return c.touchFromAddr(addr, []string{key}, seconds)
	})
}

// withKeyAddr validates itemKey and shardKey, and calls fn with the address of
// the server that handles the call.
func (c *Client) withKeyAddr(itemKey, shardKey string, fn func(net.Addr) error) (err error) {
	if !LegalKey(itemKey) || !LegalShardKey(shardKey) {
		return ErrMalformedKey
	}
	addr, err := c.selector.PickServer(selectorKey(itemKey, shardKey))
	if err != nil {
		return err
	}
	return fn(addr)
}

func (c *Client) withAddrRw(addr net.Addr, fn func(*conn) error) (err error) {
	cn, err := c.getConn(addr)
	if err != nil {
		return err
	}
	defer cn.condRelease(&err)
	return fn(cn)
}

func (c *Client) withKeyRw(itemKey, shardKey string, fn func(*conn) error) error {
	return c.withKeyAddr(itemKey, shardKey, func(addr net.Addr) error {
		return c.withAddrRw(addr, fn)
	})
}

func (c *Client) getFromAddr(ctx context.Context, addr net.Addr, keys []string, opts *Options, cb func(*Item)) error {
	return c.withAddrRw(addr, func(conn *conn) error {
		rw := conn.rw
		idx := 0

		for batch := range slices.Chunk(keys, c.getMultiBatchSize()) {
			if ctx.Err() != nil {
				// Return nil here since if the context was canceled, the previous batch
				// was fully read or drained, so the connection is clean (thus it is fine
				// to reuse).
				return nil
			}
			// Only extend the deadline if this isn't the first batch we're fetching since
			// the deadline was just extended when the connection was acquired from the free
			// list.
			if idx != 0 {
				conn.extendDeadline()
			}
			idx++

			if _, err := fmt.Fprintf(rw, "gets %s\r\n", strings.Join(batch, " ")); err != nil {
				return err
			}
			if err := rw.Flush(); err != nil {
				return err
			}
			if err := c.parseGetResponse(ctx, rw.Reader, conn, opts, cb); err != nil {
				return err
			}
		}

		return nil
	})
}

// flushAllFromAddr send the flush_all command to the given addr
func (c *Client) flushAllFromAddr(addr net.Addr) error {
	return c.withAddrRw(addr, func(conn *conn) error {
		rw := conn.rw
		if _, err := fmt.Fprintf(rw, "flush_all\r\n"); err != nil {
			return err
		}
		if err := rw.Flush(); err != nil {
			return err
		}
		line, err := rw.ReadSlice('\n')
		if err != nil {
			return err
		}
		switch {
		case bytes.Equal(line, resultOk):
			break
		default:
			return fmt.Errorf("memcache: unexpected response line from flush_all: %q", string(line))
		}
		return nil
	})
}

// ping sends the version command to the given addr
func (c *Client) ping(addr net.Addr) error {
	return c.withAddrRw(addr, func(conn *conn) error {
		rw := conn.rw
		if _, err := fmt.Fprintf(rw, "version\r\n"); err != nil {
			return err
		}
		if err := rw.Flush(); err != nil {
			return err
		}
		line, err := rw.ReadSlice('\n')
		if err != nil {
			return err
		}

		switch {
		case bytes.HasPrefix(line, versionPrefix):
			break
		default:
			return fmt.Errorf("memcache: unexpected response line from ping: %q", string(line))
		}
		return nil
	})
}

func (c *Client) touchFromAddr(addr net.Addr, keys []string, expiration int32) error {
	return c.withAddrRw(addr, func(conn *conn) error {
		rw := conn.rw
		for _, key := range keys {
			if _, err := fmt.Fprintf(rw, "touch %s %d\r\n", key, expiration); err != nil {
				return err
			}
			if err := rw.Flush(); err != nil {
				return err
			}
			line, err := rw.ReadSlice('\n')
			if err != nil {
				return err
			}
			switch {
			case bytes.Equal(line, resultTouched):
				// success response, OK to continue.
			case bytes.Equal(line, resultNotFound):
				return ErrCacheMiss
			default:
				if err := serverErrorFromLine(line); err != nil {
					return err
				}
				return fmt.Errorf("memcache: unexpected response line from touch: %q", string(line))
			}
		}
		return nil
	})
}

// GetMulti is a batch version of Get. The returned map from keys to
// items may have fewer elements than the input slice, due to memcache
// cache misses. Each key must be at most 250 bytes in length.
// If no error is returned, the returned map will also be non-nil.
// If the number of keys per server is higher than GetMultiBatchSize, they
// will be fetched in sequential batches.
func (c *Client) GetMulti(ctx context.Context, keys []string, opts ...Option) (map[string]*Item, error) {
	// Check if context is already cancelled before doing any work
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("memcache GetMulti: %w", ctx.Err())
	default:
	}

	options := newOptions(opts...)

	var lk sync.Mutex
	m := make(map[string]*Item, len(keys))
	addItemToMap := func(it *Item) {
		lk.Lock()
		defer lk.Unlock()
		m[it.Key] = it
	}

	keyMap, err := c.keysByServer(keys, options.ShardKey)
	if err != nil {
		return nil, err
	}

	// A call that reaches one server needs no goroutine and no channel.
	if len(keyMap) == 1 {
		for addr, keys := range keyMap {
			err = c.getFromAddr(ctx, addr, keys, options, addItemToMap)
		}
	} else {
		ch := make(chan error, buffered)
		for addr, keys := range keyMap {
			go func(addr net.Addr, keys []string) {
				ch <- c.getFromAddr(ctx, addr, keys, options, addItemToMap)
			}(addr, keys)
		}

		for i := 0; i < len(keyMap); i++ {
			ge := <-ch
			if ge != nil {
				err = ge
			}
		}
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("memcache GetMulti: %w", ctx.Err())
	}
	return m, err
}

// keysByServer groups keys by the server that serves them. It returns
// ErrMalformedKey for an illegal item key or shard key, or the error of the
// selector. For no keys it returns no group and picks no server.
//
// When shardKey is not empty, all keys form one group for the server of the
// shard key. The group is the keys slice itself, not a copy.
func (c *Client) keysByServer(itemKeys []string, shardKey string) (map[net.Addr][]string, error) {
	if !LegalShardKey(shardKey) {
		return nil, ErrMalformedKey
	}

	keyMap := make(map[net.Addr][]string)

	if shardKey != "" {
		for _, key := range itemKeys {
			if !LegalKey(key) {
				return nil, ErrMalformedKey
			}
		}
		if len(itemKeys) == 0 {
			return keyMap, nil
		}
		addr, err := c.selector.PickServer(shardKey)
		if err != nil {
			return nil, err
		}
		keyMap[addr] = itemKeys
		return keyMap, nil
	}

	for _, key := range itemKeys {
		if !LegalKey(key) {
			return nil, ErrMalformedKey
		}
		addr, err := c.selector.PickServer(key)
		if err != nil {
			return nil, err
		}
		keyMap[addr] = append(keyMap[addr], key)
	}
	return keyMap, nil
}

// parseGetResponse reads a GET response from r and calls cb for each
// read and allocated Item
func (c *Client) parseGetResponse(ctx context.Context, r *bufio.Reader, conn *conn, opts *Options, cb func(*Item)) error {
	lineReader := allocatingLineReader{
		allocator: opts.Alloc,
	}
	for {
		// Check if context is cancelled before allocating memory
		select {
		case <-ctx.Done():
			// Try to discard the rest of the response to keep the connection in a good state
			// We don't want to block forever here, so use a longer deadline than usual, but don't renew it on every item read.
			conn.extendDeadlineLong()
			err := tryDiscardLines(r)
			if err != nil {
				return fmt.Errorf("memcache GetMulti: %w %w", ctx.Err(), err)
			}
			return nil
		default:
		}

		// extend deadline before each additional call, otherwise all cumulative calls use the same overall deadline
		conn.extendDeadline()
		it, err := readLine(r, lineReader)
		if errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		cb(it)
	}
}

// scanGetResponseLine populates it and returns the declared size of the item.
// It does not read the bytes of the item.
func scanGetResponseLine(line []byte, it *Item) (size int, err error) {
	errf := func(line []byte) (int, error) {
		return -1, fmt.Errorf("memcache: unexpected line in get response: %q", line)
	}
	if !bytes.HasPrefix(line, valuePrefix) || !bytes.HasSuffix(line, []byte("\r\n")) {
		return errf(line)
	}
	s := string(line[6 : len(line)-2])
	var rest string
	var found bool
	it.Key, rest, found = cut(s, ' ')
	if !found {
		return errf(line)
	}
	val, rest, found := cut(rest, ' ')
	if !found {
		return errf(line)
	}
	flags64, err := strconv.ParseUint(val, 10, 32)
	if err != nil {
		return errf(line)
	}
	it.Flags = uint32(flags64)
	val, rest, found = cut(rest, ' ')
	size64, err := strconv.ParseUint(val, 10, 32)
	if err != nil {
		return errf(line)
	}
	if !found { // final CAS ID is optional.
		return int(size64), nil
	}
	it.CasID, err = strconv.ParseUint(rest, 10, 64)
	if err != nil {
		return errf(line)
	}
	return int(size64), nil
}

// Similar to strings.Cut in Go 1.18, but sep can only be 1 byte.
func cut(s string, sep byte) (before, after string, found bool) {
	if i := strings.IndexByte(s, sep); i >= 0 {
		return s[:i], s[i+1:], true
	}
	return s, "", false
}

// StorageMultiResult describes the results of setting multiple cache
// entries at once. The counters are mutually exclusive and sum to the
// number of Item attempted to be stored.
type StorageMultiResult struct {
	// Failed is the number of items that either failed due to a fatal
	// error or are unknown because we can't tell if they were written
	// successfully.
	Failed int

	// NotStored is the number of items that Memcached explicitly chose not
	// to store and returned a response to indicate this.
	NotStored int

	// Rejected is the number of items that we didn't attempt to write due
	// to invalid data or an internal error that prevented the attempt (e.g.
	// they had an invalid key or we couldn't determine the right server
	// for them).
	Rejected int

	// ServerErrors is the number of items that resulted in an explicit server
	// error from Memcached.
	ServerErrors int

	// Stored is the number of items that were successfully written to Memcached.
	Stored int

	// FirstServerError is the error associated with the first ServerErrors
	// response from Memcached. It is included to aid in debugging.
	FirstServerError error
}

func (r *StorageMultiResult) add(other StorageMultiResult) {
	r.Failed += other.Failed
	r.NotStored += other.NotStored
	r.Rejected += other.Rejected
	r.ServerErrors += other.ServerErrors
	r.Stored += other.Stored
	if r.FirstServerError == nil {
		r.FirstServerError = other.FirstServerError
	}
}

type resultErrPair struct {
	res StorageMultiResult
	err error
}

// SetMulti is a batch version of Set that writes multiple items to their
// appropriate server. If the number of items per server is higher than
// SetMultiBatchSize, they will be written in sequential batches.
func (c *Client) SetMulti(items []*Item, opts ...Option) (StorageMultiResult, error) {
	res, err := c.setMulti(items, opts...)
	// Anything not explicitly rejected, stored, not-stored, or that resulted in
	// a server error counts as failed. Failed items are unknown because we don't
	// know if they actually made it to the cache when we get a network error or
	// similar.
	res.Failed = len(items) - res.Rejected - res.Stored - res.NotStored - res.ServerErrors
	return res, err
}

func (c *Client) setMulti(items []*Item, opts ...Option) (StorageMultiResult, error) {
	shardKey := shardKeyOf(opts)
	if !LegalShardKey(shardKey) {
		return StorageMultiResult{Rejected: len(items)}, ErrMalformedKey
	}

	itemMap := make(map[net.Addr][]*Item)
	for _, item := range items {
		if !LegalKey(item.Key) {
			return StorageMultiResult{Rejected: len(items)}, ErrMalformedKey
		}

		itemShardKey := shardKey
		if item.ShardKey != "" {
			if !LegalShardKey(item.ShardKey) {
				return StorageMultiResult{Rejected: len(items)}, ErrMalformedKey
			}

			// There was a shard key set as an option and a shard key set per item
			// and they are different from each other. Return an error here since this
			// indicates a bug in the way the caller is using this client.
			if shardKey != "" && shardKey != item.ShardKey {
				return StorageMultiResult{Rejected: len(items)}, ErrMalformedKey
			}

			itemShardKey = item.ShardKey
		}

		addr, err := c.selector.PickServer(selectorKey(item.Key, itemShardKey))
		if err != nil {
			return StorageMultiResult{Rejected: len(items)}, err
		}
		itemMap[addr] = append(itemMap[addr], item)
	}

	// If we're only setting items on a single server there's no benefit to parallelizing
	// it but items will still be batched to reduced network round-trips.
	if len(itemMap) == 1 {
		for k, v := range itemMap {
			return c.setAddr(k, v)
		}
	}

	ch := make(chan resultErrPair, buffered)
	for serverAddr, serverItems := range itemMap {
		go func(addr net.Addr, items []*Item) {
			res, err := c.setAddr(addr, items)
			ch <- resultErrPair{res: res, err: err}
		}(serverAddr, serverItems)
	}

	var (
		fatals []error
		out    StorageMultiResult
	)

	for i := 0; i < len(itemMap); i++ {
		pair := <-ch
		if pair.err != nil {
			fatals = append(fatals, pair.err)
		}

		out.add(pair.res)
	}

	return out, errors.Join(fatals...)
}

func (c *Client) setAddr(addr net.Addr, items []*Item) (StorageMultiResult, error) {
	cn, err := c.getConn(addr)
	if err != nil {
		return StorageMultiResult{}, err
	}

	// Note that we are capturing err here. We need to assign to err in any other code in
	// this method, not redeclare it, or we risk a bad connection being returned to the pool.
	defer cn.condRelease(&err)

	var out StorageMultiResult

	for chunk := range slices.Chunk(items, c.setMultiBatchSize()) {
		var result StorageMultiResult
		result, err = c.populateSetBatch(cn, chunk)
		if err != nil {
			return out, err
		}

		out.add(result)
	}

	return out, nil
}

func (c *Client) populateSetBatch(cn *conn, items []*Item) (StorageMultiResult, error) {
	// Fatal errors (errors doing reads or writes) result in returning an empty
	// result object. This is important because we compute "failed" items later
	// as any items that we don't have an explicit response (success or not) for.
	// By not including the items in a Rejected/Stored/NotStored/ServerError counter
	// we're indicating that they are "failed".
	for _, item := range items {
		// Extend the deadline before we write each item otherwise we use the same
		// timeout for all items and we don't know how large they each are.
		cn.extendDeadline()

		_, err := fmt.Fprintf(cn.rw, "ms %s %d q T%d F%d\r\n", item.Key, len(item.Value), item.Expiration, item.Flags)
		if err != nil {
			return StorageMultiResult{}, err
		}
		if _, err = cn.rw.Write(item.Value); err != nil {
			return StorageMultiResult{}, err
		}
		if _, err = cn.rw.Write(crlf); err != nil {
			return StorageMultiResult{}, err
		}
	}

	// Extend the deadline after item writes before writing the meta no-op and flushing.
	cn.extendDeadline()

	// We're using the quiet flag, `q`, above so we don't know if we should expect
	// any response on the connection (there's no response on success but errors are
	// returned). Send a "no-op" command at the end so that when we get a response
	// to the no-op command, we know we've already parsed any possible output from
	// the store commands.
	if _, err := cn.rw.Write(metaNop); err != nil {
		return StorageMultiResult{}, err
	}

	if err := cn.rw.Flush(); err != nil {
		return StorageMultiResult{}, err
	}

	result := StorageMultiResult{}

	for {
		// We don't know how many responses to expect so extend our deadline after each
		// line read. It would be a waste to do the work of writing a batch of items and
		// then throw away the results and consider them failed.
		cn.extendDeadline()

		line, err := cn.rw.ReadSlice('\n')
		if err != nil {
			return StorageMultiResult{}, err
		}

		// We're done parsing potential errors from the storage command after
		// we get the response for the no-op command we sent after all of them.
		if bytes.Equal(line, resultMetaNop) {
			break
		}

		// Note that we aren't checking for `HD`, "stored", here because we're
		// using quiet mode via the `q` flag above. There won't be any response
		// on success. We don't check for `EX` or `NF`, "exists" and "not found"
		// respectively, since we aren't using the compare-and-swap flag.
		switch {
		case bytes.Equal(line, resultMetaNotStored):
			result.NotStored++
		default:
			if err = serverErrorFromLine(line); err != nil {
				result.ServerErrors++
				if result.FirstServerError == nil {
					result.FirstServerError = err
				}
			} else {
				return StorageMultiResult{}, fmt.Errorf("memcache: unexpected response line from ms: %q", string(line))
			}
		}
	}

	// We haven't hit a fatal error and returned early so anything we didn't
	// get an error response for means it was stored.
	result.Stored = len(items) - result.NotStored - result.ServerErrors
	return result, nil
}

// Set writes the given item, unconditionally.
func (c *Client) Set(item *Item, opts ...Option) error {
	return c.onItem(item, shardKeyOf(opts), (*Client).set)
}

func (c *Client) set(rw *bufio.ReadWriter, item *Item) error {
	return c.populateOne(rw, "set", item)
}

// Add writes the given item, if no value already exists for its
// key. ErrNotStored is returned if that condition is not met.
func (c *Client) Add(item *Item, opts ...Option) error {
	return c.onItem(item, shardKeyOf(opts), (*Client).add)
}

func (c *Client) add(rw *bufio.ReadWriter, item *Item) error {
	return c.populateOne(rw, "add", item)
}

// Replace writes the given item, but only if the server *does*
// already hold data for this key
func (c *Client) Replace(item *Item, opts ...Option) error {
	return c.onItem(item, shardKeyOf(opts), (*Client).replace)
}

func (c *Client) replace(rw *bufio.ReadWriter, item *Item) error {
	return c.populateOne(rw, "replace", item)
}

// CompareAndSwap writes the given item that was previously returned
// by Get, if the value was neither modified or evicted between the
// Get and the CompareAndSwap calls. The item's Key should not change
// between calls but all other item fields may differ. ErrCASConflict
// is returned if the value was modified in between the
// calls. ErrNotStored is returned if the value was evicted in between
// the calls.
//
// The item that Get returns does not hold the shard key. If a call stored the
// item with a shard key, pass the same shard key to CompareAndSwap or set
// the shard key on the item to CompareAndSwap.
func (c *Client) CompareAndSwap(item *Item, opts ...Option) error {
	return c.onItem(item, shardKeyOf(opts), (*Client).cas)
}

func (c *Client) cas(rw *bufio.ReadWriter, item *Item) error {
	return c.populateOne(rw, "cas", item)
}

func (c *Client) populateOne(rw *bufio.ReadWriter, verb string, item *Item) error {
	if !LegalKey(item.Key) {
		return ErrMalformedKey
	}
	var err error
	if verb == "cas" {
		_, err = fmt.Fprintf(rw, "%s %s %d %d %d %d\r\n",
			verb, item.Key, item.Flags, item.Expiration, len(item.Value), item.CasID)
	} else {
		_, err = fmt.Fprintf(rw, "%s %s %d %d %d\r\n",
			verb, item.Key, item.Flags, item.Expiration, len(item.Value))
	}
	if err != nil {
		return err
	}
	if _, err = rw.Write(item.Value); err != nil {
		return err
	}
	if _, err := rw.Write(crlf); err != nil {
		return err
	}
	if err := rw.Flush(); err != nil {
		return err
	}
	line, err := rw.ReadSlice('\n')
	if err != nil {
		return err
	}
	switch {
	case bytes.Equal(line, resultStored):
		return nil
	case bytes.Equal(line, resultNotStored):
		return ErrNotStored
	case bytes.Equal(line, resultExists):
		return ErrCASConflict
	case bytes.Equal(line, resultNotFound):
		return ErrCacheMiss
	default:
		if err := serverErrorFromLine(line); err != nil {
			return err
		}
	}

	return fmt.Errorf("memcache: unexpected response line from %q: %q", verb, string(line))
}

func writeReadLine(rw *bufio.ReadWriter, format string, args ...interface{}) ([]byte, error) {
	_, err := fmt.Fprintf(rw, format, args...)
	if err != nil {
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		return nil, err
	}
	line, err := rw.ReadSlice('\n')
	return line, err
}

func writeExpectf(rw *bufio.ReadWriter, expect []byte, format string, args ...interface{}) error {
	line, err := writeReadLine(rw, format, args...)
	if err != nil {
		return err
	}
	switch {
	case bytes.Equal(line, resultOK):
		return nil
	case bytes.Equal(line, expect):
		return nil
	case bytes.Equal(line, resultNotStored):
		return ErrNotStored
	case bytes.Equal(line, resultExists):
		return ErrCASConflict
	case bytes.Equal(line, resultNotFound):
		return ErrCacheMiss
	default:
		if err := serverErrorFromLine(line); err != nil {
			return err
		}

	}
	return fmt.Errorf("memcache: unexpected response line: %q", string(line))
}

// Delete deletes the item with the provided key. The error ErrCacheMiss is
// returned if the item didn't already exist in the cache.
func (c *Client) Delete(key string, opts ...Option) error {
	return c.withKeyRw(key, shardKeyOf(opts), func(conn *conn) error {
		return writeExpectf(conn.rw, resultDeleted, "delete %s\r\n", key)
	})
}

// DeleteAll deletes all items in the cache.
func (c *Client) DeleteAll() error {
	return c.withKeyRw("", "", func(conn *conn) error {
		return writeExpectf(conn.rw, resultDeleted, "flush_all\r\n")
	})
}

// Ping checks all instances if they are alive. Returns error if any
// of them is down.
func (c *Client) Ping() error {
	return c.selector.Each(c.ping)
}

// Increment atomically increments key by delta. The return value is
// the new value after being incremented or an error. If the value
// didn't exist in memcached the error is ErrCacheMiss. The value in
// memcached must be an decimal number, or an error will be returned.
// On 64-bit overflow, the new value wraps around.
func (c *Client) Increment(key string, delta uint64, opts ...Option) (newValue uint64, err error) {
	return c.incrDecr("incr", key, shardKeyOf(opts), delta)
}

// Decrement atomically decrements key by delta. The return value is
// the new value after being decremented or an error. If the value
// didn't exist in memcached the error is ErrCacheMiss. The value in
// memcached must be an decimal number, or an error will be returned.
// On underflow, the new value is capped at zero and does not wrap
// around.
func (c *Client) Decrement(key string, delta uint64, opts ...Option) (newValue uint64, err error) {
	return c.incrDecr("decr", key, shardKeyOf(opts), delta)
}

func (c *Client) incrDecr(verb, key, shardKey string, delta uint64) (uint64, error) {
	var val uint64
	err := c.withKeyRw(key, shardKey, func(conn *conn) error {
		rw := conn.rw
		line, err := writeReadLine(rw, "%s %s %d\r\n", verb, key, delta)
		if err != nil {
			return err
		}
		switch {
		case bytes.Equal(line, resultNotFound):
			return ErrCacheMiss
		case bytes.HasPrefix(line, resultClientErrorPrefix):
			errMsg := line[len(resultClientErrorPrefix) : len(line)-2]
			return errors.New("memcache: client error: " + string(errMsg))
		case bytes.HasPrefix(line, resultServerErrorPrefix):
			return serverErrorFromLine(line)
		}
		val, err = strconv.ParseUint(string(line[:len(line)-2]), 10, 64)
		if err != nil {
			return err
		}
		return nil
	})
	return val, err
}
