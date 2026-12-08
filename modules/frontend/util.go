package frontend

import (
	"context"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/tempo/v3/modules/frontend/pipeline"
	"github.com/grafana/tempo/v3/modules/frontend/querybudget"
	"github.com/grafana/tempo/v3/pkg/validation"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// extractTenant extracts tenant ID from request context and returns HTTP error response if extraction fails
func extractTenant(req *http.Request, logger log.Logger) (string, *http.Response) {
	tenant, err := validation.ExtractValidTenantIDs(req.Context())
	if err != nil {
		level.Error(logger).Log("msg", "failed to extract tenant id", "err", err)
		return "", &http.Response{
			StatusCode: http.StatusBadRequest,
			Status:     http.StatusText(http.StatusBadRequest),
			Body:       io.NopCloser(strings.NewReader(err.Error())),
		}
	}
	return tenant, nil
}

func acceptAllBlocks(_ *backend.BlockMeta) bool { return true }

func isRF1Block(m *backend.BlockMeta) bool {
	return m.ReplicationFactor == backend.MetricsGeneratorReplicationFactor
}

// setQueryShapeSpanAttrs stamps the query-shape attributes on the given span.
func setQueryShapeSpanAttrs(span trace.Span, qs pipeline.QueryShape) {
	span.SetAttributes(
		attribute.String("query_type", qs.Type),
		attribute.Int("query_weight", qs.Weight),
		attribute.Int("query_sub_queries", qs.SubQueries),
		attribute.Int("query_conditions", qs.Conditions),
		attribute.Int("query_regex_conditions", qs.RegexConditions),
		attribute.Bool("query_has_or", qs.HasOr),
		attribute.Bool("query_needs_full_trace", qs.NeedsFullTrace),
		attribute.Bool("query_select_all", qs.SelectAll),
	)
}

// recordResult logs the response fields and mirrors them as span attributes.
// Every entry in additionalMetrics is appended as a log key/value (keys sorted).
// The estimated bytes of the jobs of the query are appended as estimated_bytes, if the context has a cell, and
// query_budget if the query budget rejected the query or would have rejected it in dry run.
// Pass nil when the response has no AdditionalMetrics.
//
//nolint:revive // logger first to match logWithShape's calling convention: recordResult(level.Info(logger), ctx, ...)
func recordResult(logger log.Logger, ctx context.Context, additionalMetrics map[string]int64, fields ...any) {
	for _, k := range slices.Sorted(maps.Keys(additionalMetrics)) {
		fields = append(fields, k, additionalMetrics[k])
	}
	if estimatedBytes, ok := pipeline.EstimatedBytesFromContext(ctx); ok {
		fields = append(fields, "estimated_bytes", estimatedBytes)
	}
	if d := pipeline.QueryBudgetDecisionFromContext(ctx); d.Outcome != querybudget.OutcomeAdmitted {
		fields = append(fields, "query_budget", d.Outcome.String())
	}
	logWithShape(logger, ctx, fields...)
	setSpanAttrsWithShape(ctx, fields...)
}

// setSpanAttrsWithShape mirrors response log fields plus query-shape fields as
// attributes on the span in ctx, if one is recording.
func setSpanAttrsWithShape(ctx context.Context, fields ...any) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}

	attrs := make([]attribute.KeyValue, 0, len(fields)/2)
	for i := 0; i+1 < len(fields); i += 2 {
		key, ok := fields[i].(string)
		// skip log field keys that are redundant on a span: the span has its own
		// name, trace ID and duration, and the server middleware records the
		// tenant, status code and path.
		if !ok || key == "msg" || key == "traceID" || key == "tenant" ||
			key == "duration_seconds" || key == "status_code" || key == "path" {
			continue
		}
		if attr, ok := spanAttr(key, fields[i+1]); ok {
			attrs = append(attrs, attr)
		}
	}
	span.SetAttributes(attrs...)

	if qs, ok := pipeline.QueryShapeFromContext(ctx); ok {
		setQueryShapeSpanAttrs(span, qs)
	}
}

// spanAttr converts one log field value to a span attribute. ok=false for nil values.
func spanAttr(key string, val any) (attribute.KeyValue, bool) {
	switch v := val.(type) {
	case nil:
		return attribute.KeyValue{}, false
	case string:
		return attribute.String(key, v), true
	case bool:
		return attribute.Bool(key, v), true
	case int:
		return attribute.Int(key, v), true
	case int64:
		return attribute.Int64(key, v), true
	case uint32:
		return attribute.Int64(key, int64(v)), true
	case uint64:
		// OTel attributes don't support uint64; cast to int64 when safe, otherwise fall back to string.
		if v > ^uint64(0)>>1 {
			return attribute.String(key, fmt.Sprint(v)), true
		}
		return attribute.Int64(key, int64(v)), true //nolint:gosec // G115
	case float64:
		return attribute.Float64(key, v), true
	case error:
		return attribute.String(key, v.Error()), true
	default:
		return attribute.String(key, fmt.Sprint(v)), true
	}
}

type requestHeaderFieldsCtxKey struct{}

func withRequestHeaderFields(ctx context.Context, fields []any) context.Context {
	if len(fields) == 0 {
		return ctx
	}
	return context.WithValue(ctx, requestHeaderFieldsCtxKey{}, fields)
}

func requestHeaderFieldsFromContext(ctx context.Context) []any {
	fields, _ := ctx.Value(requestHeaderFieldsCtxKey{}).([]any)
	return fields
}

// logWithShape emits a per-query response log line with query-shape fields
// appended when a shape is stamped on the context, followed by the request
// header fields configured with log_query_request_headers. The caller picks the level
// by wrapping the logger, e.g. logWithShape(level.Info(logger), ctx, ...).
//
//nolint:revive // logger comes first so callers can write logWithShape(level.Info(logger), ctx, ...).
func logWithShape(logger log.Logger, ctx context.Context, fields ...any) {
	qs, hasShape := pipeline.QueryShapeFromContext(ctx)
	headerFields := requestHeaderFieldsFromContext(ctx)
	if !hasShape && len(headerFields) == 0 {
		_ = logger.Log(fields...)
		return
	}
	out := make([]any, 0, len(fields)+16+len(headerFields))
	out = append(out, fields...)
	if hasShape {
		out = append(
			out,
			"query_type", qs.Type,
			"query_weight", qs.Weight,
			"query_sub_queries", qs.SubQueries,
			"query_conditions", qs.Conditions,
			"query_regex_conditions", qs.RegexConditions,
			"query_has_or", qs.HasOr,
			"query_needs_full_trace", qs.NeedsFullTrace,
			"query_select_all", qs.SelectAll,
		)
	}
	out = append(out, headerFields...)
	_ = logger.Log(out...)
}

// ceilSeconds rounds d up to whole seconds, or down where rounding up would overflow.
func ceilSeconds(d time.Duration) time.Duration {
	t := d.Truncate(time.Second)
	if t < d && t <= math.MaxInt64-time.Second {
		t += time.Second
	}
	return t
}

// unixNanoTime converts a request timestamp without wrapping past math.MaxInt64.
func unixNanoTime(ns uint64) time.Time {
	return time.Unix(int64(ns/uint64(time.Second)), int64(ns%uint64(time.Second)))
}
