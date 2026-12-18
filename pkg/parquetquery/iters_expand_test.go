package parquetquery

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"testing"

	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"
)

// The value column a.v has max repetition and definition level 2, like Tempo's attribute values.
type expandAttr struct {
	Key    string   `parquet:"k"`
	Values []string `parquet:"v"`
}

type expandRow struct {
	Attrs []expandAttr `parquet:"a"`
}

type expandDictAttr struct {
	Key    string   `parquet:"k,dict"`
	Values []string `parquet:"v,dict"`
}

type expandDictRow struct {
	Attrs []expandDictAttr `parquet:"a"`
}

const expandLevel = 2

type expandHit struct {
	rn   RowNumber
	v    string
	null bool
}

type expandFile struct {
	name  string
	pf    *parquet.File
	dict  bool // dictionary pushdown is expected on some pages
	mixed bool // some chunks have dictionary and plain pages
}

func TestSyncIteratorExpandLists(t *testing.T) {
	rows := genExpandRows(rand.New(rand.NewSource(1)), 300)
	files := expandFiles(t, rows)
	preds := expandPredicates(t)

	for _, f := range files {
		col, _, maxDef := GetColumnIndexByPath(f.pf, "a.v")
		require.Equal(t, expandLevel, maxDef)
		require.Equal(t, expandLevel, f.pf.Root().Column("a").Column("v").MaxRepetitionLevel())
		all := expandReadAll(t, f.pf, col)
		longest := expandLongestList(all)
		require.Greater(t, longest, 7, "the data needs lists longer than some read sizes")
		if f.mixed {
			require.True(t, expandHasMixedChunk(t, f.pf, col), "no chunk has dictionary and plain pages")
		}

		for _, readSize := range []int{1, 2, 3, 7, 1000} {
			for name, pred := range preds {
				t.Run(fmt.Sprintf("%s/readSize=%d/%s", f.name, readSize, name), func(t *testing.T) {
					want := expandOracle(all, pred)

					it := NewSyncIterator(context.TODO(), f.pf.RowGroups(), col, SyncIteratorOptSelectAs("v"), SyncIteratorOptPredicate(pred),
						SyncIteratorOptMaxDefinitionLevel(expandLevel), SyncIteratorOptBufferSize(readSize), SyncIteratorOptExpandLists())
					defer it.Close()

					var got []expandHit
					maxBatch, dictActive := 0, false
					for {
						res, err := it.Next()
						require.NoError(t, err)
						if res == nil {
							break
						}
						got = append(got, newExpandHit(res))
						maxBatch = max(maxBatch, len(it.currBuf))
						dictActive = dictActive || it.dictPageReader.active
					}
					require.Equal(t, want, got)
					require.LessOrEqual(t, maxBatch, max(readSize, longest), "a batch is at most readSize values or one list")
					if f.dict {
						require.True(t, dictActive, "dictionary pushdown was not used")
					}
				})
			}
		}
	}
}

func TestSyncIteratorExpandListsSeek(t *testing.T) {
	rows := genExpandRows(rand.New(rand.NewSource(2)), 300)
	files := expandFiles(t, rows)

	for _, f := range files {
		for _, readSize := range []int{1, 3, 1000} {
			for name, pred := range expandPredicates(t) {
				t.Run(fmt.Sprintf("%s/readSize=%d/%s", f.name, readSize, name), func(t *testing.T) {
					for seed := range int64(5) {
						runExpandOps(t, f.pf, pred, readSize, 0, rand.New(rand.NewSource(seed)))
						runExpandOps(t, f.pf, pred, readSize, 2+int(seed)%2, rand.New(rand.NewSource(seed)))
					}
				})
			}
		}
	}
}

