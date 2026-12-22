package frontend

import (
	"encoding/binary"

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

// Wire types of the protobuf encoding.
const (
	wireVarint  = 0
	wireFixed64 = 1
	wireBytes   = 2
	wireFixed32 = 5
)

// spanPath is the path from tempopb.Trace to its spans.
var spanPath = [...]uint64{traceResourceSpansField, resourceScopeSpansField, scopeSpansSpansField}

// traceScan is what a lazy search wants to know about a marshalled tempopb.TraceByIDResponse.
type traceScan struct {
	// found is set if the response has a trace that is not empty. It is set for data that can't be
	// read, because a search that goes on for longer is always safe.
	found bool
	// ok is false if the response could not be read completely. Everything else is unreliable then.
	ok bool
	// partial is set if the trace was cut at the size limit, and spans are missing.
	partial bool
	// truncated is set if the trace has more spans than were collected.
	truncated bool

	spanCount int
	minStart  uint64 // the oldest start of the spans, only if spanCount > 0

	spanIDs   [][8]byte
	parentIDs [][8]byte // of the spans that have a parent
}

type wireField struct {
	num  uint64
	wire uint64
	val  uint64 // of varint, fixed64 and fixed32 fields
	data []byte // of length delimited fields
}

type scanner struct {
	traceScan
	maxSpans int
}

// walk calls span with every span at the end of path in b. It clears ok if b is not valid, or if a
// field on the path has the wrong wire type.
func (s *scanner) walk(b []byte, path []uint64) {
	for len(b) > 0 && s.ok && !s.truncated {
		f, rest, ok := nextField(b)
		if !ok {
			s.ok = false
			return
		}
		b = rest

		if f.num != path[0] {
			continue
		}
		if f.wire != wireBytes {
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

func (s *scanner) span(b []byte) {
	var (
		id, parent []byte
		start      uint64 // a span without start time starts in 1970, which can only extend a search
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
			if f.wire != wireBytes {
				s.ok = false
				return
			}
			id = f.data
		case spanParentIDField:
			if f.wire != wireBytes {
				s.ok = false
				return
			}
			parent = f.data
		case spanStartTimeField:
			if f.wire != wireFixed64 {
				s.ok = false
				return
			}
			start = f.val
		}
	}

	if s.spanCount >= s.maxSpans {
		s.truncated = true
		return
	}

	if s.spanCount == 0 || start < s.minStart {
		s.minStart = start
	}
	s.spanCount++

	// an id of another length would never be matched, so it is not tracked
	if len(id) == 8 {
		s.spanIDs = append(s.spanIDs, [8]byte(id))
	}
	// an all-zero parent id means that the span is a root
	if len(parent) == 8 && [8]byte(parent) != ([8]byte{}) {
		s.parentIDs = append(s.parentIDs, [8]byte(parent))
	}
}

// scanTraceByIDResponse scans a marshalled tempopb.TraceByIDResponse for the ids and the start times
// of its spans. It collects at most maxSpans spans. It is cheaper than unmarshalling the response,
// because it doesn't allocate the spans.
//
// Anything it can't read or trust is reported as a response that has a trace and is not ok. A
// search never ends early because of a response it did not understand.
func scanTraceByIDResponse(b []byte, maxSpans int) traceScan {
	sc := scanner{traceScan: traceScan{ok: true}, maxSpans: maxSpans}

	for len(b) > 0 && sc.ok && !sc.truncated {
		f, rest, ok := nextField(b)
		if !ok {
			sc.ok = false
			break
		}
		b = rest

		switch f.num {
		case responseTraceField:
			if f.wire != wireBytes {
				sc.ok = false
				continue
			}
			if len(f.data) > 0 {
				sc.found = true
				sc.walk(f.data, spanPath[:])
			}
		case responseStatusField:
			if f.wire != wireVarint {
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
	return sc.traceScan
}

// nextField reads the first field of b. It reports false if the field is not valid.
func nextField(b []byte) (f wireField, rest []byte, ok bool) {
	tag, n := binary.Uvarint(b)
	if n <= 0 {
		return f, nil, false
	}
	b = b[n:]
	f.num, f.wire = tag>>3, tag&7

	switch f.wire {
	case wireVarint:
		f.val, n = binary.Uvarint(b)
		if n <= 0 {
			return f, nil, false
		}
		return f, b[n:], true
	case wireFixed64:
		if len(b) < 8 {
			return f, nil, false
		}
		f.val = binary.LittleEndian.Uint64(b)
		return f, b[8:], true
	case wireFixed32:
		if len(b) < 4 {
			return f, nil, false
		}
		f.val = uint64(binary.LittleEndian.Uint32(b))
		return f, b[4:], true
	case wireBytes:
		length, n := binary.Uvarint(b)
		if n <= 0 || length > uint64(len(b)-n) {
			return f, nil, false
		}
		f.data = b[n : n+int(length)]
		return f, b[n+int(length):], true
	default: // groups are not used
		return f, nil, false
	}
}
