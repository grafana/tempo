package parquetquery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sync"

	"github.com/grafana/dskit/user"
	"github.com/grafana/tempo/v3/pkg/parquetquery/intern"
	"github.com/grafana/tempo/v3/pkg/util"
	pq "github.com/parquet-go/parquet-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// RowNumber is the sequence of row numbers uniquely identifying a value
// in a tree of nested columns, starting at the top-level and including
// another row number for each level of nesting. -1 is a placeholder
// for undefined at lower levels.  RowNumbers can be compared for full
// equality using the == operator, or can be compared partially, looking
// for equal lineages down to a certain level.
// For example given the following tree, the row numbers would be:
//
//	A          0, -1, -1
//	  B        0,  0, -1
//	  C        0,  1, -1
//	    D      0,  1,  0
//	  E        0,  2, -1
//
// Currently supports 8 levels of nesting which should be enough for anybody. :)
type RowNumber [8]int32

const MaxDefinitionLevel = 7

var tracer = otel.Tracer("pkg/parquetquery")

// EmptyRowNumber creates an empty invalid row number.
func EmptyRowNumber() RowNumber {
	return RowNumber{-1, -1, -1, -1, -1, -1, -1, -1}
}

// MaxRowNumber is a helper that represents the maximum(-ish) representable value.
func MaxRowNumber() RowNumber {
	return RowNumber{math.MaxInt32}
}

