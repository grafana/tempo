package cg_test

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgwrite"
)

type bytesRangeReader []byte

func (b bytesRangeReader) ReadRange(_ context.Context, off int64, dst []byte) error {
	copy(dst, b[off:off+int64(len(dst))])
	return nil
}

// parseSchema parses a compact schema DSL into a *cg.FileSchema.
//
// Syntax:
//
//	table <name> (
//	  <col> <i32|i64|f64|bool|bytes|semi> [dict|dictInt|raw|delta|plain] [null] [zone],
//	  ...
//	)
//	group <name> (<col>, ...) [rm|km] [page=64k] [chunk=4m] [flush=1k] [cutWith=<group>] [carry=(<col>, ...)]
func parseSchema(t *testing.T, spec string) *cg.FileSchema {
	t.Helper()
	var s cg.FileSchema
	var cur *cg.FileTable
	colIdx := map[string]int{}
	grpIdx := map[string]int{}
	inCols := false

	for _, rawLine := range strings.Split(spec, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		if inCols {
			if line == ")" {
				inCols = false
				continue
			}
			line = strings.TrimSuffix(line, ",")
			toks := strings.Fields(line)
			require.GreaterOrEqual(t, len(toks), 2, "bad column spec: %q", line)
			col := cg.FileCol{Name: toks[0]}
			if toks[1] == "semi" {
				col.Semi = true
			} else {
				switch toks[1] {
				case "i32":
					col.Phys, col.Enc = cg.PhysInt32, cg.ColEncPlainInt
				case "i64":
					col.Phys, col.Enc = cg.PhysInt64, cg.ColEncDeltaInt
				case "f64":
					col.Phys, col.Enc = cg.PhysDouble, cg.ColEncPlainDouble
				case "bool":
					col.Phys, col.Enc = cg.PhysBool, cg.ColEncPlainBool
				case "bytes":
					col.Phys, col.Enc = cg.PhysBytes, cg.ColEncDictStr
				default:
					t.Fatalf("unknown column type %q in %q", toks[1], line)
				}
				for _, tok := range toks[2:] {
					switch tok {
					case "dict":
						col.Enc = cg.ColEncDictStr
					case "dictInt":
						col.Enc = cg.ColEncDictInt
					case "raw":
						col.Enc = cg.ColEncRawBytes
					case "delta":
						col.Enc = cg.ColEncDeltaInt
					case "plain":
						switch col.Phys {
						case cg.PhysDouble:
							col.Enc = cg.ColEncPlainDouble
						case cg.PhysBool:
							col.Enc = cg.ColEncPlainBool
						default:
							col.Enc = cg.ColEncPlainInt
						}
					case "null":
						col.Nullable = true
					case "zone":
						col.Zone = true
					default:
						t.Fatalf("unknown column modifier %q in %q", tok, line)
					}
				}
			}
			colIdx[col.Name] = len(cur.Cols)
			cur.Cols = append(cur.Cols, col)
			continue
		}

		if strings.HasPrefix(line, "table ") {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "table "))
			require.True(t, strings.HasSuffix(rest, "("), "expected '(' after table name: %q", line)
			name := strings.TrimSpace(strings.TrimSuffix(rest, "("))
			s.Tables = append(s.Tables, cg.FileTable{Name: name})
			cur = &s.Tables[len(s.Tables)-1]
			colIdx = map[string]int{}
			grpIdx = map[string]int{}
			inCols = true
			continue
		}

		if strings.HasPrefix(line, "group ") {
			require.NotNil(t, cur, "group before table: %q", line)
			rest := strings.TrimSpace(strings.TrimPrefix(line, "group "))
			lpar := strings.IndexByte(rest, '(')
			rpar := strings.IndexByte(rest, ')')
			require.True(t, lpar > 0 && rpar > lpar, "bad group syntax: %q", line)
			gname := strings.TrimSpace(rest[:lpar])
			g := cg.FileGroup{
				Name:       gname,
				Enc:        cg.GroupStructured,
				PageBytes:  -1,
				ChunkBytes: -1,
				Flush:      -1,
				CutWith:    -1,
			}
			for _, cname := range strings.Split(rest[lpar+1:rpar], ",") {
				cname = strings.TrimSpace(cname)
				if cname == "" {
					continue
				}
				ci, ok := colIdx[cname]
				require.True(t, ok, "unknown column %q in group %q", cname, gname)
				g.Cols = append(g.Cols, ci)
			}
			tail := strings.TrimSpace(rest[rpar+1:])
			// Handle carry=(a, b) before splitting by spaces.
			if idx := strings.Index(tail, "carry=("); idx >= 0 {
				end := strings.IndexByte(tail[idx:], ')')
				require.Greater(t, end, 0, "unclosed carry=( in %q", line)
				inner := tail[idx+len("carry=(") : idx+end]
				for _, cname := range strings.Split(inner, ",") {
					cname = strings.TrimSpace(cname)
					if cname == "" {
						continue
					}
					ci, ok := colIdx[cname]
					require.True(t, ok, "unknown carry column %q in group %q", cname, gname)
					g.Carry = append(g.Carry, ci)
				}
				tail = strings.TrimSpace(tail[:idx] + " " + tail[idx+end+1:])
			}
			for _, tok := range strings.Fields(tail) {
				switch {
				case tok == "rm":
					g.Enc = cg.GroupSemiRowMajor
				case tok == "km":
					g.Enc = cg.GroupSemiKeyMajor
				case strings.HasPrefix(tok, "page="):
					g.PageBytes = parseSize(t, strings.TrimPrefix(tok, "page="))
				case strings.HasPrefix(tok, "chunk="):
					g.ChunkBytes = parseSize(t, strings.TrimPrefix(tok, "chunk="))
				case strings.HasPrefix(tok, "flush="):
					g.Flush = parseSize(t, strings.TrimPrefix(tok, "flush="))
				case strings.HasPrefix(tok, "cutWith="):
					target := strings.TrimPrefix(tok, "cutWith=")
					gi, ok := grpIdx[target]
					require.True(t, ok, "unknown cutWith group %q", target)
					g.CutWith = gi
				default:
					t.Fatalf("unknown group option %q in %q", tok, line)
				}
			}
			grpIdx[g.Name] = len(cur.Groups)
			cur.Groups = append(cur.Groups, g)
			continue
		}
		t.Fatalf("unexpected schema line: %q", line)
	}
	return &s
}

