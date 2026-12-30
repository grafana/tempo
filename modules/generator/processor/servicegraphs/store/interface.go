package store

type Side string

const (
	Client Side = "client"
	Server Side = "server"
)

// Callback is invoked by the store with a pooled *Edge. The update callback
// passed to UpsertEdgeFromBytes runs holding the lock that guards the Edge.
// onComplete and onExpire run without any store lock, on an Edge that is not
// in the store, so they run concurrently with each other and with upserts,
// and must be safe for concurrent use.
//
// The Edge pointer is only valid for the duration of the call — the store may
// return it to the pool after the callback returns. Do not retain the
// pointer, send it to another goroutine, or store substrings of its fields
// beyond the callback's lifetime.
type Callback func(e *Edge)
