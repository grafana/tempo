package vparquet5

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

var errAttributeIndexRunSkipped = errors.New("attribute index run skipped due to high cardinality")

func attributeIndexFileName(opts common.SearchOptions) string {
	if opts.AttributeIndexFile != "" {
		return opts.AttributeIndexFile
	}
	return AttributeIndexFileName
}

func (b *backendBlock) getAnyAttributeIndex(ctx context.Context, opts common.SearchOptions) (*attributeIndexReader, *expAttributeIndexReader, error) {
	fileName := attributeIndexFileName(opts)
	b.attributeIndexMu.Lock()
	defer b.attributeIndexMu.Unlock()
	if b.attributeIndexOpened && b.attributeIndexFile == fileName {
		return b.attributeIndex, b.expAttributeIndex, b.attributeIndexErr
	}
	b.attributeIndexOpened = true
	b.attributeIndexFile = fileName
	b.attributeIndex = nil
	b.expAttributeIndex = nil
	b.attributeIndexErr = nil

	if opts.AttributeIndexSize < 32 {
		b.attributeIndexErr = errors.New("attribute index object is too small")
		return nil, nil, b.attributeIndexErr
	}
	// Auto-detect format from the trailing 8-byte magic in a single tail read.
	tailLen := min(opts.AttributeIndexSize, uint64(64*1024))
	tailOff := opts.AttributeIndexSize - tailLen
	tail := make([]byte, int(tailLen))
	if err := b.r.ReadRange(ctx, fileName, uuid.UUID(b.meta.BlockID), b.meta.TenantID, tailOff, tail, nil); err != nil {
		b.attributeIndexErr = fmt.Errorf("reading attribute index trailer: %w", err)
		return nil, nil, b.attributeIndexErr
	}
	magic := tail[len(tail)-8:]
	if bytes.Equal(magic, []byte("TEXPEND1")) {
		idx := &expAttributeIndexReader{
			reader:     b.r,
			fileName:   fileName,
			blockID:    uuid.UUID(b.meta.BlockID),
			tenantID:   b.meta.TenantID,
			objectSize: opts.AttributeIndexSize,
			dictCache:  make(map[expKeyID]*expDecodedDict),
		}
		idx.bytesRead.Add(tailLen)
		idx.rangeReads.Add(1)
		b.expAttributeIndex, b.attributeIndexErr = idx.finishOpenFromTail(ctx, tail, tailOff)
		return nil, b.expAttributeIndex, b.attributeIndexErr
	}
	b.attributeIndex, b.attributeIndexErr = openAttributeIndexNamed(ctx, b.r, fileName, b.meta, opts.AttributeIndexSize)
	return b.attributeIndex, nil, b.attributeIndexErr
}

func (b *backendBlock) getAttributeIndex(ctx context.Context, opts common.SearchOptions) (*attributeIndexReader, error) {
	idx, _, err := b.getAnyAttributeIndex(ctx, opts)
	return idx, err
}

func (b *backendBlock) attributeIndexBytesRead() uint64 {
	b.attributeIndexMu.Lock()
	defer b.attributeIndexMu.Unlock()
	var total uint64
	if b.attributeIndex != nil {
		total += b.attributeIndex.bytesRead.Load()
	}
	if b.expAttributeIndex != nil {
		total += b.expAttributeIndex.bytesRead.Load()
	}
	return total
}

func (i *attributeIndexReader) searchTags(scope traceql.AttributeScope, callback common.TagsCallback, opts common.SearchOptions) error {
	job, err := i.job(opts)
	if err != nil {
		return err
	}
	for position := range i.directory.Flushes {
		flush := &i.directory.Flushes[position]
		traceScope, ok := attributeIndexTraceQLScope(flush.Scope)
		if !ok || !attributeIndexScopeRequested(scope, traceScope) || !job.overlaps(flush) {
			continue
		}
		inside := job.contains(flush)
		genericSeen := make(map[uint32]struct{})
		columnSeen := make(map[uint32]struct{})
		for runPosition := flush.FirstRun; runPosition < flush.FirstRun+flush.RunCount; runPosition++ {
			run := &i.directory.Runs[runPosition]
			if run.Column && !attributeIndexTagNameColumnAllowed(flush.Scope) {
				continue
			}
			if !inside && !job.runHasEntries(run) {
				continue
			}
			seen := genericSeen
			if run.Column {
				seen = columnSeen
			}
			if _, ok := seen[run.KeyID]; ok {
				continue
			}
			seen[run.KeyID] = struct{}{}
			callback(run.key, traceScope)
		}
	}
	return nil
}

