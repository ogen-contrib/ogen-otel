package ogenotel_test

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime/debug"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/ogen-contrib/ogen-otel"
)

var _ = Describe("Wrap & WrapHandler", func() {
	var h *telemetryHarness

	BeforeEach(func() {
		h = newTelemetryHarness()
	})

	AfterEach(func() {
		h.Shutdown()
	})

	Describe("route resolution, span naming, attributes, and status codes", func() {
		It("produces OTel HTTP semconv spans on tick 0 with ogen.operation.* attributes and standard metrics", func() {
			var tickZeroSpanName string
			var seenRoute ogenotel.RouteInfo
			var seenMatched bool

			router := &stubRouter[fullRoute]{
				findFn: func(method string, u *url.URL) (fullRoute, bool) {
					if method == http.MethodGet && strings.HasPrefix(u.Path, "/v1/collections/") {
						return fullRoute{
							name:           "GetCollection",
							operationID:    "Collections_get",
							operationGroup: "Collections",
							pathPattern:    "/v1/collections/{collection_id}",
							summary:        "Get collection by ID",
						}, true
					}
					if method == http.MethodPost && u.Path == "/v1/unnamed" {
						return fullRoute{
							name:        "UnnamedCreate",
							pathPattern: "/v1/unnamed",
						}, true
					}
					return fullRoute{}, false
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					seenRoute, seenMatched = ogenotel.GetRoute(r.Context())
					if ro, ok := trace.SpanFromContext(r.Context()).(sdktrace.ReadOnlySpan); ok {
						tickZeroSpanName = ro.Name()
					}
					switch r.URL.Path {
					case "/v1/collections/col-1":
						w.WriteHeader(http.StatusOK)
						_, _ = w.Write([]byte(`{"id":"col-1"}`))
					case "/v1/collections/missing":
						w.WriteHeader(http.StatusNotFound)
					case "/v1/collections/fail":
						w.WriteHeader(http.StatusInternalServerError)
					case "/v1/unnamed":
						w.WriteHeader(http.StatusCreated)
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}),
			}

			wrapped := ogenotel.Wrap(router, h.Options()...)

			// 1. Matched 200 OK
			rec := httptest.NewRecorder()
			wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/collections/col-1", nil))
			Expect(rec.Code).To(Equal(http.StatusOK))
			Expect(router.FindCalls()).To(Equal(int64(1)))
			Expect(tickZeroSpanName).To(Equal("GET /v1/collections/{collection_id}"))
			Expect(seenMatched).To(BeTrue())
			Expect(seenRoute).To(Equal(ogenotel.RouteInfo{
				Name:           "GetCollection",
				OperationID:    "Collections_get",
				OperationGroup: "Collections",
				Summary:        "Get collection by ID",
				PathPattern:    "/v1/collections/{collection_id}",
				Matched:        true,
			}))

			spans := h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(spans[0].Name).To(Equal("GET /v1/collections/{collection_id}"))
			Expect(spans[0].SpanKind).To(Equal(trace.SpanKindServer))
			Expect(spans[0].Status.Code).To(Equal(codes.Unset))

			attrs := attrMap(spans[0].Attributes)
			Expect(attrs).To(HaveKeyWithValue("http.route", "/v1/collections/{collection_id}"))
			Expect(attrs).To(HaveKeyWithValue("http.request.method", "GET"))
			Expect(attrs).To(HaveKeyWithValue("http.response.status_code", int64(200)))
			Expect(attrs).To(HaveKeyWithValue("ogen.operation.name", "GetCollection"))
			Expect(attrs).To(HaveKeyWithValue("ogen.operation.id", "Collections_get"))
			Expect(attrs).To(HaveKeyWithValue("ogen.operation.group", "Collections"))

			// 2. Matched 404 (valid route, missing domain entity) -> Status stays Unset per OTel HTTP semconv
			h.ResetSpans()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/collections/missing", nil))
			spans = h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(spans[0].Status.Code).To(Equal(codes.Unset))
			Expect(attrMap(spans[0].Attributes)).To(HaveKeyWithValue("http.response.status_code", int64(404)))

			// 3. Matched 500 -> Status is codes.Error
			h.ResetSpans()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/collections/fail", nil))
			spans = h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(spans[0].Status.Code).To(Equal(codes.Error))
			Expect(attrMap(spans[0].Attributes)).To(HaveKeyWithValue("http.response.status_code", int64(500)))

			// 4. Matched route without operationId or operationGroup omits empty ogen.operation.{id,group}
			h.ResetSpans()
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/unnamed", nil))
			spans = h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(spans[0].Name).To(Equal("POST /v1/unnamed"))
			unnamedAttrs := attrMap(spans[0].Attributes)
			Expect(unnamedAttrs).To(HaveKeyWithValue("ogen.operation.name", "UnnamedCreate"))
			Expect(unnamedAttrs).NotTo(HaveKey("ogen.operation.id"))
			Expect(unnamedAttrs).NotTo(HaveKey("ogen.operation.group"))

			// Metrics emitted via sdkmetric.NewManualReader()
			points := h.CollectDurationPoints()
			Expect(points).NotTo(BeEmpty())
		})

		It("supports zero-arg Wrap with global OTel providers and minimal Route implementations", func() {
			origTP := otel.GetTracerProvider()
			origMP := otel.GetMeterProvider()
			origProp := otel.GetTextMapPropagator()
			otel.SetTracerProvider(h.tp)
			otel.SetMeterProvider(h.mp)
			otel.SetTextMapPropagator(propagation.TraceContext{})
			DeferCleanup(func() {
				otel.SetTracerProvider(origTP)
				otel.SetMeterProvider(origMP)
				otel.SetTextMapPropagator(origProp)
			})

			minRouter := &stubRouter[minimalRoute]{
				findFn: func(_ string, _ *url.URL) (minimalRoute, bool) {
					return minimalRoute{
						name:        "Ping",
						operationID: "System_ping",
						pathPattern: "/ping",
					}, true
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusNoContent)
				}),
			}

			wrapped := ogenotel.Wrap(minRouter)
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ping", nil))

			spans := h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(spans[0].Name).To(Equal("GET /ping"))
			attrs := attrMap(spans[0].Attributes)
			Expect(attrs).To(HaveKeyWithValue("ogen.operation.name", "Ping"))
			Expect(attrs).To(HaveKeyWithValue("ogen.operation.id", "System_ping"))
			Expect(attrs).NotTo(HaveKey("ogen.operation.group"))
		})

		It("clears incoming http.ServeMux catch-all r.Pattern on unmatched 404 and 405 routes", func() {
			var seenMatched bool
			router := &stubRouter[fullRoute]{
				findFn: func(method string, u *url.URL) (fullRoute, bool) {
					if method == http.MethodGet && u.Path == "/v1/items" {
						return fullRoute{
							name:        "ListItems",
							operationID: "Items_list",
							pathPattern: "/v1/items",
						}, true
					}
					return fullRoute{}, false
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, seenMatched = ogenotel.GetRoute(r.Context())
					if r.URL.Path == "/v1/items" {
						w.WriteHeader(http.StatusMethodNotAllowed)
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}),
			}

			mux := http.NewServeMux()
			mux.Handle("/v1/", ogenotel.Wrap(router, h.Options(ogenotel.WithOperationMetricAttributes(true))...))

			// 404 unmatched path under /v1/ catch-all mux
			mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/unknown/secret-id", nil))
			Expect(seenMatched).To(BeFalse())

			// 405 wrong method on known path under /v1/ catch-all mux
			mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, "/v1/items", nil))
			Expect(seenMatched).To(BeFalse())

			spans := h.Spans()
			Expect(spans).To(HaveLen(2))

			Expect(spans[0].Name).To(Equal("GET"))
			attrs404 := attrMap(spans[0].Attributes)
			Expect(attrs404).NotTo(HaveKey("http.route"))
			Expect(attrs404).NotTo(HaveKey("ogen.operation.name"))
			Expect(attrs404).NotTo(HaveKey("ogen.operation.id"))
			Expect(attrs404).NotTo(HaveKey("ogen.operation.group"))

			Expect(spans[1].Name).To(Equal("DELETE"))
			attrs405 := attrMap(spans[1].Attributes)
			Expect(attrs405).NotTo(HaveKey("http.route"))
			Expect(attrs405).NotTo(HaveKey("ogen.operation.name"))

			// Metrics on unmatched routes must also omit http.route and ogen.operation.*
			for _, dp := range h.CollectDurationPoints() {
				mAttrs := setToMap(dp.Attributes)
				Expect(mAttrs).NotTo(HaveKey("http.route"))
				Expect(mAttrs).NotTo(HaveKey("ogen.operation.name"))
			}
		})
	})

	Describe("WrapHandler composition & WithFinder", func() {
		It("chains cleanly outside recovery and logging middlewares while calling FindPath only once", func() {
			var innerTraceID, innerSpanID string
			var innerRoute ogenotel.RouteInfo

			router := &stubRouter[fullRoute]{
				findFn: func(method string, u *url.URL) (fullRoute, bool) {
					if method == http.MethodPost && u.Path == "/v1/orders" {
						return fullRoute{
							name:           "CreateOrder",
							operationID:    "Orders_create",
							operationGroup: "Orders",
							pathPattern:    "/v1/orders",
						}, true
					}
					return fullRoute{}, false
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("panic") == "1" {
						panic("handler-explosion")
					}
					_ = r.ParseMultipartForm(1 << 20)
					w.WriteHeader(http.StatusCreated)
				}),
			}

			withRecover := func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer func() {
						if rec := recover(); rec != nil {
							ogenotel.RecordPanic(r.Context(), rec, debug.Stack())
							w.WriteHeader(http.StatusInternalServerError)
						}
					}()
					next.ServeHTTP(w, r)
				})
			}

			withLogging := func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					sc := trace.SpanContextFromContext(r.Context())
					innerTraceID = sc.TraceID().String()
					innerSpanID = sc.SpanID().String()
					innerRoute, _ = ogenotel.GetRoute(r.Context())
					next.ServeHTTP(w, r)
				})
			}

			var chain http.Handler = router
			chain = withRecover(chain)
			chain = withLogging(chain)
			chain = ogenotel.WrapHandler(
				chain,
				h.Options(
					ogenotel.WithFinder(router),
					ogenotel.WithFilter(func(_ *http.Request, _ ogenotel.RouteInfo) bool { return true }),
					ogenotel.WithSpanNameFormatter(func(r *http.Request, route ogenotel.RouteInfo) string {
						if route.Matched {
							return r.Method + " " + route.PathPattern
						}
						return r.Method
					}),
					ogenotel.WithAttributesFn(func(_ *http.Request, route ogenotel.RouteInfo) []attribute.KeyValue {
						if route.Matched {
							return []attribute.KeyValue{attribute.Bool("custom.matched", true)}
						}
						return nil
					}),
					ogenotel.WithOperationMetricAttributes(true),
				)...,
			)

			// Multipart request to verify MultipartForm copy-back and single FindPath call
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			Expect(mw.WriteField("item", "book")).To(Succeed())
			Expect(mw.Close()).To(Succeed())

			req := httptest.NewRequest(http.MethodPost, "/v1/orders", &body)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			rec := httptest.NewRecorder()
			chain.ServeHTTP(rec, req)

			Expect(rec.Code).To(Equal(http.StatusCreated))
			Expect(router.FindCalls()).To(Equal(int64(1)))
			Expect(req.MultipartForm).NotTo(BeNil())

			spans := h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(innerTraceID).To(Equal(spans[0].SpanContext.TraceID().String()))
			Expect(innerSpanID).To(Equal(spans[0].SpanContext.SpanID().String()))
			Expect(innerRoute.OperationID).To(Equal("Orders_create"))
			Expect(attrMap(spans[0].Attributes)).To(HaveKeyWithValue("custom.matched", true))

			// Recovered panic inside chain still records HTTP 500 + exception.type on outer span
			h.ResetSpans()
			router.ResetFindCalls()
			recPanic := httptest.NewRecorder()
			chain.ServeHTTP(recPanic, httptest.NewRequest(http.MethodPost, "/v1/orders?panic=1", nil))
			Expect(recPanic.Code).To(Equal(http.StatusInternalServerError))
			Expect(router.FindCalls()).To(Equal(int64(1)))

			spans = h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(spans[0].Status.Code).To(Equal(codes.Error))
			Expect(spans[0].Events).To(HaveLen(1))
			Expect(spans[0].Events[0].Name).To(Equal("exception"))
			Expect(attrMap(spans[0].Events[0].Attributes)).To(HaveKeyWithValue("exception.type", "string"))
			Expect(attrMap(spans[0].Events[0].Attributes)).NotTo(HaveKey("exception.message"))
		})

		It("instruments standalone handlers without WithFinder and handles nil Finder or nil Request.URL safely", func() {
			mux := http.NewServeMux()
			mux.Handle("GET /docs", ogenotel.WrapHandler(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				}),
				h.Options(ogenotel.WithFinder[minimalRoute](nil))...,
			))

			mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/docs", nil))

			spans := h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(spans[0].Name).To(Equal("GET /docs"))
			Expect(attrMap(spans[0].Attributes)).To(HaveKeyWithValue("http.route", "/docs"))

			// Defensive nil r.URL check with Finder configured
			h.ResetSpans()
			router := &stubRouter[minimalRoute]{
				handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				}),
			}
			nilURLReq := &http.Request{Method: http.MethodGet, Header: make(http.Header)}
			ogenotel.Wrap(router, h.Options()...).ServeHTTP(httptest.NewRecorder(), nilURLReq)
			Expect(router.FindCalls()).To(Equal(int64(0)))
			Expect(h.Spans()).To(HaveLen(1))
		})
	})

	Describe("metrics & OpenTelemetry options", func() {
		It("keeps metrics strictly semconv by default and attaches ogen.operation.* only when WithOperationMetricAttributes(true) is set", func() {
			newRouter := func() *stubRouter[fullRoute] {
				return &stubRouter[fullRoute]{
					findFn: func(_ string, _ *url.URL) (fullRoute, bool) {
						return fullRoute{
							name:           "ListItems",
							operationID:    "Items_list",
							operationGroup: "Items",
							pathPattern:    "/v1/items",
						}, true
					},
					handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.WriteHeader(http.StatusOK)
					}),
				}
			}

			// Default: WithOperationMetricAttributes(false)
			defaultWrap := ogenotel.Wrap(newRouter(), h.Options()...)
			defaultWrap.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/items", nil))

			defaultPoints := h.CollectDurationPoints()
			Expect(defaultPoints).To(HaveLen(1))
			defaultMetricAttrs := setToMap(defaultPoints[0].Attributes)
			Expect(defaultMetricAttrs).To(HaveKeyWithValue("http.route", "/v1/items"))
			Expect(defaultMetricAttrs).To(HaveKeyWithValue("http.request.method", "GET"))
			Expect(defaultMetricAttrs).To(HaveKeyWithValue("http.response.status_code", int64(200)))
			Expect(defaultMetricAttrs).NotTo(HaveKey("ogen.operation.name"))
			Expect(defaultMetricAttrs).NotTo(HaveKey("ogen.operation.id"))
			Expect(defaultMetricAttrs).NotTo(HaveKey("ogen.operation.group"))

			// Opt-in: WithOperationMetricAttributes(true)
			h2 := newTelemetryHarness()
			DeferCleanup(h2.Shutdown)
			optInWrap := ogenotel.Wrap(newRouter(), h2.Options(ogenotel.WithOperationMetricAttributes(true))...)
			optInWrap.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/items", nil))

			optInPoints := h2.CollectDurationPoints()
			Expect(optInPoints).To(HaveLen(1))
			optInMetricAttrs := setToMap(optInPoints[0].Attributes)
			Expect(optInMetricAttrs).To(HaveKeyWithValue("http.route", "/v1/items"))
			Expect(optInMetricAttrs).To(HaveKeyWithValue("ogen.operation.name", "ListItems"))
			Expect(optInMetricAttrs).To(HaveKeyWithValue("ogen.operation.id", "Items_list"))
			Expect(optInMetricAttrs).To(HaveKeyWithValue("ogen.operation.group", "Items"))
		})

		It("supports WithSpanNameFormatter, WithAttributes, WithAttributesFn, WithPropagators, WithPublicEndpoint, WithPublicEndpointFn, and WithOtelHTTPOptions", func() {
			router := &stubRouter[fullRoute]{
				findFn: func(_ string, _ *url.URL) (fullRoute, bool) {
					return fullRoute{
						name:        "GetWidget",
						operationID: "Widgets_get",
						pathPattern: "/v1/widgets/{id}",
					}, true
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				}),
			}

			remoteTraceID, err := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
			Expect(err).NotTo(HaveOccurred())
			remoteSpanID, err := trace.SpanIDFromHex("00f067aa0ba902b7")
			Expect(err).NotTo(HaveOccurred())
			traceparent := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

			// 1. Standard child propagation + custom formatter, attributes, and pass-through otelhttp option
			wrapped := ogenotel.Wrap(
				router,
				h.Options(
					ogenotel.WithSpanNameFormatter(func(r *http.Request, route ogenotel.RouteInfo) string {
						return route.OperationID + ":" + r.Method
					}),
					ogenotel.WithAttributes(attribute.String("service.env", "test")),
					ogenotel.WithAttributesFn(func(r *http.Request, route ogenotel.RouteInfo) []attribute.KeyValue {
						return []attribute.KeyValue{
							attribute.String("tenant.header", r.Header.Get("X-Tenant")),
							attribute.String("route.name", route.Name),
						}
					}),
					ogenotel.WithOtelHTTPOptions(otelhttp.WithServerName("api.ogen.local")),
				)...,
			)

			req := httptest.NewRequest(http.MethodGet, "/v1/widgets/w1", nil)
			req.Header.Set("traceparent", traceparent)
			req.Header.Set("X-Tenant", "acme")
			wrapped.ServeHTTP(httptest.NewRecorder(), req)

			spans := h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(spans[0].Name).To(Equal("Widgets_get:GET"))
			Expect(spans[0].SpanContext.TraceID()).To(Equal(remoteTraceID))
			Expect(spans[0].Parent.SpanID()).To(Equal(remoteSpanID))

			attrs := attrMap(spans[0].Attributes)
			Expect(attrs).To(HaveKeyWithValue("service.env", "test"))
			Expect(attrs).To(HaveKeyWithValue("tenant.header", "acme"))
			Expect(attrs).To(HaveKeyWithValue("route.name", "GetWidget"))
			Expect(attrs).To(HaveKeyWithValue("server.address", "api.ogen.local"))

			// 2. WithPublicEndpoint starts a new root trace and links remote span context
			h.ResetSpans()
			pubWrapped := ogenotel.Wrap(router, h.Options(ogenotel.WithPublicEndpoint())...)
			pubReq := httptest.NewRequest(http.MethodGet, "/v1/widgets/w1", nil)
			pubReq.Header.Set("traceparent", traceparent)
			pubWrapped.ServeHTTP(httptest.NewRecorder(), pubReq)

			spans = h.Spans()
			Expect(spans).To(HaveLen(1))
			Expect(spans[0].SpanContext.TraceID()).NotTo(Equal(remoteTraceID))
			Expect(spans[0].Parent.IsValid()).To(BeFalse())
			Expect(spans[0].Links).To(HaveLen(1))
			Expect(spans[0].Links[0].SpanContext.TraceID()).To(Equal(remoteTraceID))
			Expect(spans[0].Links[0].SpanContext.SpanID()).To(Equal(remoteSpanID))

			// 3. WithPublicEndpointFn conditionally links only matching requests
			h.ResetSpans()
			condWrapped := ogenotel.Wrap(
				router,
				h.Options(ogenotel.WithPublicEndpointFn(func(r *http.Request) bool {
					return r.Header.Get("X-External") == "1"
				}))...,
			)

			internalReq := httptest.NewRequest(http.MethodGet, "/v1/widgets/w1", nil)
			internalReq.Header.Set("traceparent", traceparent)
			condWrapped.ServeHTTP(httptest.NewRecorder(), internalReq)

			externalReq := httptest.NewRequest(http.MethodGet, "/v1/widgets/w1", nil)
			externalReq.Header.Set("traceparent", traceparent)
			externalReq.Header.Set("X-External", "1")
			condWrapped.ServeHTTP(httptest.NewRecorder(), externalReq)

			spans = h.Spans()
			Expect(spans).To(HaveLen(2))
			Expect(spans[0].SpanContext.TraceID()).To(Equal(remoteTraceID))
			Expect(spans[1].SpanContext.TraceID()).NotTo(Equal(remoteTraceID))
			Expect(spans[1].Links).To(HaveLen(1))
		})
	})

	Describe("filtering options", func() {
		It("skips span and metric recording on filtered requests while still serving the handler", func() {
			routes := map[string]fullRoute{
				"/healthz":  {name: "Health", operationID: "Health_check", operationGroup: "Ops", pathPattern: "/healthz"},
				"/internal": {name: "LegacyHealth", pathPattern: "/internal"},
				"/metrics":  {name: "Metrics", operationID: "Metrics_get", operationGroup: "Telemetry", pathPattern: "/metrics"},
				"/readyz":   {name: "Ready", operationID: "Ready_get", pathPattern: "/readyz"},
				"/items":    {name: "ListItems", operationID: "Items_list", operationGroup: "Items", pathPattern: "/items"},
			}

			var servedCount int
			router := &stubRouter[fullRoute]{
				findFn: func(_ string, u *url.URL) (fullRoute, bool) {
					r, ok := routes[u.Path]
					return r, ok
				},
				handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					servedCount++
					w.WriteHeader(http.StatusOK)
				}),
			}

			wrapped := ogenotel.Wrap(
				router,
				h.Options(
					ogenotel.IgnoreOperationID("Health_check", "LegacyHealth"),
					ogenotel.IgnoreOperationID(),
					ogenotel.IgnoreOperationGroup("Telemetry"),
					ogenotel.IgnoreOperationGroup(),
					ogenotel.IgnorePathPattern("/readyz"),
					ogenotel.IgnorePathPattern(),
					ogenotel.IgnoreMethod("options"),
					ogenotel.IgnoreMethod(),
					ogenotel.WithFilter(func(r *http.Request, _ ogenotel.RouteInfo) bool {
						return r.Header.Get("X-Skip-Trace") == ""
					}),
				)...,
			)

			// Even if an enclosing caller has an active recording span, filtered requests must not mutate it.
			parentCtx, parentSpan := h.tp.Tracer("outer").Start(context.Background(), "outer-parent")

			for _, req := range []*http.Request{
				httptest.NewRequest(http.MethodGet, "/healthz", nil).WithContext(parentCtx),
				httptest.NewRequest(http.MethodGet, "/internal", nil),
				httptest.NewRequest(http.MethodGet, "/metrics", nil),
				httptest.NewRequest(http.MethodGet, "/readyz", nil),
				httptest.NewRequest(http.MethodOptions, "/items", nil),
			} {
				rec := httptest.NewRecorder()
				wrapped.ServeHTTP(rec, req)
				Expect(rec.Code).To(Equal(http.StatusOK))
			}

			skipHeaderReq := httptest.NewRequest(http.MethodGet, "/items", nil)
			skipHeaderReq.Header.Set("X-Skip-Trace", "1")
			wrapped.ServeHTTP(httptest.NewRecorder(), skipHeaderReq)

			Expect(servedCount).To(Equal(6))
			Expect(router.FindCalls()).To(Equal(int64(6)))
			Expect(h.Spans()).To(BeEmpty())
			Expect(h.CollectDurationPoints()).To(BeEmpty())

			parentSpan.End()
			parentSpans := h.Spans()
			Expect(parentSpans).To(HaveLen(1))
			Expect(attrMap(parentSpans[0].Attributes)).NotTo(HaveKey("ogen.operation.name"))
			h.ResetSpans()

			// IgnorePathPattern also works on WrapHandler without WithFinder via ServeMux r.Pattern
			mux := http.NewServeMux()
			mux.Handle("GET /livez", ogenotel.WrapHandler(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					servedCount++
					w.WriteHeader(http.StatusOK)
				}),
				h.Options(ogenotel.IgnorePathPattern("/livez"))...,
			))
			mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/livez", nil))
			Expect(servedCount).To(Equal(7))
			Expect(h.Spans()).To(BeEmpty())

			// Non-filtered request records both span and metric
			wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/items", nil))
			Expect(servedCount).To(Equal(8))
			Expect(h.Spans()).To(HaveLen(1))
			Expect(h.CollectDurationPoints()).To(HaveLen(1))
		})
	})
})