// TestSyncIteratorExpandListsJoin joins the key and the expanded values at the attribute
// level: every attribute with a kept value returns all of its values.
func TestSyncIteratorExpandListsJoin(t *testing.T) {
	rows := genExpandRows(rand.New(rand.NewSource(3)), 300)
	for _, f := range expandFiles(t, rows) {
		t.Run(f.name, func(t *testing.T) {
			keyCol, _, _ := GetColumnIndexByPath(f.pf, "a.k")
			valCol, _, _ := GetColumnIndexByPath(f.pf, "a.v")
			pred := NewStringEqualPredicate("b")

			// expected: the values of each attribute with key x that has a value b
			want := map[RowNumber][]string{}
			for _, list := range expandLists(expandReadAll(t, f.pf, valCol)) {
				attr := TruncateRowNumber(1, list[0].rn)
				var vals []string
				keep := false
				for _, h := range list {
					vals = append(vals, h.v)
					keep = keep || (!h.null && h.v == "b")
				}
				if keep && expandKeyAt(rows, attr) == "x" {
					want[attr] = vals
				}
			}

			keyIter := NewSyncIterator(context.TODO(), f.pf.RowGroups(), keyCol, SyncIteratorOptSelectAs("k"), SyncIteratorOptPredicate(NewStringEqualPredicate("x")), SyncIteratorOptMaxDefinitionLevel(1))
			valIter := NewSyncIterator(context.TODO(), f.pf.RowGroups(), valCol, SyncIteratorOptSelectAs("v"), SyncIteratorOptPredicate(pred),
				SyncIteratorOptMaxDefinitionLevel(expandLevel), SyncIteratorOptBufferSize(3), SyncIteratorOptExpandLists())
			join := NewJoinIterator(1, []Iterator{keyIter, valIter}, nil)
			defer join.Close()

			got := map[RowNumber][]string{}
			for {
				res, err := join.Next()
				require.NoError(t, err)
				if res == nil {
					break
				}
				attr := TruncateRowNumber(1, res.RowNumber)
				for _, e := range res.Entries {
					if e.Key == "v" {
						got[attr] = append(got[attr], string(e.Value.ByteArray()))
					}
				}
			}
			require.NotEmpty(t, want)
			require.Equal(t, want, got)
		})
	}
}

// TestSyncIteratorExpandListsInert checks that the option changes nothing on columns it
// doesn't apply to, when the max definition level doesn't match the column, or when the
// predicate keeps every non-null value.
func TestSyncIteratorExpandListsInert(t *testing.T) {
	type optAttr struct {
		V *string `parquet:"v,dict"`
	}
	type optRow struct {
		Attrs []optAttr `parquet:"a"`
	}
	type flatRow struct {
		I int64  `parquet:"i"`
		S string `parquet:"s,dict"`
	}
	rng := rand.New(rand.NewSource(4))
	optRows := make([]optRow, 200)
	for i := range optRows {
		for range rng.Intn(4) {
			var a optAttr
			if rng.Intn(4) > 0 {
				s := string(rune('a' + rng.Intn(3)))
				a.V = &s
			}
			optRows[i].Attrs = append(optRows[i].Attrs, a)
		}
	}
	flatRows := make([]flatRow, 20)
	for i := range flatRows {
		flatRows[i] = flatRow{I: int64(i % 5), S: fmt.Sprint(i % 5)}
	}
	listRows := genExpandRows(rand.New(rand.NewSource(6)), 200)

	optFile := writeExpandFile(t, optRows, parquet.PageBufferSize(256))
	flatFile := writeExpandFile(t, flatRows)
	listFile := writeExpandFile(t, expandDictRows(listRows))
	tcs := []struct {
		name   string
		pf     *parquet.File
		path   string
		maxDef int
		pred   Predicate
	}{
		{name: "repetition below definition level", pf: optFile, path: "a.v", maxDef: 2, pred: NewStringEqualPredicate("a")},
		{name: "required int", pf: flatFile, path: "i", maxDef: 0, pred: NewIntBetweenPredicate(3, 3)},
		{name: "required dict string", pf: flatFile, path: "s", maxDef: 0, pred: NewStringEqualPredicate("3")},
		{name: "max definition level too low", pf: optFile, path: "a.v", maxDef: 1, pred: NewStringEqualPredicate("a")},
		{name: "list max definition level too low", pf: listFile, path: "a.v", maxDef: 1, pred: NewStringEqualPredicate("a")},
		{name: "skip nils", pf: listFile, path: "a.v", maxDef: expandLevel, pred: NewSkipNilsPredicate()},
		{name: "or with nil", pf: listFile, path: "a.v", maxDef: expandLevel, pred: NewOrPredicate(NewStringEqualPredicate("a"), nil)},
		{name: "or with skip nils", pf: listFile, path: "a.v", maxDef: expandLevel, pred: NewOrPredicate(NewSkipNilsPredicate(), NewStringEqualPredicate("a"))},
	}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			col, _, _ := GetColumnIndexByPath(tc.pf, tc.path)
			read := func(opts ...SyncIteratorOpt) []expandHit {
				opts = append(opts, SyncIteratorOptSelectAs("v"), SyncIteratorOptPredicate(tc.pred), SyncIteratorOptMaxDefinitionLevel(tc.maxDef))
				it := NewSyncIterator(context.TODO(), tc.pf.RowGroups(), col, opts...)
				defer it.Close()
				require.False(t, it.expandLists)
				var hits []expandHit
				for {
					res, err := it.Next()
					require.NoError(t, err)
					if res == nil {
						return hits
					}
					hits = append(hits, expandHit{rn: res.RowNumber, v: res.Entries[0].Value.String(), null: res.Entries[0].Value.IsNull()})
				}
			}
			want := read()
			require.NotEmpty(t, want)
			require.Equal(t, want, read(SyncIteratorOptExpandLists()))
		})
	}
}