func parseSize(t *testing.T, s string) int {
	t.Helper()
	mult := 1
	switch {
	case strings.HasSuffix(s, "k"):
		mult, s = 1<<10, strings.TrimSuffix(s, "k")
	case strings.HasSuffix(s, "m"):
		mult, s = 1<<20, strings.TrimSuffix(s, "m")
	}
	v, err := strconv.Atoi(s)
	require.NoError(t, err, "bad size %q", s)
	return v * mult
}

// rowWriter wraps cgwrite.Writer with name-based row/semi append helpers.
type rowWriter struct {
	t      *testing.T
	w      cgwrite.Writer
	schema *cg.FileSchema
	tIdx   map[string]int
}

func newRowWriter(t *testing.T, w cgwrite.Writer, schema *cg.FileSchema) *rowWriter {
	tIdx := make(map[string]int, len(schema.Tables))
	for i, tbl := range schema.Tables {
		tIdx[tbl.Name] = i
	}
	return &rowWriter{t: t, w: w, schema: schema, tIdx: tIdx}
}

// row appends one structured row to table name; nil appends a null.
// Values must be in column order (excluding semi-structured columns).
func (rw *rowWriter) row(table string, vals ...any) {
	rw.t.Helper()
	ti, ok := rw.tIdx[table]
	require.True(rw.t, ok, "unknown table %q", table)
	cols := rw.schema.Tables[ti].Cols
	vi := 0
	for ci, col := range cols {
		if col.Semi {
			continue
		}
		require.Less(rw.t, vi, len(vals), "missing value for %s.%s", table, col.Name)
		v := vals[vi]
		vi++
		if v == nil {
			rw.w.AppendNull(ti, ci)
			continue
		}
		switch x := v.(type) {
		case int:
			if col.Phys == cg.PhysInt32 {
				rw.w.AppendI32(ti, ci, int32(x))
			} else {
				rw.w.AppendI64(ti, ci, int64(x))
			}
		case int32:
			rw.w.AppendI32(ti, ci, x)
		case int64:
			rw.w.AppendI64(ti, ci, x)
		case float64:
			rw.w.AppendF64(ti, ci, x)
		case bool:
			rw.w.AppendBool(ti, ci, x)
		case string:
			rw.w.AppendBytes(ti, ci, []byte(x))
		case []byte:
			rw.w.AppendBytes(ti, ci, x)
		default:
			rw.t.Fatalf("unsupported row value type %T for %s.%s", v, table, col.Name)
		}
	}
	require.NoError(rw.t, rw.w.EndRow(ti))
}

