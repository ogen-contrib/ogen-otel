package ogenotel_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"

	"github.com/ogen-go/ogen/middleware"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/ogen-contrib/ogen-otel"
)

var _ = Describe("Filters", func() {
	var h *telemetryHarness

	BeforeEach(func() {
		h = newTelemetryHarness()
	})

	AfterEach(func() {
		h.Shutdown()
	})

	newFilterRouter := func() *stubRouter[fullRoute] {
		routes := map[string]fullRoute{
			"/healthz": {name: "Health", operationID: "Health_check", operationGroup: "Ops", pathPattern: "/healthz"},
			"/items":   {name: "ListItems", operationID: "Items_list", operationGroup: "Items", pathPattern: "/items"},
			"/orders":  {name: "ListOrders", operationGroup: "Orders", pathPattern: "/orders"},
		}
		return &stubRouter[fullRoute]{
			findFn: func(_ string, u *url.URL) (fullRoute, bool) {
				r, ok := routes[u.Path]
				return r, ok
			},
			handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}),
		}
	}

	It("supports Accept and Ignore custom filters without mutating enclosing parent spans", func() {
		router := newFilterRouter()
		wrapped := ogenotel.Wrap(
			router,
			h.Options(
				nil,
				ogenotel.WithFilter(nil),
				ogenotel.Accept(nil),
				ogenotel.Ignore(nil),
				ogenotel.Accept(func(_ *http.Request, route ogenotel.RouteInfo) bool {
					return route.Matched
				}),
				ogenotel.Ignore(func(_ *http.Request, route ogenotel.RouteInfo) bool {
					return route.OperationGroup == "Ops"
				}),
			)...,
		)

		parentCtx, parentSpan := h.tp.Tracer("test").Start(context.Background(), "parent")

		// Filtered by Ignore (Ops) and filtered by Accept (unmatched /unknown)
		wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil).WithContext(parentCtx))
		wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/unknown", nil).WithContext(parentCtx))
		Expect(parentSpan.IsRecording()).To(BeTrue())
		Expect(h.Spans()).To(BeEmpty())

		// Accepted (/items)
		wrapped.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/items", nil))
		Expect(h.Spans()).To(HaveLen(1))
		Expect(h.Spans()[0].Name).To(Equal("GET /items"))

		parentSpan.End()
	})

	It("supports AcceptOperationID and AcceptOperationGroup", func() {
		byID := ogenotel.Wrap(
			newFilterRouter(),
			h.Options(ogenotel.AcceptOperationID("Items_list", "ListOrders"))...,
		)
		byID.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
		byID.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/unknown", nil))
		byID.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/items", nil))
		byID.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/orders", nil))
		Expect(h.Spans()).To(HaveLen(2))

		h.ResetSpans()
		byGroup := ogenotel.Wrap(
			newFilterRouter(),
			h.Options(ogenotel.AcceptOperationGroup("Orders"))...,
		)
		byGroup.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/items", nil))
		byGroup.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/orders", nil))
		Expect(h.Spans()).To(HaveLen(1))
		Expect(h.Spans()[0].Name).To(Equal("GET /orders"))
	})

	It("supports AcceptPathPattern and AcceptMethod across Wrap, WrapHandler, and standalone Middleware", func() {
		byPath := ogenotel.Wrap(
			newFilterRouter(),
			h.Options(
				ogenotel.AcceptPathPattern("/items"),
				ogenotel.AcceptMethod("get"),
			)...,
		)
		byPath.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/orders", nil))
		byPath.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/items", nil))
		byPath.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/items", nil))
		Expect(h.Spans()).To(HaveLen(1))
		Expect(h.Spans()[0].Name).To(Equal("GET /items"))

		// AcceptPathPattern on WrapHandler without Finder (including pattern without '/')
		h.ResetSpans()
		plain := ogenotel.WrapHandler(
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}),
			h.Options(ogenotel.AcceptPathPattern("/docs"))...,
		)
		noSlashReq := httptest.NewRequest(http.MethodGet, "/docs", nil)
		noSlashReq.Pattern = "host-only"
		plain.ServeHTTP(httptest.NewRecorder(), noSlashReq)
		Expect(h.Spans()).To(BeEmpty())

		matchReq := httptest.NewRequest(http.MethodGet, "/docs", nil)
		matchReq.Pattern = "GET /docs"
		plain.ServeHTTP(httptest.NewRecorder(), matchReq)
		Expect(h.Spans()).To(HaveLen(1))

		// Standalone Middleware with nil Raw *http.Request under AcceptMethod vs IgnoreMethod
		h.ResetSpans()
		mwAcceptMethod := ogenotel.Middleware(
			ogenotel.WithTracerProvider(h.tp),
			ogenotel.WithHandlerSpan(true),
			ogenotel.AcceptMethod(http.MethodGet),
		)
		_, err := mwAcceptMethod(middleware.Request{OperationName: "NoRaw"}, func(_ middleware.Request) (middleware.Response, error) {
			return middleware.Response{}, nil
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(h.Spans()).To(BeEmpty())

		mwIgnoreMethod := ogenotel.Middleware(
			ogenotel.WithTracerProvider(h.tp),
			ogenotel.WithHandlerSpan(true),
			ogenotel.IgnoreMethod(http.MethodGet),
		)
		_, err = mwIgnoreMethod(middleware.Request{OperationName: "NoRawAllowed"}, func(_ middleware.Request) (middleware.Response, error) {
			return middleware.Response{}, nil
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(h.Spans()).To(HaveLen(1))
	})
})