func TestSyncIteratorExpandListsInt(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	rows := make([]expandIntRow, 2000)
	for i := range rows {
		for range rng.Intn(4) {
			var a expandIntAttr
			for range rng.Intn(8) {
				a.Values = append(a.Values, int64(rng.Intn(6)))
			}
			rows[i].Attrs = append(rows[i].Attrs, a)
		}
	}
	type hit struct {
		rn   RowNumber
		v    int64
		null bool
	}
	read := func(it Iterator) []hit {
		defer it.Close()
		var hits []hit
		for {
			res, err := it.Next()
			require.NoError(t, err)
			if res == nil {
				return hits
			}
			v := res.Entries[0].Value
			hits = append(hits, hit{res.RowNumber, v.Int64(), v.IsNull()})
		}
	}

	for _, opts := range [][]parquet.WriterOption{nil, {parquet.PageBufferSize(256), parquet.MaxRowsPerRowGroup(70)}} {
		pf := writeExpandFile(t, rows, opts...)
		col, _, _ := GetColumnIndexByPath(pf, "a.v")

		// expected: every list with a 3
		var want, list []hit
		flush := func() {
			for _, h := range list {
				if !h.null && h.v == 3 {
					want = append(want, list...)
					break
				}
			}
		}
		for _, h := range read(NewSyncIterator(context.TODO(), pf.RowGroups(), col, SyncIteratorOptSelectAs("v"), SyncIteratorOptMaxDefinitionLevel(expandLevel))) {
			if len(list) > 0 && !h.null && h.rn[expandLevel] > 0 {
				list = append(list, h)
				continue
			}
			flush()
			list = []hit{h}
		}
		flush()
		require.NotEmpty(t, want)

		for _, readSize := range []int{1, 2, 5, 1000} {
			got := read(NewSyncIterator(context.TODO(), pf.RowGroups(), col, SyncIteratorOptSelectAs("v"), SyncIteratorOptPredicate(NewIntBetweenPredicate(3, 3)),
				SyncIteratorOptMaxDefinitionLevel(expandLevel), SyncIteratorOptBufferSize(readSize), SyncIteratorOptExpandLists()))
			require.Equal(t, want, got, "readSize=%d", readSize)
		}
	}
}

