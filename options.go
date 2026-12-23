package ogenotel

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// Finder resolves an HTTP method and URL against ogen-generated OpenAPI routes.
type Finder[R Route] interface {
	FindPath(method string, u *url.URL) (R, bool)
}

// Option configures [Wrap], [WrapHandler], and [Middleware].
type Option func(*config)

type config struct {
	finder func(r *http.Request) RouteInfo

	filters []Filter

	tracerProvider            trace.TracerProvider
	scopeName                 string
	tracerOptions             []trace.TracerOption
	meterProvider             metric.MeterProvider
	propagators               propagation.TextMapPropagator
	publicEndpointFn          func(*http.Request) bool
	spanNameFormatter         func(r *http.Request, route RouteInfo) string
	attributes                []attribute.KeyValue
	attributesFns             []func(r *http.Request, route RouteInfo) []attribute.KeyValue
	operationMetricAttributes bool
	otelHTTPOptions           []otelhttp.Option

	handlerSpan  bool
	ignoreErrors []error
	errorFilter  func(error) bool
	withPanic    bool
	withStack    bool
}

func newConfig(opts ...Option) *config {
	cfg := &config{
		scopeName: ScopeName,
	}
	cfg.apply(opts...)
	return cfg
}

func (c *config) apply(opts ...Option) {
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
}

func (c *config) clone() *config {
	cp := *c
	cp.filters = slices.Clone(c.filters)
	cp.tracerOptions = slices.Clone(c.tracerOptions)
	cp.attributes = slices.Clone(c.attributes)
	cp.attributesFns = slices.Clone(c.attributesFns)
	cp.otelHTTPOptions = slices.Clone(c.otelHTTPOptions)
	cp.ignoreErrors = slices.Clone(c.ignoreErrors)
	return &cp
}

func (c *config) shouldInstrument(r *http.Request, route RouteInfo) bool {
	for _, f := range c.filters {
		if !f(r, route) {
			return false
		}
	}
	return true
}

func (c *config) shouldRecordError(err error) bool {
	if err == nil {
		return false
	}
	for _, ignored := range c.ignoreErrors {
		if errors.Is(err, ignored) {
			return false
		}
	}
	if c.errorFilter != nil {
		return c.errorFilter(err)
	}
	return true
}

func (c *config) resolveTracer(ctx context.Context) trace.Tracer {
	tp := c.tracerProvider
	if tp == nil {
		if span := trace.SpanFromContext(ctx); span.SpanContext().IsValid() {
			tp = span.TracerProvider()
		} else {
			tp = otel.GetTracerProvider()
		}
	}
	tracerOpts := make([]trace.TracerOption, 0, 1+len(c.tracerOptions))
	tracerOpts = append(tracerOpts, trace.WithInstrumentationVersion(Version))
	tracerOpts = append(tracerOpts, c.tracerOptions...)
	return tp.Tracer(c.scopeName, tracerOpts...)
}

func (c *config) evalDynamicAttributes(
	r *http.Request,
	route RouteInfo,
	opAttrs []attribute.KeyValue,
) []attribute.KeyValue {
	if len(opAttrs) == 0 && len(c.attributesFns) == 0 {
		return nil
	}
	attrs := make([]attribute.KeyValue, 0, len(opAttrs)+len(c.attributesFns))
	attrs = append(attrs, opAttrs...)
	for _, fn := range c.attributesFns {
		attrs = append(attrs, fn(r, route)...)
	}
	return attrs
}

func (c *config) evalAllAttributes(
	r *http.Request,
	route RouteInfo,
	opAttrs []attribute.KeyValue,
) []attribute.KeyValue {
	if len(opAttrs) == 0 && len(c.attributes) == 0 && len(c.attributesFns) == 0 {
		return nil
	}
	attrs := make([]attribute.KeyValue, 0, len(opAttrs)+len(c.attributes)+len(c.attributesFns))
	attrs = append(attrs, opAttrs...)
	attrs = append(attrs, c.attributes...)
	for _, fn := range c.attributesFns {
		attrs = append(attrs, fn(r, route)...)
	}
	return attrs
}

// WithFinder configures an ogen route [Finder] (such as a generated *Server) so
// [WrapHandler] can sit outermost in an HTTP middleware chain while resolving
// OpenAPI routes up front at most once per request.
func WithFinder[R Route](finder Finder[R]) Option {
	if finder == nil {
		return nil
	}
	return func(c *config) {
		c.finder = func(r *http.Request) RouteInfo {
			if r == nil || r.URL == nil {
				return RouteInfo{}
			}
			matched, ok := finder.FindPath(r.Method, r.URL)
			if !ok {
				return RouteInfo{}
			}
			return extractRouteInfo(matched)
		}
	}
}

// WithTracerProvider sets the [trace.TracerProvider] used for creating server
// and handler spans. When nil or unset, [otel.GetTracerProvider] is resolved
// dynamically on each request.
func WithTracerProvider(tp trace.TracerProvider) Option {
	return func(c *config) {
		c.tracerProvider = tp
	}
}

