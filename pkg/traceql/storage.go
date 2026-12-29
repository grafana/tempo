package traceql

import (
	"context"
	"time"

	"github.com/grafana/tempo/v3/pkg/cache"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/util"
)

type Operands []Static

type Condition struct {
	Attribute Attribute
	Op        Operator
	Operands  Operands
	// CallBack is invoked by parquetquery.CallbackPredicate to gate whether the
	// column scan continues going. Returning
	// false ends the column scan early (e.g. once a watcher no longer needs the
	// attribute); it does not terminate the overall spanset fetch.
	CallBack func() bool

	// Hints
	Precision time.Duration
	// FetchAllElements requests whole array values instead of only the elements that match the
	// condition. The engine sets it when it needs all elements after filtering, e.g. in by(), compare()
	// or to evaluate negated operators and conditions on events and links. FetchSpans honors it only with FetchSpansRequest.ArrayFetch.
	// Storage that ignores it returns only the matching elements.
	FetchAllElements bool
}

func SearchMetaConditions() []Condition {
	return []Condition{
		{Attribute: NewIntrinsic(IntrinsicTraceRootService), Op: OpNone},
		{Attribute: NewIntrinsic(IntrinsicTraceRootSpan), Op: OpNone},
		{Attribute: NewIntrinsic(IntrinsicTraceDuration), Op: OpNone},
		{Attribute: NewIntrinsic(IntrinsicTraceID), Op: OpNone},
		{Attribute: NewIntrinsic(IntrinsicTraceStartTime), Op: OpNone},
		{Attribute: NewIntrinsic(IntrinsicSpanID), Op: OpNone},
		{Attribute: NewIntrinsic(IntrinsicSpanStartTime), Op: OpNone},
		{Attribute: NewIntrinsic(IntrinsicDuration), Op: OpNone},
		{Attribute: NewIntrinsic(IntrinsicServiceStats), Op: OpNone},
	}
}

func ExemplarMetaConditions(cb func() bool) []Condition {
	return []Condition{
		{Attribute: NewIntrinsic(IntrinsicTraceID), Op: OpNone, CallBack: cb},
	}
}

func SearchMetaConditionsWithout(remove []Condition, allConditions bool) []Condition {
	metaConds := SearchMetaConditions()
	return metaConditionsWithout(metaConds, remove, allConditions)
}

func metaConditionsWithout(metaConds, remove []Condition, allConditions bool) []Condition {
	retConds := make([]Condition, 0, len(metaConds))
	for _, c := range metaConds {
		// if we can't find c in the remove conditions then add it to retConds
		found := false
		for _, r := range remove {
			if r.Attribute == c.Attribute {
				// We can reuse the existing condition of a metadata field in two cases:
				// (1) OpNone, since it has no filtering it will always return a value, there is no need to read it again.
				// (2) AllConditions - No matter the operation, it will return a value for all results.
				// If neither of those apply then we have to select
				// the metadata field again without filtering.
				if r.Op == OpNone || allConditions {
					found = true
					break
				}
			}
		}
		if !found {
			retConds = append(retConds, c)
		}
	}

	return retConds
}

func ExemplarMetaConditionsWithout(cb func() bool, remove []Condition, allConditions bool) []Condition {
	return metaConditionsWithout(ExemplarMetaConditions(cb), remove, allConditions)
}

// SecondPassFn is a method that is called in between the first and second
// pass of a fetch spans request. See below.
type SecondPassFn func(*Spanset) ([]*Spanset, error)

