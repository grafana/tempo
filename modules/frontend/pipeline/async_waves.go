package pipeline

import (
	"cmp"
	"context"
	"sync"

	"github.com/grafana/tempo/v3/modules/frontend/combiner"
)

// WavePlanner plans the waves of requests of NewAsyncWaves. Every request returns a single response.
// S is the summary that Inspect passes to Observe.
type WavePlanner[S any] interface {
	// NextWave returns the requests of the next wave. An empty result ends the query. An error ends
	// it and is sent to the consumer. Calls are serialized with Observe and Done.
	NextWave() ([]Request, error)

	// Inspect is called for every response, before Observe and before delivery. It runs concurrently,
	// so it may only read state that doesn't change. It may replace the body of the response. The
	// returned summary is passed to Observe.
	Inspect(req Request, resp combiner.PipelineResponse) S

	// Observe is called with the summary of Inspect. Calls are serialized with NextWave and Done and
	// should be cheap. It is not called after Done.
	Observe(summary S)

	// Done is called once when the query ends. err is the error of a failed request, of NextWave or
	// of the context, nil otherwise.
	Done(err error)
}

// NewAsyncWaves sends the requests of each wave to next, up to concurrentReqs at a time (0 means
// all at once). The next wave is planned once the previous one is observed, without waiting for
// the consumer. It stops when a request fails or ctx is done.
func NewAsyncWaves[S any](ctx context.Context, concurrentReqs int, planner WavePlanner[S], next AsyncRoundTripper[combiner.PipelineResponse]) Responses[combiner.PipelineResponse] {
	asyncResp := newAsyncResponse()

	go func() {
		var (
			delivery  sync.WaitGroup // responses that are being delivered
			plannerMu sync.Mutex     // serializes planner calls, except Inspect
			firstErr  error          // guarded by plannerMu
			finished  bool           // Done was called, guarded by plannerMu
		)
		// fail sends err to the consumer and keeps the first error for Done
		fail := func(err error) {
			asyncResp.SendError(err)
			plannerMu.Lock()
			defer plannerMu.Unlock()
			firstErr = cmp.Or(firstErr, err)
		}
		defer func() {
			plannerMu.Lock()
			finished = true
			planner.Done(cmp.Or(firstErr, ctx.Err()))
			plannerMu.Unlock()

			delivery.Wait()
			// a cancelled query can be incomplete without a failed request
			if err := ctx.Err(); err != nil {
				asyncResp.SendError(err)
			}
			asyncResp.SendComplete()
		}()

		for ctx.Err() == nil {
			plannerMu.Lock()
			wave, err := planner.NextWave()
			plannerMu.Unlock()
			if err != nil {
				fail(err)
				return
			}
			if len(wave) == 0 {
				return
			}

			// limits the requests in flight; a slot is freed once its response is observed
			slots := newWaitGroup(concurrentReqs)
			for _, req := range wave {
				if err := req.Context().Err(); err != nil {
					fail(err)
					slots.Wait()
					return
				}

				slots.Add(1) // waits for a free slot
				if ctx.Err() != nil {
					slots.Done()
					slots.Wait()
					return
				}

				delivery.Add(1)
				go func(req Request) {
					defer delivery.Done()

					// released before delivery, so a slow consumer doesn't delay the next wave
					releaseSlot := sync.OnceFunc(slots.Done)
					defer releaseSlot()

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

							plannerMu.Lock()
							if !finished {
								planner.Observe(summary)
							}
							plannerMu.Unlock()
							releaseSlot()

							asyncResp.Send(ctx, NewAsyncResponse(resp))
						}

						if done {
							return
						}
					}
				}(req)
			}

			slots.Wait()

			plannerMu.Lock()
			stop := firstErr != nil
			plannerMu.Unlock()
			if stop {
				return
			}
		}
	}()

	return asyncResp
}
