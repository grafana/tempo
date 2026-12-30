package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/gogo/protobuf/jsonpb"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/grafana/tempo/v3/pkg/model/tracediff"
	"github.com/grafana/tempo/v3/pkg/tempopb"
)

type experimentalTraceDiffCmd struct {
	TraceA string `name:"trace-a" type:"path" required:"" help:"Baseline trace JSON file"`
	TraceB string `name:"trace-b" type:"path" required:"" help:"Comparison trace JSON file"`
	Format string `help:"Output format" default:"trace-patch-v0" enum:"trace-patch-v0,trace-summary-v0-native,trace-summary-v0-composed"`
	Out    string `short:"o" type:"path" help:"File to write output to, instead of stdout" default:""`
	Pretty bool   `help:"Pretty-print JSON output"`
}

func (cmd *experimentalTraceDiffCmd) Run(_ *globalOptions) error {
	base, warningsA, err := readTraceJSONFile(cmd.TraceA, "trace-a")
	if err != nil {
		return fmt.Errorf("read trace-a: %w", err)
	}
	compare, warningsB, err := readTraceJSONFile(cmd.TraceB, "trace-b")
	if err != nil {
		return fmt.Errorf("read trace-b: %w", err)
	}
	warnings := warningsA
	warnings = append(warnings, warningsB...)

	result, err := buildTraceDiffOutput(base.Trace, compare.Trace, cmd.Format, warnings)
	if err != nil {
		return err
	}

	out := io.Writer(os.Stdout)
	var file *os.File
	if cmd.Out != "" {
		file, err = os.Create(cmd.Out)
		if err != nil {
			return fmt.Errorf("create output file: %w", err)
		}
		defer file.Close()
		out = file
	}

	enc := json.NewEncoder(out)
	if cmd.Pretty {
		enc.SetIndent("", "  ")
	}
	return enc.Encode(result)
}

func buildTraceDiffOutput(base, compare *tempopb.Trace, format string, warnings []tracediff.Warning) (any, error) {
	switch format {
	case tracediff.VersionTracePatchV0:
		result, err := tracediff.Diff(base, compare, tracediff.FormatTracePatchV0)
		if err != nil {
			return nil, err
		}
		result.Warnings = append(result.Warnings, warnings...)
		return result, nil
	case tracediff.VersionTraceSummaryV0Native:
		result, err := tracediff.Summarize(base, compare)
		if err != nil {
			return nil, err
		}
		result.Warnings = append(result.Warnings, warnings...)
		return result, nil
	case tracediff.VersionTraceSummaryV0Composed:
		result, err := tracediff.Compose(base, compare, tracediff.DefaultPatchBudgetBytes, warnings)
		if err != nil {
			return nil, err
		}
		return result, nil
	default:
		return nil, fmt.Errorf("%q: %w", format, tracediff.ErrUnsupportedFormat)
	}
}

// readTraceJSONFile reads the trace in the JSON file at path: a
// TraceByIDResponse, a trace in OTLP JSON, or a trace in the protobuf JSON
// that Tempo writes. The file must hold one JSON value with no null array
// elements. The returned response's Trace is never nil, and its Status and
// Message are set only for a TraceByIDResponse. The warnings say if the trace
// is partial; label names the file in them.
func readTraceJSONFile(path string, label string) (*tempopb.TraceByIDResponse, []tracediff.Warning, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	data, hexIDs, err := normalizeTraceJSON(data)
	if err != nil {
		return nil, nil, err
	}

	if resp, ok := unmarshalTraceByIDResponseFull(data); ok {
		var warnings []tracediff.Warning
		if resp.GetStatus() == tempopb.PartialStatus_PARTIAL {
			warnings = append(warnings, partialTraceWarning(label, path, resp.GetMessage()))
		}
		return resp, warnings, nil
	}

	tr, err := unmarshalTraceJSON(data, hexIDs)
	if err != nil {
		return nil, nil, err
	}
	return &tempopb.TraceByIDResponse{Trace: tr}, nil, nil
}