type FetchSpansRequest struct {
	// TraceStartTimeUnixNanos and TraceEndTimeUnixNanos, when set, drop traces that don't
	// overlap the range.
	TraceStartTimeUnixNanos uint64
	TraceEndTimeUnixNanos   uint64
	// SpanStartTimeUnixNanos and SpanEndTimeUnixNanos, when set, drop spans that don't
	// start in the range. Only valid for requests without inter-span conditions. Storage
	// may return a superset.
	SpanStartTimeUnixNanos uint64
	SpanEndTimeUnixNanos   uint64
	Conditions             []Condition

	// Hints

	// By default, the storage layer fetches spans meeting any of the criteria.
	// This hint is for common cases like { x && y && z } where the storage layer
	// can make extra optimizations by returning only spansets that meet
	// all criteria.
	AllConditions bool

	// Sampling
	// There are two methods of sampling: trace-level samples a subset of traces,
	// either skipping them or returning them in full.  Span-level samples a
	// subset of spans within each trace, still returning a spanset for each
	// matching trace. Only one will be applied at a time.  These fields are
	// optional and there is no negative effect on the results if they are not
	// honored at the storage layer.
	TraceSampler Sampler
	SpanSampler  Sampler

	// SecondPassFn and Conditions allow a caller to retrieve one set of data
	// in the first pass, filter using the SecondPassFn callback and then
	// request a different set of data in the second pass. This is particularly
	// useful for retrieving data required to resolve a TraceQL query in the first
	// pass and only selecting metadata in the second pass.
	// TODO: extend this to an arbitrary number of passes
	SecondPass           SecondPassFn
	SecondPassConditions []Condition
	SecondPassSelectAll  bool // Ignore second pass conditions and select all attributes

	// ArrayFetch enables fetching whole array attributes. Fetch returns all elements of an array
	// attribute if one element matches a condition, FetchSpans does so for conditions with the
	// FetchAllElements hint. Storage that doesn't support it ignores it.
	ArrayFetch bool
}

func (f *FetchSpansRequest) appendCondition(c ...Condition) {
	f.Conditions = append(f.Conditions, c...)
}

// fetchAllElements sets the FetchAllElements hint on all conditions on an attribute with the name of a,
// in any scope. Unscoped attributes can resolve to any scope, and a few extra hints only cost speed.
// Intrinsics are never arrays and are skipped.
func (f *FetchSpansRequest) fetchAllElements(a Attribute) {
	if a.Intrinsic != IntrinsicNone {
		return
	}
	for _, conditions := range [][]Condition{f.Conditions, f.SecondPassConditions} {
		for i, c := range conditions {
			if c.Attribute.Intrinsic == IntrinsicNone && c.Attribute.Name == a.Name {
				conditions[i].FetchAllElements = true
			}
		}
	}
}

// fetchForAggregate fetches all elements of an attribute that a metrics aggregate reads, in the second pass
// unless it's fetched already. A filtered array with one element left would be read as a scalar.
func (f *FetchSpansRequest) fetchForAggregate(a Attribute) {
	f.fetchAllElements(a)
	if !f.HasAttribute(a) {
		f.SecondPassConditions = append(f.SecondPassConditions, Condition{Attribute: a})
	}
}

func (FetchSpansRequest) match(cc, a Attribute) bool {
	if cc == a {
		return true
	}

	// An unscoped condition like .foo, can be matched by the
	// more-restrictive span and resource conditions like resource.foo.
	return cc.Scope == AttributeScopeNone &&
		(a.Scope == AttributeScopeResource || a.Scope == AttributeScopeSpan) &&
		cc.Parent == a.Parent &&
		cc.Name == a.Name &&
		cc.Intrinsic == a.Intrinsic
}

func (f *FetchSpansRequest) HasAttribute(a Attribute) bool {
	for _, cc := range f.Conditions {
		if f.match(cc.Attribute, a) {
			return true
		}
	}
	for _, cc := range f.SecondPassConditions {
		if f.match(cc.Attribute, a) {
			return true
		}
	}

	return false
}

func (f *FetchSpansRequest) SecondPassHasAttribute(a Attribute) bool {
	for _, cc := range f.SecondPassConditions {
		if f.match(cc.Attribute, a) {
			return true
		}
	}

	return false
}

