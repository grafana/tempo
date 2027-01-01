package qplan

import (
	"fmt"

	"github.com/parquet-go/parquet-go"

	"github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/grafana/tempo/v3/pkg/traceql"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
)

// traceQLPredicate adapts any parquetquery.Predicate (created by preds.go's createPredicate for
// =, !=, <, <=, >, >=, =~, !~, IN, bool, float, int, duration, status, kind, string) to
// qplan.Predicate with footer zone-map pruning.
type traceQLPredicate struct {
	p    parquetquery.Predicate
	desc string
}

// NewTraceQLPredicate wraps a TraceQL (op, operands) pair as a qplan.Predicate.
func NewTraceQLPredicate(op traceql.Operator, ops traceql.Operands) (Predicate, error) {
	if op == traceql.OpNone || op == traceql.OpExists {
		return nil, nil
	}
	p, err := createPredicate(op, ops)
	if err != nil || p == nil {
		return nil, err
	}
	return traceQLPredicate{p: p, desc: fmt.Sprintf("%v %v", op, ops)}, nil
}

func (tp traceQLPredicate) String() string { return tp.desc }

func (tp traceQLPredicate) MatchZone(z cg.Zone) bool {
	if z.Kind == cg.ZoneInt {
		return tp.p.KeepRange(parquet.Int64Value(z.Min), parquet.Int64Value(z.Max))
	}
	return true
}

func (tp traceQLPredicate) MatchInt(v int64) bool {
	return tp.p.KeepValue(parquet.Int64Value(v))
}

func (tp traceQLPredicate) MatchBytes(v []byte) bool {
	return tp.p.KeepValue(parquet.ByteArrayValue(v))
}

func (tp traceQLPredicate) MatchDouble(v float64) bool {
	return tp.p.KeepValue(parquet.DoubleValue(v))
}

func (tp traceQLPredicate) MatchBool(v bool) bool {
	return tp.p.KeepValue(parquet.BooleanValue(v))
}
