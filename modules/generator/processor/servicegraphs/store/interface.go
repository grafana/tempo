package store

type Side string

const (
	Client Side = "client"
	Server Side = "server"
)

// Callback is invoked by the store with a pooled *Edge while holding the
// store mutex. Each shard of a Sharded store has its own mutex, so callbacks
// for edges in different shards run concurrently and must be safe for
// concurrent use. The Edge pointer is only valid for the duration of the call —
// the store may return it to the pool after the callback returns. Do not
// retain the pointer, send it to another goroutine, or store substrings of
// its fields beyond the callback's lifetime.
type Callback func(e *Edge)
