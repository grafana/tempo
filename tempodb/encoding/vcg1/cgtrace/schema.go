// Package cgtrace implements Tempo's tracing schema, writer, and readers (OTLP, TraceIterator,
// TraceByID, tag lookups, and query-planning helpers) on top of the generic cgfile and cgwrite
// packages.
package cgtrace

import (
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
)

// Tracing table IDs (0..6 are structured tables; 7..16 are virtual row-major semi-structured
// entry/element tables, 2 per attribute level).
const (
	TTraces = iota
	TServiceStats
	TResources
	TScopes
	TSpans
	TEvents
	TLinks

	NumTables = 17
	NumLevels = 5
)

// Attribute levels (keymap indices 0..4).
const (
	LResource = iota
	LScope
	LSpan
	LEvent
	LLink
)

// OwnerTable is the structured table of each attribute level.
var OwnerTable = [NumLevels]int{TResources, TScopes, TSpans, TEvents, TLinks}

// AttrsTable is the virtual row-major attribute entry table of level l.
func AttrsTable(l int) int { return 7 + 2*l }

// ElemsTable is the virtual row-major array-element table of level l.
func ElemsTable(l int) int { return 8 + 2*l }

var tableNames = [NumTables]string{
	"traces", "service_stats", "resources", "scopes", "spans", "events", "links",
	"res_attrs", "res_elems", "scope_attrs", "scope_elems", "span_attrs", "span_elems",
	"event_attrs", "event_elems", "link_attrs", "link_elems",
}

// TableName returns the tracing table name for table id t.
func TableName(t int) string {
	if t >= 0 && t < len(tableNames) {
		return tableNames[t]
	}
	return ""
}

// Column IDs per table.
const (
	TrTraceID = iota
	TrStart
	TrEnd
	TrDuration
	TrRootService
	TrRootSpan
	TrFirstStat
	TrFirstResource
	TrFirstSpan
	TrFirstScope
	TrFirstEvent
	TrFirstLink
)

const (
	SsServiceName = iota + 1
	SsSpanCount
	SsErrorCount
)

const (
	ResServiceName = iota + 1
	ResDropped
	ResFirstScope
	ResFirstSpan
	ResAttrs // semi-structured column
)

const (
	ScName = iota + 1
	ScVersion
	ScDropped
	ScFirstSpan
	ScAttrs // semi-structured column
)

const (
	SpSpanID = iota + 1
	SpParentSpanID
	SpParentID
	SpNestedLeft
	SpNestedRight
	SpChildCount
	SpName
	SpKind
	SpTraceState
	SpStart
	SpDuration
	SpStatusCode
	SpStatusMessage
	SpDroppedAttrs
	SpDroppedEvents
	SpDroppedLinks
	SpRounded15
	SpRounded60
	SpRounded300
	SpRounded3600
	SpFirstEvent
	SpFirstLink
	SpAttrs // semi-structured column
)

const (
	EvTime = iota + 1
	EvName
	EvDropped
	EvAttrs // semi-structured column
)

const (
	LnTraceID = iota + 1
	LnSpanID
	LnTraceState
	LnDropped
	LnAttrs // semi-structured column
)

