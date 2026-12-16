package cgfile

import (
	"context"
	"fmt"
	"sort"

	"github.com/klauspost/compress/zstd"

)

// WithWindow sets the read window size (default DefaultWindow).
func WithWindow(n int64) Option { return func(r *Reader) { r.window = n } }

// WithDecoder makes the Reader use a caller-owned zstd decoder (not closed by Close).
func WithDecoder(d *zstd.Decoder) Option {
	return func(r *Reader) {
		if r.zstd != nil && !r.shared {
			r.zstd.Close()
		}
		r.zstd, r.shared = d, true
	}
}

// OpenKnown is Open for a caller that knows the object size and the compressed footer length
// (Tempo's block meta carries both): no I/O here; every request reads footer and trailer as ONE
// request of exactly their bytes and validates the trailer.
func OpenKnown(rr RangeReader, size int64, footerLen uint32, opts ...Option) (*Reader, error) {
	if size < int64(len(Magic))+TrailerLen || int64(footerLen) > size-TrailerLen-int64(len(Magic)) {
		return nil, fmt.Errorf("cgfile: footer of %d bytes does not fit in %d", footerLen, size)
	}
	r := &Reader{rr: rr, size: size, trailer: Trailer{FooterLen: footerLen, Variant: footerVariant, Version: fileVersion}, window: DefaultWindow, known: true}
	for _, o := range opts {
		o(r)
	}
	if r.zstd == nil {
		dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(0))
		if err != nil {
			return nil, err
		}
		r.zstd = dec
	}
	return r, nil
}

// Open reads and validates the trailer (the last TrailerLen bytes) of an object of size bytes.
func Open(ctx context.Context, rr RangeReader, size int64, opts ...Option) (*Reader, error) {
	if size < int64(len(Magic))+TrailerLen {
		return nil, fmt.Errorf("cgfile: object of %d bytes is too small", size)
	}
	buf := make([]byte, TrailerLen)
	if err := rr.ReadRange(ctx, size-TrailerLen, buf); err != nil {
		return nil, fmt.Errorf("cgfile: read trailer: %w", err)
	}
	t, err := ParseTrailer(buf)
	if err != nil {
		return nil, err
	}
	if int64(t.FooterLen) > size-TrailerLen-int64(len(Magic)) {
		return nil, fmt.Errorf("cgfile: footer of %d bytes does not fit in %d", t.FooterLen, size)
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(0))
	if err != nil {
		return nil, err
	}
	r := &Reader{rr: rr, size: size, trailer: t, window: DefaultWindow, zstd: dec}
	for _, o := range opts {
		o(r)
	}
	return r, nil
}

// Close releases the zstd decoder (unless it is shared).
func (r *Reader) Close() {
	if !r.shared {
		r.zstd.Close()
	}
}

// Size is the object size.
func (r *Reader) Size() int64 { return r.size }

// FooterLen is the compressed footer size from the trailer.
func (r *Reader) FooterLen() int { return int(r.trailer.FooterLen) }

// NewRequest starts a request: it reads the footer (one request of exactly its bytes) and
// decodes its top level. Sections are decoded on demand and cached in the request.
func (r *Reader) NewRequest(ctx context.Context) (*Request, error) {
	q := r.newRequest()
	n := int(r.trailer.FooterLen)
	if r.known {
		b, err := q.fetch.ReadExact(ctx, r.size-TrailerLen-int64(n), n+TrailerLen)
		if err != nil {
			return nil, err
		}
		t, err := ParseTrailer(b[n:])
		if err != nil {
			return nil, err
		}
		if t.FooterLen != r.trailer.FooterLen {
			return nil, fmt.Errorf("cgfile: footer is %d bytes, expected %d", t.FooterLen, r.trailer.FooterLen)
		}
		if q.F, err = DecodeFooter(r.zstd, b[:n]); err != nil {
			return nil, err
		}
		return q, nil
	}
	b, err := q.fetch.ReadExact(ctx, r.size-TrailerLen-int64(n), n)
	if err != nil {
		return nil, err
	}
	if q.F, err = DecodeFooter(r.zstd, b); err != nil {
		return nil, err
	}
	return q, nil
}