func (f *FetchSpansRequest) HasAttributeWithOp(a Attribute, o Operator) bool {
	for _, cc := range f.Conditions {
		if f.match(cc.Attribute, a) && cc.Op == o {
			return true
		}
	}

	for _, cc := range f.SecondPassConditions {
		if f.match(cc.Attribute, a) && cc.Op == o {
			return true
		}
	}

	return false
}

type Span interface {
	// AttributeFor returns the attribute for the given key. If the attribute is not found then
	// the second return value will be false.
	AttributeFor(Attribute) (Static, bool)
	// AllAttributes returns a map of all attributes for this span. AllAttributes should be used sparingly
	// and is expected to be significantly slower than AttributeFor.
	AllAttributes() map[Attribute]Static
	// AllAttributesFunc is a way to access all attributes for this span, letting the span determine the
	// optimal method. Avoids allocating a map like AllAttributes.
	AllAttributesFunc(func(Attribute, Static))

	ID() []byte
	StartTimeUnixNanos() uint64
	DurationNanos() uint64

	// SiblingOf returns all spans on the RHS side that have siblings in the LHS. If falseForAll is true
	// then the returned spans will be those that do not have siblings in the LHS. buffer is an optional
	// buffer to use to avoid allocations.
	SiblingOf(lhs []Span, rhs []Span, falseForAll bool, union bool, buffer []Span) []Span
	// DescendantOf returns all spans on the RHS side that have descendants in the LHS. If falseForAll is true
	// then the returned spans will be those that do not have descendants in the LHS. invert is used to invert
	// the relationship. If invert is true then this will behave like "AncestorOf". buffer is an optional
	// buffer to use to avoid allocations.
	DescendantOf(lhs []Span, rhs []Span, falseForAll bool, invert bool, union bool, buffer []Span) []Span
	// ChildOf returns all spans on the RHS side that have children in the LHS. If falseForAll is true
	// then the returned spans will be those that do not have children in the LHS. invert is used to invert
	// the relationship. If invert is true then this will behave like "ParentOf". buffer is an optional
	// buffer to use to avoid allocations.
	ChildOf(lhs []Span, rhs []Span, falseForAll bool, invert bool, union bool, buffer []Span) []Span
}

// should we just make matched a field on the spanset instead of a special attribute?
const attributeMatched = "__matched"

type SpansetAttribute struct {
	Name string
	Val  Static
}

type ServiceStats struct {
	SpanCount  uint32
	ErrorCount uint32
}

type Spanset struct {
	// these fields are actually used by the engine to evaluate queries
	Scalar Static
	Spans  []Span

	TraceID            []byte
	RootSpanName       string
	RootServiceName    string
	StartTimeUnixNanos uint64
	DurationNanos      uint64
	ServiceStats       map[string]ServiceStats
	Attributes         []*SpansetAttribute

	// Set this function to provide upstream callers with a method to
	// release this spanset and all its spans when finished. This method will be
	// called with the spanset itself as the argument. This is done for a worthwhile
	// memory savings as the same function pointer can then be reused across spansets.
	ReleaseFn func(*Spanset)
}

func (s *Spanset) AddAttribute(key string, value Static) {
	s.Attributes = append(s.Attributes, &SpansetAttribute{Name: key, Val: value})
}

// Release the spanset and all its span. This is just a wrapper of ReleaseFn that
// performs nil checks.
func (s *Spanset) Release() {
	if s.ReleaseFn != nil {
		s.ReleaseFn(s)
	}
}

func (s *Spanset) clone() *Spanset {
	ss := *s
	return &ss
}

type CommonIterator[T any] interface {
	Next(context.Context) (T, error)
	Close()
}

type SpansetIterator interface {
	CommonIterator[*Spanset]
}