func TestSyncIteratorExpandListsStats(t *testing.T) {
	rows := []expandRow{
		{Attrs: []expandAttr{{Key: "x", Values: []string{"a", "b", "c"}}, {Key: "y", Values: []string{"b"}}}},
		{Attrs: []expandAttr{{Key: "x", Values: []string{"c", "d"}}}},
	}
	for _, f := range []*parquet.File{writeExpandFile(t, rows), writeExpandFile(t, expandDictRows(rows))} {
		col, _, _ := GetColumnIndexByPath(f, "a.v")
		it := NewSyncIterator(context.TODO(), f.RowGroups(), col, SyncIteratorOptSelectAs("v"), SyncIteratorOptPredicate(NewStringEqualPredicate("b")),
			SyncIteratorOptMaxDefinitionLevel(expandLevel), SyncIteratorOptExpandLists())

		var got []expandHit
		for {
			res, err := it.Next()
			require.NoError(t, err)
			if res == nil {
				break
			}
			got = append(got, newExpandHit(res))
		}
		require.Equal(t, []expandHit{
			{rn: RowNumber{0, 0, 0, -1, -1, -1, -1, -1}, v: "a"},
			{rn: RowNumber{0, 0, 1, -1, -1, -1, -1, -1}, v: "b"},
			{rn: RowNumber{0, 0, 2, -1, -1, -1, -1, -1}, v: "c"},
			{rn: RowNumber{0, 1, 0, -1, -1, -1, -1, -1}, v: "b"},
		}, got)
		require.Equal(t, int64(2), it.Stats().ExpandedValues)
		it.Close()
	}
}

func FuzzSyncIteratorExpandLists(f *testing.F) {
	f.Add(int64(1), uint8(3), uint16(256), uint8(40), uint8(0), uint8(0), uint8(0))
	f.Add(int64(2), uint8(1), uint16(128), uint8(7), uint8(1), uint8(1), uint8(2))
	f.Add(int64(3), uint8(7), uint16(1024), uint8(100), uint8(2), uint8(2), uint8(0))
	f.Add(int64(4), uint8(200), uint16(64), uint8(1), uint8(0), uint8(3), uint8(3))
	f.Add(int64(5), uint8(2), uint16(300), uint8(20), uint8(2), uint8(4), uint8(1))

	f.Fuzz(func(t *testing.T, seed int64, readSize uint8, pageSize uint16, rowsPerGroup uint8, encoding, predIdx, samplerK uint8) {
		rng := rand.New(rand.NewSource(seed))
		rows := genExpandRows(rng, 50+rng.Intn(200))
		opts := []parquet.WriterOption{parquet.PageBufferSize(int(pageSize%4096) + 32), parquet.MaxRowsPerRowGroup(int64(rowsPerGroup) + 1)}
		var pf *parquet.File
		switch encoding % 3 {
		case 0:
			pf = writeExpandFile(t, rows, opts...)
		case 1:
			pf = writeExpandFile(t, expandDictRows(rows), opts...)
		default:
			pf = writeExpandFile(t, expandDictRows(rows), append(opts, parquet.DictionaryMaxBytes(64))...)
		}

		preds := expandPredicateList(t)
		runExpandOps(t, pf, preds[int(predIdx)%len(preds)], int(readSize)+1, int(samplerK%4), rng)
	})
}

