package traceql

// CompileOption is a functional option for Parse, Compile, Engine.CompileMetricsQueryRange, and Engine.CompileMetricsQueryRangeNonRaw.
// Parse and Compile silently ignore options specific to metrics queries like WithSpanOnlyFetch and WithTimeOverlapCutoff.
type CompileOption func(*compileOptions)

type compileOptions struct {
	skipTransformations []string
	allowUnsafeHints    bool

	// metrics query only
	spanOnlyFetch     *bool
	timeOverlapCutoff float64
	extrapolate       *bool

	arrayFetch *bool

	engineBytesTracking bool
	watchers            []SpanWatcher
}

func applyCompileOptions(opts ...CompileOption) compileOptions {
	var cfg compileOptions
	for _, opt := range opts {
		opt(&cfg)
	}
	return cfg
}

// WithSkipOptimization adds name to the list of AST transformations to skip during parsing.
// Use [TransformationAll] to skip all transformations.
func WithSkipOptimization(name string) CompileOption {
	return func(o *compileOptions) {
		o.skipTransformations = append(o.skipTransformations, name)
	}
}

// WithUnsafeHints controls whether the unsafe query hint [HintSkipASTTransformations]
// is honored during parsing. This does not affect other unsafe hints, which are read
// after parsing by the caller.
func WithUnsafeHints(v bool) CompileOption {
	return func(o *compileOptions) {
		o.allowUnsafeHints = v
	}
}

// WithSpanOnlyFetch sets whether to use the span-only fetch path. When not set the default is used, and
// this may be overridden by the query hint.
func WithSpanOnlyFetch(v bool) CompileOption {
	return func(o *compileOptions) {
		o.spanOnlyFetch = &v
	}
}

// WithTimeOverlapCutoff sets the overlap threshold (0 to 1) for trace-level timestamp filtering. When not
// set the default value is used.
func WithTimeOverlapCutoff(v float64) CompileOption {
	return func(o *compileOptions) {
		o.timeOverlapCutoff = v
	}
}

// WithEngineBytesTracking enables the collection and calculation of the amount of data flowing
// through the engine for the query. This includes the "size" of data of each span's attributes and fields.
func WithEngineBytesTracking(v bool) CompileOption {
	return func(o *compileOptions) {
		o.engineBytesTracking = v
	}
}

// WithWatchers installs span watchers on the query.
// Watchers inspect matched spans to gather extra on-demand metrics.
// They are typically installed from per-tenant overrides and shared across a request's sub-queries.
func WithWatchers(watchers ...SpanWatcher) CompileOption {
	return func(o *compileOptions) {
		o.watchers = append(o.watchers, watchers...)
	}
}

// WithExtrapolation sets the default for per-span sampling extrapolation.
// When not set the default (off) is used, and this may be overridden by the
// `with(extrapolate=true|false)` query hint. When extrapolation is on,
// matched spans contribute their IntrinsicSpanMultiplier (= 1 / sampling
// probability, parsed from the W3C tracestate by the storage layer) to
// count/sum/rate aggregates instead of 1. min/max are unaffected.
func WithExtrapolation(v bool) CompileOption {
	return func(o *compileOptions) {
		o.extrapolate = &v
	}
}

// WithArrayFetch sets whether storage fetches whole array attributes instead of only the elements that
// match a condition. When not set the default (off) is used, and this may be overridden by the unsafe
// query hint [HintArrayFetch] if [WithUnsafeHints] is set.
func WithArrayFetch(v bool) CompileOption {
	return func(o *compileOptions) {
		o.arrayFetch = &v
	}
}

// resolveArrayFetch returns whether storage fetches whole array attributes. The query hint takes
// precedence over the option.
func (o compileOptions) resolveArrayFetch(hints *Hints) bool {
	arrayFetch := false
	if o.arrayFetch != nil {
		arrayFetch = *o.arrayFetch
	}
	if b, ok := hints.GetBool(HintArrayFetch, o.allowUnsafeHints); ok {
		arrayFetch = b
	}
	return arrayFetch
}