// FetchSpansStats carries cumulative read-side counters reported by a storage
// Fetch / FetchSpans call. Implementations populate the fields they can
// measure; counters not yet wired through the iterator remain zero.
type FetchSpansStats struct {
	Bytes              uint64
	RowGroupsInspected uint32
	RowGroupsSkipped   uint32
	PagesInspected     uint32
	PagesSkipped       uint32
	ValuesMatched      uint64
	// Per-role breakdowns, keyed by cache.Role (see pkg/cache/cache.go).
	CacheHitsByRole    map[cache.Role]uint64
	CacheMissesByRole  map[cache.Role]uint64
	CacheBytesByRole   map[cache.Role]uint64
	BackendReadsByRole map[cache.Role]uint64
	BackendBytesByRole map[cache.Role]uint64
}

type FetchSpansResponse struct {
	Results SpansetIterator
	// callback to get the cumulative read stats during Fetch
	Stats func() FetchSpansStats
}

type SpanIterator interface {
	CommonIterator[Span]
}

type FetchSpansOnlyResponse struct {
	Results SpanIterator
	// callback to get the cumulative read stats during Fetch
	Stats func() FetchSpansStats
}

// populateMetricsFromFetchStats writes the per-query counters from a
// FetchSpansStats into the matching fields of a SearchMetrics. The per-role
// maps are summed into the scalar BackendReads/BackendBytes fields; per-role
// detail is left on the spans (and on the FetchSpansStats struct).
func populateMetricsFromFetchStats(metrics *tempopb.SearchMetrics, stats FetchSpansStats) {
	if metrics == nil {
		return
	}
	for _, v := range stats.BackendReadsByRole {
		metrics.BackendReads += v
	}
	for _, v := range stats.BackendBytesByRole {
		metrics.BackendBytes += v
	}

	var cacheHits, cacheMisses, cacheBytes uint64
	for _, v := range stats.CacheHitsByRole {
		cacheHits += v
	}
	for _, v := range stats.CacheMissesByRole {
		cacheMisses += v
	}
	for _, v := range stats.CacheBytesByRole {
		cacheBytes += v
	}

	addIfNonZero := func(key string, v uint64) {
		if v == 0 {
			return
		}
		if metrics.AdditionalMetrics == nil {
			metrics.AdditionalMetrics = map[string]int64{}
		}
		metrics.AdditionalMetrics[key] += int64(v)
	}
	addIfNonZero(tempopb.AdditionalMetricRowGroupsInspected, uint64(stats.RowGroupsInspected))
	addIfNonZero(tempopb.AdditionalMetricRowGroupsSkipped, uint64(stats.RowGroupsSkipped))
	addIfNonZero(tempopb.AdditionalMetricPagesInspected, uint64(stats.PagesInspected))
	addIfNonZero(tempopb.AdditionalMetricPagesSkipped, uint64(stats.PagesSkipped))
	addIfNonZero(tempopb.AdditionalMetricCacheHits, cacheHits)
	addIfNonZero(tempopb.AdditionalMetricCacheMisses, cacheMisses)
	addIfNonZero(tempopb.AdditionalMetricCacheBytes, cacheBytes)
}

type SpansetFetcher interface {
	Fetch(context.Context, FetchSpansRequest) (FetchSpansResponse, error)
	FetchSpans(context.Context, FetchSpansRequest) (FetchSpansOnlyResponse, error)
}

// FetchTagValuesCallback is called to collect unique tag values.
// Returns true if it has exceeded the maximum number of results.
type FetchTagValuesCallback func(static Static) bool

type FetchTagValuesRequest struct {
	ConditionGroups [][]Condition
	TagName         Attribute
	// TODO: Add start and end time?
}

type TagValuesFetcher interface {
	Fetch(context.Context, FetchTagValuesRequest, FetchTagValuesCallback) error
}

type TagValuesFetcherWrapper struct {
	f func(context.Context, FetchTagValuesRequest, FetchTagValuesCallback) error
}

var _ TagValuesFetcher = (*TagValuesFetcherWrapper)(nil)

func NewTagValuesFetcherWrapper(f func(context.Context, FetchTagValuesRequest, FetchTagValuesCallback) error) TagValuesFetcher {
	return TagValuesFetcherWrapper{f}
}

