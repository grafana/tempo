package vparquet5

import (
	"context"
	"errors"
	"fmt"
	"io"

	pq "github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/parquet-go/parquet-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var translateTagToAttribute = map[string]traceql.Attribute{
	LabelName:                   traceql.NewIntrinsic(traceql.IntrinsicName),
	LabelStatusCode:             traceql.NewIntrinsic(traceql.IntrinsicStatus),
	LabelTraceQLRootName:        traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan),
	LabelTraceQLRootServiceName: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService),
	LabelTraceID:                traceql.NewIntrinsic(traceql.IntrinsicTraceID),
	LabelSpanID:                 traceql.NewIntrinsic(traceql.IntrinsicSpanID),

	// Preserve behavior of v1 tag lookups which directed some attributes
	// to dedicated columns.
	LabelServiceName:      traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, LabelServiceName),
	LabelCluster:          traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, LabelCluster),
	LabelNamespace:        traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, LabelNamespace),
	LabelPod:              traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, LabelPod),
	LabelContainer:        traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, LabelContainer),
	LabelK8sNamespaceName: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, LabelK8sNamespaceName),
	LabelK8sClusterName:   traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, LabelK8sClusterName),
	LabelK8sPodName:       traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, LabelK8sPodName),
	LabelK8sContainerName: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, LabelK8sContainerName),
	LabelHTTPMethod:       traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, LabelHTTPMethod),
	LabelHTTPUrl:          traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, LabelHTTPUrl),
	LabelHTTPStatusCode:   traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, LabelHTTPStatusCode),
}

var nonTraceQLAttributes = map[string]string{
	LabelRootServiceName: columnPathRootServiceName,
	LabelRootSpanName:    columnPathRootSpanName,
}

func (b *backendBlock) SearchTags(ctx context.Context, scope traceql.AttributeScope, cb common.TagsCallback, mcb common.MetricsCallback, opts common.SearchOptions) error {
	derivedCtx, span := tracer.Start(ctx, "parquet.backendBlock.SearchTags",
		trace.WithAttributes(
			attribute.String("blockID", b.meta.BlockID.String()),
			attribute.String("tenantID", b.meta.TenantID),
			attribute.Int64("blockSize", int64(b.meta.Size_)),
		))
	defer span.End()

	if opts.AttributeIndexSize > 0 {
		before := b.attributeIndexBytesRead()
		index, expIndex, err := b.getAnyAttributeIndex(derivedCtx, opts)
		if err == nil {
			if expIndex != nil {
				err = expIndex.searchTags(scope, cb, opts)
			} else {
				err = index.searchTags(scope, cb, opts)
			}
		}
		mcb(b.attributeIndexBytesRead() - before)
		if err != nil {
			return fmt.Errorf("searching tags with attribute index: %w", err)
		}
		return nil
	}

	pf, rr, err := b.openForSearch(derivedCtx, opts)
	if err != nil {
		return fmt.Errorf("unexpected error opening parquet file: %w", err)
	}
	defer func() {
		mcb(rr.BytesRead()) // report bytes read
		span.SetAttributes(attribute.Int64("inspectedBytes", int64(rr.BytesRead())))
	}()

	return searchTags(derivedCtx, scope, cb, pf, b.meta.DedicatedColumns, opts)
}