// NewRequestWithFooter starts a request on an already decoded footer (no footer read).
func (r *Reader) NewRequestWithFooter(f *Footer) *Request {
	q := r.newRequest()
	q.F = f
	return q
}

func (r *Reader) newRequest() *Request {
	return &Request{
		rd:    r,
		fetch: NewFetcher(r.rr, r.window),
		dec:   decoder{zstd: r.zstd},
		cols:  make(map[colKey]*Column),
		runs:  make(map[RunRef]*RunData),
	}
}

// Stats returns the backend requests issued so far.
func (q *Request) Stats() Stats { return q.fetch.Stats }

// CountRead adds a read of n bytes made outside the request (the footer, read through a
// cache) to its stats.
func (q *Request) CountRead(n int) {
	q.fetch.Stats.Waves++
	q.fetch.Stats.Requests++
	q.fetch.Stats.Bytes += int64(n)
}

// Rows is the row count of table t.
func (q *Request) Rows(t int) uint32 { return q.F.Rows[t] }

// Group returns group gi of table t, decoded once per request.
func (q *Request) Group(t, gi int) (*Group, error) {
	if q.groups == nil {
		q.groups = make([][]*Group, q.F.NumTables())
	}
	if t < 0 || t >= len(q.groups) {
		return nil, fmt.Errorf("cgfile: no table %d", t)
	}
	if q.groups[t] == nil {
		q.groups[t] = make([]*Group, len(q.F.Groups[t]))
	}
	if gi < 0 || gi >= len(q.groups[t]) {
		return nil, fmt.Errorf("cgfile: no group %d in %s", gi, q.F.TableName(t))
	}
	if g := q.groups[t][gi]; g != nil {
		return g, nil
	}
	g, err := q.F.DecodeGroup(t, gi)
	if err != nil {
		return nil, err
	}
	q.groups[t][gi] = g
	return g, nil
}

// Km returns the key-major flushes of keymap l, decoded once per request.
func (q *Request) Km(l int) ([]KmFlush, error) {
	if q.km == nil {
		q.km = make([][]KmFlush, q.F.NumKeyMaps())
		q.kmDone = make([]bool, q.F.NumKeyMaps())
	}
	if l < 0 || l >= len(q.km) {
		return nil, fmt.Errorf("cgfile: no keymap %d", l)
	}
	if !q.kmDone[l] {
		k, err := q.F.DecodeKm(l)
		if err != nil {
			return nil, err
		}
		q.km[l], q.kmDone[l] = k, true
	}
	return q.km[l], nil
}

// Load reads, in ONE wave, the selected pages (with the dictionaries of their chunks) and
// runs that the request does not hold yet, then decodes them.
func (q *Request) Load(ctx context.Context, pages []PageSel, runs []RunRef) error {
	type dictNeed struct {
		col   *Column
		chunk int
	}
	var dicts []dictNeed
	q.ranges = q.ranges[:0]
	for _, s := range pages {
		c, err := q.Column(s.T, s.C)
		if err != nil {
			return err
		}
		if c.Group == nil {
			continue
		}
		for _, pi := range s.Pages {
			if c.pages[pi] != nil {
				continue
			}
			p := &c.Group.Pages[pi]
			ch := &c.Group.Chunks[p.Chunk]
			if d := ch.Dicts[c.K]; d.Present() && !c.chunks[p.Chunk].loaded && !c.chunks[p.Chunk].wanted {
				c.chunks[p.Chunk].wanted = true
				dicts = append(dicts, dictNeed{c, int(p.Chunk)})
				q.ranges = append(q.ranges, Range{Off: d.Off, Len: int64(d.Len), Unit: ch.Unit()})
			}
			b := &p.Bufs[c.K]
			q.ranges = append(q.ranges, Range{Off: b.Off, Len: int64(b.Len), Unit: ch.Unit()})
		}
	}
	for _, ref := range runs {
		if q.runs[ref] != nil {
			continue
		}
		run, reg, err := q.runMeta(ref)
		if err != nil {
			return err
		}
		q.ranges = append(q.ranges, Range{Off: run.Off, Len: int64(run.Len), Unit: reg})
	}
	if err := q.fetch.Fetch(ctx, q.ranges); err != nil {
		return err
	}
	for _, d := range dicts {
		d.col.chunks[d.chunk].wanted = false
		if err := q.loadDict(d.col, d.chunk); err != nil {
			return err
		}
	}
	for _, s := range pages {
		c := q.cols[colKey{s.T, s.C}]
		if c.Group == nil {
			continue
		}
		for _, pi := range s.Pages {
			if c.pages[pi] == nil {
				if err := q.decodePage(c, pi); err != nil {
					return fmt.Errorf("cgfile: %s.%s page %d: %w", q.F.TableName(c.T), c.Spec.Name, pi, err)
				}
			}
		}
	}
	for _, ref := range runs {
		if q.runs[ref] != nil {
			continue
		}
		rd, err := q.decodeRun(ref)
		if err != nil {
			return err
		}
		q.runs[ref] = rd
	}
	return nil
}

