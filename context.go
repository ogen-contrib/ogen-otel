package ogenotel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type stateKeyType struct{}

// RouteInfo holds resolved OpenAPI operation metadata for a request.
// Matched is false when the request did not match an ogen route.
type RouteInfo struct {
	Name           string
	OperationID    string
	OperationGroup string
	Summary        string
	PathPattern    string
	Matched        bool
}

func (r RouteInfo) effectiveID() string {
	if r.OperationID != "" {
		return r.OperationID
	}
	return r.Name
}

func operationAttributes(route RouteInfo) []attribute.KeyValue {
	if !route.Matched {
		return nil
	}
	attrs := make([]attribute.KeyValue, 0, 3)
	if route.Name != "" {
		attrs = append(attrs, OperationNameKey.String(route.Name))
	}
	if route.OperationID != "" {
		attrs = append(attrs, OperationIDKey.String(route.OperationID))
	}
	if route.OperationGroup != "" {
		attrs = append(attrs, OperationGroupKey.String(route.OperationGroup))
	}
	return attrs
}

type recordedSpanError struct {
	spanID trace.SpanID
	err    error
}

type requestState struct {
	paired   bool
	outerReq *http.Request

	mu           sync.RWMutex
	cfg          *config
	route        RouteInfo
	instrumented bool
	recordedErrs []recordedSpanError
}

func newRequestState(paired bool, cfg *config, route RouteInfo) *requestState {
	return &requestState{
		paired: paired,
		cfg:    cfg,
		route:  route,
	}
}

func stateFromContext(ctx context.Context) *requestState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(stateKeyType{}).(*requestState)
	return st
}

func routeFromContext(ctx context.Context) RouteInfo {
	if st := stateFromContext(ctx); st != nil {
		return st.getRoute()
	}
	return RouteInfo{}
}

func (s *requestState) getConfig() *config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

func (s *requestState) setConfig(cfg *config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cfg
}

func (s *requestState) getRoute() RouteInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.route
}

func (s *requestState) setRoute(route RouteInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.route = route
}

func (s *requestState) isInstrumented() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.instrumented
}

func (s *requestState) setInstrumented(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.instrumented = v
}

func (s *requestState) markErrorRecorded(spanID trace.SpanID, err error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.recordedErrs {
		if rec.spanID == spanID && sameError(err, rec.err) {
			return false
		}
	}
	s.recordedErrs = append(s.recordedErrs, recordedSpanError{
		spanID: spanID,
		err:    err,
	})
	return true
}

func sameError(a, b error) bool {
	return errors.Is(a, b) && errors.Is(b, a)
}

// GetRoute returns the resolved [RouteInfo] stored in ctx when the request
// matched an ogen route, or (RouteInfo{}, false) when unmatched or absent.
func GetRoute(ctx context.Context) (RouteInfo, bool) {
	route := routeFromContext(ctx)
	if !route.Matched {
		return RouteInfo{}, false
	}
	return route, true
}

// RecordError records err as an exception event on the active span in ctx (for
// example inside an ogen Handler.NewError or WithErrorHandler hook). It is a
// no-op when ctx is nil, err is nil, the active span is not recording, the
// request was filtered out, or an active [WithErrorFilter] rejects err. It does
// not change the span status code.
func RecordError(ctx context.Context, err error, opts ...trace.EventOption) {
	if ctx == nil || err == nil {
		return
	}
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	if st := stateFromContext(ctx); st != nil {
		if !st.isInstrumented() {
			return
		}
		if !st.getConfig().shouldRecordError(err) {
			return
		}
		if len(opts) == 0 {
			if spanID := span.SpanContext().SpanID(); spanID.IsValid() {
				if !st.markErrorRecorded(spanID, err) {
					return
				}
			}
		}
	}
	span.RecordError(err, opts...)
}

// RecordPanic marks the active span in ctx with status [codes.Error] ("panic")
// and records an "exception" event. By default only exception.type is recorded;
// raw panic message (exception.message) and stack trace (exception.stacktrace)
// are gated behind [WithPanic] and [WithStack] in the active ogenotel
// configuration. It is a no-op when ctx is nil, value is nil, the active span
// is not recording, or the request was filtered out.
func RecordPanic(ctx context.Context, value any, stack []byte) {
	if ctx == nil || value == nil {
		return
	}
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}

	var withPanic, withStack bool
	if st := stateFromContext(ctx); st != nil {
		if !st.isInstrumented() {
			return
		}
		cfg := st.getConfig()
		withPanic = cfg.withPanic
		withStack = cfg.withStack
	}

	attrs := make([]attribute.KeyValue, 0, 3)
	attrs = append(attrs, exceptionTypeKey.String(fmt.Sprintf("%T", value)))
	if withPanic {
		attrs = append(attrs, exceptionMessageKey.String(fmt.Sprint(value)))
	}
	if withStack && len(stack) > 0 {
		attrs = append(attrs, exceptionStacktraceKey.String(string(stack)))
	}

	span.SetStatus(codes.Error, "panic")
	span.AddEvent(exceptionEventName, trace.WithAttributes(attrs...))
}
