package vcg1

import (
	"context"

	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/qplan"
)

func (block *backendBlock) Fetch(ctx context.Context, req traceql.FetchSpansRequest, opts common.SearchOptions) (traceql.FetchSpansResponse, error) {
	request, err := block.request(ctx, opts)
	if err != nil {
		return traceql.FetchSpansResponse{}, err
	}
	return qplan.Fetch(ctx, request, req)
}

func (block *backendBlock) FetchSpans(ctx context.Context, req traceql.FetchSpansRequest, opts common.SearchOptions) (traceql.FetchSpansOnlyResponse, error) {
	request, err := block.request(ctx, opts)
	if err != nil {
		return traceql.FetchSpansOnlyResponse{}, err
	}
	return qplan.FetchSpans(ctx, request, req)
}

func (block *backendBlock) SearchTags(ctx context.Context, scope traceql.AttributeScope, callback common.TagsCallback, metricsCallback common.MetricsCallback, opts common.SearchOptions) error {
	request, err := block.request(ctx, opts)
	if err != nil {
		return err
	}
	return qplan.SearchTags(ctx, request, scope, callback, metricsCallback)
}

func (block *backendBlock) SearchTagValues(ctx context.Context, tagName string, callback common.TagValuesCallback, metricsCallback common.MetricsCallback, opts common.SearchOptions) error {
	request, err := block.request(ctx, opts)
	if err != nil {
		return err
	}
	return qplan.SearchTagValues(ctx, request, tagName, callback, metricsCallback)
}

func (block *backendBlock) SearchTagValuesV2(ctx context.Context, attribute traceql.Attribute, callback common.TagValuesCallbackV2, metricsCallback common.MetricsCallback, opts common.SearchOptions) error {
	request, err := block.request(ctx, opts)
	if err != nil {
		return err
	}
	return qplan.SearchTagValuesV2(ctx, request, attribute, callback, metricsCallback)
}

func (block *backendBlock) FetchTagNames(ctx context.Context, req traceql.FetchTagsRequest, callback traceql.FetchTagsCallback, metricsCallback common.MetricsCallback, opts common.SearchOptions) error {
	request, err := block.request(ctx, opts)
	if err != nil {
		return err
	}
	return qplan.FetchTagNames(ctx, request, req, callback, metricsCallback)
}

func (block *backendBlock) FetchTagValues(ctx context.Context, req traceql.FetchTagValuesRequest, callback traceql.FetchTagValuesCallback, metricsCallback common.MetricsCallback, opts common.SearchOptions) error {
	request, err := block.request(ctx, opts)
	if err != nil {
		return err
	}
	return qplan.FetchTagValues(ctx, request, req, callback, metricsCallback)
}