// runExpandOps runs random Next and SeekTo calls on an expanding iterator and compares
// every result with expandModel. samplerK > 0 adds a sampler that keeps every k-th value.
func runExpandOps(t *testing.T, pf *parquet.File, pred Predicate, readSize, samplerK int, rng *rand.Rand) {
	t.Helper()
	col, _, _ := GetColumnIndexByPath(pf, "a.v")
	all := expandReadAll(t, pf, col)
	model := &expandModel{lists: expandLists(all), pred: pred}

	opts := []SyncIteratorOpt{
		SyncIteratorOptSelectAs("v"), SyncIteratorOptPredicate(pred),
		SyncIteratorOptMaxDefinitionLevel(expandLevel), SyncIteratorOptBufferSize(readSize), SyncIteratorOptExpandLists(),
	}
	var sampler *expandSampler
	if samplerK > 0 {
		model.sampler = &expandSampler{k: samplerK}
		sampler = &expandSampler{k: samplerK}
		opts = append(opts, SyncIteratorOptSampler(sampler))
	}
	it := NewSyncIterator(context.TODO(), pf.RowGroups(), col, opts...)
	defer it.Close()

	for step := 0; ; step++ {
		var (
			res  *IteratorResult
			err  error
			want *expandHit
			op   = "Next()"
		)
		if len(all) > 0 && rng.Intn(3) == 0 {
			// seek above the list level to a position at, before or past a value
			level := rng.Intn(expandLevel)
			to := TruncateRowNumber(level, all[rng.Intn(len(all))].rn)
			if rng.Intn(2) == 0 {
				to[level]++
			}
			op = fmt.Sprintf("SeekTo(%v, %d)", to, level)
			want = model.next(&to, level)
			res, err = it.SeekTo(to, level)
		} else {
			want = model.next(nil, 0)
			res, err = it.Next()
		}
		require.NoError(t, err, "step %d: %s", step, op)

		if want == nil {
			require.Nil(t, res, "step %d: %s", step, op)
			break
		}
		require.NotNil(t, res, "step %d: %s, want %v", step, op, *want)
		require.Equal(t, *want, newExpandHit(res), "step %d: %s", step, op)
	}
	if sampler != nil {
		require.Equal(t, model.sampler.n, sampler.n, "sampler calls")
	}
}

// expandModel is a reference implementation of an expanding iterator's Next and SeekTo.
type expandModel struct {
	lists   [][]expandHit
	list    int // next list
	elem    int // next element of lists[list]
	pending []expandHit
	pred    Predicate
	sampler *expandSampler
}

func (m *expandModel) next(to *RowNumber, level int) *expandHit {
	before := func(h expandHit) bool { return to != nil && CompareRowNumbers(level, h.rn, *to) < 0 }
	for len(m.pending) > 0 {
		h := m.pending[0]
		m.pending = m.pending[1:]
		if !before(h) {
			return &h
		}
	}
	for ; m.list < len(m.lists); m.list, m.elem = m.list+1, 0 {
		l := m.lists[m.list]
		for m.elem < len(l) {
			h := l[m.elem]
			m.elem++
			if before(h) || !m.pred.KeepValue(h.value()) || (m.sampler != nil && !m.sampler.Sample()) {
				continue
			}
			m.list, m.elem = m.list+1, 0
			m.pending = l[1:]
			return &l[0]
		}
	}
	return nil
}

// expandSampler keeps every k-th value.
type expandSampler struct {
	k, n int
}

func (s *expandSampler) Expect(uint64) {}

func (s *expandSampler) Sample() bool {
	s.n++
	return s.n%s.k == 0
}

// expandOrNull keeps nulls and the values pred keeps.
type expandOrNull struct {
	pred Predicate
}

func (p expandOrNull) String() string {
	return "orNull(" + p.pred.String() + ")"
}

func (p expandOrNull) KeepValue(v parquet.Value) bool {
	return v.IsNull() || p.pred.KeepValue(v)
}

func (p expandOrNull) KeepRange(_, _ parquet.Value) bool {
	return true
}

func (p expandOrNull) SupportsColumnIndexPruning() bool {
	return false
}

// expandOracle returns what an expanding iterator returns: every list, from all, that has an
// element kept by pred. A null or a scalar is a list with one element.
func expandOracle(all []expandHit, pred Predicate) []expandHit {
	var res []expandHit
	for _, list := range expandLists(all) {
		for _, h := range list {
			if pred.KeepValue(h.value()) {
				res = append(res, list...)
				break
			}
		}
	}
	return res
}

// expandLists splits all into lists: an element whose last row number level is above 0
// continues the list of the element before it.
func expandLists(all []expandHit) [][]expandHit {
	var lists [][]expandHit
	for _, h := range all {
		if len(lists) > 0 && !h.null && h.rn[expandLevel] > 0 {
			lists[len(lists)-1] = append(lists[len(lists)-1], h)
			continue
		}
		lists = append(lists, []expandHit{h})
	}
	return lists
}

func expandLongestList(all []expandHit) int {
	longest := 0
	for _, l := range expandLists(all) {
		longest = max(longest, len(l))
	}
	return longest
}

