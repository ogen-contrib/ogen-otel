package ogenotel

import (
	"context"
	"net/http"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/trace"
)

// Route describes an ogen-generated OpenAPI route returned by FindPath.
// Optional methods (OperationGroup() string and Summary() string) are detected
// automatically via type assertions without reflection.
type Route interface {
	Name() string
	OperationID() string
	PathPattern() string
}

// Router matches every ogen-generated *Server without reflection.
type Router[R Route] interface {
	http.Handler
	Finder[R]
}

// Wrap instruments an ogen-generated *Server (or any [Router]) with
// OpenTelemetry HTTP tracing and metrics via [otelhttp], resolving OpenAPI
// routes up front via FindPath. It is equivalent to calling [WrapHandler] with
// [WithFinder](server) prepended to opts.
func Wrap[R Route](server Router[R], opts ...Option) http.Handler {
	allOpts := make([]Option, 0, len(opts)+1)
	allOpts = append(allOpts, WithFinder(server))
	allOpts = append(allOpts, opts...)
	return WrapHandler(server, allOpts...)
}

// WrapHandler instruments an [http.Handler] with OpenTelemetry HTTP tracing and
// metrics via [otelhttp]. Pair with [WithFinder] when mounting outermost around
// middleware chains wrapping an ogen *Server, or use without [WithFinder] for
// standalone handlers such as WebhookServer.Handler(name), OpenAPI docs, or
// health checks.
func WrapHandler(next http.Handler, opts ...Option) http.Handler {
	cfg := newConfig(opts...)

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := stateFromContext(r.Context())
		if st != nil && r == st.outerReq {
			// Request rejected by an otelhttp filter; pass straight through.
			next.ServeHTTP(w, r)
			return
		}

		var route RouteInfo
		if st != nil {
			st.setInstrumented(true)
			route = st.getRoute()
		}

		opAttrs := operationAttributes(route)
		if span := trace.SpanFromContext(r.Context()); span.IsRecording() {
			if spanAttrs := cfg.evalDynamicAttributes(r, route, opAttrs); len(spanAttrs) > 0 {
				span.SetAttributes(spanAttrs...)
			}
		}

		if cfg.operationMetricAttributes && len(opAttrs) > 0 {
			if labeler, ok := otelhttp.LabelerFromContext(r.Context()); ok {
				labeler.Add(opAttrs...)
			}
		}

		next.ServeHTTP(w, r)
	})

	otelHandler := otelhttp.NewHandler(inner, "", buildOtelHTTPOptions(cfg)...)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var route RouteInfo
		if cfg.finder != nil {
			route = cfg.finder(r)
		}

		st := newRequestState(true, cfg, route)
		r2 := r.WithContext(context.WithValue(r.Context(), stateKeyType{}, st))
		if cfg.finder != nil {
			if route.Matched {
				r2.Pattern = route.PathPattern
			} else {
				r2.Pattern = ""
			}
		}
		st.outerReq = r2

		defer func() {
			if r2.MultipartForm != nil {
				r.MultipartForm = r2.MultipartForm
			}
		}()

		otelHandler.ServeHTTP(w, r2)
	})
}

func extractRouteInfo[R Route](r R) RouteInfo {
	info := RouteInfo{
		Name:        r.Name(),
		OperationID: r.OperationID(),
		PathPattern: r.PathPattern(),
		Matched:     true,
	}
	var anyRoute any = r
	if g, ok := anyRoute.(interface{ OperationGroup() string }); ok {
		info.OperationGroup = g.OperationGroup()
	}
	if s, ok := anyRoute.(interface{ Summary() string }); ok {
		info.Summary = s.Summary()
	}
	return info
}

func buildOtelHTTPOptions(cfg *config) []otelhttp.Option {
	var otelOpts []otelhttp.Option

	if cfg.tracerProvider != nil {
		otelOpts = append(otelOpts, otelhttp.WithTracerProvider(cfg.tracerProvider))
	}
	if cfg.meterProvider != nil {
		otelOpts = append(otelOpts, otelhttp.WithMeterProvider(cfg.meterProvider))
	}
	if cfg.propagators != nil {
		otelOpts = append(otelOpts, otelhttp.WithPropagators(cfg.propagators))
	}
	if cfg.publicEndpointFn != nil {
		otelOpts = append(otelOpts, otelhttp.WithPublicEndpointFn(cfg.publicEndpointFn))
	}
	if cfg.spanNameFormatter != nil {
		formatter := cfg.spanNameFormatter
		otelOpts = append(otelOpts, otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			return formatter(r, routeFromContext(r.Context()))
		}))
	}
	if len(cfg.attributes) > 0 {
		otelOpts = append(otelOpts, otelhttp.WithSpanOptions(trace.WithAttributes(cfg.attributes...)))
	}
	if len(cfg.filters) > 0 {
		otelOpts = append(otelOpts, otelhttp.WithFilter(func(r *http.Request) bool {
			return cfg.shouldInstrument(r, routeFromContext(r.Context()))
		}))
	}
	if len(cfg.otelHTTPOptions) > 0 {
		otelOpts = append(otelOpts, cfg.otelHTTPOptions...)
	}

	return otelOpts
}