// TracingSchema returns the self-describing cgfile.FileSchema for a Tempo vCG1 block.
func TracingSchema(pageBytes, attrPageBytes, chunkBytes, kmBytes int) *cg.FileSchema {
	col := func(name string, p cg.Phys, enc uint8) cg.FileCol {
		return cg.FileCol{Name: name, Phys: p, Enc: enc}
	}
	opt := func(name string, p cg.Phys, enc uint8) cg.FileCol {
		return cg.FileCol{Name: name, Phys: p, Enc: enc, Nullable: true}
	}
	zcol := func(name string, p cg.Phys, enc uint8) cg.FileCol {
		return cg.FileCol{Name: name, Phys: p, Enc: enc, Zone: true}
	}
	semi := func(name string) cg.FileCol {
		return cg.FileCol{Name: name, Semi: true}
	}
	sg := func(name string, cols []int, cutWith int) cg.FileGroup {
		return cg.FileGroup{
			Name: name, Cols: cols, Enc: cg.GroupStructured,
			PageBytes: pageBytes, ChunkBytes: chunkBytes, Flush: -1, CutWith: cutWith,
		}
	}
	rmg := func(name string, semiCol int) cg.FileGroup {
		return cg.FileGroup{
			Name: name, Cols: []int{semiCol}, Enc: cg.GroupSemiRowMajor,
			PageBytes: attrPageBytes, ChunkBytes: chunkBytes, Flush: -1, CutWith: -1,
		}
	}
	kmg := func(name string, semiCol int, carry []int) cg.FileGroup {
		return cg.FileGroup{
			Name: name, Cols: []int{semiCol}, Enc: cg.GroupSemiKeyMajor,
			Carry: carry, PageBytes: -1, ChunkBytes: -1, Flush: kmBytes, CutWith: -1,
		}
	}

	return &cg.FileSchema{
		Tables: []cg.FileTable{
			{
				Name: "traces",
				Cols: []cg.FileCol{
					zcol("trace_id", cg.PhysBytes, cg.ColEncRawBytes),
					zcol("start", cg.PhysInt64, cg.ColEncDeltaInt),
					zcol("end", cg.PhysInt64, cg.ColEncDeltaInt),
					zcol("duration", cg.PhysInt64, cg.ColEncDeltaInt),
					col("root_service", cg.PhysBytes, cg.ColEncDictStr),
					col("root_span", cg.PhysBytes, cg.ColEncDictStr),
					zcol("first_stat", cg.PhysInt32, cg.ColEncDeltaInt),
					zcol("first_resource", cg.PhysInt32, cg.ColEncDeltaInt),
					zcol("first_span", cg.PhysInt32, cg.ColEncDeltaInt),
					zcol("first_scope", cg.PhysInt32, cg.ColEncDeltaInt),
					zcol("first_event", cg.PhysInt32, cg.ColEncDeltaInt),
					zcol("first_link", cg.PhysInt32, cg.ColEncDeltaInt),
				},
				Groups: []cg.FileGroup{
					sg("tmeta", []int{TrTraceID, TrStart, TrEnd, TrDuration, TrRootService, TrRootSpan, TrFirstResource, TrFirstSpan}, -1),
					sg("tcuts", []int{TrFirstStat, TrFirstScope, TrFirstEvent, TrFirstLink}, 0),
				},
			},
			{
				Name: "service_stats",
				Cols: []cg.FileCol{
					col("_owner", cg.PhysInt32, cg.ColEncDeltaInt), // unstored
					col("service_name", cg.PhysBytes, cg.ColEncDictStr),
					col("span_count", cg.PhysInt32, cg.ColEncDeltaInt),
					col("error_count", cg.PhysInt32, cg.ColEncDeltaInt),
				},
				Groups: []cg.FileGroup{
					sg("sstats", []int{SsServiceName, SsSpanCount, SsErrorCount}, -1),
				},
			},
			{
				Name: "resources",
				Cols: []cg.FileCol{
					col("_owner", cg.PhysInt32, cg.ColEncDeltaInt), // unstored
					col("service_name", cg.PhysBytes, cg.ColEncDictStr),
					col("dropped", cg.PhysInt32, cg.ColEncDeltaInt),
					zcol("first_scope", cg.PhysInt32, cg.ColEncDeltaInt),
					zcol("first_span", cg.PhysInt32, cg.ColEncDeltaInt),
					semi("attrs"),
				},
				Groups: []cg.FileGroup{
					sg("res", []int{ResServiceName, ResDropped, ResFirstScope, ResFirstSpan}, -1),
					rmg("res_attrs_rm", ResAttrs),
					kmg("res_attrs_km", ResAttrs, []int{ResFirstSpan, ResDropped}), // 2 carry slots: [span0, nsp]
				},
			},
			{
				Name: "scopes",
				Cols: []cg.FileCol{
					col("_owner", cg.PhysInt32, cg.ColEncDeltaInt), // unstored
					col("name", cg.PhysBytes, cg.ColEncDictStr),
					col("version", cg.PhysBytes, cg.ColEncDictStr),
					col("dropped", cg.PhysInt32, cg.ColEncDeltaInt),
					zcol("first_span", cg.PhysInt32, cg.ColEncDeltaInt),
					semi("attrs"),
				},
				Groups: []cg.FileGroup{
					sg("scope", []int{ScName, ScVersion, ScDropped, ScFirstSpan}, -1),
					rmg("scope_attrs_rm", ScAttrs),
					kmg("scope_attrs_km", ScAttrs, []int{ScFirstSpan, ScDropped}), // 2 carry slots: [span0, nsp]
				},
			},
			{
				Name: "spans",
				Cols: []cg.FileCol{
					col("_owner", cg.PhysInt32, cg.ColEncDeltaInt), // unstored
					col("span_id", cg.PhysBytes, cg.ColEncRawBytes),
					opt("parent_span_id", cg.PhysBytes, cg.ColEncRawBytes),
					col("parent_id", cg.PhysInt32, cg.ColEncDeltaInt),
					col("nested_left", cg.PhysInt32, cg.ColEncDeltaInt),
					col("nested_right", cg.PhysInt32, cg.ColEncDeltaInt),
					col("child_count", cg.PhysInt32, cg.ColEncDeltaInt),
					col("name", cg.PhysBytes, cg.ColEncDictStr),
					col("kind", cg.PhysInt64, cg.ColEncDeltaInt),
					col("trace_state", cg.PhysBytes, cg.ColEncRawBytes),
					zcol("start", cg.PhysInt64, cg.ColEncDeltaInt),
					zcol("duration", cg.PhysInt64, cg.ColEncDeltaInt),
					zcol("status_code", cg.PhysInt64, cg.ColEncDeltaInt),
					col("status_message", cg.PhysBytes, cg.ColEncRawBytes),
					col("dropped_attrs", cg.PhysInt32, cg.ColEncDeltaInt),
					col("dropped_events", cg.PhysInt32, cg.ColEncDeltaInt),
					col("dropped_links", cg.PhysInt32, cg.ColEncDeltaInt),
					zcol("rounded15", cg.PhysInt32, cg.ColEncDeltaInt),
					zcol("rounded60", cg.PhysInt32, cg.ColEncDeltaInt),
					zcol("rounded300", cg.PhysInt32, cg.ColEncDeltaInt),
					zcol("rounded3600", cg.PhysInt32, cg.ColEncDeltaInt),
					zcol("first_event", cg.PhysInt32, cg.ColEncDeltaInt),
					zcol("first_link", cg.PhysInt32, cg.ColEncDeltaInt),
					semi("attrs"),
				},
				Groups: []cg.FileGroup{
					sg("sstruct", []int{SpParentID, SpNestedLeft, SpNestedRight, SpChildCount}, -1),
					sg("score", []int{SpName, SpKind, SpStart, SpDuration, SpStatusCode}, 0),
					sg("sids", []int{SpSpanID, SpParentSpanID}, 0),
					sg("smeta", []int{SpTraceState, SpStatusMessage, SpDroppedAttrs, SpDroppedEvents, SpDroppedLinks, SpFirstEvent, SpFirstLink}, 0),
					sg("sround", []int{SpRounded15, SpRounded60, SpRounded300, SpRounded3600}, 0),
					rmg("span_attrs_rm", SpAttrs),
					kmg("span_attrs_km", SpAttrs, nil),
				},
			},
			{
				Name: "events",
				Cols: []cg.FileCol{
					col("_owner", cg.PhysInt32, cg.ColEncDeltaInt), // unstored
					zcol("time", cg.PhysInt64, cg.ColEncDeltaInt),
					col("name", cg.PhysBytes, cg.ColEncDictStr),
					col("dropped", cg.PhysInt32, cg.ColEncDeltaInt),
					semi("attrs"),
				},
				Groups: []cg.FileGroup{
					sg("ev", []int{EvTime, EvName, EvDropped}, -1),
					rmg("event_attrs_rm", EvAttrs),
					kmg("event_attrs_km", EvAttrs, []int{0}), // 1 carry slot: [spanRow]
				},
			},
			{
				Name: "links",
				Cols: []cg.FileCol{
					col("_owner", cg.PhysInt32, cg.ColEncDeltaInt), // unstored
					col("trace_id", cg.PhysBytes, cg.ColEncRawBytes),
					col("span_id", cg.PhysBytes, cg.ColEncRawBytes),
					col("trace_state", cg.PhysBytes, cg.ColEncRawBytes),
					col("dropped", cg.PhysInt32, cg.ColEncDeltaInt),
					semi("attrs"),
				},
				Groups: []cg.FileGroup{
					sg("ln", []int{LnTraceID, LnSpanID, LnTraceState, LnDropped}, -1),
					rmg("link_attrs_rm", LnAttrs),
					kmg("link_attrs_km", LnAttrs, []int{0}), // 1 carry slot: [spanRow]
				},
			},
		},
	}
}