func attributeIndexScopeRequested(requested, candidate traceql.AttributeScope) bool {
	return requested == traceql.AttributeScopeNone || requested == candidate
}

func attributeIndexTraceQLScope(scope attributeIndexScope) (traceql.AttributeScope, bool) {
	switch scope {
	case attributeIndexScopeResource:
		return traceql.AttributeScopeResource, true
	case attributeIndexScopeInstrumentation:
		return traceql.AttributeScopeInstrumentation, true
	case attributeIndexScopeSpan:
		return traceql.AttributeScopeSpan, true
	case attributeIndexScopeEvent:
		return traceql.AttributeScopeEvent, true
	case attributeIndexScopeLink:
		return traceql.AttributeScopeLink, true
	default:
		return traceql.AttributeScopeNone, false
	}
}

func attributeIndexTagNameColumnAllowed(scope attributeIndexScope) bool {
	return scope == attributeIndexScopeResource || scope == attributeIndexScopeSpan
}

func (i *attributeIndexReader) searchTagValues(ctx context.Context, tag traceql.Attribute, callback common.TagValuesCallbackV2, opts common.SearchOptions) (bool, error) {
	key, keyID := i.lookup(tag.Name)
	if key == nil {
		return false, nil
	}
	genericScopes, columnScopes := attributeIndexTagValueScopes(tag.Scope)
	job, err := i.job(opts)
	if err != nil {
		return false, err
	}

	for position := range i.directory.Flushes {
		flush := &i.directory.Flushes[position]
		if !job.overlaps(flush) {
			continue
		}
		inside := job.contains(flush)
		for runPosition := flush.FirstRun; runPosition < flush.FirstRun+flush.RunCount; runPosition++ {
			run := &i.directory.Runs[runPosition]
			if run.KeyID != keyID || run.ValueType == attributeIndexPresence {
				continue
			}
			if run.Column {
				if !columnScopes[run.Scope] || key.ColumnTypes[run.Scope]&(1<<run.ValueType) == 0 {
					continue
				}
			} else if !genericScopes[run.Scope] || key.GenericTypes[run.Scope]&(1<<run.ValueType) == 0 {
				continue
			}

			start, end := uint64(0), run.EntryCount
			if !inside {
				start, end = job.runSlice(run)
			}
			if start == end {
				continue
			}
			if run.Skipped {
				return false, errAttributeIndexRunSkipped
			}
			emit := func(entry attributeIndexEntry) bool {
				return callback(attributeIndexStatic(entry))
			}
			var stop bool
			if inside && run.Dictionary {
				stop, err = i.streamRunDictionary(ctx, run, emit)
			} else {
				stop, err = i.streamRun(ctx, run, start, end, emit)
			}
			if err != nil {
				return false, fmt.Errorf("reading values for attribute %q: %w", tag.Name, err)
			}
			if stop {
				return true, nil
			}
		}
	}
	return false, nil
}

func attributeIndexTagValueScopes(scope traceql.AttributeScope) (generic, column [attributeIndexScopeCount]bool) {
	switch scope {
	case traceql.AttributeScopeNone:
		generic[attributeIndexScopeResource] = true
		generic[attributeIndexScopeSpan] = true
		generic[attributeIndexScopeInstrumentation] = true
		column[attributeIndexScopeResource] = true
		column[attributeIndexScopeSpan] = true
	case traceql.AttributeScopeResource:
		generic[attributeIndexScopeResource] = true
		column[attributeIndexScopeResource] = true
	case traceql.AttributeScopeSpan:
		generic[attributeIndexScopeSpan] = true
		column[attributeIndexScopeSpan] = true
	case traceql.AttributeScopeInstrumentation:
		generic[attributeIndexScopeInstrumentation] = true
	case traceql.AttributeScopeEvent:
		generic[attributeIndexScopeEvent] = true
	case traceql.AttributeScopeLink:
		generic[attributeIndexScopeLink] = true
	}
	return generic, column
}

func attributeIndexStatic(entry attributeIndexEntry) traceql.Static {
	switch entry.valueType {
	case attributeIndexString:
		return traceql.NewStaticString(entry.stringValue)
	case attributeIndexInt:
		return traceql.NewStaticInt(int(entry.intValue))
	case attributeIndexDouble:
		return traceql.NewStaticFloat(entry.doubleValue)
	case attributeIndexBool:
		return traceql.NewStaticBool(entry.boolValue)
	default:
		return traceql.Static{}
	}
}