func (s TagValuesFetcherWrapper) Fetch(ctx context.Context, request FetchTagValuesRequest, callback FetchTagValuesCallback) error {
	return s.f(ctx, request, callback)
}

// MustExtractFetchSpansRequestWithMetadata parses the given traceql query and returns
// the storage layer conditions. Panics if the query fails to parse.
func MustExtractFetchSpansRequestWithMetadata(query string) FetchSpansRequest {
	c, err := ExtractFetchSpansRequest(query)
	if err != nil {
		panic(err)
	}
	c.SecondPass = func(s *Spanset) ([]*Spanset, error) { return []*Spanset{s}, nil }
	c.SecondPassConditions = SearchMetaConditions()
	return c
}

// ExtractFetchSpansRequest parses the given traceql query and returns
// the storage layer conditions. Returns an error if the query fails to parse.
func ExtractFetchSpansRequest(query string) (FetchSpansRequest, error) {
	ast, err := Parse(query)
	if err != nil {
		return FetchSpansRequest{}, err
	}

	req := FetchSpansRequest{
		AllConditions: true,
	}
	requests := ast.extractConditions(req)
	if len(requests) != 1 {
		return FetchSpansRequest{}, ErrMathNotSupported
	}
	for _, v := range requests {
		req = v
	}
	return req, nil
}

type SpansetFetcherWrapper struct {
	fetchSpansetsFn func(ctx context.Context, req FetchSpansRequest) (FetchSpansResponse, error)
	fetchSpansFn    func(ctx context.Context, req FetchSpansRequest) (FetchSpansOnlyResponse, error)
}

var _ SpansetFetcher = (*SpansetFetcherWrapper)(nil)

func NewSpansetFetcherWrapper(fetchSpanSetsFn func(ctx context.Context, req FetchSpansRequest) (FetchSpansResponse, error)) SpansetFetcher {
	return SpansetFetcherWrapper{fetchSpanSetsFn, nil}
}

func NewSpansetFetcherWrapperBoth(
	fetchSpanSetsFn func(ctx context.Context, req FetchSpansRequest) (FetchSpansResponse, error),
	fetchSpansFn func(ctx context.Context, req FetchSpansRequest) (FetchSpansOnlyResponse, error),
) SpansetFetcher {
	return SpansetFetcherWrapper{fetchSpanSetsFn, fetchSpansFn}
}

func (s SpansetFetcherWrapper) Fetch(ctx context.Context, request FetchSpansRequest) (FetchSpansResponse, error) {
	return s.fetchSpansetsFn(ctx, request)
}

func (s SpansetFetcherWrapper) FetchSpans(ctx context.Context, request FetchSpansRequest) (FetchSpansOnlyResponse, error) {
	if s.fetchSpansFn == nil {
		return FetchSpansOnlyResponse{}, util.ErrUnsupported
	}
	return s.fetchSpansFn(ctx, request)
}

type FetchTagsCallback func(tag string, scope AttributeScope) bool

type FetchTagsRequest struct {
	ConditionGroups [][]Condition
	Scope           AttributeScope
	// TODO: Add start and end time?
}

type TagNamesFetcher interface {
	Fetch(context.Context, FetchTagsRequest, FetchTagsCallback) error
}

type TagNamesFetcherWrapper struct {
	f func(context.Context, FetchTagsRequest, FetchTagsCallback) error
}

var _ TagNamesFetcher = (*TagNamesFetcherWrapper)(nil)

func NewTagNamesFetcherWrapper(f func(context.Context, FetchTagsRequest, FetchTagsCallback) error) TagNamesFetcher {
	return TagNamesFetcherWrapper{f}
}

func (s TagNamesFetcherWrapper) Fetch(ctx context.Context, request FetchTagsRequest, callback FetchTagsCallback) error {
	return s.f(ctx, request, callback)
}