// CompareRowNumbers compares the sequences of row numbers in
// a and b for partial equality, descending from top-level
// through the given definition level.
// For example, definition level 1 means that row numbers are compared
// at two levels of nesting, the top-level and 1 level of nesting
// below.
func CompareRowNumbers(upToDefinitionLevel int, a, b RowNumber) int {
	for i := 0; i <= upToDefinitionLevel; i++ {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}

// EqualRowNumber compares the sequences of row numbers in a and b
// for partial equality. A little faster than CompareRowNumbers(d,a,b)==0
func EqualRowNumber(upToDefinitionLevel int, a, b RowNumber) bool {
	// Compare in reverse order because most row number activity
	// occurs at the deeper definition levels.
	for i := upToDefinitionLevel; i >= 0; i-- {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func truncateRowNumberSlow(definitionLevelToKeep int, t RowNumber) RowNumber {
	n := EmptyRowNumber()
	for i := 0; i <= definitionLevelToKeep; i++ {
		n[i] = t[i]
	}
	return n
}

func TruncateRowNumber(definitionLevelToKeep int, t RowNumber) RowNumber {
	switch definitionLevelToKeep {
	case 0:
		return RowNumber{t[0], -1, -1, -1, -1, -1, -1, -1}
	case 1:
		return RowNumber{t[0], t[1], -1, -1, -1, -1, -1, -1}
	case 2:
		return RowNumber{t[0], t[1], t[2], -1, -1, -1, -1, -1}
	case 3:
		return RowNumber{t[0], t[1], t[2], t[3], -1, -1, -1, -1}
	case 4:
		return RowNumber{t[0], t[1], t[2], t[3], t[4], -1, -1, -1}
	case 5:
		return RowNumber{t[0], t[1], t[2], t[3], t[4], t[5], -1, -1}
	case 6:
		return RowNumber{t[0], t[1], t[2], t[3], t[4], t[5], t[6], -1}
	case 7:
		return RowNumber{t[0], t[1], t[2], t[3], t[4], t[5], t[6], t[7]}
	default:
		panic(fmt.Sprintf("definition level out of bound: should be [0:7] but got %d", definitionLevelToKeep))
	}
}

func (t *RowNumber) Valid() bool {
	return t[0] >= 0
}

// Next increments and resets the row numbers according
// to the given repetition and definition levels. Examples
// from the Dremel whitepaper:
// https://storage.googleapis.com/pub-tools-public-publication-data/pdf/36632.pdf
// Name.Language.Country
// | value  | r | d | expected RowNumber
// |--------|---|---|-------------------
// |        |   |   | { -1, -1, -1, -1 }  <-- starting position
// | us     | 0 | 3 | {  0,  0,  0,  0 }
// | null   | 2 | 2 | {  0,  0,  1, -1 }
// | null   | 1 | 1 | {  0,  1, -1, -1 }
// | gb     | 1 | 3 | {  0,  2,  0,  0 }
// | null   | 0 | 1 | {  1,  0, -1, -1 }
func (t *RowNumber) Next(repetitionLevel, definitionLevel, maxDefinitionLevel int) {
	t[repetitionLevel]++

	// New children up through the definition level
	for i := repetitionLevel + 1; i <= definitionLevel; i++ {
		t[i] = 0
	}

	// // Children past the definition level are undefined
	for i := definitionLevel + 1; i < len(t) && i <= maxDefinitionLevel; i++ {
		t[i] = -1
	}
}

// Skip rows at the root-level.
func (t *RowNumber) Skip(numRows int64) {
	t[0] += int32(numRows)
	for i := 1; i < len(t); i++ {
		t[i] = -1
	}
}

// Preceding returns the largest representable row number that is immediately prior to this
// one. Think of it like math.NextAfter but for segmented row numbers. Examples:
//
//		RowNumber 1000.0.0 (defined at 3 levels) is preceded by 999.max.max
//	    RowNumber 1000.-1.-1 (defined at 1 level) is preceded by 999.-1.-1
func (t RowNumber) Preceding() RowNumber {
	for i := len(t) - 1; i >= 0; i-- {
		switch t[i] {
		case -1:
			continue
		case 0:
			t[i] = math.MaxInt32
		default:
			t[i]--
			return t
		}
	}
	return t
}

// Releaser can be implemented by types stored in OtherEntries. If the entry
// implements Releaser, iterators will call it when discarding unused values when Seeking.
type Releaser interface {
	Release()
}

// IteratorResult is a row of data with a row number and named columns of data.
// Internally it has an unstructured list for efficient collection. The ToMap()
// function can be used to make inspection easier.
type IteratorResult struct {
	RowNumber RowNumber
	Entries   []struct {
		Key   string
		Value pq.Value
	}
	OtherEntries []struct {
		Key   string
		Value interface{}
	}
}

func (r *IteratorResult) Reset() {
	r.Entries = r.Entries[:0]
	r.OtherEntries = r.OtherEntries[:0]
}

func (r *IteratorResult) Release() {
	for _, e := range r.OtherEntries {
		if releaser, ok := e.Value.(Releaser); ok {
			releaser.Release()
		}
	}
}

func (r *IteratorResult) Append(rr *IteratorResult) {
	if len(rr.Entries) > 0 {
		r.Entries = append(r.Entries, rr.Entries...)
	}
	if len(rr.OtherEntries) > 0 {
		r.OtherEntries = append(r.OtherEntries, rr.OtherEntries...)
	}
}

func (r *IteratorResult) AppendValue(k string, v pq.Value) {
	r.Entries = append(r.Entries, struct {
		Key   string
		Value pq.Value
	}{k, v})
}

func (r *IteratorResult) AppendOtherValue(k string, v interface{}) {
	r.OtherEntries = append(r.OtherEntries, struct {
		Key   string
		Value interface{}
	}{k, v})
}

func (r *IteratorResult) OtherValueFromKey(k string) interface{} {
	for _, e := range r.OtherEntries {
		if e.Key == k {
			return e.Value
		}
	}
	return nil
}

// ToMap converts the unstructured list of data into a map containing an entry
// for each column, and the lists of values.  The order of columns is
// not preseved, but the order of values within each column is.
func (r *IteratorResult) ToMap() map[string][]pq.Value {
	m := map[string][]pq.Value{}
	for _, e := range r.Entries {
		m[e.Key] = append(m[e.Key], e.Value)
	}
	return m
}

// Columns gets the values for each named column. The order of returned values
// matches the order of names given. This is more efficient than converting to a map.
func (r *IteratorResult) Columns(buffer [][]pq.Value, names ...string) [][]pq.Value {
	if cap(buffer) < len(names) {
		buffer = make([][]pq.Value, len(names))
	} else {
		buffer = buffer[:len(names)]
	}
	for i := range buffer {
		buffer[i] = buffer[i][:0]
	}

	for _, e := range r.Entries {
		for i := range names {
			if e.Key == names[i] {
				buffer[i] = append(buffer[i], e.Value)
				break
			}
		}
	}
	return buffer
}

// iterator - Every iterator follows this interface and can be composed.
type Iterator interface {
	fmt.Stringer

	// Next returns nil when done
	Next() (*IteratorResult, error)

	// Like Next but skips over results until reading >= the given location
	SeekTo(t RowNumber, definitionLevel int) (*IteratorResult, error)

	Close()
}

var syncIteratorPool = sync.Pool{
	New: func() interface{} {
		return []pq.Value{}
	},
}

func syncIteratorPoolGet(capacity, length int) []pq.Value {
	res := syncIteratorPool.Get().([]pq.Value)
	if cap(res) < capacity {
		res = make([]pq.Value, capacity)
	}
	res = res[:length]
	return res
}

func syncIteratorPoolPut(b []pq.Value) {
	for i := range b {
		b[i] = pq.Value{}
	}
	syncIteratorPool.Put(b) // nolint: staticcheck
}

type JoinIteratorOption interface {
	applyToJoinIterator(*JoinIterator)
}

type LeftJoinIteratorOption interface {
	applyToLeftJoinIterator(*LeftJoinIterator)
}

type CollectorOption struct {
	collector Collector
}

func (c CollectorOption) applyToLeftJoinIterator(j *LeftJoinIterator) {
	j.collector = c.collector
}

func WithCollector(c Collector) CollectorOption {
	return CollectorOption{c}
}

type PoolOption struct {
	pool *ResultPool
}

// WithPool allows setting a custom result pool for this iterator. Custom pooling
// can be useful to keep similar sized results together or to isolate data. By
// default all iterators use a shared pool.
func WithPool(p *ResultPool) PoolOption {
	return PoolOption{p}
}

func (o PoolOption) applyToJoinIterator(j *JoinIterator) {
	j.pool = o.pool
}

func (o PoolOption) applyToLeftJoinIterator(j *LeftJoinIterator) {
	j.pool = o.pool
}

type NameOption struct {
	name string
}

func WithName(name string) NameOption {
	return NameOption{name}
}

func (o NameOption) applyToLeftJoinIterator(j *LeftJoinIterator) {
	j.name = o.name
}

type IteratorOption struct {
	definitionLevel int
	iter            Iterator
	optional        bool
	param           any
}

func WithIterator(definitionLevel int, iter Iterator, optional bool, param any) IteratorOption {
	return IteratorOption{
		definitionLevel: definitionLevel,
		iter:            iter,
		optional:        optional,
		param:           param,
	}
}

func (o IteratorOption) applyToLeftJoinIterator(j *LeftJoinIterator) {
	if o.optional {
		j.optional = append(j.optional, o.iter)
		j.defLevelsOptional = append(j.defLevelsOptional, o.definitionLevel)
		j.paramsOptional = append(j.paramsOptional, o.param)
	} else {
		j.required = append(j.required, o.iter)
		j.defLevelsRequired = append(j.defLevelsRequired, o.definitionLevel)
		j.paramsRequired = append(j.paramsRequired, o.param)
	}
}

type SyncIteratorOpt func(i *SyncIterator)

// SyncIteratorOptIntern enables interning of string values.
// This is useful when the same string value is repeated many times.
// Not recommended with (very) high cardinality columns, such as UUIDs (spanID and traceID).
func SyncIteratorOptIntern() SyncIteratorOpt {
	return func(i *SyncIterator) {
		i.interner = intern.New()
	}
}

// SyncIteratorOptPredicate uses the given predicate to filter column values.
func SyncIteratorOptPredicate(p Predicate) SyncIteratorOpt {
	return func(i *SyncIterator) {
		i.filter = p
	}
}

// SyncIteratorOptColumnName sets the column name for the iterator.
// This is used for tracing and debugging only. All work is done
// using the column index which is a required parameter on creation.
func SyncIteratorOptColumnName(columnName string) SyncIteratorOpt {
	return func(i *SyncIterator) {
		i.columnName = columnName
	}
}

// SyncIteratorOptSelectAs returns the values of the columns with this name
// in the IteratorResult. By default the iterator only looks for matches and
// returns their row numbers. This option is used when you also want the actual
// found values back.
func SyncIteratorOptSelectAs(selectAs string) SyncIteratorOpt {
	return func(i *SyncIterator) {
		i.selectAs = selectAs
	}
}

// SyncIteratorOptBufferSize overrides the default buffer size. This is how many
// values are unpacked from the column on each read.
func SyncIteratorOptBufferSize(bufferSize int) SyncIteratorOpt {
	return func(i *SyncIterator) {
		i.readSize = bufferSize
	}
}

// SyncIteratorOptMaxDefinitionLevel specifies the maximum definition level that
// can be expected for this column. Allows for better efficiency, but not
// required for correct behavior, except with SyncIteratorOptExpandLists.
func SyncIteratorOptMaxDefinitionLevel(maxDefinitionLevel int) SyncIteratorOpt {
	return func(i *SyncIterator) {
		i.maxDefinitionLevel = maxDefinitionLevel
	}
}

// SyncIteratorOptExpandLists makes the iterator return every element of a list in which at
// least one element passes the filter and the sampler. The elements are returned in order, one
// result each. It applies to the innermost list of a repeated column whose max repetition
// level equals its max definition level, which must be set with
// SyncIteratorOptMaxDefinitionLevel. It has no effect on other columns, or without a filter that
// can drop non-null values.
// A seek at the definition level of the list returns the list from the first kept element at
// or after the target.
func SyncIteratorOptExpandLists() SyncIteratorOpt {
	return func(i *SyncIterator) {
		i.expandLists = true
	}
}

// Sampler thins values during iteration. It is intentionally narrower than
// traceql.Sampler so this package takes no dependency on traceql.
type Sampler interface {
	// Expect reports an accepted page's value count: the population to sample from.
	Expect(count uint64)
	Sample() bool
}

// SyncIteratorOptSampler applies a sampler to values that pass the predicate.
func SyncIteratorOptSampler(s Sampler) SyncIteratorOpt {
	return func(i *SyncIterator) {
		i.sampler = s
	}
}

// SyncIterator is a synchronous column iterator. It scans through the given row
// groups and column, and applies the optional predicate to each chunk, page, and value.
// Results are read by calling Next() until it returns nil.
type SyncIterator struct {
	// Config
	column     int
	columnName string
	selectAs   string
	rgs        []pq.RowGroup
	rgsMin     []RowNumber
	rgsMax     []RowNumber // Exclusive, row number of next one past the row group
	readSize   int
	filter     Predicate
	stats      PredicateStats // chunk/page/value decisions of filter; exported as metrics on Close
	tenant     string         // label for exported stats, from ctx
	sampler    Sampler

	expandLists bool // see SyncIteratorOptExpandLists

	// Status
	span            trace.Span
	curr            RowNumber
	currRowGroup    pq.RowGroup
	currRowGroupMin RowNumber
	currRowGroupMax RowNumber
	currChunk       *ColumnChunkHelper
	currPage        pq.Page
	currPageMin     RowNumber
	currPageMax     RowNumber
	currValues      pq.ValueReader
	currBuf         []pq.Value
	currBufN        int
	currPageN       int
	expandEnd       int            // exclusive end of the list being expanded: an index of currBuf, or a slot of a dictionary page
	at              IteratorResult // Current value pointed at by iterator. Returned by call Next and SeekTo, valid until next call.

	// Seek scratch state owned by next(). Copied from its arguments so the
	// hot loop can compare in place without growing next's stack frame.
	seekTo              RowNumber
	seekDefinitionLevel int

	maxDefinitionLevel int

	dictPageReader dictPageReader // dictionary pushdown, see dict_pushdown.go

	interner   *intern.Interner
	makeResult func(t RowNumber, v *pq.Value) *IteratorResult
}

var _ Iterator = (*SyncIterator)(nil)

// NewSyncIterator iterates values in a column of a parquet file. Required values
// are the numeric column index and the row groups to iterate over.  The column index
// can be found by name using GetColumnIndexByPath.  By default it does the minimal
// amount of work, which is to scan for matches (using the given predicate if specified),
// and return their row values. To retrieve the found values back, pass SyncIteratorOptSelectAs.
//
// Not safe for concurrent use.
func NewSyncIterator(ctx context.Context, rgs []pq.RowGroup, column int, opts ...SyncIteratorOpt) *SyncIterator {
	// Assign row group bounds.
	// Lower bound is inclusive
	// Upper bound is exclusive, points at the first row of the next group
	rn := EmptyRowNumber()
	rgsMin := make([]RowNumber, len(rgs))
	rgsMax := make([]RowNumber, len(rgs))
	for i, rg := range rgs {
		rgsMin[i] = rn
		rgsMax[i] = rn
		rgsMax[i].Skip(rg.NumRows() + 1)
		rn.Skip(rg.NumRows())
	}

	// Create the iterator
	i := &SyncIterator{
		column:             column,
		rgs:                rgs,
		readSize:           1000, // default value
		rgsMin:             rgsMin,
		rgsMax:             rgsMax,
		curr:               EmptyRowNumber(),
		at:                 IteratorResult{},
		maxDefinitionLevel: MaxDefinitionLevel, // default value
	}

	// Apply options
	for _, opt := range opts {
		opt(i)
	}

	if i.filter != nil {
		i.tenant, _ = user.ExtractOrgID(ctx)
	}
	i.expandLists = i.expandLists && filtersValues(i.filter) && len(rgs) > 0 && expandableColumn(rgs[0], column, i.maxDefinitionLevel)

	// Default value, always clone results until we have
	// checked the column type and determined it isn't needed.
	clone := true

	// Always disable intern/clone for non-pointer types that don't need it.
	// This eliminates unnecessary function calls on the hot path.
	if len(rgs) > 0 {
		cc := rgs[0].ColumnChunks()[column]
		switch cc.Type().Kind() {
		case pq.ByteArray, pq.FixedLenByteArray:
		default:
			clone = false
			if i.interner != nil {
				i.interner.Close()
			}
			i.interner = nil
		}
	}

	if i.selectAs != "" {
		// Preallocate 1 entry with the given name.
		i.at.Entries = []struct {
			Key   string
			Value pq.Value
		}{
			{Key: i.selectAs},
		}
	}

	// Based on all options and checks above, set the exact makeResult function
	switch {
	case i.selectAs == "":
		i.makeResult = i.makeResultRowOnly
	case i.interner != nil:
		i.makeResult = i.makeResultIntern
	case clone:
		i.makeResult = i.makeResultClone
	default:
		i.makeResult = i.makeResultRaw
	}

	_, i.span = tracer.Start(ctx, "syncIterator", trace.WithAttributes(
		attribute.Int("columnIndex", column),
		attribute.String("column", i.columnName),
	))

	return i
}

func (c *SyncIterator) String() string {
	filter := "nil"
	if c.filter != nil {
		filter = c.filter.String()
	}
	return fmt.Sprintf("SyncIterator: %s : %s", c.columnName, filter)
}

func (c *SyncIterator) Next() (*IteratorResult, error) {
	rn, v, err := c.next(nil, 0)
	if err != nil {
		return nil, err
	}
	if !rn.Valid() {
		return nil, nil
	}
	return c.makeResult(rn, v), nil
}

// SeekTo moves this iterator to the next result that is greater than
// or equal to the given row number (and based on the given definition level)
func (c *SyncIterator) SeekTo(to RowNumber, definitionLevel int) (*IteratorResult, error) {
	for {
		if done := c.seekRowGroup(to, definitionLevel, true); done {
			return nil, nil
		}

		done, err := c.seekPages(to, definitionLevel, true)
		if err != nil {
			return nil, err
		}
		if done {
			// This row group is exhausted try the next one.
			continue
		}

		c.seekWithinPage(to, definitionLevel)
		break
	}

	// The row group and page have been selected to where this value is possibly
	// located. Now scan through the page and look for it.
	rn, v, err := c.next(&to, definitionLevel)
	if err != nil {
		return nil, err
	}
	if !rn.Valid() {
		return nil, nil
	}
	return c.makeResult(rn, v), nil
}

func (c *SyncIterator) popRowGroup() (pq.RowGroup, RowNumber, RowNumber) {
	if len(c.rgs) == 0 {
		return nil, EmptyRowNumber(), EmptyRowNumber()
	}

	rg := c.rgs[0]
	minRN := c.rgsMin[0]
	maxRN := c.rgsMax[0]

	c.rgs = c.rgs[1:]
	c.rgsMin = c.rgsMin[1:]
	c.rgsMax = c.rgsMax[1:]

	return rg, minRN, maxRN
}

// seekRowGroup skips ahead to the row group that could contain the value at the
// desired row number. Does nothing if the current row group is already the correct one.
func (c *SyncIterator) seekRowGroup(seekTo RowNumber, definitionLevel int, prune bool) (done bool) {
	if c.currRowGroup != nil && CompareRowNumbers(definitionLevel, seekTo, c.currRowGroupMax) >= 0 {
		// Done with this row group
		c.closeCurrRowGroup()
	}

	for c.currRowGroup == nil {

		rg, minRN, maxRN := c.popRowGroup()
		if rg == nil {
			return true
		}

		if CompareRowNumbers(definitionLevel, seekTo, maxRN) != -1 {
			continue
		}

		cc := &ColumnChunkHelper{ColumnChunk: rg.ColumnChunks()[c.column]}
		if prune && !c.keepColumnChunk(cc) {
			cc.Close()
			continue
		}

		// This row group matches both row number and filter.
		c.setRowGroup(rg, minRN, maxRN, cc)
	}

	return c.currRowGroup == nil
}

// seekPages skips ahead in the current row group to the page that could contain the value at
// the desired row number. Does nothing if the current page is already the correct one.
func (c *SyncIterator) seekPages(seekTo RowNumber, definitionLevel int, prune bool) (done bool, err error) {
	if c.currPage != nil && CompareRowNumbers(definitionLevel, seekTo, c.currPageMax) >= 0 {
		// Value not in this page
		c.setPage(nil)
	}

	if c.currPage == nil {
		// TODO (mdisibio)   :((((((((
		//    pages.SeekToRow is more costly than expected.  It doesn't reuse existing i/o
		// so it can't be called naively every time we swap pages. We need to figure out
		// a way to determine when it is worth calling here.
		/*
			// Seek into the pages. This is relative to the start of the row group
			if seekTo[0] > 0 {
				// Determine row delta. We subtract 1 because curr points at the previous row
				skip := seekTo[0] - c.currRowGroupMin[0] - 1
				if skip > 0 {
					if err := c.currPages.SeekToRow(skip); err != nil {
						return true, err
					}
					c.curr.Skip(skip)
				}
			}*/

		for c.currPage == nil {
			pg, err := c.currChunk.NextPage()
			if pg == nil || err != nil {
				// No more pages in this column chunk,
				// cleanup and exit.
				if errors.Is(err, io.EOF) {
					err = nil
				}
				pq.Release(pg)
				c.closeCurrRowGroup()
				return true, err
			}

			// Skip based on row number?
			newRN := c.curr
			newRN.Skip(pg.NumRows() + 1)
			if CompareRowNumbers(definitionLevel, seekTo, newRN) >= 0 {
				c.curr.Skip(pg.NumRows())
				pq.Release(pg)
				continue
			}

			// Skip based on filter?
			if prune && c.filter != nil && !c.keepPage(pg) {
				c.curr.Skip(pg.NumRows())
				pq.Release(pg)
				continue
			}

			c.setPage(pg)
		}
	}

	return false, nil
}

// seekWithinPage decides if it should reslice the current page to jump directly to the desired row number
// or allow the iterator to call Next() until it finds the desired row number. it uses the magicThreshold
// as its balance point. if the number of Next()s to skip is less than the magicThreshold, it will not reslice
func (c *SyncIterator) seekWithinPage(to RowNumber, definitionLevel int) {
	rowSkipRelative := int(to[0] - c.curr[0])
	if rowSkipRelative == 0 {
		return
	}

	const magicThreshold = 1000
	shouldSkip := false

	if definitionLevel == 0 {
		// if definition level is 0 there is always a 1:1 ratio between Next()s and rows. it's only deeper
		// levels of nesting we have to manually count
		shouldSkip = rowSkipRelative > magicThreshold
	} else {
		// this is a nested iterator, let's count the Next()s required to get to the desired row number
		// and decide if we should skip or not
		replvls := c.currPage.RepetitionLevels()
		nextsRequired := 0

		for i := c.currPageN; i < len(replvls); i++ {
			nextsRequired++

			if nextsRequired > magicThreshold {
				shouldSkip = true
				break
			}

			if replvls[i] == 0 { // 0 rep lvl indicates a new row
				rowSkipRelative-- // decrement the number of rows we need to skip
				if rowSkipRelative <= 0 {
					// if we hit here we skipped all rows and did not exceed the magic threshold, so we're leaving shouldSkip false
					break
				}
			}
		}
	}

	if !shouldSkip {
		return
	}

	// skips are calculated off the start of the page
	rowSkip := to[0] - c.currPageMin[0]
	if rowSkip < 1 {
		return
	}
	if rowSkip > int32(c.currPage.NumRows()) {
		return
	}

	// reslice the page to jump directly to the desired row number
	pg := c.currPage.Slice(int64(rowSkip-1), c.currPage.NumRows())

	// remove all detail below the row number
	c.curr = TruncateRowNumber(0, to)
	c.curr = c.curr.Preceding()

	// reset buffers and other vars
	pq.Release(c.currPage)
	c.currPage = pg
	c.currPageMin = c.curr
	c.currBufN = 0
	c.currPageN = 0
	c.expandEnd = 0
	// Dictionary pages never take a buffer. Returning nil would put an empty slice in
	// the pool, and the next Get would allocate a new buffer.
	if c.currBuf != nil {
		c.releaseBuf()
	}
	c.dictPageReader.setPage(pg)
	if c.dictPageReader.active {
		c.currValues = nil
	} else {
		c.currValues = pg.Values()
	}
}

// next is the core functionality of this iterator and returns the next matching result. This
// may involve inspecting multiple row groups, pages, and values until a match is found. When
// we run out of things to inspect, it returns nil. The reason this method is distinct from
// Next() is because it doesn't wrap the results in an IteratorResult, which is more efficient
// when being called multiple times and throwing away the results like in SeekTo().
//
// If seekTo is non-nil, values before it are discarded without evaluating the filter,
// since SeekTo drops them regardless of the filter's decision.
func (c *SyncIterator) next(seekTo *RowNumber, definitionLevel int) (RowNumber, *pq.Value, error) {
	seeking := seekTo != nil
	if seeking {
		c.seekTo = *seekTo
		c.seekDefinitionLevel = definitionLevel
	}

	for {
		if c.currRowGroup == nil {
			rg, minRN, maxRN := c.popRowGroup()
			if rg == nil {
				return EmptyRowNumber(), nil, nil
			}

			cc := &ColumnChunkHelper{ColumnChunk: rg.ColumnChunks()[c.column]}
			if !c.keepColumnChunk(cc) {
				cc.Close()
				continue
			}

			c.setRowGroup(rg, minRN, maxRN, cc)
		}

		if c.currPage == nil {
			pg, err := c.currChunk.NextPage()
			if err != nil && !errors.Is(err, io.EOF) {
				return EmptyRowNumber(), nil, err
			}
			if pg == nil || errors.Is(err, io.EOF) {
				// This row group is exhausted
				c.closeCurrRowGroup()
				continue
			}
			if c.filter != nil && !c.keepPage(pg) {
				// This page filtered out
				c.curr.Skip(pg.NumRows())
				pq.Release(pg)
				continue
			}
			c.setPage(pg)
		}

		if c.dictPageReader.active {
			v, ok := c.nextMatchedValue(seeking)
			if !ok {
				c.setPage(nil) // page exhausted
				continue
			}
			return c.curr, v, nil
		}

		if c.currBufN < c.expandEnd {
			if v := c.nextListElement(seeking); v != nil {
				return c.curr, v, nil
			}
		}

		// Read next batch of values if needed
		if c.currBufN >= len(c.currBuf) {
			ok, err := c.refill()
			if err != nil {
				return EmptyRowNumber(), nil, err
			}
			if !ok {
				// This value reader and page are exhausted.
				c.setPage(nil)
				continue
			}
		}

		// Consume current buffer until empty
		for c.currBufN < len(c.currBuf) {
			v := &c.currBuf[c.currBufN]

			// Inspect all values to track the current row number,
			// even if the value is filtered out next.
			c.curr.Next(v.RepetitionLevel(), v.DefinitionLevel(), c.maxDefinitionLevel)
			c.currBufN++
			c.currPageN++

			if seeking && c.beforeSeekTarget() {
				continue
			}

			if c.filter != nil {
				c.stats.InspectedValues++
				if !c.filter.KeepValue(*v) {
					continue
				}
				c.stats.KeptValues++
			}

			if c.sampler != nil && !c.sampler.Sample() {
				continue
			}

			if c.expandLists && c.inList(c.currBufN-1) {
				return c.curr, c.startExpansion(c.currBufN-1, seeking), nil
			}
			return c.curr, v, nil
		}
	}
}

// refill reads the next batch of values of the current page into currBuf and resets
// currBufN. It is used when dictionary pushdown is inactive. It returns false if the
// page has no values left.
func (c *SyncIterator) refill() (bool, error) {
	if c.currBuf == nil {
		c.currBuf = syncIteratorPoolGet(c.readSize, 0)
	}
	c.currBuf = c.currBuf[:cap(c.currBuf)]
	if c.expandLists {
		n := c.listAlignedReadSize() // may replace currBuf
		c.currBuf = c.currBuf[:n]
	}
	n, err := c.currValues.ReadValues(c.currBuf)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	c.currBuf = c.currBuf[:n]
	c.currBufN = 0
	c.expandEnd = 0
	return n > 0, nil
}

// listAlignedReadSize returns how many values the next read takes from the current page, so
// that the batch ends where a list starts and every list lies inside one batch. A batch
// holds at most readSize values, unless a single list is longer. Then currBuf grows. This
// relies on pages holding whole rows, which parquet-go guarantees.
func (c *SyncIterator) listAlignedReadSize() int {
	lvl := c.maxDefinitionLevel
	rl := c.currPage.RepetitionLevels()
	start := c.currPageN // the previous batch was fully consumed
	if len(rl) == 0 {
		return c.readSize
	}

	end := min(start+c.readSize, len(rl))
	for end < len(rl) && end > start && int(rl[end]) == lvl {
		end-- // back up to the start of the list that crosses the batch end
	}
	if end == start { // a single list is longer than readSize
		end = start + c.readSize
		for end < len(rl) && int(rl[end]) == lvl {
			end++
		}
		if cap(c.currBuf) < end-start {
			c.releaseBuf()
			c.currBuf = make([]pq.Value, end-start)
		}
	}
	return end - start
}

// releaseBuf returns currBuf to the pool. A buffer that grew to more than twice readSize
// for a long list is dropped, so that it doesn't inflate the buffers of other iterators.
func (c *SyncIterator) releaseBuf() {
	if !c.expandLists || cap(c.currBuf) <= 2*c.readSize {
		syncIteratorPoolPut(c.currBuf)
	}
	c.currBuf = nil
}

// inList reports whether currBuf[t] is an element of a list with more than one element.
// The next element of a list is always in the same batch, see listAlignedReadSize.
func (c *SyncIterator) inList(t int) bool {
	lvl := c.maxDefinitionLevel
	return c.currBuf[t].RepetitionLevel() == lvl || (t+1 < len(c.currBuf) && c.currBuf[t+1].RepetitionLevel() == lvl)
}

// startExpansion is called when the filter keeps currBuf[t], an element of a list. It
// rewinds the iterator to the first element of the list and returns it. nextListElement
// returns the remaining elements. The elements before t were not returned, so no element is
// returned twice.
func (c *SyncIterator) startExpansion(t int, seeking bool) *pq.Value {
	lvl := c.maxDefinitionLevel
	s := t
	if !seeking || c.seekDefinitionLevel < lvl { // a seek inside the list may have skipped its first elements
		for s > 0 && c.currBuf[s].RepetitionLevel() == lvl {
			s--
		}
	}
	e := t + 1
	for e < len(c.currBuf) && c.currBuf[e].RepetitionLevel() == lvl {
		e++
	}

	// Elements s+1..t only incremented the list level, element s set it to 0.
	c.curr[lvl] -= int32(t - s)
	c.currBufN = s + 1
	c.currPageN -= t - s
	c.expandEnd = e
	c.stats.ExpandedValues += int64(e - s - 1)
	return &c.currBuf[s]
}

// nextListElement returns the next element of the list being expanded, without applying the
// filter, or nil when the list is done.
func (c *SyncIterator) nextListElement(seeking bool) *pq.Value {
	for c.currBufN < c.expandEnd {
		v := &c.currBuf[c.currBufN]
		c.curr.Next(v.RepetitionLevel(), v.DefinitionLevel(), c.maxDefinitionLevel)
		c.currBufN++
		c.currPageN++

		if seeking && c.beforeSeekTarget() {
			if c.seekDefinitionLevel < c.maxDefinitionLevel {
				// The seek target is above the list, so the remaining elements are before it too.
				rest := c.expandEnd - c.currBufN
				c.curr[c.maxDefinitionLevel] += int32(rest)
				c.currBufN += rest
				c.currPageN += rest
			}
			continue
		}
		return v
	}
	return nil
}

// expandableColumn reports whether list expansion applies to the column: it is repeated and
// its max repetition and definition levels equal maxDef. The levels are read from the file's
// own column, like fileMaxDefinitionLevel, or else from the row group's schema.
// filtersValues reports whether p can drop non-null values. A nil predicate, SkipNilsPredicate and an
// OrPredicate with one of them keep every element of a list anyway.
func filtersValues(p Predicate) bool {
	switch p := p.(type) {
	case nil, *SkipNilsPredicate:
		return false
	case *OrPredicate:
		for _, sub := range p.preds {
			if !filtersValues(sub) {
				return false
			}
		}
	}
	return true
}

func expandableColumn(rg pq.RowGroup, column, maxDef int) bool {
	var rep, def int
	if fc, ok := rg.ColumnChunks()[column].(*pq.FileColumnChunk); ok {
		col, ok := fc.Node().(*pq.Column)
		if !ok {
			return false
		}
		rep, def = col.MaxRepetitionLevel(), col.MaxDefinitionLevel()
	} else {
		paths := rg.Schema().Columns()
		if column >= len(paths) {
			return false
		}
		leaf, ok := rg.Schema().Lookup(paths[column]...)
		if !ok {
			return false
		}
		rep, def = leaf.MaxRepetitionLevel, leaf.MaxDefinitionLevel
	}
	return rep > 0 && rep == def && def == maxDef
}

// beforeSeekTarget returns true if the iterator's current position is before the seek target.
// It compares the row numbers in place and is inlineable,
// which keeps the hot loop in next() free of 32-byte RowNumber copies.
func (c *SyncIterator) beforeSeekTarget() bool {
	for i := 0; i <= c.seekDefinitionLevel; i++ {
		if c.curr[i] < c.seekTo[i] {
			return true
		}
		if c.curr[i] > c.seekTo[i] {
			return false
		}
	}
	return false
}

func (c *SyncIterator) setRowGroup(rg pq.RowGroup, min, max RowNumber, cc *ColumnChunkHelper) {
	c.closeCurrRowGroup()
	c.curr = min
	c.currRowGroup = rg
	c.currRowGroupMin = min
	c.currRowGroupMax = max
	c.currChunk = cc
}

func (c *SyncIterator) setPage(pg pq.Page) {
	// Handle an outgoing page
	if c.currPage != nil {
		c.curr = c.currPageMax.Preceding() // Reposition current row number to end of this page.
		pq.Release(c.currPage)
		c.currPage = nil
	}

	// Reset value buffers
	c.currValues = nil
	c.dictPageReader.setPage(nil)
	c.currPageMax = EmptyRowNumber()
	c.currPageMin = EmptyRowNumber()
	c.currBufN = 0
	c.currPageN = 0
	c.expandEnd = 0

	// If we don't immediately have a new incoming page
	// then return the buffer to the pool.
	if pg == nil && c.currBuf != nil {
		c.releaseBuf()
	}

	// Handle an incoming page
	if pg != nil {
		rn := c.curr
		rn.Skip(pg.NumRows() + 1) // Exclusive upper bound, points at the first rownumber in the next page
		c.currPage = pg
		c.currPageMin = c.curr
		c.currPageMax = rn
		c.dictPageReader.setPage(pg)
		if !c.dictPageReader.active {
			c.currValues = pg.Values()
		}

		if c.sampler != nil {
			c.sampler.Expect(uint64(pg.NumValues()))
		}
	}
}

func (c *SyncIterator) closeCurrRowGroup() {
	if c.currChunk != nil {
		c.currChunk.Close()
	}

	c.currRowGroup = nil
	c.currRowGroupMin = EmptyRowNumber()
	c.currRowGroupMax = EmptyRowNumber()
	c.currChunk = nil
	c.setPage(nil)
}

// Several variations of optimized makeResult functions:

// makeResultIntern - The intern option was enabled and the column type contains
// byte arrays that can benefit from interning.
func (c *SyncIterator) makeResultIntern(t RowNumber, v *pq.Value) *IteratorResult {
	c.at.RowNumber = t
	c.at.Entries[0].Value = c.interner.UnsafeClone(v)
	return &c.at
}

// makeResultClone - The column type contains pointers that must be cloned
// to detach the values from the parquet buffers. But the intern option was
// not enabled so we use parquet.Value.Clone() to create the copy.
func (c *SyncIterator) makeResultClone(t RowNumber, v *pq.Value) *IteratorResult {
	c.at.RowNumber = t
	c.at.Entries[0].Value = v.Clone()
	return &c.at
}

// makeResultRaw - The column type does not contain pointers, it is save to return the struct as-is.
func (c *SyncIterator) makeResultRaw(t RowNumber, v *pq.Value) *IteratorResult {
	c.at.RowNumber = t
	c.at.Entries[0].Value = *v
	return &c.at
}

// makeResultRowOnly - Not returning any values just save the row number.
func (c *SyncIterator) makeResultRowOnly(t RowNumber, _ *pq.Value) *IteratorResult {
	c.at.RowNumber = t
	return &c.at
}

// Stats returns the predicate decisions counted so far. They are reset on Close.
func (c *SyncIterator) Stats() PredicateStats {
	return c.stats
}

func (c *SyncIterator) Close() {
	c.closeCurrRowGroup()

	if c.filter != nil && c.span.IsRecording() {
		c.span.SetAttributes(
			attribute.Int64("inspectedColumnChunks", c.stats.InspectedColumnChunks),
			attribute.Int64("keptColumnChunks", c.stats.KeptColumnChunks),
			attribute.Int64("inspectedPages", c.stats.InspectedPages),
			attribute.Int64("keptPages", c.stats.KeptPages),
			attribute.Int64("inspectedValues", c.stats.InspectedValues),
			attribute.Int64("keptValues", c.stats.KeptValues),
			attribute.Int64("expandedValues", c.stats.ExpandedValues),
		)
	}
	c.stats.flushMetrics(c.tenant)

	c.span.End()

	if c.interner != nil {
		c.interner.Close()
	}
}

// JoinIterator joins two or more iterators for matches at the given definition level.
// I.e. joining at definitionLevel=0 means that each iterator must produce a result
// within the same root node.
type JoinIterator struct {
	definitionLevel int
	iters           []Iterator
	peeks           []*IteratorResult
	pred            GroupPredicate
	pool            *ResultPool
	at              *IteratorResult
}

var _ Iterator = (*JoinIterator)(nil)

func NewJoinIterator(definitionLevel int, iters []Iterator, pred GroupPredicate, opts ...JoinIteratorOption) *JoinIterator {
	j := &JoinIterator{
		definitionLevel: definitionLevel,
		iters:           iters,
		peeks:           make([]*IteratorResult, len(iters)),
		pred:            pred,
		pool:            DefaultPool,
	}

	for _, opt := range opts {
		opt.applyToJoinIterator(j)
	}

	j.at = j.pool.Get()

	return j
}

func (j *JoinIterator) String() string {
	var iters string
	for _, iter := range j.iters {
		iters += "\n\t" + util.TabOut(iter)
	}
	return fmt.Sprintf("JoinIterator: %d: %s\t%s)", j.definitionLevel, j.pred, iters)
}

func (j *JoinIterator) Next() (*IteratorResult, error) {
outer:
	for {
		// This loop is doing two things:
		// On first-pass peek each iter and ensure it has at least one
		// result.  If any iter has no results we can exit early
		// without processing the remaining data in the others.
		// On subsequent passes the first iter is never nil except
		// when everything is fully exhausted. We check once more
		// and then exit.
		if j.peeks[0] == nil {
			for i := range j.iters {
				res, err := j.peek(i)
				if err != nil {
					return nil, err
				}
				if res == nil {
					return nil, nil
				}
			}
		}

		// The first iter is pointing at the next candidate row. Proceed through iters 2 to N looking
		// for matches.
		for iterNum := 1; iterNum < len(j.iters); iterNum++ {
			err := j.seek(iterNum, j.peeks[0].RowNumber, j.definitionLevel)
			if err != nil {
				return nil, err
			}

			if j.peeks[iterNum] == nil {
				return nil, nil
			}

			if CompareRowNumbers(j.definitionLevel, j.peeks[iterNum].RowNumber, j.peeks[0].RowNumber) == 1 {
				// This iterator has a higher row number than all previous iterators.  That means it might have
				// a higher filtering power, swap it to the top and restart the loop.
				j.iters[0], j.iters[iterNum] = j.iters[iterNum], j.iters[0]
				j.peeks[0], j.peeks[iterNum] = j.peeks[iterNum], j.peeks[0]
				continue outer
			}
		}

		// All iterators pointing at same row
		// Get the data
		result, err := j.collect(j.peeks[0].RowNumber)
		if err != nil {
			return nil, fmt.Errorf("join iterator collect failed: %w", err)
		}

		// Keep group?
		if j.pred == nil || j.pred.KeepGroup(result) {
			// Yes
			return result, nil
		}
	}
}

func (j *JoinIterator) SeekTo(t RowNumber, d int) (*IteratorResult, error) {
	err := j.seekAll(t, d)
	if err != nil {
		return nil, fmt.Errorf("join iterator seekAll failed: %w", err)
	}
	return j.Next()
}

func (j *JoinIterator) seek(iterNum int, t RowNumber, d int) error {
	var err error
	t = TruncateRowNumber(d, t)
	if j.peeks[iterNum] == nil || CompareRowNumbers(d, j.peeks[iterNum].RowNumber, t) == -1 {

		// Release peek if present
		// These results have been collected but never returned upstream,
		// so we know it is safe to release them.
		if j.peeks[iterNum] != nil {
			j.peeks[iterNum].Release()
		}

		j.peeks[iterNum], err = j.iters[iterNum].SeekTo(t, d)
		if err != nil {
			return err
		}
	}
	return nil
}

func (j *JoinIterator) seekAll(t RowNumber, d int) error {
	var err error
	t = TruncateRowNumber(d, t)
	for iterNum, iter := range j.iters {
		if j.peeks[iterNum] == nil || CompareRowNumbers(d, j.peeks[iterNum].RowNumber, t) == -1 {
			// Release peek if present
			// These results have been collected but never returned upstream,
			// so we know it is safe to release them.
			if j.peeks[iterNum] != nil {
				j.peeks[iterNum].Release()
			}

			j.peeks[iterNum], err = iter.SeekTo(t, d)
			if err != nil {
				return err
			}
			if j.peeks[iterNum] == nil {
				// This iterator is exhausted, no reason to seek the remaining
				break
			}
		}
	}
	return nil
}

func (j *JoinIterator) peek(iterNum int) (*IteratorResult, error) {
	var err error
	if j.peeks[iterNum] == nil {
		j.peeks[iterNum], err = j.iters[iterNum].Next()
		if err != nil {
			return nil, err
		}
	}
	return j.peeks[iterNum], nil
}

// Collect data from the given iterators until they point at
// the next row (according to the configured definition level)
// or are exhausted.
func (j *JoinIterator) collect(rowNumber RowNumber) (*IteratorResult, error) {
	var err error

	result := j.at
	result.Reset()
	result.RowNumber = rowNumber

iters:
	for i := range j.iters {
		for j.peeks[i] != nil {

			// Interned version of EqualRowNumber
			// Compare in reverse order because most row number activity
			// occurs at the deeper definition levels.
			for k := j.definitionLevel; k >= 0; k-- {
				if j.peeks[i].RowNumber[k] != rowNumber[k] {
					continue iters
				}
			}

			result.Append(j.peeks[i])
			j.peeks[i], err = j.iters[i].Next()
			if err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

func (j *JoinIterator) Close() {
	for _, i := range j.iters {
		i.Close()
	}
	j.pool.Release(j.at)
}

type oldStyleCollector struct {
	at   *IteratorResult
	pool *ResultPool
	pred GroupPredicate
}

func newOldStyleCollector(pool *ResultPool, pred GroupPredicate) *oldStyleCollector {
	return &oldStyleCollector{
		at:   pool.Get(),
		pool: pool,
		pred: pred,
	}
}

func (c *oldStyleCollector) Reset(rowNumber RowNumber) {
	c.at.Reset()
	c.at.RowNumber = rowNumber
}

func (c *oldStyleCollector) Collect(res *IteratorResult, _ any) {
	c.at.Append(res)
}

func (c *oldStyleCollector) Result() *IteratorResult {
	if c.pred == nil || c.pred.KeepGroup(c.at) {
		return c.at
	}
	return nil
}

func (c *oldStyleCollector) Close() {
	c.pool.Release(c.at)
}

func (c *oldStyleCollector) String() string {
	return fmt.Sprintf("oldStyleCollector: %s", c.pred)
}

var _ Collector = (*oldStyleCollector)(nil)

// LeftJoinIterator joins two or more iterators for matches at the given definition level.
// The first set of required iterators must all produce matching results. The second set
// of optional iterators are collected if they also match.
// TODO - This should technically obsolete the JoinIterator.
type LeftJoinIterator struct {
	defLevelsRequired            []int
	defLevelsOptional            []int
	paramsRequired               []any
	paramsOptional               []any
	required, optional           []Iterator
	collectedThroughRequired     []RowNumber
	collectedThroughOptional     []RowNumber
	peeksRequired, peeksOptional []*IteratorResult
	collector                    Collector
	pool                         *ResultPool

	// For debugging purposes.
	name string
}

var _ Iterator = (*LeftJoinIterator)(nil)

func NewLeftJoinIterator(definitionLevel int, required, optional []Iterator, pred GroupPredicate, opts ...LeftJoinIteratorOption) (*LeftJoinIterator, error) {
	j := &LeftJoinIterator{
		required: required,
		optional: optional,
		pool:     DefaultPool,
	}

	// Fill in config slices for the explicitly given iterators first.
	for range j.required {
		j.defLevelsRequired = append(j.defLevelsRequired, definitionLevel)
		j.paramsRequired = append(j.paramsRequired, nil)
	}
	for range j.optional {
		j.defLevelsOptional = append(j.defLevelsOptional, definitionLevel)
		j.paramsOptional = append(j.paramsOptional, nil)
	}

	for _, opt := range opts {
		opt.applyToLeftJoinIterator(j)
	}

	// Any join requires at least one required iterator. If there are no required iterators,
	// use a UnionIterator instead.
	if len(j.required) == 0 {
		return nil, fmt.Errorf("left join iterator requires at least one required iterator")
	}

	if j.collector == nil {
		j.collector = newOldStyleCollector(j.pool, pred)
	}

	j.peeksRequired = make([]*IteratorResult, len(j.required))
	j.peeksOptional = make([]*IteratorResult, len(j.optional))
	j.collectedThroughRequired = make([]RowNumber, len(j.required))
	j.collectedThroughOptional = make([]RowNumber, len(j.optional))

	for i := range j.collectedThroughRequired {
		j.collectedThroughRequired[i] = EmptyRowNumber()
	}
	for i := range j.collectedThroughOptional {
		j.collectedThroughOptional[i] = EmptyRowNumber()
	}

	return j, nil
}

func (j *LeftJoinIterator) String() string {
	srequired := "required: "
	for _, r := range j.required {
		srequired += "\n\t" + util.TabOut(r)
	}
	soptional := "optional: "
	for _, o := range j.optional {
		soptional += "\n\t" + util.TabOut(o)
	}
	return fmt.Sprintf("LeftJoinIterator: %s\n%s\n%s", j.collector, srequired, soptional)
}

func (j *LeftJoinIterator) Next() (result *IteratorResult, err error) {
outer:
	for {
		// Progress the driver on startup if needed.
		if j.peeksRequired[0] == nil {
			j.peeksRequired[0], err = j.required[0].Next()
			if err != nil {
				return nil, err
			}
			if j.peeksRequired[0] == nil {
				return nil, nil
			}
		}

		// The first iter is pointing at the next candidate row. Proceed through iters 2 to N looking
		// for matches.
		for iterNum := 1; iterNum < len(j.required); iterNum++ {
			d := min(j.defLevelsRequired[0], j.defLevelsRequired[iterNum])

			if CompareRowNumbers(d, j.collectedThroughRequired[iterNum], j.peeksRequired[0].RowNumber) >= 0 {
				// Already pointing at this row and collected.
				continue
			}

			err := j.seek(iterNum, j.defLevelsRequired[0], j.peeksRequired[0].RowNumber)
			if err != nil {
				return nil, err
			}

			if j.peeksRequired[iterNum] == nil {
				// This iterator is exhausted no more joins possible.
				return nil, nil
			}

			if CompareRowNumbers(d, j.peeksRequired[iterNum].RowNumber, j.peeksRequired[0].RowNumber) == 1 {
				// This iterator has a higher row number than the driver.
				// Use it to seek the driver forward as much as possible.
				err = j.seek(0, d, j.peeksRequired[iterNum].RowNumber)
				if err != nil {
					return nil, err
				}
				continue outer
			}
		}

		// All iterators pointing at same row
		// Get the data
		err := j.collect()
		if err != nil {
			return nil, err
		}

		result := j.collector.Result()
		if result != nil {
			return result, nil
		}
	}
}

func (j *LeftJoinIterator) SeekTo(t RowNumber, d int) (*IteratorResult, error) {
	done, err := j.seekAllRequired(t, d)
	if err != nil {
		return nil, err
	}

	if done {
		// A required iterator is exhausted, no reason to seek the remaining
		return nil, nil
	}

	err = j.seekAllOptional(t, d)
	if err != nil {
		return nil, err
	}

	return j.Next()
}

func (j *LeftJoinIterator) seek(iterNum int, d int, t RowNumber) (err error) {
	d = min(d, j.defLevelsRequired[iterNum])
	if EqualRowNumber(d, j.collectedThroughRequired[iterNum], t) {
		// Last collected value still matches.
		return nil
	}

	// Last collected value no longer matches.
	// Look at last peeked value.
	if j.peeksRequired[iterNum] == nil {
		// We don't have a peeked value to seek forward and return regardless of the outcome.
		j.peeksRequired[iterNum], err = j.required[iterNum].SeekTo(t, d)
		if err != nil {
			return
		}
		return nil
	}

	// We have a peeked value so see if it is valid.
	if CompareRowNumbers(d, j.peeksRequired[iterNum].RowNumber, t) >= 0 {
		// Last peeked value still matches or this iter is already higher.
		return nil
	}

	// Nothing matches so we have to seek forward.

	// Release peek if present
	// These results have been collected but never returned upstream,
	// so we know it is safe to release them.
	if j.peeksRequired[iterNum] != nil {
		j.peeksRequired[iterNum].Release()
	}

	j.peeksRequired[iterNum], err = j.required[iterNum].SeekTo(t, d)
	if err != nil {
		return err
	}

	return nil
}

func (j *LeftJoinIterator) seekAllRequired(t RowNumber, d int) (done bool, err error) {
	for iterNum, iter := range j.required {
		d2 := min(d, j.defLevelsRequired[iterNum])

		if j.peeksRequired[iterNum] == nil || CompareRowNumbers(d2, j.peeksRequired[iterNum].RowNumber, t) == -1 {

			// Release peek if present
			// These results have been collected but never returned upstream,
			// so we know it is safe to release them.
			if j.peeksRequired[iterNum] != nil {
				j.peeksRequired[iterNum].Release()
			}

			j.peeksRequired[iterNum], err = iter.SeekTo(t, d2)
			if err != nil {
				return
			}
			if j.peeksRequired[iterNum] == nil {
				// A required iterator is exhausted, no reason to seek the remaining
				return true, nil
			}
		}
	}
	return
}

func (j *LeftJoinIterator) seekAllOptional(t RowNumber, d int) (err error) {
	for iterNum := 0; iterNum < len(j.optional); iterNum++ {
		d2 := min(d, j.defLevelsOptional[iterNum])

		if j.peeksOptional[iterNum] == nil || CompareRowNumbers(d2, j.peeksOptional[iterNum].RowNumber, t) == -1 {
			j.peeksOptional[iterNum], err = j.optional[iterNum].SeekTo(t, d2)
			if err != nil {
				return
			}
			if j.peeksOptional[iterNum] == nil {
				// Iterator is exhausted.
				// Remove it from the list, so it is skipped for all remaining operations.
				// This might seem overly complex, it is significantly faster in cases where optional
				// iterators are expected to exit early via callbacks.
				j.optional = slices.Delete(j.optional, iterNum, iterNum+1)
				j.peeksOptional = slices.Delete(j.peeksOptional, iterNum, iterNum+1)
				j.defLevelsOptional = slices.Delete(j.defLevelsOptional, iterNum, iterNum+1)
				j.paramsOptional = slices.Delete(j.paramsOptional, iterNum, iterNum+1)
				j.collectedThroughOptional = slices.Delete(j.collectedThroughOptional, iterNum, iterNum+1)
				iterNum--
				continue
			}
		}
	}
	return nil
}

func (j *LeftJoinIterator) collectOptional(rowNumber RowNumber) (err error) {
iters:
	for i, iter := range j.optional {
		// Collect matches from this iter while it points at the given row number.
		d := j.defLevelsOptional[i]
		p := j.paramsOptional[i]

		for j.peeksOptional[i] != nil {
			// Optional iterators may or may not be pointing at the right row.
			// So always check first.
			// Interned version of EqualRowNumber
			// Compare in reverse order because most row number activity
			// occurs at the deeper definition levels.
			for k := d; k >= 0; k-- {
				if j.peeksOptional[i].RowNumber[k] != rowNumber[k] {
					continue iters
				}
			}

			// Collect and save row number.
			j.collector.Collect(j.peeksOptional[i], p)
			j.collectedThroughOptional[i] = j.peeksOptional[i].RowNumber

			j.peeksOptional[i], err = iter.Next()
			if err != nil {
				return
			}
		}
	}
	return
}

func (j *LeftJoinIterator) collectRequired(rowNumber RowNumber) (err error) {
	// First iterator is broken out because it is treated a little differently,
	// and being on the hot path this is requiredfor best performance.
iter0:
	for j.peeksRequired[0] != nil {
		j.collector.Collect(j.peeksRequired[0], j.paramsRequired[0])

		j.peeksRequired[0], err = j.required[0].Next()
		if err != nil {
			return
		}
		if j.peeksRequired[0] == nil {
			break iter0
		}

		// For the driver we check after because we already know
		// entering this loop that it was pointed at the row.
		for k := j.defLevelsRequired[0]; k >= 0; k-- {
			if j.peeksRequired[0].RowNumber[k] != rowNumber[k] {
				break iter0
			}
		}
	}

iters:
	for i := 1; i < len(j.required); i++ {
		if i > 0 {
			if EqualRowNumber(j.defLevelsRequired[i], j.collectedThroughRequired[i], rowNumber) {
				// Already collected
				continue
			}
		}

		// First iterator (driver) is pointing at the next row to collect.
		// Collect from it while at the same level as the desired definition level
		// or until exhausted.
		for j.peeksRequired[i] != nil {

			// Before collecting ensure we are at the same row.
			// For the driver we already know entering this loop that it s pointed at the row.
			// So this early check is only for later iterators.
			if i > 0 {
				// Interned version of EqualRowNumber
				// Compare in reverse order because most row number activity
				// occurs at the deeper definition levels.
				for k := j.defLevelsRequired[i]; k >= 0; k-- {
					if j.peeksRequired[i].RowNumber[k] != rowNumber[k] {
						continue iters
					}
				}
			}

			j.collector.Collect(j.peeksRequired[i], j.paramsRequired[i])

			// Optimization: we don't need to save the row number
			// for the primary iterator (driver).
			if i > 0 {
				j.collectedThroughRequired[i] = j.peeksRequired[i].RowNumber
			}

			j.peeksRequired[i], err = j.required[i].Next()
			if err != nil {
				return
			}
		}
	}
	return
}

// Collect data from the given iterators until they point at
// the next row (according to the configured definition level)
// or are exhausted.
func (j *LeftJoinIterator) collect() error {
	var err error

	rowNumber := j.peeksRequired[0].RowNumber

	j.collector.Reset(rowNumber)

	// Always collect required.
	err = j.collectRequired(rowNumber)
	if err != nil {
		return err
	}

	// Fast path - no optional iterators we are done.
	if len(j.optional) == 0 {
		return nil
	}

	// Collect is only called after we have found a match among all
	// required iterators, therefore we only need to seek the optional ones to same location.
	err = j.seekAllOptional(rowNumber, j.defLevelsRequired[0])
	if err != nil {
		return err
	}

	err = j.collectOptional(rowNumber)
	if err != nil {
		return err
	}
	return nil
}

func (j *LeftJoinIterator) Close() {
	for _, i := range j.required {
		i.Close()
	}
	for _, i := range j.optional {
		i.Close()
	}
	j.collector.Close()
}

// UnionIterator produces all results for all given iterators.  When iterators
// align to the same row, based on the configured definition level, then the results
// are returned together. Else the next matching iterator is returned.
type UnionIterator struct {
	definitionLevel int
	iters           []Iterator
	lowestIters     []int
	peeks           []*IteratorResult
	pred            GroupPredicate
	at              IteratorResult
}

var _ Iterator = (*UnionIterator)(nil)

func NewUnionIterator(definitionLevel int, iters []Iterator, pred GroupPredicate) *UnionIterator {
	j := UnionIterator{
		definitionLevel: definitionLevel,
		iters:           iters,
		lowestIters:     make([]int, len(iters)),
		peeks:           make([]*IteratorResult, len(iters)),
		pred:            pred,
	}
	return &j
}

func (u *UnionIterator) String() string {
	var iters string
	for _, iter := range u.iters {
		iters += "\n\t" + util.TabOut(iter)
	}
	return fmt.Sprintf("UnionIterator: %d: %s\t%s)", u.definitionLevel, u.pred, iters)
}

func (u *UnionIterator) Next() (*IteratorResult, error) {
	// Here is the algorithm for unions:  On each pass of the iterators
	// we remember which ones are pointing at the earliest same row. The
	// lowest iterators are then collected and a result is produced. Keep
	// going until all iterators are exhausted.
	for {
		lowestRowNumber := MaxRowNumber()
		u.lowestIters = u.lowestIters[:0]

		for iterNum := range u.iters {
			rn, err := u.peek(iterNum)
			if err != nil {
				return nil, fmt.Errorf("union iterator peek failed: %w", err)
			}
			// If this iterator is exhausted go to the next one
			if rn == nil {
				continue
			}

			c := CompareRowNumbers(u.definitionLevel, rn.RowNumber, lowestRowNumber)
			switch c {
			case -1:
				// New lowest
				u.lowestIters = u.lowestIters[:0]
				lowestRowNumber = rn.RowNumber
				fallthrough

			case 0:
				// Same
				u.lowestIters = append(u.lowestIters, iterNum)
			}
		}

		// Consume lowest iterators
		result, err := u.collect(u.lowestIters, lowestRowNumber)
		if err != nil {
			return nil, fmt.Errorf("union iterator collect failed: %w", err)
		}

		// After each pass it is guaranteed to have found something
		// from at least one iterator, or all are exhausted
		if len(u.lowestIters) > 0 {
			if u.pred != nil && !u.pred.KeepGroup(result) {
				continue
			}

			return result, nil
		}

		// All exhausted
		return nil, nil
	}
}

func (u *UnionIterator) SeekTo(t RowNumber, d int) (*IteratorResult, error) {
	var err error
	t = TruncateRowNumber(d, t)
	for iterNum, iter := range u.iters {
		if p := u.peeks[iterNum]; p == nil || CompareRowNumbers(d, p.RowNumber, t) == -1 {
			// Release peek if present
			// These results have been collected but never returned upstream,
			// so we know it is safe to release them.
			if p != nil {
				p.Release()
			}

			u.peeks[iterNum], err = iter.SeekTo(t, d)
			if err != nil {
				return nil, fmt.Errorf("union iterator seek to failed: %w", err)
			}
		}
	}
	return u.Next()
}

func (u *UnionIterator) peek(iterNum int) (*IteratorResult, error) {
	var err error
	if u.peeks[iterNum] == nil {
		u.peeks[iterNum], err = u.iters[iterNum].Next()
		if err != nil {
			return nil, err
		}
	}
	return u.peeks[iterNum], err
}

// Collect data from the given iterators until they point at
// the next row (according to the configured definition level)
// or are exhausted.
func (u *UnionIterator) collect(iterNums []int, rowNumber RowNumber) (*IteratorResult, error) {
	var err error

	result := &u.at
	result.Reset()
	result.RowNumber = rowNumber

	for _, iterNum := range iterNums {
		for u.peeks[iterNum] != nil && EqualRowNumber(u.definitionLevel, u.peeks[iterNum].RowNumber, rowNumber) {
			result.Append(u.peeks[iterNum])
			u.peeks[iterNum], err = u.iters[iterNum].Next()
			if err != nil {
				return nil, err
			}
		}
	}

	return result, err
}

func (u *UnionIterator) Close() {
	for _, i := range u.iters {
		i.Close()
	}
}

type Collector interface {
	Collect(*IteratorResult, any)
	Reset(RowNumber)
	Result() *IteratorResult
	Close()
}

type GroupPredicate interface {
	fmt.Stringer

	KeepGroup(*IteratorResult) bool
}

// KeyValueGroupPredicate takes key/value pairs and checks if the
// group contains all of them. This is the only predicate/iterator
// that is knowledgable about our trace or search contents. I'd like
// to change that and make it generic, but it's quite complex and not
// figured it out yet.
type KeyValueGroupPredicate struct {
	keys   [][]byte
	vals   [][]byte
	buffer [][]pq.Value
}

var _ GroupPredicate = (*KeyValueGroupPredicate)(nil)

func NewKeyValueGroupPredicate(keys, values []string) *KeyValueGroupPredicate {
	// Pre-convert all to bytes
	p := &KeyValueGroupPredicate{}
	for _, k := range keys {
		p.keys = append(p.keys, []byte(k))
	}
	for _, v := range values {
		p.vals = append(p.vals, []byte(v))
	}
	return p
}

func (a *KeyValueGroupPredicate) String() string {
	var skeys []string
	var svals []string
	for _, k := range a.keys {
		skeys = append(skeys, string(k))
	}
	for _, v := range a.vals {
		svals = append(svals, string(v))
	}
	return fmt.Sprintf("KeyValueGroupPredicate{%v, %v}", skeys, svals)
}

// KeepGroup checks if the given group contains all of the requested
// key/value pairs.
func (a *KeyValueGroupPredicate) KeepGroup(group *IteratorResult) bool {
	// printGroup(group)
	a.buffer = group.Columns(a.buffer, "keys", "values")

	keys, vals := a.buffer[0], a.buffer[1]

	if len(keys) < len(a.keys) || len(keys) != len(vals) {
		// Missing data or unsatisfiable condition
		return false
	}

	/*fmt.Println("Inspecting group:")
	for i := 0; i < len(keys); i++ {
		fmt.Printf("%d: %s = %s \n", i, keys[i].String(), vals[i].String())
	}*/

	for i := 0; i < len(a.keys); i++ {
		k := a.keys[i]
		v := a.vals[i]

		// Make sure k and v exist somewhere
		found := false

		for j := 0; j < len(keys) && j < len(vals); j++ {
			if bytes.Equal(k, keys[j].ByteArray()) && bytes.Equal(v, vals[j].ByteArray()) {
				found = true
				break
			}
		}

		if !found {
			return false
		}
	}
	return true
}

/*func printGroup(g *iteratorResult) {
	fmt.Println("---group---")
	for _, e := range g.entries {
		fmt.Println("key:", e.k)
		fmt.Println(" : ", e.v.String())
	}
}*/
