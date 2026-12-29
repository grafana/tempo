package frontend

import (
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/grafana/tempo/v3/pkg/tempopb"
)

// Field numbers of the messages of tempopb.TraceByIDResponse, see tempo.proto and trace.proto.
const (
	responseTraceField      = 1 // tempopb.TraceByIDResponse.trace
	responseStatusField     = 3 // tempopb.TraceByIDResponse.status
	traceResourceSpansField = 1 // tempopb.Trace.resource_spans
	resourceScopeSpansField = 2 // ResourceSpans.scope_spans
	scopeSpansSpansField    = 2 // ScopeSpans.spans
	spanIDField             = 2 // Span.span_id
	spanParentIDField       = 4 // Span.parent_span_id
	spanStartTimeField      = 7 // Span.start_time_unix_nano
)

// spanPath is the path from tempopb.Trace to its spans.
var spanPath = [...]protowire.Number{traceResourceSpansField, resourceScopeSpansField, scopeSpansSpansField}

// traceScan is what a lazy search wants to know about a marshalled tempopb.TraceByIDResponse.
type traceScan struct {
	// found is set if the trace is not empty, or if the data can't be read.
	found bool
	// ok is false if the response could not be read completely. The rest is unreliable then.
	ok      bool
	partial bool

	spanCount int
	minStart  uint64 // the oldest start of the spans, only if spanCount > 0

	spanIDs   [][8]byte
	parentIDs [][8]byte // of the spans that have a parent
}

type wireField struct {
	num  protowire.Number
	typ  protowire.Type
	val  uint64 // of varint and fixed64 fields
	data []byte // of length delimited fields
}

// walk calls span for every span at the end of path in b. It clears ok on invalid data.
func (s *traceScan) walk(b []byte, path []protowire.Number) {
	for len(b) > 0 && s.ok {
		f, rest, ok := nextField(b)
		if !ok {
			s.ok = false
			return
		}
		b = rest

		if f.num != path[0] {
			continue
		}
		if f.typ != protowire.BytesType {
			s.ok = false
			return
		}
		if len(path) == 1 {
			s.span(f.data)
		} else {
			s.walk(f.data, path[1:])
		}
	}
}

func (s *traceScan) span(b []byte) {
	var (
		id, parent []byte
		start      uint64 // no start time means 1970, which only extends a search
	)

	for len(b) > 0 {
		f, rest, ok := nextField(b)
		if !ok {
			s.ok = false
			return
		}
		b = rest

		switch f.num {
		case spanIDField:
			if f.typ != protowire.BytesType {
				s.ok = false
				return
			}
			id = f.data
		case spanParentIDField:
			if f.typ != protowire.BytesType {
				s.ok = false
				return
			}
			parent = f.data
		case spanStartTimeField:
			if f.typ != protowire.Fixed64Type {
				s.ok = false
				return
			}
			start = f.val
		}
	}

	if s.spanCount == 0 || start < s.minStart {
		s.minStart = start
	}
	s.spanCount++

	// ids of another length can never be matched
	if len(id) == 8 {
		s.spanIDs = append(s.spanIDs, [8]byte(id))
	}
	// an all-zero parent id is a root
	if len(parent) == 8 && [8]byte(parent) != ([8]byte{}) {
		s.parentIDs = append(s.parentIDs, [8]byte(parent))
	}
}

// scanTraceByIDResponse scans a marshalled tempopb.TraceByIDResponse for the ids and start times of
// its spans. It is cheaper than unmarshalling. Data it can't read is reported as a trace with ok
// false, so a search never ends early because of it.
func scanTraceByIDResponse(b []byte) traceScan {
	sc := traceScan{ok: true}

	for len(b) > 0 && sc.ok {
		f, rest, ok := nextField(b)
		if !ok {
			sc.ok = false
			break
		}
		b = rest

		switch f.num {
		case responseTraceField:
			if f.typ != protowire.BytesType {
				sc.ok = false
				continue
			}
			if len(f.data) > 0 {
				sc.found = true
				sc.walk(f.data, spanPath[:])
			}
		case responseStatusField:
			if f.typ != protowire.VarintType {
				sc.ok = false
				continue
			}
			sc.partial = f.val == uint64(tempopb.PartialStatus_PARTIAL)
		}
	}

	if !sc.ok {
		// can't tell, so a search has to assume that the response has a trace
		sc.found = true
	}
	return sc
}

// nextField reads the first field of b. It reports false if the field is not valid.
func nextField(b []byte) (f wireField, rest []byte, ok bool) {
	num, typ, n := protowire.ConsumeTag(b)
	if n < 0 {
		return f, nil, false
	}
	b = b[n:]
	f.num, f.typ = num, typ

	switch typ {
	case protowire.VarintType:
		f.val, n = protowire.ConsumeVarint(b)
	case protowire.Fixed64Type:
		f.val, n = protowire.ConsumeFixed64(b)
	case protowire.BytesType:
		f.data, n = protowire.ConsumeBytes(b)
	default: // fixed32 and groups are not needed
		n = protowire.ConsumeFieldValue(num, typ, b)
	}
	if n < 0 {
		return f, nil, false
	}
	return f, b[n:], true
}