// LoadRows loads, in one wave, the pages covering the selected rows.
func (q *Request) LoadRows(ctx context.Context, sels []RowSel) error {
	var ps []PageSel
	for _, s := range sels {
		cols := s.Cols
		if cols == nil {
			cols = q.F.StoredCols(s.T)
		}
		for _, c := range cols {
			col, err := q.Column(s.T, c)
			if err != nil {
				return err
			}
			if pg := col.PagesForIntervals(s.Ivs, nil); len(pg) > 0 {
				ps = append(ps, PageSel{T: s.T, C: c, Pages: pg})
			}
		}
	}
	return q.Load(ctx, ps, nil)
}

func (q *Request) bytes(off int64, n uint32, reg Unit) ([]byte, error) {
	return q.fetch.Bytes(Range{Off: off, Len: int64(n), Unit: reg})
}

func (q *Request) loadDict(c *Column, chunk int) error {
	ch := &c.Group.Chunks[chunk]
	d := ch.Dicts[c.K]
	b, err := q.bytes(d.Off, d.Len, ch.Unit())
	if err != nil {
		return err
	}
	page, err := q.dec.dictPage(b)
	if err != nil {
		return err
	}
	cd := &c.chunks[chunk]
	if c.Spec.Phys != PhysBytes {
		cd.ints = plainInt32s(page)
		if uint32(len(cd.ints)) != d.Entries {
			return fmt.Errorf("cgfile: %s.%s int dictionary has %d entries, footer says %d", q.F.TableName(c.T), c.Spec.Name, len(cd.ints), d.Entries)
		}
	} else {
		entries, err := plainByteArrays(page, d.Entries)
		if err != nil {
			return err
		}
		cd.remap = c.dict.merge(entries)
	}
	cd.loaded = true
	return nil
}

func (q *Request) decodePage(c *Column, pi int) error {
	p := &c.Group.Pages[pi]
	ch := &c.Group.Chunks[p.Chunk]
	b := &p.Bufs[c.K]
	data, err := q.bytes(b.Off, b.Len, ch.Unit())
	if err != nil {
		return err
	}
	cd := &c.chunks[p.Chunk]
	dictLen := int(ch.Dicts[c.K].Entries)
	if !ch.Dicts[c.K].Present() {
		dictLen = 0
	}
	v, err := q.dec.decodeBuf(data, b, int(p.Rows), c.Spec.Phys, dictLen, cd.ints)
	if err != nil {
		return err
	}
	if v.Dict && cd.remap != nil {
		for i, x := range v.Codes {
			if x != NullCode {
				v.Codes[i] = cd.remap[x]
			}
		}
	}
	v.First = p.First
	c.pages[pi] = v
	return nil
}

// DropPagesBefore forgets the decoded pages of table t that end at or before file row r, so a
// request walking the table in row order keeps only the pages it still needs. Fetched bytes and
// merged dictionaries are kept.
func (q *Request) DropPagesBefore(t int, r uint32) {
	for k, c := range q.cols {
		if k.t != t || c.Group == nil {
			continue
		}
		for i, v := range c.pages {
			if v == nil {
				continue
			}
			p := &c.Group.Pages[i]
			if p.First+p.Rows > r {
				break
			}
			c.pages[i] = nil
		}
	}
}