// modify cb signature to also take in the
func searchTags(_ context.Context, scope traceql.AttributeScope, cb common.TagsCallback, pf *parquet.File, dc backend.DedicatedColumns, opts common.SearchOptions) error {
	scanColumns := func(standardKeyPath string, specialMappings map[string]string, columnMapping dedicatedColumnMapping, cb common.TagsCallback, scope traceql.AttributeScope) error {
		specialAttrIdxs := map[int]string{}

		// standard attributes
		resourceKeyIdx, _, _ := pq.GetColumnIndexByPath(pf, standardKeyPath)

		// special attributes
		for lbl, col := range specialMappings {
			idx, _, _ := pq.GetColumnIndexByPath(pf, col)
			if idx == -1 {
				continue
			}

			specialAttrIdxs[idx] = lbl
		}

		// dedicated attributes
		for attr, col := range columnMapping.items() {
			idx, _, _ := pq.GetColumnIndexByPath(pf, col.ColumnPath)
			if idx == -1 {
				continue
			}
			specialAttrIdxs[idx] = attr
		}

		// now search all row groups
		var err error
		rgs := rowGroupsFromFile(pf, opts)
		for _, rg := range rgs {
			// search all special attributes
			for idx, lbl := range specialAttrIdxs {
				cc := rg.ColumnChunks()[idx]
				err = func() error {
					pgs := cc.Pages()
					defer pgs.Close()
					for {
						pg, err := pgs.ReadPage()
						if errors.Is(err, io.EOF) || pg == nil {
							break
						}
						if err != nil {
							return err
						}

						stop := func(page parquet.Page) bool {
							defer parquet.Release(page)

							// if a special attribute has any non-null values, include it
							if page.NumNulls() < page.NumValues() {
								cb(lbl, scope)
								delete(specialAttrIdxs, idx) // remove from map so we won't search again
								return true
							}
							return false
						}(pg)
						if stop {
							break
						}
					}
					return nil
				}()
				if err != nil {
					return err
				}
			}

			cc := rg.ColumnChunks()[resourceKeyIdx]
			err = func() error {
				pgs := cc.Pages()
				defer pgs.Close()

				// normally we'd loop here calling read page for every page in the column chunk, but
				// there is only one dictionary per column chunk, so just read it from the first page
				// and be done.
				pg, err := pgs.ReadPage()
				if errors.Is(err, io.EOF) || pg == nil {
					return nil
				}
				if err != nil {
					return err
				}

				func(page parquet.Page) {
					defer parquet.Release(page)

					dict := page.Dictionary()
					if dict == nil {
						return
					}

					for i := 0; i < dict.Len(); i++ {
						s := dict.Index(int32(i)).String()
						cb(s, scope)
					}
				}(pg)

				return nil
			}()
			if err != nil {
				return err
			}
		}

		return nil
	}

	// resource
	if scope == traceql.AttributeScopeNone || scope == traceql.AttributeScopeResource {
		columnMapping := dedicatedColumnsToColumnMapping(dc, backend.DedicatedColumnScopeResource)
		err := scanColumns(FieldResourceAttrKey, traceqlResourceLabelMappings, columnMapping, cb, traceql.AttributeScopeResource)
		if err != nil {
			return err
		}
	}
	// scope
	if scope == traceql.AttributeScopeNone || scope == traceql.AttributeScopeInstrumentation {
		err := scanColumns(columnPathInstrumentationAttrKey, nil, dedicatedColumnMapping{}, cb, traceql.AttributeScopeInstrumentation)
		if err != nil {
			return err
		}
	}
	// span
	if scope == traceql.AttributeScopeNone || scope == traceql.AttributeScopeSpan {
		columnMapping := dedicatedColumnsToColumnMapping(dc, backend.DedicatedColumnScopeSpan)
		err := scanColumns(FieldSpanAttrKey, nil, columnMapping, cb, traceql.AttributeScopeSpan)
		if err != nil {
			return err
		}
	}
	// event
	if scope == traceql.AttributeScopeNone || scope == traceql.AttributeScopeEvent {
		err := scanColumns(columnPathEventAttrKey, nil, dedicatedColumnMapping{}, cb, traceql.AttributeScopeEvent)
		if err != nil {
			return err
		}
	}
	// link
	if scope == traceql.AttributeScopeNone || scope == traceql.AttributeScopeLink {
		err := scanColumns(columnPathLinkAttrKey, nil, dedicatedColumnMapping{}, cb, traceql.AttributeScopeLink)
		if err != nil {
			return err
		}
	}

	return nil
}

func (b *backendBlock) SearchTagValues(ctx context.Context, tag string, cb common.TagValuesCallback, mcb common.MetricsCallback, opts common.SearchOptions) error {
	att, ok := translateTagToAttribute[tag]
	if !ok {
		att = traceql.NewAttribute(tag)
	}

	// Wrap to v2-style
	cb2 := func(v traceql.Static) bool {
		cb(v.EncodeToString(false))
		return false
	}

	return b.SearchTagValuesV2(ctx, att, cb2, mcb, opts)
}

