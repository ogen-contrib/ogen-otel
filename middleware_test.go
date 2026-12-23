package ogenotel_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"

	"github.com/ogen-go/ogen/middleware"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/ogen-contrib/ogen-otel"
)

var _ = Describe("ogen Middleware", func() {
	var h *telemetryHarness

	BeforeEach(func() {
		h = newTelemetryHarness()
	})

	AfterEach(func() {
		h.Shutdown()
	})

	Describe("paired with Wrap / WrapHandler", func() {
		It("records handler errors without marking 4xx server spans as codes.Error and respects WithIgnoreErrors and WithErrorFilter", func() {
			errValidation := errors.New("invalid filter syntax")
			errNotFound := errors.New("entity not found")
			errIgnored := errors.New("benign not-modified condition")
			errDatabase := errors.New("postgres connection reset")

			mw := ogenotel.Middleware()

			router := &stubRouter[fullRoute]{
				findFn: func(_ string, _ *url.URL) (fullRoute, bool) {
					return fullRoute{
						name:           "UpdateItem",
						operationID:    "Items_update",
						operationGroup: "Items",
						pathPattern:    "/v1/items/{item_id}",
					}, true
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mode := r.URL.Query().Get("mode")
					ogenReq := middleware.Request{
						Context:       r.Context(),
						OperationName: "UpdateItem",
						OperationID:   "Items_update",
						Raw:           r,
					}
					_, err := mw(ogenReq, func(_ middleware.Request) (middleware.Response, error) {
						switch mode {
						case "400":
							return middleware.Response{}, errValidation
						case "404":
							return middleware.Response{}, fmt.Errorf("lookup: %w", errNotFound)
						case "ignored":
							return middleware.Response{}, errIgnored
						case "500":
							return middleware.Response{}, errDatabase
						default:
							return middleware.Response{}, nil
						}
					})
					if err != nil {
						// Simulates ogen calling Handler.NewError(r.Context(), err) after Middleware.
						ogenotel.RecordError(r.Context(), err)
						switch {
						case errors.Is(err, errValidation), errors.Is(err, errIgnored):
							w.WriteHeader(http.StatusBadRequest)
						case errors.Is(err, errNotFound):
							w.WriteHeader(http.StatusNotFound)
						default:
							w.WriteHeader(http.StatusInternalServerError)
						}
						return
					}
					w.WriteHeader(http.StatusOK)
				}),
			}

			wrapped := ogenotel.Wrap(
				router,
				h.Options(
					ogenotel.WithIgnoreErrors(nil, errNotFound),
					ogenotel.WithErrorFilter(func(err error) bool {
						return !errors.Is(err, errIgnored)
					}),
				)...,
			)

			// 1. 400 error: recorded once on server span, no child span created, status remains codes.Unset!
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPatch, "/v1/items/1?mode=400", nil))
			spans := h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(spans[0].Status.Code).To(Equal(codes.Unset))
			Expect(spans[0].Events).To(HaveLen(1))
			Expect(spans[0].Events[0].Name).To(Equal("exception"))
			Expect(attrMap(spans[0].Events[0].Attributes)).To(HaveKeyWithValue("exception.message", "invalid filter syntax"))

			// 2. Wrapped error matching WithIgnoreErrors via errors.Is: skipped
			h.ResetSpans()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPatch, "/v1/items/1?mode=404", nil))
			spans = h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(spans[0].Status.Code).To(Equal(codes.Unset))
			Expect(spans[0].Events).To(BeEmpty())

			// 3. Filtered error: skipped by WithErrorFilter in both Middleware and Handler.NewError
			h.ResetSpans()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPatch, "/v1/items/1?mode=ignored", nil))
			spans = h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(spans[0].Status.Code).To(Equal(codes.Unset))
			Expect(spans[0].Events).To(BeEmpty())

			// 4. 500 error: exception event recorded AND otelhttp marks server span codes.Error
			h.ResetSpans()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPatch, "/v1/items/1?mode=500", nil))
			spans = h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(spans[0].Status.Code).To(Equal(codes.Error))
			Expect(spans[0].Events).To(HaveLen(1))
			Expect(attrMap(spans[0].Events[0].Attributes)).To(HaveKeyWithValue("exception.message", "postgres connection reset"))
		})

		It("creates a child internal span only when WithHandlerSpan(true) is enabled and supports WithScopeName and WithTracerOptions", func() {
			mw := ogenotel.Middleware(
				ogenotel.WithHandlerSpan(true),
				ogenotel.WithScopeName("custom-ogen-scope"),
				ogenotel.WithTracerOptions(trace.WithInstrumentationVersion("1.2.3"), nil),
			)

			router := &stubRouter[fullRoute]{
				findFn: func(_ string, u *url.URL) (fullRoute, bool) {
					if u.Path == "/v1/no-op-id" {
						return fullRoute{
							name:        "NoOpIDAction",
							pathPattern: "/v1/no-op-id",
						}, true
					}
					return fullRoute{
						name:           "GetItem",
						operationID:    "Items_get",
						operationGroup: "Items",
						pathPattern:    "/v1/items/{id}",
					}, true
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					opID := "Items_get"
					opName := "GetItem"
					if r.URL.Path == "/v1/no-op-id" {
						opID = ""
						opName = "NoOpIDAction"
					}
					ogenReq := middleware.Request{
						Context:       r.Context(),
						OperationName: opName,
						OperationID:   opID,
						Raw:           r,
					}
					_, _ = mw(ogenReq, func(_ middleware.Request) (middleware.Response, error) {
						return middleware.Response{}, nil
					})
					w.WriteHeader(http.StatusOK)
				}),
			}

			wrapped := ogenotel.Wrap(router, h.Options(ogenotel.IgnorePathPattern("/v1/ignored"))...)

			// 1. Named by OperationID with custom scope name and version
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/items/42", nil))
			spans := h.Spans()
			Expect(spans).To(HaveLen(2))

			childSpan := spans[0]
			serverSpan := spans[1]
			Expect(childSpan.Name).To(Equal("Items_get"))
			Expect(childSpan.SpanKind).To(Equal(trace.SpanKindInternal))
			Expect(childSpan.InstrumentationScope.Name).To(Equal("custom-ogen-scope"))
			Expect(childSpan.InstrumentationScope.Version).To(Equal("1.2.3"))
			Expect(childSpan.Parent.SpanID()).To(Equal(serverSpan.SpanContext.SpanID()))
			Expect(attrMap(childSpan.Attributes)).To(HaveKeyWithValue("ogen.operation.id", "Items_get"))
			Expect(serverSpan.Name).To(Equal("GET /v1/items/{id}"))

			// 2. Falls back to OperationName when OperationID is empty
			h.ResetSpans()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/no-op-id", nil))
			spans = h.Spans()
			Expect(spans).To(HaveLen(2))
			Expect(spans[0].Name).To(Equal("NoOpIDAction"))
		})

		It("backfills webhook operation metadata under WrapHandler and skips instrumentation when outer Wrap filtered the request", func() {
			var seenWebhookRoute ogenotel.RouteInfo
			mw := ogenotel.Middleware(
				ogenotel.WithHandlerSpan(true),
				ogenotel.IgnoreOperationID("Webhooks_ignored"),
			)

			webhookHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				opID := "Webhooks_orderPaid"
				if r.URL.Query().Get("skip") == "1" {
					opID = "Webhooks_ignored"
				}
				ogenReq := middleware.Request{
					Context:          r.Context(),
					OperationName:    "OrderPaidWebhook",
					OperationID:      opID,
					OperationSummary: "Order paid webhook",
					Raw:              r,
				}
				_, _ = mw(ogenReq, func(req middleware.Request) (middleware.Response, error) {
					seenWebhookRoute, _ = ogenotel.GetRoute(req.Context)
					return middleware.Response{}, nil
				})
				w.WriteHeader(http.StatusNoContent)
			})

			wrapped := ogenotel.WrapHandler(
				webhookHandler,
				h.Options(
					ogenotel.WithOperationMetricAttributes(true),
					ogenotel.IgnoreMethod(http.MethodOptions),
					ogenotel.WithAttributesFn(func(_ *http.Request, route ogenotel.RouteInfo) []attribute.KeyValue {
						if route.Matched {
							return []attribute.KeyValue{attribute.String("webhook.summary", route.Summary)}
						}
						return nil
					}),
				)...,
			)

			// 1. Webhook request backfills RouteInfo, server span attributes, and metric attributes
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/webhooks/orders", nil))
			Expect(seenWebhookRoute.Matched).To(BeTrue())
			Expect(seenWebhookRoute.OperationID).To(Equal("Webhooks_orderPaid"))
			Expect(h.Spans()[0].InstrumentationScope.Name).To(Equal(ogenotel.ScopeName))
			Expect(h.Spans()[0].InstrumentationScope.Version).To(Equal(ogenotel.Version))

			spans := h.Spans()
			Expect(spans).To(HaveLen(2))
			serverAttrs := attrMap(spans[1].Attributes)
			Expect(serverAttrs).To(HaveKeyWithValue("ogen.operation.name", "OrderPaidWebhook"))
			Expect(serverAttrs).To(HaveKeyWithValue("ogen.operation.id", "Webhooks_orderPaid"))
			Expect(serverAttrs).To(HaveKeyWithValue("webhook.summary", "Order paid webhook"))

			points := h.CollectDurationPoints()
			Expect(points).To(HaveLen(1))
			Expect(setToMap(points[0].Attributes)).To(HaveKeyWithValue("ogen.operation.id", "Webhooks_orderPaid"))

			// 2. Local Middleware filter skips child span creation
			h.ResetSpans()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/webhooks/orders?skip=1", nil))
			Expect(h.Spans()).To(HaveLen(1))

			// 3. Outer filter skips both server span and inner Middleware child span
			h.ResetSpans()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodOptions, "/webhooks/orders", nil))
			Expect(h.Spans()).To(BeEmpty())
		})
	})

	Describe("standalone Middleware (without outer Wrap)", func() {
		It("enriches an active span by default, resolves global TracerProvider dynamically, and clears WithIgnoreErrors()", func() {
			errBenign := errors.New("benign")

			// 1. Default standalone enriches existing parent span and clears WithIgnoreErrors() when called empty
			mwEnrich := ogenotel.Middleware(
				ogenotel.WithIgnoreErrors(errBenign),
				ogenotel.WithIgnoreErrors(),
				ogenotel.WithAttributes(attribute.String("standalone.mode", "enrich")),
				ogenotel.WithAttributesFn(func(_ *http.Request, route ogenotel.RouteInfo) []attribute.KeyValue {
					return []attribute.KeyValue{attribute.String("standalone.op", route.Name)}
				}),
				ogenotel.IgnoreOperationID("Ignored_standalone"),
			)

			parentCtx, parentSpan := h.tp.Tracer("test").Start(context.Background(), "parent-rpc")
			_, err := mwEnrich(middleware.Request{
				Context:       parentCtx,
				OperationName: "SyncCatalog",
				OperationID:   "Catalog_sync",
			}, func(req middleware.Request) (middleware.Response, error) {
				r, ok := ogenotel.GetRoute(req.Context)
				Expect(ok).To(BeTrue())
				Expect(r.OperationID).To(Equal("Catalog_sync"))
				return middleware.Response{}, errBenign
			})
			Expect(err).To(MatchError(errBenign))
			parentSpan.End()

			spans := h.Spans()
			Expect(spans).To(HaveLen(1))
			attrs := attrMap(spans[0].Attributes)
			Expect(attrs).To(HaveKeyWithValue("ogen.operation.name", "SyncCatalog"))
			Expect(attrs).To(HaveKeyWithValue("ogen.operation.id", "Catalog_sync"))
			Expect(attrs).To(HaveKeyWithValue("standalone.mode", "enrich"))
			Expect(attrs).To(HaveKeyWithValue("standalone.op", "SyncCatalog"))
			Expect(spans[0].Events).To(HaveLen(1))

			// Filtered standalone call does not mutate parent span
			h.ResetSpans()
			parentCtx2, parentSpan2 := h.tp.Tracer("test").Start(context.Background(), "filtered-parent")
			_, err = mwEnrich(middleware.Request{
				Context:       parentCtx2,
				OperationName: "IgnoredOp",
				OperationID:   "Ignored_standalone",
			}, func(_ middleware.Request) (middleware.Response, error) {
				return middleware.Response{}, errors.New("should-not-record")
			})
			Expect(err).To(HaveOccurred())
			parentSpan2.End()

			spans = h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(attrMap(spans[0].Attributes)).NotTo(HaveKey("ogen.operation.id"))
			Expect(spans[0].Events).To(BeEmpty())

			// 2. Standalone WithHandlerSpan(true) resolves otel.GetTracerProvider dynamically when WithTracerProvider(nil)
			h.ResetSpans()
			origTP := otel.GetTracerProvider()
			otel.SetTracerProvider(h.tp)
			DeferCleanup(func() { otel.SetTracerProvider(origTP) })

			mwChild := ogenotel.Middleware(
				ogenotel.WithTracerProvider(h.tp),
				ogenotel.WithTracerProvider(nil),
				ogenotel.WithHandlerSpan(true),
				ogenotel.WithAttributes(attribute.String("child.static", "yes")),
			)
			_, err = mwChild(middleware.Request{}, func(_ middleware.Request) (middleware.Response, error) {
				return middleware.Response{}, nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(h.Spans()).To(HaveLen(1))
			Expect(h.Spans()[0].Name).To(Equal("ogen.handler"))

			// Swapping global TracerProvider takes effect dynamically on the next call
			exp2 := tracetest.NewInMemoryExporter()
			tp2 := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp2))
			DeferCleanup(func() { _ = tp2.Shutdown(context.Background()) })
			otel.SetTracerProvider(tp2)

			_, err = mwChild(middleware.Request{OperationName: "DynamicSwap"}, func(_ middleware.Request) (middleware.Response, error) {
				return middleware.Response{}, nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(exp2.GetSpans()).To(HaveLen(1))
			Expect(exp2.GetSpans()[0].Name).To(Equal("DynamicSwap"))
		})
	})
})