func (rw *rowWriter) semi(semiIdx int, owner int, key string, val any) {
	rw.semiLinks(semiIdx, owner, [2]int32{}, key, val)
}

func (rw *rowWriter) semiLinks(semiIdx int, owner int, links [2]int32, key string, val any) {
	rw.t.Helper()
	var err error
	switch x := val.(type) {
	case string:
		err = rw.w.AddSemi(semiIdx, uint32(owner), links, key, cgwrite.SemiStr([]byte(x)))
	case []byte:
		err = rw.w.AddSemi(semiIdx, uint32(owner), links, key, cgwrite.SemiStr(x))
	case int:
		err = rw.w.AddSemi(semiIdx, uint32(owner), links, key, cgwrite.SemiInt(int64(x)))
	case int64:
		err = rw.w.AddSemi(semiIdx, uint32(owner), links, key, cgwrite.SemiInt(x))
	case float64:
		err = rw.w.AddSemi(semiIdx, uint32(owner), links, key, cgwrite.SemiDouble(x))
	case bool:
		err = rw.w.AddSemi(semiIdx, uint32(owner), links, key, cgwrite.SemiBool(x))
	case [][]byte:
		err = rw.w.AddSemi(semiIdx, uint32(owner), links, key, cgwrite.SemiStrArray(x))
	case []int64:
		err = rw.w.AddSemi(semiIdx, uint32(owner), links, key, cgwrite.SemiIntArray(x))
	case []float64:
		err = rw.w.AddSemi(semiIdx, uint32(owner), links, key, cgwrite.SemiDoubleArray(x))
	case []bool:
		err = rw.w.AddSemi(semiIdx, uint32(owner), links, key, cgwrite.SemiBoolArray(x))
	default:
		rw.t.Fatalf("unsupported semi value type %T for key %q", val, key)
	}
	require.NoError(rw.t, err)
}

func (rw *rowWriter) semiNone(semiIdx int, owner int, key string, vtype uint8) {
	rw.t.Helper()
	require.NoError(rw.t, rw.w.AddSemi(semiIdx, uint32(owner), [2]int32{}, key, cgwrite.SemiNone(vtype)))
}

func opt[T any](ok bool, v T) any {
	if !ok {
		return nil
	}
	return v
}

// testFile wraps an opened CG file and request with name-based read & assertion helpers.
type testFile struct {
	t      *testing.T
	rd     *cg.Reader
	q      *cg.Request
	raw    []byte
	res    cgwrite.Result
	schema *cg.FileSchema
	tIdx   map[string]int
	cIdx   map[string]map[string]int
}

func writeFile(t *testing.T, schema *cg.FileSchema, opts cgwrite.Options, fill func(*rowWriter)) ([]byte, cgwrite.Result) {
	t.Helper()
	var buf bytes.Buffer
	w, err := cgwrite.New(&buf, schema, opts)
	require.NoError(t, err)
	fill(newRowWriter(t, w, schema))
	res, err := w.Close()
	require.NoError(t, err)
	require.Equal(t, uint64(buf.Len()), res.Size)
	require.NotZero(t, res.FooterLen)
	return buf.Bytes(), res
}

func writeAndOpen(t *testing.T, schema *cg.FileSchema, opts cgwrite.Options, fill func(*rowWriter)) *testFile {
	t.Helper()
	raw, res := writeFile(t, schema, opts, fill)
	ctx := context.Background()
	rd, err := cg.Open(ctx, bytesRangeReader(raw), int64(len(raw)))
	require.NoError(t, err)
	t.Cleanup(rd.Close)

	q, err := rd.NewRequest(ctx)
	require.NoError(t, err)

	tf := &testFile{
		t:      t,
		rd:     rd,
		q:      q,
		raw:    raw,
		res:    res,
		schema: schema,
		tIdx:   make(map[string]int, len(schema.Tables)),
		cIdx:   make(map[string]map[string]int, len(schema.Tables)),
	}
	for ti, tbl := range schema.Tables {
		tf.tIdx[tbl.Name] = ti
		tf.cIdx[tbl.Name] = make(map[string]int, len(tbl.Cols))
		for ci, col := range tbl.Cols {
			tf.cIdx[tbl.Name][col.Name] = ci
		}
	}
	return tf
}

