package pipeline

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grafana/tempo/v3/modules/frontend/combiner"
	"github.com/stretchr/testify/require"
)

type fakePlanner struct {
	waves   [][]Request
	err     error // returned by the call to NextWave after the waves
	inspect func(Request, combiner.PipelineResponse)

	mu       sync.Mutex
	calls    int
	done     int
	observed []int // number of observed responses when a wave was requested
	count    int

	observedAfterDone int
	doneErr           error
}

func (p *fakePlanner) NextWave() ([]Request, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.observed = append(p.observed, p.count)
	if p.calls >= len(p.waves) {
		return nil, p.err
	}
	p.calls++
	return p.waves[p.calls-1], nil
}

func (p *fakePlanner) Done(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.done++
	p.doneErr = err
}

func (p *fakePlanner) Inspect(req Request, resp combiner.PipelineResponse) string {
	if p.inspect != nil {
		p.inspect(req, resp)
	}
	return "summary"
}

func (p *fakePlanner) Observe(summary string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if summary != "summary" {
		panic("observe got another summary than inspect returned")
	}
	if p.done > 0 {
		p.observedAfterDone++
	}
	p.count++
}

// waitDone waits for Done and returns the number of waves and the error of Done.
func (p *fakePlanner) waitDone(t *testing.T) (calls int, err error) {
	t.Helper()
	require.Eventually(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.done == 1
	}, 5*time.Second, time.Millisecond)

	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, p.doneErr
}

func newWaveRequests(ctx context.Context, n int) []Request {
	reqs := make([]Request, 0, n)
	for range n {
		reqs = append(reqs, NewHTTPRequest((&http.Request{}).WithContext(ctx)))
	}
	return reqs
}

func okRoundTripper(body string) AsyncRoundTripper[combiner.PipelineResponse] {
	return AsyncRoundTripperFunc[combiner.PipelineResponse](func(req Request) (Responses[combiner.PipelineResponse], error) {
		return NewAsyncResponse(pipelineResponse{
			r:           &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))},
			requestData: req.ResponseData(),
		}), nil
	})
}

func drain(ctx context.Context, t *testing.T, resps Responses[combiner.PipelineResponse]) ([]combiner.PipelineResponse, error) {
	t.Helper()

	var out []combiner.PipelineResponse
	for {
		resp, done, err := resps.Next(ctx)
		if err != nil {
			return out, err
		}
		if resp != nil {
			out = append(out, resp)
		}
		if done {
			return out, nil
		}
	}
}

func TestAsyncWavesObservesWavesInOrder(t *testing.T) {
	ctx := context.Background()
	planner := &fakePlanner{waves: [][]Request{
		newWaveRequests(ctx, 3),
		newWaveRequests(ctx, 2),
		newWaveRequests(ctx, 1),
	}}

	resps, err := drain(ctx, t, NewAsyncWaves(ctx, 0, planner, okRoundTripper("x")))
	require.NoError(t, err)
	require.Len(t, resps, 6)

	require.Equal(t, []int{0, 3, 5, 6}, planner.observed)
	require.Equal(t, 1, planner.done)
	require.NoError(t, planner.doneErr)
	require.Zero(t, planner.observedAfterDone)
}

func TestAsyncWavesStopsWhenPlannerIsDone(t *testing.T) {
	ctx := context.Background()
	planner := &fakePlanner{waves: [][]Request{newWaveRequests(ctx, 2), nil, newWaveRequests(ctx, 5)}}

	resps, err := drain(ctx, t, NewAsyncWaves(ctx, 0, planner, okRoundTripper("x")))
	require.NoError(t, err)
	require.Len(t, resps, 2)
}

func TestAsyncWavesReplacesResponse(t *testing.T) {
	ctx := context.Background()
	planner := &fakePlanner{
		waves: [][]Request{newWaveRequests(ctx, 1)},
		inspect: func(_ Request, resp combiner.PipelineResponse) {
			body, err := io.ReadAll(resp.HTTPResponse().Body)
			require.NoError(t, err)
			resp.HTTPResponse().Body = io.NopCloser(strings.NewReader(string(body) + "!"))
		},
	}

	resps, err := drain(ctx, t, NewAsyncWaves(ctx, 0, planner, okRoundTripper("body")))
	require.NoError(t, err)
	require.Len(t, resps, 1)

	body, err := io.ReadAll(resps[0].HTTPResponse().Body)
	require.NoError(t, err)
	require.Equal(t, "body!", string(body))
}

func TestAsyncWavesLimitsConcurrency(t *testing.T) {
	ctx := context.Background()
	const limit = 3

	var (
		mu      sync.Mutex
		current int
		maximum int
	)
	next := AsyncRoundTripperFunc[combiner.PipelineResponse](func(req Request) (Responses[combiner.PipelineResponse], error) {
		mu.Lock()
		current++
		maximum = max(maximum, current)
		mu.Unlock()

		time.Sleep(5 * time.Millisecond)

		mu.Lock()
		current--
		mu.Unlock()
		return okRoundTripper("x").RoundTrip(req)
	})

	planner := &fakePlanner{waves: [][]Request{newWaveRequests(ctx, 20)}}
	resps, err := drain(ctx, t, NewAsyncWaves(ctx, limit, planner, next))
	require.NoError(t, err)
	require.Len(t, resps, 20)
	require.LessOrEqual(t, maximum, limit)
	require.Greater(t, maximum, 1)
}

