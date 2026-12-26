package main

import (
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/gogo/protobuf/jsonpb"
	"github.com/grafana/tempo/v3/pkg/model/tracediff"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	commonv1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	resourcev1 "github.com/grafana/tempo/v3/pkg/tempopb/resource/v1"
	tracev1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExperimentalTraceDiffWritesTracePatch(t *testing.T) {
	dir := t.TempDir()
	traceA := filepath.Join(dir, "trace-a.json")
	traceB := filepath.Join(dir, "trace-b.json")
	out := filepath.Join(dir, "diff.json")
	require.NoError(t, os.WriteFile(traceA, []byte(`{}`), 0o600))
	require.NoError(t, os.WriteFile(traceB, []byte(`{}`), 0o600))

	cmd := experimentalTraceDiffCmd{
		TraceA: traceA,
		TraceB: traceB,
		Format: string(tracediff.FormatTracePatchV0),
		Out:    out,
	}
	require.NoError(t, cmd.Run(nil))

	bytes, err := os.ReadFile(out)
	require.NoError(t, err)

	var result tracediff.Result
	require.NoError(t, json.Unmarshal(bytes, &result))
	require.Equal(t, tracediff.VersionTracePatchV0, result.Version)
	require.Empty(t, result.Modified)
	require.Empty(t, result.Added)
	require.Empty(t, result.Removed)
}

func TestExperimentalTraceDiffPatchEncodesNonFiniteAttributes(t *testing.T) {
	dir := t.TempDir()
	traceA := filepath.Join(dir, "trace-a.json")
	traceB := filepath.Join(dir, "trace-b.json")
	out := filepath.Join(dir, "diff.json")

	base := experimentalTraceDiffTrace(1, 100_000_000)
	base.ResourceSpans[0].ScopeSpans[0].Spans[0].Attributes = append(base.ResourceSpans[0].ScopeSpans[0].Spans[0].Attributes, experimentalTraceDiffDoubleKV("score", 1.5))
	compare := experimentalTraceDiffTrace(1, 100_000_000)
	compare.ResourceSpans[0].ScopeSpans[0].Spans[0].Attributes = append(compare.ResourceSpans[0].ScopeSpans[0].Spans[0].Attributes, experimentalTraceDiffDoubleKV("score", math.NaN()))
	writeExperimentalTraceDiffTraceFile(t, traceA, base)
	writeExperimentalTraceDiffTraceFile(t, traceB, compare)

	cmd := experimentalTraceDiffCmd{
		TraceA: traceA,
		TraceB: traceB,
		Format: string(tracediff.FormatTracePatchV0),
		Out:    out,
	}
	require.NoError(t, cmd.Run(nil))

	bytes, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Contains(t, string(bytes), `"before":1.5`)
	assert.Contains(t, string(bytes), `"after":"NaN"`)
}

func TestExperimentalTraceDiffWritesTraceSummary(t *testing.T) {
	dir := t.TempDir()
	traceAFile := filepath.Join(dir, "trace-a.json")
	traceBFile := filepath.Join(dir, "trace-b.json")
	outFile := filepath.Join(dir, "summary.json")

	writeExperimentalTraceDiffTraceFile(t, traceAFile, experimentalTraceDiffTrace(1, 100_000_000))
	writeExperimentalTraceDiffTraceFile(t, traceBFile, experimentalTraceDiffTrace(2, 150_000_000))

	cmd := experimentalTraceDiffCmd{
		TraceA: traceAFile,
		TraceB: traceBFile,
		Format: tracediff.VersionTraceSummaryV0Native,
		Out:    outFile,
	}
	require.NoError(t, cmd.Run(nil))

	bytes, err := os.ReadFile(outFile)
	require.NoError(t, err)

	var result tracediff.SummaryResult
	require.NoError(t, json.Unmarshal(bytes, &result))
	require.Equal(t, tracediff.VersionTraceSummaryV0Native, result.Version)
	require.Equal(t, "increased", result.Signals.TraceLatency)
	require.Equal(t, int64(50), result.Stats.TraceLatencyDeltaMs)
	require.Equal(t, "increased", result.Signals.SumSpanDuration)
	require.Equal(t, "checkout", result.Base.RootService)
	require.Len(t, result.Services, 1)
}

func TestExperimentalTraceDiffWritesComposed(t *testing.T) {
	dir := t.TempDir()
	traceAFile := filepath.Join(dir, "trace-a.json")
	traceBFile := filepath.Join(dir, "trace-b.json")
	outFile := filepath.Join(dir, "composed.json")

	writeExperimentalTraceDiffTraceFile(t, traceAFile, experimentalTraceDiffTrace(1, 100_000_000))
	writeExperimentalTraceDiffResponseFile(t, traceBFile, &tempopb.TraceByIDResponse{
		Trace:   experimentalTraceDiffTrace(2, 150_000_000),
		Status:  tempopb.PartialStatus_PARTIAL,
		Message: "deadline exceeded",
	})

	cmd := experimentalTraceDiffCmd{
		TraceA: traceAFile,
		TraceB: traceBFile,
		Format: tracediff.VersionTraceSummaryV0Composed,
		Out:    outFile,
	}
	require.NoError(t, cmd.Run(nil))

	bytes, err := os.ReadFile(outFile)
	require.NoError(t, err)

	var result tracediff.ComposedResult
	require.NoError(t, json.Unmarshal(bytes, &result))
	require.Equal(t, tracediff.VersionTraceSummaryV0Composed, result.Version)
	require.NotNil(t, result.Summary)
	require.Equal(t, tracediff.VersionTraceSummaryV0Native, result.Summary.Version)
	require.Nil(t, result.PatchOmitted)

	var patch tracediff.Result
	require.NoError(t, json.Unmarshal(result.Patch, &patch))
	require.Equal(t, tracediff.VersionTracePatchV0, patch.Version)
	require.Len(t, patch.Warnings, 1)
	assert.Equal(t, tracediff.WarningPartialTrace, patch.Warnings[0].Code)

	require.Len(t, result.Summary.Warnings, 1)
	assert.Equal(t, tracediff.WarningPartialTrace, result.Summary.Warnings[0].Code)
	assert.Contains(t, result.Summary.Warnings[0].Message, "trace-b")
}

func TestReadTraceJSONFileOTLPIDs(t *testing.T) {
	want := fpTrace(fpTraceID(7), shapeA...)
	path := filepath.Join(t.TempDir(), "trace.json")
	writeOTLPJSON(t, path, want)

	got, warnings, err := readTraceJSONFile(path, "trace-a")
	require.NoError(t, err)
	require.Empty(t, warnings)
	require.Len(t, got.Trace.ResourceSpans, len(want.ResourceSpans))
	for i, rs := range want.ResourceSpans {
		wantSpan := rs.ScopeSpans[0].Spans[0]
		gotSpan := got.Trace.ResourceSpans[i].ScopeSpans[0].Spans[0]
		assert.Equal(t, wantSpan.TraceId, gotSpan.TraceId, "hex trace IDs are not read as base64")
		assert.Equal(t, wantSpan.SpanId, gotSpan.SpanId)
		assert.Equal(t, hex.EncodeToString(wantSpan.ParentSpanId), hex.EncodeToString(gotSpan.ParentSpanId))
		assert.Equal(t, wantSpan.Name, gotSpan.Name)
	}
}

// TestReadTraceJSONFileOTLPNullFields checks that OTLP JSON with null fields,
// which mean unset, still has its hex IDs read as hex.
func TestReadTraceJSONFileOTLPNullFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"cart"}}]},"scopeSpans":[{"spans":[
		{"traceId":"0102030405060708090a0b0c0d0e0f10","spanId":"0102030405060708","parentSpanId":null,"flags":null,"name":"root","startTimeUnixNano":1000000000000000001,"endTimeUnixNano":"1000000000000000003"},
		{"traceId":"0102030405060708090a0b0c0d0e0f10","spanId":"1112131415161718","parentSpanId":"0102030405060708","name":"child"}
	]}]}]}`), 0o600))

	got, _, err := readTraceJSONFile(path, "trace-a")
	require.NoError(t, err)
	spans := got.Trace.ResourceSpans[0].ScopeSpans[0].Spans
	require.Len(t, spans, 2)
	assert.Equal(t, "0102030405060708090a0b0c0d0e0f10", hex.EncodeToString(spans[0].TraceId))
	assert.Equal(t, "0102030405060708", hex.EncodeToString(spans[0].SpanId))
	assert.Empty(t, spans[0].ParentSpanId)
	assert.Equal(t, uint64(1000000000000000001), spans[0].StartTimeUnixNano, "large numbers keep their precision")
	assert.Equal(t, uint64(1000000000000000003), spans[0].EndTimeUnixNano)
	assert.Equal(t, "0102030405060708", hex.EncodeToString(spans[1].ParentSpanId))
}

// TestReadTraceJSONFileBatchesHexIDs checks that a file with Tempo's older
// top-level batches and hex IDs keeps its spans.
func TestReadTraceJSONFileBatchesHexIDs(t *testing.T) {
	got, _, err := readTraceJSONFile("../../pkg/tempopb/trace.json", "trace-a")
	require.NoError(t, err)
	require.Len(t, got.Trace.ResourceSpans, 1)
	scopeSpans := got.Trace.ResourceSpans[0].ScopeSpans
	require.Len(t, scopeSpans, 1)
	assert.Equal(t, "my.library", scopeSpans[0].Scope.Name)
	require.NotEmpty(t, scopeSpans[0].Spans)
	span := scopeSpans[0].Spans[0]
	assert.Equal(t, "5b8efff798038103d269b633813fc60c", hex.EncodeToString(span.TraceId))
	assert.Equal(t, "eee19b7ec3c1b174", hex.EncodeToString(span.SpanId))
	assert.Equal(t, "eee19b7ec3c1b173", hex.EncodeToString(span.ParentSpanId))
}

func TestReadTraceJSONFileRejects(t *testing.T) {
	for _, tc := range []struct {
		name, data, wantErr string
	}{
		{"null span", `{"resourceSpans":[{"scopeSpans":[{"spans":[null]}]}]}`, "null array element"},
		{"null span in older JSON", `{"batches":[{"scopeSpans":[{"spans":[null]}]}]}`, "null array element"},
		{"null span in a response", `{"trace":{"resourceSpans":[{"scopeSpans":[{"spans":[null]}]}]}}`, "null array element"},
		{"null resource spans", `{"resourceSpans":[null]}`, "null array element"},
		{"two records", "{\"resourceSpans\":[]}\n{\"resourceSpans\":[]}\n", "more than one JSON value"},
		{"OTLP logs", `{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"traceId":"0102030405060708090a0b0c0d0e0f10","spanId":"0102030405060708"}]}]}]}`, `unknown field "resourceLogs"`},
		{"a span on its own", `{"traceId":"0102030405060708090a0b0c0d0e0f10","spanId":"0102030405060708","name":"root"}`, "unknown field"},
		{"spans under instrumentationLibrarySpans", `{"resourceSpans":[{"instrumentationLibrarySpans":[{"spans":[{"traceId":"0102030405060708090a0b0c0d0e0f10","spanId":"0102030405060708"}]}]}]}`, `unknown field "instrumentationLibrarySpans"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "trace.json")
			require.NoError(t, os.WriteFile(path, []byte(tc.data), 0o600))
			_, _, err := readTraceJSONFile(path, "trace-a")
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestExperimentalTraceDiffSummaryWarnsOnPartialTraceFile(t *testing.T) {
	dir := t.TempDir()
	traceAFile := filepath.Join(dir, "trace-a.json")
	traceBFile := filepath.Join(dir, "trace-b.json")
	outFile := filepath.Join(dir, "summary.json")

	writeExperimentalTraceDiffTraceFile(t, traceAFile, experimentalTraceDiffTrace(1, 100_000_000))
	writeExperimentalTraceDiffResponseFile(t, traceBFile, &tempopb.TraceByIDResponse{
		Trace:   experimentalTraceDiffTrace(2, 150_000_000),
		Status:  tempopb.PartialStatus_PARTIAL,
		Message: "deadline exceeded",
	})

	cmd := experimentalTraceDiffCmd{
		TraceA: traceAFile,
		TraceB: traceBFile,
		Format: tracediff.VersionTraceSummaryV0Native,
		Out:    outFile,
	}
	require.NoError(t, cmd.Run(nil))

	bytes, err := os.ReadFile(outFile)
	require.NoError(t, err)

	var result tracediff.SummaryResult
	require.NoError(t, json.Unmarshal(bytes, &result))
	require.Equal(t, tracediff.VersionTraceSummaryV0Native, result.Version)
	require.Len(t, result.Warnings, 1)
	assert.Equal(t, tracediff.WarningPartialTrace, result.Warnings[0].Code)
	assert.Contains(t, result.Warnings[0].Message, "trace-b")
	assert.Contains(t, result.Warnings[0].Message, "deadline exceeded")
}

