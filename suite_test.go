package ogenotel_test

import (
	"context"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/ogen-contrib/ogen-otel"
)

func TestOgenotel(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "ogenotel Suite")
}

type telemetryHarness struct {
	exporter *tracetest.InMemoryExporter
	tp       *sdktrace.TracerProvider
	reader   *sdkmetric.ManualReader
	mp       *sdkmetric.MeterProvider
}

func newTelemetryHarness() *telemetryHarness {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	return &telemetryHarness{
		exporter: exp,
		tp:       tp,
		reader:   reader,
		mp:       mp,
	}
}

func (h *telemetryHarness) Shutdown() {
	ctx := context.Background()
	_ = h.tp.Shutdown(ctx)
	_ = h.mp.Shutdown(ctx)
}

func (h *telemetryHarness) Options(extra ...ogenotel.Option) []ogenotel.Option {
	base := []ogenotel.Option{
		ogenotel.WithTracerProvider(h.tp),
		ogenotel.WithMeterProvider(h.mp),
		ogenotel.WithPropagators(propagation.TraceContext{}),
	}
	return append(base, extra...)
}

func (h *telemetryHarness) Spans() tracetest.SpanStubs {
	return h.exporter.GetSpans()
}

func (h *telemetryHarness) ResetSpans() {
	h.exporter.Reset()
}

func (h *telemetryHarness) CollectDurationPoints() []metricdata.HistogramDataPoint[float64] {
	var rm metricdata.ResourceMetrics
	Expect(h.reader.Collect(context.Background(), &rm)).To(Succeed())

	var points []metricdata.HistogramDataPoint[float64]
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "http.server.request.duration" {
				continue
			}
			hist, ok := m.Data.(metricdata.Histogram[float64])
			Expect(ok).To(BeTrue(), "expected Histogram[float64] for http.server.request.duration")
			points = append(points, hist.DataPoints...)
		}
	}
	return points
}

func attrMap(attrs []attribute.KeyValue) map[string]any {
	m := make(map[string]any, len(attrs))
	for _, kv := range attrs {
		m[string(kv.Key)] = kv.Value.AsInterface()
	}
	return m
}

func setToMap(set attribute.Set) map[string]any {
	return attrMap(set.ToSlice())
}

// fullRoute models an ogen-generated Route including optional OperationGroup and Summary methods.
type fullRoute struct {
	name           string
	operationID    string
	operationGroup string
	pathPattern    string
	summary        string
}

func (r fullRoute) Name() string           { return r.name }
func (r fullRoute) OperationID() string    { return r.operationID }
func (r fullRoute) OperationGroup() string { return r.operationGroup }
func (r fullRoute) PathPattern() string    { return r.pathPattern }
func (r fullRoute) Summary() string        { return r.summary }

// minimalRoute models a Route without optional OperationGroup or Summary methods.
type minimalRoute struct {
	name        string
	operationID string
	pathPattern string
}

func (r minimalRoute) Name() string        { return r.name }
func (r minimalRoute) OperationID() string { return r.operationID }
func (r minimalRoute) PathPattern() string { return r.pathPattern }

type stubRouter[R ogenotel.Route] struct {
	findFn    func(method string, u *url.URL) (R, bool)
	handler   http.Handler
	findCalls atomic.Int64
}

func (s *stubRouter[R]) FindPath(method string, u *url.URL) (R, bool) {
	s.findCalls.Add(1)
	if s.findFn == nil {
		var zero R
		return zero, false
	}
	return s.findFn(method, u)
}

func (s *stubRouter[R]) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *stubRouter[R]) FindCalls() int64 {
	return s.findCalls.Load()
}

func (s *stubRouter[R]) ResetFindCalls() {
	s.findCalls.Store(0)
}