// expandReadAll returns every value of the column, including nulls.
func expandReadAll(t testing.TB, pf *parquet.File, col int) []expandHit {
	it := NewSyncIterator(context.TODO(), pf.RowGroups(), col, SyncIteratorOptSelectAs("v"), SyncIteratorOptMaxDefinitionLevel(expandLevel))
	defer it.Close()
	var all []expandHit
	for {
		res, err := it.Next()
		require.NoError(t, err)
		if res == nil {
			return all
		}
		all = append(all, newExpandHit(res))
	}
}

func (h expandHit) value() parquet.Value {
	if h.null {
		return parquet.Value{}
	}
	return parquet.ValueOf(h.v)
}

func newExpandHit(res *IteratorResult) expandHit {
	v := res.Entries[0].Value
	if v.IsNull() {
		return expandHit{rn: res.RowNumber, null: true}
	}
	return expandHit{rn: res.RowNumber, v: string(v.ByteArray())}
}

func expandKeyAt(rows []expandRow, attr RowNumber) string {
	return rows[attr[0]].Attrs[attr[1]].Key
}

// genExpandRows returns rows with empty lists, scalars, short lists and lists longer than small
// read sizes. Rare unique values overflow small dictionaries.
func genExpandRows(rng *rand.Rand, n int) []expandRow {
	rows := make([]expandRow, n)
	for i := range rows {
		for range rng.Intn(4) {
			a := expandAttr{Key: []string{"x", "y"}[rng.Intn(2)]}
			var size int
			switch p := rng.Intn(20); {
			case p < 2:
				size = 0
			case p < 8:
				size = 1
			case p < 17:
				size = 2 + rng.Intn(4)
			default:
				size = 6 + rng.Intn(20)
			}
			for range size {
				v := string(rune('a' + rng.Intn(5)))
				if rng.Intn(10) == 0 {
					v = fmt.Sprintf("u%d", rng.Intn(1000))
				}
				a.Values = append(a.Values, v)
			}
			rows[i].Attrs = append(rows[i].Attrs, a)
		}
	}
	return rows
}

func expandDictRows(rows []expandRow) []expandDictRow {
	res := make([]expandDictRow, len(rows))
	for i, r := range rows {
		for _, a := range r.Attrs {
			res[i].Attrs = append(res[i].Attrs, expandDictAttr(a))
		}
	}
	return res
}

func expandFiles(t testing.TB, rows []expandRow) []expandFile {
	small := []parquet.WriterOption{parquet.PageBufferSize(256), parquet.MaxRowsPerRowGroup(70)}
	return []expandFile{
		{name: "plain", pf: writeExpandFile(t, rows)},
		{name: "plain small pages", pf: writeExpandFile(t, rows, small...)},
		{name: "dict", pf: writeExpandFile(t, expandDictRows(rows)), dict: true},
		{name: "dict small pages", pf: writeExpandFile(t, expandDictRows(rows), small...), dict: true},
		// the dictionary overflows, later pages fall back to plain encoding
		{name: "mixed", pf: writeExpandFile(t, expandDictRows(rows), append(small, parquet.DictionaryMaxBytes(64))...), dict: true, mixed: true},
	}
}

func expandPredicates(t testing.TB) map[string]Predicate {
	regex, err := NewRegexInPredicate([]string{"u.*"})
	require.NoError(t, err)
	return map[string]Predicate{
		"equal":         NewStringEqualPredicate("a"),
		"not equal":     NewStringNotEqualPredicate("a"),
		"in":            NewStringInPredicate([]string{"b", "e"}),
		"regex":         regex,
		"equal or null": expandOrNull{pred: NewStringEqualPredicate("c")},
	}
}

func expandPredicateList(t testing.TB) []Predicate {
	m := expandPredicates(t)
	return []Predicate{m["equal"], m["not equal"], m["in"], m["regex"], m["equal or null"]}
}