func writeExperimentalTraceDiffTraceFile(t *testing.T, path string, trace *tempopb.Trace) {
	t.Helper()
	data, err := tempopb.MarshalToJSONV1(trace)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func writeExperimentalTraceDiffResponseFile(t *testing.T, path string, resp *tempopb.TraceByIDResponse) {
	t.Helper()
	data, err := (&jsonpb.Marshaler{}).MarshalToString(resp)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
}

func experimentalTraceDiffTrace(traceID byte, durationNanos uint64) *tempopb.Trace {
	const startNanos = uint64(1_700_000_000_000_000_000)
	return &tempopb.Trace{
		ResourceSpans: []*tracev1.ResourceSpans{
			{
				Resource: &resourcev1.Resource{
					Attributes: []*commonv1.KeyValue{experimentalTraceDiffStringKV("service.name", "checkout")},
				},
				ScopeSpans: []*tracev1.ScopeSpans{
					{Spans: []*tracev1.Span{
						{
							TraceId:           experimentalTraceDiffTraceID(traceID),
							SpanId:            []byte{traceID},
							Name:              "GET /checkout",
							Kind:              tracev1.Span_SPAN_KIND_SERVER,
							StartTimeUnixNano: startNanos,
							EndTimeUnixNano:   startNanos + durationNanos,
						},
					}},
				},
			},
		},
	}
}

func experimentalTraceDiffTraceID(id byte) []byte {
	traceID := make([]byte, 16)
	traceID[15] = id
	return traceID
}

func experimentalTraceDiffStringKV(key, value string) *commonv1.KeyValue {
	return &commonv1.KeyValue{
		Key: key,
		Value: &commonv1.AnyValue{
			Value: &commonv1.AnyValue_StringValue{StringValue: value},
		},
	}
}

func experimentalTraceDiffDoubleKV(key string, value float64) *commonv1.KeyValue {
	return &commonv1.KeyValue{
		Key: key,
		Value: &commonv1.AnyValue{
			Value: &commonv1.AnyValue_DoubleValue{DoubleValue: value},
		},
	}
}