func (b *backendBlock) SearchTagValuesV2(ctx context.Context, tag traceql.Attribute, cb common.TagValuesCallbackV2, mcb common.MetricsCallback, opts common.SearchOptions) error {
	derivedCtx, span := tracer.Start(ctx, "parquet.backendBlock.SearchTagValuesV2",
		trace.WithAttributes(
			attribute.String("blockID", b.meta.BlockID.String()),
			attribute.String("tenantID", b.meta.TenantID),
			attribute.Int64("blockSize", int64(b.meta.Size_)),
		))
	defer span.End()

	if opts.AttributeIndexSize > 0 && tag.Intrinsic == traceql.IntrinsicNone && nonTraceQLAttributes[tag.Name] == "" {
		before := b.attributeIndexBytesRead()
		index, expIndex, err := b.getAnyAttributeIndex(derivedCtx, opts)
		if err == nil {
			if expIndex != nil {
				err = expIndex.searchTagValues(derivedCtx, tag, cb, opts)
			} else {
				_, err = index.searchTagValues(derivedCtx, tag, cb, opts)
			}
		}
		mcb(b.attributeIndexBytesRead() - before)
		if err == nil {
			return nil
		}
		if !errors.Is(err, errAttributeIndexRunSkipped) && !errors.Is(err, errExpIndexRunSkipped) {
			return fmt.Errorf("searching tag values with attribute index: %w", err)
		}
		// Fall back to Parquet for high-cardinality keys whose run payload was skipped.
	}

	pf, rr, err := b.openForSearch(derivedCtx, opts)
	if err != nil {
		return fmt.Errorf("unexpected error opening parquet file: %w", err)
	}
	// capture bytes read into metrics callback and span
	defer func() {
		mcb(rr.BytesRead()) // report bytes read
		span.SetAttributes(attribute.Int64("inspectedBytes", int64(rr.BytesRead())))
	}()

	return searchTagValues(derivedCtx, tag, cb, pf, b.meta.DedicatedColumns, opts)
}

func searchTagValues(ctx context.Context, tag traceql.Attribute, cb common.TagValuesCallbackV2, pf *parquet.File, dc backend.DedicatedColumns, opts common.SearchOptions) error {
	// Special handling for intrinsics
	if tag.Intrinsic != traceql.IntrinsicNone {
		lookup := intrinsicColumnLookups[tag.Intrinsic]
		if lookup.columnPath != "" {
			err := searchSpecialTagValues(ctx, lookup.columnPath, pf, cb, opts)
			if err != nil {
				return fmt.Errorf("unexpected error searching special tags: %w", err)
			}
		}
		return nil
	}

	// Special handling for weird non-traceql things
	if columnPath := nonTraceQLAttributes[tag.Name]; columnPath != "" {
		err := searchSpecialTagValues(ctx, columnPath, pf, cb, opts)
		if err != nil {
			return fmt.Errorf("unexpected error searching special tags: %s %w", columnPath, err)
		}
		return nil
	}

	// Search well-known attribute column if one exists and is a compatible scope.
	column := wellKnownColumnLookups[tag.Name]
	if column.columnPath != "" && (tag.Scope == column.level || tag.Scope == traceql.AttributeScopeNone) {
		err := searchSpecialTagValues(ctx, column.columnPath, pf, cb, opts)
		if err != nil {
			return fmt.Errorf("unexpected error searching special tags: %w", err)
		}
	}

	// Search dynamic dedicated attribute columns
	if tag.Scope == traceql.AttributeScopeResource || tag.Scope == traceql.AttributeScopeNone {
		resourceColumnMapping := dedicatedColumnsToColumnMapping(dc, backend.DedicatedColumnScopeResource)
		if c, ok := resourceColumnMapping.get(tag.Name); ok {
			err := searchSpecialTagValues(ctx, c.ColumnPath, pf, cb, opts)
			if err != nil {
				return fmt.Errorf("unexpected error searching special tags: %w", err)
			}
		}
	}
	if tag.Scope == traceql.AttributeScopeSpan || tag.Scope == traceql.AttributeScopeNone {
		spanColumnMapping := dedicatedColumnsToColumnMapping(dc, backend.DedicatedColumnScopeSpan)
		if c, ok := spanColumnMapping.get(tag.Name); ok {
			err := searchSpecialTagValues(ctx, c.ColumnPath, pf, cb, opts)
			if err != nil {
				return fmt.Errorf("unexpected error searching special tags: %w", err)
			}
		}
	}

	// Finally also search generic key/values
	err := searchStandardTagValues(ctx, tag, pf, cb, opts)
	if err != nil {
		return fmt.Errorf("unexpected error searching standard tags: %w", err)
	}

	return nil
}