// WithScopeName sets the instrumentation scope name passed to
// [trace.TracerProvider.Tracer] when [Middleware] creates child handler spans
// via [WithHandlerSpan] (defaults to [ScopeName]).
func WithScopeName(name string) Option {
	return func(c *config) {
		c.scopeName = name
	}
}

// WithTracerOptions appends additional [trace.TracerOption] values passed to
// [trace.TracerProvider.Tracer] when [Middleware] creates child handler spans
// via [WithHandlerSpan].
func WithTracerOptions(opts ...trace.TracerOption) Option {
	return func(c *config) {
		for _, opt := range opts {
			if opt != nil {
				c.tracerOptions = append(c.tracerOptions, opt)
			}
		}
	}
}

// WithMeterProvider sets the [metric.MeterProvider] passed to otelhttp. When
// nil or unset, [otel.GetMeterProvider] is used.
func WithMeterProvider(mp metric.MeterProvider) Option {
	return func(c *config) {
		c.meterProvider = mp
	}
}

// WithPropagators sets the [propagation.TextMapPropagator] passed to otelhttp.
// When nil or unset, [otel.GetTextMapPropagator] is used.
func WithPropagators(p propagation.TextMapPropagator) Option {
	return func(c *config) {
		c.propagators = p
	}
}

// WithPublicEndpoint configures the HTTP server span as a new root trace linked
// to any incoming remote span context instead of a child span.
func WithPublicEndpoint() Option {
	return func(c *config) {
		c.publicEndpointFn = func(*http.Request) bool { return true }
	}
}

// WithPublicEndpointFn conditionally configures the HTTP server span as a new
// root trace linked to any incoming remote span context when fn returns true.
func WithPublicEndpointFn(fn func(*http.Request) bool) Option {
	return func(c *config) {
		c.publicEndpointFn = fn
	}
}

// WithSpanNameFormatter overrides HTTP server span naming using the request and
// resolved [RouteInfo].
func WithSpanNameFormatter(fn func(r *http.Request, route RouteInfo) string) Option {
	return func(c *config) {
		c.spanNameFormatter = fn
	}
}

// WithAttributes appends static attributes to instrumented spans.
func WithAttributes(attrs ...attribute.KeyValue) Option {
	return func(c *config) {
		c.attributes = append(c.attributes, attrs...)
	}
}

// WithAttributesFn appends dynamic per-request attributes computed from the
// request and resolved [RouteInfo] to instrumented spans.
func WithAttributesFn(fn func(r *http.Request, route RouteInfo) []attribute.KeyValue) Option {
	return func(c *config) {
		if fn != nil {
			c.attributesFns = append(c.attributesFns, fn)
		}
	}
}

// WithOperationMetricAttributes controls whether ogen operation attributes
// (ogen.operation.name, ogen.operation.id, ogen.operation.group) are attached
// to otelhttp server metrics on matched routes (disabled by default).
func WithOperationMetricAttributes(enabled bool) Option {
	return func(c *config) {
		c.operationMetricAttributes = enabled
	}
}

// WithOtelHTTPOptions appends raw [otelhttp.Option] values after ogenotel's
// generated defaults when constructing the underlying otelhttp handler.
func WithOtelHTTPOptions(opts ...otelhttp.Option) Option {
	return func(c *config) {
		for _, opt := range opts {
			if opt != nil {
				c.otelHTTPOptions = append(c.otelHTTPOptions, opt)
			}
		}
	}
}

// WithHandlerSpan controls whether [Middleware] creates a child internal span
// named by OperationID (falling back to OperationName) around handler execution
// (disabled by default).
func WithHandlerSpan(enabled bool) Option {
	return func(c *config) {
		c.handlerSpan = enabled
	}
}

// WithIgnoreErrors replaces the list of errors that are not recorded as span
// exception events by [Middleware] and [RecordError]. Calling WithIgnoreErrors
// with no arguments clears the ignored errors list. Errors are matched using
// [errors.Is].
func WithIgnoreErrors(errs ...error) Option {
	return func(c *config) {
		filtered := make([]error, 0, len(errs))
		for _, err := range errs {
			if err != nil {
				filtered = append(filtered, err)
			}
		}
		c.ignoreErrors = filtered
	}
}

// WithErrorFilter sets a predicate controlling which non-nil errors are
// recorded on spans via [Middleware] and [RecordError]. When nil or unset, all
// non-ignored errors are recorded.
func WithErrorFilter(fn func(error) bool) Option {
	return func(c *config) {
		c.errorFilter = fn
	}
}

// WithPanic enables or disables recording the raw panic value under
// exception.message in [RecordPanic] (disabled by default; exception.type is
// always recorded).
func WithPanic(enabled bool) Option {
	return func(c *config) {
		c.withPanic = enabled
	}
}

// WithStack enables or disables recording the panic stack trace under
// exception.stacktrace in [RecordPanic] (disabled by default).
func WithStack(enabled bool) Option {
	return func(c *config) {
		c.withStack = enabled
	}
}