// expandHasMixedChunk reports whether a chunk of the column has dictionary and plain pages.
func expandHasMixedChunk(t testing.TB, pf *parquet.File, col int) bool {
	for _, rg := range pf.RowGroups() {
		pages := rg.ColumnChunks()[col].Pages()
		dict, plain := false, false
		for {
			pg, err := pages.ReadPage()
			if pg == nil || err != nil {
				break
			}
			dict = dict || pg.Dictionary() != nil
			plain = plain || pg.Dictionary() == nil
			parquet.Release(pg)
		}
		require.NoError(t, pages.Close())
		if dict && plain {
			return true
		}
	}
	return false
}

func writeExpandFile[T any](t testing.TB, rows []T, opts ...parquet.WriterOption) *parquet.File {
	buf := new(bytes.Buffer)
	w := parquet.NewGenericWriter[T](buf, opts...)
	_, err := w.Write(rows)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	pf, err := parquet.OpenFile(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	require.NoError(t, err)
	return pf
}

type expandIntAttr struct {
	Values []int64 `parquet:"v"`
}

type expandIntRow struct {
	Attrs []expandIntAttr `parquet:"a"`
}

// BenchmarkSyncIteratorExpandLists reads a value column with and without list expansion. In
// "scalars" every attribute has one value, in "arrays" 10% of the attributes have 3 to 10.
func BenchmarkSyncIteratorExpandLists(b *testing.B) {
	const numRows = 20_000
	gen := func(arrays bool) ([]expandRow, []expandIntRow) {
		rng := rand.New(rand.NewSource(1))
		strRows := make([]expandRow, numRows)
		intRows := make([]expandIntRow, numRows)
		for i := range numRows {
			for range 10 {
				size := 1
				if arrays && rng.Intn(10) == 0 {
					size = 3 + rng.Intn(8)
				}
				var sa expandAttr
				var ia expandIntAttr
				for range size {
					n := rng.Intn(20)
					sa.Values = append(sa.Values, fmt.Sprintf("v%d", n))
					ia.Values = append(ia.Values, int64(n))
				}
				strRows[i].Attrs = append(strRows[i].Attrs, sa)
				intRows[i].Attrs = append(intRows[i].Attrs, ia)
			}
		}
		return strRows, intRows
	}

	for _, data := range []string{"scalars", "arrays"} {
		strRows, intRows := gen(data == "arrays")
		files := []struct {
			name             string
			pf               *parquet.File
			keepAll, selects Predicate
		}{
			{"plain", writeExpandFile(b, strRows), NewStringNotEqualPredicate("zzz"), NewStringEqualPredicate("v1")},
			{"dict", writeExpandFile(b, expandDictRows(strRows)), NewStringNotEqualPredicate("zzz"), NewStringEqualPredicate("v1")},
			{"int", writeExpandFile(b, intRows), NewIntBetweenPredicate(0, 100), NewIntBetweenPredicate(1, 1)},
		}
		for _, f := range files {
			col, _, _ := GetColumnIndexByPath(f.pf, "a.v")
			for _, pred := range []struct {
				name string
				p    Predicate
			}{{"keepAll", f.keepAll}, {"selective", f.selects}} {
				for _, expand := range []bool{false, true} {
					b.Run(fmt.Sprintf("%s/%s/%s/expand=%t", data, f.name, pred.name, expand), func(b *testing.B) {
						opts := []SyncIteratorOpt{SyncIteratorOptSelectAs("v"), SyncIteratorOptPredicate(pred.p), SyncIteratorOptMaxDefinitionLevel(expandLevel)}
						if expand {
							opts = append(opts, SyncIteratorOptExpandLists())
						}
						var values, expanded int64
						for b.Loop() {
							it := NewSyncIterator(context.TODO(), f.pf.RowGroups(), col, opts...)
							for {
								res, err := it.Next()
								require.NoError(b, err)
								if res == nil {
									break
								}
								values++
							}
							expanded += it.Stats().ExpandedValues
							it.Close()
						}
						b.ReportMetric(float64(values)/float64(b.N), "values/op")
						b.ReportMetric(float64(expanded)/float64(b.N), "expandedValues/op")
					})
				}
			}
		}
	}
}
