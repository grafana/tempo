package qplan

import (
	"fmt"

	"github.com/grafana/tempo/v3/pkg/traceql"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
)

var tracingSchema = cgtrace.TracingSchema(0, 0, 0, 0)

// colLabel returns the human-readable "<tableName>.<colName>" for (table, col).
func colLabel(table, col int) string {
	tname := cgtrace.TableName(table)
	if table >= 0 && table < len(tracingSchema.Tables) && col >= 0 && col < len(tracingSchema.Tables[table].Cols) {
		return tname + "." + tracingSchema.Tables[table].Cols[col].Name
	}
	return fmt.Sprintf("%s.col[%d]", tname, col)
}

// attrLabel returns the human-readable "<tableName>.<key>" for a semi-structured attribute.
func attrLabel(table int, key string) string {
	return cgtrace.TableName(table) + "." + key
}

// tableToKeyMajorSection maps a tracing entity table (resources, scopes, spans, events, links) to its
// cgfile key-major section index.
func tableToKeyMajorSection(table int) (int, bool) {
	switch table {
	case cgtrace.TResources:
		return cgtrace.LResource, true
	case cgtrace.TScopes:
		return cgtrace.LScope, true
	case cgtrace.TSpans:
		return cgtrace.LSpan, true
	case cgtrace.TEvents:
		return cgtrace.LEvent, true
	case cgtrace.TLinks:
		return cgtrace.LLink, true
	default:
		return -1, false
	}
}

// ColumnRef identifies a structured column (Table, Col) in a CG tracing block.
type ColumnRef struct {
	Table int
	Col   int
}

// AttributeRef identifies a key-major semi-structured attribute on entity Table (resources, scopes,
// spans, events, or links).
type AttributeRef struct {
	Table int
	Key   string
}

// SourceKind identifies how a ProjectItem populates one Column of a Batch.
type SourceKind uint8

const (
	SourceColumn          SourceKind = iota // structured column (Table, Col) aligned 1:1 with Batch.Rows
	SourceAttribute                         // key-major attribute (Table, Key)
	SourceRowMajor                          // all row-major attributes of Table (SelectAll)
	SourceAncestorRow                       // owning row ID in ancestor Table aligned 1:1 with Batch.Rows
	SourceChildColumn                       // 1:N child table column (TEvents/TLinks, Col) as List column
	SourceDerivedParentID                   // 8-byte parent span ID (derived from nestedSetParent where null)
	SourceServiceStats                      // trace service stats map per surviving row
)

// ProjectItem declares one output column to materialize in ProjectNode -> Batch.Columns[k].
// OutTag is opaque caller metadata copied verbatim to Column.OutTag for outer-layer serialization.
type ProjectItem struct {
	Kind   SourceKind
	Table  int    // entity table (traces, resources, scopes, spans, events, links)
	Col    int    // SourceColumn, SourceChildColumn
	Key    string // SourceAttribute
	OutTag any
}

func (it ProjectItem) describe() string {
	switch it.Kind {
	case SourceColumn, SourceChildColumn:
		return colLabel(it.Table, it.Col)
	case SourceAttribute:
		return attrLabel(it.Table, it.Key)
	case SourceRowMajor:
		return cgtrace.TableName(it.Table) + ".*"
	case SourceAncestorRow:
		return cgtrace.TableName(it.Table) + ".row"
	case SourceDerivedParentID:
		return "spans.parent_span_id(derived)"
	case SourceServiceStats:
		return "traces.service_stats"
	default:
		return "unknown"
	}
}

// ColumnVector holds projected scalar values aligned 1:1 with a selection vector.
type ColumnVector struct {
	Phys   cg.Phys   // cg.PhysInt32 / PhysInt64 / PhysDouble / PhysBool / PhysBytes
	Valid  []bool    // true when element i is non-null
	Ints   []int64   // PhysInt32 / PhysInt64
	Floats []float64 // PhysDouble
	Bools  []bool    // PhysBool
	Bytes  [][]byte  // PhysBytes
}

// AttributeEntry is a single semi-structured attribute value attached to Batch.Rows[RowIdx].
type AttributeEntry struct {
	RowIdx int    // index into Batch.Rows
	Key    string // attribute key name (populated for both SourceAttribute and SourceRowMajor)
	VType  uint8  // cg.VT* value type tag
	Int    int64
	Float  float64
	Bool   bool
	Bytes  []byte
}

// Column is one uniform output column in Batch.Columns, corresponding 1:1 to a ProjectItem.
type Column struct {
	Kind    SourceKind
	OutTag  any                                        // verbatim from ProjectItem.OutTag
	Vec     *ColumnVector                              // scalar 1:1 with Batch.Rows (SourceColumn, SourceAncestorRow, SourceDerivedParentID)
	Attrs   []AttributeEntry                           // 1:N entries indexed by RowIdx (SourceAttribute, SourceRowMajor)
	ListOff []int                                      // 1:N offsets per Batch row (len = N+1) for SourceChildColumn
	ListVec *ColumnVector                              // flattened child values (len = ListOff[N]) for SourceChildColumn
	Stats   map[uint32]map[string]traceql.ServiceStats // for SourceServiceStats (keyed by trace row)
	RowKey  []uint32                                   // owner row per Batch row for SourceServiceStats
}

// Batch is the universal generic columnar output of any PhysicalNode: a sorted selection vector
// of surviving row IDs plus uniform output Columns (aligned 1:1 with ProjectNode.Items).
type Batch struct {
	Table   int
	Rows    []uint32 // sorted surviving row IDs in Table
	Columns []Column // uniform output columns
}

// Len returns the number of surviving rows in the batch.
func (b *Batch) Len() int {
	if b == nil {
		return 0
	}
	return len(b.Rows)
}

// FindCol returns the first Column whose OutTag equals tag (helper for tests & callers).
func (b *Batch) FindCol(tag any) *Column {
	for i := range b.Columns {
		if b.Columns[i].OutTag == tag {
			return &b.Columns[i]
		}
	}
	return nil
}

// materializeCol reads column (Table, Col) from req at every row in rows into a dense ColumnVector.
func materializeCol(req *cg.Request, ref ColumnRef, rows []uint32) (*ColumnVector, error) {
	col, err := req.Column(ref.Table, ref.Col)
	if err != nil {
		return nil, err
	}
	n := len(rows)
	vec := &ColumnVector{
		Valid: make([]bool, n),
	}
	inited := false
	dict := col.Dict()
	for i, r := range rows {
		vals, off, err := col.At(r)
		if err != nil {
			return nil, err
		}
		if vals == nil || vals.IsNull(off) {
			continue
		}
		if !inited {
			inited = true
			vec.Phys = vals.Phys
			switch vec.Phys {
			case cg.PhysInt32, cg.PhysInt64:
				vec.Ints = make([]int64, n)
			case cg.PhysDouble:
				vec.Floats = make([]float64, n)
			case cg.PhysBool:
				vec.Bools = make([]bool, n)
			case cg.PhysBytes:
				vec.Bytes = make([][]byte, n)
			}
		}
		vec.Valid[i] = true
		switch vec.Phys {
		case cg.PhysInt32, cg.PhysInt64:
			vec.Ints[i] = vals.Ints[off]
		case cg.PhysDouble:
			vec.Floats[i] = vals.Floats[off]
		case cg.PhysBool:
			vec.Bools[i] = vals.Bools[off]
		case cg.PhysBytes:
			vec.Bytes[i] = vals.Bytes(off, dict)
		}
	}
	return vec, nil
}
