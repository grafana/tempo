package pipeline

import (
	"cmp"
	"context"
	"sync"

	"github.com/grafana/tempo/v3/modules/frontend/combiner"
)

// WavePlanner plans the waves of requests of NewAsyncWaves. Every request returns a single response.
type WavePlanner interface {
	// NextWave returns the requests of the next wave. An empty result ends the query. An error ends
	// it and is sent to the consumer. Calls are serialized with Observe and Done.
	NextWave() ([]Request, error)

	// Inspect is called for every response, before Observe and before delivery. It runs concurrently,
	// so it may only read state that doesn't change. It may replace the body of the response. The
	// returned summary is passed to Observe.
	Inspect(req Request, resp combiner.PipelineResponse) any

	// Observe is called with the summary of Inspect. Calls are serialized with NextWave and Done and
	// should be cheap. It is not called after Done.
	Observe(summary any)

	// Done is called once when the query ends. err is the error of a failed request or of the
	// context, nil otherwise.
	Done(err error)
}

// NewAsyncWaves sends the requests of each wave to next, up to concurrentReqs at a time (0 means
// all at once). The next wave is planned once the previous one is observed, without waiting for
// the consumer. It stops when a request fails or ctx is done.
func NewAsyncWaves(ctx context.Context, concurrentReqs int, planner WavePlanner, next AsyncRoundTripper[combiner.PipelineResponse]) Responses[combiner.PipelineResponse] {
	asyncResp := newAsyncResponse()

	var slots chan struct{}
	if concurrentReqs > 0 {
		slots = make(chan struct{}, concurrentReqs)
	}

	go func() {
		var (
			delivery sync.WaitGroup // responses that are being delivered
			observe  sync.Mutex     // serializes planner calls, except Inspect
			failure  error          // first error, guarded by observe
			finished bool           // Done was called, guarded by observe
		)
		// fail sends err to the consumer and keeps the first error for Done
		fail := func(err error) {
			asyncResp.SendError(err)
			observe.Lock()
			defer observe.Unlock()
			failure = cmp.Or(failure, err)
		}
		defer func() {
			observe.Lock()
			finished = true
			planner.Done(cmp.Or(failure, ctx.Err()))
			observe.Unlock()

			delivery.Wait()
			asyncResp.SendComplete()
		}()

		for ctx.Err() == nil {
			observe.Lock()
			wave, err := planner.NextWave()
			observe.Unlock()
			if err != nil {
				fail(err)
				return
			}
			if len(wave) == 0 {
				return
			}

			var observed sync.WaitGroup
			for _, req := range wave {
				if err := req.Context().Err(); err != nil {
					fail(err)
					observed.Wait()
					return
				}

				if slots != nil {
					select {
					case slots <- struct{}{}:
					case <-ctx.Done():
						observed.Wait()
						return
					}
				}

				observed.Add(1)
				delivery.Add(1)
				go func(req Request) {
					defer delivery.Done()

					// observe and free the slot before delivery, so a slow consumer doesn't delay the next wave
					observedDone := sync.OnceFunc(func() {
						if slots != nil {
							<-slots
						}
						observed.Done()
					})
					defer observedDone()

					resps, err := next.RoundTrip(req)
					if err != nil {
						fail(err)
						return
					}

					for {
						resp, done, err := resps.Next(ctx)
						if err != nil {
							fail(err)
							return
						}

						if resp != nil {
							summary := planner.Inspect(req, resp)

							observe.Lock()
							if !finished {
								planner.Observe(summary)
							}
							observe.Unlock()
							observedDone()

							asyncResp.Send(ctx, NewAsyncResponse(resp))
						}

						if done {
							return
						}
					}
				}(req)
			}

			observed.Wait()

			observe.Lock()
			stop := failure != nil
			observe.Unlock()
			if stop {
				return
			}
		}
	}()

	return asyncResp
}