// searchStandardTagValues searches a parquet file for "standard" tags. i.e. tags that don't have unique
// columns and are contained in labelMappings
func searchStandardTagValues(ctx context.Context, tag traceql.Attribute, pf *parquet.File, cb common.TagValuesCallbackV2, opts common.SearchOptions) error {
	rgs := rowGroupsFromFile(pf, opts)
	makeIter := makeIterFunc(ctx, rgs, pf)

	keyPred := pq.NewStringInPredicate([]string{tag.Name})

	if tag.Scope == traceql.AttributeScopeNone || tag.Scope == traceql.AttributeScopeResource {
		err := searchKeyValues(DefinitionLevelResourceAttrs,
			FieldResourceAttrKey,
			FieldResourceAttrVal,
			FieldResourceAttrValInt,
			FieldResourceAttrValDouble,
			FieldResourceAttrValBool,
			makeIter, keyPred, cb)
		if err != nil {
			return fmt.Errorf("search resource key values: %w", err)
		}
	}

	if tag.Scope == traceql.AttributeScopeNone || tag.Scope == traceql.AttributeScopeSpan {
		err := searchKeyValues(DefinitionLevelResourceSpansILSSpanAttrs,
			FieldSpanAttrKey,
			FieldSpanAttrVal,
			FieldSpanAttrValInt,
			FieldSpanAttrValDouble,
			FieldSpanAttrValBool,
			makeIter, keyPred, cb)
		if err != nil {
			return fmt.Errorf("search span key values: %w", err)
		}
	}

	if tag.Scope == traceql.AttributeScopeNone || tag.Scope == traceql.AttributeScopeInstrumentation {
		err := searchKeyValues(DefinitionLevelInstrumentationScopeAttrs,
			columnPathInstrumentationAttrKey,
			columnPathInstrumentationAttrString,
			columnPathInstrumentationAttrInt,
			columnPathInstrumentationAttrDouble,
			columnPathInstrumentationAttrBool,
			makeIter, keyPred, cb)
		if err != nil {
			return fmt.Errorf("search instrumentation key values: %w", err)
		}
	}

	if tag.Scope == traceql.AttributeScopeEvent {
		err := searchKeyValues(DefinitionLevelResourceSpansILSSpanEventAttrs,
			columnPathEventAttrKey,
			columnPathEventAttrString,
			columnPathEventAttrInt,
			columnPathEventAttrDouble,
			columnPathEventAttrBool,
			makeIter, keyPred, cb)
		if err != nil {
			return fmt.Errorf("search span key values: %w", err)
		}
	}

	if tag.Scope == traceql.AttributeScopeLink {
		err := searchKeyValues(DefinitionLevelResourceSpansILSSpanLinkAttrs,
			columnPathLinkAttrKey,
			columnPathLinkAttrString,
			columnPathLinkAttrInt,
			columnPathLinkAttrDouble,
			columnPathLinkAttrBool,
			makeIter, keyPred, cb)
		if err != nil {
			return fmt.Errorf("search span key values: %w", err)
		}
	}

	return nil
}

func searchKeyValues(definitionLevel int, keyPath, stringPath, intPath, floatPath, boolPath string, makeIter makeIterFn, keyPred pq.Predicate, cb common.TagValuesCallbackV2) error {
	skipNils := pq.NewSkipNilsPredicate()

	iter, err := pq.NewLeftJoinIterator(definitionLevel,
		// This is required
		[]pq.Iterator{makeIter(keyPath, keyPred, "")},
		[]pq.Iterator{
			// These are optional and we find matching values of all types
			makeIter(stringPath, skipNils, "string"),
			makeIter(intPath, skipNils, "int"),
			makeIter(floatPath, skipNils, "float"),
			makeIter(boolPath, skipNils, "bool"),
		}, nil)
	if err != nil {
		return fmt.Errorf("pq.NewLeftJoinIterator failed: %w", err)
	}
	defer iter.Close()

	for {
		match, err := iter.Next()
		if err != nil {
			return err
		}
		if match == nil {
			break
		}
		for _, e := range match.Entries {
			if callback(cb, e.Value) {
				// Stop
				return nil
			}
		}
	}

	return nil
}

// searchSpecialTagValues searches a parquet file for all values for the provided column. It first attempts
// to only pull all values from the column's dictionary. If this fails it falls back to scanning the entire path.
func searchSpecialTagValues(ctx context.Context, column string, pf *parquet.File, cb common.TagValuesCallbackV2, opts common.SearchOptions) error {
	pred := newReportValuesPredicate(cb)
	rgs := rowGroupsFromFile(pf, opts)

	iter := makeIterFunc(ctx, rgs, pf)(column, pred, "")
	defer iter.Close()

	// reportValuesPredicate reports values to cb as a side effect and only produces a match
	// once cb has asked to stop, so a single Next() either drains the column or returns as
	// soon as the caller is done. Either way there is nothing further to collect, and any
	// remaining row groups are dropped rather than scanned.
	if _, err := iter.Next(); err != nil {
		return fmt.Errorf("iter.Next failed: %w", err)
	}

	return nil
}