// DropRun forgets a decoded run.
func (q *Request) DropRun(ref RunRef) { delete(q.runs, ref) }

// SortedBounds returns the rows of table t whose column c, a sorted zoned int column without
// nulls (owner rows, entry rows), holds a value in want: contiguous, since the column is
// sorted. It reads, in one wave, at most the two pages where the bounds fall; their zones settle
// the other pages.
func (q *Request) SortedBounds(ctx context.Context, t, c int, want Interval) (Interval, error) {
	col, err := q.Column(t, c)
	if err != nil || col.Group == nil {
		return Interval{}, err
	}
	ps := col.Group.Pages
	k := col.K
	i := sort.Search(len(ps), func(i int) bool { return ps[i].Bufs[k].Zone.Max >= int64(want.Lo) })
	j := sort.Search(len(ps), func(i int) bool { return ps[i].Bufs[k].Zone.Min >= int64(want.Hi) })
	if want.Lo >= want.Hi || i >= j {
		r := q.Rows(t)
		if i < len(ps) {
			r = ps[i].First
		}
		return Interval{r, r}, nil
	}
	var need []int
	if ps[i].Bufs[k].Zone.Min < int64(want.Lo) {
		need = append(need, i)
	}
	if ps[j-1].Bufs[k].Zone.Max >= int64(want.Hi) && (len(need) == 0 || need[0] != j-1) {
		need = append(need, j-1)
	}
	if err := q.Load(ctx, []PageSel{{T: t, C: c, Pages: need}}, nil); err != nil {
		return Interval{}, err
	}
	// first row of page pi whose value is >= v
	bound := func(pi int, v uint32) uint32 {
		vals := col.Values(pi)
		n := sort.Search(vals.N, func(x int) bool { return vals.Ints[x] >= int64(v) })
		return ps[pi].First + uint32(n)
	}
	out := Interval{ps[i].First, ps[j-1].First + ps[j-1].Rows}
	if ps[i].Bufs[k].Zone.Min < int64(want.Lo) {
		out.Lo = bound(i, want.Lo)
	}
	if ps[j-1].Bufs[k].Zone.Max >= int64(want.Hi) {
		out.Hi = bound(j-1, want.Hi)
	}
	return out, nil
}

// Column returns the state of column c of table t, created from the footer on first use.
func (q *Request) Column(t, c int) (*Column, error) {
	k := colKey{t, c}
	if col := q.cols[k]; col != nil {
		return col, nil
	}
	cs := q.F.Cols(t)
	if c < 0 || c >= len(cs) {
		return nil, fmt.Errorf("cgfile: no column %d in %s", c, q.F.TableName(t))
	}
	col := &Column{T: t, C: c, Spec: cs[c], tableName: q.F.TableName(t)}
	if gi, pos, ok := q.F.ColumnGroup(t, c); ok {
		g, err := q.Group(t, gi)
		if err != nil {
			return nil, err
		}
		col.Group, col.K = g, pos
		col.pages = make([]*Values, len(g.Pages))
		col.chunks = make([]chunkDict, len(g.Chunks))
	}
	q.cols[k] = col
	return col, nil
}

// NumPages is the number of pages of the column.
func (c *Column) NumPages() int { return len(c.pages) }

// Page returns the footer metadata of page i.
func (c *Column) Page(i int) *Page { return &c.Group.Pages[i] }

// Buf returns the column's buffer of page i.
func (c *Column) Buf(i int) *Buf { return &c.Group.Pages[i].Bufs[c.K] }

// Zone returns the zone of page i (ZoneNone for unzoned columns).
func (c *Column) Zone(i int) Zone { return c.Buf(i).Zone }

// AllNull reports whether every row of page i is null for this column.
func (c *Column) AllNull(i int) bool { return c.Buf(i).Nulls == c.Group.Pages[i].Rows }

// Values returns decoded page i, or nil if it is not loaded.
func (c *Column) Values(i int) *Values { return c.pages[i] }