// normalizeTraceJSON checks that data is one JSON value with no null array
// elements, and returns it without its null fields: OTLP JSON allows them for
// unset fields, but the OTLP parser rejects some. hexIDs reports whether the
// trace and span IDs are hex, as in OTLP JSON, rather than base64, as in
// Tempo's JSON. For hex IDs it also renames a top-level batches, the older
// name of resourceSpans that Tempo's JSON still uses, because the OTLP parser
// reads only resourceSpans.
func normalizeTraceJSON(data []byte) (normalized []byte, hexIDs bool, err error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, false, err
	}
	if len(bytes.TrimSpace(data[dec.InputOffset():])) > 0 {
		return nil, false, errors.New("the file holds more than one JSON value: pass a file with one trace")
	}
	var walk func(v any) error
	walk = func(v any) error {
		switch v := v.(type) {
		case map[string]any:
			for key, e := range v {
				if e == nil {
					delete(v, key)
					continue
				}
				if s, ok := e.(string); ok && !hexIDs && isHexID(key, s) {
					hexIDs = true
				}
				if err := walk(e); err != nil {
					return err
				}
			}
		case []any:
			for _, e := range v {
				if e == nil {
					return errors.New("the file has a null array element")
				}
				if err := walk(e); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(doc); err != nil {
		return nil, false, err
	}
	if root, ok := doc.(map[string]any); ok && hexIDs {
		_, hasResourceSpans := root["resourceSpans"]
		_, hasSnakeCase := root["resource_spans"]
		if batches, ok := root["batches"]; ok && !hasResourceSpans && !hasSnakeCase {
			delete(root, "batches")
			root["resourceSpans"] = batches
		}
	}
	normalized, err = json.Marshal(doc)
	return normalized, hexIDs, err
}

// isHexID reports whether the JSON field key with value s is a trace or span
// ID in hex. The base64 of a 16-byte trace ID or an 8-byte span ID is shorter
// than its hex, so the length tells the two encodings apart.
func isHexID(key, s string) bool {
	var size int
	switch key {
	case "traceId", "trace_id":
		size = 16
	case "spanId", "span_id", "parentSpanId", "parent_span_id":
		size = 8
	default:
		return false
	}
	if len(s) != hex.EncodedLen(size) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// unmarshalTraceJSON parses a trace in OTLP JSON if hexIDs is set, and in
// Tempo's protobuf JSON otherwise. Both reject unknown fields, so a file that
// isn't a trace, such as OTLP logs, fails instead of reading as an empty
// trace.
func unmarshalTraceJSON(data []byte, hexIDs bool) (*tempopb.Trace, error) {
	tr := &tempopb.Trace{}
	if !hexIDs {
		if err := tempopb.UnmarshalFromJSONV1(data, tr); err != nil {
			return nil, err
		}
		return tr, nil
	}
	td, err := (&ptrace.JSONUnmarshaler{DisallowUnknownFields: true}).UnmarshalTraces(data)
	if err != nil {
		return nil, fmt.Errorf("parsing OTLP JSON: %w", err)
	}
	wire, err := (&ptrace.ProtoMarshaler{}).MarshalTraces(td)
	if err != nil {
		return nil, err
	}
	if err := tr.Unmarshal(wire); err != nil {
		return nil, err
	}
	return tr, nil
}

// unmarshalTraceByIDResponseFull parses a v2 TraceByIDResponse wrapper, returning
// the full response so callers can inspect Status/Message. It reports false when
// the bytes are not a wrapper with a populated Trace.
func unmarshalTraceByIDResponseFull(data []byte) (*tempopb.TraceByIDResponse, bool) {
	resp := &tempopb.TraceByIDResponse{}
	if err := jsonpb.Unmarshal(bytes.NewReader(data), resp); err != nil {
		return nil, false
	}
	if resp.Trace == nil {
		return nil, false
	}
	return resp, true
}

// partialTraceWarning builds the warning for a partial trace. source is a trace
// file path; detail is the optional server explanation.
func partialTraceWarning(label, source, detail string) tracediff.Warning {
	message := fmt.Sprintf("%s (%s) was returned as a partial trace and may be incomplete; the diff could be inaccurate", label, source)
	if detail != "" {
		message = fmt.Sprintf("%s: %s", message, detail)
	}
	return tracediff.Warning{Code: tracediff.WarningPartialTrace, Message: message}
}
