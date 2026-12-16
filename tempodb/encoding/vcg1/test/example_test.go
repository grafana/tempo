package cg_test

import (
	"bytes"
	"context"
	"fmt"

	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgwrite"
)

// Example demonstrates the end-to-end CG file lifecycle using only the public
// cgfile and cgwrite APIs: defining a schema, writing structured rows and
// semi-structured attributes, filtering by a key-major attribute run, and
// projecting structured columns for only the matching rows.
func Example() {
	// 1. Define a self-describing schema: one table with structured columns
	//    and a dual-copy (row-major + key-major) semi-structured column.
	schema := &cgfile.FileSchema{
		Tables: []cgfile.FileTable{{
			Name: "events",
			Cols: []cgfile.FileCol{
				{Name: "ts", Phys: cgfile.PhysInt64, Enc: cgfile.ColEncDeltaInt, Zone: true},
				{Name: "service", Phys: cgfile.PhysBytes, Enc: cgfile.ColEncDictStr},
				{Name: "attrs", Semi: true},
			},
			Groups: []cgfile.FileGroup{
				{Name: "core", Cols: []int{0, 1}, Enc: cgfile.GroupStructured, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: -1},
				{Name: "attrs_rm", Cols: []int{2}, Enc: cgfile.GroupSemiRowMajor, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: -1},
				{Name: "attrs_km", Cols: []int{2}, Enc: cgfile.GroupSemiKeyMajor, PageBytes: -1, ChunkBytes: -1, Flush: -1, CutWith: -1},
			},
		}},
	}

	// 2. Write rows and semi-structured attributes to a CG file.
	var buf bytes.Buffer
	w, err := cgwrite.New(&buf, schema, cgwrite.Options{})
	if err != nil {
		panic(err)
	}
	records := []struct {
		ts      int64
		service string
		env     string
	}{
		{1000, "api", "dev"},
		{1010, "api", "prod"},
		{1020, "worker", "prod"},
	}
	for i, r := range records {
		w.AppendI64(0, 0, r.ts)
		w.AppendBytes(0, 1, []byte(r.service))
		if err := w.EndRow(0); err != nil {
			panic(err)
		}
		if err := w.AddSemi(0, uint32(i), [2]int32{}, "env", cgwrite.SemiStr([]byte(r.env))); err != nil {
			panic(err)
		}
	}
	res, err := w.Close()
	if err != nil {
		panic(err)
	}

	// 3. Open the file and start a query Request.
	ctx := context.Background()
	rd, err := cgfile.OpenKnown(bytesRangeReader(buf.Bytes()), int64(res.Size), res.FooterLen)
	if err != nil {
		panic(err)
	}
	defer rd.Close()

	q, err := rd.NewRequest(ctx) // wave 1: reads footer + trailer
	if err != nil {
		panic(err)
	}

	// 4. Filter via key-major run: find all rows where attrs["env"] == "prod".
	keyID, ok := q.F.KeyID(0, "env")
	if !ok {
		panic("key env not found")
	}
	refs, err := q.KeyRuns(0, keyID, 0, q.Rows(0))
	if err != nil {
		panic(err)
	}
	if err := q.Load(ctx, nil, refs); err != nil { // wave 2: fetches only "env" runs
		panic(err)
	}

	var matched []cgfile.Interval
	for _, ref := range refs {
		run := q.Run(ref)
		for i, row := range run.Rows {
			if string(run.Vals.Bytes(i, run.Dict)) == "prod" {
				matched = append(matched, cgfile.Interval{Lo: row, Hi: row + 1})
			}
		}
	}

	// 5. Project structured columns only for the matched rows.
	if err := q.LoadRows(ctx, []cgfile.RowSel{{T: 0, Cols: []int{0, 1}, Ivs: matched}}); err != nil {
		panic(err)
	}
	colTS, _ := q.Column(0, 0)
	colSvc, _ := q.Column(0, 1)
	for _, iv := range matched {
		ts, _, _ := colTS.Int(iv.Lo)
		svc, _, _ := colSvc.Bytes(iv.Lo)
		fmt.Printf("row=%d ts=%d service=%s\n", iv.Lo, ts, svc)
	}

	// Output:
	// row=1 ts=1010 service=api
	// row=2 ts=1020 service=worker
}
