package cgtrace

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgwrite"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

// Options configures a tracing CG Writer. Zero values use cgwrite defaults.
type Options struct {
	KmBytes                  int
	PartBytes                int
	ChunkBytes               int
	PageBytes, AttrPageBytes int
	Zstd                     zstd.EncoderLevel
}

// Result describes a written tracing CG file.
type Result struct {
	Size      uint64
	FooterLen uint32
	Traces    uint32
	Rows      [7]uint32
}

// Writer writes one Tempo tracing CG file on top of generic cgwrite.Writer.
type Writer struct {
	fileWriter cgwrite.Writer
	rowCounts  [7]uint32
	spanByLeft map[int32][]byte
	lastID     []byte
	closed     bool
	err        error
}

var errWriterClosed = errors.New("cgtrace: writer is closed")

func defaultIfNonPositive(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

// NewWriter starts a tracing CG file on output.
func NewWriter(output io.Writer, opts Options) (*Writer, error) {
	pageBytes := defaultIfNonPositive(opts.PageBytes, cgwrite.PageBytes)
	attrPageBytes := defaultIfNonPositive(opts.AttrPageBytes, cgwrite.AttrPageBytes)
	chunkBytes := defaultIfNonPositive(opts.ChunkBytes, cgwrite.ChunkBytes)
	kmBytes := defaultIfNonPositive(opts.KmBytes, cgwrite.KmBytes)

	schema := TracingSchema(pageBytes, attrPageBytes, chunkBytes, kmBytes)
	fileWriter, err := cgwrite.New(output, schema, cgwrite.Options{
		PageBytes:     pageBytes,
		AttrPageBytes: attrPageBytes,
		ChunkBytes:    chunkBytes,
		KmBytes:       kmBytes,
		PartBytes:     opts.PartBytes,
		ZstdLevel:     opts.Zstd,
	})
	if err != nil {
		return nil, err
	}
	return &Writer{
		fileWriter: fileWriter,
		spanByLeft: make(map[int32][]byte, 64),
	}, nil
}

// BufferedBytes estimates the writer's currently buffered in-memory bytes.
func (w *Writer) BufferedBytes() int { return w.fileWriter.MemBytes() }

// Add appends one trace. Traces must arrive in non-decreasing trace-ID order.
// Once Add returns an error, the writer is poisoned and all subsequent Add/Close calls return it.
func (w *Writer) Add(trace *vparquet5.Trace) error {
	if w.closed {
		return errWriterClosed
	}
	if w.err != nil {
		return w.err
	}
	if w.rowCounts[TTraces] > 0 && bytes.Compare(trace.TraceID, w.lastID) < 0 {
		return fmt.Errorf("cgtrace: trace %x after %x: traces must be in trace-ID order", trace.TraceID, w.lastID)
	}
	err := w.addTrace(trace)
	if err != nil {
		w.err = err
	}
	return err
}

func (w *Writer) addTrace(trace *vparquet5.Trace) error {
	w.lastID = append(w.lastID[:0], trace.TraceID...)

	w.fileWriter.AppendBytes(TTraces, TrTraceID, trace.TraceID)
	w.fileWriter.AppendI64(TTraces, TrStart, int64(trace.StartTimeUnixNano))
	w.fileWriter.AppendI64(TTraces, TrEnd, int64(trace.EndTimeUnixNano))
	w.fileWriter.AppendI64(TTraces, TrDuration, int64(trace.DurationNano))
	w.fileWriter.AppendBytes(TTraces, TrRootService, []byte(trace.RootServiceName))
	w.fileWriter.AppendBytes(TTraces, TrRootSpan, []byte(trace.RootSpanName))
	w.fileWriter.AppendI32(TTraces, TrFirstStat, int32(w.rowCounts[TServiceStats]))
	w.fileWriter.AppendI32(TTraces, TrFirstResource, int32(w.rowCounts[TResources]))
	w.fileWriter.AppendI32(TTraces, TrFirstSpan, int32(w.rowCounts[TSpans]))
	w.fileWriter.AppendI32(TTraces, TrFirstScope, int32(w.rowCounts[TScopes]))
	w.fileWriter.AppendI32(TTraces, TrFirstEvent, int32(w.rowCounts[TEvents]))
	w.fileWriter.AppendI32(TTraces, TrFirstLink, int32(w.rowCounts[TLinks]))
	if err := w.fileWriter.EndRow(TTraces); err != nil {
		return err
	}
	w.rowCounts[TTraces]++

	for i := range trace.ServiceStats {
		stat := &trace.ServiceStats[i]
		w.fileWriter.AppendBytes(TServiceStats, SsServiceName, []byte(stat.ServiceName))
		w.fileWriter.AppendI32(TServiceStats, SsSpanCount, int32(stat.SpanCount))
		w.fileWriter.AppendI32(TServiceStats, SsErrorCount, int32(stat.ErrorCount))
		if err := w.fileWriter.EndRow(TServiceStats); err != nil {
			return err
		}
		w.rowCounts[TServiceStats]++
	}

	if len(w.spanByLeft) > 1024 {
		w.spanByLeft = make(map[int32][]byte)
	} else {
		clear(w.spanByLeft)
	}
	for resIdx := range trace.ResourceSpans {
		for scopeIdx := range trace.ResourceSpans[resIdx].ScopeSpans {
			spans := trace.ResourceSpans[resIdx].ScopeSpans[scopeIdx].Spans
			for spanIdx := range spans {
				if _, ok := w.spanByLeft[spans[spanIdx].NestedSetLeft]; !ok {
					w.spanByLeft[spans[spanIdx].NestedSetLeft] = spans[spanIdx].SpanID
				}
			}
		}
	}

	for resIdx := range trace.ResourceSpans {
		resourceSpans := &trace.ResourceSpans[resIdx]
		spanCount := 0
		for scopeIdx := range resourceSpans.ScopeSpans {
			spanCount += len(resourceSpans.ScopeSpans[scopeIdx].Spans)
		}
		resourceRow, firstSpanRow := w.rowCounts[TResources], int32(w.rowCounts[TSpans])
		w.fileWriter.AppendBytes(TResources, ResServiceName, []byte(resourceSpans.Resource.ServiceName))
		w.fileWriter.AppendI32(TResources, ResDropped, resourceSpans.Resource.DroppedAttributesCount)
		w.fileWriter.AppendI32(TResources, ResFirstScope, int32(w.rowCounts[TScopes]))
		w.fileWriter.AppendI32(TResources, ResFirstSpan, firstSpanRow)
		if err := w.fileWriter.EndRow(TResources); err != nil {
			return err
		}
		w.rowCounts[TResources]++
		if err := w.writeAttrs(LResource, resourceRow, []int32{firstSpanRow, int32(spanCount)}, resourceSpans.Resource.Attrs); err != nil {
			return err
		}
		for scopeIdx := range resourceSpans.ScopeSpans {
			scopeSpans := &resourceSpans.ScopeSpans[scopeIdx]
			scopeRow, scopeFirstSpan := w.rowCounts[TScopes], int32(w.rowCounts[TSpans])
			w.fileWriter.AppendBytes(TScopes, ScName, []byte(scopeSpans.Scope.Name))
			w.fileWriter.AppendBytes(TScopes, ScVersion, []byte(scopeSpans.Scope.Version))
			w.fileWriter.AppendI32(TScopes, ScDropped, scopeSpans.Scope.DroppedAttributesCount)
			w.fileWriter.AppendI32(TScopes, ScFirstSpan, scopeFirstSpan)
			if err := w.fileWriter.EndRow(TScopes); err != nil {
				return err
			}
			w.rowCounts[TScopes]++
			if err := w.writeAttrs(LScope, scopeRow, []int32{scopeFirstSpan, int32(len(scopeSpans.Spans))}, scopeSpans.Scope.Attrs); err != nil {
				return err
			}
			for spanIdx := range scopeSpans.Spans {
				if err := w.writeSpan(&scopeSpans.Spans[spanIdx]); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (w *Writer) writeSpan(span *vparquet5.Span) error {
	spanRow := w.rowCounts[TSpans]
	w.fileWriter.AppendBytes(TSpans, SpSpanID, span.SpanID)
	var derivedParent []byte
	if span.ParentID > 0 {
		derivedParent = w.spanByLeft[span.ParentID]
	}
	if bytes.Equal(span.ParentSpanID, derivedParent) {
		w.fileWriter.AppendNull(TSpans, SpParentSpanID)
	} else {
		w.fileWriter.AppendBytes(TSpans, SpParentSpanID, span.ParentSpanID)
	}
	w.fileWriter.AppendI32(TSpans, SpParentID, span.ParentID)
	w.fileWriter.AppendI32(TSpans, SpNestedLeft, span.NestedSetLeft)
	w.fileWriter.AppendI32(TSpans, SpNestedRight, span.NestedSetRight)
	w.fileWriter.AppendI32(TSpans, SpChildCount, span.ChildCount)
	w.fileWriter.AppendBytes(TSpans, SpName, []byte(span.Name))
	w.fileWriter.AppendI64(TSpans, SpKind, int64(span.Kind))
	w.fileWriter.AppendBytes(TSpans, SpTraceState, []byte(span.TraceState))
	w.fileWriter.AppendI64(TSpans, SpStart, int64(span.StartTimeUnixNano))
	w.fileWriter.AppendI64(TSpans, SpDuration, int64(span.DurationNano))
	w.fileWriter.AppendI64(TSpans, SpStatusCode, int64(span.StatusCode))
	w.fileWriter.AppendBytes(TSpans, SpStatusMessage, []byte(span.StatusMessage))
	w.fileWriter.AppendI32(TSpans, SpDroppedAttrs, span.DroppedAttributesCount)
	w.fileWriter.AppendI32(TSpans, SpDroppedEvents, span.DroppedEventsCount)
	w.fileWriter.AppendI32(TSpans, SpDroppedLinks, span.DroppedLinksCount)
	w.fileWriter.AppendI32(TSpans, SpRounded15, int32(span.StartTimeRounded15))
	w.fileWriter.AppendI32(TSpans, SpRounded60, int32(span.StartTimeRounded60))
	w.fileWriter.AppendI32(TSpans, SpRounded300, int32(span.StartTimeRounded300))
	w.fileWriter.AppendI32(TSpans, SpRounded3600, int32(span.StartTimeRounded3600))
	w.fileWriter.AppendI32(TSpans, SpFirstEvent, int32(w.rowCounts[TEvents]))
	w.fileWriter.AppendI32(TSpans, SpFirstLink, int32(w.rowCounts[TLinks]))
	if err := w.fileWriter.EndRow(TSpans); err != nil {
		return err
	}
	w.rowCounts[TSpans]++
	if err := w.writeAttrs(LSpan, spanRow, nil, span.Attrs); err != nil {
		return err
	}
	for i := range span.Events {
		event := &span.Events[i]
		eventRow := w.rowCounts[TEvents]
		w.fileWriter.AppendI64(TEvents, EvTime, int64(event.TimeSinceStartNano))
		w.fileWriter.AppendBytes(TEvents, EvName, []byte(event.Name))
		w.fileWriter.AppendI32(TEvents, EvDropped, event.DroppedAttributesCount)
		if err := w.fileWriter.EndRow(TEvents); err != nil {
			return err
		}
		w.rowCounts[TEvents]++
		if err := w.writeAttrs(LEvent, eventRow, []int32{int32(spanRow)}, event.Attrs); err != nil {
			return err
		}
	}
	for i := range span.Links {
		link := &span.Links[i]
		linkRow := w.rowCounts[TLinks]
		w.fileWriter.AppendBytes(TLinks, LnTraceID, link.TraceID)
		w.fileWriter.AppendBytes(TLinks, LnSpanID, link.SpanID)
		w.fileWriter.AppendBytes(TLinks, LnTraceState, []byte(link.TraceState))
		w.fileWriter.AppendI32(TLinks, LnDropped, link.DroppedAttributesCount)
		if err := w.fileWriter.EndRow(TLinks); err != nil {
			return err
		}
		w.rowCounts[TLinks]++
		if err := w.writeAttrs(LLink, linkRow, []int32{int32(spanRow)}, link.Attrs); err != nil {
			return err
		}
	}
	return nil
}

func toSemiValue(attr *vparquet5.Attribute) cgwrite.SemiValue {
	switch {
	case attr.ValueUnsupported != nil:
		return cgwrite.SemiUnsupported([]byte(*attr.ValueUnsupported))
	case attr.IsArray:
		switch {
		case len(attr.Value) > 0:
			items := make([][]byte, len(attr.Value))
			for i, item := range attr.Value {
				items[i] = []byte(item)
			}
			return cgwrite.SemiStrArray(items)
		case len(attr.ValueInt) > 0:
			return cgwrite.SemiIntArray(attr.ValueInt)
		case len(attr.ValueDouble) > 0:
			return cgwrite.SemiDoubleArray(attr.ValueDouble)
		case len(attr.ValueBool) > 0:
			return cgwrite.SemiBoolArray(attr.ValueBool)
		default:
			return cgwrite.SemiNone(cg.VTEmptyArr)
		}
	case len(attr.Value) > 0:
		return cgwrite.SemiStr([]byte(attr.Value[0]))
	case len(attr.ValueInt) > 0:
		return cgwrite.SemiInt(attr.ValueInt[0])
	case len(attr.ValueDouble) > 0:
		return cgwrite.SemiDouble(attr.ValueDouble[0])
	case len(attr.ValueBool) > 0:
		return cgwrite.SemiBool(attr.ValueBool[0])
	default:
		return cgwrite.SemiNone(cg.VTEmpty)
	}
}

func (w *Writer) writeAttrs(level int, rowIdx uint32, carry []int32, attrs []vparquet5.Attribute) error {
	for i := range attrs {
		if err := w.fileWriter.AddSemi(level, rowIdx, carry, attrs[i].Key, toSemiValue(&attrs[i])); err != nil {
			return err
		}
	}
	return nil
}

// Close flushes all pending buffers and writes the footer and trailer.
func (w *Writer) Close() (Result, error) {
	if w.closed {
		return Result{}, errWriterClosed
	}
	w.closed = true
	if w.err != nil {
		_, _ = w.fileWriter.Close()
		return Result{}, w.err
	}
	res, err := w.fileWriter.Close()
	if err != nil {
		return Result{}, err
	}
	return Result{
		Size:      res.Size,
		FooterLen: res.FooterLen,
		Traces:    w.rowCounts[TTraces],
		Rows:      w.rowCounts,
	}, nil
}