func (f *testFile) lookup(table, col string) (int, int) {
	f.t.Helper()
	ti, ok := f.tIdx[table]
	require.True(f.t, ok, "unknown table %q", table)
	ci, ok := f.cIdx[table][col]
	require.True(f.t, ok, "unknown column %s.%s", table, col)
	return ti, ci
}

func (f *testFile) load(table string, cols ...string) {
	f.t.Helper()
	ti, ok := f.tIdx[table]
	require.True(f.t, ok, "unknown table %q", table)
	f.loadRange(table, 0, f.q.Rows(ti), cols...)
}

func (f *testFile) loadRange(table string, lo, hi uint32, cols ...string) {
	f.t.Helper()
	ti, ok := f.tIdx[table]
	require.True(f.t, ok, "unknown table %q", table)
	var colIDs []int
	for _, cname := range cols {
		_, ci := f.lookup(table, cname)
		colIDs = append(colIDs, ci)
	}
	require.NoError(f.t, f.q.LoadRows(context.Background(), []cg.RowSel{{
		T:    ti,
		Cols: colIDs,
		Ivs:  []cg.Interval{{Lo: lo, Hi: hi}},
	}}))
}

func (f *testFile) col(table, col string) *cg.Column {
	f.t.Helper()
	ti, ci := f.lookup(table, col)
	c, err := f.q.Column(ti, ci)
	require.NoError(f.t, err)
	return c
}

func (f *testFile) i64(table, col string, row uint32) int64 {
	f.t.Helper()
	v, ok, err := f.col(table, col).Int(row)
	require.NoError(f.t, err)
	require.True(f.t, ok, "%s.%s[%d] unexpectedly null", table, col, row)
	return v
}

func (f *testFile) bytes(table, col string, row uint32) []byte {
	f.t.Helper()
	v, ok, err := f.col(table, col).Bytes(row)
	require.NoError(f.t, err)
	require.True(f.t, ok, "%s.%s[%d] unexpectedly null", table, col, row)
	return v
}

func (f *testFile) str(table, col string, row uint32) string {
	return string(f.bytes(table, col, row))
}

func (f *testFile) f64(table, col string, row uint32) float64 {
	f.t.Helper()
	p, idx, err := f.col(table, col).At(row)
	require.NoError(f.t, err)
	require.False(f.t, p.IsNull(idx), "%s.%s[%d] unexpectedly null", table, col, row)
	return p.Floats[idx]
}

func (f *testFile) boolVal(table, col string, row uint32) bool {
	f.t.Helper()
	p, idx, err := f.col(table, col).At(row)
	require.NoError(f.t, err)
	require.False(f.t, p.IsNull(idx), "%s.%s[%d] unexpectedly null", table, col, row)
	return p.Bools[idx]
}

func (f *testFile) isNull(table, col string, row uint32) bool {
	f.t.Helper()
	p, idx, err := f.col(table, col).At(row)
	require.NoError(f.t, err)
	return p.IsNull(idx)
}

func (f *testFile) kmRuns(level int, key string) []*cg.RunData {
	f.t.Helper()
	keyID, ok := f.q.F.KeyID(level, key)
	require.True(f.t, ok, "key %q not found in level %d", key, level)

	km, err := f.q.Km(level)
	require.NoError(f.t, err)

	var refs []cg.RunRef
	for fi, fl := range km {
		a, b := fl.KeyRuns(keyID)
		for ri := a; ri < b; ri++ {
			refs = append(refs, cg.RunRef{Km: level, Flush: fi, Run: ri})
		}
	}
	require.NotEmpty(f.t, refs, fmt.Sprintf("no runs for key %q", key))
	require.NoError(f.t, f.q.Load(context.Background(), nil, refs))

	out := make([]*cg.RunData, len(refs))
	for i, ref := range refs {
		out[i] = f.q.Run(ref)
		require.NotNil(f.t, out[i])
	}
	return out
}
