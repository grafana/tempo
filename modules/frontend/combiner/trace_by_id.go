package combiner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level" //nolint:all //deprecated
	"github.com/gogo/protobuf/proto"
	"github.com/grafana/tempo/v3/pkg/api"
	tempo_io "github.com/grafana/tempo/v3/pkg/io"
	"github.com/grafana/tempo/v3/pkg/model/trace"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	internalErrorMsg = "internal error"
)

type TraceByIDCombiner struct {
	mu                       sync.Mutex
	serviceGraphPresentation *tempopb.ServiceGraphPresentation

	c           *trace.Combiner
	contentType api.MarshallingFormat

	code          int
	statusMessage string
	retryAfter    string // the Retry-After header of the response that set an error code

	MetricsCombiner *TraceByIDMetricsCombiner

	traceRedactor TraceRedactor
	logger        log.Logger
}

// SetServiceGraphPresentation sets response-only hints before collecting backend responses.
func (c *TraceByIDCombiner) SetServiceGraphPresentation(p *tempopb.ServiceGraphPresentation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.serviceGraphPresentation = p
}

// NewTraceByID returns a trace id combiner. The trace by id combiner has a few different behaviors then the others
// - 404 is a valid response code. if all downstream jobs return 404 then it will return 404 with no body
// - translate tempopb.TraceByIDResponse to tempopb.Trace. all other combiners pass the same object through
// - runs the zipkin dedupe logic on the fully combined trace
// - encode the returned trace as either json or proto depending on the request
func NewTraceByID(maxBytes int, contentType api.MarshallingFormat, traceRedactor TraceRedactor, logger log.Logger, opts ...Option) Combiner {
	return &TraceByIDCombiner{
		c:               trace.NewCombiner(maxBytes, false),
		code:            http.StatusNotFound,
		contentType:     contentType,
		MetricsCombiner: NewTraceByIDMetricsCombiner(opts...),
		traceRedactor:   traceRedactor,
		logger:          logger,
	}
}

func NewTypedTraceByID(maxBytes int, contentType api.MarshallingFormat, traceRedactor TraceRedactor, logger log.Logger, opts ...Option) *TraceByIDCombiner {
	return NewTraceByID(maxBytes, contentType, traceRedactor, logger, opts...).(*TraceByIDCombiner)
}

func (c *TraceByIDCombiner) AddResponse(r PipelineResponse) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.shouldQuit() {
		return nil
	}

	res := r.HTTPResponse()
	if res.StatusCode == http.StatusNotFound {
		// 404s are not considered errors, but the querier still reports the bytes it read
		// while finding nothing.
		c.combineNotFoundMetrics(r)
		return nil
	}
	c.code = res.StatusCode

	if res.StatusCode != http.StatusOK {
		bytesMsg, err := io.ReadAll(res.Body)
		if err != nil {
			return fmt.Errorf("error reading response body: %w", err)
		}
		c.statusMessage = string(bytesMsg)
		c.retryAfter = res.Header.Get(api.HeaderRetryAfter)
		return nil
	}

	resp, err := decodeResponse(res)
	if err != nil {
		c.statusMessage = internalErrorMsg
		return err
	}

	// Combine the metrics first, the bytes were read even if the trace can't be consumed
	c.MetricsCombiner.Combine(resp.Metrics, r)

	// Consume the trace
	_, err = c.c.Consume(resp.Trace)
	if errors.Is(err, trace.ErrTraceTooLarge) {
		c.code = http.StatusUnprocessableEntity
		c.statusMessage = fmt.Sprint(err)
		return nil
	}

	return err
}

// combineNotFoundMetrics adds the metrics carried by a 404 response, if any. Queriers answer
// 404 with an encoded TraceByIDResponse that has no trace but still has metrics. A missing or
// undecodable body is logged and otherwise ignored because 404s are not errors.
func (c *TraceByIDCombiner) combineNotFoundMetrics(r PipelineResponse) {
	res := r.HTTPResponse()
	if res.Body == nil {
		return
	}

	resp, err := decodeResponse(res)
	if err != nil {
		level.Debug(c.logger).Log("msg", "trace by id: failed to decode the body of a 404 response, its bytes are not counted", "err", err)
		return
	}
	if resp.Metrics == nil {
		level.Debug(c.logger).Log("msg", "trace by id: 404 response has no metrics, its bytes are not counted")
		return
	}

	c.MetricsCombiner.Combine(resp.Metrics, r)
}

