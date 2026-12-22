package pipeline

import (
	"cmp"
	"context"
	"sync"

	"github.com/grafana/tempo/v3/modules/frontend/combiner"
)

// WavePlanner decides which requests NewAsyncWaves sends and when it stops. Every request is
// expected to return a single response.
type WavePlanner interface {
	// NextWave returns the requests of the next wave. An empty result ends the query, an error ends
	// it as well and is sent to the consumer. It is first called before any request is sent, and
	// again once every response of the previous wave was observed. Calls are serialized with Observe.
	NextWave() ([]Request, error)

	// Inspect is called with every response of a request, before Observe and before the response
	// is delivered. Calls run concurrently with each other and with the other methods, so Inspect
	// may only use state that doesn't change after the planner was created. It may replace the body
	// of the response if it has read it. It returns a summary of the response for Observe.
	Inspect(req Request, resp combiner.PipelineResponse) any

	// Observe is called with the summary of Inspect. Calls are serialized, with each other and with
	// NextWave and Done, and should be cheap. It is not called after Done.
	Observe(summary any)

	// Done is called once, when no more requests are sent, for whatever reason. err is the error
	// of a failed request or of the context. It is nil if the planner ended the query. Calls are
	// serialized with Observe and NextWave.
	Done(err error)
}

// NewAsyncWaves sends the requests of each wave of the planner to next, up to concurrentReqs at a
// time (0 means all at once), and only asks for the next wave once the previous one is observed.
// Delivery of the responses to the consumer does not delay the next wave. It is meant for requests
// that return a single response, and stops planning when a request fails or ctx is done.
func NewAsyncWaves(ctx context.Context, concurrentReqs int, planner WavePlanner, next AsyncRoundTripper[combiner.PipelineResponse]) Responses[combiner.PipelineResponse] {
	asyncResp := newAsyncResponse()

	var slots chan struct{}
	if concurrentReqs > 0 {
		slots = make(chan struct{}, concurrentReqs)
	}

	go func() {
		var (
			delivery sync.WaitGroup // every response is delivered before the response is completed
			observe  sync.Mutex     // serializes the calls of the planner, except Inspect
			failure  error          // guarded by observe, the first error
			finished bool           // guarded by observe, Done was called
		)
		// fail sends the error to the consumer and keeps the first one for Done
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

					// this request is observed, and its slot is free, before its response is
					// delivered: a slow consumer must not hold back the next wave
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