func TestAsyncWavesSendsPlannerError(t *testing.T) {
	ctx := context.Background()
	wantErr := errors.New("cannot build the request")

	planner := &fakePlanner{waves: [][]Request{newWaveRequests(ctx, 2)}, err: wantErr}
	_, err := drain(ctx, t, NewAsyncWaves(ctx, 0, planner, okRoundTripper("x")))
	require.ErrorIs(t, err, wantErr)

	_, doneErr := planner.waitDone(t)
	require.ErrorIs(t, doneErr, wantErr)
}

func TestAsyncWavesStopsOnError(t *testing.T) {
	ctx := context.Background()
	wantErr := errors.New("boom")

	next := AsyncRoundTripperFunc[combiner.PipelineResponse](func(Request) (Responses[combiner.PipelineResponse], error) {
		return nil, wantErr
	})

	planner := &fakePlanner{waves: [][]Request{newWaveRequests(ctx, 2), newWaveRequests(ctx, 2)}}
	_, err := drain(ctx, t, NewAsyncWaves(ctx, 0, planner, next))
	require.ErrorIs(t, err, wantErr)

	calls, doneErr := planner.waitDone(t)
	require.Equal(t, 1, calls)
	require.ErrorIs(t, doneErr, wantErr)
}

func TestAsyncWavesStopsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	started := make(chan struct{})
	next := AsyncRoundTripperFunc[combiner.PipelineResponse](func(req Request) (Responses[combiner.PipelineResponse], error) {
		close(started)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})

	planner := &fakePlanner{waves: [][]Request{newWaveRequests(ctx, 1), newWaveRequests(ctx, 1)}}
	resps := NewAsyncWaves(ctx, 0, planner, next)

	<-started
	cancel()

	_, err := drain(context.Background(), t, resps)
	require.Error(t, err)

	calls, doneErr := planner.waitDone(t)
	require.Equal(t, 1, calls)
	require.Error(t, doneErr)
}

func TestAsyncWavesDoesNotWaitForDelivery(t *testing.T) {
	ctx := context.Background()
	planner := &fakePlanner{waves: [][]Request{newWaveRequests(ctx, 2), newWaveRequests(ctx, 2)}}

	resps := NewAsyncWaves(ctx, 0, planner, okRoundTripper("x"))

	require.Eventually(t, func() bool {
		planner.mu.Lock()
		defer planner.mu.Unlock()
		return planner.calls == 2
	}, 5*time.Second, time.Millisecond)

	got, err := drain(ctx, t, resps)
	require.NoError(t, err)
	require.Len(t, got, 4)
}

func TestAsyncWavesStopsWhenContextIsCancelledWhileWaitingForASlot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	var calls atomic.Int32
	started := make(chan struct{}, 5)
	next := AsyncRoundTripperFunc[combiner.PipelineResponse](func(Request) (Responses[combiner.PipelineResponse], error) {
		calls.Add(1)
		started <- struct{}{}
		return newAsyncResponse(), nil // Next waits for ctx
	})

	planner := &fakePlanner{waves: [][]Request{newWaveRequests(context.Background(), 5)}}
	resps := NewAsyncWaves(ctx, 1, planner, next)

	<-started
	cancel()

	_, err := drain(context.Background(), t, resps)
	require.Error(t, err)
	_, doneErr := planner.waitDone(t)
	require.ErrorIs(t, doneErr, context.Canceled)
	require.Equal(t, int32(1), calls.Load())
}

func TestAsyncWavesSendsContextErrorWhenCancelledAfterAResponse(t *testing.T) {
	tests := []struct {
		name           string
		waves          []int // requests per wave
		concurrentReqs int
	}{
		{name: "between waves", waves: []int{1, 1}},
		{name: "while waiting for a slot", waves: []int{2}, concurrentReqs: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			planner := &fakePlanner{inspect: func(Request, combiner.PipelineResponse) { cancel() }}
			for _, n := range tt.waves {
				planner.waves = append(planner.waves, newWaveRequests(context.Background(), n))
			}

			_, err := drain(context.Background(), t, NewAsyncWaves(ctx, tt.concurrentReqs, planner, okRoundTripper("x")))
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestAsyncWavesSendsContextErrorWhenCancelledDuringDelivery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	planner := &fakePlanner{waves: [][]Request{newWaveRequests(context.Background(), 1)}}
	resps := NewAsyncWaves(ctx, 0, planner, okRoundTripper("x"))

	_, doneErr := planner.waitDone(t)
	require.NoError(t, doneErr)
	cancel()

	_, err := drain(context.Background(), t, resps)
	require.ErrorIs(t, err, context.Canceled)
}