// Result returns the combined trace, or nil if none was found.
func (c *TraceByIDCombiner) Result() *tempopb.Trace {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, _ := c.c.Result()
	return t
}

func (c *TraceByIDCombiner) HTTPFinal(ctx context.Context) (resp *http.Response, err error) {
	ctx, span := tracer.Start(ctx, "combiner.HTTPFinal")
	defer func() {
		if err != nil {
			span.SetStatus(codes.Error, "response finalization failed")
		} else if resp != nil && (resp.StatusCode == http.StatusOK || resp.Body == http.NoBody) {
			span.SetAttributes(attribute.Int64("response_bytes", resp.ContentLength))
		}
		span.End()
	}()

	c.mu.Lock()
	defer c.mu.Unlock()

	statusCode := c.code
	traceResult, _ := c.c.Result()

	if statusCode != http.StatusOK {
		return &http.Response{
			StatusCode: statusCode,
			Body:       io.NopCloser(strings.NewReader(c.statusMessage)),
			Header:     retryAfterHeader(c.retryAfter),
		}, nil
	}

	// if we have no trace result just substitute and return an empty trace
	if traceResult == nil {
		traceResult = &tempopb.Trace{}
	}

	traceResult = deduplicateTrace(ctx, traceResult)
	if c.traceRedactor != nil {
		if err := redactTrace(ctx, traceResult, c.traceRedactor); err != nil {
			if errors.Is(err, ErrTraceHidden) {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       http.NoBody,
					Header:     http.Header{},
				}, nil
			}
			return &http.Response{}, fmt.Errorf("trace redactor error: %w", err)
		}
	}

	trace.ReconcileServiceGraphEdges(traceResult)
	traceResult.ServiceGraphPresentation = c.serviceGraphPresentation

	// marshal in the requested format
	encoding := "json"
	if c.contentType == api.MarshallingFormatProtobuf {
		encoding = "protobuf"
	}
	span.SetAttributes(
		attribute.String("format", encoding),
		attribute.Int("span_count", countTraceSpans(traceResult)),
	)
	span.AddEvent("trace.marshal.start")
	var buff []byte

	if c.contentType == api.MarshallingFormatProtobuf {
		buff, err = proto.Marshal(traceResult)
	} else {
		buff, err = tempopb.MarshalToJSONV1(traceResult)
	}
	if err != nil {
		span.SetStatus(codes.Error, "trace marshalling failed")
	}
	span.SetAttributes(attribute.Int("response_bytes", len(buff)))
	span.AddEvent("trace.marshal.done")
	if err != nil {
		return &http.Response{}, fmt.Errorf("error marshalling response: %w content type: %s", err, c.contentType)
	}

	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			api.HeaderContentType: {string(c.contentType)},
		},
		Body:          io.NopCloser(bytes.NewReader(buff)),
		ContentLength: int64(len(buff)),
	}, nil
}

func (c *TraceByIDCombiner) StatusCode() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.code
}

// ShouldQuit returns true if the response should be returned early.
func (c *TraceByIDCombiner) ShouldQuit() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shouldQuit()
}

func (c *TraceByIDCombiner) shouldQuit() bool {
	if c.code/100 == 5 { // Bail on 5xx
		return true
	}

	// test special case for 404
	if c.code == http.StatusNotFound {
		return false
	}

	// test special case for 422
	if c.code == http.StatusUnprocessableEntity {
		return true
	}

	// bail on other 400s
	if c.code/100 == 4 {
		return true
	}

	// 2xx and 404 are OK
	return false
}

// decodeResponse reads and unmarshals the body of a response of a querier job.
func decodeResponse(res *http.Response) (*tempopb.TraceByIDResponse, error) {
	buff, err := tempo_io.ReadAllWithEstimate(res.Body, res.ContentLength)
	_ = res.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("error reading response body: %w", err)
	}

	resp := &tempopb.TraceByIDResponse{}
	if err = resp.Unmarshal(buff); err != nil {
		return nil, fmt.Errorf("error unmarshalling response body: %w", err)
	}

	return resp, nil
}
