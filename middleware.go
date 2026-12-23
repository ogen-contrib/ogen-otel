package ogenotel

import (
	"context"

	"github.com/ogen-go/ogen/middleware"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/trace"
)

// Middleware returns an ogen [middleware.Middleware] that enriches active spans
// (and optionally creates a child internal span when [WithHandlerSpan] is
// enabled) and records non-filtered handler errors via span.RecordError without
// overriding otelhttp's HTTP status-driven server span status.
func Middleware(opts ...Option) middleware.Middleware {
	standaloneCfg := newConfig(opts...)
	return func(req middleware.Request, next middleware.Next) (middleware.Response, error) {
		if st := stateFromContext(req.Context); st != nil && st.paired {
			return handlePairedMiddleware(req, next, st, opts)
		}
		return handleStandaloneMiddleware(req, next, standaloneCfg)
	}
}

func handlePairedMiddleware(
	req middleware.Request,
	next middleware.Next,
	st *requestState,
	localOpts []Option,
) (middleware.Response, error) {
	if !st.isInstrumented() {
		return next(req)
	}

	effCfg := st.getConfig()
	if len(localOpts) > 0 {
		effCfg = effCfg.clone()
		effCfg.apply(localOpts...)
		st.setConfig(effCfg)
	}

	route := st.getRoute()
	backfilled := false
	if !route.Matched && (req.OperationName != "" || req.OperationID != "") {
		route = RouteInfo{
			Name:        req.OperationName,
			OperationID: req.OperationID,
			Summary:     req.OperationSummary,
			Matched:     true,
		}
		st.setRoute(route)
		backfilled = true
	}

	if len(localOpts) > 0 && !effCfg.shouldInstrument(req.Raw, route) {
		return next(req)
	}

	if backfilled {
		opAttrs := operationAttributes(route)
		if span := trace.SpanFromContext(req.Context); span.IsRecording() {
			if spanAttrs := effCfg.evalDynamicAttributes(req.Raw, route, opAttrs); len(spanAttrs) > 0 {
				span.SetAttributes(spanAttrs...)
			}
		}
		if effCfg.operationMetricAttributes && len(opAttrs) > 0 {
			if labeler, ok := otelhttp.LabelerFromContext(req.Context); ok {
				labeler.Add(opAttrs...)
			}
		}
	}

	ctx := req.Context
	if effCfg.handlerSpan {
		startOpts := []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindInternal)}
		if opAttrs := operationAttributes(route); len(opAttrs) > 0 {
			startOpts = append(startOpts, trace.WithAttributes(opAttrs...))
		}
		var childSpan trace.Span
		ctx, childSpan = effCfg.resolveTracer(ctx).Start(ctx, handlerSpanName(req, route), startOpts...)
		defer childSpan.End()
		req.SetContext(ctx)
	}

	resp, err := next(req)
	if err != nil {
		RecordError(ctx, err)
	}
	return resp, err
}

func handleStandaloneMiddleware(
	req middleware.Request,
	next middleware.Next,
	cfg *config,
) (middleware.Response, error) {
	ctx := req.Context
	if ctx == nil {
		ctx = context.Background()
	}

	route := RouteInfo{
		Name:        req.OperationName,
		OperationID: req.OperationID,
		Summary:     req.OperationSummary,
		Matched:     req.OperationName != "" || req.OperationID != "",
	}

	instrumented := cfg.shouldInstrument(req.Raw, route)
	st := newRequestState(false, cfg, route)
	st.setInstrumented(instrumented)
	ctx = context.WithValue(ctx, stateKeyType{}, st)
	req.SetContext(ctx)

	if !instrumented {
		return next(req)
	}

	opAttrs := operationAttributes(route)
	allAttrs := cfg.evalAllAttributes(req.Raw, route, opAttrs)

	if cfg.handlerSpan {
		startOpts := []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindInternal)}
		if len(allAttrs) > 0 {
			startOpts = append(startOpts, trace.WithAttributes(allAttrs...))
		}
		var childSpan trace.Span
		ctx, childSpan = cfg.resolveTracer(ctx).Start(ctx, handlerSpanName(req, route), startOpts...)
		defer childSpan.End()
		req.SetContext(ctx)
	} else if span := trace.SpanFromContext(ctx); span.IsRecording() && len(allAttrs) > 0 {
		span.SetAttributes(allAttrs...)
	}

	resp, err := next(req)
	if err != nil {
		RecordError(ctx, err)
	}
	return resp, err
}

func handlerSpanName(req middleware.Request, route RouteInfo) string {
	if req.OperationID != "" {
		return req.OperationID
	}
	if req.OperationName != "" {
		return req.OperationName
	}
	if id := route.effectiveID(); id != "" {
		return id
	}
	return "ogen.handler"
}