// Dict is the request's merged dictionary of the column: every value of every chunk
// dictionary loaded so far, each once. Codes of decoded dictionary pages index it.
func (c *Column) Dict() *Dict { return &c.dict }

// PagesForIntervals appends the pages meeting any of the (sorted) intervals to dst.
func (c *Column) PagesForIntervals(ivs []Interval, dst []int) []int {
	if c.Group == nil {
		return dst
	}
	for _, iv := range ivs {
		if iv.Lo >= iv.Hi {
			continue
		}
		i := c.Group.PageOf(iv.Lo)
		if i < 0 {
			continue
		}
		for ; i < len(c.Group.Pages) && c.Group.Pages[i].First < iv.Hi; i++ {
			if n := len(dst); n == 0 || dst[n-1] < i {
				dst = append(dst, i)
			}
		}
	}
	return dst
}

// PageIntervals returns the merged row intervals of the pages for which keep is true.
func (c *Column) PageIntervals(keep func(i int) bool) []Interval {
	var out []Interval
	if c.Group == nil {
		return out
	}
	for i := range c.Group.Pages {
		if !keep(i) {
			continue
		}
		p := &c.Group.Pages[i]
		if n := len(out); n > 0 && out[n-1].Hi == p.First {
			out[n-1].Hi = p.First + p.Rows
		} else {
			out = append(out, Interval{p.First, p.First + p.Rows})
		}
	}
	return out
}

// At returns the decoded page holding file row r and r's index in it.
func (c *Column) At(r uint32) (*Values, int, error) {
	if c.Group == nil {
		return nil, 0, fmt.Errorf("cgfile: %s.%s is not stored", c.tableName, c.Spec.Name)
	}
	i := c.Group.PageOf(r)
	if i < 0 {
		return nil, 0, fmt.Errorf("cgfile: %s.%s: row %d out of range", c.tableName, c.Spec.Name, r)
	}
	v := c.pages[i]
	if v == nil {
		return nil, 0, fmt.Errorf("cgfile: %s.%s: row %d not loaded", c.tableName, c.Spec.Name, r)
	}
	return v, int(r - v.First), nil
}

// Int returns the int value of row r (ok = false when null).
func (c *Column) Int(r uint32) (v int64, ok bool, err error) {
	p, i, err := c.At(r)
	if err != nil {
		return 0, false, err
	}
	if p.IsNull(i) {
		return 0, false, nil
	}
	return p.Ints[i], true, nil
}

// Bytes returns the byte-array value of row r (nil and ok = false when null).
func (c *Column) Bytes(r uint32) ([]byte, bool, error) {
	p, i, err := c.At(r)
	if err != nil {
		return nil, false, err
	}
	if p.IsNull(i) {
		return nil, false, nil
	}
	return p.Bytes(i, &c.dict), true, nil
}

// Len is the number of entries.
func (d *Dict) Len() int { return len(d.Values) }

// Get returns entry code (nil for NullCode or out of range).
func (d *Dict) Get(code uint32) []byte {
	if int64(code) >= int64(len(d.Values)) {
		return nil
	}
	return d.Values[code]
}

// Lookup returns the code of value v.
func (d *Dict) Lookup(v []byte) (uint32, bool) {
	d.buildIndex()
	c, ok := d.index[string(v)]
	return c, ok
}

func (d *Dict) buildIndex() {
	if d.index != nil {
		return
	}
	d.index = make(map[string]uint32, len(d.Values))
	for i, v := range d.Values {
		if _, ok := d.index[string(v)]; !ok {
			d.index[string(v)] = uint32(i)
		}
	}
}

// merge adds the entries of a chunk dictionary, each value once, and returns the chunk's
// code -> merged code map (nil: identity, for the first dictionary merged).
func (d *Dict) merge(entries [][]byte) []uint32 {
	if len(d.Values) == 0 && d.index == nil {
		d.Values = entries
		return nil
	}
	d.buildIndex()
	remap := make([]uint32, len(entries))
	for i, v := range entries {
		c, ok := d.index[string(v)]
		if !ok {
			c = uint32(len(d.Values))
			d.Values = append(d.Values, v)
			d.index[string(v)] = c
		}
		remap[i] = c
	}
	return remap
}
