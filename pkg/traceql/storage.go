package traceql

import (
	"context"
	"fmt"
	"time"

	"github.com/grafana/tempo/v3/pkg/cache"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/util"
)

type Operands []Static

// ConditionRequirement describes the scope at which a Condition must hold for a
// matching query result. Values are ordered from weakest to strongest so callers
// can compare levels (e.g. c.Required >= ConditionTraceRequired) or downgrade a
// requirement context with min(reqLevel, ConditionTraceRequired).
type ConditionRequirement uint8

const (
	// ConditionOptional indicates that a matching span or trace does not have to
	// satisfy this condition (e.g., an || branch, the LHS of !>>, a projection,
	// or a condition under unary NOT).
	ConditionOptional ConditionRequirement = iota

	// ConditionTraceRequired indicates that every matching trace must contain at
	// least one span satisfying this condition (e.g., either side of >>, >, ~,
	// &>>, spanset &&, or the RHS of !>>).
	ConditionTraceRequired

	// ConditionSpanRequired indicates that every fetched span must satisfy this
	// condition (e.g., top-level && terms in a single spanset filter, including x
	// in { x && (a || b) }).
	// Strictly implies ConditionTraceRequired.
	ConditionSpanRequired
)

func (r ConditionRequirement) String() string {
	switch r {
	case ConditionOptional:
		return "optional"
	case ConditionTraceRequired:
		return "trace-required"
	case ConditionSpanRequired:
		return "span-required"
	default:
		return fmt.Sprintf("ConditionRequirement(%d)", r)
	}
}

type Condition struct {
	Attribute Attribute
	Op        Operator
	Operands  Operands
	// Required indicates whether this condition is optional, required on at least
	// one span per matching trace, or required on every fetched span.
	Required ConditionRequirement
	// CallBack is invoked by parquetquery.CallbackPredicate to gate whether the
	// column scan continues going. Returning
	// false ends the column scan early (e.g. once a watcher no longer needs the
	// attribute); it does not terminate the overall spanset fetch.
	CallBack func() bool

	// Hints
	Precision time.Duration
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

func SearchMetaConditionsWithout(remove []Condition) []Condition {
	metaConds := SearchMetaConditions()
	return metaConditionsWithout(metaConds, remove)
}

func metaConditionsWithout(metaConds, remove []Condition) []Condition {
	retConds := make([]Condition, 0, len(metaConds))
	for _, c := range metaConds {
		// if we can't find c in the remove conditions then add it to retConds
		found := false
		for _, r := range remove {
			if r.Attribute == c.Attribute {
				// We can reuse the existing condition of a metadata field in two cases:
				// (1) OpNone, since it has no filtering it will always return a value, there is no need to read it again.
				// (2) ConditionSpanRequired, since every returned span satisfies the condition and will have a value.
				// If neither of those apply then we have to select
				// the metadata field again without filtering.
				if r.Op == OpNone || r.Required == ConditionSpanRequired {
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

func ExemplarMetaConditionsWithout(cb func() bool, remove []Condition) []Condition {
	return metaConditionsWithout(ExemplarMetaConditions(cb), remove)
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
}

func (f *FetchSpansRequest) appendCondition(c ...Condition) {
	f.Conditions = append(f.Conditions, c...)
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

// AllSpanRequired reports whether Conditions has at least one non-callback
// condition and every non-callback condition must hold on every fetched span.
// Callback conditions (such as exemplar TraceID watchers) stop reading early by
// design and are not required for every span.
func (f FetchSpansRequest) AllSpanRequired() bool {
	hasCond := false
	for _, c := range f.Conditions {
		if c.CallBack != nil {
			continue
		}
		hasCond = true
		if c.Required != ConditionSpanRequired {
			return false
		}
	}
	return hasCond
}

// HasGuaranteedAttribute reports whether attribute `a` is guaranteed to be
// populated on every returned span, either by an unfiltered/span-required
// first-pass condition or by SecondPassConditions.
func (f *FetchSpansRequest) HasGuaranteedAttribute(a Attribute) bool {
	for _, cc := range f.Conditions {
		if f.match(cc.Attribute, a) && (cc.Op == OpNone || cc.Required == ConditionSpanRequired) {
			return true
		}
	}
	return f.SecondPassHasAttribute(a)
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

	requests := ast.extractConditions(FetchSpansRequest{})
	if len(requests) != 1 {
		return FetchSpansRequest{}, ErrMathNotSupported
	}
	for _, v := range requests {
		return v, nil
	}
	return FetchSpansRequest{}, nil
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
